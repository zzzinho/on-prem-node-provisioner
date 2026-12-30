package controller

import (
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"

	"github.com/zzzinho/on-prem-node-provisioner/api/v1alpha1"
)

// LogMachineEvents returns a recorder that also logs the Events of Machines. The API
// server drops an Event after its --event-ttl (an hour by default), and the log then is
// the only record of when and why a node was powered on or off.
func LogMachineEvents(rec record.EventRecorder, log logr.Logger) record.EventRecorder {
	return machineEventLog{EventRecorder: rec, log: log}
}

type machineEventLog struct {
	record.EventRecorder
	log logr.Logger
}

func (l machineEventLog) Event(obj runtime.Object, eventtype, reason, message string) {
	l.EventRecorder.Event(obj, eventtype, reason, message)
	if m, ok := obj.(*v1alpha1.Machine); ok {
		l.log.Info(message, "machine", m.Name, "state", m.Status.State, "type", eventtype, "reason", reason)
	}
}

func (l machineEventLog) Eventf(obj runtime.Object, eventtype, reason, messageFmt string, args ...any) {
	l.Event(obj, eventtype, reason, fmt.Sprintf(messageFmt, args...))
}
