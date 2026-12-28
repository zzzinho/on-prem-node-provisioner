package controller

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// TestScaleUpGuardsUseFreshState: a wake another pod's reconcile has just made is
// in the API server but not yet in the cache. The pool guards are evaluated again
// on fresh state before waking, so neither maxNodes nor cooldown.scaleUp is
// passed by the stale cache.
func TestScaleUpGuardsUseFreshState(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	// g1 is too small for the pod; only g2 fits it.
	g1 := scaleMachine("g1", gpu, "1", "1Gi", v1alpha1.MachineStateOff)
	g2 := scaleMachine("g2", gpu, "4", "8Gi", v1alpha1.MachineStateOff)
	g1Woken := g1.DeepCopy()
	g1Woken.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
	pod := pendingPod("2", "2Gi", true)

	tests := []struct {
		name        string
		cachePool   *v1alpha1.NodePool
		apiPool     *v1alpha1.NodePool
		apiMachines []client.Object
	}{
		{
			name:        "maxNodes filled by a wake the cache has not seen",
			cachePool:   gpuPoolWithGuards(int32Ptr(1), nil, nil),
			apiPool:     gpuPoolWithGuards(int32Ptr(1), nil, nil),
			apiMachines: []client.Object{g1Woken.DeepCopy(), g2.DeepCopy()},
		},
		{
			name:        "cooldown started by a wake the cache has not seen",
			cachePool:   gpuPoolWithGuards(nil, durPtr(10*time.Minute), nil),
			apiPool:     gpuPoolWithGuards(nil, durPtr(10*time.Minute), timePtr(scaleUpBase)),
			apiMachines: []client.Object{g1Woken.DeepCopy(), g2.DeepCopy()},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, cl := newScaleUpReconciler(t, record.NewFakeRecorder(16), tc.cachePool, g1.DeepCopy(), g2.DeepCopy(), pod.DeepCopy())
			r.APIReader = suFakeClient(t, append([]client.Object{tc.apiPool, pod.DeepCopy()}, tc.apiMachines...)...)

			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "p"}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if woken := wokenMachines(t, cl); woken["g2"] {
				t.Fatalf("g2 woken from a stale cache (woken=%v)", woken)
			}
			if res.RequeueAfter == 0 || res.RequeueAfter > noFitRequeue {
				t.Errorf("RequeueAfter = %s, want a re-check within %s: another pool may have a Machine to wake", res.RequeueAfter, noFitRequeue)
			}
		})
	}
}

// TestScaleUpWakesWhenFreshStateAgrees: the fresh re-check does not hold a wake
// the API server's state allows.
func TestScaleUpWakesWhenFreshStateAgrees(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	g2 := scaleMachine("g2", gpu, "4", "8Gi", v1alpha1.MachineStateOff)
	pool := gpuPoolWithGuards(int32Ptr(1), durPtr(10*time.Minute), nil)
	pod := pendingPod("2", "2Gi", true)
	r, cl := newScaleUpReconciler(t, record.NewFakeRecorder(16), pool, g2, pod)
	r.APIReader = suFakeClient(t, pool.DeepCopy(), g2.DeepCopy(), pod.DeepCopy())

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "p"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !wokenMachines(t, cl)["g2"] {
		t.Fatal("g2 not woken although fresh state allows it")
	}
}
