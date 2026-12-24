package controller

import (
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// gpuMachine is a member of gpuPoolWithGuards with cpu cores.
func gpuMachine(name, cpu string, state v1alpha1.MachineState) *v1alpha1.Machine {
	return scaleMachine(name, map[string]string{"onp.io/pool": "gpu"}, cpu, "8Gi", state)
}

// failedAgo records on m that it failed for reason ago before scaleUpBase.
func failedAgo(m *v1alpha1.Machine, reason string, ago time.Duration) *v1alpha1.Machine {
	meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason,
		LastTransitionTime: metav1.NewTime(scaleUpBase.Add(-ago)),
	})
	return m
}

func askedToWake(m *v1alpha1.Machine) *v1alpha1.Machine {
	m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
	return m
}

// TestScaleUpWakesFailedMachinesLast: which Machine a pending pod wakes when some
// have failed. "small" is the best fit in every row, so it wins unless its failure
// holds it back. The boot timeout, and so the slot hold, is ten minutes.
func TestScaleUpWakesFailedMachinesLast(t *testing.T) {
	t.Parallel()

	small, big := func(s v1alpha1.MachineState) *v1alpha1.Machine { return gpuMachine("small", "2", s) },
		func(s v1alpha1.MachineState) *v1alpha1.Machine { return gpuMachine("big", "16", s) }
	tests := []struct {
		name string
		objs []client.Object
		want string // "" for none
	}{
		{name: "a Machine that has not failed goes first, whatever its size",
			objs: []client.Object{failedAgo(small(stFailed), reasonBootTimeout, time.Hour), big(stOff)}, want: "big"},
		{name: "a Machine whose power-on had failed is woken again when it is the only one left",
			objs: []client.Object{failedAgo(small(stFailed), reasonPowerOnTimeout, time.Hour), big(stReady), cutOffNode("small")}, want: "small"},
		{name: "a failed Machine is not woken again while it holds its slot",
			objs: []client.Object{failedAgo(small(stFailed), reasonBootTimeout, 9*time.Minute)}},
		{name: "a Machine whose retry was withdrawn still goes last",
			objs: []client.Object{failedAgo(small(stOff), reasonBootTimeout, time.Hour), big(stOff)}, want: "big"},
		{name: "of two failed Machines, the one that failed longer ago goes first",
			objs: []client.Object{failedAgo(small(stFailed), reasonBootTimeout, time.Hour), failedAgo(big(stFailed), reasonBootTimeout, 2*time.Hour)}, want: "big"},
		{name: "a failed Machine whose Node is up needs no wake",
			objs: []client.Object{failedAgo(small(stFailed), reasonBootTimeout, time.Hour), readyNode("small")}},
		{name: "a Machine whose power-off was not seen to land is left alone",
			objs: []client.Object{failedAgo(small(stFailed), reasonShutdownTimeout, time.Hour), notReadyNode("small")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newCapFixture(t, append(tt.objs, gpuPoolWithGuards(nil, nil, nil), pendingPod("1", "1Gi", true))...)
			f.reconcilePod(t)
			var got string
			for name := range wokenMachines(t, f.cl) {
				got += name
			}
			if got != tt.want {
				t.Errorf("woken = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFailedMachineWhoseNodeJustCameUpIsNotWoken: the cache still shows the Node of
// a failed Machine down, but the API server has it Ready. The check made right
// before a wake sees that.
func TestFailedMachineWhoseNodeJustCameUpIsNotWoken(t *testing.T) {
	t.Parallel()

	objs := func(node *corev1.Node) []client.Object {
		return []client.Object{gpuPoolWithGuards(nil, nil, nil), pendingPod("1", "1Gi", true), node,
			failedAgo(gpuMachine("late", "4", stFailed), reasonBootTimeout, time.Hour)}
	}
	f := newCapFixture(t, objs(notReadyNode("late"))...)
	f.scaleUp.APIReader = newCapFixture(t, objs(readyNode("late"))...).cl
	f.reconcilePod(t)
	if wokenMachines(t, f.cl)["late"] {
		t.Error("woken although its Node is up")
	}
}

// TestRetryOfFailedWakeHoldsBackOnlyOtherRetries: from the moment a failed Machine
// is asked to wake again until its boot ends, a pod may wake a Machine that has not
// failed, but not a second failed one.
func TestRetryOfFailedWakeHoldsBackOnlyOtherRetries(t *testing.T) {
	t.Parallel()

	failingPowerOn := askedToWake(failedAgo(gpuMachine("retried", "2", stOff), reasonBootTimeout, time.Hour))
	recordPowerOnFailure(failingPowerOn, errAgentDown, scaleUpBase)
	retries := []struct {
		name    string
		retried *v1alpha1.Machine
	}{
		{"asked to wake", askedToWake(failedAgo(gpuMachine("retried", "2", stFailed), reasonBootTimeout, time.Hour))},
		{"power-on failing again", failingPowerOn},
		{"booting", failedAgo(gpuMachine("retried", "2", stBooting), reasonBootTimeout, time.Hour)},
	}
	others := []struct {
		name  string
		other *v1alpha1.Machine
		want  bool
	}{
		{"wakes a sound Machine", gpuMachine("other", "4", stOff), true},
		{"does not wake a second failed Machine", failedAgo(gpuMachine("other", "4", stFailed), reasonBootTimeout, 2*time.Hour), false},
	}
	for _, r := range retries {
		for _, o := range others {
			t.Run(r.name+": the pod "+o.name, func(t *testing.T) {
				t.Parallel()
				f := newCapFixture(t, gpuPoolWithGuards(nil, nil, nil), pendingPod("1", "1Gi", true), r.retried.DeepCopy(), o.other.DeepCopy())
				f.reconcilePod(t)
				if got := wakeRequested(f.machine(t, "other")); got != o.want {
					t.Errorf("other woken = %v, want %v", got, o.want)
				}
			})
		}
	}
}

// TestFailedMachineAskedToWakeHoldsASlot: an operator's wake-now on a Failed
// Machine takes its pool's last maxNodes slot at once, before the Machine leaves
// Failed.
func TestFailedMachineAskedToWakeHoldsASlot(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{reasonBootTimeout, reasonShutdownTimeout} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			f := newCapFixture(t, gpuPoolWithGuards(int32Ptr(1), nil, nil), pendingPod("1", "1Gi", true),
				askedToWake(failedAgo(gpuMachine("too-small", "500m", stFailed), reason, time.Hour)), gpuMachine("idle", "4", stOff))
			f.reconcilePod(t)
			if wokenMachines(t, f.cl)["idle"] {
				t.Error("idle woken, want the slot held by the Machine an operator asked to wake")
			}
		})
	}
}

// TestLateHostStaysWithinMaxNodes: in a pool capped at one node, "slow" takes
// longer to boot than the boot timeout while "idle" would come up in a minute. The
// pod gets one node, never two at once.
func TestLateHostStaysWithinMaxNodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		boot   time.Duration
		byHand bool // an operator sets wake-now a minute after the failure
	}{
		{name: "it comes up by itself after the failure", boot: 19 * time.Minute},
		{name: "an operator wakes it again after the failure", boot: 16 * time.Minute, byHand: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tl := newTimeline(t, gpuPoolWithGuards(int32Ptr(1), nil, nil),
				gpuMachine("slow", "2", stOff), gpuMachine("idle", "16", stOff), notReadyNode("slow"), notReadyNode("idle"))
			tl.boots["slow"], tl.boots["idle"] = tt.boot, time.Minute
			tl.addPod()
			tl.run(11 * time.Minute)
			if want := []v1alpha1.MachineState{stOff, stBooting, stFailed}; !slices.Equal(tl.states("slow"), want) {
				t.Fatalf("slow went through %v, want %v", tl.states("slow"), want)
			}
			if tt.byHand {
				tl.annotate(t, "slow", v1alpha1.AnnotationWakeNow)
			}
			tl.run(6 * time.Hour)

			if tl.maxUp != 1 {
				t.Errorf("%d nodes up at once, want 1 in a pool capped at maxNodes=1", tl.maxUp)
			}
			if got := tl.machine(t, "slow").Status.State; got != stReady {
				t.Errorf("slow = %q, want Ready", got)
			}
		})
	}
}

