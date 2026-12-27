package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/scheduler"
)

// scaleUpRequeue is how often a still-pending pod is re-checked while a wake is
// in flight or after we wake a Machine, so we keep watching until the pod binds
// (at which point it is no longer Unschedulable and the predicate drops it).
const scaleUpRequeue = 30 * time.Second

// noFitRequeue is the slower re-check for a pod that nothing currently fits, so
// a Machine added or relabelled later is reconsidered without a Warning storm.
const noFitRequeue = 60 * time.Second

// readySettle is how long after reaching Ready a fitting Machine still counts as
// a wake in flight. A just-woken node often cannot take its pod yet — the GPU
// device plugin registers after the kubelet goes Ready — and without the window
// the pod's next reconcile would wake another Machine for it. Scale-down waits
// out the same window before judging the node empty (see settleRemaining), or it
// would power the node off before that pod binds.
//
// ponytail: a fixed window. A pod blocked for longer by something fit does not
// model counts as a futile wake after it (see podWake), a slow device plugin
// included.
const readySettle = 2 * time.Minute

// minCooldownRequeue floors the requeue we compute from a pool's cooldown
// expiry, so a near-zero remaining interval still yields a real wait rather than
// a hot loop racing the clock's resolution.
const minCooldownRequeue = time.Second

// reasonScaleUp is the Event reason emitted when a Machine is woken to host a
// pending pod.
const reasonScaleUp = "ScaleUp"

// reasonScaleUpBlocked is the Event reason emitted on a Pod when the only
// fitting Off Machine sits in a pool already at its maxNodes cap.
const reasonScaleUpBlocked = "ScaleUpBlocked"

// reasonNoFittingMachine is the Event reason emitted on a Pod that no Machine can
// be woken for, with the reason per Machine.
const reasonNoFittingMachine = "NoFittingMachine"

// maxReportedMachines bounds how many Machines one Event on a Pod names.
const maxReportedMachines = 5

// bootTaints are taints a cluster component puts on a node that is down and takes
// off again once the node has booted, so they do not keep a pod off it. The Cilium
// operator sets this one wherever no Cilium agent is running.
var bootTaints = []string{"node.cilium.io/agent-not-ready"}

// ScaleUpReconciler reacts to unschedulable pending Pods by waking a powered-off
// Machine that could host them. It does selection only: it sets the
// onp.zzzinho.github.io/wake-now annotation on the chosen Machine and lets MachineReconciler
// run the actual PowerOn -> Booting -> Ready path, so manual and automatic wake
// share one code path.
type ScaleUpReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// Clock reads the current time for cooldown math; injected so tests can drive
	// it with a fake clock. A PassiveClock is enough — cooldown is evaluated each
	// reconcile, not scheduled.
	Clock clock.PassiveClock
	// APIReader reads straight from the API server, bypassing the informer cache.
	// A pending pod's claims and their volumes are read through it with get alone,
	// so the controller needs no cluster-wide list/watch on PersistentVolumes or
	// claims. freshWakeHold also re-reads the candidate's pool, its Machines and
	// the Nodes of Failed members through it just before a wake, since the cache
	// may not yet show a wake or cooldown stamped a moment earlier. main.go wires
	// mgr.GetAPIReader().
	APIReader client.Reader
	// BootTimeout is the MachineReconciler's: how long a node whose power-on may
	// have landed can take to come up. See failedWakeHoldUntil.
	BootTimeout time.Duration

	// repeats sends the Events a waiting pod gets on every re-check.
	repeats repeatedEvents
	// wakes remembers what became of the wakes each pending pod waited for.
	wakes podWakes
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=nodepools,verbs=get;list;watch
// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=nodepools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=machines,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims;persistentvolumes,verbs=get

