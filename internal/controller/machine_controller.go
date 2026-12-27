// Package controller holds the onp-controller reconcilers. MachineReconciler
// owns the Machine power lifecycle: it reacts to the onp.zzzinho.github.io/wake-now annotation,
// issues a power-on through the configured PowerProvider, and advances
// Machine.status.state — the single source of truth — as the backing Node comes
// up. Every reconcile recomputes state from status, the Node, and the
// annotation, so the controller is idempotent across restarts.
//
// It drives the whole lifecycle: the wake path (Off -> Booting -> Ready, with a
// boot-timeout to Failed), the drain path (Ready -> Draining -> ShuttingDown
// -> Off), and the ways out of Failed (failed.go).
package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/metrics"
	"github.com/zzzinho/on-prem-node-provisioner/internal/power"
)

// IndexMachineNodeName is the field-index key over Machine.spec.nodeName. The
// Node->Machine mapper queries it so the Machine backing a Node is found by the
// link, not by assuming Machine.name == Node.name. main.go registers the same
// index on the manager's cache.
const IndexMachineNodeName = "spec.nodeName"

// IndexPodNodeName is the field-index key over Pod.spec.nodeName. reconcileDraining
// queries it to list a node's pods server-side rather than listing every pod in
// the cluster and filtering. main.go registers the matching index on the cache.
const IndexPodNodeName = "spec.nodeName"

// bootPollInterval bounds how often a Booting Machine is re-reconciled while we
// wait for its Node to go Ready, in case the Node watch misses the transition.
// It is also the requeue floor when the remaining boot budget is larger.
const bootPollInterval = 15 * time.Second

// Event reasons surfaced on Machine objects. Kept as constants so the strings
// operators grep for stay stable.
const (
	reasonWaking           = "Waking"
	reasonPowerOnFailed    = "PowerOnFailed"
	reasonPowerOnTimeout   = "PowerOnTimeout"
	reasonReady            = "Ready"
	reasonBootTimeout      = "BootTimeout"
	reasonPoweredOff       = "PoweredOff"
	reasonDraining         = "Draining"
	reasonDrainSucceeded   = "DrainSucceeded"
	reasonDrainTimeout     = "DrainTimeout"
	reasonUncordoned       = "Uncordoned"
	reasonShutdownTimeout  = "ShutdownTimeout"
	reasonNodeLost         = "NodeLost"
	reasonCapacityDrift    = "CapacityDrift"
	reasonPoolConflict     = "PoolConflict"
	reasonDrainRefused     = "DrainRefused"
	reasonScaleDownAborted = "ScaleDownAborted"
	reasonDuplicateNode    = "DuplicateNode"
	reasonReservedLabel    = "ReservedLabel"
	reasonTemplateRejected = "TemplateRejected"
	reasonAdopted          = "Adopted"
	reasonNodeDeleted      = "NodeDeleted"
	reasonNodeRetained     = "NodeRetained"
	reasonNodeDeleteFailed = "NodeDeleteFailed"
)

// Reasons of the DrainSucceeded condition while a drain runs (status Unknown).
// They record who asked for it, and only an operator's drain may evict. Written
// with the move into Draining, they survive a restart between any two writes.
const (
	drainByOperator  = "RequestedByOperator"
	drainByScaleDown = "RequestedByScaleDown"
)

// duplicateNodeRecheck is how often a Machine held because another Machine
// claims its Node re-checks, so removing the duplicate releases it without
// waiting for an unrelated event.
const duplicateNodeRecheck = time.Minute

// shutdownPollInterval bounds how often a ShuttingDown Machine is re-reconciled
// while we wait for its Node to go NotReady, in case the Node watch misses the
// transition. It mirrors bootPollInterval on the wake path.
const shutdownPollInterval = 15 * time.Second

// drainPollInterval bounds how often a Draining Machine is re-reconciled while
// evictions are in flight: after issuing evictions we requeue this often to
// re-list the node and check whether it has emptied. It is also how often we
// re-evaluate the drain timeout.
const drainPollInterval = 10 * time.Second

// nodeReleaseRetryInterval is how soon an Off Machine retries deleting its Node
// after the delete lost a race with another writer of the Node (a Conflict on the
// resourceVersion precondition). The node controller marks the Node NotReady in
// the same instant ONP confirms the power-off, so this is the usual case, not an
// error; the retry does not wait on a further Node event to come.
const nodeReleaseRetryInterval = time.Second

// minDrainTimeout is the shortest drain budget honored: one poll for the cordon to
// settle and one to see the node empty. The CRD refuses less; should a NodePool get
// past it, an empty node would go from Draining back to Ready over and over.
const minDrainTimeout = 2 * drainPollInterval

// defaultDrainTimeout is the drain budget used when the Machine's NodePool sets
// no drain.timeoutSeconds (or no pool matches). It mirrors DESIGN.md 3.3.
const defaultDrainTimeout = 300 * time.Second

// mirrorPodAnnotation marks a static (mirror) pod created by a kubelet from a
// manifest, not by the API server. Such pods cannot be evicted — deleting the
// mirror does nothing to the static pod — so the drain skips them.
const mirrorPodAnnotation = "kubernetes.io/config.mirror"

// MachineReconciler advances Machine.status.state along the wake path.
type MachineReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Registry *power.Registry
	// BootTimeout is how long a Machine may stay Booting before it is failed.
	BootTimeout time.Duration
	// PowerOnRetryTimeout is how long an Off Machine's wake may keep failing at the
	// provider (the command itself errors: agent down, rejected, misconfigured)
	// before the Machine is failed. Until then the wake is retried and holds its
	// pool's maxNodes slot; past it the slot is freed for another Machine.
	PowerOnRetryTimeout time.Duration
	// ShutdownTimeout is how long a Machine may stay ShuttingDown — waiting for its
	// backing Node to go NotReady — before it is failed. It bounds the only state
	// that otherwise polls indefinitely: if the power-off never lands (the agent
	// did not run, or the board powered itself back on), the Machine fails instead
	// of polling forever.
	ShutdownTimeout time.Duration
	// NodeLossGracePeriod is how long a Ready Machine's backing Node may stay
	// NotReady — without ONP having started a drain — before the Machine falls back
	// to Off. The grace window absorbs brief kubelet blips so a transient NotReady
	// does not flap the Machine; a sustained loss (an external power-off) drops it
	// to Off, whence scale-up can wake it again.
	NodeLossGracePeriod time.Duration
	Recorder            record.EventRecorder
	// Clock reads the current time for boot-timeout math; injected so tests can
	// drive it with a fake clock. A PassiveClock is enough — the timeout is
	// evaluated each reconcile, not scheduled.
	Clock clock.PassiveClock
	// Evict issues a single pod eviction through the Eviction API. It is injected
	// so tests can stub it: the fake client's eviction subresource deletes the
	// pod unconditionally and never returns the PDB-blocked TooManyRequests we
	// must handle, so a real eviction path is untestable against it. nil falls
	// back to the controller-runtime Eviction subresource (wired in
	// SetupWithManager).
	Evict func(ctx context.Context, pod *corev1.Pod) error
	// APIReader reads straight from the API server, bypassing the informer cache.
	// The drain's last emptiness check goes through it before the node is handed
	// to the irreversible power-off leg. main.go wires mgr.GetAPIReader().
	APIReader client.Reader

	// repeats sends the Events of conditions found again on every pass.
	repeats repeatedEvents
}

// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=machines,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=machines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=onp.zzzinho.github.io,resources=nodepools,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives one Machine toward the correct state. It is a pure function
// of the Machine's status, the backing Node's readiness, and the wake-now
// annotation, so a fresh reconcile after a restart lands in the same place.
func (r *MachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var m v1alpha1.Machine
	if err := r.Get(ctx, req.NamespacedName, &m); err != nil {
		// Not found means the Machine was deleted between enqueue and now;
		// nothing to reconcile.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// A Node claimed by more than one Machine has no single source of truth, so
	// none of them may act on it until an operator removes the duplicate.
	others, err := otherMachinesOnNode(ctx, r.Client, &m)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(others) > 0 {
		r.repeats.Event(r.Recorder, r.Clock.Now(), &m, corev1.EventTypeWarning, reasonDuplicateNode,
			fmt.Sprintf("Node %q is also claimed by Machine(s) %s; holding all power actions until only one Machine claims it",
				m.Spec.NodeName, strings.Join(others, ", ")))
		return ctrl.Result{RequeueAfter: duplicateNodeRecheck}, nil
	}

	switch m.Status.State {
	case "":
		return r.initialize(ctx, &m)
	case v1alpha1.MachineStateOff:
		return r.reconcileOff(ctx, &m)
	case v1alpha1.MachineStateBooting:
		return r.reconcileBooting(ctx, &m)
	case v1alpha1.MachineStateReady:
		return r.reconcileReady(ctx, &m)
	case v1alpha1.MachineStateDraining:
		return r.reconcileDraining(ctx, &m)
	case v1alpha1.MachineStateShuttingDown:
		return r.reconcileShuttingDown(ctx, &m)
	case v1alpha1.MachineStateFailed:
		return r.reconcileFailed(ctx, &m)
	default:
		logger.V(1).Info("no-op state", "state", m.Status.State)
		return ctrl.Result{}, nil
	}
}

// initialize stamps an unset Machine to Off so every later transition starts
// from a known state.
func (r *MachineReconciler) initialize(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	m.Status.State = v1alpha1.MachineStateOff
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("initialize machine %q to Off: %w", m.Name, err)
	}
	// Re-reconcile immediately so the wake-now annotation (if present) is acted
	// on without waiting for another event.
	return ctrl.Result{Requeue: true}, nil
}

