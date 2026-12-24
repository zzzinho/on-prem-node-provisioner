package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/metrics"
)

// blockEvictions makes a PodDisruptionBudget refuse every eviction.
func (f *capFixture) blockEvictions() {
	f.machines.Evict = func(context.Context, *corev1.Pod) error { return apierrors.NewTooManyRequests("disruption budget", 1) }
}

// drainPool is a pool that powers a node off once it has been empty for after,
// with the given drain timeout.
func drainPool(after time.Duration, timeoutSeconds int32) *v1alpha1.NodePool {
	p := whenEmptyPool("edge", &after)
	p.Spec.Drain.TimeoutSeconds = &timeoutSeconds
	return p
}

// TestScaleDownWithDrainTimeoutBelowFloor: a NodePool stored before the CRD
// refused a drain timeout under 20s still powers an empty node off in one drain.
// Honored as written, the drain would stop before it may judge the node empty, and
// with consolidateAfter: 0 start again at once, forever.
func TestScaleDownWithDrainTimeoutBelowFloor(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, drainPool(0, 5), sdMachine("a", stReady, nil), readyNode("a"))
	tl.run(time.Hour)

	if want := []v1alpha1.MachineState{stReady, stDraining, stShuttingDown, stOff}; !slices.Equal(tl.states("a"), want) {
		t.Errorf("Machine states in an hour = %v, want %v", tl.states("a"), want)
	}
}

// TestDrainTimeoutIsNotRetriedWhileThePodStays: a pod lands on the node just as
// automatic scale-down starts to drain it, and its disruption budget blocks the
// eviction. The drain times out once and the node goes on serving the pod; it is
// not drained again while the pod runs, whatever consolidateAfter says.
func TestDrainTimeoutIsNotRetriedWhileThePodStays(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, drainPool(0, 60), sdMachine("a", stReady, nil), readyNode("a"))
	tl.blockEvictions()
	tl.run(0)
	if got := tl.machine(t, "a").Status.State; got != stDraining {
		t.Fatalf("state = %q, want the empty node Draining", got)
	}
	if err := tl.cl.Create(context.Background(), normalPod("late", "a")); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	tl.run(time.Hour)

	if want := []v1alpha1.MachineState{stReady, stDraining, stReady}; !slices.Equal(tl.states("a"), want) {
		t.Errorf("Machine states in an hour = %v, want %v", tl.states("a"), want)
	}
	if tl.node(t, "a").Spec.Unschedulable {
		t.Error("node still cordoned after the drain gave up")
	}
}

// TestNodeDyingDuringDrainEndsOff: a node that dies while a drain is stuck does
// not leave its Machine stuck too. The drain times out to Ready, and the node loss
// then takes the Machine to Off, where a pod can wake it again. Only the cordon ONP
// placed is lifted on the way.
func TestNodeDyingDuringDrainEndsOff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cordoned   bool // by the operator, before the drain
		wantCordon bool
	}{
		{name: "ONP's own cordon is lifted", cordoned: false, wantCordon: false},
		{name: "the operator's cordon stays", cordoned: true, wantCordon: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			node := readyNode("a")
			node.Spec.Unschedulable = tt.cordoned
			tl := newTimeline(t, drainPool(time.Hour, 300), sdMachine("a", stReady, nil), node, normalPod("stuck", "a"))
			tl.blockEvictions()
			tl.annotate(t, "a", v1alpha1.AnnotationDrainNow)
			tl.run(time.Minute)
			tl.setNode("a", corev1.ConditionUnknown)
			tl.run(time.Hour)

			if want := []v1alpha1.MachineState{stReady, stDraining, stReady, stOff}; !slices.Equal(tl.states("a"), want) {
				t.Errorf("Machine states = %v, want %v", tl.states("a"), want)
			}
			if got := tl.node(t, "a").Spec.Unschedulable; got != tt.wantCordon {
				t.Errorf("node cordoned = %v, want %v", got, tt.wantCordon)
			}
		})
	}
}

// TestEveryDrainTimeoutIsRecorded: a second drain that times out is as visible as
// the first: DrainSucceeded says when it happened, and the failure is counted and
// announced again.
//
// Not parallel: it counts on a process-wide metric (see
// TestPromoteToReadySurvivesStatusConflict).
func TestEveryDrainTimeoutIsRecorded(t *testing.T) {
	tl := newTimeline(t, drainPool(time.Hour, 60), sdMachine("a", stReady, nil), readyNode("a"), normalPod("stuck", "a"))
	tl.blockEvictions()
	failures := metrics.DrainFailureTotal.WithLabelValues(metrics.ReasonDrainTimeout)

	for i := 1; i <= 2; i++ {
		before := testutil.ToFloat64(failures)
		asked := tl.clock.Now()
		tl.annotate(t, "a", v1alpha1.AnnotationDrainNow)
		tl.run(time.Hour)

		c := condition(tl.machine(t, "a"), v1alpha1.ConditionDrainSucceeded)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonDrainTimeout {
			t.Fatalf("drain %d: DrainSucceeded = %+v, want False/DrainTimeout", i, c)
		}
		if at := c.LastTransitionTime.Sub(asked); at < time.Minute || at > 2*time.Minute {
			t.Errorf("drain %d: DrainSucceeded changed %s after the drain was asked for, want one to two minutes", i, at)
		}
		if got := testutil.ToFloat64(failures) - before; got != 1 {
			t.Errorf("drain %d: counted %v drain timeouts, want 1", i, got)
		}
		if !eventWith(drainEvents(tl.machineRec), corev1.EventTypeWarning, reasonDrainTimeout) {
			t.Errorf("drain %d: no DrainTimeout Event", i)
		}
	}
}
