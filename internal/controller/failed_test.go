package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// oldDrainTimeout stands for the failure 0.8.6 and earlier recorded on a drain
// timeout: Failed, with Ready still True.
const oldDrainTimeout = "DrainTimeout"

// failedMachine is a pool member that failed for reason a minute ago, with what
// 0.8.6 left on such a Machine: the start of its boot, and the power-on failure
// that ended its retries.
func failedMachine(name, reason string) *v1alpha1.Machine {
	at := metav1.NewTime(time.Now().Truncate(time.Second).Add(-time.Minute))
	m := scaleMachine(name, sdLabels, "4", "8Gi", stFailed)
	ready := metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, LastTransitionTime: at}
	switch reason {
	case oldDrainTimeout:
		ready.Status, ready.Reason = metav1.ConditionTrue, reasonReady
	case reasonPowerOnTimeout:
		m.Status.Conditions = append(m.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionPowerOnSucceeded, Status: metav1.ConditionFalse, Reason: reason, LastTransitionTime: at})
	case reasonBootTimeout, reasonTemplateRejected:
		start := metav1.NewTime(at.Add(-10 * time.Minute))
		m.Status.BootStartTime = &start
	}
	m.Status.Conditions = append(m.Status.Conditions, ready)
	return m
}

// upNode and cutOffNode are the Node of a host that has been up, or NotReady,
// since an hour before its Machine failed.
func upNode(name string) *corev1.Node {
	n := readyNode(name)
	n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	return n
}

func cutOffNode(name string) *corev1.Node {
	return notReadyNodeSince(name, time.Now().Add(-time.Hour))
}

// TestFailedMachineFollowsItsNode: a Failed Machine leaves the state by itself when
// its Node settles what the host is doing, and only then. The pool deletes the
// Nodes ONP powers off, and must not delete one here: nobody saw these hosts go off.
func TestFailedMachineFollowsItsNode(t *testing.T) {
	t.Parallel()

	comesUp := func(tl *timeline) { tl.setNode("a", corev1.ConditionTrue) }
	goesDown := func(tl *timeline) { tl.setNode("a", corev1.ConditionUnknown) }

	tests := []struct {
		name   string
		reason string
		node   *corev1.Node // when the Machine failed
		then   func(*timeline)
		want   []v1alpha1.MachineState
	}{
		{name: "a boot that ends after its timeout is back in service",
			reason: reasonBootTimeout, node: cutOffNode("a"), then: comesUp, want: []v1alpha1.MachineState{stFailed, stReady}},
		{name: "a host switched on by hand after its power-on kept failing is back in service",
			reason: reasonPowerOnTimeout, node: cutOffNode("a"), then: comesUp, want: []v1alpha1.MachineState{stFailed, stReady}},
		{name: "a host that never came up stays Failed, even with no Node left",
			reason: reasonBootTimeout, node: nil, want: []v1alpha1.MachineState{stFailed}},
		{name: "a node that ignored its power-off stays Failed while it is up",
			reason: reasonShutdownTimeout, node: upNode("a"), want: []v1alpha1.MachineState{stFailed}},
		{name: "a node that goes down after its power-off timed out is Off",
			reason: reasonShutdownTimeout, node: upNode("a"), then: goesDown, want: []v1alpha1.MachineState{stFailed, stOff}},
		{name: "a node cut off before its power-off timed out may still run, and stays Failed",
			reason: reasonShutdownTimeout, node: cutOffNode("a"), want: []v1alpha1.MachineState{stFailed}},
		{name: "two short NotReady blips do not add up to a lost node",
			reason: reasonShutdownTimeout, node: upNode("a"), then: func(tl *timeline) {
				goesDown(tl)
				tl.run(40 * time.Second)
				comesUp(tl)
				tl.run(5 * time.Minute)
				goesDown(tl)
				tl.run(40 * time.Second)
				comesUp(tl)
			}, want: []v1alpha1.MachineState{stFailed}},
		{name: "a drain timeout from 0.8.6 is back in service",
			reason: oldDrainTimeout, node: upNode("a"), want: []v1alpha1.MachineState{stFailed, stReady}},
		{name: "a drain timeout from 0.8.6 whose node died since ends Off",
			reason: oldDrainTimeout, node: cutOffNode("a"), want: []v1alpha1.MachineState{stFailed, stReady, stOff}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool := drainPool(100*time.Hour, 300)
			pool.Spec.NodeRetention = v1alpha1.NodeRetentionDelete
			objs := []client.Object{pool, failedMachine("a", tt.reason)}
			if tt.node != nil {
				objs = append(objs, tt.node)
			}
			tl := newTimeline(t, objs...)
			tl.run(5 * time.Minute)
			if tt.then != nil {
				tt.then(tl)
			}
			tl.run(24 * time.Hour)

			if got := tl.states("a"); !slices.Equal(got, tt.want) {
				t.Errorf("Machine states = %v, want %v", got, tt.want)
			}
			if tt.node != nil && tl.node(t, "a") == nil {
				t.Error("Node deleted, want it kept: its host may still be running")
			}
			if m := tl.machine(t, "a"); m.Status.State != stFailed {
				wantNoTraceOfFailedWake(t, m)
			}
		})
	}
}

