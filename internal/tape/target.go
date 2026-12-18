package tape

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
)

// TargetTape is an immutable snapshot of a passing Choice-Tape held in the targeted search frontier.
type TargetTape struct {
	Choices []Choice
	Raw     []uint64
	Repeats []RepeatMeta
}

// ChoiceMove describes a single-choice directional move used to drive adaptive line search.
type ChoiceMove struct {
	Valid bool
	Idx   int
	Dir   int    // +1 or -1
	Step  uint64 // positive step magnitude applied
}

// NewTargetTape snapshots choices, raw values, and optional RepeatMeta into an immutable TargetTape.
func NewTargetTape(choices []Choice, raw []uint64, repeats []RepeatMeta) TargetTape {
	chCopy := slices.Clone(choices)
	rawCopy := slices.Clone(raw)
	var repCopy []RepeatMeta
	if len(repeats) > 0 {
		repCopy = make([]RepeatMeta, len(repeats))
		for i, r := range repeats {
			repCopy[i] = RepeatMeta{
				MinLen:          r.MinLen,
				MaxLen:          r.MaxLen,
				Elems:           slices.Clone(r.Elems),
				OptionalStopIdx: r.OptionalStopIdx,
			}
		}
	}
	return TargetTape{
		Choices: chCopy,
		Raw:     rawCopy,
		Repeats: repCopy,
	}
}

// ApplyLineStep applies a single-choice step (dir * step) at idx on parent without mutating parent.
// Returns (nil, zero, false) if idx is out of bounds, Max == 0, step == 0, or the value cannot move in dir.
func ApplyLineStep(parent TargetTape, idx, dir int, step uint64) ([]uint64, ChoiceMove, bool) {
	if idx < 0 || idx >= len(parent.Choices) || step == 0 || (dir != 1 && dir != -1) {
		return nil, ChoiceMove{}, false
	}
	c := parent.Choices[idx]
	if c.Max == 0 {
		return nil, ChoiceMove{}, false
	}
	nextVal, actualStep, ok := stepChoice(c.Value, c.Max, dir, step)
	if !ok {
		return nil, ChoiceMove{}, false
	}
	out := slices.Clone(parent.Raw)
	out[idx] = nextVal
	return out, ChoiceMove{Valid: true, Idx: idx, Dir: dir, Step: actualStep}, true
}

// DoubleStep safely doubles step without uint64 overflow (capped at maxVal).
func DoubleStep(step, maxVal uint64) uint64 {
	if step == 0 || maxVal == 0 {
		return 0
	}
	if step >= maxVal {
		return maxVal
	}
	if step > maxVal/2 {
		return maxVal
	}
	return step * 2
}

func stepChoice(val, maxVal uint64, dir int, delta uint64) (nextVal, actualDelta uint64, ok bool) {
	if delta == 0 || maxVal == 0 {
		return val, 0, false
	}
	if dir > 0 {
		avail := maxVal - val
		if avail == 0 {
			return val, 0, false
		}
		d := min(delta, avail)
		return val + d, d, true
	}
	if val == 0 {
		return val, 0, false
	}
	d := min(delta, val)
	return val - d, d, true
}

// MutateTape produces a fresh mutated prefix seed from parent using choice-level and
// RepeatMeta-guided structural operators. Returns ok=false if parent has no mutable choices
// or applicable structural operations (caller should fall back to fresh ModeCheck).
func MutateTape(parent TargetTape, rng *rand.Rand, maxDraws int) (seedVals []uint64, move ChoiceMove, ok bool) {
	if maxDraws <= 0 {
		maxDraws = DefaultMaxDraws
	}
	if len(parent.Choices) == 0 && len(parent.Repeats) == 0 {
		return nil, ChoiceMove{}, false
	}

	// Collect mutable choice indices (Max > 0).
	var mutableIdx []int
	for i, c := range parent.Choices {
		if c.Max > 0 {
			mutableIdx = append(mutableIdx, i)
		}
	}

	hasStruct := hasApplicableStructuralOp(parent, maxDraws)
	if len(mutableIdx) == 0 && !hasStruct {
		return nil, ChoiceMove{}, false
	}

	// 45% structural when RepeatMeta ops are available; 100% choice-level otherwise.
	if hasStruct && (len(mutableIdx) == 0 || rng.N(100) < 45) {
		if cand, ok := mutateStructural(parent, rng, maxDraws); ok {
			return cand, ChoiceMove{}, true
		}
	}
	if len(mutableIdx) == 0 {
		return nil, ChoiceMove{}, false
	}
	return mutateChoices(parent, mutableIdx, rng)
}

