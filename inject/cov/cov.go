// Package cov provides stdlib-only lock-free basic-block & directed-edge coverage
// counters and bounded comparison-operand logging (CmpLog) used by
// `homun test -inject-cover` and `homun explore -inject=...` overlays.
package cov

import (
	"math"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/ironpark/homun/internal/injectrt"
)

// NumSlots is the fixed power-of-2 counter table size for both block and edge tables.
const NumSlots = 65536

const (
	numMaskWords     = NumSlots / 64
	satThreshold     = math.MaxUint32 / 2
	maxCmpLogEntries = 128
	maxCmpPerSite    = 4
	cmpSiteSlots     = 256
	maxCmpStrBytes   = 64
)

// Integer constrains all signed and unsigned Go integer types (including defined types).
type Integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

var (
	counters     [NumSlots]atomic.Uint32
	nonZero      [numMaskWords]atomic.Uint64
	edgeCounters [NumSlots]atomic.Uint32
	edgeNonZero  [numMaskWords]atomic.Uint64
	lastSite     atomic.Uint32 // stores (idx + 1) so siteID 0 still records outgoing edges; 0 means none
	enabled      atomic.Bool

	cmpActive  atomic.Bool
	cmpCount   atomic.Int32
	cmpSites   [cmpSiteSlots]atomic.Uint32
	cmpMu      sync.Mutex
	cmpBuf     []injectrt.CmpLogEntry
	cmpTouched []uint8
)

func init() {
	injectrt.RegisterOverlayCovHooks(&injectrt.OverlayCovHooks{
		Active:        active,
		Snapshot:      snapshot,
		SnapshotEdges: snapshotEdges,
		BeginIter:     beginIter,
		DrainCmpLog:   drainCmpLog,
	})
}

// Enable marks overlay coverage as active for the current test binary.
// Overlaid files reference `var _ = <alias>.Enable()` so homun's coverage engine
// automatically detects overlay counters even without Go's `-cover` flag.
func Enable() bool {
	enabled.Store(true)
	return true
}

// Hit records execution of an overlay-instrumented block site and its directed edge
// from the previously visited site in the current iteration.
// Safe for concurrent calls from any goroutine; zero allocations.
func Hit(siteID uint32) {
	idx := siteID & (NumSlots - 1)
	if counters[idx].Load() < satThreshold {
		if counters[idx].Add(1) == 1 {
			nonZero[idx>>6].Or(uint64(1) << (idx & 63))
		}
	}
	prevEnc := lastSite.Swap(idx + 1)
	if prevEnc != 0 {
		prev := prevEnc - 1
		edgeIdx := (((prev >> 1) ^ idx) ^ 0x9e37) & (NumSlots - 1)
		if edgeCounters[edgeIdx].Load() < satThreshold {
			if edgeCounters[edgeIdx].Add(1) == 1 {
				edgeNonZero[edgeIdx>>6].Or(uint64(1) << (edgeIdx & 63))
			}
		}
	}
}

func isSigned[T Integer]() bool {
	return ^T(0) < 0
}

func recordIntCmp[T Integer](siteID uint32, op injectrt.CmpOp, a, b T) {
	if !cmpActive.Load() || cmpCount.Load() >= maxCmpLogEntries {
		return
	}
	slot := siteID & (cmpSiteSlots - 1)
	if cmpSites[slot].Load() >= maxCmpPerSite {
		return
	}

	var kind injectrt.CmpKind
	var ua, ub uint64
	if isSigned[T]() {
		kind = injectrt.CmpSigned
		ua = uint64(int64(a))
		ub = uint64(int64(b))
	} else {
		kind = injectrt.CmpUnsigned
		ua = uint64(a)
		ub = uint64(b)
	}

	cmpMu.Lock()
	if !cmpActive.Load() || len(cmpBuf) >= maxCmpLogEntries || cmpSites[slot].Load() >= maxCmpPerSite {
		cmpMu.Unlock()
		return
	}
	if cmpSites[slot].Add(1) == 1 {
		cmpTouched = append(cmpTouched, uint8(slot))
	}
	cmpBuf = append(cmpBuf, injectrt.CmpLogEntry{
		SiteID: siteID,
		Kind:   kind,
		Op:     op,
		A:      ua,
		B:      ub,
	})
	cmpCount.Store(int32(len(cmpBuf)))
	cmpMu.Unlock()
}

