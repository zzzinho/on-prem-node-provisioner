package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// scaleUpBase is the fixed wall-clock instant the fake clock starts at, so
// cooldown math in tests is deterministic and easy to read.
var scaleUpBase = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// scaleMachine builds a pool-member Machine with a CPU/memory capacity and state
// for scale-up tests. Labels place it in a pool; capacity drives the fit check
// and best-fit ordering.
func scaleMachine(name string, lbls map[string]string, cpu, mem string, state v1alpha1.MachineState) *v1alpha1.Machine {
	m := &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls},
		Spec: v1alpha1.MachineSpec{
			NodeName: name,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			},
			Power: v1alpha1.PowerSpec{
				Provider: "wol",
				WoL:      &v1alpha1.WoLConfig{MacAddress: "aa:bb:cc:dd:ee:ff"},
			},
		},
	}
	m.Status.State = state
	return m
}

// readyMachineSince builds a Ready pool member whose Ready condition turned True
// at since.
func readyMachineSince(name string, lbls map[string]string, since time.Time) *v1alpha1.Machine {
	m := scaleMachine(name, lbls, "4", "8Gi", v1alpha1.MachineStateReady)
	m.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: "Ready", LastTransitionTime: metav1.NewTime(since),
	}}
	return m
}

// boundPod builds a Running pod bound to node requesting cpu, as a DaemonSet pod
// stays bound to a node while it is off.
func boundPod(name, node, cpu string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{{
				Name:      "c",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// offNode builds the Node object a powered-off Machine leaves behind, adjusted by
// edit.
func offNode(name string, edit func(*corev1.Node)) *corev1.Node {
	n := notReadyNode(name)
	edit(n)
	return n
}

// pendingPod builds an unbound Pending Pod requesting cpu/mem. When unsched is
// true it carries the PodScheduled=False/Unschedulable condition that marks it a
// scale-up candidate.
func pendingPod(cpu, mem string, unsched bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(cpu),
						corev1.ResourceMemory: resource.MustParse(mem),
					},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	if unsched {
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodScheduled,
			Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable,
		}}
	}
	return pod
}

// podWithClaim builds a pending scale-up candidate that mounts the named claim.
func podWithClaim(claim string) *corev1.Pod {
	pod := pendingPod("1", "1Gi", true)
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}},
	}}
	return pod
}

func newScaleUpReconciler(t *testing.T, rec record.EventRecorder, objs ...client.Object) (*ScaleUpReconciler, client.Client) {
	t.Helper()
	cl := suFakeClient(t, objs...)
	// One fake client stands in for both the cache and the API server; a test
	// that needs them to disagree swaps APIReader for a second client.
	clk := clocktesting.NewFakePassiveClock(scaleUpBase)
	return &ScaleUpReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: rec, Clock: clk, APIReader: cl}, cl
}

// suFakeClient builds a fake client with the index and status subresource the
// scale-up path relies on.
func suFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha1.NodePool{}).
		// Mirror main.go's pod index so pods still bound to a node resolve.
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

// wokenMachines returns the names of Machines carrying the wake-now trigger.
func wokenMachines(t *testing.T, cl client.Client) map[string]bool {
	t.Helper()
	var list v1alpha1.MachineList
	if err := cl.List(context.Background(), &list); err != nil {
		t.Fatalf("list machines: %v", err)
	}
	woken := map[string]bool{}
	for i := range list.Items {
		if list.Items[i].Annotations[v1alpha1.AnnotationWakeNow] == v1alpha1.AnnotationWakeNowValue {
			woken[list.Items[i].Name] = true
		}
	}
	return woken
}

