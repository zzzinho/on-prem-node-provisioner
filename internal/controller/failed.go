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

// failedRecheck is how often a Failed Machine whose Node is up retries the template
// that keeps it out of service.
const failedRecheck = time.Minute

// reconcileFailed moves a Failed Machine on once something settles what its host is
// doing: an operator's wake-now, its Node coming up after a failed wake, or its Node
// going down after the failure. Time alone never does: a host that was not seen to
// go down may still be running.
func (r *MachineReconciler) reconcileFailed(ctx context.Context, m *v1alpha1.Machine) (ctrl.Result, error) {
	if err := r.refuseDrainWhileFailed(ctx, m); err != nil {
		return ctrl.Result{}, err
	}
	// As in reconcileReady: someone may uncordon the node here, then cordon it again.
	if err := r.dropStaleCordonMarker(ctx, m.Spec.NodeName); err != nil {
		return ctrl.Result{}, err
	}
	if wakeRequested(m) {
		// wake-now stays set: reconcileOff adopts a Node that is up, or powers the host on.
		return ctrl.Result{}, r.leaveFailed(ctx, m, v1alpha1.MachineStateOff)
	}
	failure := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionReady)
	if failure == nil || failure.Status != metav1.ConditionFalse {
		// Failed by 0.8.6 or earlier on a drain timeout, the only failure that left
		// Ready as it was. A drain timeout returns the Machine to Ready now.
		return ctrl.Result{}, r.leaveFailed(ctx, m, v1alpha1.MachineStateReady)
	}
	up, err := nodeIsReady(ctx, r.Client, m.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("check node %q readiness: %w", m.Spec.NodeName, err)
	}
	switch {
	case up && m.Status.NotReadySince != nil:
		// The Node was not lost after all. This write brings the Machine back here.
		return ctrl.Result{}, r.clearNotReadySince(ctx, m)
	case up && failure.Reason == reasonShutdownTimeout:
		// It was up all along, and its power-off may still land.
		return ctrl.Result{}, nil
	case up:
		return r.returnToService(ctx, m)
	case failedMidWake(failure.Reason):
		// The host never came up; wait for its Node or for wake-now.
		return ctrl.Result{}, nil
	case failure.Reason == reasonShutdownTimeout:
		// A Node that was NotReady before the failure says nothing about the host.
		down, err := nodeWentDownSince(ctx, r.Client, m.Spec.NodeName, failure.LastTransitionTime.Time)
		if err != nil || !down {
			return ctrl.Result{}, err
		}
	}
	return r.reconcileNodeLost(ctx, m)
}

// returnToService moves a Failed Machine whose Node is Ready to Ready, once the
// Node takes the template. Until then nothing is written to its status, so a
// template that keeps being refused costs one attempt a failedRecheck.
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
	if err := r.leaveFailed(ctx, m, v1alpha1.MachineStateReady); err != nil {
		return ctrl.Result{}, err
	}
	r.announceReady(m, uncordoned, drift)
	return ctrl.Result{}, nil
}

// leaveFailed moves a Failed Machine to state, without what the failed wake or drain
// left on it. The write is a plain Status().Update, not commitStatus: a decision made
// from a stale cache must lose to the newer state, not be replayed on it.
func (r *MachineReconciler) leaveFailed(ctx context.Context, m *v1alpha1.Machine, state v1alpha1.MachineState) error {
	m.Status.State = state
	m.Status.BootStartTime, m.Status.DrainStartTime, m.Status.NotReadySince = nil, nil, nil
	closePowerOnFailure(m)
	if err := r.Status().Update(ctx, m); err != nil {
		return fmt.Errorf("move failed machine %q to %s: %w", m.Name, state, err)
	}
	return nil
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
