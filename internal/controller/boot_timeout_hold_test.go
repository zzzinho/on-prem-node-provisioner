package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// bootIfWoken plays a healthy host: a Machine asked to wake is powered on and its
// Node comes up at once.
func (f *capFixture) bootIfWoken(t *testing.T, name string) {
	t.Helper()
	if !wakeRequested(f.machine(t, name)) {
		return
	}
	f.reconcileMachine(t, name)
	f.setNodeReady(t, name)
	f.reconcileMachine(t, name)
}

// readyNodes counts the named Nodes that are up.
func (f *capFixture) readyNodes(t *testing.T, names ...string) int {
	t.Helper()
	n := 0
	for _, name := range names {
		up, err := nodeIsReady(context.Background(), f.cl, name)
		if err != nil {
			t.Fatalf("get node %q: %v", name, err)
		}
		if up {
			n++
		}
	}
	return n
}

// TestBootTimeoutHoldsSlotForBootTimeout follows a wake whose Node is not Ready
// within the boot timeout, in a pool capped at one node. ONP re-sent the power-on
// until the end, so the host may only be slow; the Failed Machine keeps its slot
// for one boot timeout, and a Node that comes up in that window stays the pool's
// only one. A Node still down when the window ends frees the slot for another
// Machine.
func TestBootTimeoutHoldsSlotForBootTimeout(t *testing.T) {
	t.Parallel()

	newFailed := func(t *testing.T) *capFixture {
		t.Helper()
		f := newCapFixture(t,
			gpuPoolWithGuards(int32Ptr(1), nil, nil),
			pendingPod("1", "1Gi", true),
			wakingMachine("slow"),
			notReadyNode("slow"),
			scaleMachine("idle", map[string]string{"onp.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
			notReadyNode("idle"),
		)
		f.acceptPowerOn(t)
		for i := 0; i < 40; i++ { // 15s polls through the 10m boot timeout
			f.reconcileMachine(t, "slow")
			f.reconcilePod(t)
			f.clock.Step(15 * time.Second)
		}
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatal("idle woken while slow was Booting")
		}
		f.reconcileMachine(t, "slow")
		m := f.machine(t, "slow")
		if m.Status.State != v1alpha1.MachineStateFailed {
			t.Fatalf("after the boot timeout: state = %q, want %q", m.Status.State, v1alpha1.MachineStateFailed)
		}
		if ready := condition(m, v1alpha1.ConditionReady); ready == nil || ready.Reason != reasonBootTimeout {
			t.Fatalf("Ready condition = %+v, want reason %s", ready, reasonBootTimeout)
		}
		return f
	}

	t.Run("node that comes up late inside the window stays the only one", func(t *testing.T) {
		t.Parallel()
		f := newFailed(t)

		f.reconcilePod(t)
		f.bootIfWoken(t, "idle")
		f.clock.Step(5 * time.Minute)
		f.setNodeReady(t, "slow")
		f.reconcilePod(t)
		f.bootIfWoken(t, "idle")
		f.clock.Step(time.Hour)
		f.reconcilePod(t)
		f.bootIfWoken(t, "idle")

		if got := f.machine(t, "idle").Status.State; got != v1alpha1.MachineStateOff {
			t.Errorf("idle is %s after slow failed its boot, want Off: the slot is held for slow's late node", got)
		}
		if up := f.readyNodes(t, "slow", "idle"); up > 1 {
			t.Errorf("%d nodes up in a pool capped at maxNodes=1", up)
		}
	})

	t.Run("slot frees when the window runs out, and the pod is requeued for then", func(t *testing.T) {
		t.Parallel()
		f := newFailed(t)

		f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatal("idle woken right after slow was Failed, want the slot held for the boot timeout")
		}

		f.clock.Step(10*time.Minute - 10*time.Second)
		res := f.reconcilePod(t)
		if wokenMachines(t, f.cl)["idle"] {
			t.Fatal("idle woken 10s before the window ran out")
		}
		if res.RequeueAfter != 10*time.Second {
			t.Errorf("10s before the slot frees: RequeueAfter = %v, want 10s", res.RequeueAfter)
		}

		f.clock.Step(10 * time.Second)
		f.reconcilePod(t)
		if !wokenMachines(t, f.cl)["idle"] {
			t.Error("idle not woken once the window ran out, want a dead Machine to free its slot")
		}
	})
}

// TestFailedOffTheWakeFreesSlotAtOnce: a Machine failed with its Node already up
// (its power-off never landed, or the Node rejected the template) has no wake
// that may still land, so once its Node is down it holds no maxNodes slot.
func TestFailedOffTheWakeFreesSlotAtOnce(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{reasonShutdownTimeout, reasonTemplateRejected} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			failed := scaleMachine("failed", map[string]string{"onp.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateFailed)
			failed.Status.Conditions = []metav1.Condition{{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: reason, LastTransitionTime: metav1.NewTime(scaleUpBase),
			}}
			f := newCapFixture(t,
				gpuPoolWithGuards(int32Ptr(1), nil, nil),
				pendingPod("1", "1Gi", true),
				failed,
				notReadyNode("failed"),
				scaleMachine("idle", map[string]string{"onp.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
				notReadyNode("idle"),
			)
			f.clock.Step(time.Minute)
			f.reconcilePod(t)
			if !wokenMachines(t, f.cl)["idle"] {
				t.Error("idle not woken although the only other member is Failed with its Node down")
			}
		})
	}
}
