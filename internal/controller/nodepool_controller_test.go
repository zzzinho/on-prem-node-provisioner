package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// poolMachine builds a Machine with the given name, labels and state for
// membership tests.
func poolMachine(name string, lbls map[string]string, state v1alpha1.MachineState) *v1alpha1.Machine {
	m := &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls},
		Spec: v1alpha1.MachineSpec{
			NodeName: name,
			Power:    v1alpha1.PowerSpec{Provider: "wol", WoL: &v1alpha1.WoLConfig{MacAddress: "aa:bb:cc:dd:ee:ff"}},
		},
	}
	m.Status.State = state
	return m
}

// gpuPool builds a NodePool selecting Machines labelled onp.zzzinho.github.io/pool=gpu.
func gpuPool() *v1alpha1.NodePool {
	return &v1alpha1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec: v1alpha1.NodePoolSpec{
			MachineSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{"onp.zzzinho.github.io/pool": "gpu"},
			},
		},
	}
}

func newPoolReconciler(t *testing.T, objs ...client.Object) (*NodePoolReconciler, client.Client) {
	t.Helper()
	scheme := newScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.NodePool{}).
		WithObjects(objs...).
		Build()
	return &NodePoolReconciler{
		Client:    cl,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(16),
		APIReader: cl,
	}, cl
}

func TestNodePoolReconcileAggregatesMembership(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	cpu := map[string]string{"onp.zzzinho.github.io/pool": "cpu"}

	tests := []struct {
		name      string
		machines  []client.Object
		wantTotal int32
		wantReady int32
	}{
		{
			name: "counts only matching machines",
			machines: []client.Object{
				poolMachine("g1", gpu, v1alpha1.MachineStateOff),
				poolMachine("g2", gpu, v1alpha1.MachineStateBooting),
				poolMachine("c1", cpu, v1alpha1.MachineStateReady),
				poolMachine("c2", cpu, v1alpha1.MachineStateReady),
			},
			wantTotal: 2,
			wantReady: 0,
		},
		{
			name: "ready count reflects only Ready matching machines",
			machines: []client.Object{
				poolMachine("g1", gpu, v1alpha1.MachineStateReady),
				poolMachine("g2", gpu, v1alpha1.MachineStateReady),
				poolMachine("g3", gpu, v1alpha1.MachineStateBooting),
				poolMachine("c1", cpu, v1alpha1.MachineStateReady),
			},
			wantTotal: 3,
			wantReady: 2,
		},
		{
			name: "no matching machines yields zeros",
			machines: []client.Object{
				poolMachine("c1", cpu, v1alpha1.MachineStateReady),
			},
			wantTotal: 0,
			wantReady: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			objs := append([]client.Object{gpuPool()}, tt.machines...)
			r, cl := newPoolReconciler(t, objs...)

			if _, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: client.ObjectKey{Name: "gpu"},
			}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			var got v1alpha1.NodePool
			if err := cl.Get(context.Background(), client.ObjectKey{Name: "gpu"}, &got); err != nil {
				t.Fatalf("get nodepool: %v", err)
			}
			if got.Status.TotalMachines != tt.wantTotal {
				t.Errorf("TotalMachines = %d, want %d", got.Status.TotalMachines, tt.wantTotal)
			}
			if got.Status.ReadyMachines != tt.wantReady {
				t.Errorf("ReadyMachines = %d, want %d", got.Status.ReadyMachines, tt.wantReady)
			}
		})
	}
}

func TestPoolsForMachineMatchesByLabel(t *testing.T) {
	t.Parallel()

	r, _ := newPoolReconciler(t, gpuPool())

	tests := []struct {
		name     string
		labels   map[string]string
		wantPool bool
	}{
		{name: "matching labels enqueue the pool", labels: map[string]string{"onp.zzzinho.github.io/pool": "gpu"}, wantPool: true},
		{name: "non-matching labels enqueue nothing", labels: map[string]string{"onp.zzzinho.github.io/pool": "cpu"}, wantPool: false},
		{name: "no labels enqueue nothing", labels: nil, wantPool: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reqs := r.poolsForMachine(context.Background(), poolMachine("m", tt.labels, v1alpha1.MachineStateOff))
			if got := len(reqs) == 1 && reqs[0].Name == "gpu"; got != tt.wantPool {
				t.Errorf("poolsForMachine matched gpu = %v, want %v (reqs=%v)", got, tt.wantPool, reqs)
			}
		})
	}
}

