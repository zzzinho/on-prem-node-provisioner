package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/power"
)

// errAgentDown is the power-on error the tests inject: the wol-agent cannot be
// reached, so every wake attempt fails at the provider.
var errAgentDown = errors.New("wol-agent unreachable")

// capFixture runs the Machine and scale-up reconcilers against one cluster and
// one clock, so a test can follow a failing wake from the Machine's side to the
// pool's maxNodes cap and the next wake.
type capFixture struct {
	cl         client.Client
	clock      *clocktesting.FakeClock
	machines   *MachineReconciler
	scaleUp    *ScaleUpReconciler
	machineRec *record.FakeRecorder
	podRec     *record.FakeRecorder
}

func newCapFixture(t *testing.T, objs ...client.Object) *capFixture {
	t.Helper()
	cl := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha1.Machine{}, &v1alpha1.NodePool{}).
		WithIndex(&corev1.Pod{}, IndexPodNodeName, func(o client.Object) []string {
			pod, ok := o.(*corev1.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		WithIndex(&v1alpha1.Machine{}, IndexMachineNodeName, func(o client.Object) []string {
			m, ok := o.(*v1alpha1.Machine)
			if !ok || m.Spec.NodeName == "" {
				return nil
			}
			return []string{m.Spec.NodeName}
		}).
		WithObjects(objs...).
		Build()
	registry := power.NewRegistry()
	if err := registry.Register(&fakeProvider{powerOnErr: errAgentDown}); err != nil {
		t.Fatalf("register provider: %v", err)
	}
	clk := clocktesting.NewFakeClock(scaleUpBase)
	f := &capFixture{
		cl:         cl,
		clock:      clk,
		machineRec: record.NewFakeRecorder(256),
		podRec:     record.NewFakeRecorder(256),
	}
	f.machines = &MachineReconciler{
		Client:              cl,
		Scheme:              cl.Scheme(),
		Registry:            registry,
		BootTimeout:         10 * time.Minute,
		PowerOnRetryTimeout: 30 * time.Minute,
		ShutdownTimeout:     5 * time.Minute,
		NodeLossGracePeriod: time.Minute,
		Recorder:            f.machineRec,
		Clock:               clk,
		APIReader:           cl,
	}
	f.scaleUp = &ScaleUpReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: f.podRec, Clock: clk, APIReader: cl, BootTimeout: 10 * time.Minute}
	return f
}

// reconcileMachine runs one Machine reconcile. A returned error is only logged:
// the controller retries either way, and what the operator sees is the Machine.
func (f *capFixture) reconcileMachine(t *testing.T, name string) {
	t.Helper()
	if _, err := f.machines.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: name},
	}); err != nil {
		t.Logf("machine reconcile %q: %v", name, err)
	}
}

func (f *capFixture) reconcilePod(t *testing.T) reconcile.Result {
	t.Helper()
	res, err := f.scaleUp.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "p"},
	})
	if err != nil {
		t.Fatalf("scale-up reconcile: %v", err)
	}
	return res
}

// setNodeReady flips a Node's Ready condition to True, as its kubelet reports
// once the host has booted.
func (f *capFixture) setNodeReady(t *testing.T, name string) {
	t.Helper()
	// The fake client serves Node status as a subresource; replace the object.
	if err := f.cl.Delete(context.Background(), notReadyNode(name)); err != nil {
		t.Fatalf("delete node %q: %v", name, err)
	}
	if err := f.cl.Create(context.Background(), readyNode(name)); err != nil {
		t.Fatalf("create node %q: %v", name, err)
	}
}

// acceptPowerOn makes the provider accept every power-on from now on, as a
// healthy wol-agent does.
func (f *capFixture) acceptPowerOn(t *testing.T) {
	t.Helper()
	p, _ := f.machines.Registry.Get("wol")
	p.(*fakeProvider).powerOnErr = nil
}

// failPastRetryTimeout drives a waking Machine's failing power-on past the retry
// timeout, so it ends Failed with its wake-now gone.
func (f *capFixture) failPastRetryTimeout(t *testing.T, name string) {
	t.Helper()
	f.reconcileMachine(t, name)
	f.clock.Step(30 * time.Minute)
	f.reconcileMachine(t, name)
	if m := f.machine(t, name); m.Status.State != v1alpha1.MachineStateFailed || wakeRequested(m) {
		t.Fatalf("after the retry timeout: state=%q wake-now=%v, want Failed without wake-now", m.Status.State, wakeRequested(m))
	}
}

