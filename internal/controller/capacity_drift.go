package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// This file compares a Machine's declared spec.capacity to the allocatable its
// Node reports, to warn (never correct) when the two differ (DESIGN.md 3.2).
// Each resource is compared once per time the node is up, when its value means
// something: native resources (cpu, memory, ...) as the Node turns Ready, when
// the kubelet has reported them; extended resources (nvidia.com/gpu) as the
// Machine leaves service, since a device plugin registers some time after Ready.

// allocatableNoise is how far a Node's allocatable may move between boots of the
// same machine without counting as drift. Memory moves by a few Ki: the kernel
// and firmware reserve slightly different amounts on each boot (one machine
// reported 16128660Ki, 16128668Ki and 16128672Ki). 1Mi covers that many times
// over and stays far below any kubelet reservation change. Every other resource
// must match exactly.
var allocatableNoise = corev1.ResourceList{
	corev1.ResourceMemory: resource.MustParse("1Mi"),
}

// isNativeResource reports whether name is a resource the kubelet itself reports
// (cpu, memory, ephemeral-storage, hugepages-*), as opposed to one a device
// plugin registers.
func isNativeResource(name corev1.ResourceName) bool {
	return !isExtendedResource(name)
}

// capacityDrift compares the resources of the Machine's declared spec.capacity
// that compared selects to the allocatable its backing Node reports — what the
// scheduler actually places pods against, after kubelet reservations — and
// returns a summary of every one that differs, or "" when none does or there is
// no Node to compare with.
func (r *MachineReconciler) capacityDrift(ctx context.Context, m *v1alpha1.Machine, compared func(corev1.ResourceName) bool) (string, error) {
	declared := corev1.ResourceList{}
	for name, q := range m.Spec.Capacity {
		if compared(name) {
			declared[name] = q
		}
	}
	if len(declared) == 0 || m.Spec.NodeName == "" {
		return "", nil
	}
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: m.Spec.NodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get node %q for capacity drift: %w", m.Spec.NodeName, err)
	}
	return allocatableDrift(declared, node.Status.Allocatable), nil
}

// allocatableDrift lists, sorted, each declared resource that allocatable does
// not match (see sameAllocatable) as "<name> declared <q>, Node reports <q>", or
// "" when all match. The text depends only on the two lists, so the same drift
// gives the same Event message and the recorder folds repeats into one Event.
func allocatableDrift(declared, allocatable corev1.ResourceList) string {
	var diffs []string
	for name, want := range declared {
		got, ok := allocatable[name]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("%s declared %s, Node reports none", name, want.String()))
			continue
		}
		if !sameAllocatable(name, want, got) {
			diffs = append(diffs, fmt.Sprintf("%s declared %s, Node reports %s", name, want.String(), got.String()))
		}
	}
	sort.Strings(diffs)
	return strings.Join(diffs, "; ")
}

// sameAllocatable reports whether a Node reporting got of resource name matches a
// declared want: they differ by no more than that resource's allocatableNoise.
func sameAllocatable(name corev1.ResourceName, want, got resource.Quantity) bool {
	diff := want.DeepCopy()
	diff.Sub(got)
	if diff.Sign() < 0 {
		diff.Neg()
	}
	return diff.Cmp(allocatableNoise[name]) <= 0
}
