package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
	"github.com/zzzinho/on-prem-node-provisioner/internal/scheduler"
)

// retentionPool is a NodePool selecting the "node-a" Machine (labelled
// onp.zzzinho.github.io/pool=edge) with the given nodeRetention; "" leaves the field unset.
func retentionPool(name string, retention v1alpha1.NodeRetentionPolicy) *v1alpha1.NodePool {
	return &v1alpha1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.NodePoolSpec{
			MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{"onp.zzzinho.github.io/pool": "edge"}},
			NodeRetention:   retention,
		},
	}
}

// offMachine is the "node-a" Machine, Off for the given Ready-condition reason
// (reasonPoweredOff when ONP powered it off, reasonNodeLost when it was lost).
func offMachine(reason string, annotations map[string]string) *v1alpha1.Machine {
	m := machine(v1alpha1.MachineStateOff, annotations)
	m.Labels = map[string]string{"onp.zzzinho.github.io/pool": "edge"}
	setCondition(m, v1alpha1.ConditionReady, metav1.ConditionFalse, reason, "test")
	if reason == reasonPoweredOff {
		// After the fixtures' Node timestamps, which are zero unless a test sets them.
		now := metav1.Now()
		m.Status.PowerOffTime = &now
	}
	return m
}

// poweredOffNode is the Node a Machine ONP powered off leaves behind: NotReady,
// cordoned by ONP, carrying the lifecycle taints, kubelet/NFD labels, a template
// taint and an allocatable.
func poweredOffNode() *corev1.Node {
	n := notReadyNode("node-a")
	n.UID = "uid-old"
	n.Labels = map[string]string{"kubernetes.io/os": "linux", "nvidia.com/gpu.product": "RTX-3050"}
	n.Annotations = map[string]string{v1alpha1.AnnotationCordonedByONP: "true"}
	n.Spec.Unschedulable = true
	n.Spec.Taints = []corev1.Taint{
		{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoExecute},
		{Key: "onp.zzzinho.github.io/on-demand", Value: "true", Effect: corev1.TaintEffectPreferNoSchedule},
	}
	n.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("12"),
		corev1.ResourceMemory: resource.MustParse("15Gi"),
	}
	return n
}

// daemonSetPod is a DaemonSet pod bound to node-a requesting cpu.
func daemonSetPod(name, cpu string) *corev1.Pod {
	p := boundPod(name, "node-a", cpu)
	p.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "ds", APIVersion: "apps/v1", UID: "ds"}}
	return p
}