func (f *capFixture) machine(t *testing.T, name string) *v1alpha1.Machine {
	t.Helper()
	var m v1alpha1.Machine
	if err := f.cl.Get(context.Background(), types.NamespacedName{Name: name}, &m); err != nil {
		t.Fatalf("get machine %q: %v", name, err)
	}
	return &m
}

// drainEvents returns every Event recorded so far and empties the recorder.
func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func eventWith(events []string, parts ...string) bool {
	return countEvents(events, parts...) > 0
}

// countEvents counts the Events that contain every one of parts.
func countEvents(events []string, parts ...string) int {
	n := 0
	for _, e := range events {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(e, p) }) {
			n++
		}
	}
	return n
}

// wakingMachine is an Off pool member already asked to wake, as scale-up leaves it.
func wakingMachine(name string) *v1alpha1.Machine {
	m := scaleMachine(name, map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff)
	m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
	return m
}

// TestPowerOnFailingPastRetryTimeoutFreesPoolSlot follows a wake whose power-on
// keeps erroring in a pool capped at one node. While it is retried it holds the
// slot, and the pending pod's ScaleUpBlocked Event names it; once the retry
// timeout passes the Machine is Failed, its wake-now is gone, and scale-up wakes
// the healthy Machine instead — never both at once.
func TestPowerOnFailingPastRetryTimeoutFreesPoolSlot(t *testing.T) {
	t.Parallel()

	f := newCapFixture(t,
		gpuPoolWithGuards(int32Ptr(1), nil, nil),
		pendingPod("1", "1Gi", true),
		wakingMachine("failing"),
		notReadyNode("failing"),
		scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
	)

	f.reconcileMachine(t, "failing")
	f.reconcilePod(t)
	if woken := wokenMachines(t, f.cl); woken["idle"] {
		t.Fatal("idle woken while failing still retries its wake; maxNodes=1 would be exceeded if the agent recovers")
	}
	if events := drainEvents(f.podRec); !eventWith(events, reasonScaleUpBlocked, "Machine(s) failing") {
		t.Errorf("pod events = %q, want a %s naming Machine \"failing\" as the slot holder", events, reasonScaleUpBlocked)
	}

	f.clock.Step(29 * time.Minute)
	f.reconcileMachine(t, "failing")
	if m := f.machine(t, "failing"); m.Status.State != v1alpha1.MachineStateOff || !wakeRequested(m) {
		t.Fatalf("inside the retry timeout: state=%q wake-now=%v, want Off with wake-now kept", m.Status.State, wakeRequested(m))
	}

	f.clock.Step(time.Minute)
	f.reconcileMachine(t, "failing")
	m := f.machine(t, "failing")
	if m.Status.State != v1alpha1.MachineStateFailed {
		t.Fatalf("after the retry timeout: state = %q, want %q", m.Status.State, v1alpha1.MachineStateFailed)
	}
	if wakeRequested(m) {
		t.Error("wake-now kept on the Failed Machine, want removed")
	}
	ready := condition(m, v1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "PowerOnTimeout" {
		t.Errorf("Ready condition = %+v, want False/PowerOnTimeout", ready)
	}
	if !strings.Contains(ready.Message, errAgentDown.Error()) {
		t.Errorf("Ready message = %q, want the last power-on error in it", ready.Message)
	}
	if events := drainEvents(f.machineRec); !eventWith(events, corev1.EventTypeWarning, "PowerOnTimeout") {
		t.Errorf("machine events = %q, want a Warning PowerOnTimeout", events)
	}

	// The last power-on may still have landed; the slot frees once a boot that
	// began then would have had its boot timeout, and the pod is told so.
	drainEvents(f.podRec)
	f.reconcilePod(t)
	frees := scaleUpBase.Add(40 * time.Minute).Format(time.RFC3339)
	if events := drainEvents(f.podRec); !eventWith(events, reasonScaleUpBlocked, `"failing"`, frees) {
		t.Errorf("pod events = %q, want a %s naming Machine \"failing\" and %s", events, reasonScaleUpBlocked, frees)
	}
	f.clock.Step(10 * time.Minute)
	f.reconcilePod(t)
	woken := wokenMachines(t, f.cl)
	if !woken["idle"] || woken["failing"] {
		t.Errorf("woken = %v, want only idle", woken)
	}
}

// TestPowerOnRetryTimeoutCountsFromThisWake: the retry timeout runs from the
// first failure of the current wake, not from a failure left by an earlier one.
// Each case ends an earlier failing wake in a different way, waits an hour, asks
// for a new wake whose power-on fails once, and expects it to be retried, not
// failed on the spot.
func TestPowerOnRetryTimeoutCountsFromThisWake(t *testing.T) {
	t.Parallel()

	setWake := func(t *testing.T, f *reconcilerFixture, on bool) {
		t.Helper()
		m := f.getMachine(t)
		if on {
			m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
		} else {
			delete(m.Annotations, v1alpha1.AnnotationWakeNow)
		}
		if err := f.cl.Update(context.Background(), m); err != nil {
			t.Fatalf("update machine annotations: %v", err)
		}
	}
	setState := func(t *testing.T, f *reconcilerFixture, state v1alpha1.MachineState) {
		t.Helper()
		m := f.getMachine(t)
		m.Status.State = state
		if err := f.cl.Status().Update(context.Background(), m); err != nil {
			t.Fatalf("update machine state: %v", err)
		}
	}
	reconcileTolerant := func(f *reconcilerFixture) {
		_, _ = f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node-a"}})
	}

	tests := []struct {
		name string
		// endEarlierWake starts a failing wake on node-a and ends it, leaving the
		// Machine Off with no wake-now.
		endEarlierWake func(t *testing.T, f *reconcilerFixture)
	}{
		{
			name: "earlier wake timed out and an operator returned the Machine to Off",
			endEarlierWake: func(t *testing.T, f *reconcilerFixture) {
				reconcileTolerant(f)
				f.clock.Step(31 * time.Minute)
				reconcileTolerant(f)
				if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateFailed {
					t.Fatalf("earlier wake: state = %q, want Failed", got)
				}
				setState(t, f, v1alpha1.MachineStateOff)
			},
		},
		{
			name: "earlier wake was withdrawn while it was failing",
			endEarlierWake: func(t *testing.T, f *reconcilerFixture) {
				reconcileTolerant(f)
				setWake(t, f, false)
				reconcileTolerant(f)
			},
		},
		{
			name: "node came up by hand while the earlier wake was failing",
			endEarlierWake: func(t *testing.T, f *reconcilerFixture) {
				reconcileTolerant(f)
				if err := f.cl.Create(context.Background(), readyNode("node-a")); err != nil {
					t.Fatalf("create node: %v", err)
				}
				reconcileTolerant(f)
				if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
					t.Fatalf("earlier wake: state = %q, want Ready (adopted)", got)
				}
				node := notReadyNode("node-a")
				if err := f.cl.Delete(context.Background(), node); err != nil {
					t.Fatalf("delete node: %v", err)
				}
				setState(t, f, v1alpha1.MachineStateOff)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t, machine(v1alpha1.MachineStateOff, map[string]string{
				v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue,
			}))
			f.r.Recorder = record.NewFakeRecorder(256)
			f.provider.powerOnErr = errAgentDown

			tt.endEarlierWake(t, f)

			f.clock.Step(time.Hour)
			setWake(t, f, true)
			reconcileTolerant(f)

			m := f.getMachine(t)
			if m.Status.State != v1alpha1.MachineStateOff || !wakeRequested(m) {
				t.Fatalf("first failure of a new wake: state=%q wake-now=%v, want Off with wake-now kept (retried)", m.Status.State, wakeRequested(m))
			}
			c := condition(m, v1alpha1.ConditionPowerOnSucceeded)
			if c == nil || c.Status != metav1.ConditionFalse || !c.LastTransitionTime.Time.Equal(f.clock.Now().Truncate(time.Second)) {
				t.Errorf("PowerOnSucceeded = %+v, want False since now (%s)", c, f.clock.Now())
			}
		})
	}
}