// reconcileOff wakes the node when the wake-now annotation is set. A power-on
// failure leaves the Machine in Off and requeues; only an accepted command
// moves it to Booting, because PowerOn success is not boot success.
func (r *MachineReconciler) reconcileOff(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	// Drop a stale drain-now: it is a one-shot trigger only honored in Ready, so a
	// leftover on an Off Machine (set by hand, or surviving a failed cleanup patch)
	// must not re-drain the node the moment it is next woken to Ready.
	if err := r.removeDrainAnnotation(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	// Under nodeRetention: Delete the Node goes first, before any power-on: once the
	// board is on, its kubelet may already be using the old Node, and a running
	// kubelet does not register a deleted one again.
	retryRelease, err := r.releaseNode(ctx, m)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A Node that is up while its Machine reads Off — back after a node loss,
	// powered on by hand, or a Machine created over a running node — is adopted as
	// it is: no power-on, straight to Ready, so a running host is never reported
	// (and left) as off.
	ready, err := nodeIsReady(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check node %q readiness: %w", m.Spec.NodeName, err)
	}
	if ready {
		r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonAdopted,
			"Node %q is already Ready; adopting it without a power-on", m.Spec.NodeName)
		return r.promoteToReady(ctx, m)
	}
	if !wakeRequested(m) {
		// A wake withdrawn while its power-on was failing is over; the next wake
		// gets its own retry timeout.
		if closePowerOnFailure(m) {
			if err := r.Status().Update(ctx, m); err != nil {
				return ctrl.Result{}, fmt.Errorf("clear power-on failure on machine %q: %w", m.Name, err)
			}
		}
		if retryRelease {
			return ctrl.Result{RequeueAfter: nodeReleaseRetryInterval}, nil
		}
		return ctrl.Result{}, nil
	}

	if err := r.powerOn(ctx, m); err != nil {
		metrics.RecordPowerOn(m.Spec.Power.Provider, err)
		// Agent unreachable, bad config, etc. Stay Off and retry until the retry
		// timeout; past it, fail so the wake stops holding a maxNodes slot.
		log.FromContext(ctx).Error(err, "power-on failed", "machine", m.Name)
		now := r.Clock.Now()
		r.repeats.Event(r.Recorder, now, m, corev1.EventTypeWarning, reasonPowerOnFailed,
			fmt.Sprintf("power-on failed: %v", err))
		recordPowerOnFailure(m, err, now)
		if powerOnRetryExpired(m, now, r.PowerOnRetryTimeout) {
			msg := fmt.Sprintf("power-on kept failing for %s: %v", r.PowerOnRetryTimeout, err)
			setCondition(m, v1alpha1.ConditionPowerOnSucceeded, metav1.ConditionFalse, reasonPowerOnTimeout, msg)
			return ctrl.Result{}, r.fail(ctx, m, reasonPowerOnTimeout, msg)
		}
		if uerr := r.Status().Update(ctx, m); uerr != nil {
			return ctrl.Result{}, fmt.Errorf("update machine %q after power-on failure: %w", m.Name, uerr)
		}
		return ctrl.Result{RequeueAfter: r.requeueForPowerOn(m, now)}, nil
	}

	metrics.RecordPowerOn(m.Spec.Power.Provider, nil)
	now := metav1.NewTime(r.Clock.Now())
	m.Status.State = v1alpha1.MachineStateBooting
	m.Status.BootStartTime = &now
	setCondition(m, v1alpha1.ConditionPowerOnSucceeded, metav1.ConditionTrue,
		reasonWaking, "power-on command accepted by provider")
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("move machine %q to Booting: %w", m.Name, err)
	}
	r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonWaking,
		"powered on via provider %q; waiting for Node %q to become Ready", m.Spec.Power.Provider, m.Spec.NodeName)

	return ctrl.Result{RequeueAfter: r.requeueForBoot(m)}, nil
}

// powerOn sends m's power-on through its provider. A provider this controller has
// not registered, or one that cannot power on, is an error like a refused
// command: the wake is retried and failed on the power-on retry timeout, not on
// the spot, since registration can change with the next rollout (a rollback, a
// CRD ahead of the image).
func (r *MachineReconciler) powerOn(ctx context.Context, m *v1alpha1.Machine) error {
	provider, ok := r.Registry.Get(m.Spec.Power.Provider)
	if !ok {
		return fmt.Errorf("no power provider registered for %q", m.Spec.Power.Provider)
	}
	if !provider.Capabilities().CanPowerOn {
		return fmt.Errorf("provider %q cannot power on", m.Spec.Power.Provider)
	}
	return provider.PowerOn(ctx, m)
}

// releaseNode deletes the Node of a Machine ONP powered off, when its NodePool
// asks for nodeRetention: Delete (see deletableNode for the conditions). It first
// stores a snapshot of the Node in status.lastNode, for the fit to read while the
// Node is gone, and deletes only once that is saved. The delete is pinned to the
// UID and resourceVersion it judged, so a Node that changed in between — or was
// registered afresh — is not the one removed.
//
// A delete that fails is reported and skipped, not retried as an error: keeping
// the Node is the Retain behavior, which is safe, while an error would hold back
// the wake that may follow in this same reconcile. A Node kept for an operator
// signal is reported the same way. A Conflict — the Node changed after it was
// read, as the node controller marks it NotReady in the very instant the
// power-off is confirmed — is not a failure: it is not reported, and retry asks
// the caller to requeue so the Node is judged again (and snapshotted afresh).
func (r *MachineReconciler) releaseNode(ctx context.Context, m *v1alpha1.Machine) (retry bool, err error) {
	node, hold, err := deletableNode(ctx, r.Client, m)
	if err != nil {
		return false, fmt.Errorf("check whether node %q may be deleted: %w", m.Spec.NodeName, err)
	}
	if hold != "" {
		r.repeats.Event(r.Recorder, r.Clock.Now(), m, corev1.EventTypeWarning, reasonNodeRetained,
			fmt.Sprintf("keeping Node %q although its pool asks for nodeRetention: Delete: %s", m.Spec.NodeName, hold))
		return false, nil
	}
	if node == nil {
		return false, nil
	}

	daemonSets, err := daemonSetRequests(ctx, r.Client, node.Name)
	if err != nil {
		return false, err
	}
	orig := m.DeepCopy()
	m.Status.LastNode = snapshotNode(node, daemonSets, metav1.NewTime(r.Clock.Now()))
	if err := r.Status().Patch(ctx, m, client.MergeFrom(orig)); err != nil {
		return false, fmt.Errorf("save snapshot of node %q on machine %q: %w", node.Name, m.Name, err)
	}

	uid, rv := node.UID, node.ResourceVersion
	err = r.Delete(ctx, node, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case apierrors.IsConflict(err):
		// The Node changed after it was read (usually the node controller marking it
		// NotReady in this same instant): judge it again on the next reconcile.
		return true, nil
	case err != nil:
		r.repeats.Event(r.Recorder, r.Clock.Now(), m, corev1.EventTypeWarning, reasonNodeDeleteFailed,
			fmt.Sprintf("could not delete Node %q; keeping it for now: %v", node.Name, err))
		return false, nil
	}
	r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonNodeDeleted,
		"deleted Node %q of the powered-off Machine (nodeRetention: Delete); the kubelet registers it again on boot", node.Name)
	return false, nil
}

