package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/metrics"
)

const (
	drainIdle   = 5 * time.Minute // the pool's consolidateAfter
	drainBudget = time.Minute     // the pool's drain.timeoutSeconds
)

// drainRun is a timeline that runs the scale-down reconciler beside the Machine one,
// on Machine "a" of a WhenEmpty pool. An evicted pod is gone at once.
type drainRun struct {
	*timeline
	scaleDown *ScaleDownReconciler
	evicted   []string
	// writes counts the writes the reconcilers made; onWrite, when set, is asked to
	// carry out the nth.
	writes  int
	onWrite func(n int, do func() error) error
	// once runs after a reconcile, until it reports that it is done.
	once func(m *v1alpha1.Machine, node *corev1.Node) bool
}

func newDrainRun(t *testing.T, force bool, objs ...client.Object) *drainRun {
	t.Helper()
	after, budget := drainIdle, int32(drainBudget.Seconds())
	pool := whenEmptyPool("edge", &after)
	pool.Spec.Drain = v1alpha1.DrainSpec{Force: force, TimeoutSeconds: &budget}
	r := &drainRun{timeline: newTimeline(t, append(objs, pool)...)}

	write := func(do func() error) error {
		r.writes++
		if r.onWrite == nil {
			return do()
		}
		return r.onWrite(r.writes, do)
	}
	cl := interceptor.NewClient(r.cl.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			return write(func() error { return c.Patch(ctx, obj, p, opts...) })
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return write(func() error { return c.SubResource(sub).Update(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			return write(func() error { return c.SubResource(sub).Patch(ctx, obj, p, opts...) })
		},
	})
	r.machines.Client = cl
	r.machines.Evict = func(ctx context.Context, pod *corev1.Pod) error {
		r.evicted = append(r.evicted, pod.Name)
		return client.IgnoreNotFound(r.cl.Delete(ctx, pod.DeepCopy()))
	}
	r.scaleDown = &ScaleDownReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: r.machineRec, Clock: r.clock, APIReader: r.cl}
	// Any reconcile may have changed something either reconciler watches.
	r.replay.after = func() {
		seen := r.seenMachine
		if r.once != nil && r.once(r.machine(t, "a"), r.node()) {
			r.once = nil
		}
		r.look()
		if r.seenMachine != seen {
			r.replay.enqueue(r.scaleDown, types.NamespacedName{Name: "a"})
		}
	}
	r.replay.enqueue(r.scaleDown, types.NamespacedName{Name: "a"})
	return r
}

// idleMachine is Machine "a", Ready on a node that has been empty for longer than
// consolidateAfter: the next look of scale-down picks it.
func idleMachine() *v1alpha1.Machine {
	since := time.Now().Add(-time.Hour)
	return sdMachine("a", stReady, &since)
}

// drainingMachine is Machine "a", its drain started since ago for by; "" is a status
// edited by hand, which does not say.
func drainingMachine(by string, since time.Duration) *v1alpha1.Machine {
	m := idleMachine()
	start := metav1.NewTime(time.Now().Truncate(time.Second).Add(-since))
	m.Status.State, m.Status.DrainStartTime = stDraining, &start
	if by != "" {
		markDrainRunning(m, by)
	}
	return m
}

func (r *drainRun) podArrives() {
	r.t.Helper()
	if err := r.cl.Create(context.Background(), normalPod("late", "a")); err != nil {
		r.t.Fatalf("bind the pod: %v", err)
	}
}

func (r *drainRun) podLeaves() {
	r.t.Helper()
	if err := r.cl.Delete(context.Background(), normalPod("late", "a")); err != nil {
		r.t.Fatalf("remove the pod: %v", err)
	}
}

// eventReasons returns the reasons of the Events sent since the last call.
func (r *drainRun) eventReasons() []string {
	var out []string
	for len(r.machineRec.Events) > 0 {
		out = append(out, strings.Fields(<-r.machineRec.Events)[1])
	}
	return out
}

func picked(m *v1alpha1.Machine, _ *corev1.Node) bool      { return drainRequested(m) }
func cordoned(_ *v1alpha1.Machine, node *corev1.Node) bool { return node.Spec.Unschedulable }