// TestPowerOnRetryTimeoutIsJudgedOnTime: a failing wake is re-tried on a short
// cadence and re-checked exactly when the timeout runs out, so the Machine is
// failed then rather than whenever an exponential backoff next fires.
func TestPowerOnRetryTimeoutIsJudgedOnTime(t *testing.T) {
	t.Parallel()

	f := newFixture(t, machine(v1alpha1.MachineStateOff, map[string]string{
		v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue,
	}))
	f.r.Recorder = record.NewFakeRecorder(256)
	f.provider.powerOnErr = errAgentDown
	// Status times are stored to the second; start on one so the 10s below is exact.
	f.clock.SetTime(scaleUpBase)

	reconcileOnce := func() reconcile.Result {
		res, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node-a"}})
		if err != nil {
			t.Fatalf("Reconcile() error = %v, want nil (the retry is scheduled, not left to error backoff)", err)
		}
		return res
	}

	res := reconcileOnce()
	if res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Errorf("first failure: RequeueAfter = %v, want a short retry (0 < d <= 1m)", res.RequeueAfter)
	}

	f.clock.Step(30*time.Minute - 10*time.Second)
	if res := reconcileOnce(); res.RequeueAfter != 10*time.Second {
		t.Errorf("10s before the timeout: RequeueAfter = %v, want 10s", res.RequeueAfter)
	}

	f.clock.Step(10 * time.Second)
	reconcileOnce()
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateFailed {
		t.Errorf("at the timeout: state = %q, want Failed", got)
	}
}

