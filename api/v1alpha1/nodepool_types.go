package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NodePoolSpec is the desired state of a NodePool: the policy that groups a set
// of Machines (by label) and bounds how ONP scales them.
//
// M3.0 uses MinNodes (as a stored floor, not yet enforced) and MachineSelector
// (to compute membership and status). The remaining fields are placeholders for
// later milestones — they carry validation and defaults now so the schema does
// not break when those milestones land (see CLAUDE.md "인터페이스 안정성").
type NodePoolSpec struct {
	// MinNodes is the floor of nodes ONP keeps powered on for this pool. M3.0
	// only stores it; the floor is enforced in M5.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinNodes int32 `json:"minNodes"`

	// MaxNodes caps how many nodes the pool may have powered on. A nil pointer
	// means unbounded. Enforced in M3.3; M3.0 only stores it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxNodes *int32 `json:"maxNodes,omitempty"`

	// MachineSelector selects the Machines that belong to this pool by label.
	// Label selection (rather than ownerReference) lets operators register
	// Machines first and group them later with a one-line label edit; the cost
	// is that a Machine can match two pools, which the controller surfaces as a
	// conflict in later milestones. M3.0 uses this to compute membership.
	// +kubebuilder:validation:Required
	MachineSelector metav1.LabelSelector `json:"machineSelector"`

	// Template holds the labels and taints applied to a Node once its Machine
	// becomes Ready. Consumed in M3.2+; M3.0 only stores it.
	// +optional
	Template NodePoolTemplate `json:"template,omitempty"`

	// Disruption configures when ONP scales the pool down. Consumed in M4;
	// M3.0 only stores it.
	// +optional
	Disruption DisruptionSpec `json:"disruption,omitempty"`

	// Cooldown rate-limits scale decisions. Consumed in M3.3/M5; M3.0 only
	// stores it.
	// +optional
	Cooldown CooldownSpec `json:"cooldown,omitempty"`

	// Drain configures how nodes are drained before power-off. Consumed in M4;
	// M3.0 only stores it.
	// +optional
	Drain DrainSpec `json:"drain,omitempty"`

	// NodeRetention decides what happens to a member's Node object once ONP has
	// powered the Machine off. Retain (the default) keeps it, NotReady, as every
	// release before 0.8.0 did. Delete removes it, so a powered-off node and its
	// pods leave the API like a scaled-in cloud node; the kubelet registers a fresh
	// Node on the next boot. Only a power-off ONP itself completed deletes the
	// Node — never a node lost outside ONP, which may still be running — and a
	// Node carrying an operator's cordon, do-not-disrupt or always-on is kept.
	// Retain is the default because a deleted Node takes every label, annotation
	// and taint an operator set by hand with it; declare those on the Machine or
	// the pool template, which ONP re-applies on wake, before choosing Delete.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	// +optional
	NodeRetention NodeRetentionPolicy `json:"nodeRetention,omitempty"`
}

// NodeRetentionPolicy says whether a powered-off Machine keeps its Node object.
type NodeRetentionPolicy string

const (
	// NodeRetentionRetain keeps the Node object, NotReady, while the Machine is off.
	NodeRetentionRetain NodeRetentionPolicy = "Retain"
	// NodeRetentionDelete deletes the Node object once ONP has powered the Machine
	// off.
	NodeRetentionDelete NodeRetentionPolicy = "Delete"
)