func TestScaleUpReconcileWakesBestFitMachine(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	cpuLbl := map[string]string{"onp.zzzinho.github.io/pool": "cpu"}

	tests := []struct {
		name      string
		pod       *corev1.Pod
		machines  []client.Object
		wantWoken []string // exact set of machines expected to carry wake-now
		wantEvent bool     // ScaleUp on the Machine and the Pod
	}{
		{
			name: "one off fitting machine is woken",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "smaller of two fitting machines is woken (best-fit)",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("big", gpu, "16", "64Gi", v1alpha1.MachineStateOff),
				scaleMachine("small", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"small"},
			wantEvent: true,
		},
		{
			name: "too-small machine is not woken; nothing fits",
			pod:  pendingPod("8", "1Gi", true),
			machines: []client.Object{
				scaleMachine("tiny", gpu, "2", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "in-flight booting fit machine blocks waking an idle off fit machine",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("booting", gpu, "4", "8Gi", v1alpha1.MachineStateBooting),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "off machine whose power-on failed does not block another fit machine",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				func() client.Object {
					m := scaleMachine("failing", gpu, "4", "8Gi", v1alpha1.MachineStateOff)
					m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
					m.Status.Conditions = []metav1.Condition{{
						Type: v1alpha1.ConditionPowerOnSucceeded, Status: metav1.ConditionFalse,
						Reason: "PowerOnFailed", LastTransitionTime: metav1.NewTime(scaleUpBase),
					}}
					return m
				}(),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"failing", "idle"}, // failing keeps its retry; idle serves the pod
			wantEvent: true,
		},
		{
			name: "failed machine an operator asked to wake blocks another fit machine, whatever its last power-on did",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				func() client.Object {
					m := scaleMachine("failed", gpu, "4", "8Gi", v1alpha1.MachineStateFailed)
					m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
					m.Status.Conditions = []metav1.Condition{{
						Type: v1alpha1.ConditionPowerOnSucceeded, Status: metav1.ConditionFalse,
						Reason: reasonPowerOnTimeout, LastTransitionTime: metav1.NewTime(scaleUpBase),
					}}
					return m
				}(),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"failed"},
			wantEvent: false,
		},
		{
			name: "machine that just reached Ready holds waking another fit machine",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				readyMachineSince("fresh", gpu, scaleUpBase.Add(-30*time.Second)),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "machine Ready for longer than the settle window does not hold",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				readyMachineSince("settled", gpu, scaleUpBase.Add(-10*time.Minute)),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"idle"},
			wantEvent: true,
		},
		{
			name: "machine matching two pools is held; a single-pool machine is woken instead",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				// Smaller, so best-fit would pick it were it not in two pools.
				scaleMachine("conflicted", map[string]string{"onp.zzzinho.github.io/pool": "gpu", "dup": "yes"}, "2", "4Gi", v1alpha1.MachineStateOff),
				scaleMachine("single", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				&v1alpha1.NodePool{
					ObjectMeta: metav1.ObjectMeta{Name: "dup"},
					Spec:       v1alpha1.NodePoolSpec{MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{"dup": "yes"}}},
				},
			},
			wantWoken: []string{"single"},
			wantEvent: true,
		},
		{
			name: "pod selecting kubernetes.io/os wakes a machine whose node carries it",
			pod: func() *corev1.Pod {
				p := pendingPod("1", "1Gi", true)
				p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "linux"}
				return p
			}(),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) { n.Labels = map[string]string{"kubernetes.io/os": "linux"} }),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "pod selecting its node by hostname wakes it even with no Node labels known",
			pod: func() *corev1.Pod {
				p := pendingPod("1", "1Gi", true)
				p.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "g1"}
				return p
			}(),
			machines:  []client.Object{scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff)},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "machine whose node an operator cordoned is not woken",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) { n.Spec.Unschedulable = true }),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "machine whose node ONP cordoned is woken (the wake lifts it)",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) {
					n.Spec.Unschedulable = true
					n.Annotations = map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}
				}),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "operator NoSchedule taint on the node blocks the wake; lifecycle taints do not",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("tainted", gpu, "2", "4Gi", v1alpha1.MachineStateOff),
				offNode("tainted", func(n *corev1.Node) {
					n.Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
				}),
				scaleMachine("down", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("down", func(n *corev1.Node) {
					n.Spec.Taints = []corev1.Taint{{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoSchedule}}
				}),
			},
			wantWoken: []string{"down"},
			wantEvent: true,
		},
		{
			name: "the taint Cilium keeps on a node whose agent is down does not block the wake",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) {
					n.Spec.Taints = []corev1.Taint{{Key: "node.cilium.io/agent-not-ready", Effect: corev1.TaintEffectNoSchedule}}
				}),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "pods still bound to the off node take their share of its capacity",
			pod:  pendingPod("3500m", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				boundPod("ds-1", "g1", "1"),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "a pod being deleted on the off node does not take capacity",
			pod:  pendingPod("3500m", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				func() client.Object {
					p := boundPod("leaving", "g1", "4")
					now := metav1.NewTime(scaleUpBase)
					p.DeletionTimestamp = &now
					p.Finalizers = []string{"keep"}
					return p
				}(),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "node's last reported allocatable caps the declared capacity",
			pod:  pendingPod("3500m", "1Gi", true),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) {
					n.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}
				}),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "a declared GPU is not capped by a node that last reported none",
			pod: func() *corev1.Pod {
				p := pendingPod("1", "1Gi", true)
				p.Spec.Containers[0].Resources.Requests["nvidia.com/gpu"] = resource.MustParse("1")
				return p
			}(),
			machines: []client.Object{
				func() client.Object {
					m := scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff)
					m.Spec.Capacity["nvidia.com/gpu"] = resource.MustParse("1")
					return m
				}(),
				offNode("g1", func(n *corev1.Node) {
					n.Status.Allocatable = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}
				}),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "a resource the Machine does not declare comes from the node",
			pod: func() *corev1.Pod {
				p := pendingPod("1", "1Gi", true)
				p.Spec.Containers[0].Resources.Requests[corev1.ResourceEphemeralStorage] = resource.MustParse("1Gi")
				return p
			}(),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				offNode("g1", func(n *corev1.Node) {
					n.Status.Allocatable = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("100Gi")}
				}),
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name: "pod whose volume lives on one node wakes that node, not a smaller one",
			pod:  podWithClaim("data"),
			machines: []client.Object{
				scaleMachine("small", gpu, "2", "4Gi", v1alpha1.MachineStateOff),
				scaleMachine("holder", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
					Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-local"},
				},
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-local"},
					Spec: corev1.PersistentVolumeSpec{NodeAffinity: &corev1.VolumeNodeAffinity{
						Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"holder"},
							}},
						}}},
					}},
				},
			},
			wantWoken: []string{"holder"},
			wantEvent: true,
		},
		{
			name: "pod whose claim is not bound yet wakes a machine: its volume is provisioned where it lands",
			pod:  podWithClaim("data"),
			machines: []client.Object{
				scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
				&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"}},
			},
			wantWoken: []string{"g1"},
			wantEvent: true,
		},
		{
			name:      "pod whose claim does not exist wakes nothing",
			pod:       podWithClaim("data"),
			machines:  []client.Object{scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff)},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "machine outside any pool selector is not considered",
			pod:  pendingPod("1", "1Gi", true),
			machines: []client.Object{
				scaleMachine("orphan", cpuLbl, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name:      "pending pod without unschedulable condition is a no-op",
			pod:       pendingPod("1", "1Gi", false),
			machines:  []client.Object{scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff)},
			wantWoken: nil,
			wantEvent: false,
		},
		{
			name: "already bound pod is a no-op",
			pod: func() *corev1.Pod {
				p := pendingPod("1", "1Gi", true)
				p.Spec.NodeName = "node-x"
				return p
			}(),
			machines:  []client.Object{scaleMachine("g1", gpu, "4", "8Gi", v1alpha1.MachineStateOff)},
			wantWoken: nil,
			wantEvent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := record.NewFakeRecorder(16)
			objs := append([]client.Object{gpuPool(), tt.pod}, tt.machines...)
			r, cl := newScaleUpReconciler(t, rec, objs...)

			if _, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: client.ObjectKey{Namespace: "default", Name: "p"},
			}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			woken := wokenMachines(t, cl)
			want := map[string]bool{}
			for _, n := range tt.wantWoken {
				want[n] = true
			}
			if len(woken) != len(want) {
				t.Fatalf("woken machines = %v, want %v", woken, want)
			}
			for n := range want {
				if !woken[n] {
					t.Errorf("machine %q not woken, want woken (woken=%v)", n, woken)
				}
			}

			if got := eventWith(drainEvents(rec), " "+reasonScaleUp+" "); got != tt.wantEvent {
				t.Errorf("ScaleUp event recorded = %v, want %v", got, tt.wantEvent)
			}
		})
	}
}