func (f *reconcilerFixture) nodeExists(t *testing.T) bool {
	t.Helper()
	err := f.cl.Get(context.Background(), types.NamespacedName{Name: "node-a"}, &corev1.Node{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	return true
}

// TestReconcileOffDeletesNodeAfterONPPowerOff: under nodeRetention: Delete the
// Node of a Machine ONP powered off is deleted, after a snapshot of it is saved
// — labels, allocatable, DaemonSet requests, and only the taints that outlive a
// reboot — and an Event says so.
func TestReconcileOffDeletesNodeAfterONPPowerOff(t *testing.T) {
	t.Parallel()

	f := newFixture(t,
		offMachine(reasonPoweredOff, nil),
		retentionPool("edge", v1alpha1.NodeRetentionDelete),
		poweredOffNode(),
		daemonSetPod("ds-a", "250m"),
		boundPod("left-behind", "node-a", "1"), // not a DaemonSet pod: not in the snapshot
	)

	f.reconcile(t)

	if f.nodeExists(t) {
		t.Fatal("Node still exists, want it deleted")
	}
	snap := f.getMachine(t).Status.LastNode
	if snap == nil {
		t.Fatal("status.lastNode = nil, want the snapshot saved before the delete")
	}
	if snap.Labels["nvidia.com/gpu.product"] != "RTX-3050" {
		t.Errorf("snapshot labels = %v, want the Node's labels", snap.Labels)
	}
	if len(snap.Taints) != 1 || snap.Taints[0].Key != "onp.zzzinho.github.io/on-demand" {
		t.Errorf("snapshot taints = %v, want only onp.zzzinho.github.io/on-demand (lifecycle taints dropped)", snap.Taints)
	}
	if got := snap.Allocatable[corev1.ResourceCPU]; got.Cmp(resource.MustParse("12")) != 0 {
		t.Errorf("snapshot allocatable cpu = %s, want 12", got.String())
	}
	if got := snap.DaemonSetRequests[corev1.ResourceCPU]; got.Cmp(resource.MustParse("250m")) != 0 {
		t.Errorf("snapshot DaemonSet cpu = %s, want 250m", got.String())
	}
	if m := f.getMachine(t); m.Status.State != v1alpha1.MachineStateOff {
		t.Errorf("state = %q, want Off", m.Status.State)
	}
	if !hasEvent(f.events(t), reasonNodeDeleted) {
		t.Errorf("no %s Event", reasonNodeDeleted)
	}
}

// TestReconcileOffKeepsNodeUnlessDeletable: every case that must keep the Node.
func TestReconcileOffKeepsNodeUnlessDeletable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		objs    func() []client.Object
		wantEvt string // a Warning reason the keep must be reported with, or ""
	}{
		{
			name: "default (unset) retention keeps the Node",
			objs: func() []client.Object {
				return []client.Object{offMachine(reasonPoweredOff, nil), retentionPool("edge", ""), poweredOffNode()}
			},
		},
		{
			name: "Retain keeps the Node",
			objs: func() []client.Object {
				return []client.Object{offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionRetain), poweredOffNode()}
			},
		},
		{
			name: "Off after node loss keeps the Node: the host may still be running",
			objs: func() []client.Object {
				return []client.Object{offMachine(reasonNodeLost, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode()}
			},
		},
		{
			name: "Machine matching no pool keeps the Node",
			objs: func() []client.Object {
				m := offMachine(reasonPoweredOff, nil)
				m.Labels = nil
				return []client.Object{m, retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode()}
			},
		},
		{
			name: "Machine matching two pools keeps the Node",
			objs: func() []client.Object {
				return []client.Object{
					offMachine(reasonPoweredOff, nil),
					retentionPool("edge", v1alpha1.NodeRetentionDelete),
					retentionPool("edge-2", v1alpha1.NodeRetentionDelete),
					poweredOffNode(),
				}
			},
		},
		{
			name: "operator cordon keeps the Node",
			objs: func() []client.Object {
				n := poweredOffNode()
				delete(n.Annotations, v1alpha1.AnnotationCordonedByONP)
				return []client.Object{offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), n}
			},
			wantEvt: reasonNodeRetained,
		},
		{
			name: "do-not-disrupt Node keeps the Node",
			objs: func() []client.Object {
				n := poweredOffNode()
				n.Annotations[v1alpha1.AnnotationDoNotDisrupt] = v1alpha1.AnnotationDoNotDisruptValue
				return []client.Object{offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), n}
			},
			wantEvt: reasonNodeRetained,
		},
		{
			name: "always-on Node keeps the Node",
			objs: func() []client.Object {
				n := poweredOffNode()
				n.Labels[v1alpha1.LabelAlwaysOn] = v1alpha1.LabelAlwaysOnValue
				return []client.Object{offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), n}
			},
			wantEvt: reasonNodeRetained,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, tt.objs()...)

			f.reconcile(t)

			if !f.nodeExists(t) {
				t.Fatal("Node deleted, want it kept")
			}
			if f.getMachine(t).Status.LastNode != nil {
				t.Error("status.lastNode set, want no snapshot when the Node is kept")
			}
			events := f.events(t)
			if tt.wantEvt != "" && !hasEvent(events, tt.wantEvt) {
				t.Errorf("events = %v, want a %s Event", events, tt.wantEvt)
			}
			if tt.wantEvt == "" && hasEvent(events, reasonNodeRetained) {
				t.Errorf("events = %v, want no %s Event when deletion does not apply", events, reasonNodeRetained)
			}
		})
	}
}

