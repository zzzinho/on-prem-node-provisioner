package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

const (
	stOff          = v1alpha1.MachineStateOff
	stBooting      = v1alpha1.MachineStateBooting
	stReady        = v1alpha1.MachineStateReady
	stDraining     = v1alpha1.MachineStateDraining
	stShuttingDown = v1alpha1.MachineStateShuttingDown
	stFailed       = v1alpha1.MachineStateFailed
)

// timeline runs the Machine reconciler on Machine "a" for stretches of fake time.
// A write to the Machine or its Node brings the reconciler back, as its watches do.
type timeline struct {
	*capFixture
	t           *testing.T
	replay      *replay
	seenMachine *v1alpha1.Machine
	seenNode    *corev1.Node
	states      []v1alpha1.MachineState
}

func newTimeline(t *testing.T, objs ...client.Object) *timeline {
	t.Helper()
	tl := &timeline{capFixture: newCapFixture(t, objs...), t: t}
	tl.acceptPowerOn(t)
	// setCondition stamps from the wall clock, so the fake one starts there, in whole
	// seconds as stored times are.
	tl.clock.SetTime(time.Now().Truncate(time.Second))
	tl.replay = &replay{t: t, clock: tl.clock, after: tl.look}
	tl.look()
	return tl
}

// run lets d of fake time pass.
func (tl *timeline) run(d time.Duration) {
	tl.t.Helper()
	tl.look()
	tl.replay.runUntil(tl.clock.Now().Add(d))
}

func (tl *timeline) look() {
	tl.t.Helper()
	m, node := tl.machine(tl.t, "a"), tl.node()
	// The API server drops a write that changes nothing; the fake one only gives the
	// object a new resourceVersion.
	m.ResourceVersion = ""
	if node != nil {
		node.ResourceVersion = ""
	}
	if equality.Semantic.DeepEqual(m, tl.seenMachine) && equality.Semantic.DeepEqual(node, tl.seenNode) {
		return
	}
	tl.seenMachine, tl.seenNode = m, node
	tl.replay.enqueue(tl.machines, types.NamespacedName{Name: "a"})
	if n := len(tl.states); n == 0 || tl.states[n-1] != m.Status.State {
		tl.states = append(tl.states, m.Status.State)
	}
}

// node returns Node "a", or nil when it does not exist.
func (tl *timeline) node() *corev1.Node {
	tl.t.Helper()
	n, err := backingNode(context.Background(), tl.cl, "a")
	if err != nil {
		tl.t.Fatal(err)
	}
	return n
}

// setNode turns the Node's Ready condition to status now.
func (tl *timeline) setNode(status corev1.ConditionStatus) {
	tl.t.Helper()
	n := tl.node()
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(tl.clock.Now())}}
	if err := tl.cl.Status().Update(context.Background(), n); err != nil {
		tl.t.Fatalf("set node Ready=%s: %v", status, err)
	}
}

func (tl *timeline) comesUp()  { tl.setNode(corev1.ConditionTrue) }
func (tl *timeline) goesDown() { tl.setNode(corev1.ConditionUnknown) }

// annotate sets key=true on the Machine, as an operator does.
func (tl *timeline) annotate(key string) {
	tl.t.Helper()
	m := tl.machine(tl.t, "a")
	patch := client.MergeFrom(m.DeepCopy())
	m.Annotations = map[string]string{key: "true"}
	if err := tl.cl.Patch(context.Background(), m, patch); err != nil {
		tl.t.Fatalf("annotate with %s: %v", key, err)
	}
}

// refusePatches makes the API server answer the reconciler's patches with refuse.
func (tl *timeline) refusePatches(refuse func(client.Object) error) {
	tl.machines.Client = interceptor.NewClient(tl.cl.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if err := refuse(obj); err != nil {
				return err
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	})
}

func (tl *timeline) wantStates(want ...v1alpha1.MachineState) {
	tl.t.Helper()
	if !slices.Equal(tl.states, want) {
		tl.t.Errorf("Machine states = %v, want %v", tl.states, want)
	}
}