// wantNoTraceOfFailedWake checks that a Machine out of Failed kept neither the start
// of its failed boot, which would fail the next one early, nor its failed power-on,
// which would make scale-up wake another Machine beside it.
func wantNoTraceOfFailedWake(t *testing.T, m *v1alpha1.Machine) {
	t.Helper()
	if m.Status.BootStartTime != nil {
		t.Errorf("bootStartTime = %v on the %s Machine, want unset", m.Status.BootStartTime, m.Status.State)
	}
	if meta.IsStatusConditionFalse(m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded) {
		t.Errorf("PowerOnSucceeded still False on the %s Machine, want the old failure gone", m.Status.State)
	}
}

// TestUnconfirmedPowerOffKeepsTheNode runs an automatic scale-down whose power-off
// the host ignores, in a pool with nodeRetention: Delete. When the network to the
// host is cut later, the Machine falls back to Off, but its Node is not deleted:
// the host and its pods are still running.
func TestUnconfirmedPowerOffKeepsTheNode(t *testing.T) {
	t.Parallel()

	pool := drainPool(time.Minute, 60)
	pool.Spec.NodeRetention = v1alpha1.NodeRetentionDelete
	tl := newTimeline(t, pool, sdMachine("a", stReady, nil), upNode("a"))
	tl.ignoresPowerOff = true
	tl.run(time.Hour)
	if want := []v1alpha1.MachineState{stReady, stDraining, stShuttingDown, stFailed}; !slices.Equal(tl.states("a"), want) {
		t.Fatalf("Machine states = %v, want %v", tl.states("a"), want)
	}
	tl.setNode("a", corev1.ConditionUnknown)
	tl.run(24 * time.Hour)

	if got := tl.machine(t, "a").Status.State; got != stOff {
		t.Errorf("state = %q a day after the node was cut off, want Off", got)
	}
	if tl.node(t, "a") == nil {
		t.Error("Node deleted, want it kept: its host was never seen to power off")
	}
}

// TestWakeNowFreesAFailedMachine: wake-now brings a Machine out of any failure. A
// node that is up goes back into service as it is; any other host is powered on.
// Only the cordon ONP placed is lifted.
func TestWakeNowFreesAFailedMachine(t *testing.T) {
	t.Parallel()

	byONP := func(n *corev1.Node) *corev1.Node {
		n.Spec.Unschedulable = true
		n.Annotations = map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}
		return n
	}
	byOperator := func(n *corev1.Node) *corev1.Node {
		n.Spec.Unschedulable = true
		return n
	}
	tests := []struct {
		name       string
		reason     string
		node       *corev1.Node
		want       []v1alpha1.MachineState
		wantCordon bool
	}{
		{name: "a repaired host whose boot had failed is powered on",
			reason: reasonBootTimeout, node: cutOffNode("a"), want: []v1alpha1.MachineState{stFailed, stOff, stBooting, stReady}},
		{name: "a repaired host whose power-on had failed is powered on",
			reason: reasonPowerOnTimeout, node: cutOffNode("a"), want: []v1alpha1.MachineState{stFailed, stOff, stBooting, stReady}},
		{name: "a node that ignored its power-off is back in service, uncordoned",
			reason: reasonShutdownTimeout, node: byONP(upNode("a")), want: []v1alpha1.MachineState{stFailed, stOff, stReady}},
		{name: "the cordon of an operator stays",
			reason: reasonShutdownTimeout, node: byOperator(upNode("a")), want: []v1alpha1.MachineState{stFailed, stOff, stReady}, wantCordon: true},
		{name: "a host cut off before its power-off is powered on, and uncordoned once it is up",
			reason: reasonShutdownTimeout, node: byONP(cutOffNode("a")), want: []v1alpha1.MachineState{stFailed, stOff, stBooting, stReady}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tl := newTimeline(t, drainPool(100*time.Hour, 300), failedMachine("a", tt.reason), tt.node)
			tl.boots["a"] = time.Minute
			tl.run(time.Minute)
			tl.annotate(t, "a", v1alpha1.AnnotationWakeNow)
			tl.reconcileMachine(t, "a")
			if m := tl.machine(t, "a"); m.Status.State != stOff || !wakeRequested(m) {
				t.Fatalf("state = %q, wake-now set = %v, want Off with wake-now kept for the wake", m.Status.State, wakeRequested(m))
			}
			wantNoTraceOfFailedWake(t, tl.machine(t, "a"))
			tl.run(time.Hour)

			if got := tl.states("a"); !slices.Equal(got, tt.want) {
				t.Errorf("Machine states = %v, want %v", got, tt.want)
			}
			if got := tl.node(t, "a").Spec.Unschedulable; got != tt.wantCordon {
				t.Errorf("node cordoned = %v, want %v", got, tt.wantCordon)
			}
			if wakeRequested(tl.machine(t, "a")) {
				t.Error("wake-now left on the Machine once it is Ready")
			}
		})
	}
}