// TestReconcileFailedKeepsNode: a Failed Machine is left to the operator; its
// Node is never deleted.
func TestReconcileFailedKeepsNode(t *testing.T) {
	t.Parallel()

	m := offMachine(reasonPoweredOff, nil)
	m.Status.State = v1alpha1.MachineStateFailed
	f := newFixture(t, m, retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode())

	f.reconcile(t)

	if !f.nodeExists(t) {
		t.Fatal("Node of a Failed Machine deleted, want it kept")
	}
}

// TestReconcileOffKeepsReadyNode: a Node that is Ready again — someone powered
// the host on — is adopted, never deleted.
func TestReconcileOffKeepsReadyNode(t *testing.T) {
	t.Parallel()

	f := newFixture(t, offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), readyNode("node-a"))

	f.reconcile(t)

	if !f.nodeExists(t) {
		t.Fatal("Ready Node deleted, want it adopted")
	}
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
		t.Errorf("state = %q, want Ready (adopted)", got)
	}
}

// TestReconcileOffDeletePinsObservedNode: the delete carries the UID and
// resourceVersion of the Node that was judged, so a Node that changed — or was
// registered afresh under the same name — in between is not deleted.
func TestReconcileOffDeletePinsObservedNode(t *testing.T) {
	t.Parallel()

	f := newFixture(t, offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode())
	want := f.getNode(t, "node-a")
	var got *metav1.Preconditions
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := &client.DeleteOptions{}
			o.ApplyOptions(opts)
			got = o.Preconditions
			return c.Delete(ctx, obj, opts...)
		},
	})

	f.reconcile(t)

	if got == nil || got.UID == nil || got.ResourceVersion == nil {
		t.Fatalf("delete preconditions = %+v, want UID and resourceVersion", got)
	}
	if *got.UID != want.UID || *got.ResourceVersion != want.ResourceVersion {
		t.Errorf("preconditions = {UID %s, RV %s}, want {UID %s, RV %s}", *got.UID, *got.ResourceVersion, want.UID, want.ResourceVersion)
	}
}

// TestReconcileOffSnapshotFailureKeepsNode: if the snapshot cannot be saved the
// Node is not deleted — the fit would have nothing to stand in for it.
func TestReconcileOffSnapshotFailureKeepsNode(t *testing.T) {
	t.Parallel()

	f := newFixture(t, offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode())
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return errors.New("status patch refused")
		},
	})

	_, err := f.r.Reconcile(context.Background(), reconcileRequest())
	if err == nil {
		t.Fatal("Reconcile() error = nil, want the snapshot failure returned")
	}
	if !f.nodeExists(t) {
		t.Fatal("Node deleted although its snapshot was not saved")
	}
}

// TestReconcileOffDeletesBeforePowerOn: with a wake pending, the Node is deleted
// before the power-on is issued — never after the board may be up.
func TestReconcileOffDeletesBeforePowerOn(t *testing.T) {
	t.Parallel()

	f := newFixture(t,
		offMachine(reasonPoweredOff, map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}),
		retentionPool("edge", v1alpha1.NodeRetentionDelete),
		poweredOffNode(),
	)
	powerOnsAtDelete := -1
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			powerOnsAtDelete = f.provider.powerOnCalls
			return c.Delete(ctx, obj, opts...)
		},
	})

	f.reconcile(t)

	if powerOnsAtDelete != 0 {
		t.Fatalf("PowerOn calls when the Node was deleted = %d, want 0 (delete first)", powerOnsAtDelete)
	}
	if f.provider.powerOnCalls != 1 {
		t.Errorf("PowerOn calls = %d, want 1 after the delete", f.provider.powerOnCalls)
	}
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateBooting {
		t.Errorf("state = %q, want Booting", got)
	}
}

