package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// largerNode is a second Machine for a cycle, which fit prefers less than cycleNode.
const largerNode = "node-b"

// newRefusedCycle is newCycle with a scheduler that places the pending pod on none of
// the refused nodes, in a pool that powers a node off once it has been empty for after.
// Its pod runs on when it is placed.
func newRefusedCycle(t *testing.T, after time.Duration, refused ...string) *cycle {
	t.Helper()
	c := newCycle(t, false, func(context.Context, client.Client) error { return nil })
	c.refused = refused

	var pool v1alpha1.NodePool
	if err := c.raw.Get(context.Background(), types.NamespacedName{Name: "edge"}, &pool); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	pool.Spec.Disruption.ConsolidateAfter = &metav1.Duration{Duration: after}
	if err := c.raw.Update(context.Background(), &pool); err != nil {
		t.Fatalf("set consolidateAfter: %v", err)
	}

	// Conditions are stamped from the wall clock, which stands still for a day of
	// fake time: every node after the first would read as settled the moment it is
	// Ready. Stamp a condition that turns from the fake clock instead.
	machines := c.routes["Machine"][0].to.(*MachineReconciler)
	machines.Client = interceptor.NewClient(machines.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if m, ok := obj.(*v1alpha1.Machine); ok {
				var stored v1alpha1.Machine
				if err := c.raw.Get(ctx, client.ObjectKeyFromObject(m), &stored); err != nil {
					return err
				}
				for i := range m.Status.Conditions {
					cond := &m.Status.Conditions[i]
					if !meta.IsStatusConditionPresentAndEqual(stored.Status.Conditions, cond.Type, cond.Status) {
						cond.LastTransitionTime = metav1.NewTime(c.clock.Now())
					}
				}
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	return c
}

// run lets d go by and returns the Events of that time. It empties the recorder
// every hour, since a full one blocks.
func (c *cycle) run(d time.Duration) []string {
	var events []string
	for end := c.clock.Now().Add(d); c.clock.Now().Before(end); {
		c.replay.runUntil(c.clock.Now().Add(time.Hour))
		events = append(events, drainEvents(c.events)...)
	}
	return events
}

func (c *cycle) boots(machine string) int {
	n := 0
	for _, s := range c.states[machine] {
		if s == stBooting {
			n++
		}
	}
	return n
}

// addLargerNode adds a Machine to the pool, which wakes maxNodes of them at most.
func (c *cycle) addLargerNode(maxNodes *int32) {
	c.t.Helper()
	ctx := context.Background()
	if err := c.raw.Create(ctx, scaleMachine(largerNode, sdLabels, "8", "8Gi", stOff)); err != nil {
		c.t.Fatalf("create machine: %v", err)
	}
	var pool v1alpha1.NodePool
	if err := c.raw.Get(ctx, types.NamespacedName{Name: "edge"}, &pool); err != nil {
		c.t.Fatalf("get pool: %v", err)
	}
	pool.Spec.MaxNodes = maxNodes
	if err := c.raw.Update(ctx, &pool); err != nil {
		c.t.Fatalf("set maxNodes: %v", err)
	}
}

// TestPodNoNodeTakesDoesNotCyclePower runs all four reconcilers for a day around a
// pod that fits every Machine by the rules ONP knows, and that the scheduler never
// places. The waits after each futile wake of a Machine are 1, 2, 4, 8 and 16 hours, so
// each boots about 0, 1, 3, 7 and 15 hours in. A node that
// another pod uses first, and that is powered off soon after, takes two boots each time
// to have been open to the pod for long enough.
func TestPodNoNodeTakesDoesNotCyclePower(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		after time.Duration
		visit time.Duration
		nodes []string
		boots int // of each node in 24 hours
	}{
		{"node powered off a while after it settled", idleWindow, 0, []string{cycleNode}, 5},
		{"node powered off the moment it settled", 0, 0, []string{cycleNode}, 5},
		{"two nodes", idleWindow, 0, []string{cycleNode, largerNode}, 5},
		{"two nodes powered off the moment they settled", 0, 0, []string{cycleNode, largerNode}, 5},
		{"another pod runs on the node for a minute after every boot", idleWindow, time.Minute, []string{cycleNode}, 5},
		{"another pod runs for a minute after every boot and the node is powered off the moment it settled", 0, time.Minute, []string{cycleNode}, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRefusedCycle(t, tt.after, tt.nodes...)
			c.visit = tt.visit
			if len(tt.nodes) > 1 {
				c.addLargerNode(nil)
			}
			events := c.run(24 * time.Hour)
			for _, node := range tt.nodes {
				if got := c.boots(node); got != tt.boots {
					t.Errorf("%s booted %d times in 24 hours, want %d", node, got, tt.boots)
				}
				if last := c.state(node); last != stOff {
					t.Errorf("%s ends up %s, want Off", node, last)
				}
			}
			if !eventWith(events, append(tt.nodes, corev1.EventTypeWarning, reasonScaleUpFutile)...) {
				t.Errorf("no %s Warning names all of %v, which were up for nothing", reasonScaleUpFutile, tt.nodes)
			}
			for _, err := range c.replay.errs {
				t.Errorf("reconcile error: %v", err)
			}
		})
	}
}

