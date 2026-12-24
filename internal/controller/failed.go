package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// This file is the way into Failed and the ways out of it. A Machine is Failed
// after a wake that never brought its Node up, a Node that refused the template, or
// a power-off nobody saw land. The reason on its Ready=False condition says which,
// and what the Node does next settles most of them (reconcileFailed). Time alone
// never does: a host that was not seen to go down may still be running.

// failedRecheck is how often a Failed Machine whose Node is up retries the template
// that keeps it out of service.
const failedRecheck = time.Minute

// fail moves a Machine into Failed, with reason on its Ready condition stamped now
// even when Ready was False already: failedWakeHoldUntil and nodeLostSinceFailure
// count from it.
//
// The wake request that led here is spent, and it goes before the status is
// written: a Failed Machine takes wake-now as an operator's order, so one left
// behind by a failed cleanup would power the host on again.
func (r *MachineReconciler) fail(ctx context.Context, m *v1alpha1.Machine, reason, message string) error {
	status := m.Status.DeepCopy() // the patch reads the stored status back into m
	if err := r.takeAnnotation(ctx, m, v1alpha1.AnnotationWakeNow); err != nil {
		return err
	}
	m.Status = *status
	m.Status.State = v1alpha1.MachineStateFailed
	m.Status.BootStartTime = nil
	m.Status.ShutdownStartTime = nil
	restampCondition(m, r.Clock.Now(), v1alpha1.ConditionReady, metav1.ConditionFalse, reason, message)
	if err := r.Status().Update(ctx, m); err != nil {
		return fmt.Errorf("fail machine %q: %w", m.Name, err)
	}
	r.Recorder.Event(m, corev1.EventTypeWarning, reason, message)
	return nil
}

