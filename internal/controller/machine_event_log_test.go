package controller

import (
	"slices"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

func TestLogMachineEvents(t *testing.T) {
	var logged []string
	events := record.NewFakeRecorder(2)
	rec := LogMachineEvents(events, funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))

	rec.Eventf(machine(v1alpha1.MachineStateReady, nil), corev1.EventTypeNormal, reasonReady, "Node %q is Ready", "node-a")
	rec.Event(&corev1.Pod{}, corev1.EventTypeNormal, reasonScaleUp, "waking a machine")

	if want := []string{`"level"=0 "msg"="Node \"node-a\" is Ready" "machine"="node-a" "state"="Ready" "type"="Normal" "reason"="Ready"`}; !slices.Equal(logged, want) {
		t.Errorf("logged = %q, want only the Machine's Event: %q", logged, want)
	}
	if got := drainEvents(events); len(got) != 2 {
		t.Errorf("recorded %q, want both Events", got)
	}
}
