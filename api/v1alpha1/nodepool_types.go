package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NodePoolSpec is the desired state of a NodePool: the policy that groups a set
// of Machines (by label) and bounds how ONP scales them.
// +kubebuilder:validation:XValidation:rule="!has(self.maxNodes) || self.minNodes <= self.maxNodes",message="minNodes must not exceed maxNodes"
type NodePoolSpec struct {
	// MinNodes is the floor of nodes ONP keeps powered on for this pool:
	// automatic scale-down never powers off a member that would take the pool
	// below it.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinNodes int32 `json:"minNodes"`

	// MaxNodes caps how many nodes the pool may have powered on. A nil pointer
	// means unbounded. Scale-up does not wake a member once the cap is reached.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxNodes *int32 `json:"maxNodes,omitempty"`

	// MachineSelector selects the Machines that belong to this pool by label.
	// Label selection (rather than ownerReference) lets operators register
	// Machines first and group them later with a one-line label edit; the cost
	// is that a Machine can match two pools, which the controller reports as a
	// PoolConflict warning event.
	// +kubebuilder:validation:Required
	MachineSelector metav1.LabelSelector `json:"machineSelector"`

	// Template holds the labels and taints applied to a Node once its Machine
	// becomes Ready. Scale-up fit simulation also reads them for members that are
	// powered off.
	// +optional
	Template NodePoolTemplate `json:"template,omitempty"`

	// Disruption configures when ONP scales the pool down.
	// +optional
	Disruption DisruptionSpec `json:"disruption,omitempty"`

	// Cooldown rate-limits scale decisions.
	// +optional
	Cooldown CooldownSpec `json:"cooldown,omitempty"`

	// Drain configures how nodes are drained before power-off.
	// +optional
	Drain DrainSpec `json:"drain,omitempty"`

	// NodeRetention decides what happens to a member's Node object once ONP has
	// powered the Machine off. Retain (the default) keeps it, NotReady. Delete
	// removes it, so a powered-off node and its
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
// becomes Ready. It is merged with Machine.spec.labels.
type NodePoolTemplate struct {
	// Labels are merged onto the backing Node.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are applied to the backing Node. Each needs a key and one of the
	// three effects Kubernetes accepts; the Node update is refused otherwise.
	// +kubebuilder:validation:items:XValidation:rule="self.key != ''",message="a taint key must not be empty"
	// +kubebuilder:validation:items:XValidation:rule="self.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute']",message="a taint effect must be NoSchedule, PreferNoSchedule or NoExecute"
	// +optional
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// ConsolidationPolicyWhenEmpty is the only supported disruption policy: a node
// may be disrupted (drained and powered off) only once it is empty of evictable
// workload. Further policies are added as enum values, not a schema break.
const ConsolidationPolicyWhenEmpty = "WhenEmpty"

// DisruptionSpec configures scale-down policy.
type DisruptionSpec struct {
	// ConsolidationPolicy selects when a node may be disrupted. Only WhenEmpty is
	// supported.
	// +kubebuilder:validation:Enum=WhenEmpty
	// +optional
	ConsolidationPolicy string `json:"consolidationPolicy,omitempty"`

	// ConsolidateAfter is how long a node must stay continuously empty before ONP
	// drains and powers it off. A nil pointer disables automatic scale-down for the
	// pool even when consolidationPolicy is WhenEmpty: ONP will not power a node off
	// without an explicit delay, so an operator never loses an idle node by leaving
	// this unset. 0 means drain as soon as the node is observed empty. Written as
	// a Go duration: "90s", "1h30m", "1.5h" or "0"; units are ns, us, ms, s, m and
	// h, and a day or a space ("5 minutes") is not accepted. It must not be
	// negative.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^[+]?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|[µμ]s|ms|s|m|h))+)$`
	// +optional
	ConsolidateAfter *metav1.Duration `json:"consolidateAfter,omitempty"`

	// MaxConcurrent caps how many of the pool's nodes ONP may have draining (or
	// already powering off) at once, so a wave of idle nodes is retired one or a
	// few at a time rather than all together. It defaults to 1: serial scale-down
	// is the least surprising, safest behavior, and an operator opts into more
	// disruption explicitly. A nil pointer is read as 1 by the controller.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MaxConcurrent *int32 `json:"maxConcurrent,omitempty"`
}

// CooldownSpec rate-limits scale decisions.
type CooldownSpec struct {
	// ScaleUp is the minimum interval between wake decisions. A Go duration
	// ("30s", "1h30m", "0"; no day unit or space) that is not negative.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^[+]?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|[µμ]s|ms|s|m|h))+)$`
	// +optional
	ScaleUp *metav1.Duration `json:"scaleUp,omitempty"`

	// ScaleDown is the minimum interval between power-off decisions. A Go
	// duration ("5m", "1h30m", "0"; no day unit or space) that is not negative.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^[+]?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|[µμ]s|ms|s|m|h))+)$`
	// +optional
	ScaleDown *metav1.Duration `json:"scaleDown,omitempty"`
}

// DrainSpec configures how a node is drained before power-off.
type DrainSpec struct {
	// TimeoutSeconds bounds how long a drain may run before it stops. A nil
	// pointer means the controller default (300s). It must be at least 20: a drain
	// waits 10 seconds after the cordon for the scheduler to see it before it
	// judges the node empty, and then checks every 10 seconds, so a shorter
	// timeout can fail even an empty node. Leave more room for real evictions.
	// +kubebuilder:validation:Minimum=20
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// Force, when true, lets a drain an operator asked for evict the Pods an
	// unforced one skips: do-not-disrupt Pods, and Pods without a controller, which
	// nothing creates again. Eviction still goes through the Eviction API, so a
	// PodDisruptionBudget is honored even under force; ONP never deletes a
	// PDB-blocked Pod. It defaults to false: disrupting such workloads without an
	// explicit opt-in is the "silently lose data" default ONP refuses to ship.
	// Automatic scale-down evicts nothing either way.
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
// Argo CD must never prune this CRD: deleting it deletes every NodePool.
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
