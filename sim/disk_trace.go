package sim

import (
	"fmt"
	"strings"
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
	Seq    uint64
	Boot   uint64
	Kind   DiskTraceKind
	Path   string
	Detail string
}

func (d *Disk) recordTraceLocked(kind DiskTraceKind, p, detail string) {
	ev := DiskTraceEvent{
		Seq:    d.opSeq,
		Boot:   d.bootGen,
		Kind:   kind,
		Path:   sanitizeTraceToken(p),
		Detail: sanitizeTraceToken(detail),
	}
	if d.traceRing.push(ev, d.maxTraceEvents) {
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
	return d.traceRing.snapshot(), d.droppedTrace
}

// FormatTrace renders a deterministic, human-readable chronological summary of disk operations and faults.
func (d *Disk) FormatTrace() string {
	events, omitted := d.Trace()
	if len(events) == 0 && omitted == 0 {
		return "(empty sim disk trace)"
	}
	var b strings.Builder
	if omitted > 0 {
		fmt.Fprintf(&b, "... (%d earlier disk trace event(s) omitted)\n", omitted)
	}
	for _, ev := range events {
		fmt.Fprintf(&b, "  #%04d [boot=%d] %-9s %s", ev.Seq, ev.Boot, ev.Kind, ev.Path)
		if ev.Detail != "" {
			fmt.Fprintf(&b, " %s", ev.Detail)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}