// TestReconcileOffDeleteFailureStillWakes: a failed delete is reported and the
// Node kept — the Retain behavior — without holding back a pending wake.
func TestReconcileOffDeleteFailureStillWakes(t *testing.T) {
	t.Parallel()

	f := newFixture(t,
		offMachine(reasonPoweredOff, map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}),
		retentionPool("edge", v1alpha1.NodeRetentionDelete),
		poweredOffNode(),
	)
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return apierrors.NewForbidden(corev1.Resource("nodes"), "node-a", errors.New("no delete verb"))
		},
	})

	f.reconcile(t)

	if !f.nodeExists(t) {
		t.Fatal("Node gone, want it kept after a failed delete")
	}
	if f.provider.powerOnCalls != 1 {
		t.Errorf("PowerOn calls = %d, want the wake to go ahead", f.provider.powerOnCalls)
	}
	if !hasEvent(f.events(t), reasonNodeDeleteFailed) {
		t.Errorf("no %s Event", reasonNodeDeleteFailed)
	}
}

// TestReconcileBootingWaitsForRegisteredNode: with the Node deleted, a Booting
// Machine waits; once the kubelet registers a fresh Ready Node it goes Ready.
func TestReconcileBootingWaitsForRegisteredNode(t *testing.T) {
	t.Parallel()

	m := machine(v1alpha1.MachineStateBooting, nil)
	start := metav1.Now()
	m.Status.BootStartTime = &start
	f := newFixture(t, m)

	f.reconcile(t)
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateBooting {
		t.Fatalf("state with no Node = %q, want Booting", got)
	}

	if err := f.cl.Create(context.Background(), readyNode("node-a")); err != nil {
		t.Fatalf("register node: %v", err)
	}
	f.reconcile(t)
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
		t.Errorf("state after the Node registered = %q, want Ready", got)
	}
}

func reconcileRequest() reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: "node-a"}}
}

// TestStandInNodeFit: with the Node deleted, the snapshot stands in for it — its
// labels satisfy a selector, its allocatable caps native resources, its
// DaemonSet requests are subtracted — and the pool template / Machine labels
// still win over it.
func TestStandInNodeFit(t *testing.T) {
	t.Parallel()

	m := scaleMachine("node-a", map[string]string{"onp.zzzinho.github.io/pool": "edge"}, "8", "16Gi", v1alpha1.MachineStateOff)
	m.Spec.Labels = map[string]string{"zone": "rack-1"}
	m.Status.LastNode = &v1alpha1.NodeSnapshot{
		Labels: map[string]string{"kubernetes.io/os": "linux", "nvidia.com/gpu.product": "RTX-3050", "zone": "stale"},
		Allocatable: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("6"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
		},
		DaemonSetRequests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
	}
	pool := retentionPool("edge", v1alpha1.NodeRetentionDelete)

	podSelecting := func(cpu string, sel map[string]string) *corev1.Pod {
		p := pendingPod(cpu, "1Gi", true)
		p.Spec.NodeSelector = sel
		return p
	}
	tests := []struct {
		name string
		pod  *corev1.Pod
		fits bool
	}{
		{"snapshot label matches", podSelecting("1", map[string]string{"nvidia.com/gpu.product": "RTX-3050"}), true},
		{"label the snapshot lacks", podSelecting("1", map[string]string{"nvidia.com/gpu.product": "A100"}), false},
		{"Machine label wins over the snapshot", podSelecting("1", map[string]string{"zone": "rack-1"}), true},
		{"room is the smaller allocatable less DaemonSet requests", podSelecting("5", nil), true},
		{"over that room", podSelecting("5.5", nil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			real, bound := standInNode(m, corev1.ResourceList{})
			node := nodeForMachine(m, pool, real, bound)
			if got := scheduler.Fit(tt.pod, node).Fits; got != tt.fits {
				t.Errorf("fits = %v, want %v (node labels %v, allocatable %v)", got, tt.fits, node.Labels, node.Status.Allocatable)
			}
		})
	}
}