// TestScaleDownStopsAtAPod: a scale-down only ever takes an empty node. A pod that
// gets there first is not evicted: the Machine goes back to Ready without ONP's
// cordon, stays there while the pod runs, and is not reported as a drain that
// failed. Once the pod is gone the node has to be empty for consolidateAfter again.
//
// Not parallel: it reads a counter the parallel tests increment.
func TestScaleDownStopsAtAPod(t *testing.T) {
	leftover := drainingMachine("", drainPollInterval)
	leftover.Annotations = map[string]string{v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue}
	operatorCordon := upNode()
	operatorCordon.Spec.Unschedulable = true

	tests := []struct {
		name    string
		machine *v1alpha1.Machine
		node    *corev1.Node
		force   bool
		// arrives is when the pod does; nil means it is there from the start.
		arrives func(*v1alpha1.Machine, *corev1.Node) bool
		// keepsCordon says the node ends up cordoned, as its operator left it.
		keepsCordon bool
	}{
		{name: "the pod arrives before the cordon", machine: idleMachine(), node: upNode(), arrives: picked},
		{name: "the pod arrives after the cordon", machine: idleMachine(), node: upNode(), arrives: cordoned},
		{name: "drain.force does not make scale-down evict", machine: idleMachine(), node: upNode(), force: true, arrives: picked},
		{name: "a controller that was away past the drain timeout does not count one", machine: drainingMachine(drainByScaleDown, time.Hour), node: onpCordonedReadyNode("a")},
		{name: "a drain that does not say who asked for it, its status edited by hand", machine: drainingMachine("", drainPollInterval), node: onpCordonedReadyNode("a")},
		{name: "a drain that does not say who asked for it, with a drain-now on the Machine", machine: leftover, node: onpCordonedReadyNode("a")},
		{name: "an operator's cordon stays", machine: idleMachine(), node: operatorCordon, arrives: picked, keepsCordon: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeouts := testutil.ToFloat64(metrics.DrainFailureTotal.WithLabelValues(metrics.ReasonDrainTimeout))
			r := newDrainRun(t, tt.force, tt.machine, tt.node)
			want := []v1alpha1.MachineState{tt.machine.Status.State}
			if tt.arrives == nil {
				r.podArrives()
			} else {
				want = append(want, stDraining)
				r.once = func(m *v1alpha1.Machine, node *corev1.Node) bool {
					if !tt.arrives(m, node) {
						return false
					}
					r.podArrives()
					return true
				}
			}
			r.run(time.Hour)

			want = append(want, stReady)
			r.wantStates(want...)
			if len(r.evicted) != 0 {
				t.Errorf("evicted = %v, want none", r.evicted)
			}
			if got := r.node().Spec.Unschedulable; got != tt.keepsCordon {
				t.Errorf("node cordoned = %v, want %v", got, tt.keepsCordon)
			}
			m := r.machine(t, "a")
			if m.Status.DrainStartTime != nil || m.Status.EmptySince != nil || len(m.Annotations) != 0 {
				t.Errorf("Machine kept drainStartTime %v, emptySince %v, annotations %v, want none", m.Status.DrainStartTime, m.Status.EmptySince, m.Annotations)
			}
			reasons := r.eventReasons()
			if !slices.Contains(reasons, "ScaleDownAborted") || slices.Contains(reasons, reasonDrainTimeout) {
				t.Errorf("Event reasons = %v, want ScaleDownAborted and no DrainTimeout", reasons)
			}
			if got := testutil.ToFloat64(metrics.DrainFailureTotal.WithLabelValues(metrics.ReasonDrainTimeout)); got != timeouts {
				t.Errorf("drain timeouts counted = %v, want %v", got, timeouts)
			}

			r.podLeaves()
			r.replay.enqueue(r.scaleDown, types.NamespacedName{Name: "a"})
			r.run(drainIdle - time.Second)
			r.wantStates(want...)
			r.run(time.Minute)
			r.wantStates(append(want, stDraining, stShuttingDown)...)
		})
	}
}

// errWrite is what a reconciler sees of a write whose answer never came.
var errWrite = errors.New("connection to the API server lost")