// reconcileBooting promotes to Ready when the Node is Ready, fails on timeout,
// and otherwise requeues to keep polling for readiness.
func (r *MachineReconciler) reconcileBooting(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	// Drop a stale drain-now set while the node is on its way up; honoring it would
	// drain the node the instant it reaches Ready. drain-now is consumed only in
	// reconcileReady.
	if err := r.removeDrainAnnotation(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	ready, err := nodeIsReady(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check node %q readiness: %w", m.Spec.NodeName, err)
	}
	if ready {
		return r.promoteToReady(ctx, m)
	}

	if r.bootTimedOut(m) {
		return ctrl.Result{}, r.fail(ctx, m, reasonBootTimeout,
			fmt.Sprintf("Node %q not Ready within %s", m.Spec.NodeName, r.BootTimeout))
	}

	r.resendPowerOn(ctx, m)
	return ctrl.Result{RequeueAfter: r.requeueForBoot(m)}, nil
}

// promoteToReady moves a Machine whose Node is Ready into Ready: it lifts a cordon
// ONP placed on a prior scale-down, stamps the pool template and Machine labels
// onto the Node, warns on native capacity drift, and clears the one-shot wake trigger.
// A template the API server rejects is a configuration error no retry can fix,
// so it fails the Machine instead of leaving it Booting — a Booting Machine holds
// back every other wake that would fit the same pod.
func (r *MachineReconciler) promoteToReady(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	// A node ONP cordoned during a prior scale-down is being woken back into
	// service; lift that cordon so it can host pods again. An operator's manual
	// cordon (no onp.zzzinho.github.io/cordoned-by-onp marker) is left alone.
	uncordoned, err := r.uncordonIfONPCordoned(ctx, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Stamp the pool Template + Machine labels/taints onto the real Node so it
	// carries what the fit simulation assumed when it chose to wake this Machine
	// (DESIGN.md 3.2). Without this a pod whose nodeSelector matches a Template
	// label passes fit but never binds, looping wake -> empty -> drain -> wake.
	if err := r.applyNodeTemplate(ctx, m); err != nil {
		if apierrors.IsInvalid(err) {
			return ctrl.Result{}, r.fail(ctx, m, reasonTemplateRejected,
				fmt.Sprintf("Node %q rejected the template: %v", m.Spec.NodeName, err))
		}
		if r.bootTimedOut(m) {
			return ctrl.Result{}, r.fail(ctx, m, reasonBootTimeout,
				fmt.Sprintf("Node %q is Ready but the template could not be applied within %s: %v", m.Spec.NodeName, r.BootTimeout, err))
		}
		return ctrl.Result{}, err
	}
	// Compare declared native capacity to what the now-Ready Node reports, to warn
	// (not auto-correct) on operator drift in the spec.capacity source of truth.
	// Extended resources wait for startDraining: a device plugin registers after
	// the Node turns Ready.
	drift, err := r.capacityDrift(ctx, m, isNativeResource)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The cordon is already lifted, so this write must not be lost to a stale
	// cached Machine: a retry would no longer see ONP's cordon to report, and would
	// count the wake latency again. The transition is committed on fresh state, and
	// everything that reports it happens only once it is.
	bootStart := m.Status.BootStartTime
	committed, err := r.commitStatus(ctx, m, markReady)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("move machine %q to Ready: %w", m.Name, err)
	}
	if !committed {
		return ctrl.Result{}, nil
	}
	// Record the wake latency once, on the transition: power-on -> Ready.
	if bootStart != nil {
		metrics.ObserveScaleUpLatency(r.Clock.Since(bootStart.Time))
	}
	r.announceReady(m, uncordoned, drift)
	// Clear the trigger so a stale annotation does not re-wake the node later.
	if err := r.removeWakeAnnotation(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// announceReady sends the Events of a Machine that has just become Ready: whether
// ONP's cordon was lifted on the way, and the capacity drift found, if any.
func (r *MachineReconciler) announceReady(m *v1alpha1.Machine, uncordoned bool, drift string) {
	r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonReady, "Node %q is Ready", m.Spec.NodeName)
	if uncordoned {
		r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonUncordoned,
			"uncordoned Node %q on wake (it was cordoned by a prior scale-down)", m.Spec.NodeName)
	}
	if drift != "" {
		r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonCapacityDrift,
			"declared spec.capacity differs from Node %q allocatable: %s (fit uses the smaller of the two; reconcile this by hand)",
			m.Spec.NodeName, drift)
	}
}

// markReady writes the Ready transition into a Machine's status.
func markReady(m *v1alpha1.Machine) {
	m.Status.State = v1alpha1.MachineStateReady
	m.Status.BootStartTime = nil
	m.Status.PowerOffTime = nil
	setCondition(m, v1alpha1.ConditionReady, metav1.ConditionTrue, reasonReady, "backing Node is Ready")
	// The node is up, so a wake whose power-on was failing is over.
	closePowerOnFailure(m)
}

// markOff writes a move from a running state to Off into a Machine's status,
// with reason saying how the node went down. A failed power-on still recorded, as on a
// Machine whose power-on was failing when its Node came up and refused the template, is
// closed, so the next wake gets its own retry timeout.
func markOff(m *v1alpha1.Machine, reason, message string) {
	m.Status.State = v1alpha1.MachineStateOff
	m.Status.BootStartTime = nil // still set if the state of a Booting Machine was edited by hand
	setCondition(m, v1alpha1.ConditionReady, metav1.ConditionFalse, reason, message)
	closePowerOnFailure(m)
}

// commitStatus applies transition to m's status and writes it. A write that
// loses to a newer version of the Machine (Conflict, the cache was behind) is
// retried on the version the API server holds, as long as that is still in the
// state m was in: the transition was decided from that state. It reports whether
// the transition was written; false means the Machine has moved on meanwhile and
// its own watch event brings it back. On success m holds the written object.
func (r *MachineReconciler) commitStatus(ctx context.Context, m *v1alpha1.Machine, transition func(*v1alpha1.Machine)) (bool, error) {
	from := m.Status.State
	attempt := m.DeepCopy()
	moved := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if attempt == nil {
			var fresh v1alpha1.Machine
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(m), &fresh); err != nil {
				return err
			}
			if fresh.Status.State != from {
				moved = true
				return nil
			}
			attempt = &fresh
		}
		transition(attempt)
		if err := r.Status().Update(ctx, attempt); err != nil {
			attempt = nil
			return err
		}
		return nil
	})
	if err != nil || moved {
		return false, err
	}
	*m = *attempt
	return true, nil
}

// fail moves a Machine into Failed with a Ready=False condition and a Warning Event.
// The wake request that led here is spent, and goes only once Failed is written: an
// Off Machine without wake-now holds no maxNodes slot, and another could be woken in
// its place. If the removal fails, the Machine reads as asked to wake and is tried
// once more, with its slot held all along.
func (r *MachineReconciler) fail(ctx context.Context, m *v1alpha1.Machine, reason, message string) error {
	m.Status.State = v1alpha1.MachineStateFailed
	m.Status.BootStartTime = nil
	m.Status.ShutdownStartTime = nil
	// Ready is usually False already; stamp it afresh so its transition time says
	// when the Machine was failed (failedWakeHoldUntil and reconcileFailed count
	// from it).
	meta.RemoveStatusCondition(&m.Status.Conditions, v1alpha1.ConditionReady)
	meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: m.Generation,
		LastTransitionTime: metav1.NewTime(r.Clock.Now()),
		Reason:             reason,
		Message:            message,
	})
	if err := r.Status().Update(ctx, m); err != nil {
		return fmt.Errorf("fail machine %q: %w", m.Name, err)
	}
	r.Recorder.Event(m, corev1.EventTypeWarning, reason, message)
	return r.removeWakeAnnotation(ctx, m)
}

// resendPowerOn repeats the power-on while a Machine is Booting. One command can
// be lost: Off is entered when the Node goes NotReady, which happens when the
// kubelet stops — before the OS has finished halting — so an immediate re-wake's
// WoL packet can land while the board is still going down and be dropped. Without
// a resend the boot would run out the clock into Failed. A power-on is a no-op on
// a board that is already on, so repeating it is safe.
//
// ponytail: this does not rate-limit. It only checks that bootPollInterval has
// passed since BootStartTime, so every Booting reconcile after that sends a
// command, including Node-event reconciles (the Node watch has no predicate).
// On real wakes the commands were 4-6 per wake, as close as 21-50ms when the
// kubelet registers the Node. WoL ignores the extras; a BMC provider must not
// get them (see ROADMAP Phase 2). The fix is a named predicate keyed on the last
// send time. Writing it to status alone is not enough: a second reconcile can
// start right after the first, before the cache holds the new value.
func (r *MachineReconciler) resendPowerOn(ctx context.Context, m *v1alpha1.Machine) {
	if m.Status.BootStartTime == nil || r.Clock.Since(m.Status.BootStartTime.Time) < bootPollInterval {
		return
	}
	err := r.powerOn(ctx, m)
	metrics.RecordPowerOn(m.Spec.Power.Provider, err)
	if err != nil {
		// Stay Booting: the boot timeout is the backstop, and the next poll retries.
		log.FromContext(ctx).Error(err, "re-send power-on failed", "machine", m.Name)
		return
	}
	log.FromContext(ctx).V(1).Info("re-sent power-on while booting", "machine", m.Name)
}

