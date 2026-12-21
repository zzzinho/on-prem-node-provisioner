package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// scaleDownBase is the fixed instant the fake clock starts at, so consolidateAfter
// math in tests reads deterministically.
var scaleDownBase = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// sdLabels places a Machine in the test pool.
var sdLabels = map[string]string{"pool": "edge"}

// sdMachine builds a pool-member Machine in the given state. emptySince, when
// non-nil, seeds status.emptySince to model a node already mid-timer.
func sdMachine(name string, state v1alpha1.MachineState, emptySince *time.Time) *v1alpha1.Machine {
	m := &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: sdLabels},
		Spec: v1alpha1.MachineSpec{
			NodeName: name,
			Power:    v1alpha1.PowerSpec{Provider: "wol", WoL: &v1alpha1.WoLConfig{MacAddress: "aa:bb:cc:dd:ee:ff"}},
		},
	}
	m.Status.State = state
	if emptySince != nil {
		t := metav1.NewTime(*emptySince)
		m.Status.EmptySince = &t
	}
	return m
}

// whenEmptyPool builds a pool selecting sdLabels with the WhenEmpty policy. A nil
// after leaves consolidateAfter unset (scale-down disabled).
func whenEmptyPool(name string, after *time.Duration) *v1alpha1.NodePool {
	p := &v1alpha1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.NodePoolSpec{
			MachineSelector: metav1.LabelSelector{MatchLabels: sdLabels},
			Disruption:      v1alpha1.DisruptionSpec{ConsolidationPolicy: v1alpha1.ConsolidationPolicyWhenEmpty},
		},
	}
	if after != nil {
		p.Spec.Disruption.ConsolidateAfter = &metav1.Duration{Duration: *after}
	}
	return p
}

// sdPod builds a Running pod scheduled on node. kind, when set to "DaemonSet",
// makes it owner-excluded; "mirror" marks it a static pod. "" is a plain
// evictable workload pod.
func sdPod(name, node, kind string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	switch kind {
	case "DaemonSet":
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ds", UID: "u"}}
	case "mirror":
		p.Annotations = map[string]string{mirrorPodAnnotation: "node/x"}
	}
	return p
}

func newScaleDownReconciler(t *testing.T, rec record.EventRecorder, clk *clocktesting.FakePassiveClock, objs ...client.Object) (*ScaleDownReconciler, client.Client) {
	t.Helper()
	cl := sdFakeClient(t, objs...)
	// One fake client stands in for both the cache and the API server; a test
	// that needs them to disagree swaps APIReader for a second client.
	return &ScaleDownReconciler{Client: cl, Scheme: cl.Scheme(), Recorder: rec, Clock: clk, APIReader: cl}, cl
}

// sdFakeClient builds a fake client with the indexes and status subresources the
// scale-down path relies on.
//
// A Ready Machine runs on a Ready Node, so every Machine whose Node the test does
// not supply gets a Ready one: scale-down leaves a Machine on a NotReady (or
// missing) Node to the node-loss path. A test about the Node supplies its own.
func sdFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	objs = withReadyNodes(objs)
	return fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithStatusSubresource(&v1alpha1.Machine{}, &v1alpha1.NodePool{}).
		WithIndex(&corev1.Pod{}, IndexPodNodeName, func(o client.Object) []string {
			pod, ok := o.(*corev1.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		WithIndex(&v1alpha1.Machine{}, IndexMachineNodeName, func(o client.Object) []string {
			m, ok := o.(*v1alpha1.Machine)
			if !ok || m.Spec.NodeName == "" {
				return nil
			}
			return []string{m.Spec.NodeName}
		}).
		WithObjects(objs...).
		Build()
}

// withReadyNodes appends a Ready Node for every Machine in objs whose Node is not
// among them.
func withReadyNodes(objs []client.Object) []client.Object {
	nodes := map[string]bool{}
	for _, o := range objs {
		if n, ok := o.(*corev1.Node); ok {
			nodes[n.Name] = true
		}
	}
	out := append([]client.Object(nil), objs...)
	for _, o := range objs {
		m, ok := o.(*v1alpha1.Machine)
		if !ok || m.Spec.NodeName == "" || nodes[m.Spec.NodeName] {
			continue
		}
		nodes[m.Spec.NodeName] = true
		out = append(out, readyNode(m.Spec.NodeName))
	}
	return out
}

// reconcileSD reconciles the named Machine once.
func reconcileSD(t *testing.T, r *ScaleDownReconciler, name string) reconcile.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		t.Fatalf("reconcile %q: %v", name, err)
	}
	return res
}

