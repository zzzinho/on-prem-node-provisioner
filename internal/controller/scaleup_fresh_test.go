package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// suAPIClient builds a second fake client to stand in for the API server when a
// test needs it to disagree with the cache.
func suAPIClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha1.NodePool{}).
		WithIndex(&corev1.Pod{}, IndexPodNodeName, func(o client.Object) []string {
			pod, ok := o.(*corev1.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		WithObjects(objs...).
		Build()
}

// TestScaleUpGuardsUseFreshState: a wake another pod's reconcile has just made is
// in the API server but not yet in the cache. The pool guards are evaluated again
// on fresh state before waking, so neither maxNodes nor cooldown.scaleUp is
// passed by the stale cache.
func TestScaleUpGuardsUseFreshState(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.io/pool": "gpu"}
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
			r.APIReader = suAPIClient(t, append([]client.Object{tc.apiPool, pod.DeepCopy()}, tc.apiMachines...)...)

			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "p"}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if woken := wokenMachines(t, cl); woken["g2"] {
				t.Fatalf("g2 woken from a stale cache (woken=%v)", woken)
			}
			if res.RequeueAfter == 0 {
				t.Error("RequeueAfter = 0, want a re-check once the guard lifts")
			}
		})
	}
}

// TestScaleUpWakesWhenFreshStateAgrees: the fresh re-check does not hold a wake
// the API server's state allows.
func TestScaleUpWakesWhenFreshStateAgrees(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.io/pool": "gpu"}
	g2 := scaleMachine("g2", gpu, "4", "8Gi", v1alpha1.MachineStateOff)
	pool := gpuPoolWithGuards(int32Ptr(1), durPtr(10*time.Minute), nil)
	pod := pendingPod("2", "2Gi", true)
	r, cl := newScaleUpReconciler(t, record.NewFakeRecorder(16), pool, g2, pod)
	r.APIReader = suAPIClient(t, pool.DeepCopy(), g2.DeepCopy(), pod.DeepCopy())

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "p"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !wokenMachines(t, cl)["g2"] {
		t.Fatal("g2 not woken although fresh state allows it")
	}
}