// MutateCoverageTape produces a coverage-guided mutation from parent. Unlike MutateTape
// (which emphasizes small hill-climbing steps for continuous t.Target gradients),
// MutateCoverageTape gives strong weight to full-range single-choice replacement so discrete
// branch predicates (magic values, opcodes, enums, state IDs) without continuous gradients
// are discovered rapidly, while still retaining structural Repeat mutations and local steps.
func MutateCoverageTape(parent TargetTape, rng *rand.Rand, maxDraws int) ([]uint64, bool) {
	if maxDraws <= 0 {
		maxDraws = DefaultMaxDraws
	}
	if len(parent.Choices) == 0 && len(parent.Repeats) == 0 {
		return nil, false
	}
	var mutableIdx []int
	for i, c := range parent.Choices {
		if c.Max > 0 {
			mutableIdx = append(mutableIdx, i)
		}
	}
	hasStruct := hasApplicableStructuralOp(parent, maxDraws)
	if len(mutableIdx) == 0 && !hasStruct {
		return nil, false
	}
	if hasStruct && (len(mutableIdx) == 0 || rng.N(100) < 35) {
		if cand, ok := mutateStructural(parent, rng, maxDraws); ok {
			return cand, true
		}
	}
	if len(mutableIdx) == 0 {
		return nil, false
	}
	// 55% full-range single-choice replacement (cracks discrete magic/branch values rapidly);
	// 45% standard MutateTape local/log/correlated perturbations.
	if rng.N(100) < 55 {
		out := slices.Clone(parent.Raw)
		idx := mutableIdx[rng.N(len(mutableIdx))]
		c := parent.Choices[idx]
		out[idx] = uniformDifferentChoice(c.Value, c.Max, rng)
		return out, true
	}
	vals, _, ok := mutateChoices(parent, mutableIdx, rng)
	return vals, ok
}

func uniformDifferentChoice(cur, maxVal uint64, rng *rand.Rand) uint64 {
	if maxVal == 0 {
		return 0
	}
	if maxVal == math.MaxUint64 {
		v := rng.Uint64()
		if v == cur {
			v ^= 1
		}
		return v
	}
	// Uniform over [0, maxVal] excluding cur.
	v := rng.N(maxVal)
	if v >= cur {
		v++
	}
	return v
}

