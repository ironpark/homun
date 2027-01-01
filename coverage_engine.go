package homun

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"runtime/coverage"
	"slices"
	"testing"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/internal/tape"
)

const (
	covMaxCorpusSize        = 128
	covMaxTapeLen           = 16_384
	covRandomProb           = 0.20
	covCoverRandomProb      = 0.30
	covHotFocusBudget       = 32
	covMaxNoveltyKinds      = 32
	covMaxNoveltyPerKind    = 16_384
	covNoveltyLowCardCutoff = 64
	covMaxSeenEntries       = 16_384
	covMaxSeedCmpEntries    = 32
	covMaxRecentCmpEntries  = 64

	maxCovTablePkgID  = 4096
	maxCovTableFuncID = 65536
	maxCovTableBlock  = 65536
)

type covBlockKey struct {
	pkgID  uint32
	funcID uint32
	block  uint32
}

type covFuncCounters struct {
	prev    []uint32
	buckets []uint8
}

type covPkgCounters struct {
	funcs []covFuncCounters
}

// covCounterTable indexes WriteCounters entries by (pkgID, funcID, block) using
// dynamically grown 3D slices (O(1), zero map hashing after initial growth) while
// preserving exact identity even as Go lazily emits newly executed functions mid-slab.
type covCounterTable struct {
	pkgs            []covPkgCounters
	overflowPrev    map[covBlockKey]uint32
	overflowBuckets map[covBlockKey]uint8
}

func (tb *covCounterTable) slot(k covBlockKey) (*uint32, *uint8, bool) {
	if k.pkgID >= maxCovTablePkgID || k.funcID >= maxCovTableFuncID || k.block >= maxCovTableBlock {
		return nil, nil, false
	}
	if int(k.pkgID) >= len(tb.pkgs) {
		newLen := int(k.pkgID) + 1
		if cap(tb.pkgs) >= newLen {
			tb.pkgs = tb.pkgs[:newLen]
		} else {
			grown := make([]covPkgCounters, newLen, max(newLen, len(tb.pkgs)*2))
			copy(grown, tb.pkgs)
			tb.pkgs = grown
		}
	}
	pkg := &tb.pkgs[k.pkgID]
	if int(k.funcID) >= len(pkg.funcs) {
		newLen := int(k.funcID) + 1
		if cap(pkg.funcs) >= newLen {
			pkg.funcs = pkg.funcs[:newLen]
		} else {
			grown := make([]covFuncCounters, newLen, max(newLen, len(pkg.funcs)*2))
			copy(grown, pkg.funcs)
			pkg.funcs = grown
		}
	}
	fn := &pkg.funcs[k.funcID]
	if int(k.block) >= len(fn.prev) {
		newLen := int(k.block) + 1
		if cap(fn.prev) >= newLen {
			fn.prev = fn.prev[:newLen]
		} else {
			grownPrev := make([]uint32, newLen, max(newLen, len(fn.prev)*2))
			copy(grownPrev, fn.prev)
			fn.prev = grownPrev
		}
		if cap(fn.buckets) >= newLen {
			fn.buckets = fn.buckets[:newLen]
		} else {
			grownBkts := make([]uint8, newLen, max(newLen, len(fn.buckets)*2))
			copy(grownBkts, fn.buckets)
			fn.buckets = grownBkts
		}
	}
	return &fn.prev[k.block], &fn.buckets[k.block], true
}

func (tb *covCounterTable) setBaseline(k covBlockKey, val uint32) {
	if prev, _, ok := tb.slot(k); ok {
		*prev = val
		return
	}
	if tb.overflowPrev == nil {
		tb.overflowPrev = make(map[covBlockKey]uint32)
	}
	if tb.overflowBuckets == nil {
		tb.overflowBuckets = make(map[covBlockKey]uint8)
	}
	tb.overflowPrev[k] = val
}

func (tb *covCounterTable) observe(k covBlockKey, val uint32) (newCode, newBucket int) {
	if prev, bkt, ok := tb.slot(k); ok {
		p := *prev
		if p == 0 {
			*prev = val
			*bkt |= aflBucketBit(val)
			return 1, 0
		}
		if val > p {
			delta := val - p
			*prev = val
			bit := aflBucketBit(delta)
			if (*bkt)&bit == 0 {
				*bkt |= bit
				return 0, 1
			}
		}
		return 0, 0
	}
	if tb.overflowPrev == nil {
		tb.overflowPrev = make(map[covBlockKey]uint32)
	}
	if tb.overflowBuckets == nil {
		tb.overflowBuckets = make(map[covBlockKey]uint8)
	}
	p := tb.overflowPrev[k]
	if p == 0 {
		tb.overflowPrev[k] = val
		tb.overflowBuckets[k] |= aflBucketBit(val)
		return 1, 0
	}
	if val > p {
		delta := val - p
		tb.overflowPrev[k] = val
		bit := aflBucketBit(delta)
		if tb.overflowBuckets[k]&bit == 0 {
			tb.overflowBuckets[k] |= bit
			return 0, 1
		}
	}
	return 0, 0
}

