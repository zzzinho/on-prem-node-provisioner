package controller

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// TestScaleUpBlockedMessageIgnoresMemberOrder: a pool's members reach the
// ScaleUpBlocked message in whatever order the cache lists them. The message
// names them in sorted order, so a re-check lists the same text and the recorder
// folds the repeats into one Event.
func TestScaleUpBlockedMessageIgnoresMemberOrder(t *testing.T) {
	t.Parallel()

	failing := func(name string) *v1alpha1.Machine {
		m := wakingMachine(name)
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionPowerOnSucceeded,
			Status:             metav1.ConditionFalse,
			Reason:             reasonPowerOnFailed,
			LastTransitionTime: metav1.NewTime(scaleUpBase),
		})
		return m
	}
	// A wake that timed out its boot just now holds its slot one more boot timeout.
	failedWake := func(name string) *v1alpha1.Machine {
		m := scaleMachine(name, map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateFailed)
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reasonBootTimeout,
			LastTransitionTime: metav1.NewTime(scaleUpBase),
		})
		return m
	}

	const (
		head      = `pool "gpu" is at its maxNodes cap; not waking a node for this pod (`
		failingIn = `Machine(s) a, b, c hold a slot while their power-on keeps failing`
		heldA     = `Machine "a" failed its wake and holds a slot until 2026-01-01T12:10:00Z in case its node still comes up`
		heldB     = `Machine "b" failed its wake and holds a slot until 2026-01-01T12:10:00Z in case its node still comes up`
		heldC     = `Machine "c" failed its wake and holds a slot until 2026-01-01T12:10:00Z in case its node still comes up`
	)

	tests := []struct {
		name  string
		build func(name string) *v1alpha1.Machine
		want  string
	}{
		{"power-on keeps failing", failing, head + failingIn + ")"},
		{"failed wake holding its slot", failedWake, head + heldA + "; " + heldB + "; " + heldC + ")"},
	}
	orders := [][]string{
		{"a", "b", "c"},
		{"a", "c", "b"},
		{"b", "a", "c"},
		{"b", "c", "a"},
		{"c", "a", "b"},
		{"c", "b", "a"},
	}

	for _, tt := range tests {
		for _, order := range orders {
			t.Run(tt.name+"/"+order[0]+order[1]+order[2], func(t *testing.T) {
				t.Parallel()
				r := &ScaleUpReconciler{Clock: clocktesting.NewFakeClock(scaleUpBase), BootTimeout: 10 * time.Minute}
				var members []v1alpha1.Machine
				for _, name := range order {
					members = append(members, *tt.build(name))
				}
				if got := r.capBlockedMessage("gpu", members); got != tt.want {
					t.Errorf("members listed %v:\n got %q\nwant %q", order, got, tt.want)
				}
			})
		}
	}
}