func mutateChoices(parent TargetTape, mutableIdx []int, rng *rand.Rand) ([]uint64, ChoiceMove, bool) {
	out := slices.Clone(parent.Raw)
	roll := rng.N(100)

	switch {
	case roll < 30:
		// Small step (±1 or ±2 to support both linear and signed-zigzag encodings).
		idx := mutableIdx[rng.N(len(mutableIdx))]
		c := parent.Choices[idx]
		delta := uint64(1)
		if c.Max >= 2 && rng.N(2) == 1 {
			delta = 2
		}
		dir := 1
		if rng.N(2) == 1 {
			dir = -1
		}
		nextVal, actual, ok := stepChoice(c.Value, c.Max, dir, delta)
		if !ok {
			dir = -dir
			nextVal, actual, ok = stepChoice(c.Value, c.Max, dir, delta)
			if !ok {
				return nil, ChoiceMove{}, false
			}
		}
		out[idx] = nextVal
		return out, ChoiceMove{Valid: true, Idx: idx, Dir: dir, Step: actual}, true

	case roll < 70:
		// Log-scaled perturbation (±delta across [1, 2^k]).
		idx := mutableIdx[rng.N(len(mutableIdx))]
		c := parent.Choices[idx]
		maxBits := max(1, bits.Len64(c.Max))
		k := 1 + rng.N(maxBits) // 1..maxBits
		var bound uint64
		if k >= 64 {
			bound = c.Max
		} else {
			bound = min(uint64(1)<<uint(k), c.Max)
		}
		delta := uint64(1)
		if bound > 1 {
			delta = 1 + rng.N(bound)
		}
		dir := 1
		if rng.N(2) == 1 {
			dir = -1
		}
		nextVal, actual, ok := stepChoice(c.Value, c.Max, dir, delta)
		if !ok {
			dir = -dir
			nextVal, actual, ok = stepChoice(c.Value, c.Max, dir, delta)
			if !ok {
				return nil, ChoiceMove{}, false
			}
		}
		out[idx] = nextVal
		return out, ChoiceMove{Valid: true, Idx: idx, Dir: dir, Step: actual}, true

	case roll < 80:
		// Boundary or uniform random reset.
		idx := mutableIdx[rng.N(len(mutableIdx))]
		c := parent.Choices[idx]
		out[idx] = resetChoice(c.Value, c.Max, rng)
		return out, ChoiceMove{}, true

	default:
		// Correlated multi-choice tweak (2..3 choices together to escape diagonal ridges & FloatRange tiers).
		count := 2
		if len(mutableIdx) >= 3 && rng.N(2) == 1 {
			count = 3
		}
		if count > len(mutableIdx) {
			count = len(mutableIdx)
		}
		for range count {
			idx := mutableIdx[rng.N(len(mutableIdx))]
			c := parent.Choices[idx]
			if rng.N(3) == 0 {
				out[idx] = resetChoice(out[idx], c.Max, rng)
				continue
			}
			maxBits := max(1, bits.Len64(c.Max))
			k := 1 + rng.N(maxBits)
			var bound uint64
			if k >= 64 {
				bound = c.Max
			} else {
				bound = min(uint64(1)<<uint(k), c.Max)
			}
			delta := uint64(1)
			if bound > 1 {
				delta = 1 + rng.N(bound)
			}
			dir := 1
			if rng.N(2) == 1 {
				dir = -1
			}
			if nextVal, _, ok := stepChoice(out[idx], c.Max, dir, delta); ok {
				out[idx] = nextVal
			} else if nextVal, _, ok := stepChoice(out[idx], c.Max, -dir, delta); ok {
				out[idx] = nextVal
			}
		}
		return out, ChoiceMove{}, true
	}
}

func resetChoice(cur, maxVal uint64, rng *rand.Rand) uint64 {
	if maxVal == 0 {
		return 0
	}
	switch rng.N(4) {
	case 0:
		if cur != 0 {
			return 0
		}
		return maxVal
	case 1:
		if cur != maxVal {
			return maxVal
		}
		return 0
	default:
		if maxVal == math.MaxUint64 {
			return rng.Uint64()
		}
		return rng.N(maxVal + 1)
	}
}

func hasApplicableStructuralOp(parent TargetTape, maxDraws int) bool {
	n := len(parent.Raw)
	for _, r := range parent.Repeats {
		if r.OptionalStopIdx >= 0 && r.OptionalStopIdx < n {
			return true
		}
		if len(r.Elems) > 0 && len(r.Elems) < r.MaxLen {
			for _, e := range r.Elems {
				if e.Start >= 0 && e.Start < e.End && e.End <= n && (e.End-e.Start) <= maxDraws-n {
					return true
				}
			}
		}
		if len(r.Elems) > r.MinLen {
			for _, e := range r.Elems {
				if e.Start >= 0 && e.Start < e.End && e.End <= n {
					return true
				}
			}
		}
		if len(r.Elems) >= 2 {
			return true
		}
		for _, e := range r.Elems {
			if e.Start > 0 && e.Start < n {
				return true
			}
		}
	}
	return false
}

