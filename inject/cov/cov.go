// Package cov provides stdlib-only lock-free basic-block coverage counters used by
// `homun test -inject-cover` and `homun explore -inject=...` overlays.
package cov

import (
	"math"
	"math/bits"
	"sync/atomic"

	"github.com/ironpark/homun/internal/injectrt"
)

// NumSlots is the fixed power-of-2 counter table size.
const NumSlots = 65536

const (
	numMaskWords = NumSlots / 64
	satThreshold = math.MaxUint32 / 2
)

var (
	counters [NumSlots]atomic.Uint32
	nonZero  [numMaskWords]atomic.Uint64
	enabled  atomic.Bool
)

func init() {
	injectrt.RegisterOverlayCovHooks(&injectrt.OverlayCovHooks{
		Active:   active,
		Snapshot: snapshot,
	})
}

// Enable marks overlay coverage as active for the current test binary.
// Overlaid files reference `var _ = <alias>.Enable()` so homun's coverage engine
// automatically detects overlay counters even without Go's `-cover` flag.
func Enable() bool {
	enabled.Store(true)
	return true
}

// Hit records execution of an overlay-instrumented block site.
// Safe for concurrent calls from any goroutine; zero allocations.
func Hit(siteID uint32) {
	idx := siteID & (NumSlots - 1)
	if counters[idx].Load() >= satThreshold {
		return
	}
	if counters[idx].Add(1) == 1 {
		nonZero[idx>>6].Or(uint64(1) << (idx & 63))
	}
}

func active() bool {
	return enabled.Load()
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
