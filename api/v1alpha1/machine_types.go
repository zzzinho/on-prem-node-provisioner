package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MachineSpec is the desired state of a Machine: the identity and power
// metadata an operator supplies for one physical, ONP-managed node.
type MachineSpec struct {
	// NodeName is the name of the Node this Machine maps to. It is expected to
	// equal metadata.name; the field is explicit so the mapping can be relaxed
	// without a schema change. It is immutable: every state the
	// controller and the shutdown-agent act on (a drain, a power-off) is tied to
	// this node, so retargeting a Machine mid-lifecycle would power off a node that
	// was never drained. Point a Machine at another node by recreating it. It must
	// not be empty: every reconcile reads the backing Node by this name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeName is immutable"
	NodeName string `json:"nodeName"`

	// Capacity is the node's resource capacity used for fit checks while the
	// node is powered off. It is the source of truth precisely because the
	// kubelet-reported Node.Status.Capacity is stale or empty when off. A quantity
	// must not be negative. At most 64 resources may be listed: the negativity
	// rule loops over them, and the API server rejects a CRD whose looping rule
	// has no bound on its cost. A node declares a handful (cpu, memory, pods,
	// hugepages, a few devices), so 64 leaves room.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="self.all(k, type(self[k]) == int ? self[k] >= 0 : !self[k].startsWith('-'))",message="a capacity quantity must not be negative"
	// +optional
	Capacity corev1.ResourceList `json:"capacity,omitempty"`

	// Labels are merged with NodePool.template labels and applied to the Node
	// once it becomes Ready.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Power selects and configures how this node is powered on.
	// +kubebuilder:validation:Required
	Power PowerSpec `json:"power"`

	// Shutdown selects how this node is powered off. The only provider is agent.
	// +optional
	Shutdown *ShutdownSpec `json:"shutdown,omitempty"`
}

// PowerSpec is a discriminated union of power-on providers, keyed by Provider.
// Exactly one provider-specific block is expected to be set for the selected
// Provider; adding a new provider means adding a new field, not editing the
// existing ones.
//
// Each provider contributes one XValidation line requiring its block, so a new
// provider adds a line here and leaves the existing ones alone.
// +kubebuilder:validation:XValidation:rule="self.provider != 'wol' || has(self.wol)",message="power.wol is required when provider is wol",fieldPath=".wol"
type PowerSpec struct {
	// Provider names the power-on mechanism. Only wol is supported.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=wol
	Provider string `json:"provider"`

	// WoL holds Wake-on-LAN configuration; set when Provider is wol.
	// +optional
	WoL *WoLConfig `json:"wol,omitempty"`
}

// WoLConfig configures the Wake-on-LAN power-on path.
type WoLConfig struct {
	// MacAddress is the target NIC's MAC, e.g. "aa:bb:cc:dd:ee:ff" — six octets,
	// all separated by ':' or all by '-'. A mix of the two is rejected, as the
	// agent's parser does.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^(([0-9A-Fa-f]{2}:){5}|([0-9A-Fa-f]{2}-){5})[0-9A-Fa-f]{2}$`
	MacAddress string `json:"macAddress"`

	// BroadcastAddress is the L2 broadcast destination for the magic packet: an
	// IPv4 address such as "192.168.1.255", optionally with a UDP port
	// ("192.168.1.255:7", 1-65535; the default port is 9). When empty the agent falls back
	// to 255.255.255.255. IPv6 and host names are not accepted.
	// +kubebuilder:validation:Pattern=`^(((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?)?$`
	// +optional
	BroadcastAddress string `json:"broadcastAddress,omitempty"`
}

// ShutdownProviderAgent is the only shutdown provider: the onp-shutdown-agent
// DaemonSet runs systemctl poweroff on the node. Further providers (e.g. a
// hard-cut power provider) are added as enum values, not a schema break.
const ShutdownProviderAgent = "agent"

// ShutdownSpec selects how a node is powered off. The provider field exists so
// the union can grow (e.g. a hard-cut power provider) without a schema break.
type ShutdownSpec struct {
	// Provider names the shutdown mechanism. Only agent is supported.
	// +kubebuilder:validation:Enum=agent
	// +kubebuilder:default=agent
	// +optional
	Provider string `json:"provider,omitempty"`
}

// MachineState is the lifecycle state of a Machine and the single source of
// truth coordinating the controller and the agents.
type MachineState string

const (
	// MachineStateOff means the node is powered off (or not yet observed up).
	MachineStateOff MachineState = "Off"
	// MachineStateBooting means a power-on was issued and the node is expected
	// to come up; the controller is waiting for the Node to report Ready.
	MachineStateBooting MachineState = "Booting"
	// MachineStateReady means the backing Node is Ready and schedulable.
	MachineStateReady MachineState = "Ready"
	// MachineStateDraining means the node is being cordoned and drained.
	MachineStateDraining MachineState = "Draining"
	// MachineStateShuttingDown means drain finished and a power-off is in flight.
	MachineStateShuttingDown MachineState = "ShuttingDown"
	// MachineStateFailed means an operation did not complete unambiguously;
	// any ambiguous outcome lands here rather than silently succeeding.
	MachineStateFailed MachineState = "Failed"
)

