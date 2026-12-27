package controller

import (
	"context"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// What happens outside ONP during a cycle, and how long it takes.
const (
	idleWindow       = 10 * time.Minute // the pool's consolidateAfter
	workTime         = 5 * time.Minute  // how long the pod runs before its work ends
	kubeletRegisters = time.Minute      // power-on to a Ready Node
	hostPowersOff    = 20 * time.Second // ShuttingDown to the Node going NotReady
)

// cycle runs the four reconcilers on one fake clock and one fake API server, and
// plays everything around them: the power button, the scheduler, the
// shutdown-agent and the watches that wake each reconciler. It records what an
// operator can see (the Machine's states) and what the controller asked of the
// API server (calls), which the chart's ClusterRole must allow.
type cycle struct {
	t        *testing.T
	clock    interface{ Now() time.Time }
	raw      client.WithWatch // the API server; writes made here are not ONP's
	provider *fakeProvider
	replay   *replay
	events   *record.FakeRecorder
	calls    map[apiCall]bool

	watches []watch.Interface
	routes  map[string][]cycleRoute
	seen    map[string]client.Object // last version of each object, for Update events

	timers      []cycleTimer
	powerOns    int             // PowerOn calls already seen
	hostOn      map[string]bool // a power-on started a boot that no power-off has ended
	poweringOff map[string]bool // the Machine was ShuttingDown at the last look
	work        func(context.Context, client.Client) error
	refused     []string      // nodes the scheduler places no pod on, for a reason the fit does not model
	visit       time.Duration // how long another pod runs on every node that comes up, zero for none
	workAt      time.Time
	states      map[string][]v1alpha1.MachineState // by Machine
	drainingAt  time.Time
}

type cycleTimer struct {
	at time.Time
	do func(context.Context) error
}

// cycleRoute is one watch a reconciler sets up: the events it admits, and the
// requests an admitted object turns into.
type cycleRoute struct {
	to   reconcile.Reconciler
	pred predicate.Predicate
	keys func(context.Context, client.Object) []reconcile.Request
}

func newCycle(t *testing.T, volume bool, work func(context.Context, client.Client) error) *cycle {
	t.Helper()
	after := idleWindow
	pool := whenEmptyPool("edge", &after)
	pool.Spec.NodeRetention = v1alpha1.NodeRetentionDelete
	pod := pendingPod("1", "1Gi", true)
	pod.OwnerReferences = normalPod("p", cycleNode).OwnerReferences
	objs := []client.Object{pool, scaleMachine(cycleNode, sdLabels, "4", "8Gi", v1alpha1.MachineStateOff), daemonSetPod("agent", "100m"), pod}
	if volume {
		pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}
		objs = append(objs,
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-data"}},
			&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-data"}})
	}

	f := newCapFixture(t, objs...)
	f.acceptPowerOn(t)
	// Condition transition times come from the wall clock, not the injected one.
	// The fake clock starts there (to the second, as stored times are): one that
	// ran behind would hold readySettle open until it caught up.
	f.clock.SetTime(time.Now().Truncate(time.Second))
	p, _ := f.machines.Registry.Get("wol")
	c := &cycle{
		t: t, clock: f.clock, raw: f.cl.(client.WithWatch), provider: p.(*fakeProvider),
		replay: &replay{t: t, clock: f.clock}, events: record.NewFakeRecorder(4096),
		calls: map[apiCall]bool{}, seen: map[string]client.Object{}, work: work,
		hostOn: map[string]bool{}, poweringOff: map[string]bool{}, states: map[string][]v1alpha1.MachineState{},
	}
	c.replay.after = c.pump

	// As main.go wires them: the manager's Client reads through the informer
	// cache, its APIReader reads from the API server.
	cache := c.recording([]string{"list", "watch"}, []string{"list", "watch"})
	reader := c.recording([]string{"get"}, []string{"list"})
	f.machines.Client, f.machines.APIReader, f.machines.Recorder = cache, reader, c.events
	f.scaleUp.Client, f.scaleUp.APIReader, f.scaleUp.Recorder = cache, reader, c.events
	scaleDown := &ScaleDownReconciler{Client: cache, Scheme: f.cl.Scheme(), Recorder: c.events, Clock: f.clock, APIReader: reader}
	pools := &NodePoolReconciler{Client: cache, Scheme: f.cl.Scheme(), Recorder: c.events, APIReader: reader}

	byName := func(_ context.Context, o client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(o)}}
	}
	everyone := func(context.Context, client.Object) []reconcile.Request { return []reconcile.Request{{}} }
	// A copy of the watches each SetupWithManager sets up. Nothing compares the
	// two: a watch added or dropped there must be changed here by hand.
	c.routes = map[string][]cycleRoute{
		"Machine": {{f.machines, nil, byName}, {scaleDown, nil, byName}, {pools, nil, pools.poolsForMachine}, {c, nil, everyone}},
		"NodePool": {{pools, nil, byName},
			{scaleDown, predicate.GenerationChangedPredicate{}, scaleDown.membersOfPool}},
		"Node": {{f.machines, nil, f.machines.machinesForNode},
			{scaleDown, predicate.Or(nodeExemptionChanged(), nodeReadinessChanged()), scaleDown.machinesForNode}, {c, nil, everyone}},
		"Pod": {{f.scaleUp, unschedulablePodPredicate(), byName},
			{scaleDown, podEmptinessPredicate(), scaleDown.machinesForPod}, {c, nil, everyone}},
	}
	for _, list := range []client.ObjectList{&v1alpha1.MachineList{}, &v1alpha1.NodePoolList{}, &corev1.NodeList{}, &corev1.PodList{}} {
		w, err := c.raw.Watch(context.Background(), list)
		if err != nil {
			t.Fatalf("watch %T: %v", list, err)
		}
		c.watches = append(c.watches, w)
	}
	// The objects that exist when the controller starts arrive as Create events.
	for _, o := range objs {
		c.deliver(watch.Event{Type: watch.Added, Object: o})
	}
	return c
}