func truncateCmpStr(s string) string {
	if len(s) <= maxCmpStrBytes {
		return s
	}
	return s[:maxCmpStrBytes]
}

func recordStrCmp[S ~string](siteID uint32, op injectrt.CmpOp, a, b S) {
	if !cmpActive.Load() || cmpCount.Load() >= maxCmpLogEntries {
		return
	}
	slot := siteID & (cmpSiteSlots - 1)
	if cmpSites[slot].Load() >= maxCmpPerSite {
		return
	}

	sa := truncateCmpStr(string(a))
	sb := truncateCmpStr(string(b))

	cmpMu.Lock()
	if !cmpActive.Load() || len(cmpBuf) >= maxCmpLogEntries || cmpSites[slot].Load() >= maxCmpPerSite {
		cmpMu.Unlock()
		return
	}
	if cmpSites[slot].Add(1) == 1 {
		cmpTouched = append(cmpTouched, uint8(slot))
	}
	cmpBuf = append(cmpBuf, injectrt.CmpLogEntry{
		SiteID: siteID,
		Kind:   injectrt.CmpString,
		Op:     op,
		StrA:   sa,
		StrB:   sb,
	})
	cmpCount.Store(int32(len(cmpBuf)))
	cmpMu.Unlock()
}

// CmpEq records an integer equality comparison and returns a == b.
func CmpEq[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpEq, a, b)
	return a == b
}

// CmpNe records an integer inequality comparison and returns a != b.
func CmpNe[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpNe, a, b)
	return a != b
}

// CmpLt records an integer less-than comparison and returns a < b.
func CmpLt[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpLt, a, b)
	return a < b
}

// CmpLe records an integer less-or-equal comparison and returns a <= b.
func CmpLe[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpLe, a, b)
	return a <= b
}

// CmpGt records an integer greater-than comparison and returns a > b.
func CmpGt[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpGt, a, b)
	return a > b
}

// CmpGe records an integer greater-or-equal comparison and returns a >= b.
func CmpGe[T Integer](siteID uint32, a, b T) bool {
	recordIntCmp(siteID, injectrt.CmpOpGe, a, b)
	return a >= b
}

// CmpStrEq records a string equality comparison and returns a == b.
func CmpStrEq[S ~string](siteID uint32, a, b S) bool {
	recordStrCmp(siteID, injectrt.CmpOpEq, a, b)
	return a == b
}

// CmpStrNe records a string inequality comparison and returns a != b.
func CmpStrNe[S ~string](siteID uint32, a, b S) bool {
	recordStrCmp(siteID, injectrt.CmpOpNe, a, b)
	return a != b
}

func active() bool {
	return enabled.Load()
}

func beginIter() {
	lastSite.Store(0)
	cmpMu.Lock()
	for _, s := range cmpTouched {
		cmpSites[s].Store(0)
	}
	cmpTouched = cmpTouched[:0]
	cmpBuf = cmpBuf[:0]
	cmpCount.Store(0)
	cmpActive.Store(true)
	cmpMu.Unlock()
}

func drainCmpLog() []injectrt.CmpLogEntry {
	cmpActive.Store(false)
	cmpMu.Lock()
	var out []injectrt.CmpLogEntry
	if len(cmpBuf) > 0 {
		out = make([]injectrt.CmpLogEntry, len(cmpBuf))
		copy(out, cmpBuf)
		cmpBuf = cmpBuf[:0]
	}
	for _, s := range cmpTouched {
		cmpSites[s].Store(0)
	}
	cmpTouched = cmpTouched[:0]
	cmpCount.Store(0)
	cmpMu.Unlock()
	return out
}

func snapshot(visit func(siteID uint32, count uint32)) {
	if visit == nil {
		return
	}
	for wi := range numMaskWords {
		w := nonZero[wi].Load()
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			idx := uint32(wi*64 + bit)
			if v := counters[idx].Load(); v > 0 {
				visit(idx, v)
			}
		}
	}
}

func snapshotEdges(visit func(edgeID uint32, count uint32)) {
	if visit == nil {
		return
	}
	for wi := range numMaskWords {
		w := edgeNonZero[wi].Load()
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			idx := uint32(wi*64 + bit)
			if v := edgeCounters[idx].Load(); v > 0 {
				visit(idx, v)
			}
		}
	}
}