// oldDrainTimeout stands for the failure 0.8.6 and earlier recorded on a drain
// timeout: Failed, with Ready still True.
const oldDrainTimeout = "DrainTimeout"

// failedMachine is Machine "a", failed for reason a minute ago, with what 0.8.6
// left on such a Machine: the start of its boot, and the power-on failure that ended
// its retries.
func failedMachine(reason string) *v1alpha1.Machine {
	at := metav1.NewTime(time.Now().Truncate(time.Second).Add(-time.Minute))
	m := scaleMachine("a", sdLabels, "4", "8Gi", stFailed)
	ready := metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, LastTransitionTime: at}
	switch reason {
	case oldDrainTimeout:
		ready.Status, ready.Reason = metav1.ConditionTrue, reasonReady
	case reasonPowerOnTimeout:
		m.Status.Conditions = append(m.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionPowerOnSucceeded, Status: metav1.ConditionFalse, Reason: reason, LastTransitionTime: at})
	case reasonBootTimeout, reasonTemplateRejected:
		m.Status.BootStartTime = &at
	}
	m.Status.Conditions = append(m.Status.Conditions, ready)
	return m
}

// upNode and cutOffNode are the Node of a host that has been up, or NotReady,
// since an hour before its Machine failed.
func upNode() *corev1.Node {
	n := readyNode("a")
	n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	return n
}

func cutOffNode() *corev1.Node { return notReadyNodeSince("a", time.Now().Add(-time.Hour)) }

// wantNoTraceOfFailedWake checks that a Machine out of Failed kept neither the start
// of its failed boot nor its failed power-on.
func (tl *timeline) wantNoTraceOfFailedWake() {
	tl.t.Helper()
	m := tl.machine(tl.t, "a")
	if m.Status.BootStartTime != nil || meta.IsStatusConditionFalse(m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded) {
		tl.t.Errorf("%s Machine has bootStartTime = %v, conditions = %+v, want no trace of the failed wake", m.Status.State, m.Status.BootStartTime, m.Status.Conditions)
	}
}

// TestFailedMachineFollowsItsNode: a Failed Machine leaves the state by itself when
// its Node settles what the host is doing, and only then. The pool deletes the
// Nodes ONP powers off, and must not delete one here: nobody saw these hosts go off.
func TestFailedMachineFollowsItsNode(t *testing.T) {
	t.Parallel()

	cordoned := cutOffNode() // by the scale-down before the wake that failed
	cordoned.Spec.Unschedulable, cordoned.Annotations = true, map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}
	tests := []struct {
		name   string
		reason string
		node   *corev1.Node // when the Machine failed
		then   func(*timeline)
		want   []v1alpha1.MachineState
	}{
		{name: "a boot that ends after its timeout is back in service, without ONP's cordon",
			reason: reasonBootTimeout, node: cordoned, then: (*timeline).comesUp, want: []v1alpha1.MachineState{stFailed, stReady}},
		{name: "a host switched on by hand after its power-on kept failing is back in service",
			reason: reasonPowerOnTimeout, node: cutOffNode(), then: (*timeline).comesUp, want: []v1alpha1.MachineState{stFailed, stReady}},
		{name: "a host that never came up stays Failed, even with no Node left",
			reason: reasonBootTimeout, want: []v1alpha1.MachineState{stFailed}},
		{name: "a node that ignored its power-off stays Failed while it is up",
			reason: reasonShutdownTimeout, node: upNode(), want: []v1alpha1.MachineState{stFailed}},
		{name: "a node that goes down after its power-off timed out is Off",
			reason: reasonShutdownTimeout, node: upNode(), then: (*timeline).goesDown, want: []v1alpha1.MachineState{stFailed, stOff}},
		{name: "a node cut off before its power-off timed out may still run, and stays Failed",
			reason: reasonShutdownTimeout, node: cutOffNode(), want: []v1alpha1.MachineState{stFailed}},
		{name: "two short NotReady blips do not add up to a lost node",
			reason: reasonShutdownTimeout, node: upNode(), then: func(tl *timeline) {
				for range 2 {
					tl.goesDown()
					tl.run(40 * time.Second)
					tl.comesUp()
					tl.run(time.Minute)
				}
			}, want: []v1alpha1.MachineState{stFailed}},
		{name: "a node that refused the template and then went down is Off",
			reason: reasonTemplateRejected, node: cutOffNode(), want: []v1alpha1.MachineState{stFailed, stOff}},
		{name: "a drain timeout from 0.8.6 goes back to Ready, and from there to Off when the node has died",
			reason: oldDrainTimeout, node: cutOffNode(), want: []v1alpha1.MachineState{stFailed, stReady, stOff}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool := whenEmptyPool("edge", durPtr(time.Hour))
			pool.Spec.NodeRetention = v1alpha1.NodeRetentionDelete
			objs := []client.Object{pool, failedMachine(tt.reason)}
			if tt.node != nil {
				objs = append(objs, tt.node)
			}
			tl := newTimeline(t, objs...)
			tl.run(5 * time.Minute)
			if tt.then != nil {
				tt.then(tl)
			}
			tl.run(24 * time.Hour)

			tl.wantStates(tt.want...)
			if tt.node != nil && tl.node() == nil {
				t.Error("Node deleted, want it kept: its host may still be running")
			}
			if n := tl.node(); n != nil && n.Spec.Unschedulable {
				t.Error("Node still cordoned by ONP, want it uncordoned")
			}
			if tl.machine(t, "a").Status.State != stFailed {
				tl.wantNoTraceOfFailedWake()
			}
		})
	}
}