// TestDrainOutlivesAnyFailedWrite breaks each write of a drain in turn, before and
// after it reaches the API server. The reconcilers keep nothing of a pass in memory,
// so a pass that ends there is also what a restart leaves. Whoever asked for the
// drain, it must end as if nothing had happened.
func TestDrainOutlivesAnyFailedWrite(t *testing.T) {
	t.Parallel()

	flows := []struct {
		name    string
		start   func(*testing.T) *drainRun
		evicted bool
		states  []v1alpha1.MachineState
	}{
		{
			name: "scale-down, a pod arrives before the cordon",
			start: func(t *testing.T) *drainRun {
				r := newDrainRun(t, false, idleMachine(), upNode())
				r.once = func(m *v1alpha1.Machine, n *corev1.Node) bool {
					if picked(m, n) || m.Status.State == stDraining {
						r.podArrives()
						return true
					}
					return false
				}
				return r
			},
			states: []v1alpha1.MachineState{stReady, stDraining, stReady},
		},
		{
			name: "scale-down, a pod arrives after the cordon",
			start: func(t *testing.T) *drainRun {
				r := newDrainRun(t, false, idleMachine(), upNode())
				r.once = func(m *v1alpha1.Machine, n *corev1.Node) bool {
					if cordoned(m, n) {
						r.podArrives()
						return true
					}
					return false
				}
				return r
			},
			states: []v1alpha1.MachineState{stReady, stDraining, stReady},
		},
		{
			name: "an operator's drain of a node with a pod",
			start: func(t *testing.T) *drainRun {
				r := newDrainRun(t, false, sdMachine("a", stReady, nil), upNode())
				r.podArrives()
				r.annotate(v1alpha1.AnnotationDrainNow)
				return r
			},
			evicted: true,
			states:  []v1alpha1.MachineState{stReady, stDraining, stShuttingDown},
		},
	}
	faults := []struct {
		name string
		at   func(do func() error) error
	}{
		{"is lost", func(func() error) error { return errWrite }},
		{"lands, and the pass ends there", func(do func() error) error { return errors.Join(do(), errWrite) }},
	}
	for _, flow := range flows {
		for _, fault := range faults {
			for n := 1; ; n++ {
				broken := false
				t.Run(fmt.Sprintf("%s: write %d %s", flow.name, n, fault.name), func(t *testing.T) {
					r := flow.start(t)
					r.onWrite = func(i int, do func() error) error {
						if i != n {
							return do()
						}
						broken = true
						return fault.at(do)
					}
					r.run(2 * time.Minute)
					if !broken {
						return
					}
					r.wantStates(flow.states...)
					if got := len(r.evicted) > 0; got != flow.evicted {
						t.Errorf("evicted = %v, want evicted = %v", r.evicted, flow.evicted)
					}
					if got := r.node().Spec.Unschedulable; got != flow.evicted {
						t.Errorf("node cordoned = %v, want %v", got, flow.evicted)
					}
					if a := r.machine(t, "a").Annotations; len(a) != 0 {
						t.Errorf("annotations = %v, want the request spent", a)
					}
				})
				if !broken {
					if n < 5 {
						t.Errorf("%s made %d writes, want the whole drain", flow.name, n-1)
					}
					break
				}
			}
		}
	}
}

// TestOperatorTakesOverAScaleDown: drain-now=true set at any moment of a scale-down —
// here just before each of ONP's writes in turn — is the operator's drain from then
// on. A pod that has arrived by then is evicted and the node goes down.
func TestOperatorTakesOverAScaleDown(t *testing.T) {
	t.Parallel()

	n := 1
	for ; ; n++ {
		asked := false
		t.Run(fmt.Sprintf("before write %d", n), func(t *testing.T) {
			r := newDrainRun(t, false, idleMachine(), upNode())
			r.onWrite = func(i int, do func() error) error {
				if i == n {
					asked = true
					r.annotate(v1alpha1.AnnotationDrainNow)
					r.podArrives()
				}
				return do()
			}
			r.run(2 * time.Minute)
			if !asked {
				return
			}
			r.wantStates(stReady, stDraining, stShuttingDown)
			if !slices.Equal(r.evicted, []string{"late"}) {
				t.Errorf("evicted = %v, want the pod", r.evicted)
			}
		})
		if !asked {
			break
		}
	}
	if n < 5 {
		t.Errorf("the scale-down made %d writes, want the whole drain", n-1)
	}
}

// TestOperatorTakesOverAStalledScaleDown: the operator's drain gets the whole
// timeout, however long ago the scale-down it takes over began.
func TestOperatorTakesOverAStalledScaleDown(t *testing.T) {
	t.Parallel()

	r := newDrainRun(t, false, drainingMachine(drainByScaleDown, time.Hour), onpCordonedReadyNode("a"))
	r.podArrives()
	r.annotate(v1alpha1.AnnotationDrainNow)
	r.run(time.Minute)

	r.wantStates(stDraining, stShuttingDown)
}

// TestHalfStoppedScaleDownDoesNotGoOn: a scale-down that lifted its cordon but could
// not write Ready does not power the node off when the pod it stopped for leaves
// meanwhile: the scheduler has seen the node open again, and a cordon placed now has
// not settled. Nor does it start over at once: the idle timer runs afresh.
func TestHalfStoppedScaleDownDoesNotGoOn(t *testing.T) {
	t.Parallel()

	r := newDrainRun(t, false, drainingMachine(drainByScaleDown, drainPollInterval), onpCordonedReadyNode("a"))
	r.podArrives()
	r.onWrite = func(n int, do func() error) error {
		if n != 2 { // the first lifts the cordon
			return do()
		}
		r.podLeaves()
		return errWrite
	}
	r.run(time.Minute)

	if r.writes < 2 {
		t.Fatalf("writes = %d, want the stop cut short at its second", r.writes)
	}
	r.wantStates(stDraining, stReady)
}