type covSeed struct {
	tape         tape.TargetTape
	spans        []tape.Span
	cmpEntries   []tape.CmpEntry
	novelty      int
	born         int // monotonic insertion sequence number for recency
	selections   int
	children     int
	fromFrontier bool
}

type covRuntimeKind uint8

const (
	covRuntimeNone            covRuntimeKind = iota
	covRuntimeTestingSnapshot                // testing.Coverage() (zero-alloc, works in all `go test -cover` modes)
	covRuntimeWriteCounters                  // runtime/coverage.WriteCounters (for `go build -cover -covermode=atomic`)
	covRuntimeOverlayCounters                // inject/cov overlay counters (for `homun test -inject-cover` / `homun explore -inject=...`)
)

type coverageEngine struct {
	rng            *rand.Rand
	maxDraws       int
	warmupChecks   int
	maxMutDiscards int

	// Go runtime coverage tracking:
	//   - Inside `go test -cover` (any mode: set/count/atomic), uses zero-alloc testing.Coverage().
	//   - In standalone `go build -cover -covermode=atomic` binaries, uses runtime/coverage.WriteCounters.
	// Neither path ever calls ClearCounters(), preserving `go test -cover` reports intact.
	coverMode       string
	runtimeKind     covRuntimeKind
	overlayHooks    *injectrt.OverlayCovHooks
	prevCovFrac     float64
	covBuf          bytes.Buffer
	counterTable    covCounterTable
	discoveredCov   int // count of iterations that increased code coverage (or new blocks)
	discoveredEdges int // new directed control-flow edges (overlay mode)
	discoveredBkts  int // new AFL hit-count buckets (WriteCounters / overlay mode)
	discoveredCmp   int // CmpLog operand closeness breakthroughs (overlay mode)
	bestCmpDist     map[uint32]uint64
	recentCmp       []tape.CmpEntry

	// Always-on structural, label & domain novelty tracking (active even without -cover).
	seenLabels        map[string]bool
	seenLabelCombos   map[uint64]bool
	seenSchemas       map[uint64]bool
	seenCoverHits     map[string]bool
	seenSometimesHits map[string]bool
	seenNovelty       map[string]map[uint64]struct{}
	discoveredNovelty int

	corpus         []covSeed
	nextBorn       int
	hotIdx         int // index in corpus receiving immediate focused mutation after a breakthrough
	hotRemaining   int
	guidedRuns     int
	mutDiscards    int
	splices        int
	trackSpans     bool
	frontierLoaded int
}

func newCoverageEngine(seed uint64, checks, maxDraws int) *coverageEngine {
	warmup := min(checks, max(6, checks/12))
	mode := testing.CoverMode()
	ce := &coverageEngine{
		rng:               rand.New(rand.NewPCG(seed^0xa0761d6478bd642f, seed^0xe7037ed1a0b428db)),
		maxDraws:          maxDraws,
		warmupChecks:      warmup,
		maxMutDiscards:    max(checks*4, 400),
		coverMode:         mode,
		seenLabels:        make(map[string]bool),
		seenLabelCombos:   make(map[uint64]bool),
		seenSchemas:       make(map[uint64]bool),
		seenCoverHits:     make(map[string]bool),
		seenSometimesHits: make(map[string]bool),
		hotIdx:            -1,
	}
	if mode != "" {
		// Inside `go test -cover`, testing.Coverage() directly scans live counter slabs
		// with zero allocations in set, count, and atomic modes.
		ce.runtimeKind = covRuntimeTestingSnapshot
		ce.prevCovFrac = testing.Coverage()
	} else if h := injectrt.GetOverlayCovHooks(); h != nil && h.Active != nil && h.Active() && h.Snapshot != nil {
		// Under `homun test -inject-cover` / `homun explore -inject=...`, read overlay counters.
		ce.overlayHooks = h
		ce.runtimeKind = covRuntimeOverlayCounters
		ce.coverMode = "overlay"
		ce.syncOverlayBaseline()
	} else {
		// Outside `go test -cover`, check if running inside a `go build -cover -covermode=atomic`
		// binary where runtime/coverage.WriteCounters is already initialized.
		if ce.syncCountersBaseline() {
			ce.runtimeKind = covRuntimeWriteCounters
			ce.coverMode = "atomic"
		}
	}
	return ce
}