// TestStandInNodeDoesNotCountDaemonSetsTwice: until pod garbage collection
// removes the deleted Node's DaemonSet pods, they are both still bound and in the
// snapshot; the fit subtracts them once.
func TestStandInNodeDoesNotCountDaemonSetsTwice(t *testing.T) {
	t.Parallel()

	m := scaleMachine("node-a", nil, "8", "16Gi", v1alpha1.MachineStateOff)
	m.Status.LastNode = &v1alpha1.NodeSnapshot{DaemonSetRequests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}

	_, bound := standInNode(m, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")})

	if got := bound[corev1.ResourceCPU]; got.Cmp(resource.MustParse("1")) != 0 {
		t.Errorf("bound cpu = %s, want 1 (not 2)", got.String())
	}
}

// TestScaleUpWakesMachineWithDeletedNodeBySnapshot: end to end through the
// scale-up reconciler, a pod selecting a GPU label is matched to an Off Machine
// whose Node was deleted, by the label its snapshot kept.
func TestScaleUpWakesMachineWithDeletedNodeBySnapshot(t *testing.T) {
	t.Parallel()

	lbls := map[string]string{"onp.zzzinho.github.io/pool": "edge"}
	m := scaleMachine("node-a", lbls, "8", "16Gi", v1alpha1.MachineStateOff)
	m.Status.LastNode = &v1alpha1.NodeSnapshot{Labels: map[string]string{"nvidia.com/gpu.product": "RTX-3050"}}
	pod := pendingPod("1", "1Gi", true)
	pod.Spec.NodeSelector = map[string]string{"nvidia.com/gpu.product": "RTX-3050"}

	r, cl := newScaleUpReconciler(t, record.NewFakeRecorder(16), m, retentionPool("edge", v1alpha1.NodeRetentionDelete), pod)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "p"}}); err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	if !wokenMachines(t, cl)["node-a"] {
		t.Error("node-a not woken, want it matched by its snapshot labels")
	}
}

// offAt is when the fixtures' Machine was confirmed Off, a fixed instant before
// the fake clock's now so node timestamps can be placed around it.
func offAtFixture(f *reconcilerFixture) time.Time {
	return f.clock.Now().Add(-10 * time.Minute)
}

// withPowerOffTime stamps the Machine's power-off confirmation time.
func withPowerOffTime(m *v1alpha1.Machine, at time.Time) *v1alpha1.Machine {
	t := metav1.NewTime(at)
	m.Status.PowerOffTime = &t
	return m
}

// heartbeatAt sets the Node's Ready condition heartbeat.
func heartbeatAt(n *corev1.Node, at time.Time) *corev1.Node {
	for i := range n.Status.Conditions {
		n.Status.Conditions[i].LastHeartbeatTime = metav1.NewTime(at)
	}
	return n
}

// TestReconcileOffKeepsNodeAKubeletWroteAfterPowerOff: a kubelet seen alive after
// ONP confirmed the power-off — a Node registered afresh, or an old Node with a
// later heartbeat — means the host was switched on by hand. Its Node is not
// deleted (a running kubelet would not register it again) and is adopted once
// Ready; no NodeRetained, as no operator signal is involved.
func TestReconcileOffKeepsNodeAKubeletWroteAfterPowerOff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		node func(off time.Time) *corev1.Node
	}{
		{
			name: "Node registered after the power-off, not Ready yet",
			node: func(off time.Time) *corev1.Node {
				n := notReadyNode("node-a")
				n.CreationTimestamp = metav1.NewTime(off.Add(5 * time.Minute))
				return n
			},
		},
		{
			name: "old Node whose kubelet heartbeat is after the power-off",
			node: func(off time.Time) *corev1.Node {
				n := poweredOffNode()
				n.CreationTimestamp = metav1.NewTime(off.Add(-24 * time.Hour))
				return heartbeatAt(n, off.Add(3*time.Minute))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, retentionPool("edge", v1alpha1.NodeRetentionDelete))
			off := offAtFixture(f)
			mustCreate(t, f, withPowerOffTime(offMachine(reasonPoweredOff, nil), off), tt.node(off))

			f.reconcile(t)

			if !f.nodeExists(t) {
				t.Fatal("Node deleted although a kubelet wrote it after the power-off")
			}
			if hasEvent(f.events(t), reasonNodeRetained) {
				t.Errorf("want no %s for a host switched on by hand", reasonNodeRetained)
			}

			// The kubelet reports Ready: the running host is adopted.
			n := f.getNode(t, "node-a")
			n.Status.Conditions = readyNode("node-a").Status.Conditions
			if err := f.cl.Status().Update(context.Background(), n); err != nil {
				t.Fatalf("mark node Ready: %v", err)
			}
			f.reconcile(t)
			if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
				t.Errorf("state = %q, want Ready (adopted)", got)
			}
		})
	}
}