// lagNodePoolCache returns cl with Gets of the NodePool named like stale served
// from stale, as the informer cache serves an object until the watch delivers
// its latest write. Other reads and every write go to the API.
func lagNodePoolCache(cl client.Client, stale *v1alpha1.NodePool) client.Client {
	return interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if pool, ok := obj.(*v1alpha1.NodePool); ok && key.Name == stale.Name {
				stale.DeepCopyInto(pool)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// membershipEvents returns the Membership Events the reconciler recorded.
func membershipEvents(r *NodePoolReconciler) []string {
	var out []string
	for _, e := range drainEvents(r.Recorder.(*record.FakeRecorder)) {
		if strings.Contains(e, "Membership") {
			out = append(out, e)
		}
	}
	return out
}

// TestNodePoolMembershipWithLaggingCache: the pool's cached copy is behind the
// API server when its reconcile runs, as it was on a real cluster right after a
// Machine went Ready. The reconcile succeeds, the counts match the Machines,
// the cooldown stamps other controllers wrote stay, and Membership is reported
// once per change.
func TestNodePoolMembershipWithLaggingCache(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	stamp := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	get := func(t *testing.T, cl client.Client) *v1alpha1.NodePool {
		t.Helper()
		var pool v1alpha1.NodePool
		if err := cl.Get(context.Background(), client.ObjectKey{Name: "gpu"}, &pool); err != nil {
			t.Fatalf("get nodepool: %v", err)
		}
		return &pool
	}
	reconcileOnce := func(r *NodePoolReconciler) error {
		_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Name: "gpu"}})
		return err
	}

	t.Run("its own count write not cached yet", func(t *testing.T) {
		t.Parallel()
		pool := gpuPool()
		pool.Status = v1alpha1.NodePoolStatus{TotalMachines: 1, ReadyMachines: 0, LastScaleUpTime: &stamp}
		r, cl := newPoolReconciler(t, pool, poolMachine("g1", gpu, v1alpha1.MachineStateReady))
		stale := get(t, cl)

		// The Machine went Ready: the reconcile counts it and writes the pool.
		if err := reconcileOnce(r); err != nil {
			t.Fatalf("first Reconcile() error = %v", err)
		}
		// The Machine's next write (its wake-now removal) reconciles the pool
		// again before the watch has brought that write into the cache.
		r.Client = lagNodePoolCache(cl, stale)
		if err := reconcileOnce(r); err != nil {
			t.Errorf("Reconcile() on a lagging cache error = %v, want nil", err)
		}

		got := get(t, cl)
		if got.Status.TotalMachines != 1 || got.Status.ReadyMachines != 1 {
			t.Errorf("counts = %d total, %d ready, want 1, 1", got.Status.TotalMachines, got.Status.ReadyMachines)
		}
		if got.Status.LastScaleUpTime == nil || !got.Status.LastScaleUpTime.Equal(&stamp) {
			t.Errorf("lastScaleUpTime = %v, want %v kept", got.Status.LastScaleUpTime, stamp)
		}
		if events := membershipEvents(r); len(events) != 1 {
			t.Errorf("Membership events = %q, want one for the one change", events)
		}
	})

	t.Run("a cooldown stamp not cached yet", func(t *testing.T) {
		t.Parallel()
		pool := gpuPool()
		pool.Status = v1alpha1.NodePoolStatus{TotalMachines: 1, ReadyMachines: 1}
		r, cl := newPoolReconciler(t, pool, poolMachine("g1", gpu, v1alpha1.MachineStateDraining))
		stale := get(t, cl)

		// Scale-down stamps the pool's cooldown and starts the drain; the Machine
		// leaves Ready before the watch has brought the stamp into the cache.
		stamped := get(t, cl)
		orig := stamped.DeepCopy()
		stamped.Status.LastScaleDownTime = &stamp
		if err := cl.Status().Patch(context.Background(), stamped, client.MergeFrom(orig)); err != nil {
			t.Fatalf("stamp scale-down: %v", err)
		}
		r.Client = lagNodePoolCache(cl, stale)
		if err := reconcileOnce(r); err != nil {
			t.Errorf("Reconcile() on a lagging cache error = %v, want nil", err)
		}

		got := get(t, cl)
		if got.Status.TotalMachines != 1 || got.Status.ReadyMachines != 0 {
			t.Errorf("counts = %d total, %d ready, want 1, 0", got.Status.TotalMachines, got.Status.ReadyMachines)
		}
		if got.Status.LastScaleDownTime == nil || !got.Status.LastScaleDownTime.Equal(&stamp) {
			t.Errorf("lastScaleDownTime = %v, want %v kept", got.Status.LastScaleDownTime, stamp)
		}
		if events := membershipEvents(r); len(events) != 1 || !strings.Contains(events[0], "1 machines, 0 ready") {
			t.Errorf("Membership events = %q, want one reporting 1 machines, 0 ready", events)
		}
	})
}

// TestNodePoolInvalidSelectorReportsEvent: a malformed machineSelector is
// reported on the pool as an InvalidSelector Warning and the reconcile stops
// without an error — a requeue cannot fix the spec.
func TestNodePoolInvalidSelectorReportsEvent(t *testing.T) {
	pool := gpuPool()
	pool.Spec.MachineSelector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "onp.zzzinho.github.io/pool", Operator: "Foo", Values: []string{"gpu"},
	}}}
	r, _ := newPoolReconciler(t, pool)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "gpu"}}); err != nil {
		t.Fatalf("Reconcile() error = %v, want nil (an invalid spec does not requeue)", err)
	}
	select {
	case e := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(e, "InvalidSelector") {
			t.Errorf("event = %q, want InvalidSelector", e)
		}
	default:
		t.Error("no InvalidSelector event recorded")
	}
}
