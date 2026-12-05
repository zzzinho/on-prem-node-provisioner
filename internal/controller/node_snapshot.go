package controller

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// This file converts between a Node and the snapshot ONP keeps of it in
// Machine.status.lastNode once the Node is deleted (nodeRetention: Delete).

// snapshotNode records what the scale-up fit reads from a Node: its labels, the
// taints that outlive a reboot, its allocatable, and the requests of its
// DaemonSet pods.
func snapshotNode(node *corev1.Node, daemonSets corev1.ResourceList, at metav1.Time) *v1alpha1.NodeSnapshot {
	return &v1alpha1.NodeSnapshot{
		Time:              at,
		Labels:            node.Labels,
		Taints:            persistentTaints(node.Spec.Taints),
		Allocatable:       node.Status.Allocatable.DeepCopy(),
		DaemonSetRequests: daemonSets.DeepCopy(),
	}
}

// standInNode returns the Node a Machine's snapshot describes, to stand in for a
// deleted Node in the fit, and the bound requests to subtract with it; with no
// snapshot it returns nil and bound unchanged. The snapshot's DaemonSet requests
// come back with the node, so they count as bound. Until pod garbage collection
// removes the deleted Node's pods, those same DaemonSet pods are still in bound,
// so each resource takes the larger of the two rather than their sum.
func standInNode(m *v1alpha1.Machine, bound corev1.ResourceList) (*corev1.Node, corev1.ResourceList) {
	snap := m.Status.LastNode
	if snap == nil {
		return nil, bound
	}
	out := bound.DeepCopy()
	if out == nil {
		out = corev1.ResourceList{}
	}
	for name, q := range snap.DaemonSetRequests {
		if cur, ok := out[name]; !ok || q.Cmp(cur) > 0 {
			out[name] = q.DeepCopy()
		}
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: m.Spec.NodeName, Labels: snap.Labels},
		Spec:       corev1.NodeSpec{Taints: snap.Taints},
		Status:     corev1.NodeStatus{Allocatable: snap.Allocatable},
	}, out
}