// syncCountersBaseline refreshes baseline counts to the current cumulative runtime counts
// WITHOUT touching seenBuckets (so per-iteration AFL delta buckets are never poisoned by
// cumulative process-wide counts).
func (ce *coverageEngine) syncCountersBaseline() bool {
	ce.covBuf.Reset()
	if err := coverage.WriteCounters(&ce.covBuf); err != nil {
		return false
	}
	return parseCovCounters(ce.covBuf.Bytes(), func(k covBlockKey, val uint32) {
		if val > 0 {
			ce.counterTable.setBaseline(k, val)
		}
	})
}

func (ce *coverageEngine) syncOverlayBaseline() {
	if ce.overlayHooks == nil || ce.overlayHooks.Snapshot == nil {
		return
	}
	ce.overlayHooks.Snapshot(func(siteID, val uint32) {
		if val > 0 {
			ce.counterTable.setBaseline(covBlockKey{pkgID: 0, block: siteID}, val)
		}
	})
	if ce.overlayHooks.SnapshotEdges != nil {
		ce.overlayHooks.SnapshotEdges(func(edgeID, val uint32) {
			if val > 0 {
				ce.counterTable.setBaseline(covBlockKey{pkgID: 1, block: edgeID}, val)
			}
		})
	}
}

// beginIteration refreshes the runtime coverage baseline right before executing a single
// property attempt so code paths inside homun's own mutation/bookkeeping loop, discarded
// attempts, and shrinking are excluded from the iteration's coverage delta.
func (ce *coverageEngine) beginIteration() {
	switch ce.runtimeKind {
	case covRuntimeTestingSnapshot:
		ce.prevCovFrac = testing.Coverage()
	case covRuntimeWriteCounters:
		if !ce.syncCountersBaseline() {
			ce.runtimeKind = covRuntimeNone
		}
	case covRuntimeOverlayCounters:
		ce.syncOverlayBaseline()
		if ce.overlayHooks != nil && ce.overlayHooks.BeginIter != nil {
			ce.overlayHooks.BeginIter()
		}
	}
}

// stopIterCapture disables per-iteration CmpLog recording without observing results
// (used on discards and before shrinking).
func (ce *coverageEngine) stopIterCapture() {
	if ce.runtimeKind == covRuntimeOverlayCounters && ce.overlayHooks != nil && ce.overlayHooks.DrainCmpLog != nil {
		_ = ce.overlayHooks.DrainCmpLog()
	}
}

// observeRuntimeCoverage checks whether the last execution reached new instrumented code.
// Returns (newBlocks, newEdges, newBuckets).
func (ce *coverageEngine) observeRuntimeCoverage() (newBlocks, newEdges, newBuckets int) {
	switch ce.runtimeKind {
	case covRuntimeTestingSnapshot:
		cur := testing.Coverage()
		if cur > ce.prevCovFrac {
			ce.prevCovFrac = cur
			ce.discoveredCov++
			return 1, 0, 0
		}
		return 0, 0, 0

	case covRuntimeWriteCounters:
		ce.covBuf.Reset()
		if err := coverage.WriteCounters(&ce.covBuf); err != nil {
			ce.runtimeKind = covRuntimeNone
			return 0, 0, 0
		}
		ok := parseCovCounters(ce.covBuf.Bytes(), func(k covBlockKey, val uint32) {
			if val == 0 {
				return
			}
			nc, nb := ce.counterTable.observe(k, val)
			newBlocks += nc
			newBuckets += nb
		})
		if !ok {
			ce.runtimeKind = covRuntimeNone
			return 0, 0, 0
		}
		ce.discoveredCov += newBlocks
		ce.discoveredBkts += newBuckets
		return newBlocks, 0, newBuckets

	case covRuntimeOverlayCounters:
		if ce.overlayHooks == nil || ce.overlayHooks.Snapshot == nil {
			ce.runtimeKind = covRuntimeNone
			return 0, 0, 0
		}
		ce.overlayHooks.Snapshot(func(siteID, val uint32) {
			if val == 0 {
				return
			}
			nc, nb := ce.counterTable.observe(covBlockKey{pkgID: 0, block: siteID}, val)
			newBlocks += nc
			newBuckets += nb
		})
		if ce.overlayHooks.SnapshotEdges != nil {
			ce.overlayHooks.SnapshotEdges(func(edgeID, val uint32) {
				if val == 0 {
					return
				}
				ne, nb := ce.counterTable.observe(covBlockKey{pkgID: 1, block: edgeID}, val)
				newEdges += ne
				newBuckets += nb
			})
		}
		ce.discoveredCov += newBlocks
		ce.discoveredEdges += newEdges
		ce.discoveredBkts += newBuckets
		return newBlocks, newEdges, newBuckets

	default:
		return 0, 0, 0
	}
}

