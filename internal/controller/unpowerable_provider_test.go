package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/metrics"
	"github.com/zzzinho/on-prem-node-provisioner/internal/power"
)

// powerOffOnlyProvider is registered but reports it cannot power on, as a
// hard-cut-only provider would. Its PowerOn would accept the call, so only the
// Capabilities guard keeps a Machine on it from going Booting.
type powerOffOnlyProvider struct{ name string }

func (p powerOffOnlyProvider) Name() string { return p.name }
func (powerOffOnlyProvider) Capabilities() power.Capabilities {
	return power.Capabilities{CanPowerOff: true}
}
func (powerOffOnlyProvider) PowerOn(context.Context, *v1alpha1.Machine) error  { return nil }
func (powerOffOnlyProvider) PowerOff(context.Context, *v1alpha1.Machine) error { return nil }
func (powerOffOnlyProvider) PowerStatus(context.Context, *v1alpha1.Machine) (power.State, error) {
	return power.StateUnknown, power.ErrUnsupported
}

// newUnpowerableFixture is newCapFixture whose registry also holds providers
// that cannot power on. The tests name their Machines' providers so that no
// two tests share one, which keeps each test's onp_power_on_total series its own.
func newUnpowerableFixture(t *testing.T, cannotPowerOn []string, objs ...client.Object) *capFixture {
	t.Helper()
	f := newCapFixture(t, objs...)
	for _, name := range cannotPowerOn {
		if err := f.machines.Registry.Register(powerOffOnlyProvider{name: name}); err != nil {
			t.Fatalf("register provider %q: %v", name, err)
		}
	}
	return f
}

// unpowerableWake is an Off gpu-pool Machine asked to wake whose provider cannot
// power it on.
func unpowerableWake(name, provider string) *v1alpha1.Machine {
	m := wakingMachine(name)
	m.Spec.Power.Provider = provider
	return m
}

func powerOnErrors(provider string) float64 {
	return testutil.ToFloat64(metrics.PowerOnTotal.WithLabelValues(provider, metrics.ResultError))
}

// TestUnpowerableWakeFailsAfterRetryTimeout: a wake on a Machine whose provider
// is not registered, or cannot power on, is a failed power-on like any other.
// It is recorded on the Machine at once and retried on the 15s cadence while it
// holds its wake-now; past the power-on retry timeout the Machine is Failed and
// its wake-now removed, so it does not sit Off and waking forever.
func TestUnpowerableWakeFailsAfterRetryTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider string
		// cannotPowerOn lists the providers registered without CanPowerOn.
		cannotPowerOn []string
		cause         string
	}{
		{"provider not registered", "ipmi", nil, `no power provider registered for "ipmi"`},
		{"provider cannot power on", "pdu", []string{"pdu"}, `provider "pdu" cannot power on`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newUnpowerableFixture(t, tt.cannotPowerOn,
				gpuPoolWithGuards(nil, nil, nil),
				unpowerableWake("m", tt.provider),
				notReadyNode("m"),
			)
			errorsBefore := powerOnErrors(tt.provider)

			res, err := f.machines.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "m"}})
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			m := f.machine(t, "m")
			if m.Status.State != v1alpha1.MachineStateOff || !wakeRequested(m) {
				t.Fatalf("first attempt: state=%q wake-now=%v, want Off with wake-now kept (retried)", m.Status.State, wakeRequested(m))
			}
			if c := condition(m, v1alpha1.ConditionPowerOnSucceeded); c == nil || c.Status != metav1.ConditionFalse ||
				c.Reason != "PowerOnFailed" || c.Message != tt.cause {
				t.Errorf("PowerOnSucceeded = %+v, want False/PowerOnFailed with message %q", c, tt.cause)
			}
			if events := drainEvents(f.machineRec); !eventWith(events, corev1.EventTypeWarning, "PowerOnFailed", tt.cause) {
				t.Errorf("machine events = %q, want a Warning PowerOnFailed naming %q", events, tt.cause)
			}
			if res.RequeueAfter != 15*time.Second {
				t.Errorf("RequeueAfter = %v, want the 15s power-on retry", res.RequeueAfter)
			}
			if got := powerOnErrors(tt.provider) - errorsBefore; got != 1 {
				t.Errorf("onp_power_on_total{provider=%q,result=\"error\"} rose by %v, want 1", tt.provider, got)
			}

			f.clock.Step(29 * time.Minute)
			f.reconcileMachine(t, "m")
			if m := f.machine(t, "m"); m.Status.State != v1alpha1.MachineStateOff || !wakeRequested(m) {
				t.Fatalf("inside the retry timeout: state=%q wake-now=%v, want Off with wake-now kept", m.Status.State, wakeRequested(m))
			}

			f.clock.Step(time.Minute)
			f.reconcileMachine(t, "m")
			m = f.machine(t, "m")
			if m.Status.State != v1alpha1.MachineStateFailed || wakeRequested(m) {
				t.Fatalf("after the retry timeout: state=%q wake-now=%v, want Failed without wake-now", m.Status.State, wakeRequested(m))
			}
			if ready := condition(m, v1alpha1.ConditionReady); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "PowerOnTimeout" {
				t.Errorf("Ready = %+v, want False/PowerOnTimeout", ready)
			}
			if events := drainEvents(f.machineRec); !eventWith(events, corev1.EventTypeWarning, "PowerOnTimeout", tt.cause) {
				t.Errorf("machine events = %q, want a Warning PowerOnTimeout naming %q", events, tt.cause)
			}
		})
	}
}

