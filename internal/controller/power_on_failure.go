package controller

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// powerOnRetryInterval is how soon an Off Machine whose power-on just failed is
// tried again, unless its retry timeout runs out sooner.
const powerOnRetryInterval = 15 * time.Second

// powerOnFailingSince reports when the open run of power-on failures began, and
// whether one is open. A run is the stretch during which one wake's power-on
// keeps erroring, recorded on the PowerOnSucceeded condition: open while it is
// False with reason PowerOnFailed, begun at its lastTransitionTime. A run ends
// when the power-on is accepted (True), when the retry timeout fails the Machine
// (reason PowerOnTimeout), or when the wake is withdrawn or the Node comes up
// anyway (closePowerOnFailure). Ending it on each keeps a failure left by an
// earlier wake from counting against the next one.
func powerOnFailingSince(m *v1alpha1.Machine) (time.Time, bool) {
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonPowerOnFailed {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, true
}

// recordPowerOnFailure writes a failed power-on into m's status. It opens a run
// at now unless one is already open, which keeps its start.
func recordPowerOnFailure(m *v1alpha1.Machine, err error, now time.Time) {
	if _, open := powerOnFailingSince(m); !open {
		meta.RemoveStatusCondition(&m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded)
	}
	meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionPowerOnSucceeded,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: m.Generation,
		LastTransitionTime: metav1.NewTime(now),
		Reason:             reasonPowerOnFailed,
		Message:            err.Error(),
	})
}

// closePowerOnFailure drops a failed power-on from m's status, be it an open run or
// one its retry timeout ended, and reports whether it changed m's status.
func closePowerOnFailure(m *v1alpha1.Machine) bool {
	if !meta.IsStatusConditionFalse(m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded) {
		return false
	}
	return meta.RemoveStatusCondition(&m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded)
}

// powerOnRetryExpired reports whether m's power-on has kept failing for timeout
// or longer as of now.
func powerOnRetryExpired(m *v1alpha1.Machine, now time.Time, timeout time.Duration) bool {
	since, open := powerOnFailingSince(m)
	return open && now.Sub(since) >= timeout
}

// failExpiredPowerOn fails m when its power-on has kept failing for the whole retry
// timeout, and reports whether it had. The message carries the last error recorded.
func (r *MachineReconciler) failExpiredPowerOn(ctx context.Context, m *v1alpha1.Machine, now time.Time) (bool, error) {
	if !powerOnRetryExpired(m, now, r.PowerOnRetryTimeout) {
		return false, nil
	}
	last := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionPowerOnSucceeded)
	msg := fmt.Sprintf("power-on kept failing for %s: %s", r.PowerOnRetryTimeout, last.Message)
	setCondition(m, v1alpha1.ConditionPowerOnSucceeded, metav1.ConditionFalse, reasonPowerOnTimeout, msg)
	return true, r.fail(ctx, m, reasonPowerOnTimeout, msg)
}

// requeueForPowerOn returns how long to wait before retrying a failed power-on:
// the retry interval, or less when the retry timeout runs out sooner, so the
// Machine is failed on time.
func (r *MachineReconciler) requeueForPowerOn(m *v1alpha1.Machine, now time.Time) time.Duration {
	since, open := powerOnFailingSince(m)
	if !open {
		return powerOnRetryInterval
	}
	return min(powerOnRetryInterval, r.PowerOnRetryTimeout-now.Sub(since))
}
