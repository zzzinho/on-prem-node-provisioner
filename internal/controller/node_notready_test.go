package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// These tests cover a Ready Machine whose Node is NotReady: a host that went down
// outside ONP. It belongs to the node-loss path (grace, then Off), never to a
// drain, whose power-off leg cannot confirm a node that was down already.

// TestScaleDownSkipsNotReadyNode: an empty node that goes NotReady while its
// consolidateAfter timer runs is not drained when the timer ends; the timer is
// dropped instead.
func TestScaleDownSkipsNotReadyNode(t *testing.T) {
	after := 30 * time.Second
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	keep := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Minute))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk,
		m, keep, whenEmptyPool("edge", &after), notReadyNode("node-a"), readyNode("node-b"))

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if drainNowSet(got) {
		t.Fatal("drain-now set on a NotReady node; it belongs to the node-loss path")
	}
	if got.Status.EmptySince != nil {
		t.Fatalf("emptySince = %v, want cleared while the Node is NotReady", got.Status.EmptySince)
	}
}

// TestScaleDownTriggerReadsNodeReadinessFresh: the cache still shows the Node
// Ready, the API server already NotReady — the trigger, which reads fresh, does
// not drain it.
func TestScaleDownTriggerReadsNodeReadinessFresh(t *testing.T) {
	after := 30 * time.Second
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	keep := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Minute))
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, m, keep, pool, readyNode("node-a"), readyNode("node-b"))
	r.APIReader = sdFakeClient(t, m.DeepCopy(), keep.DeepCopy(), pool.DeepCopy(), notReadyNode("node-a"), readyNode("node-b"))

	reconcileSD(t, r, "node-a")

	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now set although the API server reports the Node NotReady")
	}
}

// TestScaleDownFloorIgnoresNotReadyMember: a Ready Machine whose Node is NotReady
// does not keep the minNodes floor, so the last live node is not drained on it.
func TestScaleDownFloorIgnoresNotReadyMember(t *testing.T) {
	after := 30 * time.Second
	empty := scaleDownBase
	a := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	b := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Minute))
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, a, b, pool, readyNode("node-a"), notReadyNode("node-b"))

	reconcileSD(t, r, "node-a")

	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("last live node drained while the other member's Node is NotReady")
	}
	assertEvent(t, rec, reasonScaleDownBlocked)
}

// TestScaleDownFloorReadsNodesFresh: the floor counts members by the API server's
// view of their Nodes, not the cache's.
func TestScaleDownFloorReadsNodesFresh(t *testing.T) {
	after := 30 * time.Second
	empty := scaleDownBase
	a := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	b := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Minute))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, a, b, pool, readyNode("node-a"), readyNode("node-b"))
	r.APIReader = sdFakeClient(t, a.DeepCopy(), b.DeepCopy(), pool.DeepCopy(), readyNode("node-a"), notReadyNode("node-b"))

	reconcileSD(t, r, "node-a")

	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("last live node drained; the floor read node-b's readiness from a stale cache")
	}
}

// TestScaleDownWaitsOutReadySettle: a Machine that just reached Ready is not
// judged empty until readySettle has passed — the pod it was woken for may not
// have bound yet — and is re-checked when the window ends.
func TestScaleDownWaitsOutReadySettle(t *testing.T) {
	after := 30 * time.Second
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	m.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: reasonReady, LastTransitionTime: metav1.NewTime(scaleDownBase.Add(-30 * time.Second)),
	}}
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, whenEmptyPool("edge", &after))

	res := reconcileSD(t, r, "node-a")

	if got := getSDMachine(t, cl, "node-a").Status.EmptySince; got != nil {
		t.Fatalf("emptySince = %v, want unset within readySettle", got)
	}
	if want := readySettle - 30*time.Second; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %s, want %s (rest of readySettle)", res.RequeueAfter, want)
	}

	clk.SetTime(scaleDownBase.Add(readySettle))
	reconcileSD(t, r, "node-a")
	if getSDMachine(t, cl, "node-a").Status.EmptySince == nil {
		t.Fatal("emptySince not stamped once readySettle had passed")
	}
}

// TestNodeReadinessChanged: a Node update wakes scale-down when its readiness
// flips, so a node that recovers starts its empty timer again.
func TestNodeReadinessChanged(t *testing.T) {
	ready := readyNode("node-a")
	beat := readyNode("node-a")
	beat.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(scaleDownBase)

	tests := []struct {
		name     string
		old, new *corev1.Node
		want     bool
	}{
		{"went NotReady", ready, notReadyNode("node-a"), true},
		{"recovered", notReadyNode("node-a"), ready, true},
		{"heartbeat only", ready, beat, false},
	}
	pred := nodeReadinessChanged()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pred.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReconcileReadyNotReadyWithDrainNowTakesNodeLostPath: drain-now on a Machine
// whose Node is already NotReady does not start a drain — its power-off could
// never be confirmed and would end Failed. It takes the node-loss path to Off,
// and the leftover drain-now does not drain the node when it comes back.
func TestReconcileReadyNotReadyWithDrainNowTakesNodeLostPath(t *testing.T) {
	t.Parallel()

	m := machine(v1alpha1.MachineStateReady, map[string]string{
		v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue,
	})
	f := newFixture(t, m, notReadyNodeSince("node-a", time.Now().Add(-20*time.Second)))

	f.reconcile(t)
	got := f.getMachine(t)
	if got.Status.State != v1alpha1.MachineStateReady || got.Status.NotReadySince == nil {
		t.Fatalf("state = %q, notReadySince = %v; want Ready with the loss anchor stamped", got.Status.State, got.Status.NotReadySince)
	}

	f.clock.Step(61 * time.Second)
	f.reconcile(t)
	got = f.getMachine(t)
	if got.Status.State != v1alpha1.MachineStateOff {
		t.Fatalf("state = %q, want Off after the node-loss grace", got.Status.State)
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Reason != reasonNodeLost {
		t.Fatalf("Ready condition = %+v, want reason %s", cond, reasonNodeLost)
	}

	// The host comes back: it is adopted to Ready, not drained by the old trigger.
	node := f.getNode(t, "node-a")
	node.Status.Conditions = readyNode("node-a").Status.Conditions
	if err := f.cl.Status().Update(t.Context(), node); err != nil {
		t.Fatalf("mark node Ready: %v", err)
	}
	f.reconcile(t)
	f.reconcile(t)
	got = f.getMachine(t)
	if got.Status.State != v1alpha1.MachineStateReady {
		t.Errorf("state = %q, want Ready after adoption", got.Status.State)
	}
	if drainRequested(got) {
		t.Error("drain-now survived the node loss; it would drain the node on its return")
	}
}

// TestReconcileReadyKeepsDrainAcrossNotReadyBlip: a drain requested just before a
// brief NotReady is not lost — once the Node is back, the drain starts.
func TestReconcileReadyKeepsDrainAcrossNotReadyBlip(t *testing.T) {
	t.Parallel()

	m := machine(v1alpha1.MachineStateReady, map[string]string{
		v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue,
	})
	f := newFixture(t, m, notReadyNode("node-a"))

	f.reconcile(t)
	node := f.getNode(t, "node-a")
	node.Status.Conditions = readyNode("node-a").Status.Conditions
	if err := f.cl.Status().Update(t.Context(), node); err != nil {
		t.Fatalf("mark node Ready: %v", err)
	}
	f.clock.Step(10 * time.Second)
	f.reconcile(t)

	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateDraining {
		t.Errorf("state = %q, want Draining once the Node recovered", got)
	}
}
