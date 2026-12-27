package controller

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// reasonScaleUpFutile is the Event reason emitted on a Pod that no Machine can be woken
// for, instead of NoFittingMachine, when one or more are held back after a futile wake.
const reasonScaleUpFutile = "ScaleUpFutile"

// podWake is what became of the wakes one pending pod waited for, by Machine name.
type podWake struct {
	uid types.UID
	// awaited has the Machines whose wake the pod waited for, its own wake or one in
	// flight for another pod that would serve it too, until one turns out futile.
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

// awaitedWake is how long the node of a Machine has been open to the pod: Ready, with
// room for it and no other workload.
type awaitedWake struct {
	// since is when the node came open (see inServiceSince), or was last seen not open.
	// It is zero until the Machine is seen Ready.
	since time.Time
	// before is how long it was open in earlier wakes, each drained too soon to judge.
	before time.Duration
}

// await notes that the pod waits for the named Machine's wake.
func (w *podWake) await(machine string) {
	if _, ok := w.awaited[machine]; !ok {
		w.awaited[machine] = awaitedWake{}
	}
}

// observe takes in what an awaited Machine looks like now, and whether its node is open
// to the pod. It reports whether the wake was futile: the node was open for readySettle
// and the pod is still pending. A node powered off between two looks was open until its
// drain began; a lost node has at most the drain of an earlier wake. A node that other
// workload used first may be drained sooner than that on every wake, so the time it was
// open adds up over wakes.
func (w *podWake) observe(m *v1alpha1.Machine, open bool, now time.Time) bool {
	seen := w.awaited[m.Name]
	if m.Status.State != v1alpha1.MachineStateReady {
		if drain := m.Status.DrainStartTime; drain != nil && !seen.since.IsZero() && drain.After(seen.since) {
			seen.before += drain.Sub(seen.since)
		}
		seen.since = time.Time{}
		w.awaited[m.Name] = seen
		return seen.before >= readySettle
	}
	if start, ok := inServiceSince(m); !open || !ok {
		seen.since = now
	} else if start.After(seen.since) {
		seen.since = start
	}
	w.awaited[m.Name] = seen
	return now.Sub(seen.since) >= readySettle
}

// inServiceSince is when the node of a Ready Machine began to take pods: when it went
// Ready, or when a drain was stopped after that, which had it cordoned until then. It
// reports false when the Machine has no Ready condition.
func inServiceSince(m *v1alpha1.Machine) (time.Time, bool) {
	ready := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionReady)
	if ready == nil {
		return time.Time{}, false
	}
	drain := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionDrainSucceeded)
	if drain != nil && drain.Status == metav1.ConditionFalse && drain.LastTransitionTime.After(ready.LastTransitionTime.Time) {
		return drain.LastTransitionTime.Time, true
	}
	return ready.LastTransitionTime.Time, true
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

// heldUntil judges the wake of m, if the pod waited for it (see podWake.observe), and
// returns until when m is held back from the pod, a time gone by when it is not. A
// Machine held back is neither woken for the pod nor waited for when another pod wakes
// it: it is known not to take this one.
func (r *ScaleUpReconciler) heldUntil(ctx context.Context, w *podWake, m *v1alpha1.Machine, usable bool, now time.Time) (time.Time, error) {
	if _, ok := w.awaited[m.Name]; ok {
		workload, err := podsKeepingNodeOn(ctx, r.Client, m.Spec.NodeName)
		if err != nil {
			return time.Time{}, fmt.Errorf("list workload pods on node %q: %w", m.Spec.NodeName, err)
		}
		if w.observe(m, usable && len(workload) == 0, now) {
			w.hold(m.Name, now)
		}
	}
	return w.holds[m.Name].until, nil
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