// TestFailureSpendsTheWakeRequest: the wake-now that led into a failure, or was set
// just before it, does not power the host on again afterwards, even when removing
// it fails the first time. The failure is dated when it happened.
func TestFailureSpendsTheWakeRequest(t *testing.T) {
	t.Parallel()

	off := func(start metav1.Time) *v1alpha1.Machine {
		m := wakingMachine("a")
		m.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reasonPoweredOff,
			LastTransitionTime: metav1.NewTime(start.Add(-24 * time.Hour))}}
		return m
	}
	shuttingDown := func(start metav1.Time) *v1alpha1.Machine {
		m := wakingMachine("a")
		m.Status.State = stShuttingDown
		m.Status.ShutdownStartTime = &start
		return m
	}

	tests := []struct {
		name    string
		machine func(start metav1.Time) *v1alpha1.Machine
		node    *corev1.Node
		refuse  error // what the provider answers
		want    []v1alpha1.MachineState
		reason  string
		after   time.Duration // from the start to the failure
	}{
		{name: "PowerOnTimeout: the agent stayed down", machine: off, node: cutOffNode("a"), refuse: errAgentDown,
			want: []v1alpha1.MachineState{stOff, stFailed}, reason: reasonPowerOnTimeout, after: 30 * time.Minute},
		{name: "BootTimeout: the host never came up", machine: off, node: cutOffNode("a"),
			want: []v1alpha1.MachineState{stOff, stBooting, stFailed}, reason: reasonBootTimeout, after: 10 * time.Minute},
		{name: "ShutdownTimeout: wake-now was set during the power-off", machine: shuttingDown, node: upNode("a"),
			want: []v1alpha1.MachineState{stShuttingDown, stFailed}, reason: reasonShutdownTimeout, after: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now().Truncate(time.Second)
			tl := newTimelineAt(t, start, tt.machine(metav1.NewTime(start)), tt.node)
			tl.ignoresPowerOff = true
			p, _ := tl.machines.Registry.Get("wol")
			p.(*fakeProvider).powerOnErr = tt.refuse
			failures := 1
			tl.failPatch = func(obj client.Object) error {
				if m, ok := obj.(*v1alpha1.Machine); ok && !wakeRequested(m) && failures > 0 {
					failures--
					return errors.New("the API server is busy")
				}
				return nil
			}
			tl.run(6 * time.Hour)

			if got := tl.states("a"); !slices.Equal(got, tt.want) {
				t.Errorf("Machine states = %v, want %v", got, tt.want)
			}
			m := tl.machine(t, "a")
			if wakeRequested(m) || m.Status.BootStartTime != nil {
				t.Errorf("wake-now set = %v, bootStartTime = %v on the Failed Machine, want both gone", wakeRequested(m), m.Status.BootStartTime)
			}
			ready := condition(m, v1alpha1.ConditionReady)
			if ready == nil || ready.Reason != tt.reason {
				t.Fatalf("Ready = %+v, want reason %s", ready, tt.reason)
			}
			if got := ready.LastTransitionTime.Sub(start); got < tt.after || got > tt.after+time.Minute {
				t.Errorf("Ready turned False %s after the start, want about %s", got, tt.after)
			}
		})
	}
}