// TestPowerOnRetryExpired pins which PowerOnSucceeded states count as a wake
// that has kept failing for the whole timeout.
func TestPowerOnRetryExpired(t *testing.T) {
	t.Parallel()

	const timeout = 30 * time.Minute
	now := scaleUpBase
	withCondition := func(status metav1.ConditionStatus, reason string, since time.Time) *v1alpha1.Machine {
		m := machine(v1alpha1.MachineStateOff, nil)
		m.Status.Conditions = []metav1.Condition{{
			Type: v1alpha1.ConditionPowerOnSucceeded, Status: status,
			Reason: reason, LastTransitionTime: metav1.NewTime(since),
		}}
		return m
	}

	tests := []struct {
		name string
		m    *v1alpha1.Machine
		want bool
	}{
		{"no power-on yet", machine(v1alpha1.MachineStateOff, nil), false},
		{"failing for less than the timeout", withCondition(metav1.ConditionFalse, reasonPowerOnFailed, now.Add(-timeout+time.Second)), false},
		{"failing for exactly the timeout", withCondition(metav1.ConditionFalse, reasonPowerOnFailed, now.Add(-timeout)), true},
		{"failing for longer than the timeout", withCondition(metav1.ConditionFalse, reasonPowerOnFailed, now.Add(-2*timeout)), true},
		{"last power-on accepted long ago", withCondition(metav1.ConditionTrue, reasonWaking, now.Add(-2*timeout)), false},
		{"earlier wake already failed on the timeout", withCondition(metav1.ConditionFalse, reasonPowerOnTimeout, now.Add(-2*timeout)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := powerOnRetryExpired(tt.m, now, timeout); got != tt.want {
				t.Errorf("powerOnRetryExpired() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPowerOnTimeoutHoldsSlotForBootTimeout: a power-on that answered with an
// error may still have been sent (the agent broadcast the packet and the reply
// timed out) or the host was switched on by hand, so a Machine failed on the
// retry timeout keeps its maxNodes slot for one boot timeout, Node Ready or not.
// Freeing it at once would let scale-up wake another Machine and the late node
// make two in a pool capped at one.
func TestPowerOnTimeoutHoldsSlotForBootTimeout(t *testing.T) {
	t.Parallel()

	newFailed := func(t *testing.T) *capFixture {
		t.Helper()
		f := newCapFixture(t,
			gpuPoolWithGuards(int32Ptr(1), nil, nil),
			pendingPod("1", "1Gi", true),
			wakingMachine("failing"),
			notReadyNode("failing"),
			scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
			notReadyNode("idle"),
		)
		f.failPastRetryTimeout(t, "failing")
		return f
	}

	t.Run("slot frees when the boot timeout runs out, and the pod is requeued for then", func(t *testing.T) {
		t.Parallel()
		f := newFailed(t)

		f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatal("idle woken right after failing was Failed, want the slot held for the boot timeout")
		}

		f.clock.Step(10*time.Minute - 10*time.Second)
		res := f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatal("idle woken 10s before the boot timeout ran out")
		}
		if res.RequeueAfter != 10*time.Second {
			t.Errorf("10s before the slot frees: RequeueAfter = %v, want 10s", res.RequeueAfter)
		}

		f.clock.Step(10 * time.Second)
		f.reconcilePod(t)
		if !wokenMachines(t, f.cl)["idle"] {
			t.Error("idle not woken once the boot timeout ran out")
		}
	})

	t.Run("node that comes up inside the window keeps the one slot", func(t *testing.T) {
		t.Parallel()
		f := newFailed(t)

		f.clock.Step(5 * time.Minute)
		f.reconcilePod(t)
		f.setNodeReady(t, "failing")
		f.reconcileMachine(t, "failing")
		f.reconcilePod(t)
		f.clock.Step(time.Hour)
		f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Error("idle woken while failing's node is up, want maxNodes=1 kept")
		}
	})
}

// TestFailingMachineHoldsSlotAtEveryWrite: another pod may be reconciled between any
// two writes that fail a Machine, or after one of them is refused. The pool is capped
// at one, and the other Machine must stay off at each of those moments.
func TestFailingMachineHoldsSlotAtEveryWrite(t *testing.T) {
	t.Parallel()

	const label = "example.com/tier"
	powerOnExpired := func(t *testing.T, f *capFixture) {
		f.reconcileMachine(t, "failing")
		f.clock.Step(30 * time.Minute)
	}
	tests := []struct {
		name   string
		node   *corev1.Node
		before func(*testing.T, *capFixture)
	}{
		{name: "the power-on retry timeout runs out", node: notReadyNode("failing"), before: powerOnExpired},
		{name: "a node taken as it is refuses the template", node: readyNode("failing"), before: func(*testing.T, *capFixture) {}},
	}
	const none, status, removal = "no write", "the status", "the removal of wake-now"
	for _, tt := range tests {
		for _, refused := range []string{none, status, removal} {
			t.Run(tt.name+", "+refused+" refused", func(t *testing.T) {
				t.Parallel()
				pool := gpuPoolWithGuards(int32Ptr(1), nil, nil)
				pool.Spec.Template.Labels = map[string]string{label: "gpu"}
				// idle is the smaller one, so scale-up prefers it the moment the slot is free.
				f := newCapFixture(t, pool, pendingPod("1", "1Gi", true), wakingMachine("failing"), tt.node.DeepCopy(),
					scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "2", "4Gi", v1alpha1.MachineStateOff), notReadyNode("idle"))
				tt.before(t, f)
				writes := map[string]int{}
				busy := func(write string) error {
					if writes[write]++; write == refused && writes[write] == 1 {
						return errors.New("the API server is busy")
					}
					return nil
				}
				f.machines.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						defer f.reconcilePod(t)
						if err := busy(status); err != nil {
							return err
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
						defer f.reconcilePod(t)
						if n, ok := obj.(*corev1.Node); ok && n.Labels[label] != "" {
							return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Node").GroupKind(), n.Name, nil)
						}
						if m, ok := obj.(*v1alpha1.Machine); ok && !wakeRequested(m) {
							if err := busy(removal); err != nil {
								return err
							}
						}
						return c.Patch(ctx, obj, p, opts...)
					},
				})
				f.reconcileMachine(t, "failing")
				f.reconcileMachine(t, "failing")
				f.reconcilePod(t)
				if writes[status] == 0 || writes[removal] == 0 {
					t.Fatalf("writes = %v, want the failure written and wake-now removed", writes)
				}
				if wokenMachines(t, f.cl)["idle"] {
					t.Error("idle woken while failing is on its way to Failed, want maxNodes=1 kept")
				}
			})
		}
	}
}

