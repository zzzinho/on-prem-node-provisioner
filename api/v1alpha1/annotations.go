package v1alpha1

// Annotation keys ONP reads and writes on Machine objects. They live in the API
// package so both the controller and any future client share one spelling.
const (
	// AnnotationWakeNow, set to "true" on a Machine, asks the controller to
	// power the node on. The controller treats the annotation as a one-shot
	// trigger: it removes the annotation once the node reaches Ready so a stale
	// "true" does not re-wake a node the operator later powers down.
	AnnotationWakeNow = "onp.zzzinho.github.io/wake-now"

	// AnnotationWakeNowValue is the value AnnotationWakeNow must hold to trigger
	// a wake. Any other value (or absence) is treated as "do not wake".
	AnnotationWakeNowValue = "true"

	// AnnotationDrainNow, set to "true" on a Ready Machine, asks the controller
	// to cordon and drain the node, then move it toward power-off. It mirrors
	// AnnotationWakeNow: the controller treats it as a one-shot trigger and
	// removes it once the drain starts, so a stale "true" does not re-drain a
	// node the operator later wakes. Set on a Machine that ONP's automatic
	// scale-down is already draining, "true" makes that drain the operator's.
	AnnotationDrainNow = "onp.zzzinho.github.io/drain-now"

	// AnnotationDrainNowValue is the value an operator sets AnnotationDrainNow to:
	// drain the node, evicting its pods. AnnotationDrainNowWhenEmpty is the other
	// value that triggers a drain; anything else (or absence) is treated as "do
	// not drain".
	AnnotationDrainNowValue = "true"

	// AnnotationDrainNowWhenEmpty is the value ONP's automatic scale-down sets
	// AnnotationDrainNow to: drain the node only while it stays empty. Such a drain
	// evicts nothing; a pod on the node returns the Machine to Ready.
	AnnotationDrainNowWhenEmpty = "when-empty"

	// AnnotationCordonedByONP marks a Node that ONP cordoned itself during a
	// drain, distinguishing it from a Node an operator cordoned by hand. ONP sets
	// it together with spec.unschedulable when cordoning and removes it when
	// uncordoning, so the wake path can uncordon only the nodes ONP cordoned and
	// leave an operator's manual cordon untouched. ONP nodes are long-lived
	// and reused, so a scale-down cordon must be lifted when the node is woken
	// back into service or a node woken for a pending pod stays unschedulable.
	AnnotationCordonedByONP = "onp.zzzinho.github.io/cordoned-by-onp"

	// AnnotationDoNotDisrupt, set to "true", exempts a workload from ONP's
	// disruption. On a Node it removes the whole node from automatic scale-down —
	// ONP never starts its empty timer. On a Pod it protects that pod: the node it
	// runs on is never auto-targeted for scale-down (the pod keeps the node
	// non-empty), and an operator's drain will not evict it unless drain.force is set —
	// otherwise the drain stalls until it times out and the Machine returns to
	// Ready, the "never silently lose data" default. It mirrors
	// Karpenter's karpenter.sh/do-not-disrupt.
	AnnotationDoNotDisrupt = "onp.zzzinho.github.io/do-not-disrupt"

	// AnnotationDoNotDisruptValue is the value AnnotationDoNotDisrupt must hold to
	// take effect. Any other value (or absence) means "may disrupt".
	AnnotationDoNotDisruptValue = "true"
)

// Label keys ONP reads on Node objects.
const (
	// LabelAlwaysOn, set to "true" on a Node, marks it as never powered off: the
	// control plane and the nodes hosting onp-controller and onp-wol-agent (the
	// chart pins both there). ONP refuses to drain a Machine backed by such a Node
	// and never auto-targets it for scale-down, so a Machine declared over it by
	// mistake cannot take the controller — or the cluster — down with it.
	LabelAlwaysOn = "onp.zzzinho.github.io/always-on"

	// LabelAlwaysOnValue is the value LabelAlwaysOn must hold to take effect.
	LabelAlwaysOnValue = "true"
)

// Condition types ONP sets on Machine.status.conditions. They follow the
// standard Kubernetes condition pattern (type, status, lastTransitionTime,
// reason) so operators can read them with kubectl and tooling can watch them.
const (
	// ConditionPowerOnSucceeded reports whether the most recent power-on command
	// was accepted by the provider. True means accepted, not that the node
	// booted — the boot signal is the backing Node going Ready.
	ConditionPowerOnSucceeded = "PowerOnSucceeded"

	// ConditionReady reports whether the backing Node is Ready and schedulable.
	ConditionReady = "Ready"

	// ConditionDrainSucceeded reports the outcome of the most recent drain. True
	// means the node drained cleanly and is moving to ShuttingDown; False means
	// the drain stopped — at its timeout, on an always-on node, or because the node
	// of an automatic scale-down was not empty — and the Machine is back in Ready,
	// per the "stop, don't force" default. Unknown means a drain is running, and the
	// reason says who asked for it: RequestedByOperator or RequestedByScaleDown.
	ConditionDrainSucceeded = "DrainSucceeded"
)
