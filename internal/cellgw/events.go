package cellgw

import (
	"fmt"
	"sync"
	"time"
)

// Event is one entry of the child's recent-events ring: a refusal, a
// dial failure, a probe fallback — the moments that used to exist
// only as log.Printf lines in a subprocess log nobody can read from
// the panel (v0.25.10). The status report ships the ring verbatim
// and the card renders it, so "the connection died somewhere" becomes
// "it died HERE, for THIS reason" without shell access to the node.
type Event struct {
	Time int64  `json:"ts"` // unix seconds
	Text string `json:"text"`
}

// eventLogCapacity bounds the ring. Ten is deliberate: enough to see
// a pattern (three probe failures then the fallback), small enough
// that the status report stays tiny.
const eventLogCapacity = 10

// eventTextMax truncates one event's text. Reasons carry a target, an
// exit kind and a raw error; 300 bytes fits that with room to spare
// while keeping a pathological error string from bloating the report.
const eventTextMax = 300

// EventLog is a concurrency-safe ring of the most recent events,
// oldest first. The zero value is NOT usable (capacity unset); build
// with NewEventLog. All methods are nil-receiver safe so a component
// that was never wired an EventLog degrades to silence, not a panic.
type EventLog struct {
	mu  sync.Mutex
	buf []Event
}

// NewEventLog returns an empty ring holding the last eventLogCapacity
// events.
func NewEventLog() *EventLog { return &EventLog{} }

// Add records one event, formatted like fmt.Sprintf. Only refusal /
// failure / fallback call sites use it — never the happy path, or
// the ring would churn past the events that matter.
func (l *EventLog) Add(format string, args ...any) {
	if l == nil {
		return
	}
	text := truncateReason(fmt.Sprintf(format, args...))
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, Event{Time: time.Now().Unix(), Text: text})
	if len(l.buf) > eventLogCapacity {
		l.buf = append([]Event(nil), l.buf[len(l.buf)-eventLogCapacity:]...)
	}
}

// Snapshot returns a copy of the ring, oldest first.
func (l *EventLog) Snapshot() []Event {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buf) == 0 {
		return nil
	}
	return append([]Event(nil), l.buf...)
}

// truncateReason caps a stored reason/event string at eventTextMax
// bytes, cutting on a rune boundary so the panel never renders a
// split UTF-8 sequence.
func truncateReason(s string) string {
	if len(s) <= eventTextMax {
		return s
	}
	cut := eventTextMax
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