// TestWakeNowFreesAFailedMachine: wake-now brings a Machine out of any failure. A
// node that is up goes back into service as it is; any other host is powered on.
// Only the cordon ONP placed is lifted.
func TestWakeNowFreesAFailedMachine(t *testing.T) {
	t.Parallel()

	cordoned := func(annotations map[string]string) *corev1.Node {
		n := upNode()
		n.Spec.Unschedulable, n.Annotations = true, annotations
		return n
	}
	tests := []struct {
		name       string
		reason     string
		node       *corev1.Node
		want       []v1alpha1.MachineState
		wantCordon bool
	}{
		{name: "BootTimeout: the host is powered on again",
			reason: reasonBootTimeout, node: cutOffNode(), want: []v1alpha1.MachineState{stFailed, stOff, stBooting, stReady}},
		{name: "PowerOnTimeout: the host is powered on again",
			reason: reasonPowerOnTimeout, node: cutOffNode(), want: []v1alpha1.MachineState{stFailed, stOff, stBooting, stReady}},
		{name: "TemplateRejected: the node is taken as it is",
			reason: reasonTemplateRejected, node: upNode(), want: []v1alpha1.MachineState{stFailed, stOff, stReady}},
		{name: "ShutdownTimeout: the node is taken as it is, and uncordoned",
			reason: reasonShutdownTimeout, node: cordoned(map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}), want: []v1alpha1.MachineState{stFailed, stOff, stReady}},
		{name: "ShutdownTimeout: the cordon of an operator stays",
			reason: reasonShutdownTimeout, node: cordoned(nil), want: []v1alpha1.MachineState{stFailed, stOff, stReady}, wantCordon: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tl := newTimeline(t, failedMachine(tt.reason), tt.node)
			tl.annotate(v1alpha1.AnnotationWakeNow)
			tl.reconcileMachine(t, "a")
			tl.wantNoTraceOfFailedWake()
			tl.run(time.Minute)
			tl.comesUp()
			tl.run(time.Hour)

			tl.wantStates(tt.want...)
			if got := tl.node().Spec.Unschedulable; got != tt.wantCordon {
				t.Errorf("node cordoned = %v, want %v", got, tt.wantCordon)
			}
		})
	}
}