// TestPowerOnRecoveringBeforeRetryTimeoutKeepsSlot: the agent comes back one
// retry before the timeout. The wake goes on to Booting and is never failed,
// and the other Machine is never woken in the meantime.
func TestPowerOnRecoveringBeforeRetryTimeoutKeepsSlot(t *testing.T) {
	t.Parallel()

	f := newCapFixture(t,
		gpuPoolWithGuards(int32Ptr(1), nil, nil),
		pendingPod("1", "1Gi", true),
		wakingMachine("failing"),
		notReadyNode("failing"),
		scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
		notReadyNode("idle"),
	)
	for i := 0; i < 119; i++ { // 15s retries up to 29m45s
		f.reconcileMachine(t, "failing")
		f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatalf("idle woken at retry %d while failing still retries", i)
		}
		f.clock.Step(15 * time.Second)
	}
	f.acceptPowerOn(t)
	f.reconcileMachine(t, "failing")
	if got := f.machine(t, "failing").Status.State; got != v1alpha1.MachineStateBooting {
		t.Fatalf("after the agent recovered: state = %q, want Booting", got)
	}
	f.clock.Step(time.Minute)
	f.reconcilePod(t)
	if wokenMachines(t, f.cl)["idle"] {
		t.Error("idle woken while failing is Booting")
	}
}