// Reconcile picks a powered-off Machine to wake for one unschedulable Pod. It is
// driven by the Pod, re-verifies candidacy (the watch predicate pre-filters, but
// state may have changed), and is idempotent: if a fitting wake is already in
// flight it waits rather than waking another node.
func (r *ScaleUpReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var pod corev1.Pod
	if err := r.Get(ctx, req.NamespacedName, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted between enqueue and now.
			r.wakes.forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() || !awaitsNode(&pod) {
		// Being deleted, bound or no longer Pending: it will not need a node.
		r.wakes.forget(req.NamespacedName)
		return ctrl.Result{}, nil
	}
	if !isScaleUpCandidate(&pod) {
		// The scheduler reports something else for now, such as an error of its own.
		// Its wakes are still remembered, so look again until it needs no node.
		return ctrl.Result{RequeueAfter: noFitRequeue}, nil
	}

	var pools v1alpha1.NodePoolList
	if err := r.List(ctx, &pools); err != nil {
		return ctrl.Result{}, fmt.Errorf("list nodepools: %w", err)
	}
	memberships, err := poolMemberships(ctx, r.Client, pools.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	volumesAllow, err := podVolumePredicate(ctx, r.APIReader, &pod)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := r.Clock.Now()
	wake := r.wakes.of(&pod)
	wake.keepOnly(memberships)

	// Walk every pool's members, fit-checking each against a synthetic Node that
	// describes how the Machine will look once Ready. We track, across all pools:
	// Off candidates we could wake (each carrying its pool so we can stamp that
	// pool's cooldown on wake), and whether a fitting wake is already in flight (a
	// wake whose success will satisfy this pod). The two per-pool guards — maxNodes
	// and cooldown.scaleUp — gate which Off members become candidates.
	var (
		candidates   []wakeCandidate
		wakeInFlight bool
		// maxedMsg explains a pool whose only obstacle to hosting this pod is its
		// maxNodes cap, so we can warn precisely (empty when none applies).
		maxedMsg string
		// recheck is how soon to look again when no Machine can be woken for now:
		// sooner than noFitRequeue when a cap slot or a futile hold lapses before.
		recheck = noFitRequeue
		// coolingUntil is the soonest a cooling-down pool's interval lifts, so the
		// pod can be requeued exactly then rather than on the slow noFit cadence.
		coolingUntil time.Time
		// notWoken says, per Machine, why it cannot be woken for this pod.
		notWoken = map[string]string{}
		// futile has the ones held back after a futile wake (see podWake).
		futile = map[string]bool{}
	)
	for i := range pools.Items {
		pool := &pools.Items[i]
		selector, err := metav1.LabelSelectorAsSelector(&pool.Spec.MachineSelector)
		if err != nil {
			// A malformed selector is an operator error that will not fix itself;
			// skip this pool rather than fail the whole reconcile.
			logger.Error(err, "skip pool with bad machineSelector", "pool", pool.Name)
			continue
		}

		var machines v1alpha1.MachineList
		if err := r.List(ctx, &machines, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return ctrl.Result{}, fmt.Errorf("list machines for pool %q: %w", pool.Name, err)
		}

		// Per-pool guards, computed once over the membership: a pool at its
		// maxNodes cap cannot wake any member; a pool still inside its
		// cooldown.scaleUp window cannot wake another member until it lifts.
		maxed, err := r.poolAtCap(ctx, r.Client, pool, machines.Items)
		if err != nil {
			return ctrl.Result{}, err
		}
		if maxed {
			recheck = min(recheck, r.capRecheck(machines.Items))
		}
		poolCoolingUntil := r.coolingUntil(pool)

		for j := range machines.Items {
			m := &machines.Items[j]
			real, err := backingNode(ctx, r.Client, m.Spec.NodeName)
			if err != nil {
				return ctrl.Result{}, err
			}
			bound, err := boundRequests(ctx, r.Client, m.Spec.NodeName)
			if err != nil {
				return ctrl.Result{}, err
			}
			if real == nil {
				// The Node was deleted while off (nodeRetention: Delete); its last
				// snapshot stands in, through the same rules as a real Node.
				real, bound = standInNode(m, bound)
			}
			fit := scheduler.Fit(&pod, nodeForMachine(m, pool, real, bound), volumesAllow)
			held, err := r.heldUntil(ctx, wake, m, fit.Fits && real != nil && isNodeReady(real), now)
			if err != nil {
				return ctrl.Result{}, err
			}
			if now.Before(held) {
				futile[m.Name] = true
				recheck = min(recheck, held.Sub(now))
				notWoken[m.Name] = "not waking it again until " + held.UTC().Format(time.RFC3339)
				continue
			}
			if fit.Fits && (isWaking(m) || settleRemaining(m, now) > 0) {
				wakeInFlight = true
				wake.await(m.Name)
				continue
			}
			if reason := whyNotWakeable(m, fit, memberships[m.Name]); reason != "" {
				notWoken[m.Name] = reason
				continue
			}
			// A fitting Off member, but the pool's guards may forbid waking it.
			if maxed {
				maxedMsg = r.capBlockedMessage(pool.Name, machines.Items)
				continue
			}
			if !poolCoolingUntil.IsZero() {
				if coolingUntil.IsZero() || poolCoolingUntil.Before(coolingUntil) {
					coolingUntil = poolCoolingUntil
				}
				continue
			}
			candidates = append(candidates, wakeCandidate{machine: m, pool: pool, lastHold: wake.holds[m.Name].length})
		}
	}

	// In-flight guard first: a fitting Machine is already booting (or already has
	// wake-now set), so waking another would over-provision. Scale-up is intentionally
	// one-pod-at-a-time; batching / bin-packing many pending pods is Phase 2.
	if wakeInFlight {
		logger.V(1).Info("wake already in flight for pod; waiting", "pod", req.NamespacedName)
		return ctrl.Result{RequeueAfter: scaleUpRequeue}, nil
	}

	if len(candidates) > 0 {
		// Best-fit across every pool's candidates: wake the smallest Machine that
		// still fits so a tiny pod does not wake a huge node.
		winner := bestCandidate(candidates)
		// The guards above read the cache, which may not yet show a wake another
		// pod's reconcile made a moment ago; judge them again on fresh state before
		// powering anything on.
		hold, err := r.freshWakeHold(ctx, winner)
		if err != nil {
			return ctrl.Result{}, err
		}
		if hold > 0 {
			logger.V(1).Info("fresh state holds the wake; waiting", "pod", req.NamespacedName, "machine", winner.machine.Name, "after", hold)
			// No longer than noFitRequeue: another pool may have a Machine to wake.
			return ctrl.Result{RequeueAfter: min(hold, noFitRequeue)}, nil
		}
		// Stamp the winning pool's cooldown anchor before waking, so a wake that
		// then fails to patch the Machine has not silently skipped rate-limiting.
		if err := r.stampScaleUp(ctx, winner.pool); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.requestWake(ctx, winner.machine); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(winner.machine, corev1.EventTypeNormal, reasonScaleUp,
			"waking machine %q to schedule pod %s/%s", winner.machine.Name, pod.Namespace, pod.Name)
		r.Recorder.Eventf(&pod, corev1.EventTypeNormal, reasonScaleUp,
			"waking machine %q to host pod", winner.machine.Name)

		// Keep checking until the pod schedules; once it binds it is no longer
		// Unschedulable and the predicate stops enqueueing it.
		return ctrl.Result{RequeueAfter: scaleUpRequeue}, nil
	}

	if !coolingUntil.IsZero() {
		// A fitting Off member exists but its pool is cooling down. Requeue when
		// the soonest cooldown lifts (clamped to a small floor, never negative) so we
		// wake promptly, and no later than the slow noFit re-check: until then a
		// Machine in another pool may come free.
		wait := min(max(coolingUntil.Sub(r.Clock.Now()), minCooldownRequeue), noFitRequeue)
		logger.V(1).Info("fitting off machine blocked by scale-up cooldown; waiting", "pod", req.NamespacedName, "after", wait)
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	if maxedMsg != "" {
		// The only fitting Off member sits in a pool at its maxNodes cap. Warn on
		// the Pod — a repeat of the same warning goes out only every
		// eventRepeatInterval — and re-check on the slow cadence in case the cap or
		// membership changes, or sooner when a held slot lapses.
		r.repeats.Event(r.Recorder, r.Clock.Now(), &pod, corev1.EventTypeWarning, reasonScaleUpBlocked, maxedMsg)
		return ctrl.Result{RequeueAfter: recheck}, nil
	}

	// Nothing in any pool can host this pod right now. Say why, and re-check on a
	// slower cadence so a Machine added or relabelled later is reconsidered.
	if len(notWoken) > 0 {
		eventtype, reason, message := corev1.EventTypeNormal, reasonNoFittingMachine, "no Machine to wake for this pod"
		if len(futile) > 0 {
			eventtype, reason = corev1.EventTypeWarning, reasonScaleUpFutile
			message += ", which was not scheduled on a node that was up and free for it (see its FailedScheduling Event)"
		}
		r.repeats.Event(r.Recorder, r.Clock.Now(), &pod, eventtype, reason, message+": "+perMachine(notWoken, futile))
	}
	logger.V(1).Info("no fitting off machine for pod", "pod", req.NamespacedName)
	return ctrl.Result{RequeueAfter: recheck}, nil
}

// whyNotWakeable says why a Machine cannot be woken for a pod, or "" when only its
// pool's guards are left to ask. pools is how many NodePools select it.
func whyNotWakeable(m *v1alpha1.Machine, fit scheduler.Result, pools int) string {
	switch {
	case m.Status.State == v1alpha1.MachineStateFailed:
		return "it is Failed"
	case m.Status.State == "":
		return "ONP has not taken it over yet, see its Events and the controller log"
	case m.Status.State == v1alpha1.MachineStateShuttingDown:
		return "it is being powered off"
	case m.Status.State != v1alpha1.MachineStateOff:
		// Not which state: each change of the message sends another Event.
		return "it is already on"
	case !fit.Fits:
		return fit.Reason
	case wakeRequested(m):
		return "its power-on keeps failing"
	case pools > 1:
		// No single policy to wake it under: whose maxNodes, whose template?
		return "more than one NodePool selects it"
	}
	return ""
}

// perMachine renders what is to be said of each Machine, by name, for an Event on a
// pod. The Machines in first come before the others, so the cut at maxReportedMachines
// spares them. Each group is named in sorted order, so the message stays the same while
// what is said does and a repeat is held back (repeatedEvents).
func perMachine(notes map[string]string, first map[string]bool) string {
	names := slices.SortedFunc(maps.Keys(notes), func(a, b string) int {
		if first[a] != first[b] {
			if first[a] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	var parts []string
	for _, name := range names[:min(len(names), maxReportedMachines)] {
		parts = append(parts, fmt.Sprintf("%s: %s", name, notes[name]))
	}
	if rest := len(names) - maxReportedMachines; rest > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", rest))
	}
	return strings.Join(parts, "; ")
}

// freshWakeHold re-reads the candidate's pool and members through APIReader and
// reports how long to wait before trying again when the fresh state forbids the
// wake, or zero when it allows it: the candidate is no longer an Off Machine
// waiting to be woken (another reconcile just woke it), the pool's
// cooldown.scaleUp has started, or its maxNodes is filled. It is called only once
// a candidate is chosen, so a reconcile that wakes nothing costs no API reads.
func (r *ScaleUpReconciler) freshWakeHold(ctx context.Context, c wakeCandidate) (time.Duration, error) {
	pool, members, err := freshPoolState(ctx, r.APIReader, c.pool)
	if err != nil {
		return 0, err
	}
	if self := memberNamed(members, c.machine.Name); self == nil || self.Status.State != v1alpha1.MachineStateOff || wakeRequested(self) {
		return scaleUpRequeue, nil
	}
	if until := r.coolingUntil(pool); !until.IsZero() {
		return max(until.Sub(r.Clock.Now()), minCooldownRequeue), nil
	}
	maxed, err := r.poolAtCap(ctx, r.APIReader, pool, members)
	if err != nil {
		return 0, err
	}
	if maxed {
		return r.capRecheck(members), nil
	}
	return 0, nil
}

// wakeCandidate is a fitting Off Machine paired with the pool it belongs to, so
// the selection can read that pool's guards and stamp its cooldown on wake.
type wakeCandidate struct {
	machine *v1alpha1.Machine
	pool    *v1alpha1.NodePool
	// lastHold is how long the pod was last held back from the Machine, zero if never.
	lastHold time.Duration
}

// stampScaleUp records that ONP just woke a Machine in this pool by writing
// status.LastScaleUpTime, the anchor for cooldown.scaleUp. It uses a MergeFrom
// status patch so it sends only that one field: NodePoolReconciler also patches
// this status (TotalMachines/ReadyMachines) with a MergeFrom patch, and two
// field-scoped merge patches do not clobber each other.
func (r *ScaleUpReconciler) stampScaleUp(ctx context.Context, pool *v1alpha1.NodePool) error {
	orig := pool.DeepCopy()
	now := metav1.NewTime(r.Clock.Now())
	pool.Status.LastScaleUpTime = &now
	if err := r.Status().Patch(ctx, pool, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("stamp scale-up time on nodepool %q: %w", pool.Name, err)
	}
	return nil
}

// requestWake sets the one-shot wake-now annotation via a merge patch so it does
// not clobber concurrent spec edits, mirroring removeWakeAnnotation.
func (r *ScaleUpReconciler) requestWake(ctx context.Context, m *v1alpha1.Machine) error {
	patch := client.MergeFrom(m.DeepCopy())
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations[v1alpha1.AnnotationWakeNow] = v1alpha1.AnnotationWakeNowValue
	if err := r.Patch(ctx, m, patch); err != nil {
		return fmt.Errorf("set wake-now annotation on machine %q: %w", m.Name, err)
	}
	return nil
}

// nodeForMachine builds the synthetic Node a Machine will present once Ready.
// It starts from the real Node object when one exists — a powered-off node keeps
// its Node object — because the labels the kubelet and node-feature discovery
// put there (kubernetes.io/os, arch, GPU product labels) are back the moment it
// boots, and an operator's cordon or taint survives the boot too. Over that come
// the pool Template labels, then the Machine's own Labels (Machine wins on
// conflict), and the Template taints. Lifecycle taints (node.kubernetes.io/*)
// only describe the node being down and are dropped, as is a cordon ONP placed
// itself, which the wake lifts. Allocatable is the room left once it is up (see
// syntheticAllocatable); bound holds the requests of pods still bound to it.
func nodeForMachine(m *v1alpha1.Machine, pool *v1alpha1.NodePool, real *corev1.Node, bound corev1.ResourceList) *corev1.Node {
	labels := map[string]string{corev1.LabelHostname: m.Spec.NodeName}
	var taints []corev1.Taint
	var cordoned bool
	if real != nil {
		for k, v := range real.Labels {
			labels[k] = v
		}
		taints = persistentTaints(real.Spec.Taints)
		_, onpCordon := real.Annotations[v1alpha1.AnnotationCordonedByONP]
		cordoned = real.Spec.Unschedulable && !onpCordon
	}
	for k, v := range pool.Spec.Template.Labels {
		labels[k] = v
	}
	for k, v := range m.Spec.Labels {
		labels[k] = v
	}
	for _, t := range pool.Spec.Template.Taints {
		taints, _ = mergeTaint(taints, t)
	}

	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   m.Spec.NodeName,
			Labels: labels,
		},
		Spec: corev1.NodeSpec{Taints: taints, Unschedulable: cordoned},
		Status: corev1.NodeStatus{
			Allocatable: syntheticAllocatable(m.Spec.Capacity, real, bound),
		},
	}
}

// syntheticAllocatable is the room a Machine's node will offer once Ready. Per
// native resource (cpu, memory, ...) it takes the declared capacity capped by the
// allocatable the Node last reported — kubelet reservations come off the top. A
// declared extended resource (nvidia.com/gpu) is not capped: a device plugin that
// had not registered yet, or had just stopped, reports it as 0, and that 0 would
// keep the node from ever being woken for the pods it exists for. A resource the
// Machine does not declare comes from the Node.
// The requests of pods still bound to the node (DaemonSet pods stay bound while
// it is off, and the scheduler counts them) are subtracted, floored at zero.
func syntheticAllocatable(capacity corev1.ResourceList, real *corev1.Node, bound corev1.ResourceList) corev1.ResourceList {
	out := capacity.DeepCopy()
	if out == nil {
		out = corev1.ResourceList{}
	}
	if real != nil {
		for name, reported := range real.Status.Allocatable {
			declared, ok := out[name]
			if !ok || (!isExtendedResource(name) && reported.Cmp(declared) < 0) {
				out[name] = reported.DeepCopy()
			}
		}
	}
	for name, used := range bound {
		avail, ok := out[name]
		if !ok {
			continue
		}
		avail.Sub(used)
		if avail.Sign() < 0 {
			avail = resource.Quantity{}
		}
		out[name] = avail
	}
	return out
}

// isExtendedResource reports whether name is a domain-qualified resource such as
// a device plugin's nvidia.com/gpu, as opposed to a native one (cpu, memory,
// ephemeral-storage, hugepages-*).
func isExtendedResource(name corev1.ResourceName) bool {
	return strings.Contains(string(name), "/")
}

// boundRequests sums the requests of pods bound to nodeName that will still hold
// their place once it boots: everything but finished pods and pods already being
// deleted, which the kubelet clears as it comes up.
func boundRequests(ctx context.Context, c client.Client, nodeName string) (corev1.ResourceList, error) {
	return requestsOnNode(ctx, c, nodeName, holdsPlace)
}

// daemonSetRequests sums the requests of the DaemonSet pods bound to nodeName
// that still hold their place (see holdsPlace).
func daemonSetRequests(ctx context.Context, c client.Client, nodeName string) (corev1.ResourceList, error) {
	return requestsOnNode(ctx, c, nodeName, func(pod *corev1.Pod) bool {
		return holdsPlace(pod) && ownedByDaemonSet(pod)
	})
}

// holdsPlace reports whether a pod bound to a node still takes room there: it is
// neither finished nor already being deleted.
func holdsPlace(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

// requestsOnNode sums the requests of the pods bound to nodeName that include
// accepts.
func requestsOnNode(ctx context.Context, c client.Client, nodeName string, include func(*corev1.Pod) bool) (corev1.ResourceList, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.MatchingFields{IndexPodNodeName: nodeName}); err != nil {
		return nil, fmt.Errorf("list pods on node %q: %w", nodeName, err)
	}
	total := corev1.ResourceList{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !include(pod) {
			continue
		}
		for name, q := range resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{}) {
			sum := total[name]
			sum.Add(q)
			total[name] = sum
		}
	}
	return total, nil
}

// backingNode returns the named Node, or nil when it does not exist (a Machine
// whose node never joined).
func backingNode(ctx context.Context, c client.Client, nodeName string) (*corev1.Node, error) {
	if nodeName == "" {
		return nil, nil
	}
	var node corev1.Node
	if err := c.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get node %q: %w", nodeName, err)
	}
	return &node, nil
}

// persistentTaints returns the taints that will still be on the node once it
// boots: everything but the node.kubernetes.io/* lifecycle taints the node
// controller sets while a node is NotReady, unreachable or cordoned, and the
// bootTaints.
func persistentTaints(taints []corev1.Taint) []corev1.Taint {
	var kept []corev1.Taint
	for _, t := range taints {
		if strings.HasPrefix(t.Key, "node.kubernetes.io/") || slices.Contains(bootTaints, t.Key) {
			continue
		}
		kept = append(kept, t)
	}
	return kept
}

// bestCandidate returns the candidate whose Machine is smallest by capacity,
// ordered by milliCPU, then memory bytes, then name for determinism. One that was
// held back comes after those that never were: when maxNodes or a cooldown outlasts
// its hold, it would otherwise be picked every time and they never. The slice is
// non-empty.
func bestCandidate(candidates []wakeCandidate) wakeCandidate {
	sort.Slice(candidates, func(i, j int) bool {
		if x, y := candidates[i].lastHold, candidates[j].lastHold; x != y {
			return x < y
		}
		a, b := candidates[i].machine, candidates[j].machine
		if c := cpuMilli(a).Cmp(*cpuMilli(b)); c != 0 {
			return c < 0
		}
		if c := memBytes(a).Cmp(*memBytes(b)); c != 0 {
			return c < 0
		}
		return a.Name < b.Name
	})
	return candidates[0]
}

// podVolumePredicate returns the fit rule of the claims the pod mounts
// (persistentVolumeClaim and generic ephemeral volumes): the node must satisfy the
// required node affinity of every PersistentVolume bound to one. No node fits while
// a claim does not exist: the pod is not waiting on a node. An unbound claim adds
// nothing, since a WaitForFirstConsumer volume is provisioned where the pod lands.
func podVolumePredicate(ctx context.Context, reader client.Reader, pod *corev1.Pod) (scheduler.Predicate, error) {
	var required []*corev1.NodeSelector
	for _, vol := range pod.Spec.Volumes {
		var claim string
		switch {
		case vol.PersistentVolumeClaim != nil:
			claim = vol.PersistentVolumeClaim.ClaimName
		case vol.Ephemeral != nil:
			claim = pod.Name + "-" + vol.Name
		default:
			continue
		}
		var pvc corev1.PersistentVolumeClaim
		if err := reader.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: claim}, &pvc); err != nil {
			if apierrors.IsNotFound(err) {
				reason := fmt.Sprintf("PersistentVolumeClaim %q does not exist", claim)
				return func(*corev1.Pod, *corev1.Node) string { return reason }, nil
			}
			return nil, fmt.Errorf("get claim %s/%s: %w", pod.Namespace, claim, err)
		}
		if pvc.Spec.VolumeName == "" {
			continue
		}
		var pv corev1.PersistentVolume
		if err := reader.Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, &pv); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get volume %s: %w", pvc.Spec.VolumeName, err)
		}
		if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
			required = append(required, pv.Spec.NodeAffinity.Required)
		}
	}
	return scheduler.VolumeNodeAffinity(required), nil
}