// getSDMachine re-reads a Machine from the client.
func getSDMachine(t *testing.T, cl client.Client, name string) *v1alpha1.Machine {
	t.Helper()
	var m v1alpha1.Machine
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &m); err != nil {
		t.Fatalf("get machine %q: %v", name, err)
	}
	return &m
}

func drainNowSet(m *v1alpha1.Machine) bool {
	return m.Annotations[v1alpha1.AnnotationDrainNow] == v1alpha1.AnnotationDrainNowValue
}

// assertEvent fails unless an event whose message contains reason was recorded.
func assertEvent(t *testing.T, rec *record.FakeRecorder, reason string) {
	t.Helper()
	for {
		select {
		case e := <-rec.Events:
			if strings.Contains(e, reason) {
				return
			}
		default:
			t.Fatalf("no event containing %q recorded", reason)
		}
	}
}

// TestScaleDownStampsEmptySinceOnFirstEmptyObservation: a Ready, empty Machine in
// a WhenEmpty pool gets its timer anchored and is requeued for the full window —
// not drained yet.
func TestScaleDownStampsEmptySinceOnFirstEmptyObservation(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if res.RequeueAfter != after {
		t.Fatalf("RequeueAfter = %s, want %s", res.RequeueAfter, after)
	}
	got := getSDMachine(t, cl, "node-a")
	if got.Status.EmptySince == nil {
		t.Fatal("emptySince not stamped")
	}
	if !got.Status.EmptySince.Time.Equal(scaleDownBase) {
		t.Fatalf("emptySince = %s, want %s", got.Status.EmptySince.Time, scaleDownBase)
	}
	if drainNowSet(got) {
		t.Fatal("drain-now set on first empty observation; should only fire after consolidateAfter")
	}
}

// TestScaleDownWaitsWhileWindowOpen: anchored but not yet elapsed -> requeue for
// the remaining time, still no drain.
func TestScaleDownWaitsWhileWindowOpen(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(2 * time.Minute)) // 3m remaining
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if want := 3 * time.Minute; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}
	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now set before consolidateAfter elapsed")
	}
}

// TestScaleDownTriggersDrainAfterWindow: empty for the whole window -> drain-now
// is set and a ScaleDown event is emitted.
func TestScaleDownTriggersDrainAfterWindow(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after)) // exactly elapsed
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if res.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %s, want 0 after trigger", res.RequeueAfter)
	}
	if !drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now not set after consolidateAfter elapsed")
	}
	assertEvent(t, rec, reasonScaleDown)
}

// TestScaleDownClearsTimerWhenNodeNotEmpty: a workload pod on the node resets the
// timer — emptySince is cleared and no drain fires.
func TestScaleDownClearsTimerWhenNodeNotEmpty(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	pod := sdPod("app", "node-a", "")
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(10 * time.Minute)) // past window
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool, pod)

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if got.Status.EmptySince != nil {
		t.Fatalf("emptySince = %v, want nil (node not empty)", got.Status.EmptySince)
	}
	if drainNowSet(got) {
		t.Fatal("drain-now set while node carries workload")
	}
}

// TestScaleDownTreatsDaemonSetAndMirrorPodsAsEmpty: only unevictable pods on the
// node still counts as empty, so the timer starts.
func TestScaleDownTreatsDaemonSetAndMirrorPodsAsEmpty(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	ds := sdPod("kube-proxy", "node-a", "DaemonSet")
	mirror := sdPod("static", "node-a", "mirror")
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool, ds, mirror)

	reconcileSD(t, r, "node-a")

	if getSDMachine(t, cl, "node-a").Status.EmptySince == nil {
		t.Fatal("emptySince not stamped; DaemonSet/mirror pods should not count as workload")
	}
}

