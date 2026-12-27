package controller

import (
	"context"
	"strings"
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

// newFailedBoot returns a pool capped at one node whose member "slow" was woken
// at scaleUpBase and failed with BootTimeout ten minutes later, its Node still
// NotReady, and a pending pod that the Off member "idle" would fit.
func newFailedBoot(t *testing.T) *capFixture {
	t.Helper()
	f := newCapFixture(t,
		gpuPoolWithGuards(int32Ptr(1), nil, nil),
		pendingPod("1", "1Gi", true),
		wakingMachine("slow"),
		notReadyNode("slow"),
		scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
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
	drainEvents(f.podRec)
	return f
}

// blockedMessages returns the messages of the ScaleUpBlocked Events recorded on
// the pod since the last call.
func (f *capFixture) blockedMessages() []string {
	var out []string
	for _, e := range drainEvents(f.podRec) {
		if strings.Contains(e, reasonScaleUpBlocked) {
			out = append(out, e)
		}
	}
	return out
}

// TestBootTimeoutHoldsSlotForBootTimeout follows a wake whose Node is not Ready
// within the boot timeout, in a pool capped at one node. ONP re-sent the power-on
// until the end, so the host may only be slow; the Failed Machine keeps its slot
// for one boot timeout, and a Node that comes up in that window stays the pool's
// only one. A Node still down when the window ends frees the slot for another
// Machine.
func TestBootTimeoutHoldsSlotForBootTimeout(t *testing.T) {
	t.Parallel()

	t.Run("node that comes up late inside the window stays the only one", func(t *testing.T) {
		t.Parallel()
		f := newFailedBoot(t)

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
		f := newFailedBoot(t)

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
			failed := scaleMachine("failed", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateFailed)
			failed.Status.Conditions = []metav1.Condition{{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: reason, LastTransitionTime: metav1.NewTime(scaleUpBase),
			}}
			f := newCapFixture(t,
				gpuPoolWithGuards(int32Ptr(1), nil, nil),
				pendingPod("1", "1Gi", true),
				failed,
				notReadyNode("failed"),
				scaleMachine("idle", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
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

// TestScaleUpBlockedNamesFailedWakeHold: a pod held back by a pool at its
// maxNodes cap is told which Failed Machine holds the slot and when the slot
// frees, and the message gives the answer the cap count gives.
func TestScaleUpBlockedNamesFailedWakeHold(t *testing.T) {
	t.Parallel()

	// slow failed ten minutes after its wake and holds its slot one boot timeout.
	frees := scaleUpBase.Add(20 * time.Minute).Format(time.RFC3339)

	t.Run("names the Machine and when its slot frees", func(t *testing.T) {
		t.Parallel()
		f := newFailedBoot(t)

		f.reconcilePod(t)
		msgs := f.blockedMessages()
		if len(msgs) != 1 || !strings.Contains(msgs[0], `"slow"`) || !strings.Contains(msgs[0], frees) {
			t.Errorf("ScaleUpBlocked = %q, want one naming Machine \"slow\" and %s", msgs, frees)
		}
	})

	t.Run("same message on each re-check inside the window", func(t *testing.T) {
		t.Parallel()
		f := newFailedBoot(t)

		f.reconcilePod(t)
		f.clock.Step(time.Minute)
		f.reconcilePod(t)
		// A repeat of the same message is held back until eventRepeatInterval has
		// passed; a message that changed on each re-check would go out each time.
		if msgs := f.blockedMessages(); len(msgs) != 1 {
			t.Errorf("ScaleUpBlocked a minute apart = %q, want one: the re-check repeats the message", msgs)
		}
	})

	t.Run("a hold that has run out is not named", func(t *testing.T) {
		t.Parallel()
		f := newFailedBoot(t)

		// The window ends, then the node comes up late: slow now takes the slot as
		// a running node, with no hold left to free.
		f.clock.Step(10 * time.Minute)
		f.setNodeReady(t, "slow")
		f.reconcilePod(t)
		msgs := f.blockedMessages()
		if len(msgs) != 1 {
			t.Fatalf("ScaleUpBlocked = %q, want one: slow's running node fills the cap", msgs)
		}
		if strings.Contains(msgs[0], frees) {
			t.Errorf("ScaleUpBlocked = %q, names a hold that ran out at %s", msgs[0], frees)
		}
	})
}