// reconcileReady tidies a leftover wake-now annotation, watches for external node
// loss, and starts a drain when the drain-now annotation is set on a Machine
// whose Node is up. A drain-now on a non-Ready Machine is ignored — only Ready ->
// Draining — so the trigger cannot interrupt a boot or a power-off already in
// flight.
func (r *MachineReconciler) reconcileReady(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	// Tidy a leftover one-shot wake trigger first, so a stale "true" cannot re-wake
	// the node after it later powers off (e.g. once a drain below takes it down).
	if _, ok := m.Annotations[v1alpha1.AnnotationWakeNow]; ok {
		if err := r.removeWakeAnnotation(ctx, m); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A Ready Machine whose backing Node has gone NotReady was lost outside ONP
	// (powered off by hand, crashed, partitioned): ONP has not touched it yet, as a
	// drain only begins below. Fall back to Off after a grace window so scale-up can
	// wake it again. This comes before drain-now: a drain of a node that is down
	// already could never confirm its power-off and would end Failed. A drain-now
	// pending through a brief blip starts once the Node is back; one still set when
	// the Machine reaches Off is dropped there (reconcileOff), so the node is not
	// drained the moment it returns.
	ready, err := nodeIsReady(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check node %q readiness: %w", m.Spec.NodeName, err)
	}
	if !ready {
		return r.reconcileNodeLost(ctx, m)
	}
	if m.Status.NotReadySince != nil {
		// The Node recovered within the grace window; drop the stale loss anchor.
		if err := r.clearNotReadySince(ctx, m); err != nil {
			return ctrl.Result{}, err
		}
	}

	// drain-now is ONP's own scale-down (or an operator's), honored on a live node.
	if drainRequested(m) {
		return r.startDraining(ctx, m)
	}
	// A cordon marker left on a schedulable Node — someone uncordoned by hand after
	// a drain — would make a later operator cordon read as ONP's, and the
	// next wake would lift it. Drop it while the Node is up and in service.
	if err := r.dropStaleCordonMarker(ctx, m.Spec.NodeName); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// startDraining moves a Ready Machine into Draining in response to drain-now,
// warns on drift in its declared extended resources, and clears the one-shot
// trigger. The cordon -> evict -> power-off path runs from reconcileDraining.
//
// It is the single gate into the power-off path — manual drain-now and automatic
// scale-down both arrive here — so it is where an always-on Node is refused: the
// Machine stays Ready, the trigger is dropped so the refusal is one Event rather
// than a retry loop, and nothing is cordoned or evicted.
func (r *MachineReconciler) startDraining(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	alwaysOn, err := nodeAlwaysOn(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if alwaysOn {
		r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonDrainRefused,
			"refusing to drain Node %q: it is labeled %s=%s and must never be powered off",
			m.Spec.NodeName, v1alpha1.LabelAlwaysOn, v1alpha1.LabelAlwaysOnValue)
		return ctrl.Result{}, r.removeDrainAnnotation(ctx, m)
	}
	// Declared extended resources are compared as the node leaves service: by now
	// its device plugins have had the whole time it was up to register, so one
	// still missing is real, and the fit wakes this Machine on the declaration.
	drift, err := r.capacityDrift(ctx, m, isExtendedResource)
	if err != nil {
		return ctrl.Result{}, err
	}

	now := metav1.NewTime(r.Clock.Now())
	m.Status.State = v1alpha1.MachineStateDraining
	m.Status.DrainStartTime = &now
	if operatorDrainRequested(m) {
		markDrainRunning(m, drainByOperator)
	} else {
		markDrainRunning(m, drainByScaleDown)
	}
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("move machine %q to Draining: %w", m.Name, err)
	}
	r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonDraining,
		"draining Node %q before power-off", m.Spec.NodeName)
	if drift != "" {
		r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonCapacityDrift,
			"declared spec.capacity differs from Node %q allocatable as it leaves service: %s (fit trusts the declared count of an extended resource; reconcile this by hand)",
			m.Spec.NodeName, drift)
	}
	// Clear the one-shot trigger so a stale "true" does not re-drain a node the
	// operator later wakes, mirroring wake-now.
	if err := r.removeDrainAnnotation(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// reconcileNodeLost handles a Machine whose backing Node was up and has gone
// NotReady with no power-off to confirm: a Ready one, or a Failed one whose Node
// went down after the failure. It anchors NotReadySince on first
// observation and requeues; once the Node has stayed NotReady for the whole grace
// window it drops the Machine to Off, whence scale-up can wake it again. The
// window absorbs brief kubelet blips so a transient NotReady does not flap state.
func (r *MachineReconciler) reconcileNodeLost(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	if m.Status.NotReadySince == nil {
		if err := r.stampNotReadySince(ctx, m); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: r.NodeLossGracePeriod}, nil
	}
	if elapsed := r.Clock.Since(m.Status.NotReadySince.Time); elapsed < r.NodeLossGracePeriod {
		wait := r.NodeLossGracePeriod - elapsed
		if wait < time.Second {
			wait = time.Second
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	m.Status.NotReadySince = nil
	markOff(m, reasonNodeLost,
		fmt.Sprintf("Node %q stayed NotReady for %s with no power-off to confirm; assuming powered off", m.Spec.NodeName, r.NodeLossGracePeriod))
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("move machine %q to Off after node loss: %w", m.Name, err)
	}
	r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonNodeLost,
		"Node %q lost (NotReady for %s) with no power-off to confirm; Machine is Off", m.Spec.NodeName, r.NodeLossGracePeriod)
	return ctrl.Result{}, nil
}