// poolMemberships counts, per Machine name, how many of pools select it.
func poolMemberships(ctx context.Context, c client.Client, pools []v1alpha1.NodePool) (map[string]int, error) {
	counts := map[string]int{}
	for i := range pools {
		selector, err := metav1.LabelSelectorAsSelector(&pools[i].Spec.MachineSelector)
		if err != nil {
			continue
		}
		var machines v1alpha1.MachineList
		if err := c.List(ctx, &machines, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, fmt.Errorf("list machines for pool %q: %w", pools[i].Name, err)
		}
		for j := range machines.Items {
			counts[machines.Items[j].Name]++
		}
	}
	return counts, nil
}

// poolAtCap reports whether waking another member of this pool would exceed its
// maxNodes. A nil MaxNodes is unbounded. The count is the members that take a
// slot (see countsAgainstCap); reader serves the Nodes it checks.
func (r *ScaleUpReconciler) poolAtCap(ctx context.Context, reader client.Reader, pool *v1alpha1.NodePool, members []v1alpha1.Machine) (bool, error) {
	if pool.Spec.MaxNodes == nil {
		return false, nil
	}
	var active int32
	for i := range members {
		counts, err := r.countsAgainstCap(ctx, reader, &members[i])
		if err != nil {
			return false, err
		}
		if counts {
			active++
		}
	}
	return active >= *pool.Spec.MaxNodes, nil
}