// TestPodOneNodeTakesGetsThatNode: a pod the scheduler places on the larger of two
// nodes only, for a reason ONP does not know, wakes the smaller once and then gets the
// larger.
func TestPodOneNodeTakesGetsThatNode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		maxNodes int32
		after    time.Duration
	}{
		{"both nodes may be on at once", 2, idleWindow},
		{"the smaller node must go off first", 1, idleWindow},
		{"the smaller node goes off after its wait is over", 1, 90 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRefusedCycle(t, tt.after, cycleNode)
			c.addLargerNode(&tt.maxNodes)
			events := c.run(24 * time.Hour)

			var pod corev1.Pod
			if err := c.raw.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "p"}, &pod); err != nil {
				t.Fatalf("get pod: %v", err)
			}
			if pod.Spec.NodeName != largerNode {
				t.Errorf("pod is on node %q, want %q", pod.Spec.NodeName, largerNode)
			}
			if small, large := c.boots(cycleNode), c.boots(largerNode); small != 1 || large != 1 {
				t.Errorf("the smaller node booted %d times and the larger %d, want 1 and 1", small, large)
			}
			if eventWith(events, reasonScaleUpFutile) {
				t.Errorf("%s sent while a Machine was left to try", reasonScaleUpFutile)
			}
		})
	}
}

// TestWakeNowDuringFutileHold: the hold is on what ONP does for the pod by itself;
// an operator's wake-now powers the node on all the same.
func TestWakeNowDuringFutileHold(t *testing.T) {
	t.Parallel()

	c := newRefusedCycle(t, idleWindow, cycleNode)
	c.replay.runUntil(c.clock.Now().Add(30 * time.Minute))
	if got := c.boots(cycleNode); got != 1 || c.state(cycleNode) != stOff {
		t.Fatalf("after 30 minutes: %d boots, states %v, want one boot and Off again", got, c.states)
	}

	m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Name: cycleNode}}
	patch := client.MergeFrom(m.DeepCopy())
	m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
	if err := c.raw.Patch(context.Background(), m, patch); err != nil {
		t.Fatalf("set wake-now: %v", err)
	}
	c.pump()
	c.replay.runUntil(c.clock.Now().Add(5 * time.Minute))
	if got := c.boots(cycleNode); got != 2 || c.state(cycleNode) != stReady {
		t.Errorf("5 minutes after wake-now: %d boots, states %v, want a second boot to Ready", got, c.states)
	}
}

// wakeStory is a cluster in which a pending pod waits for Machines to come up, told
// step by step. Steps play the Machine reconciler and the rest of the cluster.
type wakeStory struct {
	*capFixture
	t *testing.T
}