// reconcileDraining cordons the backing Node and evicts its workload, then moves
// the Machine to ShuttingDown once the node is empty. Only a drain an operator
// asked for evicts: one ONP's scale-down started stops at the first workload pod.
// On drain timeout it stops — uncordon + Ready + Event — rather than
// force-evicting, per the "조용히 데이터를 잃는 기본값은 만들지 않는다" default
// (DESIGN.md 3.3). The node stays cordoned across Draining -> ShuttingDown -> Off;
// only a drain that stops uncordons.
func (r *MachineReconciler) reconcileDraining(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	if err := r.takeDrainRequest(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	// startDraining refuses an always-on Node when a drain starts; a label added
	// while the drain runs — an operator stopping a mistaken drain — is honored
	// on every pass too, before any more pods are touched.
	alwaysOn, err := nodeAlwaysOn(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if alwaysOn {
		return r.abortDrain(ctx, m, corev1.EventTypeWarning, reasonDrainRefused,
			fmt.Sprintf("stopped draining Node %q: it is labeled %s=%s and must never be powered off; back to Ready",
				m.Spec.NodeName, v1alpha1.LabelAlwaysOn, v1alpha1.LabelAlwaysOnValue))
	}

	// The node is empty for power-off once no workload pods remain — including any
	// an unforced drain will not evict (do-not-disrupt, no controller). So a node
	// carrying only such a pod never reads empty here; an operator's drain stalls
	// until the timeout below stops it, rather than powering the node off with the
	// pod still on it. Evicted pods still terminating count too, so power-off waits
	// out their graceful shutdown.
	workload, err := podsKeepingNodeOn(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("list workload pods on node %q: %w", m.Spec.NodeName, err)
	}
	// Before the timeout: a scale-down that stops has not failed to drain. Before
	// the cordon: a stop whose status write failed must not cordon the node again.
	if drainRequestedBy(m) != drainByOperator {
		stop, err := r.scaleDownStop(ctx, m, workload)
		if err != nil {
			return ctrl.Result{}, err
		}
		if stop != "" {
			return r.abortDrain(ctx, m, corev1.EventTypeNormal, reasonScaleDownAborted,
				fmt.Sprintf("not powering off Node %q: %s; back to Ready without evicting anything", m.Spec.NodeName, stop))
		}
	}

	timeout, force, err := r.drainPolicy(ctx, m)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Timeout first: a node that will not drain must stop before we touch any
	// more pods, and the stop must uncordon so the operator can recover the node —
	// but only the cordon ONP itself placed, never an operator's pre-existing one.
	if r.drainTimedOut(m, timeout) {
		uncordoned, err := r.uncordonIfONPCordoned(ctx, m.Spec.NodeName)
		if err != nil {
			return ctrl.Result{}, err
		}
		cordon := "uncordoned"
		if !uncordoned {
			cordon = "its cordon is not ONP's and was left as is"
		}
		left := ""
		if len(workload) > 0 {
			left = "; still on it: " + drainBlockers(workload, force)
		}
		// Nothing was powered off, so the node goes on serving; one that died during
		// the drain takes the node-loss path from Ready.
		m.Status.State = v1alpha1.MachineStateReady
		m.Status.DrainStartTime = nil
		setCondition(m, v1alpha1.ConditionDrainSucceeded, metav1.ConditionFalse, reasonDrainTimeout,
			fmt.Sprintf("Node %q did not drain within %s; %s%s", m.Spec.NodeName, timeout, cordon, left))
		if err := r.Status().Update(ctx, m); err != nil {
			return ctrl.Result{}, fmt.Errorf("return machine %q to Ready after drain timeout: %w", m.Name, err)
		}
		r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonDrainTimeout,
			"Node %q did not drain within %s; %s; back to Ready%s", m.Spec.NodeName, timeout, cordon, left)
		metrics.RecordDrainFailure(metrics.ReasonDrainTimeout)
		return ctrl.Result{}, nil
	}

	cordoned, err := r.cordon(ctx, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cordoned {
		// Nothing else on the cordon pass. This requeue is only the safety net: the
		// cordon patch is itself a Node event that brings the Machine straight back,
		// so the settle is enforced by cordonSettleWait, not by this requeue.
		return ctrl.Result{RequeueAfter: drainPollInterval}, nil
	}
	// Until the scheduler has seen the cordon it may still bind pods here: neither
	// evict (a replacement could land right back) nor judge the node empty.
	if wait := r.cordonSettleWait(m); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	if len(workload) == 0 {
		// The cache says empty; the power-off leg is irreversible, so confirm with
		// the API server — the cache may not yet show a pod bound a moment ago.
		drained, err := nothingKeepsNodeOn(ctx, r.APIReader, m.Spec.NodeName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !drained {
			return ctrl.Result{RequeueAfter: drainPollInterval}, nil
		}
		// Node is empty: hand off to the power-off leg. Leave it cordoned — it is
		// on its way down, and reconcileShuttingDown + the agent finish it. Anchor
		// the shutdown timeout from here so a power-off that never lands fails
		// rather than polling forever.
		now := metav1.NewTime(r.Clock.Now())
		m.Status.State = v1alpha1.MachineStateShuttingDown
		m.Status.ShutdownStartTime = &now
		setCondition(m, v1alpha1.ConditionDrainSucceeded, metav1.ConditionTrue, reasonDrainSucceeded,
			fmt.Sprintf("Node %q drained; powering off", m.Spec.NodeName))
		if err := r.Status().Update(ctx, m); err != nil {
			return ctrl.Result{}, fmt.Errorf("move machine %q to ShuttingDown: %w", m.Name, err)
		}
		r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonDrainSucceeded,
			"Node %q drained; moving to ShuttingDown", m.Spec.NodeName)
		return ctrl.Result{}, nil
	}

	// Evict only the drainable pods. The others are skipped (unless force), so they
	// keep the node non-empty and the drain runs out the clock instead of disrupting
	// them.
	for i := range workload {
		if !isDrainable(&workload[i], force) {
			continue
		}
		if err := r.evictPod(ctx, &workload[i]); err != nil {
			if apierrors.IsTooManyRequests(err) {
				// PDB blocked this eviction. Expected, not an error: keep draining
				// and re-check after the poll interval; the timeout above is the
				// backstop if the disruption budget never opens.
				log.FromContext(ctx).V(1).Info("eviction blocked by disruption budget",
					"pod", workload[i].Name, "node", m.Spec.NodeName)
				continue
			}
			return ctrl.Result{}, fmt.Errorf("evict pod %q on node %q: %w", workload[i].Name, m.Spec.NodeName, err)
		}
	}

	return ctrl.Result{RequeueAfter: drainPollInterval}, nil
}

// takeDrainRequest consumes a drain-now found on a Draining Machine. An operator's
// on a drain that scale-down started makes the drain the operator's; that is saved
// before the annotation goes, so a restart in between cannot lose the request. Any
// other is a leftover of startDraining: kept until Off, it would drain the node
// again on its next wake. ONP always records who asked for a drain, so one that does not
// say had its status edited by hand: nothing tells that a drain-now on it was meant to
// evict, and the drain does not.
func (r *MachineReconciler) takeDrainRequest(ctx context.Context, m *v1alpha1.Machine) error {
	if operatorDrainRequested(m) && drainRequestedBy(m) == drainByScaleDown {
		now := metav1.NewTime(r.Clock.Now())
		m.Status.DrainStartTime = &now // the operator's drain gets a whole timeout
		markDrainRunning(m, drainByOperator)
		if err := r.Status().Update(ctx, m); err != nil {
			return fmt.Errorf("hand the drain of machine %q to the operator: %w", m.Name, err)
		}
	}
	return r.removeDrainAnnotation(ctx, m)
}

// scaleDownStop says why a drain that ONP's scale-down started may not go on, or ""
// when it may. Scale-down only takes empty nodes, so a workload pod — one that got
// here before the cordon took hold — ends it. So does a node without its cordon once
// the settle is over: an earlier stop got no further than the uncordon, or the cordon
// never landed, and a cordon placed now would not have settled.
func (r *MachineReconciler) scaleDownStop(ctx context.Context, m *v1alpha1.Machine, workload []corev1.Pod) (string, error) {
	if len(workload) > 0 {
		return fmt.Sprintf("it is not empty, pod %s/%s is on it", workload[0].Namespace, workload[0].Name), nil
	}
	if r.cordonSettleWait(m) > 0 {
		return "", nil
	}
	node, err := backingNode(ctx, r.Client, m.Spec.NodeName)
	if err != nil || node == nil || node.Spec.Unschedulable {
		return "", err
	}
	return "it is empty but not cordoned: its cordon was refused (see the controller log) or lifted, so a pod may be on its way to it", nil
}

// abortDrain stops a drain before any power-off: it lifts the cordon ONP placed and
// returns the Machine to Ready, with reason and message on the DrainSucceeded
// condition and in an Event. Pods already evicted stay evicted — the scheduler
// places them again. The empty timer goes too, so the node has to be empty for the
// whole consolidateAfter again.
func (r *MachineReconciler) abortDrain(ctx context.Context, m *v1alpha1.Machine, eventtype, reason, message string) (ctrl.Result, error) {
	if _, err := r.uncordonIfONPCordoned(ctx, m.Spec.NodeName); err != nil {
		return ctrl.Result{}, err
	}
	m.Status.State = v1alpha1.MachineStateReady
	m.Status.DrainStartTime, m.Status.EmptySince = nil, nil
	setCondition(m, v1alpha1.ConditionDrainSucceeded, metav1.ConditionFalse, reason, message)
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("return machine %q to Ready after a stopped drain: %w", m.Name, err)
	}
	r.Recorder.Event(m, eventtype, reason, message)
	return ctrl.Result{}, nil
}

// reconcileShuttingDown finalizes the power-off leg. The shutdown-agent issues
// the host poweroff in response to this same ShuttingDown state (coordination is
// by CRD watch, not RPC — DESIGN.md 3.3); the controller's job here is to observe
// the result. When the backing Node is no longer Ready (NotReady or the Node
// object gone) the poweroff has taken effect, so we land the Machine in Off.
// Until then we keep polling, because the Node going NotReady is the only signal
// that the node actually went down.
func (r *MachineReconciler) reconcileShuttingDown(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	var issuedAt time.Time
	if m.Status.ShutdownStartTime != nil {
		issuedAt = m.Status.ShutdownStartTime.Time
	}
	down, err := nodeWentDownSince(ctx, r.Client, m.Spec.NodeName, issuedAt)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !down {
		// Power-off not observed yet: the node is still Ready, or it was already
		// NotReady before the power-off was issued, which proves nothing. If it has
		// not gone down within the shutdown budget the power-off did not land (the
		// agent never ran, the board powered itself back on, or the node is cut off
		// while still running) — fail rather than poll forever or guess. The node is
		// left cordoned for the operator to inspect.
		if r.shutdownTimedOut(m) {
			if err := r.fail(ctx, m, reasonShutdownTimeout,
				fmt.Sprintf("Node %q not seen going NotReady within %s after power-off was issued", m.Spec.NodeName, r.ShutdownTimeout)); err != nil {
				return ctrl.Result{}, err
			}
			metrics.RecordDrainFailure(metrics.ReasonShutdownTimeout)
			return ctrl.Result{}, nil
		}
		// Requeue to keep polling; the Node watch will also enqueue us on the
		// NotReady transition, this is the safety net.
		return ctrl.Result{RequeueAfter: r.requeueForShutdown(m)}, nil
	}

	powerOff := metav1.NewTime(r.Clock.Now())
	m.Status.ShutdownStartTime = nil
	m.Status.PowerOffTime = &powerOff
	markOff(m, reasonPoweredOff, fmt.Sprintf("Node %q is no longer Ready; power-off complete", m.Spec.NodeName))
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("move machine %q to Off: %w", m.Name, err)
	}
	r.Recorder.Eventf(m, corev1.EventTypeNormal, reasonPoweredOff,
		"Node %q is no longer Ready; Machine is Off", m.Spec.NodeName)
	return ctrl.Result{}, nil
}

