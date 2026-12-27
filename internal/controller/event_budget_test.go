package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/tools/reference"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// staleAfter bounds how long a lasting condition may go without its Event
// reaching the API server: five minutes, plus the slowest re-check (a blocked
// pod's, one minute). An Event lives on the API server for its TTL from its last
// write, so the condition stays in view on a cluster whose TTL is longer.
const staleAfter = 6 * time.Minute

// correlatedRecorder records Events the way the controller's recorder does on
// the way to the API server: every Event goes through client-go's
// EventCorrelator with its default settings, the one budget all of
// onp-controller's reconcilers share. It keeps the Events that would be sent
// and the ones the correlator drops.
type correlatedRecorder struct {
	t          *testing.T
	scheme     *runtime.Scheme
	clock      clock.PassiveClock
	correlator *record.EventCorrelator
	sent       []recordedEvent
	dropped    []recordedEvent
}

// recordedEvent is one Event as the correlator saw it. object is Kind/name.
type recordedEvent struct {
	at                                 time.Time
	object, eventtype, reason, message string
}

func newCorrelatedRecorder(t *testing.T, scheme *runtime.Scheme, clk clock.PassiveClock) *correlatedRecorder {
	return &correlatedRecorder{
		t:          t,
		scheme:     scheme,
		clock:      clk,
		correlator: record.NewEventCorrelatorWithOptions(record.CorrelatorOptions{Clock: clk}),
	}
}

// Event builds the Event as client-go's recorder does (source onp-controller,
// the object's reference) and passes it through the correlator.
func (c *correlatedRecorder) Event(obj runtime.Object, eventtype, reason, message string) {
	ref, err := reference.GetReference(c.scheme, obj)
	if err != nil {
		c.t.Errorf("reference for Event %s: %v", reason, err)
		return
	}
	now := metav1.NewTime(c.clock.Now())
	namespace := ref.Namespace
	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("%v.%x", ref.Name, now.UnixNano()), Namespace: namespace},
		InvolvedObject: *ref,
		Reason:         reason,
		Message:        message,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
		Type:           eventtype,
		Source:         corev1.EventSource{Component: "onp-controller"},
	}
	got := recordedEvent{at: now.Time, object: ref.Kind + "/" + ref.Name, eventtype: eventtype, reason: reason, message: message}
	result, err := c.correlator.EventCorrelate(event)
	if err != nil {
		c.t.Errorf("correlate Event %s: %v", reason, err)
		return
	}
	if result.Skip {
		c.dropped = append(c.dropped, got)
		return
	}
	c.correlator.UpdateState(result.Event)
	c.sent = append(c.sent, got)
}

func (c *correlatedRecorder) Eventf(obj runtime.Object, eventtype, reason, messageFmt string, args ...any) {
	c.Event(obj, eventtype, reason, fmt.Sprintf(messageFmt, args...))
}

func (c *correlatedRecorder) AnnotatedEventf(obj runtime.Object, _ map[string]string, eventtype, reason, messageFmt string, args ...any) {
	c.Eventf(obj, eventtype, reason, messageFmt, args...)
}

// sentTimes returns when Events on object with reason and a message containing
// part were sent, in order.
func (c *correlatedRecorder) sentTimes(object, reason, part string) []time.Time {
	var at []time.Time
	for _, e := range c.sent {
		if e.object == object && e.reason == reason && strings.Contains(e.message, part) {
			at = append(at, e.at)
		}
	}
	return at
}

// droppedCount counts the Events on object with reason the correlator dropped.
func (c *correlatedRecorder) droppedCount(object, reason string) int {
	n := 0
	for _, e := range c.dropped {
		if e.object == object && e.reason == reason {
			n++
		}
	}
	return n
}