// TestScaleDownDisabledWithoutConsolidateAfter: WhenEmpty policy but no
// consolidateAfter -> scale-down is off, a stale timer is cleared, nothing drains.
func TestScaleDownDisabledWithoutConsolidateAfter(t *testing.T) {
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", nil) // consolidateAfter unset
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Hour))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if got.Status.EmptySince != nil {
		t.Fatalf("emptySince = %v, want nil (scale-down disabled)", got.Status.EmptySince)
	}
	if drainNowSet(got) {
		t.Fatal("drain-now set with no consolidateAfter; scale-down must stay disabled")
	}
}

// TestScaleDownHoldsOnPoolConflict: a Machine matching more than one NodePool has
// ambiguous disruption policy, so automatic scale-down is held (no drain), a stale
// empty timer is cleared, and a PoolConflict warning is emitted — even when the
// node has been empty long past every pool's window.
func TestScaleDownHoldsOnPoolConflict(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase.Add(-time.Hour) // long past the window
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool1 := whenEmptyPool("edge", &after)
	pool2 := whenEmptyPool("edge-overlap", &after) // also selects sdLabels -> conflict
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, m, pool1, pool2)

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if drainNowSet(got) {
		t.Fatal("drain-now set under pool conflict; automatic scale-down must be held")
	}
	if got.Status.EmptySince != nil {
		t.Fatalf("emptySince = %v, want cleared on conflict", got.Status.EmptySince)
	}
	assertEvent(t, rec, reasonPoolConflict)
}

// TestScaleDownIgnoresNonReadyMachine: a non-Ready Machine is not a candidate; a
// stale timer is cleared and nothing drains.
func TestScaleDownIgnoresNonReadyMachine(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateBooting, &empty)
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(time.Hour))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if got.Status.EmptySince != nil {
		t.Fatalf("emptySince = %v, want nil (machine not Ready)", got.Status.EmptySince)
	}
	if drainNowSet(got) {
		t.Fatal("drain-now set on a non-Ready machine")
	}
}

// TestScaleDownNoOpWhenDrainAlreadyRequested: an existing drain-now (operator or a
// prior reconcile) means the node is on its way down — do not re-stamp or re-fire.
func TestScaleDownNoOpWhenDrainAlreadyRequested(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	m.Annotations = map[string]string{v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue}
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if res.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %s, want 0 (no-op)", res.RequeueAfter)
	}
	if getSDMachine(t, cl, "node-a").Status.EmptySince != nil {
		t.Fatal("emptySince stamped while a drain was already requested")
	}
}

// TestScaleDownNoPoolDisabled: a Machine matching no pool has scale-down off.
func TestScaleDownNoPoolDisabled(t *testing.T) {
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	m.Labels = map[string]string{"pool": "other"} // matches no pool
	after := 5 * time.Minute
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	reconcileSD(t, r, "node-a")

	if getSDMachine(t, cl, "node-a").Status.EmptySince != nil {
		t.Fatal("emptySince stamped for a machine in no pool")
	}
}

// TestScaleDownRefusesBelowMinNodes: a single empty member in a pool with
// minNodes=1 is the floor — draining it would breach the floor, so it is held.
func TestScaleDownRefusesBelowMinNodes(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if res.RequeueAfter != scaleDownBlockedRequeue {
		t.Fatalf("RequeueAfter = %s, want %s (blocked by minNodes)", res.RequeueAfter, scaleDownBlockedRequeue)
	}
	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now set despite minNodes floor")
	}
	assertEvent(t, rec, reasonScaleDownBlocked)
}

// TestScaleDownAllowedAboveMinNodes: with a second member keeping the pool above
// its floor, the empty node drains.
// TestScaleDownFloorIgnoresBootingMember: a Booting member does not keep the
// minNodes floor — its boot may never finish — so the floor's last Ready node is
// not drained on its promise.
func TestScaleDownFloorIgnoresBootingMember(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	a := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	b := sdMachine("node-b", v1alpha1.MachineStateBooting, nil)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, a, b, pool)

	reconcileSD(t, r, "node-a")

	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("last Ready node drained while the other member is only Booting")
	}
	assertEvent(t, rec, reasonScaleDownBlocked)
}

func TestScaleDownAllowedAboveMinNodes(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	keep := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, keep, pool)

	reconcileSD(t, r, "node-a")

	if !drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now not set; pool was above its minNodes floor")
	}
}