// TestFailureSpendsTheWakeRequest: the wake-now that led into a failure, or was set
// just before it, does not power the host on again afterwards. The failure is dated
// when it happened.
func TestFailureSpendsTheWakeRequest(t *testing.T) {
	t.Parallel()

	start := metav1.NewTime(time.Now().Truncate(time.Second))
	off := func() *v1alpha1.Machine {
		m := wakingMachine("a")
		m.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reasonPoweredOff,
			LastTransitionTime: metav1.NewTime(start.Add(-24 * time.Hour))}}
		return m
	}
	shuttingDown := wakingMachine("a")
	shuttingDown.Status.State, shuttingDown.Status.ShutdownStartTime = stShuttingDown, &start

	tests := []struct {
		reason  string
		machine *v1alpha1.Machine
		node    *corev1.Node
		refuse  error         // what the provider answers
		after   time.Duration // from the start to the failure
	}{
		{reason: reasonPowerOnTimeout, machine: off(), node: cutOffNode(), refuse: errAgentDown, after: 30 * time.Minute},
		{reason: reasonBootTimeout, machine: off(), node: cutOffNode(), after: 10 * time.Minute},
		{reason: reasonShutdownTimeout, machine: shuttingDown, node: upNode(), after: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			t.Parallel()
			tl := newTimeline(t, tt.machine, tt.node)
			p, _ := tl.machines.Registry.Get("wol")
			p.(*fakeProvider).powerOnErr = tt.refuse
			tl.run(time.Hour)

			m := tl.machine(t, "a")
			if m.Status.State != stFailed || wakeRequested(m) || m.Status.BootStartTime != nil {
				t.Errorf("state = %q, wake-now set = %v, bootStartTime = %v, want Failed with both gone", m.Status.State, wakeRequested(m), m.Status.BootStartTime)
			}
			ready := condition(m, v1alpha1.ConditionReady)
			if ready == nil || ready.Reason != tt.reason {
				t.Fatalf("Ready = %+v, want reason %s", ready, tt.reason)
			}
			if got := ready.LastTransitionTime.Sub(start.Time); got < tt.after || got > tt.after+time.Minute {
				t.Errorf("Ready turned False %s after the start, want about %s", got, tt.after)
			}
		})
	}
}

// TestUnremovedWakeRequestIsTriedOnce: when the API server refuses to remove the
// wake-now of a failed wake, the host is tried once more, not over and over.
func TestUnremovedWakeRequestIsTriedOnce(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, wakingMachine("a"), cutOffNode())
	refused := false
	tl.refusePatches(func(obj client.Object) error {
		if m, ok := obj.(*v1alpha1.Machine); ok && !wakeRequested(m) && !refused {
			refused = true
			return errors.New("the API server is busy")
		}
		return nil
	})
	tl.run(3 * time.Hour)

	tl.wantStates(stOff, stBooting, stFailed, stOff, stBooting, stFailed)
	if wakeRequested(tl.machine(t, "a")) {
		t.Error("wake-now still set, want it removed with the second failure")
	}
}

// TestFailedMachineDropsDrainNow: a drain-now set on a Failed Machine is refused
// with an Event, and does not drain the node when it comes up later.
func TestFailedMachineDropsDrainNow(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, failedMachine(reasonBootTimeout), cutOffNode())
	tl.annotate(v1alpha1.AnnotationDrainNow)
	tl.run(time.Minute)
	if events := drainEvents(tl.machineRec); !eventWith(events, corev1.EventTypeWarning, reasonDrainRefused) {
		t.Errorf("events = %q, want a Warning DrainRefused", events)
	}
	tl.comesUp()
	tl.run(time.Hour)
	tl.wantStates(stFailed, stReady)
}

// TestCordonPlacedOnAFailedMachineStays: an operator lifts the cordon ONP left on
// a node that would not power off, and later cordons it for their own reasons.
// Waking the Machine must not take that second cordon for ONP's.
func TestCordonPlacedOnAFailedMachineStays(t *testing.T) {
	t.Parallel()

	node := upNode()
	node.Annotations = map[string]string{v1alpha1.AnnotationCordonedByONP: "true"} // uncordoned by hand
	tl := newTimeline(t, failedMachine(reasonShutdownTimeout), node)
	tl.run(time.Minute)
	node = tl.node()
	node.Spec.Unschedulable = true
	if err := tl.cl.Update(context.Background(), node); err != nil {
		t.Fatalf("cordon node: %v", err)
	}
	tl.annotate(v1alpha1.AnnotationWakeNow)
	tl.run(time.Minute)

	tl.wantStates(stFailed, stOff, stReady)
	if !tl.node().Spec.Unschedulable {
		t.Error("the operator's cordon was lifted, want it kept")
	}
}

