package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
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

// timeline runs the Machine, scale-up and scale-down reconcilers over a
// capFixture for stretches of fake time, with any number of Machines, and plays
// the hosts, the shutdown-agent and the scheduler. A write to an object brings its
// reconcilers back, as their watches do, so a loop shows up as extra states.
// Machines and Nodes share their names. Every request the reconcilers made must be
// one the chart's ClusterRole grants.
type timeline struct {
	*capFixture
	t        *testing.T
	replay   *replay
	requests requestLog
	down     *ScaleDownReconciler

	// boots is how long after its power-on a host's Node turns Ready; a host not in
	// it is dead.
	boots map[string]time.Duration
	// ignoresPowerOff keeps hosts up when their Machine is ShuttingDown.
	ignoresPowerOff bool
	// failPatch, when set, may refuse a patch the reconcilers send.
	failPatch func(client.Object) error

	upAt  map[string]time.Time     // when a host that was powered on turns Ready
	seen  map[string]client.Object // each object at the last look
	steps map[string][]step
	maxUp int // most Nodes seen Ready at once
}

// step is a state a Machine entered, and when.
type step struct {
	state v1alpha1.MachineState
	at    time.Time
}

// newTimeline starts a timeline now: markReady stamps its condition from the wall
// clock, and a fake one far behind it would hold readySettle open.
func newTimeline(t *testing.T, objs ...client.Object) *timeline {
	t.Helper()
	return newTimelineAt(t, time.Now().Truncate(time.Second), objs...)
}

// newTimelineAt is newTimeline for objects dated from start, which must be about
// now, in whole seconds as stored times are.
func newTimelineAt(t *testing.T, start time.Time, objs ...client.Object) *timeline {
	t.Helper()
	f := newCapFixture(t, objs...)
	f.acceptPowerOn(t)
	f.clock.SetTime(start)
	// A full FakeRecorder blocks; a loop must fail the test, not hang it.
	f.machineRec, f.podRec = record.NewFakeRecorder(1<<16), record.NewFakeRecorder(1<<16)

	tl := &timeline{
		capFixture: f, t: t, replay: &replay{t: t, clock: f.clock},
		boots: map[string]time.Duration{}, upAt: map[string]time.Time{},
		seen: map[string]client.Object{}, steps: map[string][]step{},
	}
	server := interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if tl.failPatch != nil {
				if err := tl.failPatch(obj); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	})
	tl.requests = requestLog{t: t, raw: server, calls: map[apiCall]bool{}}
	cache := tl.requests.recording([]string{"list", "watch"}, []string{"list", "watch"})
	reader := tl.requests.recording([]string{"get"}, []string{"list"})
	f.machines.Client, f.machines.APIReader, f.machines.Recorder = cache, reader, f.machineRec
	f.scaleUp.Client, f.scaleUp.APIReader, f.scaleUp.Recorder = cache, reader, f.podRec
	tl.down = &ScaleDownReconciler{Client: cache, Scheme: f.cl.Scheme(), Recorder: f.machineRec, Clock: f.clock, APIReader: reader}
	tl.replay.after = tl.observe
	t.Cleanup(func() {
		if missing := tl.requests.ungranted(); len(missing) > 0 {
			t.Errorf("requests the chart's ClusterRole does not grant: %v", missing)
		}
	})
	return tl
}

// run lets d of fake time pass.
func (tl *timeline) run(d time.Duration) {
	tl.t.Helper()
	tl.observe()
	tl.replay.runUntil(tl.clock.Now().Add(d))
}

// states returns the states a Machine has been seen in, in order.
func (tl *timeline) states(name string) []v1alpha1.MachineState {
	var out []v1alpha1.MachineState
	for _, s := range tl.steps[name] {
		out = append(out, s.state)
	}
	return out
}

// entered returns when a Machine entered state, each time it did.
func (tl *timeline) entered(name string, state v1alpha1.MachineState) []time.Time {
	var at []time.Time
	for _, s := range tl.steps[name] {
		if s.state == state {
			at = append(at, s.at)
		}
	}
	return at
}

// observe looks at the cluster after each reconcile: it queues the reconcilers
// that watch what changed, and plays what happens outside ONP in answer.
func (tl *timeline) observe() {
	tl.t.Helper()
	ctx := context.Background()
	var machines v1alpha1.MachineList
	if err := tl.cl.List(ctx, &machines); err != nil {
		tl.t.Fatalf("list machines: %v", err)
	}
	for i := range machines.Items {
		m := &machines.Items[i]
		if !tl.changed("Machine", m) {
			continue
		}
		if s := tl.steps[m.Name]; len(s) == 0 || s[len(s)-1].state != m.Status.State {
			tl.steps[m.Name] = append(s, step{state: m.Status.State, at: tl.clock.Now()})
			tl.playHost(m)
		}
	}
	var nodes corev1.NodeList
	if err := tl.cl.List(ctx, &nodes); err != nil {
		tl.t.Fatalf("list nodes: %v", err)
	}
	up := 0
	for i := range nodes.Items {
		n := &nodes.Items[i]
		tl.changed("Node", n)
		if isNodeReady(n) {
			up++
			if !n.Spec.Unschedulable {
				tl.bindPod(n.Name)
			}
		}
	}
	tl.maxUp = max(tl.maxUp, up)
}