// bootTimedOut reports whether the Machine has been Booting longer than
// BootTimeout. A missing BootStartTime is treated as not-yet-timed-out so a
// half-written status never trips a false failure.
func (r *MachineReconciler) bootTimedOut(m *v1alpha1.Machine) bool {
	if m.Status.BootStartTime == nil {
		return false
	}
	return r.Clock.Since(m.Status.BootStartTime.Time) >= r.BootTimeout
}

// drainTimedOut reports whether the Machine has been Draining longer than the
// resolved timeout. A missing DrainStartTime is treated as not-yet-timed-out, by
// the same half-written-status reasoning as bootTimedOut.
func (r *MachineReconciler) drainTimedOut(m *v1alpha1.Machine, timeout time.Duration) bool {
	if m.Status.DrainStartTime == nil {
		return false
	}
	return r.Clock.Since(m.Status.DrainStartTime.Time) > timeout
}

// cordonSettleWait reports how much longer a Draining Machine's node must stay
// cordoned before the drain may act on it; zero or less means it may. The
// scheduler can still bind a pod until it sees the cordon: an eviction's
// replacement could land right back, and a pod bound a moment ago would ride the
// node down. So both evictions and the empty-node judgment wait out one
// drainPollInterval first. This holds for a node an operator cordoned in advance
// too, and it is kept by the clock rather than by event order, since the cordon
// patch's own Node event (or any other) can bring the Machine back at once.
//
// The wait is counted from DrainStartTime, which is stamped just before the
// cordon, rather than from the cordon itself: a cordon that lands late (its patch
// kept failing) settles for less. A missing DrainStartTime does not wait, by the
// same half-written-status reasoning as drainTimedOut.
func (r *MachineReconciler) cordonSettleWait(m *v1alpha1.Machine) time.Duration {
	if m.Status.DrainStartTime == nil {
		return 0
	}
	return drainPollInterval - r.Clock.Since(m.Status.DrainStartTime.Time)
}

// shutdownTimedOut reports whether the Machine has been ShuttingDown for
// ShutdownTimeout. A missing ShutdownStartTime is treated as not-yet-timed-out,
// by the same half-written-status reasoning as bootTimedOut/drainTimedOut.
func (r *MachineReconciler) shutdownTimedOut(m *v1alpha1.Machine) bool {
	if m.Status.ShutdownStartTime == nil {
		return false
	}
	return r.Clock.Since(m.Status.ShutdownStartTime.Time) >= r.ShutdownTimeout
}

// drainPolicy resolves the drain budget and force flag for a Machine from its
// NodePool's drain spec: drain.timeoutSeconds (falling back to
// defaultDrainTimeout) and drain.force (default false). A Machine matching more
// than one pool gets the most conservative reading of all of them — never force,
// stop at the shortest budget — rather than whichever pool happened to list
// first.
func (r *MachineReconciler) drainPolicy(ctx context.Context, m *v1alpha1.Machine) (timeout time.Duration, force bool, err error) {
	pool, conflict, err := poolForMachine(ctx, r.Client, m)
	if err != nil {
		return 0, false, err
	}
	if len(conflict) > 0 {
		return conservativeDrainTimeout(conflict), false, nil
	}
	timeout, force = poolDrainPolicy(pool)
	return timeout, force, nil
}

// poolDrainPolicy reads one pool's drain spec; a nil pool yields the defaults.
func poolDrainPolicy(pool *v1alpha1.NodePool) (time.Duration, bool) {
	if pool == nil {
		return defaultDrainTimeout, false
	}
	timeout := defaultDrainTimeout
	if pool.Spec.Drain.TimeoutSeconds != nil {
		timeout = max(minDrainTimeout, time.Duration(*pool.Spec.Drain.TimeoutSeconds)*time.Second)
	}
	return timeout, pool.Spec.Drain.Force
}

// conservativeDrainTimeout returns the shortest drain budget across pools: a
// drain that cannot finish stops at the earliest point any of them allows.
func conservativeDrainTimeout(pools []v1alpha1.NodePool) time.Duration {
	shortest, _ := poolDrainPolicy(&pools[0])
	for i := 1; i < len(pools); i++ {
		if t, _ := poolDrainPolicy(&pools[i]); t < shortest {
			shortest = t
		}
	}
	return shortest
}

// poolForMachine returns the NodePool whose machineSelector matches the Machine,
// or nil when none does. When more than one matches it returns them all as
// conflict and no pool: the caller must not pick one (DESIGN.md 3.2).
func poolForMachine(ctx context.Context, c client.Client, m *v1alpha1.Machine) (pool *v1alpha1.NodePool, conflict []v1alpha1.NodePool, err error) {
	pools, err := matchingPools(ctx, c, m)
	if err != nil {
		return nil, nil, err
	}
	switch len(pools) {
	case 0:
		return nil, nil, nil
	case 1:
		return &pools[0], nil, nil
	default:
		return nil, pools, nil
	}
}

// matchingPools returns every NodePool whose machineSelector matches the Machine's
// labels. Label selection lets a Machine match more than one pool; callers that
// must act on a single pool's policy treat len > 1 as a conflict rather than
// silently picking one (DESIGN.md 3.2).
func matchingPools(ctx context.Context, c client.Client, m *v1alpha1.Machine) ([]v1alpha1.NodePool, error) {
	var pools v1alpha1.NodePoolList
	if err := c.List(ctx, &pools); err != nil {
		return nil, fmt.Errorf("list nodepools for machine %q: %w", m.Name, err)
	}
	machineLabels := labels.Set(m.Labels)
	var matched []v1alpha1.NodePool
	for i := range pools.Items {
		selector, err := metav1.LabelSelectorAsSelector(&pools.Items[i].Spec.MachineSelector)
		if err != nil {
			// A bad selector is the pool's own reconcile to report; skip it here.
			continue
		}
		if selector.Matches(machineLabels) {
			matched = append(matched, pools.Items[i])
		}
	}
	// The cache lists in map order; sort so every caller sees the same pools in the
	// same order on every reconcile.
	sort.Slice(matched, func(a, b int) bool { return matched[a].Name < matched[b].Name })
	return matched, nil
}