// TestScaleDownDefersAtMaxConcurrent: a member already Draining occupies the
// single concurrency slot, so a second empty node defers rather than draining too.
func TestScaleDownDefersAtMaxConcurrent(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	draining := sdMachine("node-b", v1alpha1.MachineStateDraining, nil)
	pool := whenEmptyPool("edge", &after)
	one := int32(1)
	pool.Spec.Disruption.MaxConcurrent = &one
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	rec := record.NewFakeRecorder(8)
	r, cl := newScaleDownReconciler(t, rec, clk, m, draining, pool)

	res := reconcileSD(t, r, "node-a")

	if res.RequeueAfter != scaleDownBlockedRequeue {
		t.Fatalf("RequeueAfter = %s, want %s (maxConcurrent reached)", res.RequeueAfter, scaleDownBlockedRequeue)
	}
	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now set despite maxConcurrent cap")
	}
	assertEvent(t, rec, reasonScaleDownBlocked)
}

// TestScaleDownDefersDuringCooldown: a recent scale-down keeps the pool in its
// cooldown.scaleDown window; the next empty node waits exactly until it lifts.
func TestScaleDownDefersDuringCooldown(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.Cooldown.ScaleDown = &metav1.Duration{Duration: 10 * time.Minute}
	last := metav1.NewTime(scaleDownBase.Add(after))
	pool.Status.LastScaleDownTime = &last
	// 4m past the last scale-down: 6m of the 10m cooldown remains.
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after).Add(4 * time.Minute))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	res := reconcileSD(t, r, "node-a")

	if want := 6 * time.Minute; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %s, want %s (scale-down cooldown)", res.RequeueAfter, want)
	}
	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now set during scale-down cooldown")
	}
}

// TestScaleDownStampsCooldownOnTrigger: the first scale-down (no prior cooldown)
// fires and records LastScaleDownTime so the next one is rate-limited.
func TestScaleDownStampsCooldownOnTrigger(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.Cooldown.ScaleDown = &metav1.Duration{Duration: 10 * time.Minute}
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pool)

	reconcileSD(t, r, "node-a")

	if !drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("drain-now not set; no prior cooldown should block the first scale-down")
	}
	var got v1alpha1.NodePool
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "edge"}, &got); err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if got.Status.LastScaleDownTime == nil {
		t.Fatal("LastScaleDownTime not stamped on scale-down trigger")
	}
}

// TestScaleDownSkipsDoNotDisruptNode: a Node marked do-not-disrupt is exempt from
// automatic scale-down — its empty timer never starts.
func TestScaleDownSkipsDoNotDisruptNode(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-a",
		Annotations: map[string]string{v1alpha1.AnnotationDoNotDisrupt: v1alpha1.AnnotationDoNotDisruptValue},
	}}
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, node, pool)

	reconcileSD(t, r, "node-a")

	if getSDMachine(t, cl, "node-a").Status.EmptySince != nil {
		t.Fatal("emptySince stamped for a do-not-disrupt node; scale-down must skip it")
	}
}

// TestScaleDownSkipsAlwaysOnNode: an always-on Node is never auto-targeted, even
// past consolidateAfter — no drain-now, and the stale timer is cleared — so
// scale-down does not keep re-requesting a drain startDraining would refuse.
func TestScaleDownSkipsAlwaysOnNode(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-a",
		Labels: map[string]string{v1alpha1.LabelAlwaysOn: v1alpha1.LabelAlwaysOnValue},
	}}
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, node, pool)

	reconcileSD(t, r, "node-a")

	got := getSDMachine(t, cl, "node-a")
	if drainNowSet(got) {
		t.Fatal("drain-now set on an always-on node; scale-down must skip it")
	}
	if got.Status.EmptySince != nil {
		t.Fatal("emptySince kept on an always-on node, want cleared")
	}
}

// TestScaleDownTreatsDoNotDisruptPodAsWorkload: a do-not-disrupt pod keeps its node
// non-empty, so the node is never auto-targeted — no special case beyond counting
// the pod as workload.
func TestScaleDownTreatsDoNotDisruptPodAsWorkload(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	pod := sdPod("protected", "node-a", "")
	pod.Annotations = map[string]string{v1alpha1.AnnotationDoNotDisrupt: v1alpha1.AnnotationDoNotDisruptValue}
	pool := whenEmptyPool("edge", &after)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m, pod, pool)

	reconcileSD(t, r, "node-a")

	if getSDMachine(t, cl, "node-a").Status.EmptySince != nil {
		t.Fatal("emptySince stamped despite a do-not-disrupt workload pod; node is not empty")
	}
}