func (ce *coverageEngine) drainAndScoreCmpLog() (cmpProgress int, interesting []tape.CmpEntry) {
	if ce.runtimeKind != covRuntimeOverlayCounters || ce.overlayHooks == nil || ce.overlayHooks.DrainCmpLog == nil {
		return 0, nil
	}
	raw := ce.overlayHooks.DrainCmpLog()
	if len(raw) == 0 {
		return 0, nil
	}
	if ce.bestCmpDist == nil {
		ce.bestCmpDist = make(map[uint32]uint64)
	}
	for _, r := range raw {
		e := tape.CmpEntry{
			SiteID: r.SiteID,
			Kind:   tape.CmpKind(r.Kind),
			Op:     tape.CmpOp(r.Op),
			A:      r.A,
			B:      r.B,
			StrA:   r.StrA,
			StrB:   r.StrB,
		}
		d := cmpEntryDistance(e)
		if prev, seen := ce.bestCmpDist[e.SiteID]; !seen {
			if len(ce.bestCmpDist) < covMaxSeenEntries {
				ce.bestCmpDist[e.SiteID] = d
			}
		} else if d < prev {
			ce.bestCmpDist[e.SiteID] = d
			cmpProgress++
		}
		// Skip already-satisfied equalities (no delta to solve); keep unsatisfied ==, !=, and ordered predicates.
		if e.Op == tape.CmpOpEq && cmpOperandsEqual(e) {
			continue
		}
		if len(interesting) < covMaxSeedCmpEntries {
			interesting = append(interesting, e)
		}
	}
	ce.discoveredCmp += cmpProgress
	if len(interesting) > 0 {
		ce.recordRecentCmp(interesting)
	}
	return cmpProgress, interesting
}

