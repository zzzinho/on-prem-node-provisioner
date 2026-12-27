package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// This file keeps one pod from powering a node on and off without end. The fit
// does not model everything kube-scheduler checks (an unbound claim, topology
// spread, inter-pod affinity), so a woken node can stay empty, be powered off, and
// be woken again by the same pod. Rather than model each reason, ONP looks at the
// outcome of the wake.

// A pod waits firstFutileHold after a futile wake before another is made for it,
// twice as long after each further one, and maxFutileHold at most.
const (
	firstFutileHold = time.Hour
	maxFutileHold   = 24 * time.Hour
)

// reasonScaleUpFutile is the Event reason emitted on a Pod while ONP wakes nothing
// for it because its last wake was futile.
const reasonScaleUpFutile = "ScaleUpFutile"

// podWake is what became of the wakes one pending pod waited for.
type podWake struct {
	uid types.UID
	// awaited holds, by Machine name, the wakes the pod is waiting for: its own, or
	// one already in flight for another pod that would serve it too.
	awaited map[string]awaitedWake

	// futileMachine is the Machine of the last futile wake. hold is how long the
	// pod waits for it, until holdUntil.
	futileMachine string
	hold          time.Duration
	holdUntil     time.Time
}

// awaitedWake is what the pod's reconciles saw of one Machine while it was Ready.
type awaitedWake struct {
	// readyAt is when the Machine went Ready, set once its node was seen with room
	// for the pod and no workload.
	readyAt time.Time
	// shared says another workload was seen on the node. The pod may have been kept
	// off by it, so this wake says nothing about the pod.
	shared bool
}

// await notes that the pod waits for the named Machine's wake.
func (w *podWake) await(machine string) {
	if _, ok := w.awaited[machine]; !ok {
		w.awaited[machine] = awaitedWake{}
	}
}

// observe takes in what an awaited Machine looks like now and reports whether its
// wake was futile: the node settled, usable (Ready, and the pod fits it) and with no
// other workload, and the pod is still pending. A Machine that left Ready between
// two looks, as it does under a short consolidateAfter, is judged by the last one if
// its drain began after it settled. A failed boot or a lost node has no such drain.
func (w *podWake) observe(m *v1alpha1.Machine, usable, occupied bool, now time.Time) bool {
	seen := w.awaited[m.Name]
	if m.Status.State != v1alpha1.MachineStateReady {
		delete(w.awaited, m.Name)
		drain := m.Status.DrainStartTime
		return !seen.shared && !seen.readyAt.IsZero() && drain != nil && drain.Sub(seen.readyAt) >= readySettle
	}
	seen.shared = seen.shared || occupied
	if usable && !seen.shared {
		if c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionReady); c != nil {
			seen.readyAt = c.LastTransitionTime.Time
		}
	}
	w.awaited[m.Name] = seen
	return usable && !seen.shared && settleRemaining(m, now) <= 0
}

// startHold begins the wait after a futile wake of the named Machine.
func (w *podWake) startHold(machine string, now time.Time) {
	w.futileMachine = machine
	w.hold = min(max(2*w.hold, firstFutileHold), maxFutileHold)
	w.holdUntil = now.Add(w.hold)
	clear(w.awaited)
}

// futileWake reports whether m is a Machine the pod waited for whose wake turned
// out futile (see podWake.observe).
func (r *ScaleUpReconciler) futileWake(ctx context.Context, w *podWake, m *v1alpha1.Machine, usable bool) (bool, error) {
	if _, ok := w.awaited[m.Name]; !ok {
		return false, nil
	}
	workload, err := podsKeepingNodeOn(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return false, fmt.Errorf("list workload pods on node %q: %w", m.Spec.NodeName, err)
	}
	return w.observe(m, usable, len(workload) > 0, r.Clock.Now()), nil
}

// holdFutileWake tells the operator why nothing is woken for the pod and until
// when, and looks again at the end of the hold or when the Event is due again.
func (r *ScaleUpReconciler) holdFutileWake(pod *corev1.Pod, w *podWake) ctrl.Result {
	now := r.Clock.Now()
	r.repeats.Event(r.Recorder, now, pod, corev1.EventTypeWarning, reasonScaleUpFutile,
		fmt.Sprintf("Machine %q was up with room for this pod and no other workload, but the pod was not scheduled there (see its FailedScheduling Event); not waking a node for it until %s",
			w.futileMachine, w.holdUntil.UTC().Format(time.RFC3339)))
	return ctrl.Result{RequeueAfter: min(w.holdUntil.Sub(now), eventRepeatInterval)}
}

// podWakes holds the podWake of every pod that needs a node, in process memory only:
// after a restart each pod may cost one more futile wake. The zero value is ready to
// use. It is keyed by name, all a reconcile has left of a deleted pod; every pod in it
// has a re-check pending, which forgets it. Only the map is locked, since one pod is
// never reconciled twice at once.
type podWakes struct {
	mu    sync.Mutex
	byPod map[types.NamespacedName]*podWake
}

// of returns the pod's podWake. A pod recreated under the same name starts afresh.
func (p *podWakes) of(pod *corev1.Pod) *podWake {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := client.ObjectKeyFromObject(pod)
	if w := p.byPod[key]; w != nil && w.uid == pod.UID {
		return w
	}
	if p.byPod == nil {
		p.byPod = map[types.NamespacedName]*podWake{}
	}
	w := &podWake{uid: pod.UID, awaited: map[string]awaitedWake{}}
	p.byPod[key] = w
	return w
}

// forget drops what is remembered of the named pod.
func (p *podWakes) forget(pod types.NamespacedName) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byPod, pod)
}
