// Package goregistry provides a 100%-stdlib, zero-unsafe goroutine-ID and synctest-bubble-ID
// registry shared internally by github.com/ironpark/homun/sched and per-goroutine sim.NodeEnv
// bindings.
//
// The scheduler map (schedEntries) and the node-environment map (nodeEntries) are completely
// independent with separate atomic active counters so sched's hot unbound path and sim's
// per-node routing never contend or cross-interfere.
//
// Runtime goroutine IDs are used strictly as internal lookup keys inside sync.Maps and must
// NEVER be exposed, sorted, hashed into Choice-Tapes, or used to determine scheduling order.
package goregistry

import (
	"bytes"
	"runtime"
	"sync"
	"sync/atomic"
)

// Info describes the calling goroutine's runtime ID and Go 1.27 testing/synctest bubble ID
// (0 when running outside a synctest bubble).
type Info struct {
	GID      uint64
	BubbleID uint64
}

type nodeSlot struct {
	val any
}

var (
	schedEntries     sync.Map // map[uint64]any
	schedActiveCount atomic.Int64

	nodeEntries     sync.Map // map[uint64]*nodeSlot
	nodeActiveCount atomic.Int64
)

// Active reports whether at least one scheduler goroutine binding is currently registered.
// Callers on hot unbound paths can use this single atomic load (~1ns) to skip stack inspection.
func Active() bool {
	return schedActiveCount.Load() > 0
}

// NodeActive reports whether at least one goroutine node-environment binding is currently
// registered. Callers on hot unbound paths can use this single atomic load (~1ns) to skip
// stack inspection.
func NodeActive() bool {
	return nodeActiveCount.Load() > 0
}

// CurrentInfo parses the calling goroutine's runtime ID and optional synctest bubble ID
// from a runtime.Stack(buf, false) header:
//
//	"goroutine 40 [running]:\n..."
//	"goroutine 40 [running, locked to thread, synctest bubble 1]:\n..."
//
// Uses a 256-byte stack buffer on the fast path and grows dynamically if the header line
// was truncated (e.g. under GOTRACEBACK=system with extra runtime pointers).
func CurrentInfo() Info {
	var stackBuf [256]byte
	n := runtime.Stack(stackBuf[:], false)
	if hasCompleteHeader(stackBuf[:n]) {
		return parseStackHeader(stackBuf[:n])
	}
	last := stackBuf[:n]
	for size := 1024; size <= 16384; size *= 2 {
		buf := make([]byte, size)
		n = runtime.Stack(buf, false)
		last = buf[:n]
		if hasCompleteHeader(last) || n < len(buf) {
			return parseStackHeader(last)
		}
	}
	return parseStackHeader(last)
}

func hasCompleteHeader(b []byte) bool {
	return bytes.IndexByte(b, '\n') >= 0 || bytes.IndexByte(b, ']') >= 0
}

var (
	goroutinePrefix = []byte("goroutine ")
	bubbleMarker    = []byte("synctest bubble ")
)

func parseStackHeader(b []byte) Info {
	var info Info
	if nl := bytes.IndexByte(b, '\n'); nl >= 0 {
		b = b[:nl]
	}
	if !bytes.HasPrefix(b, goroutinePrefix) {
		return info
	}
	rest := b[len(goroutinePrefix):]
	gid, consumed := parseUintPrefix(rest)
	if consumed == 0 {
		return info
	}
	info.GID = gid

	header := rest[consumed:]
	if rb := bytes.IndexByte(header, ']'); rb >= 0 {
		header = header[:rb]
	}
	if idx := bytes.Index(header, bubbleMarker); idx >= 0 {
		tail := header[idx+len(bubbleMarker):]
		bid, n := parseUintPrefix(tail)
		if n > 0 {
			info.BubbleID = bid
		}
	}
	return info
}

func parseUintPrefix(b []byte) (uint64, int) {
	var v uint64
	i := 0
	for i < len(b) {
		c := b[i]
		if c < '0' || c > '9' {
			break
		}
		v = v*10 + uint64(c-'0')
		i++
	}
	return v, i
}

// Bind associates val with the calling goroutine's runtime ID in the scheduler map and
// returns its Info and an idempotent unbind function (intended for defer). Panics if the
// calling goroutine is already bound.
func Bind(val any) (Info, func()) {
	info := CurrentInfo()
	if info.GID == 0 {
		panic("goregistry.Bind: failed to parse current goroutine ID")
	}
	schedActiveCount.Add(1)
	if _, loaded := schedEntries.LoadOrStore(info.GID, val); loaded {
		schedActiveCount.Add(-1)
		panic("goregistry.Bind: goroutine is already bound")
	}

	var once sync.Once
	return info, func() {
		once.Do(func() {
			if _, loaded := schedEntries.LoadAndDelete(info.GID); loaded {
				schedActiveCount.Add(-1)
			}
		})
	}
}

// Lookup returns the scheduler value bound to the calling goroutine, if any.
// Always parses CurrentInfo so callers that need BubbleID even when unbound (e.g., to detect
// untracked goroutines inside a controlled bubble) receive accurate Info.
func Lookup() (any, Info, bool) {
	info := CurrentInfo()
	if info.GID == 0 {
		return nil, info, false
	}
	v, ok := schedEntries.Load(info.GID)
	return v, info, ok
}

// LookupByGID returns the scheduler value bound to gid, if any.
func LookupByGID(gid uint64) (any, bool) {
	if gid == 0 {
		return nil, false
	}
	return schedEntries.Load(gid)
}

// PushNode binds val to the calling goroutine in the independent node-environment map using
// LIFO swap semantics (supporting nested sim.WithNode scopes on the same goroutine).
// Returns the goroutine's ID and an idempotent pop function (intended for defer) that
// restores the previous binding or deletes the entry and decrements nodeActiveCount.
func PushNode(val any) (uint64, func()) {
	info := CurrentInfo()
	if info.GID == 0 {
		panic("goregistry.PushNode: failed to parse current goroutine ID")
	}
	slot := &nodeSlot{val: val}
	nodeActiveCount.Add(1)
	prev, hadPrev := nodeEntries.Swap(info.GID, slot)
	if hadPrev {
		nodeActiveCount.Add(-1)
	}

	var once sync.Once
	gid := info.GID
	return gid, func() {
		once.Do(func() {
			if hadPrev {
				// Restore previous frame only if our slot is still active (if DeleteNodeByGID
				// already swept this goroutine during abort teardown, do not re-insert prev).
				nodeEntries.CompareAndSwap(gid, slot, prev)
				return
			}
			if _, loaded := nodeEntries.LoadAndDelete(gid); loaded {
				nodeActiveCount.Add(-1)
			}
		})
	}
}

// LookupNode returns the node-environment value bound to the calling goroutine, if any.
// Fast-paths to (nil, false) via a single atomic load when no node bindings are active.
func LookupNode() (any, bool) {
	if !NodeActive() {
		return nil, false
	}
	info := CurrentInfo()
	if info.GID == 0 {
		return nil, false
	}
	v, ok := nodeEntries.Load(info.GID)
	if !ok {
		return nil, false
	}
	return v.(*nodeSlot).val, true
}

// DeleteNodeByGID removes any node-environment binding associated with gid and decrements
// nodeActiveCount only if an entry was actually deleted. Safe to call from another goroutine
// during scheduler abort teardown to prevent nodeActiveCount leaks from stuck workers.
func DeleteNodeByGID(gid uint64) {
	if gid == 0 {
		return
	}
	if _, loaded := nodeEntries.LoadAndDelete(gid); loaded {
		nodeActiveCount.Add(-1)
	}
}