func (ce *coverageEngine) recordRecentCmp(entries []tape.CmpEntry) {
	for _, e := range entries {
		dup := false
		for i := range ce.recentCmp {
			if ce.recentCmp[i] == e {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if len(ce.recentCmp) < covMaxRecentCmpEntries {
			ce.recentCmp = append(ce.recentCmp, e)
		} else {
			// Overwrite a pseudorandom slot to maintain diversity without unbounded growth.
			ce.recentCmp[ce.rng.N(len(ce.recentCmp))] = e
		}
	}
}

func cmpOperandsEqual(e tape.CmpEntry) bool {
	if e.Kind == tape.CmpString {
		return e.StrA == e.StrB
	}
	return e.A == e.B
}

func cmpEntryDistance(e tape.CmpEntry) uint64 {
	switch e.Kind {
	case tape.CmpSigned:
		a, b := int64(e.A), int64(e.B)
		if a >= b {
			return uint64(a) - uint64(b)
		}
		return uint64(b) - uint64(a)
	case tape.CmpUnsigned:
		if e.A >= e.B {
			return e.A - e.B
		}
		return e.B - e.A
	case tape.CmpString:
		if e.StrA == e.StrB {
			return 0
		}
		minLen := min(len(e.StrA), len(e.StrB))
		maxLen := max(len(e.StrA), len(e.StrB))
		matches := 0
		for i := range minLen {
			if e.StrA[i] == e.StrB[i] {
				matches++
			}
		}
		return uint64(maxLen-matches) + uint64(maxLen-minLen)
	default:
		return 0
	}
}

func (ce *coverageEngine) shouldMutate(passed, remaining int, hasCover bool, unbiasedPostWarmup int) bool {
	if passed < ce.warmupChecks || len(ce.corpus) == 0 {
		return false
	}
	if ce.mutDiscards >= ce.maxMutDiscards {
		return false
	}
	if hasCover {
		if ce.guidedRuns == 0 && remaining < 2 {
			return false
		}
		if ce.guidedRuns >= 1 && unbiasedPostWarmup == 0 {
			return false
		}
	}
	pRand := covRandomProb
	if hasCover && pRand < covCoverRandomProb {
		pRand = covCoverRandomProb
	}
	if ce.mutDiscards > 32 && ce.mutDiscards > ce.guidedRuns*4 && pRand < 0.50 {
		pRand = 0.50
	}
	return ce.rng.Float64() >= pRand
}

func (ce *coverageEngine) pickSeedIndex() (idx int, isHot bool) {
	if ce.hotRemaining > 0 && ce.hotIdx >= 0 && ce.hotIdx < len(ce.corpus) {
		ce.hotRemaining--
		return ce.hotIdx, true
	}
	n := len(ce.corpus)
	if n == 1 {
		return 0, false
	}
	bestIdx := ce.rng.N(n)
	bestScore := ce.seedEnergy(ce.corpus[bestIdx])
	trials := min(6, n-1)
	for range trials {
		cand := ce.rng.N(n)
		sc := ce.seedEnergy(ce.corpus[cand])
		if sc > bestScore {
			bestIdx = cand
			bestScore = sc
		}
	}
	return bestIdx, false
}

func (ce *coverageEngine) seedEnergy(s covSeed) float64 {
	base := float64(max(1, s.novelty))
	if s.children == 0 {
		// Prefer unexpanded frontier leaves over ancestors that already yielded breakthroughs.
		base *= 2.0
	}
	if s.selections < 16 {
		base *= 4.0
	}
	// True recency based on monotonic insertion order (born), bounded smoothly so early
	// seeds remain reachable even after full-corpus evictions.
	age := max(0, ce.nextBorn-1-s.born)
	recency := 1.0 + 4.0/(1.0+float64(age)*0.15)
	lenPenalty := 1.0 + float64(len(s.tape.Raw))/128.0
	return (base * recency) / (float64(s.selections+1) * lenPenalty)
}

// propose generates a mutated or spliced candidate Choice-Tape from the coverage frontier.
func (ce *coverageEngine) propose() (parentIdx int, seedVals []uint64, ok bool) {
	if len(ce.corpus) == 0 {
		return -1, nil, false
	}
	parentIdx, isHot := ce.pickSeedIndex()
	s := &ce.corpus[parentIdx]
	s.selections++
	parent := s.tape

	// Prioritize Redqueen CmpLog operand solving when comparisons were observed for this seed.
	if len(s.cmpEntries) > 0 {
		prob := 35
		if isHot || s.selections <= 12 {
			prob = 65
		}
		if ce.rng.N(100) < prob {
			if vals, mutated := tape.MutateCmpLog(parent, s.cmpEntries, ce.rng, ce.maxDraws); mutated {
				return parentIdx, vals, true
			}
		}
	} else if len(ce.recentCmp) > 0 && ce.rng.N(100) < 30 {
		if vals, mutated := tape.MutateCmpLog(parent, ce.recentCmp, ce.rng, ce.maxDraws); mutated {
			return parentIdx, vals, true
		}
	}

	// Give hot frontier breakthroughs direct local mutations first before splicing with older seeds.
	if !isHot && len(ce.corpus) >= 2 && s.selections > 8 && ce.rng.N(100) < 25 {
		otherIdx := ce.rng.N(len(ce.corpus) - 1)
		if otherIdx >= parentIdx {
			otherIdx++
		}
		if vals, spliced := tape.SpliceTape(parent, ce.corpus[otherIdx].tape, ce.rng, ce.maxDraws); spliced {
			ce.splices++
			return parentIdx, vals, true
		}
	}

	vals, mutated := tape.MutateCoverageTape(parent, ce.rng, ce.maxDraws)
	if !mutated {
		return -1, nil, false
	}
	return parentIdx, vals, true
}

func (ce *coverageEngine) scoreNovelty(out runOutcome) (novelty int, isBreakthrough bool, cmpEntries []tape.CmpEntry) {
	newBlocks, newEdges, newBuckets := ce.observeRuntimeCoverage()
	newCode := newBlocks + newEdges
	cmpProgress, cmpEntries := ce.drainAndScoreCmpLog()

	newLabels := 0
	newLabelCombo := 0
	if len(out.payload.labels) > 0 {
		keys := make([]string, 0, len(out.payload.labels))
		for k, cnt := range out.payload.labels {
			if cnt > 0 {
				keys = append(keys, k)
				if !ce.seenLabels[k] && len(ce.seenLabels) < covMaxSeenEntries {
					ce.seenLabels[k] = true
					newLabels++
				}
			}
		}
		if len(keys) > 0 {
			slices.Sort(keys)
			comboHash := hashStringSlice(keys)
			if !ce.seenLabelCombos[comboHash] && len(ce.seenLabelCombos) < covMaxSeenEntries {
				ce.seenLabelCombos[comboHash] = true
				newLabelCombo = 1
			}
		}
	}

	newCoverHits := 0
	for k, c := range out.payload.covers {
		if c.hit && !ce.seenCoverHits[k] && len(ce.seenCoverHits) < covMaxSeenEntries {
			ce.seenCoverHits[k] = true
			newCoverHits++
		}
	}

	newSometimesHits := 0
	for k, hit := range out.payload.sometimes {
		if hit && !ce.seenSometimesHits[k] && len(ce.seenSometimesHits) < covMaxSeenEntries {
			ce.seenSometimesHits[k] = true
			newSometimesHits++
		}
	}

	newNovelty := 0
	noveltyLowCard := false
	if len(out.payload.novelty) > 0 {
		if ce.seenNovelty == nil {
			ce.seenNovelty = make(map[string]map[uint64]struct{})
		}
		for _, obs := range out.payload.novelty {
			set, ok := ce.seenNovelty[obs.kind]
			if !ok {
				if len(ce.seenNovelty) >= covMaxNoveltyKinds {
					continue
				}
				set = make(map[uint64]struct{})
				ce.seenNovelty[obs.kind] = set
			}
			if len(set) >= covMaxNoveltyPerKind {
				continue
			}
			if _, exists := set[obs.hash]; !exists {
				set[obs.hash] = struct{}{}
				newNovelty++
				if len(set) <= covNoveltyLowCardCutoff {
					noveltyLowCard = true
				}
			}
		}
		ce.discoveredNovelty += newNovelty
	}

	newSchema := 0
	if len(out.choices) > 0 {
		sh := tape.SchemaHash(out.choices, out.spans)
		if !ce.seenSchemas[sh] && len(ce.seenSchemas) < covMaxSeenEntries {
			ce.seenSchemas[sh] = true
			newSchema = 1
		}
	}

	novelty = newCode*8 + newLabels*6 + newCoverHits*6 + newSometimesHits*6 + min(cmpProgress, 4)*5 + min(newNovelty, 4)*4 + newBuckets*2 + newLabelCombo*2 + newSchema
	isBreakthrough = newCode > 0 || newLabels > 0 || newCoverHits > 0 || newSometimesHits > 0 || cmpProgress > 0 ||
		(newNovelty > 0 && (noveltyLowCard || ce.hotRemaining == 0))
	return novelty, isBreakthrough, cmpEntries
}

func (ce *coverageEngine) insertSeed(seed covSeed, isBreakthrough bool) {
	var insertedIdx int
	if len(ce.corpus) < covMaxCorpusSize {
		insertedIdx = len(ce.corpus)
		ce.corpus = append(ce.corpus, seed)
	} else {
		// Evict the lowest-energy slot, protecting the active hotIdx while hotRemaining > 0.
		worstIdx := -1
		worstEnergy := 0.0
		for i := range ce.corpus {
			if ce.hotRemaining > 0 && i == ce.hotIdx && !isBreakthrough {
				continue
			}
			e := ce.seedEnergy(ce.corpus[i])
			if worstIdx < 0 || e < worstEnergy {
				worstEnergy = e
				worstIdx = i
			}
		}
		if worstIdx < 0 {
			return
		}
		if !isBreakthrough && ce.seedEnergy(seed) < worstEnergy {
			return
		}
		insertedIdx = worstIdx
		ce.corpus[worstIdx] = seed
		if worstIdx == ce.hotIdx && !isBreakthrough {
			ce.hotIdx = -1
			ce.hotRemaining = 0
		}
	}
	if isBreakthrough {
		ce.hotIdx = insertedIdx
		ce.hotRemaining = covHotFocusBudget
	}
}

func (ce *coverageEngine) observePass(out runOutcome, guided bool, parentIdx int) {
	if guided {
		ce.guidedRuns++
	}
	novelty, isBreakthrough, cmpEntries := ce.scoreNovelty(out)
	if novelty == 0 || len(out.choices) == 0 || len(out.choices) > covMaxTapeLen {
		return
	}
	if guided && parentIdx >= 0 && parentIdx < len(ce.corpus) {
		ce.corpus[parentIdx].children++
	}

	born := ce.nextBorn
	ce.nextBorn++
	seed := covSeed{
		tape:       tape.NewTargetTape(out.choices, out.canonical, out.repeats),
		cmpEntries: cmpEntries,
		novelty:    novelty,
		born:       born,
	}
	if ce.trackSpans {
		seed.spans = slices.Clone(out.spans)
	}
	ce.insertSeed(seed, isBreakthrough)
}

// observeFrontierSeed loads a passing frontier replay into ce.corpus unconditionally so
// saved seeds remain available as mutation/splice parents across runs even when their
// coverage blocks were already executed earlier in the same test binary.
func (ce *coverageEngine) observeFrontierSeed(out runOutcome) {
	novelty, isBreakthrough, cmpEntries := ce.scoreNovelty(out)
	if len(out.choices) == 0 || len(out.choices) > covMaxTapeLen {
		return
	}
	born := ce.nextBorn
	ce.nextBorn++
	seed := covSeed{
		tape:         tape.NewTargetTape(out.choices, out.canonical, out.repeats),
		cmpEntries:   cmpEntries,
		novelty:      max(novelty, 1),
		born:         born,
		fromFrontier: true,
	}
	if ce.trackSpans {
		seed.spans = slices.Clone(out.spans)
	}
	ce.insertSeed(seed, isBreakthrough)
	ce.frontierLoaded++
}

func (ce *coverageEngine) exportFrontierTokens(propID string, limit int) []string {
	if ce == nil || limit <= 0 {
		return nil
	}
	var idxs []int
	for i := range ce.corpus {
		if !ce.corpus[i].fromFrontier && len(ce.corpus[i].tape.Choices) > 0 {
			idxs = append(idxs, i)
		}
	}
	if len(idxs) == 0 {
		return nil
	}
	slices.SortFunc(idxs, func(a, b int) int {
		sa, sb := ce.corpus[a], ce.corpus[b]
		if sa.novelty != sb.novelty {
			if sa.novelty > sb.novelty {
				return -1
			}
			return 1
		}
		if len(sa.tape.Raw) != len(sb.tape.Raw) {
			if len(sa.tape.Raw) < len(sb.tape.Raw) {
				return -1
			}
			return 1
		}
		if sa.born > sb.born {
			return -1
		}
		if sa.born < sb.born {
			return 1
		}
		return 0
	})
	tokens := make([]string, 0, min(len(idxs), limit))
	for _, idx := range idxs {
		if len(tokens) >= limit {
			break
		}
		s := ce.corpus[idx]
		tok := tape.EncodeReplay(propID, s.tape.Choices, s.spans)
		if tok == "" || len(tok) > maxFrontierFileBytes {
			continue
		}
		tokens = append(tokens, tok)
	}
	return tokens
}

func (ce *coverageEngine) observeDiscard(guided bool) {
	if guided {
		ce.mutDiscards++
	}
	ce.stopIterCapture()
	// Baseline is refreshed cleanly by beginIteration() before the next attempt so
	// discarded inputs never inflate discoveredCov/discoveredBkts or pollute seenBuckets.
}

func (ce *coverageEngine) formatSummary() string {
	if ce == nil {
		return ""
	}
	mode := "structural"
	if ce.runtimeKind != covRuntimeNone && ce.coverMode != "" {
		mode = ce.coverMode
	}
	frontierPart := ""
	if ce.frontierLoaded > 0 {
		frontierPart = fmt.Sprintf(", frontier=%d", ce.frontierLoaded)
	}
	edgesPart := ""
	if ce.discoveredEdges > 0 {
		edgesPart = fmt.Sprintf(", edges=+%d", ce.discoveredEdges)
	}
	cmpPart := ""
	if ce.discoveredCmp > 0 {
		cmpPart = fmt.Sprintf(", cmp=+%d", ce.discoveredCmp)
	}
	noveltyPart := ""
	if ce.discoveredNovelty > 0 {
		noveltyPart = fmt.Sprintf(", novelty=+%d", ce.discoveredNovelty)
	}
	return fmt.Sprintf("homun: coverage-guided (mode=%s, corpus=%d%s, guided=%d, splices=%d, cov_hits=+%d%s, buckets=+%d%s%s, schemas=%d, labels=%d)",
		mode, len(ce.corpus), frontierPart, ce.guidedRuns, ce.splices, ce.discoveredCov, edgesPart, ce.discoveredBkts, cmpPart, noveltyPart, len(ce.seenSchemas), len(ce.seenLabels))
}

func aflBucketBit(v uint32) uint8 {
	switch {
	case v == 0:
		return 0
	case v == 1:
		return 1 << 0
	case v == 2:
		return 1 << 1
	case v == 3:
		return 1 << 2
	case v <= 7:
		return 1 << 3
	case v <= 15:
		return 1 << 4
	case v <= 31:
		return 1 << 5
	case v <= 63:
		return 1 << 6
	default:
		return 1 << 7
	}
}

func hashStringSlice(xs []string) uint64 {
	var h uint64 = 14695981039346656037
	for _, s := range xs {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= 1099511628211
		}
		h ^= 0xff
		h *= 1099511628211
	}
	return h
}

// parseCovCounters parses Go's standard runtime/coverage v1 binary counter format
// (internal/coverage CounterFileHeader + one or more [CounterSegmentHeader, preamble,
// counters, CounterFileFooter] segments) without importing internal packages.
// Returns false cleanly if the header, version, bounds, or footer magic do not match v1.
func parseCovCounters(data []byte, visit func(k covBlockKey, val uint32)) bool {
	const (
		fileHdrSize = 32
		segHdrSize  = 16
		footerSize  = 16
		ctrRaw      = 1
		ctrULeb128  = 2
	)
	totalLen := uint64(len(data))
	if totalLen < fileHdrSize+segHdrSize+footerSize {
		return false
	}
	if data[0] != 0x00 || data[1] != 'c' || data[2] != 'w' || data[3] != 'm' {
		return false
	}
	// File header, segment headers, and segment footers are always LittleEndian per Go stdlib
	// internal/coverage/decodecounter; BigEndian (data[25]) applies only to CtrRaw counter words.
	if binary.LittleEndian.Uint32(data[4:8]) != 1 {
		return false
	}
	flavor := data[24]
	if flavor != ctrRaw && flavor != ctrULeb128 {
		return false
	}
	var ctrOrder binary.ByteOrder = binary.LittleEndian
	if data[25] != 0 {
		ctrOrder = binary.BigEndian
	}

	pos := uint64(fileHdrSize)
	segments := uint32(0)
	for pos < totalLen {
		if pos+segHdrSize > totalLen {
			return false
		}
		fcnEntries := binary.LittleEndian.Uint64(data[pos : pos+8])
		strTabLen := uint64(binary.LittleEndian.Uint32(data[pos+8 : pos+12]))
		argsLen := uint64(binary.LittleEndian.Uint32(data[pos+12 : pos+16]))
		pos += segHdrSize

		if strTabLen > totalLen-pos || argsLen > totalLen-pos-strTabLen {
			return false
		}
		pos += strTabLen + argsLen
		// Preamble (segment header + strtab + args) is padded to a 4-byte boundary relative to
		// the segment start (0 when ArgsLen already includes padding per Go's encodecounter).
		if rem := (segHdrSize + strTabLen + argsLen) & 3; rem != 0 {
			pad := 4 - rem
			if pad > totalLen-pos {
				return false
			}
			pos += pad
		}

		// Reserve space for the mandatory 16-byte per-segment CounterFileFooter.
		if footerSize > totalLen-pos {
			return false
		}
		dataLimit := totalLen - footerSize

		for range fcnEntries {
			numCounters, next, ok := readCovUint32(data, pos, dataLimit, flavor, ctrOrder)
			if !ok {
				return false
			}
			pos = next
			pkgID, next, ok := readCovUint32(data, pos, dataLimit, flavor, ctrOrder)
			if !ok {
				return false
			}
			pos = next
			funcID, next, ok := readCovUint32(data, pos, dataLimit, flavor, ctrOrder)
			if !ok {
				return false
			}
			pos = next
			for blk := range numCounters {
				val, next, ok := readCovUint32(data, pos, dataLimit, flavor, ctrOrder)
				if !ok {
					return false
				}
				pos = next
				if val > 0 {
					visit(covBlockKey{pkgID: pkgID, funcID: funcID, block: blk}, val)
				}
			}
		}

		// Every segment ends immediately with a 16-byte CounterFileFooter (no post-counter pad).
		if pos+footerSize > totalLen {
			return false
		}
		if data[pos] != 0x00 || data[pos+1] != 'c' || data[pos+2] != 'w' || data[pos+3] != 'm' {
			return false
		}
		segments++
		if binary.LittleEndian.Uint32(data[pos+8:pos+12]) != segments {
			return false
		}
		pos += footerSize
	}
	return segments > 0
}

func readCovUint32(data []byte, pos, limit uint64, flavor uint8, order binary.ByteOrder) (uint32, uint64, bool) {
	if flavor == 1 { // CtrRaw
		if pos+4 > limit {
			return 0, pos, false
		}
		return order.Uint32(data[pos : pos+4]), pos + 4, true
	}
	// CtrULeb128 (strictly bounded to 32-bit unsigned integer).
	var val uint32
	var shift uint
	for {
		if pos >= limit || shift >= 35 {
			return 0, pos, false
		}
		b := data[pos]
		pos++
		if shift == 28 && b > 0x0f {
			return 0, pos, false
		}
		val |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return val, pos, true
		}
		shift += 7
	}
}