// TestFailedMachineDropsDrainNow: a drain-now set on a Failed Machine is refused
// with an Event, and does not drain the node when it comes up later.
func TestFailedMachineDropsDrainNow(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, drainPool(100*time.Hour, 300), failedMachine("a", reasonBootTimeout), cutOffNode("a"))
	tl.annotate(t, "a", v1alpha1.AnnotationDrainNow)
	tl.run(time.Minute)
	if events := drainEvents(tl.machineRec); !eventWith(events, corev1.EventTypeWarning, reasonDrainRefused) {
		t.Errorf("events = %q, want a Warning DrainRefused", events)
	}
	tl.setNode("a", corev1.ConditionTrue)
	tl.run(time.Hour)

	if want := []v1alpha1.MachineState{stFailed, stReady}; !slices.Equal(tl.states("a"), want) {
		t.Errorf("Machine states = %v, want %v", tl.states("a"), want)
	}
}

// TestCordonPlacedOnAFailedMachineStays: an operator lifts the cordon ONP left on
// a node that would not power off, and later cordons it for their own reasons.
// Waking the Machine must not take that second cordon for ONP's.
func TestCordonPlacedOnAFailedMachineStays(t *testing.T) {
	t.Parallel()

	node := upNode("a")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}
	tl := newTimeline(t, failedMachine("a", reasonShutdownTimeout), node)
	tl.run(time.Minute)
	for _, cordoned := range []bool{false, true} { // kubectl uncordon, later kubectl cordon
		tl.editNode("a", func(n *corev1.Node) { n.Spec.Unschedulable = cordoned })
		tl.run(time.Minute)
	}
	tl.annotate(t, "a", v1alpha1.AnnotationWakeNow)
	tl.run(time.Hour)

	if got := tl.machine(t, "a").Status.State; got != stReady {
		t.Fatalf("state = %q, want Ready", got)
	}
	if !tl.node(t, "a").Spec.Unschedulable {
		t.Error("the operator's cordon was lifted, want it kept")
	}
}

// TestRefusedTemplateKeepsMachineFailed: a Machine whose Node is up but refuses the
// pool's template stays Failed until the Node takes it.
func TestRefusedTemplateKeepsMachineFailed(t *testing.T) {
	t.Parallel()

	const label = "example.com/tier"
	// newRefused is such a Machine, with a counter of the attempts to apply the
	// template. The Node takes it once accept is called.
	newRefused := func(t *testing.T, reason string) (tl *timeline, attempts *int, accept func()) {
		pool := drainPool(100*time.Hour, 300)
		pool.Spec.Template.Labels = map[string]string{label: "gpu"}
		tl = newTimeline(t, pool, failedMachine("a", reason), upNode("a"))
		attempts = new(int)
		refuse := true
		tl.failPatch = func(obj client.Object) error {
			if n, ok := obj.(*corev1.Node); ok && n.Labels[label] != "" {
				*attempts++
				if refuse {
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Node").GroupKind(), n.Name, nil)
				}
			}
			return nil
		}
		return tl, attempts, func() { refuse = false }
	}

	for _, reason := range []string{reasonTemplateRejected, reasonBootTimeout} {
		t.Run("retried every minute without a status write, until accepted: "+reason, func(t *testing.T) {
			t.Parallel()
			tl, attempts, accept := newRefused(t, reason)
			before := tl.machine(t, "a").ResourceVersion
			tl.run(time.Hour)

			if got := tl.machine(t, "a").ResourceVersion; got != before {
				t.Errorf("Machine written while its Node refused the template (resourceVersion %s to %s)", before, got)
			}
			if *attempts < 60 || *attempts > 62 {
				t.Errorf("template tried %d times in an hour, want once a minute", *attempts)
			}
			warned := 0
			for _, e := range drainEvents(tl.machineRec) {
				if eventWith([]string{e}, corev1.EventTypeWarning, reasonTemplateRejected) {
					warned++
				}
			}
			if warned < 10 || warned > 13 {
				t.Errorf("%d TemplateRejected Events in an hour, want one every five minutes", warned)
			}

			accept()
			tl.run(5 * time.Minute)
			if got := tl.machine(t, "a").Status.State; got != stReady || tl.node(t, "a").Labels[label] != "gpu" {
				t.Errorf("after the Node took the template: state = %q, labels = %v, want Ready with the label", got, tl.node(t, "a").Labels)
			}
		})
	}

	t.Run("Off once its Node goes down", func(t *testing.T) {
		t.Parallel()
		tl, _, _ := newRefused(t, reasonTemplateRejected)
		tl.run(5 * time.Minute)
		tl.setNode("a", corev1.ConditionUnknown)
		tl.run(time.Hour)
		if want := []v1alpha1.MachineState{stFailed, stOff}; !slices.Equal(tl.states("a"), want) {
			t.Errorf("Machine states = %v, want %v", tl.states("a"), want)
		}
		wantNoTraceOfFailedWake(t, tl.machine(t, "a"))
	})

	t.Run("wake-now gives it one more try", func(t *testing.T) {
		t.Parallel()
		tl, _, _ := newRefused(t, reasonTemplateRejected)
		tl.run(5 * time.Minute)
		tl.annotate(t, "a", v1alpha1.AnnotationWakeNow)
		tl.run(time.Hour)
		if want := []v1alpha1.MachineState{stFailed, stOff, stFailed}; !slices.Equal(tl.states("a"), want) {
			t.Errorf("Machine states = %v, want %v", tl.states("a"), want)
		}
	})
}