// gpuPoolWithGuards builds the gpu pool with optional maxNodes / cooldown.scaleUp
// guards and a status.lastScaleUpTime anchor. A nil arg leaves that guard unset.
func gpuPoolWithGuards(maxNodes *int32, cooldown *time.Duration, lastScaleUp *time.Time) *v1alpha1.NodePool {
	pool := gpuPool()
	pool.Spec.MaxNodes = maxNodes
	if cooldown != nil {
		pool.Spec.Cooldown.ScaleUp = &metav1.Duration{Duration: *cooldown}
	}
	if lastScaleUp != nil {
		t := metav1.NewTime(*lastScaleUp)
		pool.Status.LastScaleUpTime = &t
	}
	return pool
}

func int32Ptr(v int32) *int32               { return &v }
func durPtr(d time.Duration) *time.Duration { return &d }
func timePtr(t time.Time) *time.Time        { return &t }

// TestScaleUpGuards covers the M3.3 per-pool guards: maxNodes caps powered-on
// nodes and cooldown.scaleUp rate-limits successive wakes within a pool.
func TestScaleUpGuards(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}

	tests := []struct {
		name             string
		pool             *v1alpha1.NodePool
		machines         []client.Object
		wantWoken        []string
		wantRequeue      time.Duration // 0 means do not assert an exact value
		wantBlockedEvent bool          // ScaleUpBlocked Warning on the Pod
	}{
		{
			name: "maxNodes at cap: off member not woken",
			pool: gpuPoolWithGuards(int32Ptr(1), nil, nil),
			machines: []client.Object{
				scaleMachine("ready", gpu, "4", "8Gi", v1alpha1.MachineStateReady),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken:        nil,
			wantBlockedEvent: true,
		},
		{
			name: "maxNodes: a Failed member whose node is up takes a slot",
			pool: gpuPoolWithGuards(int32Ptr(1), nil, nil),
			machines: []client.Object{
				scaleMachine("failed", gpu, "4", "8Gi", v1alpha1.MachineStateFailed),
				readyNode("failed"),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken:        nil,
			wantBlockedEvent: true,
		},
		{
			name: "maxNodes: a Failed member whose node is down takes no slot",
			pool: gpuPoolWithGuards(int32Ptr(1), nil, nil),
			machines: []client.Object{
				scaleMachine("failed", gpu, "4", "8Gi", v1alpha1.MachineStateFailed),
				notReadyNode("failed"),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"idle"},
		},
		{
			name: "maxNodes: a Failed member an operator asked to wake takes a slot with its node down",
			pool: gpuPoolWithGuards(int32Ptr(1), nil, nil),
			machines: []client.Object{
				func() client.Object {
					m := scaleMachine("too-small", gpu, "500m", "8Gi", v1alpha1.MachineStateFailed)
					m.Annotations = map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}
					return m
				}(),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken:        []string{"too-small"},
			wantBlockedEvent: true,
		},
		{
			name: "maxNodes under cap: off member woken",
			pool: gpuPoolWithGuards(int32Ptr(2), nil, nil),
			machines: []client.Object{
				scaleMachine("ready", gpu, "4", "8Gi", v1alpha1.MachineStateReady),
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"idle"},
		},
		{
			name: "cooldown about to lift: off member not woken, requeue at expiry",
			pool: gpuPoolWithGuards(nil, durPtr(5*time.Minute), timePtr(scaleUpBase.Add(-4*time.Minute-20*time.Second))),
			machines: []client.Object{
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken:   nil,
			wantRequeue: 40 * time.Second,
		},
		{
			name: "long cooldown: requeue sooner, a Machine of another pool may come free",
			pool: gpuPoolWithGuards(nil, durPtr(5*time.Minute), timePtr(scaleUpBase.Add(-1*time.Minute))),
			machines: []client.Object{
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken:   nil,
			wantRequeue: noFitRequeue,
		},
		{
			name: "cooldown elapsed: off member woken",
			pool: gpuPoolWithGuards(nil, durPtr(5*time.Minute), timePtr(scaleUpBase.Add(-6*time.Minute))),
			machines: []client.Object{
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"idle"},
		},
		{
			name: "nil maxNodes and nil cooldown: unchanged M3.2 wake",
			pool: gpuPoolWithGuards(nil, nil, nil),
			machines: []client.Object{
				scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
			},
			wantWoken: []string{"idle"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := record.NewFakeRecorder(16)
			objs := append([]client.Object{tt.pool, pendingPod("1", "1Gi", true)}, tt.machines...)
			r, cl := newScaleUpReconciler(t, rec, objs...)

			res, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: client.ObjectKey{Namespace: "default", Name: "p"},
			})
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			woken := wokenMachines(t, cl)
			want := map[string]bool{}
			for _, n := range tt.wantWoken {
				want[n] = true
			}
			if len(woken) != len(want) {
				t.Fatalf("woken machines = %v, want %v", woken, want)
			}
			for n := range want {
				if !woken[n] {
					t.Errorf("machine %q not woken, want woken (woken=%v)", n, woken)
				}
			}

			if tt.wantRequeue != 0 && res.RequeueAfter != tt.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tt.wantRequeue)
			}

			if got := blockedEventRecorded(rec); got != tt.wantBlockedEvent {
				t.Errorf("ScaleUpBlocked event = %v, want %v", got, tt.wantBlockedEvent)
			}
		})
	}
}

