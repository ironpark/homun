package sim

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

// DiskTraceKind classifies an entry in Disk's chronological logical trace.
type DiskTraceKind string

const (
	DiskEventCreate    DiskTraceKind = "CREATE"
	DiskEventMkdir     DiskTraceKind = "MKDIR"
	DiskEventWrite     DiskTraceKind = "WRITE"
	DiskEventTruncate  DiskTraceKind = "TRUNCATE"
	DiskEventRemove    DiskTraceKind = "REMOVE"
	DiskEventRename    DiskTraceKind = "RENAME"
	DiskEventSync      DiskTraceKind = "SYNC"
	DiskEventDirSync   DiskTraceKind = "DIRSYNC"
	DiskEventSyncAll   DiskTraceKind = "SYNCALL"
	DiskEventPowerLoss DiskTraceKind = "POWERLOSS"
	DiskEventReboot    DiskTraceKind = "REBOOT"
	DiskEventCorrupt   DiskTraceKind = "CORRUPT"
	DiskEventFault     DiskTraceKind = "FAULT"
	DiskEventError     DiskTraceKind = "ERROR"
)

// DiskStats summarizes activity and fault counters for t.Cover / t.TargetNamed.
type DiskStats struct {
	Reads           int
	Writes          int
	Syncs           int
	DirSyncs        int
	BytesWritten    int64
	PowerLosses     int
	TornWrites      int
	InjectedErrors  int
	Corruptions     int
	DroppedDirtyOps int
	NoOps           int
}

// DiskTraceEvent records a single deterministic logical disk operation or fault event.
type DiskTraceEvent struct {
	Seq      uint64
	Boot     uint64
	At       time.Duration
	Kind     DiskTraceKind
	Path     string
	Detail   string
	Location string `json:"location,omitempty"` // Go call site when HOMUN_TRACE_JSON was enabled at construction.
}

// DiskTraceSnapshot is the JSON-serializable homun.trace.v1 disk section included in
// kind="bundle" traces consumed by `homun ui`.
type DiskTraceSnapshot struct {
	Node          string           `json:"node"`
	SectorSize    int              `json:"sector_size"`
	HasClock      bool             `json:"has_clock,omitempty"`
	Stats         DiskStats        `json:"stats"`
	Events        []DiskTraceEvent `json:"events"`
	OmittedEvents int              `json:"omitted_events,omitempty"`
}

func (d *Disk) recordTraceLocked(kind DiskTraceKind, p, detail string) {
	var at time.Duration
	if d.clock != nil {
		at = d.clock()
	}
	ev := DiskTraceEvent{
		Location: d.traceSites.Location(),
		Seq:      d.opSeq,
		Boot:     d.bootGen,
		At:       at,
		Kind:     kind,
		Path:     sanitizeTraceToken(p),
		Detail:   sanitizeTraceToken(detail),
	}
	if d.traceRing.Push(ev, d.maxTraceEvents) {
		d.droppedTrace++
	}
}

// Stats returns a snapshot of Disk activity and fault counters.
func (d *Disk) Stats() DiskStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats
}

func (d *Disk) recordNoOp() {
	d.mu.Lock()
	d.stats.NoOps++
	d.mu.Unlock()
}

// Trace returns a defensive chronological snapshot of retained DiskTraceEvents and the count
// of earlier events omitted due to MaxTraceEvents ring rollover.
func (d *Disk) Trace() (events []DiskTraceEvent, omitted int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.traceRing.Snapshot(), d.droppedTrace
}

// TraceSnapshot returns a defensive, JSON-serializable snapshot of this Disk's trace and stats
// under a single lock (safe to call lazily after synctest bubble exit; never invokes Clock).
func (d *Disk) TraceSnapshot(node string) DiskTraceSnapshot {
	if node == "" {
		node = "disk"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return DiskTraceSnapshot{
		Node:          sanitizeTraceToken(node),
		SectorSize:    d.sectorSize,
		HasClock:      d.clock != nil,
		Stats:         d.stats,
		Events:        d.traceRing.Snapshot(),
		OmittedEvents: d.droppedTrace,
	}
}

// AttachTrace registers a lazy JSON trace section ("disk:<node>") on t for this Disk.
// When HOMUN_TRACE_JSON is set, homun emits a homun.trace.v1 kind="bundle" file containing
// this disk section alongside any attached sim.Network and stateful.History traces so `homun ui`
// can inspect all layers together.
func (d *Disk) AttachTrace(t *homun.T, node string) {
	if t == nil || d == nil {
		return
	}
	if node == "" {
		node = "disk"
	}
	key := "disk:" + node
	renderJSON := func(_, _, _ string) ([]byte, error) {
		return json.Marshal(d.TraceSnapshot(node))
	}
	if tape.AttachTraceSection != nil {
		tape.AttachTraceSection(t, key, renderJSON)
	}
}

// FormatTrace renders a deterministic, human-readable chronological summary of disk operations and faults.
func (d *Disk) FormatTrace() string {
	d.mu.Lock()
	events := d.traceRing.Snapshot()
	omitted := d.droppedTrace
	hasClock := d.clock != nil
	d.mu.Unlock()

	if len(events) == 0 && omitted == 0 {
		return "(empty sim disk trace)"
	}
	var b strings.Builder
	if omitted > 0 {
		fmt.Fprintf(&b, "... (%d earlier disk trace event(s) omitted)\n", omitted)
	}
	for _, ev := range events {
		if hasClock {
			fmt.Fprintf(&b, "  #%04d [boot=%d +%s] %-9s %s", ev.Seq, ev.Boot, ev.At, ev.Kind, ev.Path)
		} else {
			fmt.Fprintf(&b, "  #%04d [boot=%d] %-9s %s", ev.Seq, ev.Boot, ev.Kind, ev.Path)
		}
		if ev.Detail != "" {
			fmt.Fprintf(&b, " %s", ev.Detail)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