func mutateStructural(parent TargetTape, rng *rand.Rand, maxDraws int) ([]uint64, bool) {
	n := len(parent.Raw)

	// Build candidate lists per structural operator using exact RepeatMeta boundaries.
	type dupCand struct {
		rep     RepeatMeta
		elemIdx int
		elem    RepeatElem
	}
	type delCand struct {
		rep     RepeatMeta
		elemIdx int
	}
	var (
		dups   []dupCand
		flips  []int
		dels   []delCand
		swaps  []RepeatMeta
		truncs []int
	)

	for _, r := range parent.Repeats {
		if r.OptionalStopIdx >= 0 && r.OptionalStopIdx < n {
			flips = append(flips, r.OptionalStopIdx)
		}
		if len(r.Elems) > 0 && len(r.Elems) < r.MaxLen {
			for idx, e := range r.Elems {
				if e.Start >= 0 && e.Start < e.End && e.End <= n && (e.End-e.Start) <= maxDraws-n {
					dups = append(dups, dupCand{rep: r, elemIdx: idx, elem: e})
				}
			}
		}
		if len(r.Elems) > r.MinLen {
			for idx, e := range r.Elems {
				if e.Start >= 0 && e.Start < e.End && e.End <= n {
					dels = append(dels, delCand{rep: r, elemIdx: idx})
				}
			}
		}
		if len(r.Elems) >= 2 {
			swaps = append(swaps, r)
		}
		for _, e := range r.Elems {
			if e.Start > 0 && e.Start < n {
				truncs = append(truncs, e.Start)
			}
		}
	}

	type weightedOp struct {
		weight int
		fn     func() ([]uint64, bool)
	}
	var ops []weightedOp

	if len(dups) > 0 {
		ops = append(ops, weightedOp{
			weight: 30,
			fn: func() ([]uint64, bool) {
				pick := dups[rng.N(len(dups))]
				e := pick.elem
				extra := e.End - e.Start
				if extra <= 0 || extra > maxDraws-n {
					return nil, false
				}
				// Insert duplicate immediately after e.End (normalizing continue bit to 1).
				// Also normalize top-level continue bits of subsequent elements in the same Repeat
				// (without touching nested frames) so a mandatory element with bit 0 shifted across
				// the minLen boundary into optional territory cannot prematurely terminate the Repeat.
				out := make([]uint64, 0, n+extra)
				out = append(out, parent.Raw[:e.End]...)
				dupStart := len(out)
				out = append(out, parent.Raw[e.Start:e.End]...)
				out[dupStart] = 1
				out = append(out, parent.Raw[e.End:]...)
				for i := pick.elemIdx + 1; i < len(pick.rep.Elems); i++ {
					pos := pick.rep.Elems[i].Start + extra
					if pos >= 0 && pos < len(out) {
						out[pos] = 1
					}
				}
				return out, true
			},
		})
	}
	if len(flips) > 0 {
		ops = append(ops, weightedOp{
			weight: 15,
			fn: func() ([]uint64, bool) {
				stopIdx := flips[rng.N(len(flips))]
				// Flip optional stop bit 0 -> 1 and truncate right after it so ModeMutate
				// generates a fresh random new element and suffix.
				out := make([]uint64, stopIdx+1)
				copy(out, parent.Raw[:stopIdx+1])
				out[stopIdx] = 1
				return out, true
			},
		})
	}
	if len(dels) > 0 {
		ops = append(ops, weightedOp{
			weight: 20,
			fn: func() ([]uint64, bool) {
				pick := dels[rng.N(len(dels))]
				e := pick.rep.Elems[pick.elemIdx]
				out := make([]uint64, 0, n-(e.End-e.Start))
				out = append(out, parent.Raw[:e.Start]...)
				out = append(out, parent.Raw[e.End:]...)
				// Normalize continue bits of any remaining elements in this Repeat that may
				// have shifted across the minLen boundary so deleting a mandatory element
				// never prematurely terminates the sequence.
				removed := e.End - e.Start
				for i, other := range pick.rep.Elems {
					if i == pick.elemIdx {
						continue
					}
					pos := other.Start
					if other.Start >= e.End {
						pos -= removed
					}
					if pos >= 0 && pos < len(out) {
						out[pos] = 1
					}
				}
				return out, true
			},
		})
	}
	if len(swaps) > 0 {
		ops = append(ops, weightedOp{
			weight: 15,
			fn: func() ([]uint64, bool) {
				rep := swaps[rng.N(len(swaps))]
				i := rng.N(len(rep.Elems))
				j := rng.N(len(rep.Elems) - 1)
				if j >= i {
					j++
				}
				if i > j {
					i, j = j, i
				}
				a, b := rep.Elems[i], rep.Elems[j]
				if a.Start < 0 || a.End > b.Start || b.End > n {
					return nil, false
				}
				out := make([]uint64, 0, n)
				out = append(out, parent.Raw[:a.Start]...)
				bStart := len(out)
				out = append(out, parent.Raw[b.Start:b.End]...)
				out[bStart] = 1
				out = append(out, parent.Raw[a.End:b.Start]...)
				aStart := len(out)
				out = append(out, parent.Raw[a.Start:a.End]...)
				out[aStart] = 1
				out = append(out, parent.Raw[b.End:]...)
				return out, true
			},
		})
	}
	if len(truncs) > 0 {
		ops = append(ops, weightedOp{
			weight: 20,
			fn: func() ([]uint64, bool) {
				cut := truncs[rng.N(len(truncs))]
				out := make([]uint64, cut)
				copy(out, parent.Raw[:cut])
				return out, true
			},
		})
	}

	total := 0
	for _, op := range ops {
		total += op.weight
	}
	if total == 0 {
		return nil, false
	}
	pick := rng.N(total)
	acc := 0
	for _, op := range ops {
		acc += op.weight
		if pick < acc {
			return op.fn()
		}
	}
	return nil, false
}