// blockedEventRecorded reports whether a ScaleUpBlocked Warning was emitted.
func blockedEventRecorded(rec *record.FakeRecorder) bool {
	for {
		select {
		case e := <-rec.Events:
			if strings.Contains(e, reasonScaleUpBlocked) {
				return true
			}
		default:
			return false
		}
	}
}

// TestScaleUpStampsCooldownOnWake verifies a successful wake stamps the winning
// pool's status.lastScaleUpTime to the clock's now, anchoring future cooldowns.
func TestScaleUpStampsCooldownOnWake(t *testing.T) {
	t.Parallel()

	gpu := map[string]string{"onp.zzzinho.github.io/pool": "gpu"}
	rec := record.NewFakeRecorder(16)
	pool := gpuPoolWithGuards(nil, durPtr(5*time.Minute), nil) // cooldown set, never scaled up yet
	r, cl := newScaleUpReconciler(t, rec,
		pool,
		pendingPod("1", "1Gi", true),
		scaleMachine("idle", gpu, "4", "8Gi", v1alpha1.MachineStateOff),
	)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "p"},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if woken := wokenMachines(t, cl); !woken["idle"] {
		t.Fatalf("machine %q not woken, want woken (woken=%v)", "idle", woken)
	}

	var got v1alpha1.NodePool
	if err := cl.Get(context.Background(), client.ObjectKey{Name: "gpu"}, &got); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if got.Status.LastScaleUpTime == nil {
		t.Fatalf("LastScaleUpTime not stamped, want %v", scaleUpBase)
	}
	if !got.Status.LastScaleUpTime.Time.Equal(scaleUpBase) {
		t.Errorf("LastScaleUpTime = %v, want %v", got.Status.LastScaleUpTime.Time, scaleUpBase)
	}
}