// poolNames joins the pools' names in sorted order, for a stable conflict message.
func poolNames(pools []v1alpha1.NodePool) string {
	names := make([]string, len(pools))
	for i := range pools {
		names[i] = pools[i].Name
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// applyNodeTemplate merges the pool Template labels (overlaid by the Machine's own
// Labels — Machine wins, matching nodeForMachine's fit overlay) and the pool
// Template taints onto the backing Node as it enters service. It is a one-shot
// additive merge on the Ready transition: it adds missing labels/taints and never
// removes an operator's later edits, and it is a no-op when nothing is configured
// or already present. A missing Node or pool is not an error.
func (r *MachineReconciler) applyNodeTemplate(ctx context.Context, m *v1alpha1.Machine) error {
	if m.Spec.NodeName == "" {
		return nil
	}
	pool, conflict, err := poolForMachine(ctx, r.Client, m)
	if err != nil {
		return err
	}
	if len(conflict) > 0 {
		r.repeats.Event(r.Recorder, r.Clock.Now(), m, corev1.EventTypeWarning, reasonPoolConflict,
			fmt.Sprintf("Machine %q matches %d NodePools (%s); applying only its own labels, no pool template, until the overlap is resolved",
				m.Name, len(conflict), poolNames(conflict)))
	}
	desiredLabels := map[string]string{}
	if pool != nil {
		for k, v := range pool.Spec.Template.Labels {
			desiredLabels[k] = v
		}
	}
	for k, v := range m.Spec.Labels {
		desiredLabels[k] = v
	}
	if dropped := dropReservedLabels(desiredLabels); len(dropped) > 0 {
		r.repeats.Event(r.Recorder, r.Clock.Now(), m, corev1.EventTypeWarning, reasonReservedLabel,
			fmt.Sprintf("not applying label(s) %s to Node %q: reserved for operators, ONP never writes them",
				strings.Join(dropped, ", "), m.Spec.NodeName))
	}
	var desiredTaints []corev1.Taint
	if pool != nil {
		desiredTaints = pool.Spec.Template.Taints
	}
	if len(desiredLabels) == 0 && len(desiredTaints) == 0 {
		return nil
	}

	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: m.Spec.NodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get node %q to apply template: %w", m.Spec.NodeName, err)
	}
	orig := node.DeepCopy()
	changed := false
	for k, v := range desiredLabels {
		if node.Labels[k] != v {
			if node.Labels == nil {
				node.Labels = map[string]string{}
			}
			node.Labels[k] = v
			changed = true
		}
	}
	for _, t := range desiredTaints {
		var merged bool
		node.Spec.Taints, merged = mergeTaint(node.Spec.Taints, t)
		changed = changed || merged
	}
	if !changed {
		return nil
	}
	if err := r.Patch(ctx, &node, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("apply template to node %q: %w", m.Spec.NodeName, err)
	}
	return nil
}

// mergeTaint puts t into taints and reports whether that changed them. A taint
// is identified by key and effect — the API server rejects two with the same pair
// — so a template that changes a taint's value replaces the Node's entry rather
// than adding a second one.
func mergeTaint(taints []corev1.Taint, t corev1.Taint) ([]corev1.Taint, bool) {
	for i := range taints {
		if taints[i].Key != t.Key || taints[i].Effect != t.Effect {
			continue
		}
		if taints[i].Value == t.Value {
			return taints, false
		}
		taints[i].Value = t.Value
		return taints, true
	}
	return append(taints, t), true
}

// cordon marks the Node unschedulable, stamping the onp.zzzinho.github.io/cordoned-by-onp marker so
// a later uncordon can tell ONP's cordon from an operator's. It returns whether it
// did. A missing Node is not an error: the cordon target may have gone away, in which
// case there is nothing to drain.
//
// Cordon only claims a cordon ONP actually places. If the node is already
// unschedulable — an operator cordoned it, or ONP did on a prior reconcile — it is
// left untouched and the marker is not stamped: a cordon ONP did not transition
// must never be auto-uncordoned on a later wake. The drain proceeds regardless,
// since the node being unschedulable is all the drain needs.
func (r *MachineReconciler) cordon(ctx context.Context, nodeName string) (bool, error) {
	if nodeName == "" {
		return false, nil
	}
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get node %q to cordon: %w", nodeName, err)
	}
	if node.Spec.Unschedulable {
		return false, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = true
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[v1alpha1.AnnotationCordonedByONP] = "true"
	if err := r.Patch(ctx, &node, patch); err != nil {
		return false, fmt.Errorf("cordon node %q: %w", nodeName, err)
	}
	return true, nil
}

// dropStaleCordonMarker removes the cordoned-by-onp marker from a Node that is
// no longer cordoned. The marker only means something on a cordoned Node.
func (r *MachineReconciler) dropStaleCordonMarker(ctx context.Context, nodeName string) error {
	node, err := backingNode(ctx, r.Client, nodeName)
	if err != nil || node == nil || node.Spec.Unschedulable {
		return err
	}
	if _, marked := node.Annotations[v1alpha1.AnnotationCordonedByONP]; !marked {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	delete(node.Annotations, v1alpha1.AnnotationCordonedByONP)
	if err := r.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("drop stale cordon marker from node %q: %w", nodeName, err)
	}
	return nil
}

// uncordonIfONPCordoned lifts a cordon ONP placed during a scale-down, so a node
// that goes on serving is schedulable again. It uncordons only nodes carrying the
// onp.zzzinho.github.io/cordoned-by-onp marker, leaving an operator's manual cordon untouched. It
// returns whether it uncordoned, so the caller can emit an Event. A missing Node is
// not an error.
//
// It reads the API server: a drain can stop right after its cordon, before the cache
// shows the marker, and nothing lifts a cordon left on a Ready Machine's node.
func (r *MachineReconciler) uncordonIfONPCordoned(ctx context.Context, nodeName string) (bool, error) {
	if nodeName == "" {
		return false, nil
	}
	var node corev1.Node
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get node %q to uncordon: %w", nodeName, err)
	}
	if _, marked := node.Annotations[v1alpha1.AnnotationCordonedByONP]; !marked {
		return false, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = false
	delete(node.Annotations, v1alpha1.AnnotationCordonedByONP)
	if err := r.Patch(ctx, &node, patch); err != nil {
		return false, fmt.Errorf("uncordon node %q: %w", nodeName, err)
	}
	return true, nil
}

// podsKeepingNodeOn lists the pods scheduled on the node that keep it from being
// powered off (see keepsNodeOn). The drain loop reads it to decide when the node
// is empty enough to power off, and the scale-down path reads it to decide
// whether the node is idle — so a node is detected "empty" by exactly the
// condition the drain later confirms. What an unforced drain may actually evict
// is the narrower isDrainable subset. nodeName "" yields no pods.
func podsKeepingNodeOn(ctx context.Context, c client.Client, nodeName string) ([]corev1.Pod, error) {
	if nodeName == "" {
		return nil, nil
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.MatchingFields{IndexPodNodeName: nodeName}); err != nil {
		return nil, err
	}
	kept := make([]corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		if keepsNodeOn(&pods.Items[i]) {
			kept = append(kept, pods.Items[i])
		}
	}
	return kept, nil
}

// keepsNodeOn reports whether a pod keeps its node from being powered off: it is
// workload (see isWorkload), or it is any unfinished pod — a DaemonSet or static
// pod included — carrying do-not-disrupt, which the annotation's contract honors
// on every pod. A drain never evicts the latter (they are not drainable), so such
// a node stalls its drain until the timeout rather than going down under the pod.
func keepsNodeOn(pod *corev1.Pod) bool {
	if isWorkload(pod) {
		return true
	}
	finished := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	return !finished && hasDoNotDisrupt(pod)
}

// evictPod issues one eviction through the injected Evict func, or the
// controller-runtime Eviction subresource when none is wired.
func (r *MachineReconciler) evictPod(ctx context.Context, pod *corev1.Pod) error {
	if r.Evict != nil {
		return r.Evict(ctx, pod)
	}
	return evictViaSubResource(ctx, r.Client, pod)
}

// evictViaSubResource POSTs a policy/v1 Eviction for the pod through the
// client's eviction subresource — the Eviction API, so PodDisruptionBudgets are
// honored (a blocked eviction comes back as TooManyRequests). It never deletes
// the pod directly. This is the default Evict wired in production.
func evictViaSubResource(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
	}
	return c.SubResource("eviction").Create(ctx, pod, eviction)
}

// isWorkload reports whether the pod keeps its node non-empty: a drain must clear
// it before the node can power off, and the scale-down path counts it as occupying
// the node. Like kubectl drain --ignore-daemonsets it leaves out DaemonSet-owned
// pods (rescheduled to the node regardless) and mirror/static pods (not
// API-managed); finished pods do not count either.
//
// A terminating pod is still workload: it runs its graceful shutdown (preStop,
// terminationGracePeriodSeconds) on this node until it is gone, so — like kubectl
// drain, which waits for evicted pods to be deleted — the node is not empty, and
// must not be powered off, until then. isDrainable keeps the drain from evicting
// it a second time.
//
// A pod an unforced drain will not evict (do-not-disrupt, no controller) is still
// workload — it keeps the node non-empty, so scale-down never targets its node and
// a drain never reports the node empty while it runs. Whether a drain may *evict*
// it is a separate decision, made by isDrainable: emptiness (this function) and
// evictability (isDrainable) diverge precisely on those pods, which is why they are
// two predicates, not one.
func isWorkload(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, ok := pod.Annotations[mirrorPodAnnotation]; ok {
		return false
	}
	return !ownedByDaemonSet(pod)
}