// MachineStatus is the observed state of a Machine.
type MachineStatus struct {
	// State is the current lifecycle state.
	// +kubebuilder:validation:Enum=Off;Booting;Ready;Draining;ShuttingDown;Failed
	// +optional
	State MachineState `json:"state,omitempty"`

	// BootStartTime is when the controller issued the power-on that moved this
	// Machine into Booting. It is the source of truth for the boot-timeout
	// check: keeping it as an explicit field (rather than reading a Condition's
	// lastTransitionTime) makes the timeout independent of unrelated condition
	// updates and keeps reconcile idempotent across controller restarts.
	// +optional
	BootStartTime *metav1.Time `json:"bootStartTime,omitempty"`

	// DrainStartTime is when the controller moved this Machine into Draining. It
	// is the source of truth for the drain-timeout check, for the same reasons as
	// BootStartTime: an explicit field (rather than a Condition's
	// lastTransitionTime) keeps the timeout independent of unrelated condition
	// updates and keeps reconcile idempotent across controller restarts.
	// +optional
	DrainStartTime *metav1.Time `json:"drainStartTime,omitempty"`

	// EmptySince is when the scale-down path first observed this Machine's backing
	// Node to be empty — carrying no evictable (non-DaemonSet, non-mirror, running)
	// pods. It anchors the disruption.consolidateAfter timer: the Node must stay
	// empty from this instant for that whole duration before ONP drains it. It is
	// cleared the moment the Node is no longer empty or the Machine leaves Ready,
	// so a node that briefly empties — or is later re-woken — starts a fresh timer
	// rather than draining on a stale observation. Like BootStartTime and
	// DrainStartTime it is an explicit field, not a Condition timestamp, to keep
	// the timer independent of unrelated status churn and idempotent across
	// controller restarts.
	// +optional
	EmptySince *metav1.Time `json:"emptySince,omitempty"`

	// ShutdownStartTime is when the controller moved this Machine into ShuttingDown.
	// It is the source of truth for the shutdown-timeout check: if the backing Node
	// has not gone NotReady within that budget, the power-off did not take effect
	// (e.g. the agent never ran, or the board powered itself back on) and the
	// Machine is failed rather than polling forever. It is an explicit field, not a
	// Condition timestamp, for the same idempotency reasons as BootStartTime and
	// DrainStartTime.
	// +optional
	ShutdownStartTime *metav1.Time `json:"shutdownStartTime,omitempty"`

	// NotReadySince is when the controller first observed a Ready Machine's backing
	// Node go NotReady without ONP having initiated a drain — an external power-off
	// or node loss. It anchors a grace window: only if the Node stays NotReady for
	// that whole window does the Machine fall back to Off (whence scale-up can wake
	// it again), so a brief kubelet blip does not flap the Machine. It is cleared
	// the moment the Node is Ready again. Like EmptySince it is an explicit field,
	// not a Condition timestamp, to keep the timer independent of status churn and
	// idempotent across controller restarts.
	// +optional
	NotReadySince *metav1.Time `json:"notReadySince,omitempty"`

	// PowerOffTime is when the controller confirmed ONP's own power-off — the
	// ShuttingDown -> Off transition, on seeing the Node go NotReady. It is the
	// anchor nodeRetention: Delete judges the Node by: a Node created, or
	// heartbeated by its kubelet, after this instant means the host was switched
	// on again (by hand), so its Node is not deleted. By then the kubelet has
	// stopped, so its last status update precedes this. It is cleared when the
	// Machine is next Ready. Like the other timestamps it is an explicit field,
	// not a Condition's lastTransitionTime, which only moves when the condition's
	// status changes.
	// +optional
	PowerOffTime *metav1.Time `json:"powerOffTime,omitempty"`

	// LastNode is what the backing Node looked like just before ONP deleted it
	// (NodePool nodeRetention: Delete). While the Node is gone, the scale-up fit
	// reads it in the Node's place, so the labels, taints and allocatable the
	// kubelet and node-feature discovery bring back on boot still count. A Node
	// that exists always wins over it. It is never written back onto a Node.
	// +optional
	LastNode *NodeSnapshot `json:"lastNode,omitempty"`

	// Conditions follow the standard Kubernetes condition pattern.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// NodeSnapshot records the parts of a Node the scale-up fit needs, taken just
// before ONP deletes the Node of a powered-off Machine.
type NodeSnapshot struct {
	// Time is when the snapshot was taken.
	Time metav1.Time `json:"time"`

	// Labels are the Node's labels.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are the Node's taints that outlive a reboot: the
	// node.kubernetes.io/* lifecycle taints are left out.
	// +optional
	Taints []corev1.Taint `json:"taints,omitempty"`

	// Allocatable is the allocatable the Node last reported.
	// +optional
	Allocatable corev1.ResourceList `json:"allocatable,omitempty"`

	// DaemonSetRequests sums the requests of the DaemonSet pods bound to the Node.
	// Pod garbage collection removes them with the Node, and the DaemonSet puts
	// them back once the node boots, so the fit still subtracts them.
	// +optional
	DaemonSetRequests corev1.ResourceList `json:"daemonSetRequests,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mc
// Argo CD must never prune this CRD: deleting it deletes every Machine.
// +kubebuilder:metadata:annotations="argocd.argoproj.io/sync-options=Prune=false"
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="MAC",type=string,priority=1,JSONPath=`.spec.power.wol.macAddress`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Machine is an individual physical, ONP-managed node: its identity and the
// metadata ONP needs to power it on and off.
type Machine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MachineSpec   `json:"spec,omitempty"`
	Status MachineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MachineList is a list of Machine.
type MachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Machine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Machine{}, &MachineList{})
}