// TestDeadMachineIsRetriedAtAFixedInterval: while a dead host is all that would fit
// a pod, it is powered on again every two boot timeouts, one to boot and one with
// its slot held, and the interval does not grow.
func TestDeadMachineIsRetriedAtAFixedInterval(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, gpuPoolWithGuards(int32Ptr(1), nil, nil), gpuMachine("dead", "2", stOff), notReadyNode("dead"))
	tl.addPod()
	tl.run(24 * time.Hour)

	boots := tl.entered("dead", stBooting)
	if len(boots) < 68 {
		t.Fatalf("booted %d times in a day, want about every 20 minutes", len(boots))
	}
	for i := 1; i < len(boots); i++ {
		if gap := boots[i].Sub(boots[i-1]); gap < 20*time.Minute || gap > 21*time.Minute {
			t.Errorf("retry %d came %s after the one before, want 20 to 21 minutes", i, gap)
		}
	}
}

// TestRetriesReachTheRepairedMachine: three Machines have failed and the largest
// has been repaired since. The retries go round, so its turn comes although two
// dead ones fit the pod better.
func TestRetriesReachTheRepairedMachine(t *testing.T) {
	t.Parallel()

	tl := newTimeline(t, gpuPoolWithGuards(int32Ptr(1), nil, nil),
		gpuMachine("dead-1", "2", stOff), gpuMachine("dead-2", "4", stOff), gpuMachine("repaired", "8", stOff))
	tl.addPod()
	tl.run(time.Hour) // each fails once
	for _, name := range []string{"dead-1", "dead-2", "repaired"} {
		if len(tl.entered(name, stFailed)) == 0 {
			t.Fatalf("%s has not failed in the first hour: %v", name, tl.states(name))
		}
	}
	tl.boots["repaired"] = time.Minute
	tl.run(time.Hour)

	if got := tl.machine(t, "repaired").Status.State; got != stReady {
		t.Errorf("repaired = %q an hour after its repair, want Ready", got)
	}
}