// TestOffTransitionClosesPowerOnFailure: a failed power-on left on a Machine whose
// node then ran is closed when the Machine goes Off, so the next wake gets its own
// retry timeout instead of failing on its first transient error.
func TestOffTransitionClosesPowerOnFailure(t *testing.T) {
	t.Parallel()

	stale := []metav1.Condition{{
		Type: v1alpha1.ConditionPowerOnSucceeded, Status: metav1.ConditionFalse,
		Reason: reasonPowerOnFailed, Message: "old failure",
		LastTransitionTime: metav1.NewTime(scaleUpBase.Add(-48 * time.Hour)),
	}}

	tests := []struct {
		name string
		// setup returns the Machine and its Node, and goOff drives it to Off.
		setup func() (*v1alpha1.Machine, *corev1.Node)
		goOff func(t *testing.T, f *capFixture)
	}{
		{
			name: "a node that came up by hand, refused the template and was lost",
			setup: func() (*v1alpha1.Machine, *corev1.Node) {
				m := scaleMachine("m", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateFailed)
				m.Status.Conditions = append([]metav1.Condition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
					Reason: reasonTemplateRejected, LastTransitionTime: metav1.NewTime(scaleUpBase.Add(-time.Hour))}}, stale...)
				return m, notReadyNode("m")
			},
			goOff: func(t *testing.T, f *capFixture) {
				f.reconcileMachine(t, "m") // anchors NotReadySince
				f.clock.Step(2 * time.Minute)
				f.reconcileMachine(t, "m")
			},
		},
		{
			name: "a node ONP powered off",
			setup: func() (*v1alpha1.Machine, *corev1.Node) {
				m := scaleMachine("m", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateShuttingDown)
				m.Status.Conditions = append([]metav1.Condition(nil), stale...)
				start := metav1.NewTime(scaleUpBase.Add(-time.Minute))
				m.Status.ShutdownStartTime = &start
				node := notReadyNode("m")
				node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(scaleUpBase)
				return m, node
			},
			goOff: func(t *testing.T, f *capFixture) {
				f.reconcileMachine(t, "m")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, node := tt.setup()
			f := newCapFixture(t, gpuPoolWithGuards(int32Ptr(1), nil, nil), m, node)

			tt.goOff(t, f)
			got := f.machine(t, "m")
			if got.Status.State != v1alpha1.MachineStateOff {
				t.Fatalf("state = %q, want Off", got.Status.State)
			}
			if _, open := powerOnFailingSince(got); open {
				t.Errorf("PowerOnSucceeded = %+v after going Off, want the old failure closed", condition(got, v1alpha1.ConditionPowerOnSucceeded))
			}

			got.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
			if err := f.cl.Update(context.Background(), got); err != nil {
				t.Fatalf("set wake-now: %v", err)
			}
			f.reconcileMachine(t, "m")
			if got := f.machine(t, "m"); got.Status.State != v1alpha1.MachineStateOff || !wakeRequested(got) {
				t.Errorf("first failure of the new wake: state=%q wake-now=%v, want Off with wake-now kept (retried)", got.Status.State, wakeRequested(got))
			}
		})
	}
}