// countsAgainstCap reports whether a member takes a maxNodes slot: it is active
// (isActive), or it is Failed while its Node is still up — a template the Node
// refuses keeps it out of service, a power-off that never landed leaves it
// running — so it is a powered-on node the cap must see. A Failed Machine whose
// last power-on may yet bring its node up also counts until that boot would have
// timed out (failedWakeHolding).
func (r *ScaleUpReconciler) countsAgainstCap(ctx context.Context, reader client.Reader, m *v1alpha1.Machine) (bool, error) {
	if isActive(m) {
		return true, nil
	}
	if m.Status.State != v1alpha1.MachineStateFailed {
		return false, nil
	}
	if _, held := r.failedWakeHolding(m); held {
		return true, nil
	}
	return nodeIsReady(ctx, reader, m.Spec.NodeName)
}

// failedWakeHoldUntil reports until when a Failed Machine holds a maxNodes slot
// with its Node NotReady, because it was failed while its wake may still bring
// the host up (failedMidWake). ONP's last power-on went out just before the
// failure, so the hold lasts one boot timeout from it, the Ready condition's
// transition: the time a boot begun then is allowed. It reports false for a
// Machine failed any other way.
func failedWakeHoldUntil(m *v1alpha1.Machine, bootTimeout time.Duration) (time.Time, bool) {
	if m.Status.State != v1alpha1.MachineStateFailed {
		return time.Time{}, false
	}
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse || !failedMidWake(c.Reason) {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Add(bootTimeout), true
}

// failedWakeHolding reports whether a Failed Machine holds its maxNodes slot now
// for a wake that may still land, and until when: the window failedWakeHoldUntil
// gives has not run out. The cap count, its re-check and the ScaleUpBlocked
// message all ask this, so they agree on which Machines hold a slot.
func (r *ScaleUpReconciler) failedWakeHolding(m *v1alpha1.Machine) (time.Time, bool) {
	until, ok := failedWakeHoldUntil(m, r.BootTimeout)
	if !ok || !r.Clock.Now().Before(until) {
		return time.Time{}, false
	}
	return until, true
}

// failedMidWake reports whether a Failed Machine's Ready reason ends a wake whose
// host may still come up. A power-on that kept answering with an error may have
// been sent all the same (the agent broadcast the packet, then the request timed
// out), or the host was switched on by hand (reasonPowerOnTimeout). A boot that
// ran out of time had its power-on re-sent to the end and may be slow rather than
// dead: a packet taken late, a long POST (reasonBootTimeout).
func failedMidWake(reason string) bool {
	return reason == reasonPowerOnTimeout || reason == reasonBootTimeout
}

// capRecheck returns how long to wait before judging a pool at its maxNodes cap
// again: the slow re-check, or less when a member's failed-wake hold
// (failedWakeHolding) lapses sooner, so a pod blocked by it is reconsidered as
// soon as the slot frees.
func (r *ScaleUpReconciler) capRecheck(members []v1alpha1.Machine) time.Duration {
	wait := noFitRequeue
	now := r.Clock.Now()
	for i := range members {
		if until, held := r.failedWakeHolding(&members[i]); held {
			wait = min(wait, max(until.Sub(now), minCooldownRequeue))
		}
	}
	return wait
}

// capBlockedMessage is the ScaleUpBlocked message for a pod that only a member of
// a pool at its maxNodes cap would fit. It names the members that hold a slot
// with no node up, so an operator sees what to fix and when the slot frees: a
// wake whose power-on keeps failing, and a failed wake that may still bring its
// node up (failedWakeHolding, the rule the cap count uses) with the instant its
// hold ends. The instant rather than the time left, and names in sorted order,
// keep the message the same on each re-check, so a repeat is held back as one
// (repeatedEvents) and the recorder folds the ones sent into one Event.
func (r *ScaleUpReconciler) capBlockedMessage(pool string, members []v1alpha1.Machine) string {
	var holds []string
	if failing := failingWakes(members); len(failing) > 0 {
		holds = append(holds, fmt.Sprintf("Machine(s) %s hold a slot while their power-on keeps failing", strings.Join(failing, ", ")))
	}
	var failed []string
	for i := range members {
		if until, held := r.failedWakeHolding(&members[i]); held {
			failed = append(failed, fmt.Sprintf("Machine %q failed its wake and holds a slot until %s in case its node still comes up",
				members[i].Name, until.UTC().Format(time.RFC3339)))
		}
	}
	sort.Strings(failed)
	holds = append(holds, failed...)
	msg := fmt.Sprintf("pool %q is at its maxNodes cap; not waking a node for this pod", pool)
	if len(holds) > 0 {
		msg += " (" + strings.Join(holds, "; ") + ")"
	}
	return msg
}

// failingWakes names, in sorted order, the members that are Off with a wake whose
// power-on keeps failing: each holds a maxNodes slot (isActive) until its retry
// timeout fails it.
func failingWakes(members []v1alpha1.Machine) []string {
	var names []string
	for i := range members {
		m := &members[i]
		if _, open := powerOnFailingSince(m); open && m.Status.State == v1alpha1.MachineStateOff && wakeRequested(m) {
			names = append(names, m.Name)
		}
	}
	sort.Strings(names)
	return names
}

// isActive reports whether a Machine counts against its pool's maxNodes cap: it
// is powered on or transitioning while on (Ready, Booting, Draining,
// ShuttingDown), or it is Off or Failed but already triggered to wake.
func isActive(m *v1alpha1.Machine) bool {
	switch m.Status.State {
	case v1alpha1.MachineStateReady,
		v1alpha1.MachineStateBooting,
		v1alpha1.MachineStateDraining,
		v1alpha1.MachineStateShuttingDown:
		return true
	case v1alpha1.MachineStateOff, v1alpha1.MachineStateFailed:
		return wakeRequested(m)
	default:
		return false
	}
}

// coolingUntil returns the instant a pool's scale-up cooldown lifts, or the zero
// time if the pool is not rate-limited right now (no cooldown configured, no
// prior scale-up, or the interval has already elapsed).
func (r *ScaleUpReconciler) coolingUntil(pool *v1alpha1.NodePool) time.Time {
	cd := pool.Spec.Cooldown.ScaleUp
	last := pool.Status.LastScaleUpTime
	if cd == nil || last == nil {
		return time.Time{}
	}
	expiry := last.Time.Add(cd.Duration)
	if !r.Clock.Now().Before(expiry) {
		return time.Time{}
	}
	return expiry
}

// cpuMilli returns the Machine's declared CPU capacity; absent reads as zero.
func cpuMilli(m *v1alpha1.Machine) *resource.Quantity {
	q := m.Spec.Capacity[corev1.ResourceCPU]
	return &q
}

// memBytes returns the Machine's declared memory capacity; absent reads as zero.
func memBytes(m *v1alpha1.Machine) *resource.Quantity {
	q := m.Spec.Capacity[corev1.ResourceMemory]
	return &q
}

// isWaking reports whether a Machine already has a wake in progress that will
// satisfy a pending pod: it is Booting, or it is Off or Failed with the wake-now
// trigger already set (the MachineReconciler has not yet advanced it to Booting).
func isWaking(m *v1alpha1.Machine) bool {
	if m.Status.State == v1alpha1.MachineStateBooting {
		return true
	}
	if (m.Status.State != v1alpha1.MachineStateOff && m.Status.State != v1alpha1.MachineStateFailed) || !wakeRequested(m) {
		return false
	}
	// A wake whose last power-on failed is not in flight: the controller keeps
	// retrying it, but the pod may be served by another Machine meanwhile.
	_, failing := powerOnFailingSince(m)
	return !failing
}

// awaitsNode reports whether a Pod is still to be placed: unbound and Pending.
func awaitsNode(pod *corev1.Pod) bool {
	return pod.Spec.NodeName == "" && pod.Status.Phase == corev1.PodPending
}

// isScaleUpCandidate reports whether a Pod needs a node woken for it: it awaits a
// node, and the scheduler marked it PodScheduled=False with reason Unschedulable.
func isScaleUpCandidate(pod *corev1.Pod) bool {
	if !awaitsNode(pod) {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled {
			return c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
		}
	}
	return false
}

// SetupWithManager wires the reconciler to watch only unschedulable pending
// Pods, so it does not reconcile every Pod in the cluster. RequeueAfter drives
// the re-checks; no Machine watch is needed.
func (r *ScaleUpReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Pod{}, builder.WithPredicates(unschedulablePodPredicate())).
		Named("scaleup").
		Complete(r)
}

// unschedulablePodPredicate admits only Pods that currently need a node woken,
// on both Create and Update, so the work queue stays tight.
func unschedulablePodPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isScaleUpCandidate(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			pod, ok := e.ObjectNew.(*corev1.Pod)
			return ok && isScaleUpCandidate(pod)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