const cycleNode = "node-a"

// pump hands every event the API server has emitted since the last call to the
// reconcilers that watch it. It runs after a reconcile has been scheduled again,
// so an event caused by a reconcile's own write still reruns it.
func (c *cycle) pump() {
	for _, w := range c.watches {
	drain:
		for {
			select {
			case e := <-w.ResultChan():
				c.deliver(e)
			default:
				break drain
			}
		}
	}
}

func (c *cycle) deliver(e watch.Event) {
	obj := e.Object.(client.Object).DeepCopyObject().(client.Object)
	gvk, err := c.raw.GroupVersionKindFor(obj)
	if err != nil {
		c.t.Fatalf("kind of %T: %v", obj, err)
	}
	key := gvk.Kind + "/" + client.ObjectKeyFromObject(obj).String()
	old := c.seen[key]
	for _, rt := range c.routes[gvk.Kind] {
		if !admits(rt.pred, e.Type, old, obj) {
			continue
		}
		for _, req := range rt.keys(context.Background(), obj) {
			c.replay.enqueue(rt.to, req.NamespacedName)
		}
	}
	c.seen[key] = obj
	if m, ok := obj.(*v1alpha1.Machine); ok && c.state(m.Name) != m.Status.State {
		c.states[m.Name] = append(c.states[m.Name], m.Status.State)
		if m.Status.State == v1alpha1.MachineStateDraining {
			c.drainingAt = c.clock.Now()
		}
	}
}

// state is the last state seen of the named Machine, whose Node has the same name.
func (c *cycle) state(name string) v1alpha1.MachineState {
	if s := c.states[name]; len(s) > 0 {
		return s[len(s)-1]
	}
	return ""
}

func admits(pred predicate.Predicate, typ watch.EventType, old, cur client.Object) bool {
	switch {
	case pred == nil:
		return true
	case typ == watch.Added:
		return pred.Create(event.CreateEvent{Object: cur})
	case typ == watch.Modified:
		return pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: cur})
	default:
		return pred.Delete(event.DeleteEvent{Object: cur})
	}
}

// Reconcile is everyone outside ONP, woken by any Machine, Node or Pod event and
// by its own timers.
func (c *cycle) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	// A host that is already coming up ignores the power-ons a Booting Machine
	// repeats.
	for _, m := range c.provider.poweredOn[c.powerOns:] {
		if !c.hostOn[m.Name] {
			c.hostOn[m.Name] = true
			c.later(kubeletRegisters, func(ctx context.Context) error { return c.registerNode(ctx, m) })
		}
	}
	c.powerOns = len(c.provider.poweredOn)
	for name := range c.states {
		shuttingDown := c.state(name) == v1alpha1.MachineStateShuttingDown
		if shuttingDown && !c.poweringOff[name] {
			c.later(hostPowersOff, func(ctx context.Context) error { return c.hostDown(ctx, name) })
		}
		c.poweringOff[name] = shuttingDown
	}
	if err := c.schedule(ctx); err != nil {
		return reconcile.Result{}, err
	}

	now := c.clock.Now()
	due := c.timers
	c.timers = nil
	for _, tm := range due {
		if tm.at.After(now) {
			c.timers = append(c.timers, tm)
		} else if err := tm.do(ctx); err != nil {
			return reconcile.Result{}, err
		}
	}
	var res reconcile.Result
	for _, tm := range c.timers {
		if d := tm.at.Sub(now); res.RequeueAfter == 0 || d < res.RequeueAfter {
			res.RequeueAfter = d
		}
	}
	return res, nil
}