// set rewrites a Machine's status and the readiness of its Node at once.
func (s *wakeStory) set(name string, nodeReady bool, edit func(*v1alpha1.Machine, metav1.Time)) {
	s.t.Helper()
	ctx := context.Background()
	m := s.machine(s.t, name)
	delete(m.Annotations, v1alpha1.AnnotationWakeNow)
	if err := s.cl.Update(ctx, m); err != nil {
		s.t.Fatalf("clear wake-now on %q: %v", name, err)
	}
	edit(m, metav1.NewTime(s.clock.Now()))
	if err := s.cl.Status().Update(ctx, m); err != nil {
		s.t.Fatalf("update machine %q: %v", name, err)
	}
	node := notReadyNode(name)
	if nodeReady {
		node = readyNode(name)
	}
	if err := client.IgnoreNotFound(s.cl.Delete(ctx, notReadyNode(name))); err != nil {
		s.t.Fatalf("delete node %q: %v", name, err)
	}
	if err := s.cl.Create(ctx, node); err != nil {
		s.t.Fatalf("create node %q: %v", name, err)
	}
}

func (s *wakeStory) condition(m *v1alpha1.Machine, at metav1.Time, status metav1.ConditionStatus, reason string) {
	m.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReady, Status: status, Reason: reason, LastTransitionTime: at}}
}

// isWoken is another pod's wake of a Machine, on its way up.
func (s *wakeStory) isWoken(name string) {
	s.set(name, false, func(m *v1alpha1.Machine, _ metav1.Time) { m.Status.State = stBooting })
}

func (s *wakeStory) comesUp(name string) {
	s.set(name, true, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State = stReady
		s.condition(m, now, metav1.ConditionTrue, reasonReady)
	})
}

// isDrained is a whole drain and power-off, over before the pod is looked at again.
func (s *wakeStory) isDrained(name string) {
	s.set(name, false, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State, m.Status.DrainStartTime = stOff, &now
		s.condition(m, now, metav1.ConditionFalse, reasonPoweredOff)
	})
}

// startsDraining begins a drain of a node that is up, and stopsDraining ends it before
// any power-off: the node is back in service, Ready since it booted.
func (s *wakeStory) startsDraining(name string) {
	s.set(name, true, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State, m.Status.DrainStartTime = stDraining, &now
		markDrainRunning(m, drainByOperator)
	})
}

func (s *wakeStory) stopsDraining(name string) {
	s.set(name, true, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State, m.Status.DrainStartTime = stReady, nil
		setCondition(m, v1alpha1.ConditionDrainSucceeded, metav1.ConditionFalse, reasonDrainTimeout, "")
		condition(m, v1alpha1.ConditionDrainSucceeded).LastTransitionTime = now
	})
}

func (s *wakeStory) isLost(name string) {
	s.set(name, false, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State = stOff
		s.condition(m, now, metav1.ConditionFalse, reasonNodeLost)
	})
}

func (s *wakeStory) failsToBoot(name string) {
	s.set(name, false, func(m *v1alpha1.Machine, now metav1.Time) {
		m.Status.State = stFailed
		s.condition(m, now, metav1.ConditionFalse, reasonBootTimeout)
	})
}

// pass lets d go by with the pod looked at every scaleUpRequeue.
func (s *wakeStory) pass(d time.Duration) {
	s.t.Helper()
	for end := s.clock.Now().Add(d); s.clock.Now().Before(end); {
		s.clock.Step(min(scaleUpRequeue, end.Sub(s.clock.Now())))
		s.reconcilePod(s.t)
	}
}

// starts adds a pod or a Machine to the cluster, and ends takes one away.
func (s *wakeStory) starts(obj client.Object) {
	if err := s.cl.Create(context.Background(), obj); err != nil {
		s.t.Fatalf("create %T: %v", obj, err)
	}
}

