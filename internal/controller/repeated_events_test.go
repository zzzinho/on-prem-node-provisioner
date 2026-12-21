package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
)

// TestRepeatedEvents: after one Event has gone out, a second one is sent or
// held back. Only the same Event — object, type, reason and message — inside
// eventRepeatInterval is held back.
func TestRepeatedEvents(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	object := func(name string, uid types.UID) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: uid}}
	}
	type event struct {
		obj                        *corev1.Pod
		eventtype, reason, message string
		after                      time.Duration
	}
	first := event{object("a", "uid-a"), corev1.EventTypeWarning, "PowerOnFailed", "power-on failed: agent down", 0}
	tests := []struct {
		name     string
		second   event
		wantSent bool
	}{
		{"same Event a minute later", event{first.obj, first.eventtype, first.reason, first.message, time.Minute}, false},
		{"same Event just inside the interval", event{first.obj, first.eventtype, first.reason, first.message, eventRepeatInterval - time.Second}, false},
		{"same Event once the interval has passed", event{first.obj, first.eventtype, first.reason, first.message, eventRepeatInterval}, true},
		{"changed message", event{first.obj, first.eventtype, first.reason, "power-on failed: 401 Unauthorized", time.Second}, true},
		{"another reason", event{first.obj, first.eventtype, "PowerOnTimeout", first.message, time.Second}, true},
		{"another type", event{first.obj, corev1.EventTypeNormal, first.reason, first.message, time.Second}, true},
		{"another object", event{object("b", "uid-b"), first.eventtype, first.reason, first.message, time.Second}, true},
		{"same name, recreated", event{object("a", "uid-a2"), first.eventtype, first.reason, first.message, time.Second}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := record.NewFakeRecorder(4)
			var gate repeatedEvents
			for _, e := range []event{first, tt.second} {
				gate.Event(rec, base.Add(e.after), e.obj, e.eventtype, e.reason, e.message)
			}
			want := 1
			if tt.wantSent {
				want = 2
			}
			if got := len(rec.Events); got != want {
				t.Errorf("Events sent = %d, want %d", got, want)
			}
		})
	}
}