// TestReconcileOffDeletesNodeOnRealShutdownTimeline: the normal power-off is not
// held back. The timeline is the 2026-12-05 cluster's: the kubelet's last
// heartbeat came well before the Node went NotReady (Unknown after the node
// monitor grace), and ONP confirmed Off on observing that.
func TestReconcileOffDeletesNodeOnRealShutdownTimeline(t *testing.T) {
	t.Parallel()

	f := newFixture(t, retentionPool("edge", v1alpha1.NodeRetentionDelete))
	off := offAtFixture(f) // 15:01:36 — Off confirmed
	shutdownStart := off.Add(-49 * time.Second)
	n := poweredOffNode()
	n.CreationTimestamp = metav1.NewTime(off.Add(-17 * time.Minute)) // registered at the previous boot
	n = heartbeatAt(n, shutdownStart.Add(3*time.Second))             // last kubelet status, before it stopped
	m := withPowerOffTime(offMachine(reasonPoweredOff, nil), off)
	mustCreate(t, f, m, n)

	f.reconcile(t)

	if f.nodeExists(t) {
		t.Fatal("Node kept, want the normal power-off to delete it")
	}
}

// TestReconcileOffKeepsNodeWithoutPowerOffTime: a Machine that reads as powered off
// without a powerOffTime, its status edited by hand, has no anchor to judge the kubelet
// by, so its Node is kept until the next ONP power-off stamps one.
func TestReconcileOffKeepsNodeWithoutPowerOffTime(t *testing.T) {
	t.Parallel()

	m := offMachine(reasonPoweredOff, nil)
	m.Status.PowerOffTime = nil
	f := newFixture(t, m, retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode())

	f.reconcile(t)

	if !f.nodeExists(t) {
		t.Fatal("Node deleted without a powerOffTime anchor")
	}
}

func mustCreate(t *testing.T, f *reconcilerFixture, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		if err := f.cl.Create(context.Background(), o); err != nil {
			t.Fatalf("create %s: %v", o.GetName(), err)
		}
		if m, ok := o.(*v1alpha1.Machine); ok {
			// Create drops status under the status subresource; write it back.
			if err := f.cl.Status().Update(context.Background(), m); err != nil {
				t.Fatalf("set status of %s: %v", m.Name, err)
			}
		}
	}
}