// changed reports whether obj differs from the last look, and if so queues the
// reconcilers that watch it. A write that changes nothing is no event: the API
// server drops it, where the fake one gives the object a new resourceVersion.
func (tl *timeline) changed(kind string, obj client.Object) bool {
	key := kind + "/" + obj.GetName()
	now := obj.DeepCopyObject().(client.Object)
	now.SetResourceVersion("")
	if equality.Semantic.DeepEqual(tl.seen[key], now) {
		return false
	}
	tl.seen[key] = now
	name := types.NamespacedName{Name: obj.GetName()}
	tl.replay.enqueue(tl.machines, name)
	tl.replay.enqueue(tl.down, name)
	return true
}

// playHost answers a power command: a host being booted turns Ready after its
// boot time, whatever its Machine is by then, and one being shut down goes off.
func (tl *timeline) playHost(m *v1alpha1.Machine) {
	switch m.Status.State {
	case stBooting:
		boot, alive := tl.boots[m.Name]
		if _, on := tl.upAt[m.Name]; alive && !on {
			tl.upAt[m.Name] = tl.clock.Now().Add(boot)
			tl.replay.enqueue(tl, types.NamespacedName{Name: m.Name})
		}
	case stShuttingDown:
		if !tl.ignoresPowerOff {
			delete(tl.upAt, m.Name)
			tl.setNode(m.Name, corev1.ConditionUnknown)
		}
	}
}

// Reconcile is a booting host: its kubelet reports Ready when the boot is done.
func (tl *timeline) Reconcile(_ context.Context, req reconcile.Request) (reconcile.Result, error) {
	at, on := tl.upAt[req.Name]
	if !on {
		return reconcile.Result{}, nil
	}
	if left := at.Sub(tl.clock.Now()); left > 0 {
		return reconcile.Result{RequeueAfter: left}, nil
	}
	tl.setNode(req.Name, corev1.ConditionTrue)
	return reconcile.Result{}, nil
}

// addPod creates the pending pod "p" and lets scale-up see it.
func (tl *timeline) addPod() {
	tl.t.Helper()
	if err := tl.cl.Create(context.Background(), pendingPod("1", "1Gi", true)); err != nil {
		tl.t.Fatalf("create pod: %v", err)
	}
	tl.replay.enqueue(tl.scaleUp, types.NamespacedName{Namespace: "default", Name: "p"})
}

// deletePod removes the pod "p", as when its work ends.
func (tl *timeline) deletePod() {
	tl.t.Helper()
	var pod corev1.Pod
	if err := tl.cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "p"}, &pod); err != nil {
		tl.t.Fatalf("get pod: %v", err)
	}
	if err := tl.cl.Delete(context.Background(), &pod); err != nil {
		tl.t.Fatalf("delete pod: %v", err)
	}
	tl.replay.enqueue(tl.down, types.NamespacedName{Name: pod.Spec.NodeName})
}

// bindPod is the scheduler placing the pending pod "p", if there is one, on node.
func (tl *timeline) bindPod(node string) {
	tl.t.Helper()
	ctx := context.Background()
	var pod corev1.Pod
	err := tl.cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: "p"}, &pod)
	if err != nil || pod.Spec.NodeName != "" {
		return
	}
	pod.Spec.NodeName = node
	if err := tl.cl.Update(ctx, &pod); err != nil {
		tl.t.Fatalf("bind pod to %q: %v", node, err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	if err := tl.cl.Status().Update(ctx, &pod); err != nil {
		tl.t.Fatalf("run pod: %v", err)
	}
}

// setNode turns a Node's Ready condition to status now, as its kubelet or the node
// controller reports it, creating the Node if it is gone.
func (tl *timeline) setNode(name string, status corev1.ConditionStatus) {
	tl.t.Helper()
	ctx := context.Background()
	node := tl.node(tl.t, name)
	if node == nil {
		node = notReadyNode(name)
		if err := tl.cl.Create(ctx, node); err != nil {
			tl.t.Fatalf("create node %q: %v", name, err)
		}
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(tl.clock.Now())}}
	if err := tl.cl.Status().Update(ctx, node); err != nil {
		tl.t.Fatalf("set node %q Ready=%s: %v", name, status, err)
	}
}

// editNode changes a Node by hand, as an operator does.
func (tl *timeline) editNode(name string, edit func(*corev1.Node)) {
	tl.t.Helper()
	node := tl.node(tl.t, name)
	edit(node)
	if err := tl.cl.Update(context.Background(), node); err != nil {
		tl.t.Fatalf("edit node %q: %v", name, err)
	}
}

// annotate sets key=true on a Machine, as an operator does.
func (f *capFixture) annotate(t *testing.T, name, key string) {
	t.Helper()
	m := f.machine(t, name)
	patch := client.MergeFrom(m.DeepCopy())
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations[key] = "true"
	if err := f.cl.Patch(context.Background(), m, patch); err != nil {
		t.Fatalf("annotate machine %q with %s: %v", name, key, err)
	}
}

// node returns the named Node, or nil when it does not exist.
func (f *capFixture) node(t *testing.T, name string) *corev1.Node {
	t.Helper()
	node, err := backingNode(context.Background(), f.cl, name)
	if err != nil {
		t.Fatal(err)
	}
	return node
}