// TestUnpowerableWakeDoesNotHoldBackOtherMachines: a pod the unpowerable Machine
// fits is not left waiting on it. Its failed power-on means its wake is not in
// flight, so scale-up wakes another fitting Machine, in the same pool or another.
func TestUnpowerableWakeDoesNotHoldBackOtherMachines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		healthyPool string
	}{
		{"same pool", "gpu"},
		{"other pool", "cpu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cpu := &v1alpha1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "cpu"},
				Spec: v1alpha1.NodePoolSpec{
					MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{"onp.zzzinho.github.io/pool": "cpu"}},
				},
			}
			f := newUnpowerableFixture(t, nil,
				gpuPoolWithGuards(nil, nil, nil),
				cpu,
				pendingPod("1", "1Gi", true),
				unpowerableWake("stuck", "redfish"),
				notReadyNode("stuck"),
				scaleMachine("healthy", map[string]string{"onp.zzzinho.github.io/pool": tt.healthyPool}, "4", "8Gi", v1alpha1.MachineStateOff),
				notReadyNode("healthy"),
			)

			f.reconcileMachine(t, "stuck")
			f.reconcilePod(t)
			if woken := wokenMachines(t, f.cl); !woken["healthy"] {
				t.Errorf("woken = %v, want healthy woken for the pod", woken)
			}
		})
	}
}

// TestUnpowerableWakeHoldsMaxNodesSlotUntilRetryTimeout: in a pool capped at one
// node the unpowerable wake holds the slot, named in the pod's ScaleUpBlocked,
// like any wake whose power-on keeps failing. The retry timeout fails it and,
// once the failed wake's boot-timeout hold lapses, the slot goes to the healthy
// Machine. The two are never woken together.
func TestUnpowerableWakeHoldsMaxNodesSlotUntilRetryTimeout(t *testing.T) {
	t.Parallel()

	f := newUnpowerableFixture(t, nil,
		gpuPoolWithGuards(int32Ptr(1), nil, nil),
		pendingPod("1", "1Gi", true),
		unpowerableWake("stuck", "ilo"),
		notReadyNode("stuck"),
		scaleMachine("healthy", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateOff),
		notReadyNode("healthy"),
	)

	f.reconcileMachine(t, "stuck")
	f.reconcilePod(t)
	if woken := wokenMachines(t, f.cl); woken["healthy"] {
		t.Fatal("healthy woken while stuck holds the only slot")
	}
	if events := drainEvents(f.podRec); !eventWith(events, reasonScaleUpBlocked, "Machine(s) stuck") {
		t.Errorf("pod events = %q, want a %s naming Machine \"stuck\" as the slot holder", events, reasonScaleUpBlocked)
	}

	f.clock.Step(30 * time.Minute)
	f.reconcileMachine(t, "stuck")
	if m := f.machine(t, "stuck"); m.Status.State != v1alpha1.MachineStateFailed || wakeRequested(m) {
		t.Fatalf("after the retry timeout: state=%q wake-now=%v, want Failed without wake-now", m.Status.State, wakeRequested(m))
	}
	f.reconcilePod(t)
	if woken := wokenMachines(t, f.cl); woken["healthy"] {
		t.Fatal("healthy woken inside the failed wake's boot-timeout hold")
	}

	f.clock.Step(10 * time.Minute)
	f.reconcilePod(t)
	if woken := wokenMachines(t, f.cl); !woken["healthy"] {
		t.Errorf("woken = %v, want healthy once the slot is free", woken)
	}
}

// TestBootingResendToUnpowerableProviderCountsAsError: a Booting Machine whose
// provider can no longer power on (a controller rolled back to a build without
// it) counts each power-on re-send as an error, so the failure shows on
// onp_power_on_total instead of passing in silence until the boot timeout.
func TestBootingResendToUnpowerableProviderCountsAsError(t *testing.T) {
	t.Parallel()

	m := scaleMachine("m", map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, "4", "8Gi", v1alpha1.MachineStateBooting)
	m.Spec.Power.Provider = "amt"
	start := metav1.NewTime(scaleUpBase.Add(-time.Minute))
	m.Status.BootStartTime = &start
	f := newUnpowerableFixture(t, nil, gpuPoolWithGuards(nil, nil, nil), m, notReadyNode("m"))
	errorsBefore := powerOnErrors("amt")

	f.reconcileMachine(t, "m")
	if got := f.machine(t, "m").Status.State; got != v1alpha1.MachineStateBooting {
		t.Fatalf("state = %q, want Booting (the boot timeout is the backstop)", got)
	}
	if got := powerOnErrors("amt") - errorsBefore; got != 1 {
		t.Errorf("onp_power_on_total{provider=\"amt\",result=\"error\"} rose by %v, want 1", got)
	}
}