// TestScaleDownMachinesForPod maps a pod on a node to the Machine backing it.
func TestScaleDownMachinesForPod(t *testing.T) {
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	clk := clocktesting.NewFakePassiveClock(scaleDownBase)
	r, _ := newScaleDownReconciler(t, record.NewFakeRecorder(8), clk, m)

	reqs := r.machinesForPod(context.Background(), sdPod("app", "node-a", ""))
	if len(reqs) != 1 || reqs[0].Name != "node-a" {
		t.Fatalf("machinesForPod = %v, want one request for node-a", reqs)
	}
	// An unscheduled pod (no NodeName) maps to nothing.
	if reqs := r.machinesForPod(context.Background(), sdPod("app", "", "")); len(reqs) != 0 {
		t.Fatalf("machinesForPod(unscheduled) = %v, want none", reqs)
	}
}

// TestPodEmptinessPredicateUpdate: an update wakes scale-down only when it can
// change the node's emptiness — a workload pod being bound to the node, or a pod
// reaching a terminal phase — and not on routine status heartbeats.
func TestPodEmptinessPredicateUpdate(t *testing.T) {
	succeeded := sdPod("app", "node-a", "")
	succeeded.Status.Phase = corev1.PodSucceeded
	protectedDS := sdPod("ds", "node-a", "DaemonSet")
	protectedDS.Annotations = map[string]string{v1alpha1.AnnotationDoNotDisrupt: v1alpha1.AnnotationDoNotDisruptValue}

	tests := []struct {
		name     string
		old, new *corev1.Pod
		want     bool
	}{
		{"workload pod bound to node", sdPod("app", "", ""), sdPod("app", "node-a", ""), true},
		{"daemonset pod bound to node", sdPod("ds", "", "DaemonSet"), sdPod("ds", "node-a", "DaemonSet"), false},
		{"heartbeat on a bound pod", sdPod("app", "node-a", ""), sdPod("app", "node-a", ""), false},
		{"pod reached terminal phase", sdPod("app", "node-a", ""), succeeded, true},
		{"do-not-disrupt added to a daemonset pod", sdPod("ds", "node-a", "DaemonSet"), protectedDS, true},
	}
	pred := podEmptinessPredicate()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pred.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestScaleDownGuardsUseFreshState: the pool guards read through APIReader, so a
// drain another member was just given counts even when the cache has not caught
// up — maxConcurrent holds instead of letting a second back-to-back drain through.
func TestScaleDownGuardsUseFreshState(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	a := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	b := sdMachine("node-b", v1alpha1.MachineStateReady, nil)
	pool := whenEmptyPool("edge", &after) // minNodes 0, maxConcurrent 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	rec := record.NewFakeRecorder(8)

	// The API server already holds node-b's drain-now; the cache does not.
	bDraining := b.DeepCopy()
	bDraining.Annotations = map[string]string{v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue}
	api := sdFakeClient(t, a.DeepCopy(), bDraining, pool.DeepCopy())
	r, cl := newScaleDownReconciler(t, rec, clk, a, b, pool)
	r.APIReader = api

	reconcileSD(t, r, "node-a")

	if drainNowSet(getSDMachine(t, cl, "node-a")) {
		t.Fatal("node-a drained although node-b's drain already fills maxConcurrent")
	}
	assertEvent(t, rec, reasonScaleDownBlocked)
}

// TestNodeExemptionChanged: a Node update wakes scale-down only when it flips an
// exemption — do-not-disrupt or always-on — not on kubelet status writes.
func TestNodeExemptionChanged(t *testing.T) {
	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	protected := plain.DeepCopy()
	protected.Annotations = map[string]string{v1alpha1.AnnotationDoNotDisrupt: v1alpha1.AnnotationDoNotDisruptValue}
	alwaysOn := plain.DeepCopy()
	alwaysOn.Labels = map[string]string{v1alpha1.LabelAlwaysOn: v1alpha1.LabelAlwaysOnValue}
	statusOnly := plain.DeepCopy()
	statusOnly.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}

	tests := []struct {
		name     string
		old, new *corev1.Node
		want     bool
	}{
		{"do-not-disrupt lifted", protected, plain, true},
		{"always-on added", plain, alwaysOn, true},
		{"status heartbeat", plain, statusOnly, false},
	}
	pred := nodeExemptionChanged()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pred.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestScaleDownMembersOfPool: a NodePool event re-evaluates exactly the Machines
// its selector matches, so enabling a policy starts their empty timers.
func TestScaleDownMembersOfPool(t *testing.T) {
	after := 5 * time.Minute
	member := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	outsider := sdMachine("node-x", v1alpha1.MachineStateReady, nil)
	outsider.Labels = map[string]string{"pool": "other"}
	pool := whenEmptyPool("edge", &after)
	r, _ := newScaleDownReconciler(t, record.NewFakeRecorder(1), clocktesting.NewFakePassiveClock(scaleDownBase), member, outsider, pool)

	reqs := r.membersOfPool(context.Background(), pool)

	if len(reqs) != 1 || reqs[0].Name != "node-a" {
		t.Fatalf("membersOfPool = %v, want one request for node-a", reqs)
	}
}

// TestScaleDownAnnouncesHoldEveryInterval: a hold re-checked every requeue is
// announced when it starts and then once every eventRepeatInterval while it
// lasts — so it cannot exhaust the Machine's Event budget, and does not drop out
// of view when its Event expires. A hold that lifts and comes back inside the
// interval is not announced again: its Event from moments ago still stands.
func TestScaleDownAnnouncesHoldEveryInterval(t *testing.T) {
	after := 5 * time.Minute
	empty := scaleDownBase
	m := sdMachine("node-a", v1alpha1.MachineStateReady, &empty)
	pool := whenEmptyPool("edge", &after)
	pool.Spec.MinNodes = 1
	clk := clocktesting.NewFakePassiveClock(scaleDownBase.Add(after))
	rec := record.NewFakeRecorder(16)
	r, cl := newScaleDownReconciler(t, rec, clk, m, pool)

	for range 3 {
		reconcileSD(t, r, "node-a")
	}
	if got := len(rec.Events); got != 1 {
		t.Fatalf("events after three held passes = %d, want 1", got)
	}
	<-rec.Events

	// The hold lifts (the Machine leaves Ready), then comes back.
	setSDState := func(state v1alpha1.MachineState) {
		got := getSDMachine(t, cl, "node-a")
		got.Status.State = state
		got.Status.EmptySince = &metav1.Time{Time: empty}
		if err := cl.Status().Update(context.Background(), got); err != nil {
			t.Fatalf("set state %s: %v", state, err)
		}
	}
	setSDState(v1alpha1.MachineStateBooting)
	reconcileSD(t, r, "node-a")
	setSDState(v1alpha1.MachineStateReady)
	reconcileSD(t, r, "node-a")
	if got := len(rec.Events); got != 0 {
		t.Errorf("events after the hold came back inside the interval = %d, want 0", got)
	}

	clk.SetTime(clk.Now().Add(eventRepeatInterval))
	reconcileSD(t, r, "node-a")
	if got := len(rec.Events); got != 1 {
		t.Errorf("events once the interval has passed = %d, want 1 repeat", got)
	}
}

// TestScaleDownDoNotDisruptDaemonSetPodKeepsNode: a DaemonSet pod marked
// do-not-disrupt keeps its node out of automatic scale-down, as the annotation's
// contract promises for every pod — the empty timer never starts.
func TestScaleDownDoNotDisruptDaemonSetPodKeepsNode(t *testing.T) {
	after := 5 * time.Minute
	m := sdMachine("node-a", v1alpha1.MachineStateReady, nil)
	ds := sdPod("backup-agent", "node-a", "DaemonSet")
	ds.Annotations = map[string]string{v1alpha1.AnnotationDoNotDisrupt: v1alpha1.AnnotationDoNotDisruptValue}
	pool := whenEmptyPool("edge", &after)
	r, cl := newScaleDownReconciler(t, record.NewFakeRecorder(8), clocktesting.NewFakePassiveClock(scaleDownBase), m, ds, pool)

	reconcileSD(t, r, "node-a")

	if getSDMachine(t, cl, "node-a").Status.EmptySince != nil {
		t.Fatal("emptySince stamped although a do-not-disrupt pod runs on the node")
	}
}
