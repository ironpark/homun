package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TraceKind classifies an entry in Network's chronological trace.
type TraceKind string

const (
	EventSend        TraceKind = "SEND"
	EventDeliver     TraceKind = "DELIVER"
	EventDrop        TraceKind = "DROP"
	EventDropCut     TraceKind = "DROP_CUT"
	EventDropCrashed TraceKind = "DROP_CRASH"
	EventDropFull    TraceKind = "DROP_FULL"
	EventDuplicate   TraceKind = "DUP"
	EventCut         TraceKind = "CUT"
	EventHeal        TraceKind = "HEAL"
	EventDelay       TraceKind = "DELAY"
	EventCrash       TraceKind = "CRASH"
	EventRestart     TraceKind = "RESTART"
	EventAdvance     TraceKind = "ADVANCE"
)

// TraceEvent records one chronologically ordered simulation event.
type TraceEvent struct {
	At      time.Duration
	Kind    TraceKind
	ID      uint64
	DupOf   uint64
	From    NodeID
	To      NodeID
	LinkSeq uint64
	Detail  string
}

type ringBuffer[T any] struct {
	buf  []T
	head int
}

func (r *ringBuffer[T]) push(ev T, limit int) (evicted bool) {
	if len(r.buf) < limit {
		r.buf = append(r.buf, ev)
		return false
	}
	r.buf[r.head] = ev
	r.head++
	if r.head == limit {
		r.head = 0
	}
	return true
}

func (r *ringBuffer[T]) forEach(fn func(T)) {
	for _, ev := range r.buf[r.head:] {
		fn(ev)
	}
	for _, ev := range r.buf[:r.head] {
		fn(ev)
	}
}

func (r *ringBuffer[T]) snapshot() []T {
	if len(r.buf) == 0 {
		return nil
	}
	out := make([]T, len(r.buf))
	if r.head == 0 {
		copy(out, r.buf)
	} else {
		k := copy(out, r.buf[r.head:])
		copy(out[k:], r.buf[:r.head])
	}
	return out
}

type unsealedDropRing struct {
	ring ringBuffer[unsealedEvent]
	seq  uint64
}

func (n *Network[M]) appendTraceLocked(ev TraceEvent) {
	if n.traceRing.push(ev, n.maxTraceEvents) {
		n.droppedTrace++
	}
}

func (n *Network[M]) snapshotTraceLocked() []TraceEvent {
	return n.traceRing.snapshot()
}

// Trace returns a defensive copy of the retained sealed chronological trace events.
// Call Settle() first to flush newly emitted messages.
func (n *Network[M]) Trace() []TraceEvent {
	n.mu.Lock()
	out := n.snapshotTraceLocked()
	n.mu.Unlock()
	return out
}

func sanitizeTraceToken(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
				b.WriteString(`\n`)
			} else {
				b.WriteString(`\r`)
			}
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// TraceSnapshot is a serializable snapshot of a sealed Network trace (homun.trace.v1)
// consumable by external visualizers such as `homun ui`.
type TraceSnapshot struct {
	SchemaVersion int          `json:"schema_version"`
	Kind          string       `json:"kind"`
	Title         string       `json:"title,omitempty"`
	Failure       string       `json:"failure,omitempty"`
	ReplayToken   string       `json:"replay_token,omitempty"`
	Nodes         []NodeID     `json:"nodes"`
	Stats         Stats        `json:"stats"`
	Events        []TraceEvent `json:"events"`
	OmittedEvents int          `json:"omitted_events,omitempty"`
}

// TraceSnapshot returns a defensive, serializable snapshot of the sealed trace and stats.
// Call Settle() first to flush newly emitted messages.
func (n *Network[M]) TraceSnapshot() TraceSnapshot {
	n.mu.Lock()
	events := n.snapshotTraceLocked()
	dropped := n.droppedTrace
	stats := n.stats
	n.mu.Unlock()
	return TraceSnapshot{
		SchemaVersion: 1,
		Kind:          "dst",
		Nodes:         slices.Clone(n.nodes),
		Stats:         stats,
		Events:        events,
		OmittedEvents: dropped,
	}
}

// MarshalTraceJSON encodes TraceSnapshot as indented UTF-8 JSON (homun.trace.v1).
func (n *Network[M]) MarshalTraceJSON() ([]byte, error) {
	return json.MarshalIndent(n.TraceSnapshot(), "", "  ")
}

// FormatTrace renders a concise, deterministic, address-free chronological trace suitable
// for counterexample failure reports. Call Settle() first to flush newly emitted messages.
func (n *Network[M]) FormatTrace() string {
	n.mu.Lock()
	events := n.snapshotTraceLocked()
	dropped := n.droppedTrace
	n.mu.Unlock()

	var b strings.Builder
	if dropped > 0 {
		fmt.Fprintf(&b, "... (%d trace events omitted)\n", dropped)
	}
	if len(events) == 0 {
		b.WriteString("(empty network trace)")
		return b.String()
	}
	for i, ev := range events {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "+%-8s %-10s", ev.At.String(), string(ev.Kind))
		if ev.ID > 0 {
			fmt.Fprintf(&b, " #%d", ev.ID)
		}
		if ev.DupOf > 0 {
			fmt.Fprintf(&b, "(dup #%d)", ev.DupOf)
		}
		from := sanitizeTraceToken(string(ev.From))
		to := sanitizeTraceToken(string(ev.To))
		if from != "" && to != "" {
			if ev.LinkSeq > 0 {
				fmt.Fprintf(&b, " %s->%s#%d", from, to, ev.LinkSeq)
			} else {
				fmt.Fprintf(&b, " %s->%s", from, to)
			}
		} else if from != "" {
			fmt.Fprintf(&b, " %s", from)
		}
		if ev.Detail != "" {
			fmt.Fprintf(&b, " %s", sanitizeTraceToken(ev.Detail))
		}
	}
	return b.String()
}