// NodePoolTemplate is the Node-shaping hint applied when a Machine in the pool
// becomes Ready. It is merged with Machine.spec.labels. Consumed in M3.2+.
type NodePoolTemplate struct {
	// Labels are merged onto the backing Node.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are applied to the backing Node.
	// +optional
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// ConsolidationPolicyWhenEmpty is the only Phase 1 disruption policy: a node may
// be disrupted (drained and powered off) only once it is empty of evictable
// workload. WhenUnderutilized is a Phase 2 enum extension, not a schema break.
const ConsolidationPolicyWhenEmpty = "WhenEmpty"

// DisruptionSpec configures scale-down policy. Consumed in M4.
type DisruptionSpec struct {
	// ConsolidationPolicy selects when a node may be disrupted. Phase 1 supports
	// WhenEmpty only. WhenUnderutilized is deliberately excluded from the enum
	// until Phase 2 — adding it then is an enum extension, not a schema break.
	// +kubebuilder:validation:Enum=WhenEmpty
	// +optional
	ConsolidationPolicy string `json:"consolidationPolicy,omitempty"`

	// ConsolidateAfter is how long a node must stay continuously empty before ONP
	// drains and powers it off. A nil pointer disables automatic scale-down for the
	// pool even when consolidationPolicy is WhenEmpty: ONP will not power a node off
	// without an explicit delay, so an operator never loses an idle node by leaving
	// this unset (the "조용히 데이터를 잃는 기본값은 만들지 않는다" default). 0 means drain as
	// soon as the node is observed empty.
	// +optional
	ConsolidateAfter *metav1.Duration `json:"consolidateAfter,omitempty"`

	// MaxConcurrent caps how many of the pool's nodes ONP may have draining (or
	// already powering off) at once, so a wave of idle nodes is retired one or a
	// few at a time rather than all together. It defaults to 1: serial scale-down
	// is the least surprising, safest behavior, and an operator opts into more
	// disruption explicitly. A nil pointer is read as 1 by the controller so
	// objects created before this field existed keep that safe default.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MaxConcurrent *int32 `json:"maxConcurrent,omitempty"`
}

// CooldownSpec rate-limits scale decisions. Consumed in M3.3/M5.
type CooldownSpec struct {
	// ScaleUp is the minimum interval between wake decisions.
	// +optional
	ScaleUp *metav1.Duration `json:"scaleUp,omitempty"`

	// ScaleDown is the minimum interval between power-off decisions.
	// +optional
	ScaleDown *metav1.Duration `json:"scaleDown,omitempty"`
}

// DrainSpec configures how a node is drained before power-off. Consumed in M4.
type DrainSpec struct {
	// TimeoutSeconds bounds how long a drain may run before it stops. A nil
	// pointer means the controller default (300s).
	// +kubebuilder:validation:Minimum=0
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// Force, when true, lets the drain evict do-not-disrupt Pods, which an unforced
	// drain skips — the explicit opt-in an operator gives to disrupt protected
	// workloads. Eviction still goes through the Eviction API, so a
	// PodDisruptionBudget is honored even under force; hard-deleting PDB-blocked
	// Pods after the timeout is deliberately left to a later phase. It defaults to
	// false: disrupting protected workloads without an explicit opt-in is exactly
	// the "silently lose data" default ONP refuses to ship.
	// +optional
	Force bool `json:"force,omitempty"`
}

// NodePoolStatus is the observed state of a NodePool: the membership aggregate
// ONP computes from the Machines matching spec.machineSelector.
type NodePoolStatus struct {
	// TotalMachines is the number of Machines matching spec.machineSelector.
	// +optional
	TotalMachines int32 `json:"totalMachines"`

	// ReadyMachines is the number of matching Machines whose status.state is
	// Ready.
	// +optional
	ReadyMachines int32 `json:"readyMachines"`

	// LastScaleUpTime is when ONP most recently woke a Machine in this pool; it
	// anchors cooldown.scaleUp rate-limiting. Nil means no scale-up yet.
	// +optional
	LastScaleUpTime *metav1.Time `json:"lastScaleUpTime,omitempty"`

	// LastScaleDownTime is when ONP most recently triggered a drain/power-off of a
	// Machine in this pool; it anchors cooldown.scaleDown rate-limiting, mirroring
	// LastScaleUpTime. Nil means no scale-down yet.
	// +optional
	LastScaleDownTime *metav1.Time `json:"lastScaleDownTime,omitempty"`

	// Conditions follow the standard Kubernetes condition pattern.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=np
// Argo CD must never prune this CRD: deleting it deletes every Machine and NodePool.
// +kubebuilder:metadata:annotations="argocd.argoproj.io/sync-options=Prune=false"
// +kubebuilder:printcolumn:name="Min",type=integer,JSONPath=`.spec.minNodes`
// +kubebuilder:printcolumn:name="Max",type=integer,JSONPath=`.spec.maxNodes`
// +kubebuilder:printcolumn:name="Total",type=integer,JSONPath=`.status.totalMachines`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyMachines`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// NodePool is the pool-level policy that groups Machines by label and bounds
// how ONP scales them. It is cluster-scoped, like Machine, so the two read
// consistently with kubectl.
type NodePool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NodePoolSpec   `json:"spec,omitempty"`
	Status NodePoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NodePoolList is a list of NodePool.
type NodePoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodePool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NodePool{}, &NodePoolList{})
}