// replay runs reconcilers on one fake clock as their controllers would: an
// object is reconciled again when its last result asks to be, and at the time it
// asks; an error or a bare Requeue backs off as controller-runtime's default
// rate limiter does (5ms doubling to 1000s). Ties go to the object queued first.
type replay struct {
	t     *testing.T
	clock interface {
		Now() time.Time
		SetTime(time.Time)
	}
	queue []*replayItem
	// errs collects the errors Reconcile returned; the controller logs them and
	// retries, which is all replay does with them too.
	errs []error
	// after, when set, runs after each reconcile has been scheduled again, so the
	// events that reconcile caused reach the queue the way a watch delivers them.
	after func()
}

type replayItem struct {
	r       reconcile.Reconciler
	req     reconcile.Request
	due     time.Time
	on      bool
	backoff workqueue.TypedRateLimiter[reconcile.Request]
}

// enqueue asks for a reconcile of name by r now, as a watch event would.
func (p *replay) enqueue(r reconcile.Reconciler, name types.NamespacedName) {
	for _, it := range p.queue {
		if it.r == r && it.req.NamespacedName == name {
			it.due, it.on = p.clock.Now(), true
			return
		}
	}
	p.queue = append(p.queue, &replayItem{
		r: r, req: reconcile.Request{NamespacedName: name}, due: p.clock.Now(), on: true,
		backoff: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, 1000*time.Second),
	})
}

// runUntil reconciles every due object in time order until end, then sets the
// clock to end.
func (p *replay) runUntil(end time.Time) {
	p.t.Helper()
	for range 100000 {
		var next *replayItem
		for _, it := range p.queue {
			if it.on && !it.due.After(end) && (next == nil || it.due.Before(next.due)) {
				next = it
			}
		}
		if next == nil {
			p.clock.SetTime(end)
			return
		}
		if next.due.After(p.clock.Now()) {
			p.clock.SetTime(next.due)
		}
		res, err := next.r.Reconcile(context.Background(), next.req)
		now := p.clock.Now()
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("%T %s: %w", next.r, next.req.Name, err))
		}
		switch {
		case err != nil || (res.Requeue && res.RequeueAfter == 0):
			next.due = now.Add(next.backoff.When(next.req))
		case res.RequeueAfter > 0:
			next.backoff.Forget(next.req)
			next.due = now.Add(res.RequeueAfter)
		default:
			next.backoff.Forget(next.req)
			next.on = false
		}
		if p.after != nil {
			p.after()
		}
	}
	p.t.Fatal("replay did not settle")
}

// sentWant is an Event that must reach the API server within a window of the
// flow: from at, the moment its cause happens, to within after it.
type sentWant struct {
	object, reason, part string
	at, within           time.Duration
}

// keptWant is a lasting condition whose Event must keep reaching the API server
// at least every staleAfter between from and to.
type keptWant struct {
	object, reason, part string
	from, to             time.Duration
}

