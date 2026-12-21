package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// Memory one GPU machine reported as allocatable on four boots of the same
// kernel: it moves by a few Ki. On every one of those boots the device plugin
// registered nvidia.com/gpu 30 to 90 seconds after the Node turned Ready.
const (
	bootMemoryLow  = "16128660Ki"
	bootMemoryMid  = "16128668Ki"
	bootMemoryHigh = "16128672Ki"
)

// gpuCapacity is a Machine's declared capacity: 12 cores, mem memory, gpu GPUs.
func gpuCapacity(mem, gpu string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resourceQty("12"),
		corev1.ResourceMemory: resourceQty(mem),
		"nvidia.com/gpu":      resourceQty(gpu),
	}
}

// capacityDriftEvent returns the CapacityDrift Event among events, or "".
func capacityDriftEvent(events []string) string {
	for _, e := range events {
		if strings.Contains(e, reasonCapacityDrift) {
			return e
		}
	}
	return ""
}

// TestCapacityDriftAtReady: as a woken Node turns Ready, ONP compares the native
// resources (cpu, memory, ...) the Machine declares to the Node's allocatable
// and warns on a real difference. Memory moving by a few Ki between boots, and a
// GPU its device plugin has not registered yet, are not drift.
func TestCapacityDriftAtReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		declared    corev1.ResourceList
		allocatable corev1.ResourceList
		want        string // text the CapacityDrift Event names; "" = no CapacityDrift Event
	}{
		{
			name:        "memory and GPU as declared, plugin registered: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryMid, "1"),
		},
		{
			name:        "memory a few Ki above the declared value on another boot: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryHigh, "1"),
		},
		{
			name:        "memory a few Ki below the declared value on another boot: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryLow, "1"),
		},
		{
			name:        "GPU reported 0 because its device plugin has not registered yet: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryMid, "0"),
		},
		{
			name:     "GPU not listed yet because its device plugin has not registered: no warning",
			declared: gpuCapacity(bootMemoryMid, "1"),
			allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resourceQty("12"),
				corev1.ResourceMemory: resourceQty(bootMemoryMid),
			},
		},
		{
			name:        "a real boot, memory a few Ki off and GPU not registered yet: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryHigh, "0"),
		},
		{
			name:        "memory declared in Mi, under 1Mi from what every boot reports: no warning",
			declared:    gpuCapacity("15750Mi", "1"),
			allocatable: gpuCapacity(bootMemoryHigh, "1"),
		},
		{
			name:        "memory exactly 1Mi from the Node: no warning",
			declared:    gpuCapacity("16128668Ki", "1"),
			allocatable: gpuCapacity("16127644Ki", "1"),
		},
		{
			name:        "memory 1Mi and 1Ki from the Node: warns",
			declared:    gpuCapacity("16128668Ki", "1"),
			allocatable: gpuCapacity("16127643Ki", "1"),
			want:        "memory declared 16128668Ki, Node reports 16127643Ki",
		},
		{
			name:        "15Gi declared against 2.5% more reported: warns",
			declared:    gpuCapacity("15Gi", "1"),
			allocatable: gpuCapacity(bootMemoryMid, "1"),
			want:        "memory declared 15Gi, Node reports " + bootMemoryMid,
		},
		{
			name: "4 cores and 8Gi declared against 20 cores and 62Gi: warns for both",
			declared: corev1.ResourceList{
				corev1.ResourceCPU:    resourceQty("4"),
				corev1.ResourceMemory: resourceQty("8Gi"),
			},
			allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resourceQty("20"),
				corev1.ResourceMemory: resourceQty("62Gi"),
			},
			want: "cpu declared 4, Node reports 20; memory declared 8Gi, Node reports 62Gi",
		},
		{
			name:        "cpu one millicore off: warns, cpu has no noise allowance",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: corev1.ResourceList{corev1.ResourceCPU: resourceQty("11999m"), corev1.ResourceMemory: resourceQty(bootMemoryMid)},
			want:        "cpu declared 12, Node reports 11999m",
		},
		{
			name:        "declared native resource the Node does not report: warns",
			declared:    corev1.ResourceList{corev1.ResourceCPU: resourceQty("12"), corev1.ResourceEphemeralStorage: resourceQty("100Gi")},
			allocatable: corev1.ResourceList{corev1.ResourceCPU: resourceQty("12")},
			want:        "ephemeral-storage declared 100Gi, Node reports none",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := machine(v1alpha1.MachineStateBooting, map[string]string{
				v1alpha1.AnnotationWakeNow: v1alpha1.AnnotationWakeNowValue,
			})
			m.Spec.Capacity = tc.declared
			start := metav1.Now()
			m.Status.BootStartTime = &start
			node := readyNode("node-a")
			node.Status.Allocatable = tc.allocatable
			f := newFixture(t, m, node)

			f.reconcile(t)

			if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateReady {
				t.Fatalf("state = %q, want Ready", got)
			}
			got := capacityDriftEvent(f.events(t))
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("CapacityDrift Event = %q, want one naming %q (none if empty)", got, tc.want)
			}
		})
	}
}

// TestCapacityDriftAtDrainStart: a declared extended resource (nvidia.com/gpu) is
// compared as the Machine leaves service, Ready -> Draining. By then its device
// plugin has had the whole time the node was up to register, so a GPU still
// missing is a real difference: the fit wakes this Machine for GPU pods on the
// strength of its declaration. Native resources were compared at Ready and are
// not reported again.
func TestCapacityDriftAtDrainStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		declared    corev1.ResourceList
		allocatable corev1.ResourceList
		want        string // text the CapacityDrift Event names; "" = no CapacityDrift Event
	}{
		{
			name:        "GPU registered as declared: no warning",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryMid, "1"),
		},
		{
			name: "native drift was reported at Ready, not again here: no warning",
			declared: corev1.ResourceList{
				corev1.ResourceCPU: resourceQty("4"),
				"nvidia.com/gpu":   resourceQty("1"),
			},
			allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resourceQty("20"),
				"nvidia.com/gpu":   resourceQty("1"),
			},
		},
		{
			name:        "GPU still 0 when the node leaves service: warns",
			declared:    gpuCapacity(bootMemoryMid, "1"),
			allocatable: gpuCapacity(bootMemoryMid, "0"),
			want:        "nvidia.com/gpu declared 1, Node reports 0",
		},
		{
			name:     "GPU never listed while the node was up: warns",
			declared: gpuCapacity(bootMemoryMid, "1"),
			allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resourceQty("12"),
				corev1.ResourceMemory: resourceQty(bootMemoryMid),
			},
			want: "nvidia.com/gpu declared 1, Node reports none",
		},
		{
			name:        "fewer GPUs registered than declared: warns",
			declared:    gpuCapacity(bootMemoryMid, "2"),
			allocatable: gpuCapacity(bootMemoryMid, "1"),
			want:        "nvidia.com/gpu declared 2, Node reports 1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := machine(v1alpha1.MachineStateReady, map[string]string{
				v1alpha1.AnnotationDrainNow: v1alpha1.AnnotationDrainNowValue,
			})
			m.Spec.Capacity = tc.declared
			node := readyNode("node-a")
			node.Status.Allocatable = tc.allocatable
			f := newFixture(t, m, node)

			f.reconcile(t)

			if got := f.getMachine(t).Status.State; got != v1alpha1.MachineStateDraining {
				t.Fatalf("state = %q, want Draining", got)
			}
			got := capacityDriftEvent(f.events(t))
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("CapacityDrift Event = %q, want one naming %q (none if empty)", got, tc.want)
			}
		})
	}
}