func (c *cycle) later(d time.Duration, do func(context.Context) error) {
	c.timers = append(c.timers, cycleTimer{at: c.clock.Now().Add(d), do: do})
}

// registerNode is the kubelet of a freshly powered-on host registering its Node.
func (c *cycle) registerNode(ctx context.Context, m *v1alpha1.Machine) error {
	n := readyNode(m.Name)
	n.Status.Allocatable = m.Spec.Capacity.DeepCopy()
	n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(c.clock.Now())
	if err := c.raw.Create(ctx, n); err != nil || c.visit == 0 {
		return err
	}
	visitor := boundPod("visitor", m.Name, "1")
	c.later(c.visit, func(ctx context.Context) error { return c.raw.Delete(ctx, visitor) })
	return c.raw.Create(ctx, visitor)
}

// hostDown is the node controller reporting the NotReady a powered-off host
// leaves behind.
func (c *cycle) hostDown(ctx context.Context, name string) error {
	c.hostOn[name] = false
	var n corev1.Node
	if err := c.raw.Get(ctx, types.NamespacedName{Name: name}, &n); err != nil {
		return err
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(c.clock.Now())}}
	return c.raw.Status().Update(ctx, &n)
}

// schedule binds a pending pod to a Ready, schedulable Node that is not refused, and
// starts the pod's work.
func (c *cycle) schedule(ctx context.Context) error {
	var nodes corev1.NodeList
	if err := c.raw.List(ctx, &nodes); err != nil {
		return err
	}
	i := slices.IndexFunc(nodes.Items, func(n corev1.Node) bool {
		return isNodeReady(&n) && !n.Spec.Unschedulable && !slices.Contains(c.refused, n.Name)
	})
	if i < 0 {
		return nil
	}
	var pods corev1.PodList
	if err := c.raw.List(ctx, &pods); err != nil {
		return err
	}
	for j := range pods.Items {
		pod := &pods.Items[j]
		if pod.Spec.NodeName != "" || pod.Status.Phase != corev1.PodPending {
			continue
		}
		// The fake API server keeps a pod's spec and status behind separate writes,
		// as the real one does.
		pod.Spec.NodeName = nodes.Items[i].Name
		if err := c.raw.Update(ctx, pod); err != nil {
			return err
		}
		pod.Status.Phase, pod.Status.Conditions = corev1.PodRunning, nil
		if err := c.raw.Status().Update(ctx, pod); err != nil {
			return err
		}
		c.later(workTime, func(ctx context.Context) error {
			c.workAt = c.clock.Now()
			return c.work(ctx, c.raw)
		})
	}
	return nil
}

// apiCall is one request to the API server as an RBAC rule names it.
type apiCall struct{ group, resource, verb string }

func (a apiCall) String() string { return a.verb + " " + a.resource }

// recording returns a client that notes, as the verbs RBAC needs, every request
// made through it. get and list name the verbs a Get and a List need: an informer
// cache lists and watches, an uncached read gets or lists.
func (c *cycle) recording(get, list []string) client.WithWatch {
	rec := func(o runtime.Object, sub string, verbs ...string) {
		gvk, err := apiutil.GVKForObject(o, c.raw.Scheme())
		if err != nil {
			c.t.Errorf("kind of %T: %v", o, err)
			return
		}
		gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
		plural, _ := meta.UnsafeGuessKindToResource(gvk)
		resource := plural.Resource
		if sub != "" {
			resource += "/" + sub
		}
		for _, v := range verbs {
			c.calls[apiCall{gvk.Group, resource, v}] = true
		}
	}
	return interceptor.NewClient(c.raw, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			rec(obj, "", get...)
			return cl.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			rec(l, "", list...)
			return cl.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			rec(obj, "", "create")
			return cl.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			rec(obj, "", "update")
			return cl.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			rec(obj, "", "patch")
			return cl.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			rec(obj, "", "delete")
			return cl.Delete(ctx, obj, opts...)
		},
		SubResourceCreate: func(ctx context.Context, cl client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
			rec(obj, sub, "create")
			return cl.SubResource(sub).Create(ctx, obj, subObj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			rec(obj, sub, "update")
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			rec(obj, sub, "patch")
			return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
}

// chartRules reads the rules of the chart's ClusterRole. The template holds no
// expression under rules:, so that part is plain YAML.
func chartRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	raw, err := os.ReadFile("../../charts/onp/templates/clusterrole.yaml")
	if err != nil {
		t.Fatalf("read chart ClusterRole: %v", err)
	}
	_, rules, found := strings.Cut(string(raw), "\nrules:\n")
	if !found || strings.Contains(rules, "{{") {
		t.Fatal("clusterrole.yaml must end in a plain-YAML rules: list; a template expression there needs a rendering step this test does not have")
	}
	var role struct {
		Rules []rbacv1.PolicyRule `json:"rules"`
	}
	if err := yaml.Unmarshal([]byte("rules:\n"+rules), &role); err != nil {
		t.Fatalf("parse chart rules: %v", err)
	}
	return role.Rules
}

func allows(rules []rbacv1.PolicyRule, c apiCall) bool {
	has := func(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }
	return slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
		return has(r.APIGroups, c.group) && has(r.Resources, c.resource) && has(r.Verbs, c.verb)
	})
}