func (s *wakeStory) ends(obj client.Object) {
	if err := s.cl.Delete(context.Background(), obj); err != nil {
		s.t.Fatalf("delete %T: %v", obj, err)
	}
}

// editPod rewrites the pending pod, status and all.
func (s *wakeStory) editPod(edit func(*corev1.Pod)) {
	s.t.Helper()
	var pod corev1.Pod
	if err := s.cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "p"}, &pod); err != nil {
		s.t.Fatalf("get pod: %v", err)
	}
	edit(&pod)
	status := pod.Status
	if err := s.cl.Update(context.Background(), &pod); err != nil {
		s.t.Fatalf("update pod: %v", err)
	}
	pod.Status = status // the write above keeps the stored one
	if err := s.cl.Status().Update(context.Background(), &pod); err != nil {
		s.t.Fatalf("update pod status: %v", err)
	}
}

// newWakeStory starts with a pending pod whose first reconcile has woken Machine
// "a", the smallest of the ones given.
func newWakeStory(t *testing.T, others ...client.Object) *wakeStory {
	t.Helper()
	pod := pendingPod("3", "1Gi", true)
	pod.UID = "first"
	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	objs := append([]client.Object{gpuPool(), pod, scaleMachine("a", gpu, "4", "8Gi", stOff)}, others...)
	s := &wakeStory{capFixture: newCapFixture(t, objs...), t: t}
	s.reconcilePod(t)
	if woken := wokenMachines(t, s.cl); !woken["a"] {
		t.Fatalf("woken machines = %v, want a", woken)
	}
	return s
}