// TestEventsReachAPIServerThroughLongFailures replays flows in which the
// controller reports the same condition over and over — a failing power-on, a
// pod held at a pool's cap, a held scale-down, a duplicate Node claim — and
// checks what client-go's per-object Event budget lets through: the Event that
// ends the flow, an Event whose message changed, and a fresh copy of each lasting
// condition often enough that it never drops out of view.
func TestEventsReachAPIServerThroughLongFailures(t *testing.T) {
	t.Parallel()

	start := scaleUpBase
	waking := map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}

	// capFlow: a pool capped at one node, a wake whose power-on keeps failing for
	// retry, and a pod only another member could host. The pod's message changes
	// when the wake fails; the slot frees one boot timeout (10m) later.
	capFlow := func(retry time.Duration) func(t *testing.T) *correlatedRecorder {
		return func(t *testing.T) *correlatedRecorder {
			f := newCapFixture(t,
				gpuPoolWithGuards(int32Ptr(1), nil, nil),
				pendingPod("1", "1Gi", true),
				wakingMachine("failing"),
				notReadyNode("failing"),
				scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
			)
			rec := newCorrelatedRecorder(t, f.cl.Scheme(), f.clock)
			f.machines.Recorder, f.scaleUp.Recorder = rec, rec
			f.machines.PowerOnRetryTimeout = retry
			p := &replay{t: t, clock: f.clock}
			p.enqueue(f.machines, types.NamespacedName{Name: "failing"})
			p.enqueue(f.scaleUp, types.NamespacedName{Namespace: "default", Name: "p"})
			p.runUntil(start.Add(retry + 15*time.Minute))
			return rec
		}
	}
	capWants := func(retry time.Duration) ([]sentWant, []keptWant) {
		sent := []sentWant{
			{"Machine/failing", reasonPowerOnTimeout, "power-on kept failing", retry, 0},
			{"Pod/p", reasonScaleUpBlocked, `Machine "failing" failed its wake`, retry, noFitRequeue},
		}
		kept := []keptWant{
			{"Machine/failing", reasonPowerOnFailed, errAgentDown.Error(), 0, retry},
			{"Pod/p", reasonScaleUpBlocked, "keeps failing", 0, retry},
			{"Pod/p", reasonScaleUpBlocked, `Machine "failing" failed its wake`, retry, retry + 10*time.Minute},
		}
		return sent, kept
	}
	defaultSent, defaultKept := capWants(30 * time.Minute)
	// Most timeouts do not fall on the five-minute grid client-go refills its
	// budget on; this one does not either.
	longSent, longKept := capWants(2*time.Hour + 2*time.Minute)

	// retentionFlow: an Off Machine of a nodeRetention: Delete pool whose Node is
	// reported on every pass (kept, or failing to delete) while its wake fails.
	retentionFlow := func(node *corev1.Node, deleteErr error) func(t *testing.T) *correlatedRecorder {
		return func(t *testing.T) *correlatedRecorder {
			f := newCapFixture(t,
				offMachine(reasonPoweredOff, waking),
				retentionPool("edge", v1alpha1.NodeRetentionDelete),
				node,
			)
			if deleteErr != nil {
				f.machines.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
					Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
						return deleteErr
					},
				})
			}
			rec := newCorrelatedRecorder(t, f.cl.Scheme(), f.clock)
			f.machines.Recorder = rec
			p := &replay{t: t, clock: f.clock}
			p.enqueue(f.machines, types.NamespacedName{Name: "node-a"})
			p.runUntil(start.Add(35 * time.Minute))
			return rec
		}
	}
	// scaleDownFlow: an empty Ready Machine whose drain a pool guard holds back
	// for half an hour; release then lets it go.
	scaleDownFlow := func(hold func(pool *v1alpha1.NodePool) []client.Object, release func(t *testing.T, cl client.Client)) func(t *testing.T) *correlatedRecorder {
		return func(t *testing.T) *correlatedRecorder {
			after := 5 * time.Minute
			empty := scaleDownBase.Add(-after)
			pool := whenEmptyPool("edge", &after)
			objs := append(hold(pool), sdMachine("node-a", v1alpha1.MachineStateReady, &empty), pool)
			clk := clocktesting.NewFakePassiveClock(scaleDownBase)
			r, cl := newScaleDownReconciler(t, nil, clk, objs...)
			rec := newCorrelatedRecorder(t, cl.Scheme(), clk)
			r.Recorder = rec
			p := &replay{t: t, clock: clk}
			p.enqueue(r, types.NamespacedName{Name: "node-a"})
			p.runUntil(scaleDownBase.Add(30 * time.Minute))
			release(t, cl)
			p.enqueue(r, types.NamespacedName{Name: "node-a"})
			p.runUntil(scaleDownBase.Add(31 * time.Minute))
			return rec
		}
	}
	atFloor := func(pool *v1alpha1.NodePool) []client.Object {
		pool.Spec.MinNodes = 1
		return nil
	}
	lowerFloor := func(t *testing.T, cl client.Client) {
		var fresh v1alpha1.NodePool
		if err := cl.Get(context.Background(), types.NamespacedName{Name: "edge"}, &fresh); err != nil {
			t.Fatalf("get pool: %v", err)
		}
		fresh.Spec.MinNodes = 0
		if err := cl.Update(context.Background(), &fresh); err != nil {
			t.Fatalf("lower minNodes: %v", err)
		}
	}
	anotherDraining := func(*v1alpha1.NodePool) []client.Object {
		return []client.Object{sdMachine("node-b", v1alpha1.MachineStateDraining, nil)}
	}
	otherDrainDone := func(t *testing.T, cl client.Client) {
		b := getSDMachine(t, cl, "node-b")
		b.Status.State = v1alpha1.MachineStateOff
		if err := cl.Status().Update(context.Background(), b); err != nil {
			t.Fatalf("move node-b to Off: %v", err)
		}
	}

	operatorCordoned := poweredOffNode()
	delete(operatorCordoned.Annotations, v1alpha1.AnnotationCordonedByONP)
	forbidden := apierrors.NewForbidden(corev1.Resource("nodes"), "node-a", errors.New("no delete verb"))

	tests := []struct {
		name string
		run  func(t *testing.T) *correlatedRecorder
		sent []sentWant
		kept []keptWant
	}{
		{
			name: "power-on fails until the default retry timeout",
			run:  capFlow(30 * time.Minute),
			sent: defaultSent,
			kept: defaultKept,
		},
		{
			name: "power-on fails until a longer retry timeout",
			run:  capFlow(2*time.Hour + 2*time.Minute),
			sent: longSent,
			kept: longKept,
		},
		{
			name: "Node kept for an operator while power-on fails",
			run:  retentionFlow(operatorCordoned, nil),
			sent: []sentWant{{"Machine/node-a", reasonPowerOnTimeout, "power-on kept failing", 30 * time.Minute, 0}},
			kept: []keptWant{
				{"Machine/node-a", reasonNodeRetained, "cordoned", 0, 30 * time.Minute},
				{"Machine/node-a", reasonPowerOnFailed, errAgentDown.Error(), 0, 30 * time.Minute},
			},
		},
		{
			name: "Node delete fails while power-on fails",
			run:  retentionFlow(poweredOffNode(), forbidden),
			sent: []sentWant{{"Machine/node-a", reasonPowerOnTimeout, "power-on kept failing", 30 * time.Minute, 0}},
			kept: []keptWant{
				{"Machine/node-a", reasonNodeDeleteFailed, "no delete verb", 0, 30 * time.Minute},
				{"Machine/node-a", reasonPowerOnFailed, errAgentDown.Error(), 0, 30 * time.Minute},
			},
		},
		{
			name: "duplicate Node claim held for an hour, then removed",
			run: func(t *testing.T) *correlatedRecorder {
				dup := scaleMachine("dup", nil, "4", "8Gi", v1alpha1.MachineStateOff)
				dup.Spec.NodeName = "node-a"
				f := newCapFixture(t, wakingMachine("node-a"), dup, notReadyNode("node-a"))
				rec := newCorrelatedRecorder(t, f.cl.Scheme(), f.clock)
				f.machines.Recorder = rec
				p := &replay{t: t, clock: f.clock}
				p.enqueue(f.machines, types.NamespacedName{Name: "node-a"})
				p.enqueue(f.machines, types.NamespacedName{Name: "dup"})
				p.runUntil(start.Add(time.Hour))
				if err := f.cl.Delete(context.Background(), dup); err != nil {
					t.Fatalf("delete dup: %v", err)
				}
				p.enqueue(f.machines, types.NamespacedName{Name: "node-a"})
				p.runUntil(start.Add(time.Hour + time.Minute))
				return rec
			},
			sent: []sentWant{{"Machine/node-a", reasonPowerOnFailed, errAgentDown.Error(), time.Hour, 0}},
			kept: []keptWant{{"Machine/node-a", reasonDuplicateNode, "also claimed", 0, time.Hour}},
		},
		{
			name: "Node template keeps failing to apply until the boot timeout",
			run: func(t *testing.T) *correlatedRecorder {
				m := machine(v1alpha1.MachineStateBooting, nil)
				m.Labels = map[string]string{"onp.zzzinho.github.io/pool": "edge"}
				m.Spec.Labels = map[string]string{v1alpha1.LabelAlwaysOn: "false", "team": "a"}
				booted := metav1.NewTime(start)
				m.Status.BootStartTime = &booted
				f := newCapFixture(t, m, readyNode("node-a"),
					retentionPool("edge", v1alpha1.NodeRetentionRetain), retentionPool("edge-too", v1alpha1.NodeRetentionRetain))
				f.machines.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*corev1.Node); ok {
							return apierrors.NewInternalError(errors.New("etcd unavailable"))
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
				rec := newCorrelatedRecorder(t, f.cl.Scheme(), f.clock)
				f.machines.Recorder = rec
				p := &replay{t: t, clock: f.clock}
				p.enqueue(f.machines, types.NamespacedName{Name: "node-a"})
				p.runUntil(start.Add(30 * time.Minute))
				return rec
			},
			// The retries back off, so the one after the boot timeout may come
			// minutes later.
			sent: []sentWant{{"Machine/node-a", reasonBootTimeout, "template could not be applied", 10 * time.Minute, 20 * time.Minute}},
		},
		{
			name: "scale-down held at minNodes for half an hour, then let go",
			run:  scaleDownFlow(atFloor, lowerFloor),
			sent: []sentWant{{"Machine/node-a", reasonScaleDown, "empty for", 30 * time.Minute, 0}},
			kept: []keptWant{{"Machine/node-a", reasonScaleDownBlocked, "minNodes floor", 0, 30 * time.Minute}},
		},
		{
			name: "scale-down held by maxConcurrent for half an hour, then let go",
			run:  scaleDownFlow(anotherDraining, otherDrainDone),
			sent: []sentWant{{"Machine/node-a", reasonScaleDown, "empty for", 30 * time.Minute, 0}},
			kept: []keptWant{{"Machine/node-a", reasonScaleDownBlocked, "maxConcurrent", 0, 30 * time.Minute}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := tt.run(t)

			for _, w := range tt.sent {
				if !sentBetween(rec.sentTimes(w.object, w.reason, w.part), start.Add(w.at), start.Add(w.at+w.within)) {
					t.Errorf("%s %s %q: not sent between +%s and +%s (correlator dropped %d %s Events on it)",
						w.object, w.reason, w.part, w.at, w.at+w.within, rec.droppedCount(w.object, w.reason), w.reason)
				}
			}
			for _, w := range tt.kept {
				from, to := start.Add(w.from), start.Add(w.to)
				if gap, at := longestGap(rec.sentTimes(w.object, w.reason, w.part), from, to); gap > staleAfter {
					t.Errorf("%s %s %q: none sent for %s from +%s, want one at least every %s between +%s and +%s (correlator dropped %d)",
						w.object, w.reason, w.part, gap, at.Sub(start), staleAfter, w.from, w.to, rec.droppedCount(w.object, w.reason))
				}
			}
		})
	}
}

// sentBetween reports whether any of times falls in [from, to].
func sentBetween(times []time.Time, from, to time.Time) bool {
	for _, at := range times {
		if !at.Before(from) && !at.After(to) {
			return true
		}
	}
	return false
}

// longestGap returns the longest stretch between from and to with no send, and
// where it starts.
func longestGap(times []time.Time, from, to time.Time) (time.Duration, time.Time) {
	marks := []time.Time{from}
	for _, at := range times {
		if at.After(from) && at.Before(to) {
			marks = append(marks, at)
		}
	}
	marks = append(marks, to)
	var gap time.Duration
	var gapAt time.Time
	for i := 1; i < len(marks); i++ {
		if d := marks[i].Sub(marks[i-1]); d > gap {
			gap, gapAt = d, marks[i-1]
		}
	}
	return gap, gapAt
}