// TestPowerOffTimeStampedOnOffClearedOnReady: the Off transition of ONP's own
// power-off records powerOffTime; the next Ready clears it.
func TestPowerOffTimeStampedOnOffClearedOnReady(t *testing.T) {
	t.Parallel()

	m := machine(v1alpha1.MachineStateShuttingDown, nil)
	m.Labels = map[string]string{"onp.zzzinho.github.io/pool": "edge"}
	f := newFixture(t, retentionPool("edge", v1alpha1.NodeRetentionRetain))
	start := metav1.NewTime(f.clock.Now().Add(-time.Minute))
	m.Status.ShutdownStartTime = &start
	down := notReadyNode("node-a")
	down.Status.Conditions[0].LastTransitionTime = metav1.NewTime(f.clock.Now())
	mustCreate(t, f, m, down)

	f.reconcile(t)
	got := f.getMachine(t)
	if got.Status.State != v1alpha1.MachineStateOff || got.Status.PowerOffTime == nil {
		t.Fatalf("state %q powerOffTime %v, want Off with powerOffTime set", got.Status.State, got.Status.PowerOffTime)
	}
	if d := f.clock.Now().Sub(got.Status.PowerOffTime.Time); d < 0 || d >= time.Second {
		t.Errorf("powerOffTime = %v, want the controller clock %v", got.Status.PowerOffTime.Time, f.clock.Now())
	}

	// Powered on again: adopted to Ready, the anchor is dropped.
	n := f.getNode(t, "node-a")
	n.Status.Conditions = readyNode("node-a").Status.Conditions
	if err := f.cl.Status().Update(context.Background(), n); err != nil {
		t.Fatalf("mark node Ready: %v", err)
	}
	f.reconcile(t)
	if got := f.getMachine(t); got.Status.State != v1alpha1.MachineStateReady || got.Status.PowerOffTime != nil {
		t.Errorf("state %q powerOffTime %v, want Ready with powerOffTime cleared", got.Status.State, got.Status.PowerOffTime)
	}
}

// conflictOnce fails the first Node delete with a Conflict, as the API server does
// when the node controller updated the Node after ONP read it; later deletes go
// through.
func conflictOnce(f *reconcilerFixture) {
	conflicted := false
	f.r.Client = interceptor.NewClient(f.cl.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Node); ok && !conflicted {
				conflicted = true
				return apierrors.NewConflict(corev1.Resource("nodes"), obj.GetName(), errors.New("the object has been modified"))
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
}

// TestReconcileOffRetriesDeleteAfterConflict: a delete that loses the race with
// the node controller is not a failure. No NodeDeleteFailed, a short requeue
// rather than waiting on another Node event, and the retry deletes the Node.
func TestReconcileOffRetriesDeleteAfterConflict(t *testing.T) {
	t.Parallel()

	f := newFixture(t, offMachine(reasonPoweredOff, nil), retentionPool("edge", v1alpha1.NodeRetentionDelete), poweredOffNode())
	conflictOnce(f)

	res := f.reconcile(t)

	if !f.nodeExists(t) {
		t.Fatal("Node gone after a conflicting delete")
	}
	if hasEvent(f.events(t), reasonNodeDeleteFailed) {
		t.Errorf("want no %s for a Conflict", reasonNodeDeleteFailed)
	}
	if res.RequeueAfter != nodeReleaseRetryInterval {
		t.Errorf("RequeueAfter = %v, want %v so the delete is retried", res.RequeueAfter, nodeReleaseRetryInterval)
	}

	f.reconcile(t)

	if f.nodeExists(t) {
		t.Fatal("Node kept, want the retry to delete it")
	}
	if !hasEvent(f.events(t), reasonNodeDeleted) {
		t.Errorf("no %s Event after the retry", reasonNodeDeleted)
	}
}

// TestReconcileOffConflictStillWakes: a Conflict on the delete does not hold back
// a wake requested in the same reconcile.
func TestReconcileOffConflictStillWakes(t *testing.T) {
	t.Parallel()

	f := newFixture(t,
		offMachine(reasonPoweredOff, map[string]string{v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue}),
		retentionPool("edge", v1alpha1.NodeRetentionDelete),
		poweredOffNode(),
	)
	conflictOnce(f)

	f.reconcile(t)

	if f.provider.powerOnCalls != 1 {
		t.Errorf("PowerOn calls = %d, want the wake to go ahead", f.provider.powerOnCalls)
	}
	if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateBooting {
		t.Errorf("state = %q, want Booting", got)
	}
	if hasEvent(f.events(t), reasonNodeDeleteFailed) {
		t.Errorf("want no %s for a Conflict", reasonNodeDeleteFailed)
	}
}