// TestFutileWake tells what happened to the node a pod waited for, and which
// Machine the still-pending pod wakes next. The pod asks for 3 of a node's 4 cpus.
func TestFutileWake(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	b := func() client.Object { return scaleMachine("b", gpu, "8", "8Gi", stOff) }
	tests := []struct {
		name   string
		others []client.Object
		story  func(*wakeStory)
		want   []string // Machines woken when the story is over
	}{
		{
			name:   "the node settled empty and the pod was not placed: the next Machine is woken",
			others: []client.Object{b()},
			story:  func(s *wakeStory) { s.comesUp("a"); s.pass(3 * time.Minute) },
			want:   []string{"b"},
		},
		{
			name: "no other Machine is left: none is woken while the wait lasts",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(3 * time.Minute)
				s.isDrained("a")
				s.pass(55 * time.Minute)
			},
		},
		{
			name:   "the node was powered off as it settled, between two looks: the next Machine is woken",
			others: []client.Object{b()},
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(110 * time.Second)
				s.clock.Step(10 * time.Second)
				s.isDrained("a")
				s.pass(time.Minute)
			},
			want: []string{"b"},
		},
		{
			name: "a Machine that turns up during the wait is woken, though the first is on its way up for another pod",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(3 * time.Minute)
				s.isWoken("a")
				s.starts(b())
				s.pass(time.Minute)
			},
			want: []string{"b"},
		},
		{
			name: "the node was up for another pod during the wait: the wait does not start over",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(30 * time.Minute)
				s.isWoken("a")
				s.pass(time.Minute)
				s.comesUp("a")
				s.pass(10 * time.Minute)
				s.isDrained("a")
				s.pass(30 * time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "a scheduler error after the futile wake does not end the wait",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(3 * time.Minute)
				s.isDrained("a")
				s.editPod(func(p *corev1.Pod) { p.Status.Conditions[0].Reason = corev1.PodReasonSchedulerError })
				s.pass(time.Minute)
				s.editPod(func(p *corev1.Pod) { p.Status.Conditions[0].Reason = corev1.PodReasonUnschedulable })
				s.pass(time.Minute)
			},
		},
		{
			name:   "another pod took the node, as an anti-affine replica does: a second Machine is woken",
			others: []client.Object{b()},
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(30 * time.Second)
				s.starts(boundPod("replica", "a", "1"))
				s.pass(2 * time.Minute)
			},
			want: []string{"b"},
		},
		{
			name: "a pod that filled the node ended and the node was powered off: it is woken again",
			story: func(s *wakeStory) {
				big := boundPod("big", "a", "3")
				s.comesUp("a")
				s.starts(big)
				s.pass(time.Hour)
				s.ends(big)
				s.isDrained("a")
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "a pod that shared the node ended a moment ago: the scheduler gets the time to place this one",
			story: func(s *wakeStory) {
				replica := boundPod("replica", "a", "1")
				s.comesUp("a")
				s.starts(replica)
				s.pass(110 * time.Second)
				s.ends(replica)
				s.pass(30 * time.Second)
				s.isDrained("a")
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "the wait stops doubling at 24 hours: after six futile wakes a day is still long enough",
			story: func(s *wakeStory) {
				for range 6 {
					s.comesUp("a")
					s.pass(3 * time.Minute)
					s.isDrained("a")
					s.clock.Step(24 * time.Hour)
					s.pass(time.Minute)
				}
			},
			want: []string{"a"},
		},
		{
			name:   "the node failed to boot: another Machine is woken",
			others: []client.Object{b()},
			story:  func(s *wakeStory) { s.failsToBoot("a"); s.pass(time.Minute) },
			want:   []string{"b"},
		},
		{
			name: "the node was lost: it is woken again",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(110 * time.Second)
				s.clock.Step(time.Minute)
				s.isLost("a")
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "an operator drained the node before it settled: it is woken again",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(time.Minute)
				s.isDrained("a")
				s.pass(2 * time.Minute)
			},
			want: []string{"a"},
		},
		{
			name:   "the last wake was cut short: this one still gets its whole settle time before another Machine is woken",
			others: []client.Object{b()},
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(110 * time.Second)
				s.isDrained("a")
				s.pass(time.Minute)
				s.comesUp("a")
				s.pass(time.Minute)
			},
		},
		{
			name: "a drain of the node was stopped: the time it was cordoned does not count, and it is woken again",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(30 * time.Second)
				s.startsDraining("a")
				s.pass(5 * time.Minute)
				s.stopsDraining("a")
				s.pass(30 * time.Second)
				s.isDrained("a")
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "a drain of the node was stopped and the node then settled: it is not woken again",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(30 * time.Second)
				s.startsDraining("a")
				s.pass(5 * time.Minute)
				s.stopsDraining("a")
				s.pass(3 * time.Minute)
				s.isDrained("a")
				s.pass(time.Minute)
			},
		},
		{
			name:   "the node was lost long after its last drain: the wakes after that are judged as ever",
			others: []client.Object{b()},
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(time.Minute)
				s.isDrained("a")
				s.pass(time.Minute)
				s.clock.Step(time.Hour)
				s.comesUp("a")
				s.pass(time.Minute)
				s.isLost("a")
				s.pass(time.Minute)
				s.comesUp("a")
				s.pass(110 * time.Second)
				s.clock.Step(20 * time.Second)
				s.isDrained("a")
				s.pass(time.Minute)
			},
			want: []string{"b"},
		},
		{
			name: "the pod was recreated under its name: it is a new pod and wakes the node",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(3 * time.Minute)
				s.isDrained("a")
				s.ends(pendingPod("3", "1Gi", true))
				again := pendingPod("3", "1Gi", true)
				again.UID = "second"
				s.starts(again)
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
		{
			name: "the Machine was deleted and registered again: it is a new Machine and is woken",
			story: func(s *wakeStory) {
				s.comesUp("a")
				s.pass(3 * time.Minute)
				s.ends(s.machine(s.t, "a"))
				s.pass(time.Minute)
				s.starts(scaleMachine("a", gpu, "4", "8Gi", stOff))
				s.pass(time.Minute)
			},
			want: []string{"a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWakeStory(t, tt.others...)
			tt.story(s)
			if got := slices.Sorted(maps.Keys(wokenMachines(t, s.cl))); !slices.Equal(got, tt.want) {
				t.Errorf("woken machines = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestFutileWakeHoldsEveryPodThatWaited: replicas that all waited for one wake
// learn from it together, rather than wake the node once each.
func TestFutileWakeHoldsEveryPodThatWaited(t *testing.T) {
	t.Parallel()

	f := newCapFixture(t, gpuPool(), pendingPod("3", "1Gi", true), wakingMachine("a"))
	s := &wakeStory{capFixture: f, t: t}
	s.reconcilePod(t) // a is on its way up for another pod
	s.comesUp("a")
	s.pass(3 * time.Minute)
	s.isDrained("a")
	s.pass(time.Minute)
	if woken := wokenMachines(t, s.cl); len(woken) > 0 {
		t.Errorf("woken machines = %v, want none", woken)
	}
}

// TestScaleUpFutileEvent: a pod whose last Machines to try are held back is told until
// when, before what keeps it off the other ones, once per eventRepeatInterval. It is
// looked at again as soon as any pod no Machine can be woken for, or as the first hold
// ends.
func TestScaleUpFutileEvent(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	others := []client.Object{scaleMachine("b", gpu, "8", "8Gi", stOff)}
	for _, broken := range []string{"a1", "a2", "a3", "a4"} {
		others = append(others, scaleMachine(broken, gpu, "8", "8Gi", stFailed))
	}
	s := newWakeStory(t, others...)
	start := s.clock.Now()
	s.comesUp("a")
	s.pass(2 * time.Minute)
	s.comesUp("b")
	drainEvents(s.podRec)
	s.pass(2*time.Minute + 270*time.Second)
	want := []string{"Warning ScaleUpFutile no Machine to wake for this pod, which was not scheduled on a node that was up and free for it " +
		"(see its FailedScheduling Event): " +
		"a: not waking it again until " + start.Add(62*time.Minute).Format(time.RFC3339) +
		"; b: not waking it again until " + start.Add(64*time.Minute).Format(time.RFC3339) +
		"; a1: it is Failed; a2: it is Failed; a3: it is Failed; and 1 more"}
	if got := drainEvents(s.podRec); !slices.Equal(got, want) {
		t.Errorf("Events:\n got %q\nwant %q", got, want)
	}

	if got := s.reconcilePod(t).RequeueAfter; got != noFitRequeue {
		t.Errorf("early in the hold: looked at again after %s, want %s", got, noFitRequeue)
	}
	s.clock.SetTime(start.Add(61*time.Minute + 30*time.Second))
	if got := s.reconcilePod(t).RequeueAfter; got != 30*time.Second {
		t.Errorf("half a minute before the first hold ends: looked at again after %s, want 30s", got)
	}
}

// TestWakesOfGonePodForgotten: what is remembered of a pod does not outlive its
// need for a node.
func TestWakesOfGonePodForgotten(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		gone func(*wakeStory)
	}{
		{"deleted", func(s *wakeStory) { s.ends(pendingPod("3", "1Gi", true)) }},
		{"bound", func(s *wakeStory) { s.editPod(func(p *corev1.Pod) { p.Spec.NodeName = "a" }) }},
		{"being deleted", func(s *wakeStory) {
			s.editPod(func(p *corev1.Pod) { p.Finalizers = []string{"keep"} })
			s.ends(pendingPod("3", "1Gi", true))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWakeStory(t)
			s.comesUp("a")
			s.pass(3 * time.Minute)
			if n := len(s.scaleUp.wakes.byPod); n != 1 {
				t.Fatalf("pods remembered during the hold = %d, want 1", n)
			}
			tt.gone(s)
			s.reconcilePod(t)
			if n := len(s.scaleUp.wakes.byPod); n != 0 {
				t.Errorf("pods remembered = %d, want 0", n)
			}
		})
	}
}

// TestNoFittingMachineEvent covers what a pod no Machine can be woken for is told.
func TestNoFittingMachineEvent(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	const head = "Normal NoFittingMachine no Machine to wake for this pod: "
	tests := []struct {
		name string
		pod  *corev1.Pod
		objs []client.Object
		want []string // every Event, over repeated looks within five minutes
	}{
		{
			name: "each Machine is named with what keeps the pod off it",
			pod:  pendingPod("6", "1Gi", true),
			objs: []client.Object{
				scaleMachine("small", gpu, "4", "8Gi", stOff),
				scaleMachine("tainted", gpu, "8", "8Gi", stOff),
				offNode("tainted", func(n *corev1.Node) {
					n.Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
				}),
				scaleMachine("broken", gpu, "8", "8Gi", stFailed),
				scaleMachine("shared", map[string]string{"onp.zzzinho.github.io/pool": "gpu", "dup": "yes"}, "8", "8Gi", stOff),
				&v1alpha1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "dup"},
					Spec: v1alpha1.NodePoolSpec{MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{"dup": "yes"}}}},
			},
			want: []string{head + "broken: it is Failed; shared: more than one NodePool selects it; " +
				"small: insufficient cpu: requests 6 > allocatable 4; tainted: untolerated taint {key=maintenance effect=NoSchedule}"},
		},
		{
			name: "a Machine that is on is not one to wake, whether or not the pod fits it",
			pod:  pendingPod("6", "1Gi", true),
			objs: []client.Object{
				scaleMachine("full", gpu, "4", "8Gi", stBooting),
				scaleMachine("roomy", gpu, "8", "8Gi", stReady),
			},
			want: []string{head + "full: it is already on; roomy: it is already on"},
		},
		{
			name: "a Machine on its way down, or that ONP has not taken over yet, is not called on",
			pod:  pendingPod("6", "1Gi", true),
			objs: []client.Object{
				scaleMachine("leaving", gpu, "8", "8Gi", stShuttingDown),
				scaleMachine("new", gpu, "8", "8Gi", ""),
			},
			want: []string{head + "leaving: it is being powered off; new: ONP has not taken it over yet, see its Events and the controller log"},
		},
		{
			name: "a claim that does not exist is the reason",
			pod:  podWithClaim("data"),
			objs: []client.Object{scaleMachine("a", gpu, "4", "8Gi", stOff)},
			want: []string{head + `a: PersistentVolumeClaim "data" does not exist`},
		},
		{
			name: "a pod short of several resources gets the same message every time",
			pod:  pendingPod("6", "10Gi", true),
			objs: []client.Object{scaleMachine("a", gpu, "4", "8Gi", stOff)},
			want: []string{head + "a: insufficient cpu: requests 6 > allocatable 4"},
		},
		{
			name: "Machines past the fifth are counted",
			pod:  pendingPod("6", "1Gi", true),
			objs: func() (objs []client.Object) {
				for i := range 7 {
					objs = append(objs, scaleMachine(fmt.Sprintf("m%d", i), gpu, "4", "8Gi", stFailed))
				}
				return objs
			}(),
			want: []string{head + "m0: it is Failed; m1: it is Failed; m2: it is Failed; " +
				"m3: it is Failed; m4: it is Failed; and 2 more"},
		},
		{
			name: "pools without a Machine have nothing to say",
			pod:  pendingPod("6", "1Gi", true),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCapFixture(t, append([]client.Object{gpuPool(), tt.pod}, tt.objs...)...)
			f.podRec = record.NewFakeRecorder(64)
			f.scaleUp.Recorder = f.podRec
			for range 20 {
				f.reconcilePod(t)
				f.clock.Step(10 * time.Second)
			}
			if got := drainEvents(f.podRec); !slices.Equal(got, tt.want) {
				t.Errorf("Events:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}
