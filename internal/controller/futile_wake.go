package controller

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// This file keeps one pod from powering a node on and off without end. The fit
// does not model everything kube-scheduler checks (an unbound claim, topology
// spread, inter-pod affinity), so a woken node can stay empty, be powered off, and
// be woken again by the same pod. Rather than model each reason, ONP looks at the
// outcome of the wake.

// A Machine is not woken again for the pod until firstFutileHold after a futile wake
// of it, twice as long after each further one, and maxFutileHold at most.
const (
	firstFutileHold = time.Hour
	maxFutileHold   = 24 * time.Hour
)

// reasonScaleUpFutile is the Event reason emitted on a Pod while every Machine that
// could be woken for it is held back after a futile wake.
const reasonScaleUpFutile = "ScaleUpFutile"

// podWake is what became of the wakes one pending pod waited for, by Machine name.
type podWake struct {
	uid types.UID
	// awaited has the wakes the pod is waiting for: its own, or one already in
	// flight for another pod that would serve it too.
	awaited map[string]awaitedWake
	// holds has the hold that followed the last futile wake of each Machine. One
	// that is over stays, for the next to double.
	holds map[string]futileHold
}

// futileHold is a time in which a Machine is not woken for the pod.
type futileHold struct {
	length time.Duration
	until  time.Time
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

// hold begins the wait after a futile wake of the named Machine.
func (w *podWake) hold(machine string, now time.Time) {
	length := min(max(2*w.holds[machine].length, firstFutileHold), maxFutileHold)
	w.holds[machine] = futileHold{length: length, until: now.Add(length)}
	delete(w.awaited, machine)
}

// keepOnly drops what is remembered of Machines that are not in members.
func (w *podWake) keepOnly(members map[string]int) {
	maps.DeleteFunc(w.awaited, func(name string, _ awaitedWake) bool { return members[name] == 0 })
	maps.DeleteFunc(w.holds, func(name string, _ futileHold) bool { return members[name] == 0 })
}

// heldBack judges the wake of m, if the pod waited for it (see podWake.observe), and
// reports whether m is held back from the pod after a futile one. A Machine held back
// is neither woken for the pod nor waited for when another pod wakes it: it is known
// not to take this one.
func (r *ScaleUpReconciler) heldBack(ctx context.Context, w *podWake, m *v1alpha1.Machine, usable bool, now time.Time) (bool, error) {
	if _, ok := w.awaited[m.Name]; ok {
		workload, err := podsKeepingNodeOn(ctx, r.Client, m.Spec.NodeName)
		if err != nil {
			return false, fmt.Errorf("list workload pods on node %q: %w", m.Spec.NodeName, err)
		}
		if w.observe(m, usable, len(workload) > 0, now) {
			w.hold(m.Name, now)
		}
	}
	return now.Before(w.holds[m.Name].until), nil
}

// reportHolds tells the operator which Machines are held back from the pod and until
// when. It returns how soon to look again, at the end of the first hold or when the
// Event is due again, and zero when no Machine is held back.
func (r *ScaleUpReconciler) reportHolds(pod *corev1.Pod, w *podWake, now time.Time) time.Duration {
	held := map[string]string{}
	recheck := eventRepeatInterval
	for name, h := range w.holds {
		if now.Before(h.until) {
			held[name] = "until " + h.until.UTC().Format(time.RFC3339)
			recheck = min(recheck, h.until.Sub(now))
		}
	}
	if len(held) == 0 {
		return 0
	}
	r.repeats.Event(r.Recorder, now, pod, corev1.EventTypeWarning, reasonScaleUpFutile,
		"the pod was not scheduled on Machines that were up with room for it and no other workload (see its FailedScheduling Event); not waking them again for it: "+perMachine(held))
	return recheck
}

// podWakes holds the podWake of every pod that needs a node, in process memory only:
// after a restart each pod may cost one more futile wake per Machine. The zero value is
// ready to use. It is keyed by name, all a reconcile has left of a deleted pod; every
// pod in it has a re-check pending, which forgets it. Only the map is locked, since one
// pod is never reconciled twice at once.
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
	w := &podWake{uid: pod.UID, awaited: map[string]awaitedWake{}, holds: map[string]futileHold{}}
	p.byPod[key] = w
	return w
}

// forget drops what is remembered of the named pod.
func (p *podWakes) forget(pod types.NamespacedName) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byPod, pod)
}