// TestPowerCycle runs a Machine through a whole cycle on the four reconcilers
// together: a pending pod wakes it, the pod's work ends, and it is powered off and
// its Node deleted. What the operator sees must be the same every time, and every
// request the controller made must be one the chart's ClusterRole grants.
func TestPowerCycle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		volume bool
		// work ends the pod's work, workTime after the pod runs.
		work func(context.Context, client.Client) error
		// used are requests the cycle must make, so a row that stops reaching one
		// (a volume read, an eviction) cannot go on passing on a chart that grants it.
		used []apiCall
		// idle is how long after work ends the drain may not start, and the slack
		// after which it is late.
		idle time.Duration
	}{
		{
			name:   "a pod wakes the node, and the node is powered off once it has been empty for consolidateAfter",
			volume: true,
			work: func(ctx context.Context, cl client.Client) error {
				return cl.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}})
			},
			used: []apiCall{{"", "persistentvolumes", "get"}, {"", "nodes", "delete"}},
			idle: idleWindow,
		},
		{
			name: "drain-now evicts the pod and powers the node off at once",
			work: func(ctx context.Context, cl client.Client) error {
				m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Name: cycleNode}}
				patch := client.MergeFrom(m.DeepCopy())
				m.Annotations = map[string]string{v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue}
				return cl.Patch(ctx, m, patch)
			},
			used: []apiCall{{"", "pods/eviction", "create"}, {"", "nodes", "delete"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCycle(t, tt.volume, tt.work)
			c.replay.runUntil(c.clock.Now().Add(time.Hour))

			want := []v1alpha1.MachineState{v1alpha1.MachineStateOff, v1alpha1.MachineStateBooting, v1alpha1.MachineStateReady,
				v1alpha1.MachineStateDraining, v1alpha1.MachineStateShuttingDown, v1alpha1.MachineStateOff}
			if got := c.states[cycleNode]; !slices.Equal(got, want) {
				t.Errorf("Machine states = %v, want %v", got, want)
			}
			if wait := c.drainingAt.Sub(c.workAt); wait < tt.idle || wait > tt.idle+time.Minute {
				t.Errorf("drain started %s after the work ended, want %s to %s", wait, tt.idle, tt.idle+time.Minute)
			}
			if err := c.raw.Get(context.Background(), types.NamespacedName{Name: cycleNode}, &corev1.Node{}); !apierrors.IsNotFound(err) {
				t.Errorf("Node after the power-off: Get error = %v, want NotFound", err)
			}
			var pods corev1.PodList
			if err := c.raw.List(context.Background(), &pods); err != nil {
				t.Fatalf("list pods: %v", err)
			}
			var names []string
			for i := range pods.Items {
				names = append(names, pods.Items[i].Name)
			}
			if !slices.Equal(names, []string{"agent"}) {
				t.Errorf("pods left = %v, want only the DaemonSet pod: it is not evicted, and it does not hold the node on", names)
			}

			// Nothing wakes an idle Machine again.
			powerOns := c.provider.powerOnCalls
			c.replay.runUntil(c.clock.Now().Add(30 * time.Minute))
			if !slices.Equal(c.states[cycleNode], want) || c.provider.powerOnCalls != powerOns {
				t.Errorf("after 30 idle minutes: states = %v, power-ons %d to %d, want the same states and no new power-on",
					c.states[cycleNode], powerOns, c.provider.powerOnCalls)
			}
			for _, err := range c.replay.errs {
				t.Errorf("reconcile error: %v", err)
			}

			if len(c.events.Events) > 0 {
				c.calls[apiCall{"", "events", "create"}], c.calls[apiCall{"", "events", "patch"}] = true, true
			}
			for _, call := range tt.used {
				if !c.calls[call] {
					t.Errorf("the cycle never made the request %v", call)
				}
			}
			rules := chartRules(t)
			var missing []string
			for call := range c.calls {
				if !allows(rules, call) {
					missing = append(missing, call.String())
				}
			}
			sort.Strings(missing)
			if len(missing) > 0 {
				t.Errorf("the controller made requests the chart's ClusterRole does not grant:\n  %s", strings.Join(missing, "\n  "))
			}
		})
	}
}
