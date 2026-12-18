// Package goregistry provides a 100%-stdlib, zero-unsafe goroutine-ID and synctest-bubble-ID
// registry shared internally by github.com/ironpark/homun/sched (and future per-goroutine
// sim bindings).
//
// Runtime goroutine IDs are used strictly as internal lookup keys inside a sync.Map and must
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

var (
	entries     sync.Map // map[uint64]any
	activeCount atomic.Int64
)

// Active reports whether at least one goroutine binding is currently registered.
// Callers on hot unbound paths can use this single atomic load (~1ns) to skip stack inspection.
func Active() bool {
	return activeCount.Load() > 0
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
	for size := 1024; size <= 16384; size *= 2 {
		buf := make([]byte, size)
		n = runtime.Stack(buf, false)
		if hasCompleteHeader(buf[:n]) || n < len(buf) {
			return parseStackHeader(buf[:n])
		}
	}
	return parseStackHeader(stackBuf[:n])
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

	if idx := bytes.Index(rest[consumed:], bubbleMarker); idx >= 0 {
		tail := rest[consumed+idx+len(bubbleMarker):]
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

// Bind associates val with the calling goroutine's runtime ID and returns its Info and an
// idempotent unbind function (intended for defer). Panics if the calling goroutine is
// already bound.
func Bind(val any) (Info, func()) {
	info := CurrentInfo()
	if info.GID == 0 {
		panic("goregistry.Bind: failed to parse current goroutine ID")
	}
	if _, loaded := entries.LoadOrStore(info.GID, val); loaded {
		panic("goregistry.Bind: goroutine is already bound")
	}
	activeCount.Add(1)

	var once sync.Once
	return info, func() {
		once.Do(func() {
			entries.Delete(info.GID)
			activeCount.Add(-1)
		})
	}
}

// Lookup returns the value bound to the calling goroutine, if any.
// Always parses CurrentInfo so callers that need BubbleID even when unbound (e.g., to detect
// untracked goroutines inside a controlled bubble) receive accurate Info.
func Lookup() (any, Info, bool) {
	info := CurrentInfo()
	if info.GID == 0 {
		return nil, info, false
	}
	v, ok := entries.Load(info.GID)
	return v, info, ok
}