// TestRepairedMachineIsAnOrdinaryCandidateAgain: once a wake of a Machine that had
// failed succeeds, the failure is forgotten: after its next power-off it goes
// before a larger Machine that never failed.
func TestRepairedMachineIsAnOrdinaryCandidateAgain(t *testing.T) {
	t.Parallel()

	pool := gpuPoolWithGuards(nil, nil, nil)
	pool.Spec.Disruption = v1alpha1.DisruptionSpec{ConsolidationPolicy: v1alpha1.ConsolidationPolicyWhenEmpty,
		ConsolidateAfter: &metav1.Duration{Duration: 5 * time.Minute}}
	tl := newTimeline(t, pool, gpuMachine("small", "2", stOff))
	tl.addPod()
	tl.run(15 * time.Minute)
	tl.boots["small"] = time.Minute // repaired; the next retry works
	tl.run(time.Hour)
	tl.deletePod()
	tl.run(time.Hour)
	if want := []v1alpha1.MachineState{stOff, stBooting, stFailed, stOff, stBooting, stReady, stDraining, stShuttingDown, stOff}; !slices.Equal(tl.states("small"), want) {
		t.Fatalf("small went through %v, want %v", tl.states("small"), want)
	}

	if err := tl.cl.Create(t.Context(), gpuMachine("big", "16", stOff)); err != nil {
		t.Fatalf("create machine: %v", err)
	}
	tl.addPod()
	tl.run(time.Hour)
	if got := tl.machine(t, "small").Status.State; got != stReady {
		t.Errorf("small = %q, want the repaired Machine woken again as the best fit", got)
	}
	if got := tl.entered("big", stBooting); len(got) != 0 {
		t.Error("big was woken, want only the best fit")
	}
}