// takeAnnotation removes key from m, or fails with a Conflict when m is not the
// version the API server holds. The patch brings m up to date, so without that
// check a judgment made from a stale m would pass the Status().Update after it.
func (r *MachineReconciler) takeAnnotation(ctx context.Context, m *v1alpha1.Machine, key string) error {
	if _, ok := m.Annotations[key]; !ok {
		return nil
	}
	patch := client.MergeFromWithOptions(m.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(m.Annotations, key)
	if err := r.Patch(ctx, m, patch); err != nil {
		return fmt.Errorf("take annotation %s from machine %q: %w", key, m.Name, err)
	}
	return nil
}

// reconcileFailed moves a Failed Machine on as soon as something settles what its
// host is doing: an operator's wake-now, its Node coming up after a failed wake, or
// its Node going down after the failure. A wake that failed with the Node still
// down is left for scale-up to retry (wakeable), and a power-off nobody saw land is
// left for a human.
//
// Every write that leaves Failed is a plain Status().Update, not commitStatus: a
// decision made from a stale cache must lose to the newer state, not be replayed
// on it.
func (r *MachineReconciler) reconcileFailed(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	if err := r.refuseDrainWhileFailed(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	// As in reconcileReady: someone may uncordon the node here, then cordon it again.
	if err := r.dropStaleCordonMarker(ctx, m.Spec.NodeName); err != nil {
		return ctrl.Result{}, err
	}
	if wakeRequested(m) {
		return ctrl.Result{}, r.handWakeToOff(ctx, m)
	}
	reason, _ := notReadyReason(m)
	if reason == "" {
		return ctrl.Result{}, r.returnOldDrainTimeout(ctx, m)
	}
	ready, err := nodeIsReady(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check node %q readiness: %w", m.Spec.NodeName, err)
	}
	if ready {
		if endsWithNodeUp(reason) {
			return r.returnToService(ctx, m)
		}
		return ctrl.Result{}, r.clearNotReadySince(ctx, m)
	}
	lost, err := r.nodeLostSinceFailure(ctx, m)
	if err != nil {
		return ctrl.Result{}, err
	}
	if lost {
		return r.reconcileNodeLost(ctx, m)
	}
	return ctrl.Result{}, nil
}

// notReadyReason returns the reason and time of a Machine's Ready=False condition,
// or "" when Ready is not False.
func notReadyReason(m *v1alpha1.Machine) (reason string, since time.Time) {
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse {
		return "", time.Time{}
	}
	return c.Reason, c.LastTransitionTime.Time
}

// endsWithNodeUp reports whether a Machine failed for reason belongs back in
// service once its Node is Ready. After a shutdown timeout it does not: the Node
// was up all along, and its power-off may still land.
func endsWithNodeUp(reason string) bool {
	return failedMidWake(reason) || reason == reasonTemplateRejected
}

// nodeLostSinceFailure reports whether a Failed Machine's Node, now NotReady, went
// down after the failure. One that was NotReady already says nothing about the
// host. Only a Ready Node rejects a template, so after that failure any NotReady
// is a later one. A failed wake never counts: scale-up retries it either way.
func (r *MachineReconciler) nodeLostSinceFailure(ctx context.Context, m *v1alpha1.Machine) (bool, error) {
	switch reason, failedAt := notReadyReason(m); reason {
	case reasonTemplateRejected:
		return true, nil
	case reasonShutdownTimeout:
		return nodeWentDownSince(ctx, r.Client, m.Spec.NodeName, failedAt)
	default:
		return false, nil
	}
}

// refuseDrainWhileFailed drops a drain-now from a Failed Machine and says so: left
// in place it would drain the node the moment it is back in service.
func (r *MachineReconciler) refuseDrainWhileFailed(ctx context.Context, m *v1alpha1.Machine) error {
	if _, ok := m.Annotations[v1alpha1.AnnotationDrainNow]; !ok {
		return nil
	}
	if err := r.takeAnnotation(ctx, m, v1alpha1.AnnotationDrainNow); err != nil {
		return err
	}
	r.Recorder.Eventf(m, corev1.EventTypeWarning, reasonDrainRefused,
		"not draining Node %q: the Machine is Failed; dropped %s", m.Spec.NodeName, v1alpha1.AnnotationDrainNow)
	return nil
}

// handWakeToOff moves a Failed Machine to Off with its wake-now still set, so that
// reconcileOff adopts a Node that is up, or powers the host on. The Ready condition
// keeps the reason of the failure until the Machine is Ready (see lastWakeFailed).
func (r *MachineReconciler) handWakeToOff(ctx context.Context, m *v1alpha1.Machine) error {
	m.Status.State = v1alpha1.MachineStateOff
	m.Status.BootStartTime = nil // kept through Failed by 0.8.6 and earlier
	m.Status.NotReadySince = nil
	closePowerOnFailure(m)
	if err := r.Status().Update(ctx, m); err != nil {
		return fmt.Errorf("move failed machine %q to Off for its wake: %w", m.Name, err)
	}
	return nil
}

// returnOldDrainTimeout moves a Machine that 0.8.6 or earlier failed on a drain
// timeout to Ready, where giveUpDrain leaves one now. That failure is the only one
// that did not turn Ready to False.
func (r *MachineReconciler) returnOldDrainTimeout(ctx context.Context, m *v1alpha1.Machine) error {
	m.Status.State = v1alpha1.MachineStateReady
	m.Status.DrainStartTime = nil
	closePowerOnFailure(m)
	if err := r.Status().Update(ctx, m); err != nil {
		return fmt.Errorf("return machine %q to Ready after an old drain timeout: %w", m.Name, err)
	}
	return nil
}

// returnToService moves a Failed Machine whose Node is Ready to Ready, once the
// Node takes the template. Until then it stays Failed and nothing is written to its
// status, so a template that keeps being refused costs one attempt a failedRecheck.
func (r *MachineReconciler) returnToService(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	if err := r.applyNodeTemplate(ctx, m); err != nil {
		r.repeats.Event(r.Recorder, r.Clock.Now(), m, corev1.EventTypeWarning, reasonTemplateRejected,
			fmt.Sprintf("Node %q is Ready but still refuses the template; retrying every %s: %v", m.Spec.NodeName, failedRecheck, err))
		return ctrl.Result{RequeueAfter: failedRecheck}, nil
	}
	uncordoned, err := r.uncordonIfONPCordoned(ctx, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	drift, err := r.capacityDrift(ctx, m, isNativeResource)
	if err != nil {
		return ctrl.Result{}, err
	}
	markReady(m)
	m.Status.NotReadySince = nil
	if err := r.Status().Update(ctx, m); err != nil {
		return ctrl.Result{}, fmt.Errorf("return failed machine %q to Ready: %w", m.Name, err)
	}
	r.announceReady(m, uncordoned, drift)
	return ctrl.Result{}, nil
}