// TestDecisionOnFailedLosesToNewerState: a reconcile that reads an old copy of the
// Machine from its cache decides nothing. The write fails with a Conflict, and the
// state the API server holds stays.
func TestDecisionOnFailedLosesToNewerState(t *testing.T) {
	t.Parallel()

	with := func(m *v1alpha1.Machine, key string) *v1alpha1.Machine {
		m.Annotations = map[string]string{key: "true"}
		return m
	}
	lostSince := metav1.NewTime(scaleUpBase.Add(-time.Hour))
	lost := failedMachine("a", reasonShutdownTimeout)
	lost.Status.NotReadySince = &lostSince
	booting := with(scaleMachine("a", sdLabels, "4", "8Gi", stBooting), v1alpha1.AnnotationWakeNow)
	booting.Status.BootStartTime = &lostSince

	tests := []struct {
		name   string
		cached *v1alpha1.Machine
		node   *corev1.Node // nil: gone
		stored v1alpha1.MachineState
	}{
		{name: "wake-now on a Failed Machine that is booting already",
			cached: with(failedMachine("a", reasonBootTimeout), v1alpha1.AnnotationWakeNow), stored: stBooting},
		{name: "a Node that came up, on a Machine that is Draining already",
			cached: failedMachine("a", reasonBootTimeout), node: upNode("a"), stored: stDraining},
		{name: "a drain-now to refuse, on a Machine that is Draining already",
			cached: with(failedMachine("a", reasonBootTimeout), v1alpha1.AnnotationDrainNow), node: upNode("a"), stored: stDraining},
		{name: "a lost Node, on a Machine that is Booting already",
			cached: lost, stored: stBooting},
		{name: "a drain timeout from 0.8.6, on a Machine that is Off already",
			cached: failedMachine("a", oldDrainTimeout), node: upNode("a"), stored: stOff},
		{name: "a boot that timed out, on a Machine that is Ready already",
			cached: booting, stored: stReady},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			objs := []client.Object{tt.cached}
			if tt.node != nil {
				objs = append(objs, tt.node)
			}
			f := newCapFixture(t, objs...)
			cached := f.machine(t, "a")
			newer := cached.DeepCopy()
			newer.Status.State = tt.stored
			if err := f.cl.Status().Update(context.Background(), newer); err != nil {
				t.Fatalf("store the newer state: %v", err)
			}
			f.machines.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if m, ok := obj.(*v1alpha1.Machine); ok {
						cached.DeepCopyInto(m)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			_, err := f.machines.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "a"}})
			if !apierrors.IsConflict(err) {
				t.Errorf("Reconcile error = %v, want a Conflict", err)
			}
			if got := f.machine(t, "a").Status.State; got != tt.stored {
				t.Errorf("state = %q, want the newer %q kept", got, tt.stored)
			}
		})
	}
}