// TestScaleDownThatCannotCordonSaysSo: when the API server refuses the cordon, as an
// admission webhook may, the scale-down stops and its Event names the cordon.
func TestScaleDownThatCannotCordonSaysSo(t *testing.T) {
	t.Parallel()

	r := newDrainRun(t, false, idleMachine(), upNode())
	r.refusePatches(func(obj client.Object) error {
		if _, ok := obj.(*corev1.Node); ok {
			return errors.New("admission webhook denied the request")
		}
		return nil
	})
	r.run(time.Minute)

	r.wantStates(stReady, stDraining, stReady)
	want := `Normal ScaleDownAborted not powering off Node "a": it is empty but not cordoned: ` +
		"its cordon was refused (see the controller log) or lifted, so a pod may be on its way to it; back to Ready without evicting anything"
	if events := drainEvents(r.machineRec); !slices.Contains(events, want) {
		t.Errorf("Events = %q, want %q", events, want)
	}
}

// TestStoppedScaleDownLiftsACordonTheCacheMissed: a pod that arrives right behind the
// cordon stops the scale-down while the Node cache still shows the node as it was. The
// cordon is lifted all the same, or the Ready Machine's node would take no more pods.
func TestStoppedScaleDownLiftsACordonTheCacheMissed(t *testing.T) {
	t.Parallel()

	r := newDrainRun(t, false, drainingMachine(drainByScaleDown, 0), readyNode("a"))
	stale := r.node()
	r.machines.Client = interceptor.NewClient(r.machines.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if node, ok := obj.(*corev1.Node); ok {
				stale.DeepCopyInto(node)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	sawCordon := false
	r.once = func(_ *v1alpha1.Machine, node *corev1.Node) bool {
		if sawCordon = node.Spec.Unschedulable; sawCordon {
			r.podArrives()
		}
		return sawCordon
	}
	r.run(time.Minute)

	if !sawCordon {
		t.Fatal("the node was never cordoned, so nothing was tested")
	}
	r.wantStates(stDraining, stReady)
	if r.node().Spec.Unschedulable {
		t.Error("node is still cordoned while its Machine is Ready")
	}
}

// TestDrainTimeoutNamesWhatIsLeft: a drain that ran out of time says which pods kept
// the node on, and why each one stayed.
func TestDrainTimeoutNamesWhatIsLeft(t *testing.T) {
	t.Parallel()

	pod := func(name string, change func(*corev1.Pod)) *corev1.Pod {
		p := normalPod(name, "a")
		change(p)
		return p
	}
	terminating := func(p *corev1.Pod) {
		now := metav1.Now()
		p.DeletionTimestamp, p.Finalizers = &now, []string{"keep"}
	}
	bare := pod("bare", func(p *corev1.Pod) { p.OwnerReferences = nil })
	tests := []struct {
		name string
		pods []client.Object
		want string
	}{
		{name: "a pod without a controller", pods: []client.Object{bare}, want: "default/bare (no controller to create it again)"},
		{name: "a do-not-disrupt pod", pods: []client.Object{doNotDisruptPod("kept", "a")}, want: "default/kept (do-not-disrupt)"},
		{name: "a pod its budget holds", pods: []client.Object{normalPod("held", "a")}, want: "default/held (eviction not granted, check its PodDisruptionBudget)"},
		{name: "a pod still shutting down", pods: []client.Object{pod("slow", terminating)}, want: "default/slow (still terminating)"},
		{name: "more pods than it names", pods: []client.Object{doNotDisruptPod("p1", "a"), doNotDisruptPod("p2", "a"), doNotDisruptPod("p3", "a"), doNotDisruptPod("p4", "a"), doNotDisruptPod("p5", "a")},
			want: "default/p3 (do-not-disrupt), 2 more"},
		{name: "a pod no drain evicts comes first, and one on its way out last", pods: []client.Object{pod("p1", terminating), normalPod("p2", "a"), normalPod("p3", "a"),
			pod("p4", func(p *corev1.Pod) { p.OwnerReferences = nil })},
			want: "still on it: default/p4 (no controller to create it again), default/p2 (eviction not granted, check its PodDisruptionBudget), " +
				"default/p3 (eviction not granted, check its PodDisruptionBudget), 1 more"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newDrainRun(t, false, append([]client.Object{sdMachine("a", stReady, nil), upNode()}, tt.pods...)...)
			r.machines.Evict = func(context.Context, *corev1.Pod) error { return apierrors.NewTooManyRequests("disruption budget", 1) }
			r.annotate(v1alpha1.AnnotationDrainNow)
			r.run(drainBudget + drainPollInterval)

			r.wantStates(stReady, stDraining, stReady)
			c := condition(r.machine(t, "a"), v1alpha1.ConditionDrainSucceeded)
			if c == nil || c.Reason != reasonDrainTimeout || !strings.HasSuffix(c.Message, tt.want) {
				t.Errorf("DrainSucceeded condition = %+v, want DrainTimeout ending in %q", c, tt.want)
			}
		})
	}
}