// ownedByDaemonSet reports whether a DaemonSet owns the pod.
func ownedByDaemonSet(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// isDrainable reports whether a drain should evict the pod. It is the workload set
// minus the pods an unforced drain must not evict: do-not-disrupt pods, and pods no
// controller would create again. A node carrying only such a pod never empties, and
// the drain times out rather than disrupting it. force lifts both exemptions: an
// operator who sets drain.force has explicitly opted into evicting them. A pod
// already terminating has been evicted (or deleted) once; the drain just waits for it.
//
// kubectl drain also refuses pods without a controller. Unlike it, a pod with an
// emptyDir volume does not hold the drain: its controller starts it again elsewhere,
// and cluster autoscalers commonly evict such pods too.
func isDrainable(pod *corev1.Pod, force bool) bool {
	if !isWorkload(pod) || pod.DeletionTimestamp != nil {
		return false
	}
	if force {
		return true
	}
	return hasController(pod) && !hasDoNotDisrupt(pod)
}

// hasController reports whether a controller owns the pod, and so replaces it once
// it is evicted. A bare pod is gone for good.
func hasController(pod *corev1.Pod) bool {
	return metav1.GetControllerOfNoCopy(pod) != nil
}

// drainBlockers names a few of the pods left on a node that did not drain, each with
// what keeps it there. The pods this drain never evicts come first: the others may go
// by themselves, but no later drain gets past these. Pods already terminating come last.
func drainBlockers(pods []corev1.Pod, force bool) string {
	const named = 3
	var never, refused, leaving []string
	for i := range pods {
		pod := &pods[i]
		name := pod.Namespace + "/" + pod.Name
		switch {
		case pod.DeletionTimestamp != nil:
			leaving = append(leaving, name+" (still terminating)")
		case isDrainable(pod, force):
			refused = append(refused, name+" (eviction not granted, check its PodDisruptionBudget)")
		case hasDoNotDisrupt(pod):
			never = append(never, name+" (do-not-disrupt)")
		default:
			never = append(never, name+" (no controller to create it again)")
		}
	}
	out := slices.Concat(never, refused, leaving)
	if rest := len(out) - named; rest > 0 {
		out = append(out[:named], fmt.Sprintf("%d more", rest))
	}
	return strings.Join(out, ", ")
}

// hasDoNotDisrupt reports whether the pod carries the do-not-disrupt annotation set
// to its trigger value.
func hasDoNotDisrupt(pod *corev1.Pod) bool {
	return pod.Annotations[v1alpha1.AnnotationDoNotDisrupt] == v1alpha1.AnnotationDoNotDisruptValue
}

// requeueForBoot returns how long to wait before re-reconciling a Booting
// Machine: the smaller of the poll interval and the remaining boot budget, so
// we wake up close to the deadline even when polling slower.
func (r *MachineReconciler) requeueForBoot(m *v1alpha1.Machine) time.Duration {
	if m.Status.BootStartTime == nil {
		return bootPollInterval
	}
	remaining := r.BootTimeout - r.Clock.Since(m.Status.BootStartTime.Time)
	if remaining < bootPollInterval {
		if remaining < 0 {
			remaining = 0
		}
		return remaining
	}
	return bootPollInterval
}

// requeueForShutdown returns how long to wait before re-reconciling a
// ShuttingDown Machine: the smaller of the poll interval and the remaining
// shutdown budget, so we wake up close to the deadline even when polling slower.
// It mirrors requeueForBoot.
func (r *MachineReconciler) requeueForShutdown(m *v1alpha1.Machine) time.Duration {
	if m.Status.ShutdownStartTime == nil {
		return shutdownPollInterval
	}
	remaining := r.ShutdownTimeout - r.Clock.Since(m.Status.ShutdownStartTime.Time)
	if remaining < shutdownPollInterval {
		if remaining < 0 {
			remaining = 0
		}
		return remaining
	}
	return shutdownPollInterval
}

// removeWakeAnnotation strips the one-shot wake trigger via a patch so the
// removal does not clobber concurrent spec edits.
func (r *MachineReconciler) removeWakeAnnotation(ctx context.Context, m *v1alpha1.Machine) error {
	if _, ok := m.Annotations[v1alpha1.AnnotationWakeNow]; !ok {
		return nil
	}
	patch := client.MergeFrom(m.DeepCopy())
	delete(m.Annotations, v1alpha1.AnnotationWakeNow)
	if err := r.Patch(ctx, m, patch); err != nil {
		return fmt.Errorf("remove wake-now annotation from machine %q: %w", m.Name, err)
	}
	return nil
}

// wakeRequested reports whether the wake-now annotation is set to its trigger
// value.
func wakeRequested(m *v1alpha1.Machine) bool {
	return m.Annotations[v1alpha1.AnnotationWakeNow] == v1alpha1.AnnotationWakeNowValue
}

// removeDrainAnnotation strips the one-shot drain trigger. The patch carries m's
// resourceVersion: an operator may have just written drain-now=true over the value
// m was read with, and that request must be seen, not deleted.
func (r *MachineReconciler) removeDrainAnnotation(ctx context.Context, m *v1alpha1.Machine) error {
	if _, ok := m.Annotations[v1alpha1.AnnotationDrainNow]; !ok {
		return nil
	}
	patch := client.MergeFromWithOptions(m.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(m.Annotations, v1alpha1.AnnotationDrainNow)
	if err := r.Patch(ctx, m, patch); err != nil {
		return fmt.Errorf("remove drain-now annotation from machine %q: %w", m.Name, err)
	}
	return nil
}

// drainRequested reports whether drain-now asks for a drain, set by an operator or
// by ONP's own scale-down.
func drainRequested(m *v1alpha1.Machine) bool {
	return operatorDrainRequested(m) || m.Annotations[v1alpha1.AnnotationDrainNow] == v1alpha1.AnnotationDrainNowWhenEmpty
}

// operatorDrainRequested reports whether drain-now holds the operator's value, the
// one that lets the drain evict pods.
func operatorDrainRequested(m *v1alpha1.Machine) bool {
	return m.Annotations[v1alpha1.AnnotationDrainNow] == v1alpha1.AnnotationDrainNowValue
}

// markDrainRunning records on a Draining Machine who asked for the drain, as
// drainByOperator or drainByScaleDown.
func markDrainRunning(m *v1alpha1.Machine, by string) {
	setCondition(m, v1alpha1.ConditionDrainSucceeded, metav1.ConditionUnknown, by, "drain in progress")
}

// drainRequestedBy returns who asked for the drain under way, as markDrainRunning
// recorded it. Anything else means it is not known.
func drainRequestedBy(m *v1alpha1.Machine) string {
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionDrainSucceeded)
	if c == nil {
		return ""
	}
	return c.Reason
}

// stampNotReadySince records the instant a Ready Machine's Node was first seen
// NotReady, the anchor for the node-loss grace window. It uses a MergeFrom status
// patch so it sends only that one field and does not clobber concurrent status
// writes (the scale-down path patches emptySince on the same object).
func (r *MachineReconciler) stampNotReadySince(ctx context.Context, m *v1alpha1.Machine) error {
	orig := m.DeepCopy()
	now := metav1.NewTime(r.Clock.Now())
	m.Status.NotReadySince = &now
	if err := r.Status().Patch(ctx, m, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("stamp notReadySince on machine %q: %w", m.Name, err)
	}
	return nil
}

// clearNotReadySince drops the node-loss anchor when the Node is Ready again. It
// is a no-op when the anchor is already unset. The patch nils the field via a JSON
// merge patch (omitempty -> the diff sends notReadySince: null), mirroring the
// scale-down path's clearEmptySince.
func (r *MachineReconciler) clearNotReadySince(ctx context.Context, m *v1alpha1.Machine) error {
	if m.Status.NotReadySince == nil {
		return nil
	}
	orig := m.DeepCopy()
	m.Status.NotReadySince = nil
	if err := r.Status().Patch(ctx, m, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("clear notReadySince on machine %q: %w", m.Name, err)
	}
	return nil
}

// setCondition writes a standard condition, stamping LastTransitionTime only on
// an actual status change.
func setCondition(m *v1alpha1.Machine, condType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: m.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// SetupWithManager wires the reconciler: it owns Machine objects and watches
// Nodes, fanning a Node event out to the Machine that links it via nodeName.
func (r *MachineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Machine{}).
		Watches(
			&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.machinesForNode),
		).
		Named("machine").
		Complete(r)
}

// machinesForNode maps a Node event to reconcile requests for every Machine
// whose spec.nodeName points at it, found through the field index.
func (r *MachineReconciler) machinesForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	return requestsForMachinesOnNode(ctx, r.Client, node.Name)
}
