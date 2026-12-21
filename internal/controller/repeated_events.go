package controller

import (
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eventRepeatInterval is how often the Event of a lasting condition goes out
// again while the condition lasts. It is the refill period of client-go's Event
// budget: the recorder's spam filter lets one source send 25 Events about an
// object and Event type, whatever their reason, and then one every five minutes
// (record.NewEventCorrelator). A condition reported once per interval takes no
// more of that budget than refills, so the Events after it still go out: the one
// that fails the Machine, or a changed message. Each send also renews the
// Event's TTL on the API server.
const eventRepeatInterval = 5 * time.Minute

// repeatedEvents holds back an Event that repeats one it sent less than
// eventRepeatInterval ago: same object, type, reason and message. Any other
// Event goes out at once. A reconciler sends through it the Events of a
// condition it finds again on every pass of a retry or poll loop; an Event that
// reports a state change goes to the recorder directly, so a change that
// happens twice is recorded twice.
//
// The zero value is ready to use. What it sent lives in process memory only:
// after a restart the first repeat goes out at once, as client-go's budget also
// starts afresh. Nothing here feeds a state decision.
type repeatedEvents struct {
	mu   sync.Mutex
	sent map[repeatKey]time.Time
}

// repeatKey identifies one Event for repeatedEvents. A recreated object has a
// new UID, so its Events are not held back by its predecessor's.
type repeatKey struct {
	uid                        types.UID
	namespace, name            string
	eventtype, reason, message string
}

// Event sends the Event to rec unless the same Event went out within
// eventRepeatInterval before now.
func (e *repeatedEvents) Event(rec record.EventRecorder, now time.Time, obj client.Object, eventtype, reason, message string) {
	key := repeatKey{obj.GetUID(), obj.GetNamespace(), obj.GetName(), eventtype, reason, message}
	if !e.claim(key, now) {
		return
	}
	rec.Event(obj, eventtype, reason, message)
}

// claim reports whether key is due to go out at now, and if so records it as
// sent. Records older than eventRepeatInterval hold nothing back, so it drops
// them on the way.
func (e *repeatedEvents) claim(key repeatKey, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, at := range e.sent {
		if now.Sub(at) >= eventRepeatInterval {
			delete(e.sent, k)
		}
	}
	if _, recent := e.sent[key]; recent {
		return false
	}
	if e.sent == nil {
		e.sent = map[repeatKey]time.Time{}
	}
	e.sent[key] = now
	return true
}