// SpliceTape combines two passing TargetTapes into a crossover candidate using Repeat-element
// splicing when compatible RepeatMeta frames exist, or raw prefix/suffix splicing otherwise.
// Returns (nil, false) if neither parent has spliceable choices or maxDraws < 2.
func SpliceTape(parentA, parentB TargetTape, rng *rand.Rand, maxDraws int) ([]uint64, bool) {
	if maxDraws <= 0 {
		maxDraws = DefaultMaxDraws
	}
	if len(parentA.Raw) == 0 || len(parentB.Raw) == 0 || maxDraws < 2 {
		return nil, false
	}

	// Prefer Repeat-level crossover when both parents have populated Repeat frames:
	// insert a donor element from parentB into parentA's Repeat frame (preserving continue bits).
	if len(parentA.Repeats) > 0 && len(parentB.Repeats) > 0 && rng.N(100) < 60 {
		if out, ok := spliceRepeats(parentA, parentB, rng, maxDraws); ok {
			return out, true
		}
	}

	// Prefix/suffix Choice-Tape crossover (bounded strictly by maxDraws).
	maxCutA := min(len(parentA.Raw)-1, maxDraws-1)
	cutA := 1
	if maxCutA > 1 {
		cutA = 1 + rng.N(maxCutA)
	}
	if cutA >= maxDraws || cutA > len(parentA.Raw) {
		return nil, false
	}
	cutB := rng.N(len(parentB.Raw))
	suffix := parentB.Raw[cutB:]
	if len(suffix) == 0 {
		return nil, false
	}
	rem := maxDraws - cutA
	if rem <= 0 {
		return nil, false
	}
	if len(suffix) > rem {
		suffix = suffix[:rem]
	}
	out := make([]uint64, 0, cutA+len(suffix))
	out = append(out, parentA.Raw[:cutA]...)
	out = append(out, suffix...)
	return out, true
}