// TestRefusedTemplateKeepsMachineFailed: a Machine whose Node is up but refuses the
// pool's template stays Failed until the Node takes it. The refusal is reported every
// five minutes, not on every try.
func TestRefusedTemplateKeepsMachineFailed(t *testing.T) {
	t.Parallel()

	const label = "example.com/tier"
	pool := whenEmptyPool("edge", durPtr(time.Hour))
	pool.Spec.Template.Labels = map[string]string{label: "gpu"}
	tl := newTimeline(t, pool, failedMachine(reasonTemplateRejected), upNode())
	refuse, attempts := true, 0
	tl.refusePatches(func(obj client.Object) error {
		if _, ok := obj.(*corev1.Node); !ok || !refuse {
			return nil
		}
		attempts++
		return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Node").GroupKind(), "a", nil)
	})
	before := tl.machine(t, "a").ResourceVersion
	tl.run(time.Hour)

	if got := tl.machine(t, "a").ResourceVersion; got != before {
		t.Errorf("Machine written while its Node refused the template (resourceVersion %s to %s)", before, got)
	}
	if attempts < 60 || attempts > 62 {
		t.Errorf("template tried %d times in an hour, want once a minute", attempts)
	}
	if n := countEvents(drainEvents(tl.machineRec), corev1.EventTypeWarning, reasonTemplateRejected); n < 12 || n > 13 {
		t.Errorf("Warning TemplateRejected sent %d times in an hour, want once every five minutes", n)
	}

	refuse = false
	tl.run(time.Minute)
	tl.wantStates(stFailed, stReady)
	if got := tl.node().Labels[label]; got != "gpu" {
		t.Errorf("node label %s = %q, want the template's", label, got)
	}
}

// TestDecisionOnFailedLosesToNewerState: a reconcile that reads an old copy of the
// Machine from its cache decides nothing. The write fails with a Conflict, and the
// state the API server holds stays.
func TestDecisionOnFailedLosesToNewerState(t *testing.T) {
	t.Parallel()

	asked := func(m *v1alpha1.Machine, key string) *v1alpha1.Machine {
		m.Annotations = map[string]string{key: "true"}
		return m
	}
	longAgo := metav1.NewTime(scaleUpBase.Add(-time.Hour))
	lost := failedMachine(reasonShutdownTimeout)
	lost.Status.NotReadySince = &longAgo
	booting := wakingMachine("a")
	booting.Status.State, booting.Status.BootStartTime = stBooting, &longAgo

	tests := []struct {
		name   string
		cached *v1alpha1.Machine
		node   *corev1.Node // nil: gone
		stored v1alpha1.MachineState
	}{
		{name: "wake-now on a Failed Machine that is booting already",
			cached: asked(failedMachine(reasonBootTimeout), v1alpha1.AnnotationWakeNow), stored: stBooting},
		{name: "a Node that came up, on a Machine that is Draining already",
			cached: failedMachine(reasonBootTimeout), node: upNode(), stored: stDraining},
		{name: "a drain-now to refuse, on a Machine that is Draining already",
			cached: asked(failedMachine(reasonBootTimeout), v1alpha1.AnnotationDrainNow), node: upNode(), stored: stDraining},
		{name: "a lost Node, on a Machine that is Booting already",
			cached: lost, stored: stBooting},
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

// TestDrainTimeoutOnADeadNodeEndsOff: a node that dies while a drain is stuck does
// not leave its Machine stuck too. The drain times out to Ready, and the node loss
// then takes the Machine to Off.
func TestDrainTimeoutOnADeadNodeEndsOff(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, sdMachine("a", stReady, nil), upNode(), normalPod("stuck", "a"))
	tl.machines.Evict = func(context.Context, *corev1.Pod) error { return apierrors.NewTooManyRequests("disruption budget", 1) }
	tl.annotate(v1alpha1.AnnotationDrainNow)
	tl.run(time.Minute)
	tl.goesDown()
	tl.run(time.Hour)
	tl.wantStates(stReady, stDraining, stReady, stOff)
}