func spliceRepeats(parentA, parentB TargetTape, rng *rand.Rand, maxDraws int) ([]uint64, bool) {
	nA := len(parentA.Raw)
	nB := len(parentB.Raw)

	type indexedRep struct {
		idx int
		rep RepeatMeta
	}
	var dstReps []indexedRep
	for i, r := range parentA.Repeats {
		if len(r.Elems) == 0 || (r.MaxLen > 0 && len(r.Elems) >= r.MaxLen) {
			continue
		}
		valid := true
		for _, e := range r.Elems {
			if e.Start < 0 || e.End <= e.Start || e.End > nA {
				valid = false
				break
			}
		}
		if valid {
			dstReps = append(dstReps, indexedRep{idx: i, rep: r})
		}
	}
	if len(dstReps) == 0 {
		return nil, false
	}

	pickDst := dstReps[rng.N(len(dstReps))]
	dst := pickDst.rep

	// Prefer donor elements from a structurally matching Repeat frame (same index or same
	// MinLen/MaxLen bounds) before falling back to any valid Repeat frame in parentB.
	var donorElems []RepeatElem
	if pickDst.idx < len(parentB.Repeats) {
		cand := parentB.Repeats[pickDst.idx]
		if cand.MinLen == dst.MinLen && cand.MaxLen == dst.MaxLen {
			for _, e := range cand.Elems {
				if e.Start >= 0 && e.End > e.Start && e.End <= nB {
					donorElems = append(donorElems, e)
				}
			}
		}
	}
	if len(donorElems) == 0 {
		for _, r := range parentB.Repeats {
			if r.MinLen == dst.MinLen && r.MaxLen == dst.MaxLen {
				for _, e := range r.Elems {
					if e.Start >= 0 && e.End > e.Start && e.End <= nB {
						donorElems = append(donorElems, e)
					}
				}
			}
		}
	}
	if len(donorElems) == 0 {
		for _, r := range parentB.Repeats {
			for _, e := range r.Elems {
				if e.Start >= 0 && e.End > e.Start && e.End <= nB {
					donorElems = append(donorElems, e)
				}
			}
		}
	}
	if len(donorElems) == 0 {
		return nil, false
	}

	donor := donorElems[rng.N(len(donorElems))]
	donorSlice := parentB.Raw[donor.Start:donor.End]
	if nA+len(donorSlice) > maxDraws {
		return nil, false
	}

	insertIdx := rng.N(len(dst.Elems) + 1)
	var insertPos int
	if insertIdx < len(dst.Elems) {
		insertPos = dst.Elems[insertIdx].Start
	} else {
		insertPos = dst.Elems[len(dst.Elems)-1].End
	}
	if insertPos < 0 || insertPos > nA {
		return nil, false
	}

	out := make([]uint64, 0, nA+len(donorSlice))
	out = append(out, parentA.Raw[:insertPos]...)
	donorStart := len(out)
	out = append(out, donorSlice...)
	out[donorStart] = 1 // ensure inserted element continue bit is 1
	out = append(out, parentA.Raw[insertPos:]...)

	// Normalize continue bits of shifted trailing elements (mandatory elements with bit 0
	// shifted past MinLen into optional positions must have continue bit 1).
	shift := len(donorSlice)
	for i := insertIdx; i < len(dst.Elems); i++ {
		pos := dst.Elems[i].Start + shift
		if pos >= 0 && pos < len(out) {
			out[pos] = 1
		}
	}
	return out, true
}
