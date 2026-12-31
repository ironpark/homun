package tape

import (
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
)

// Source feeds primitive choices according to Mode while recording canonical Choices and Spans.
type Source struct {
	mode   Mode
	limits Limits

	// ModeCheck backend
	rng  *rand.Rand
	size float64 // [0.0, 1.0]; affects ONLY ModeCheck distribution, NEVER decoding.

	// ModeFuzz backend
	fuzzBytes []byte
	fuzzPos   int

	// ModeReplay / ModeShrink backend
	replayVals       []uint64
	replayPos        int
	noReplayBoundary bool
	nextRepeatID     int
	activeRepeats    []int
	boundaryActive   bool
	boundaryRepeats  []int

	// Recorded canonical trace
	choices   []Choice
	spans     []Span
	spanStack []int

	// Optional Repeat frame metadata for targeted mutation (never hashed into SchemaHash).
	trackRepeats bool
	repeats      []RepeatMeta

	// Optional shrink hints recorded only in ModeShrink (never hashed into SchemaHash).
	shrinkHints []ShrinkHint

	// Optional Swarm Testing configuration (ModeCheck / ModeMutate live tail only;
	// never affects decoding, Replay, Shrink, or SchemaHash).
	swarmEnabled   bool
	swarmSeed      uint64
	swarmAllActive bool    // true on ~25% baseline iterations so full-feature combos are never starved
	swarmRegime    uint8   // 0=compact k-subset, 1=50% coin flip, 2=focused boost
	swarmLenScale  float64 // modulates DrawContinue target length
	swarmEdgeScale float64 // modulates drawCheck edge probability

	// Resource guard for zero-choice loops / collection elements.
	steps int
}

// NewCheckSource creates a ModeCheck source backed by rng and size in [0, 1].
func NewCheckSource(rng *rand.Rand, size float64, limits Limits) *Source {
	if size < 0 {
		size = 0
	}
	if size > 1 {
		size = 1
	}
	return &Source{
		mode:   ModeCheck,
		limits: limits.normalized(),
		rng:    rng,
		size:   size,
	}
}

// NewMutateSource creates a ModeMutate source that replays seedVals (clamping out-of-range
// choices to max) and seamlessly falls back to live ModeCheck distributions past EOF.
func NewMutateSource(seedVals []uint64, rng *rand.Rand, size float64, limits Limits) *Source {
	if size < 0 {
		size = 0
	}
	if size > 1 {
		size = 1
	}
	return &Source{
		mode:         ModeMutate,
		limits:       limits.normalized(),
		rng:          rng,
		size:         size,
		replayVals:   seedVals,
		trackRepeats: true,
	}
}

// EnableSwarm activates deterministic per-attempt Swarm Testing on a ModeCheck or
// ModeMutate source. Swarm Testing modulates branch subsets (DrawWeighted), sequence length
// targets (DrawContinue), and edge probability (drawCheck) during live generation only;
// it consumes zero Choice-Tape entries and never changes Choice.Max or SchemaHash.
func (s *Source) EnableSwarm(seed uint64) {
	if s.mode != ModeCheck && s.mode != ModeMutate {
		return
	}
	s.swarmEnabled = true
	s.swarmSeed = seed
	h0 := splitMix64(seed ^ 0x517cc1b727220a95)
	s.swarmAllActive = (h0 & 3) == 0 // 25% full-feature baseline iterations
	s.swarmRegime = uint8((h0 >> 2) % 3)

	switch (h0 >> 5) % 3 {
	case 0:
		if !s.swarmAllActive && s.swarmRegime == 0 {
			// Compact subsets benefit from longer chains to reach deep states.
			s.swarmLenScale = 1.85
		} else {
			s.swarmLenScale = 0.40 // short, bursty sequences
		}
	case 1:
		s.swarmLenScale = 1.00 // standard length ramp
	default:
		s.swarmLenScale = 1.85 // deep, long chains
	}

	switch (h0 >> 8) % 3 {
	case 0:
		s.swarmEdgeScale = 0.35 // interior-heavy
	case 1:
		s.swarmEdgeScale = 1.00 // balanced
	default:
		s.swarmEdgeScale = 1.90 // edge-heavy
	}
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// EnableRepeatTracking opts a ModeCheck source into recording RepeatMeta for targeted mutations.
func (s *Source) EnableRepeatTracking() {
	if s.mode == ModeCheck || s.mode == ModeMutate {
		s.trackRepeats = true
	}
}

// BeginRepeat records the start of a variable-length Repeat frame when repeat tracking is active.
func (s *Source) BeginRepeat(minLen, maxLen int) int {
	if !s.trackRepeats {
		return -1
	}
	id := len(s.repeats)
	s.repeats = append(s.repeats, RepeatMeta{
		MinLen:          minLen,
		MaxLen:          maxLen,
		OptionalStopIdx: -1,
	})
	return id
}

// RecordRepeatElem appends a completed element choice span [start, end) to a tracked Repeat frame.
func (s *Source) RecordRepeatElem(repID, start, end int) {
	if repID < 0 || repID >= len(s.repeats) || end <= start {
		return
	}
	s.repeats[repID].Elems = append(s.repeats[repID].Elems, RepeatElem{Start: start, End: end})
}

// RecordRepeatOptionalStop records the choice index of an optional trailing stop bit (Value==0, Max==1).
func (s *Source) RecordRepeatOptionalStop(repID, stopIdx int) {
	if repID < 0 || repID >= len(s.repeats) || stopIdx < 0 {
		return
	}
	s.repeats[repID].OptionalStopIdx = stopIdx
}

// Repeats returns tracked RepeatMeta frames (nil when repeat tracking was disabled).
func (s *Source) Repeats() []RepeatMeta { return s.repeats }

// ChoiceLen returns the number of choices recorded so far.
func (s *Source) ChoiceLen() int { return len(s.choices) }

// Limits returns the resource limits active on this source.
func (s *Source) Limits() Limits { return s.limits }

// RawValuesSince returns a fresh copy of raw choice values recorded from index start onward.
func (s *Source) RawValuesSince(start int) []uint64 {
	if start < 0 {
		start = 0
	}
	if start >= len(s.choices) {
		return nil
	}
	out := make([]uint64, len(s.choices)-start)
	for i := start; i < len(s.choices); i++ {
		out[i-start] = s.choices[i].Value
	}
	return out
}

// AddShrinkHint registers an optional replacement sub-tape for the last lastN choices
// drawn on s. It is a no-op outside ModeShrink and never affects SchemaHash.
func (s *Source) AddShrinkHint(lastN int, replacement []uint64) {
	if s.mode != ModeShrink || lastN <= 0 || lastN > len(s.choices) || len(replacement) == 0 {
		return
	}
	end := len(s.choices)
	start := end - lastN
	cand := make([]uint64, len(replacement))
	copy(cand, replacement)
	s.shrinkHints = append(s.shrinkHints, ShrinkHint{
		Start: start,
		End:   end,
		Cand:  cand,
	})
}

// ShrinkHints returns recorded shrink hints (non-empty only in ModeShrink).
func (s *Source) ShrinkHints() []ShrinkHint { return s.shrinkHints }

// ConsumedAllReplay reports whether a ModeReplay source consumed every input choice.
func (s *Source) ConsumedAllReplay() bool {
	return s.mode == ModeReplay && s.replayPos == len(s.replayVals)
}

func (s *Source) isLiveDraw() bool {
	return s.mode == ModeCheck || (s.mode == ModeMutate && s.replayPos >= len(s.replayVals))
}

// NewFuzzSource creates a ModeFuzz source backed by Go fuzzer bytes.
func NewFuzzSource(data []byte, limits Limits) *Source {
	return &Source{
		mode:      ModeFuzz,
		limits:    limits.normalized(),
		fuzzBytes: data,
	}
}

// SpanLen returns the number of spans recorded so far.
func (s *Source) SpanLen() int { return len(s.spans) }

// SubSchemaHash computes the SchemaHash for the choice/span sub-trace recorded since
// (startChoice, startSpan), normalized to relative offsets and root parent -1 so it matches
// a standalone NewExactReplaySource run of that exact sub-trace.
func (s *Source) SubSchemaHash(startChoice, startSpan int) uint64 {
	if startChoice < 0 {
		startChoice = 0
	}
	if startChoice > len(s.choices) {
		startChoice = len(s.choices)
	}
	if startSpan < 0 {
		startSpan = 0
	}
	if startSpan > len(s.spans) {
		startSpan = len(s.spans)
	}
	subChoices := s.choices[startChoice:]
	var subSpans []Span
	if startSpan < len(s.spans) {
		remap := make([]int, len(s.spans)-startSpan)
		subSpans = make([]Span, 0, len(s.spans)-startSpan)
		for i, sp := range s.spans[startSpan:] {
			if sp.Start < startChoice {
				remap[i] = -1
				continue
			}
			relParent := -1
			if sp.Parent >= startSpan {
				relParent = remap[sp.Parent-startSpan]
			}
			remap[i] = len(subSpans)
			end := max(sp.End-startChoice, 0)
			subSpans = append(subSpans, Span{
				Start:  sp.Start - startChoice,
				End:    end,
				Kind:   sp.Kind,
				Label:  sp.Label,
				Parent: relParent,
			})
		}
	}
	return SchemaHash(subChoices, subSpans)
}

// NewExactReplaySource creates a strict ModeReplay source that disables AtReplayBoundary
// early-EOF exit inside Repeat, ensuring sub-tape rebinding rejects newly added optional Repeats.
func NewExactReplaySource(values []uint64, limits Limits) *Source {
	return &Source{
		mode:             ModeReplay,
		limits:           limits.normalized(),
		replayVals:       values,
		noReplayBoundary: true,
	}
}

// NewReplaySource creates a strict ModeReplay source from decoded values.
func NewReplaySource(values []uint64, limits Limits) *Source {
	return &Source{
		mode:       ModeReplay,
		limits:     limits.normalized(),
		replayVals: values,
	}
}

// NewShrinkSource creates a ModeShrink source from a candidate tape.
func NewShrinkSource(values []uint64, limits Limits) *Source {
	return &Source{
		mode:       ModeShrink,
		limits:     limits.normalized(),
		replayVals: values,
	}
}

// Mode returns the source's execution mode.
func (s *Source) Mode() Mode { return s.mode }

// EnterRepeat pushes a unique frame identifier onto the active Repeat stack for replay-boundary scoping.
func (s *Source) EnterRepeat() int {
	s.nextRepeatID++
	id := s.nextRepeatID
	s.activeRepeats = append(s.activeRepeats, id)
	return id
}

// ExitRepeat pops the active Repeat frame identifier.
func (s *Source) ExitRepeat() {
	if n := len(s.activeRepeats); n > 0 {
		s.activeRepeats = s.activeRepeats[:n-1]
	}
}

// AtReplayBoundary reports whether a strict ModeReplay source has consumed its exact
// recorded tape at a clean loop-iteration boundary (e.g., after an early-abort failure
// inside Repeat has since been fixed). It is NEVER true in ModeCheck/ModeFuzz/ModeShrink
// and is checked only between completed Repeat iterations, so mid-step truncation still
// triggers OverrunSignal.
func (s *Source) AtReplayBoundary() bool {
	return !s.noReplayBoundary && !s.boundaryActive && s.mode == ModeReplay && s.replayPos == len(s.replayVals)
}

// ConsumeReplayBoundary checks whether the current Repeat frame may exit cleanly at EOF
// in strict ModeReplay. The first triggering Repeat records its active repeat stack; only
// enclosing ancestor Repeats unwinding strictly along that stack may also exit cleanly, so
// newly added trailing sibling Repeats fail loudly with OverrunSignal.
func (s *Source) ConsumeReplayBoundary() bool {
	if s.noReplayBoundary || s.mode != ModeReplay || s.replayPos != len(s.replayVals) {
		return false
	}
	if !s.boundaryActive {
		s.boundaryActive = true
		s.boundaryRepeats = slices.Clone(s.activeRepeats)
		return true
	}
	n := len(s.activeRepeats)
	if n == 0 || n > len(s.boundaryRepeats) {
		return false
	}
	return slices.Equal(s.activeRepeats, s.boundaryRepeats[:n])
}

// ChargeStep accounts for an element/loop step even when a generator draws zero choices
// (e.g. SliceOf(Const(1), 1_000_000, 1_000_000)), preventing OOM/runaway loops.
func (s *Source) ChargeStep() {
	s.steps++
	if s.steps > s.limits.MaxDraws {
		panic(DiscardSignal{Reason: "max steps exceeded"})
	}
}

// Draw returns a normalized choice in [0, max] without edge bias or size bias.
func (s *Source) Draw(max uint64) uint64 {
	return s.drawInternal(max, 0, nil, false)
}

// DrawBiased returns a normalized choice in [0, max] with default choice-space edge biasing
// and log-uniform / size-ramped sampling in ModeCheck only.
func (s *Source) DrawBiased(max uint64, edgeProb float64) uint64 {
	return s.drawInternal(max, edgeProb, nil, true)
}

// DrawBiasedEdges returns a normalized choice in [0, max].
// In ModeCheck, with probability edgeProb it selects uniformly from edges (clamped to <= max)
// without emitting any extra choices. In all other modes, edgeProb and edges are ignored.
func (s *Source) DrawBiasedEdges(max uint64, edgeProb float64, edges []uint64) uint64 {
	return s.drawInternal(max, edgeProb, edges, true)
}

// DrawUniformEdges returns a normalized choice in [0, max].
// In ModeCheck, with probability edgeProb it selects uniformly from edges (clamped to <= max)
// and otherwise draws uniformly across [0, max] without log-uniform skew.
func (s *Source) DrawUniformEdges(max uint64, edgeProb float64, edges []uint64) uint64 {
	return s.drawInternal(max, edgeProb, edges, false)
}

func (s *Source) drawInternal(max uint64, edgeProb float64, edges []uint64, useLogBias bool) uint64 {
	s.checkDrawLimit()

	var val uint64
	switch s.mode {
	case ModeCheck:
		val = s.drawCheck(max, edgeProb, edges, useLogBias)
	case ModeMutate:
		if s.replayPos < len(s.replayVals) {
			val = min(s.replayVals[s.replayPos], max)
			s.replayPos++
		} else {
			val = s.drawCheck(max, edgeProb, edges, useLogBias)
		}
	case ModeFuzz:
		val = s.drawFuzz(max)
	case ModeReplay, ModeShrink:
		val = s.drawReplayOrShrink(max)
	default:
		panic(fmt.Sprintf("tape: unknown mode %d", s.mode))
	}

	s.choices = append(s.choices, Choice{Value: val, Max: max})
	return val
}

// DrawBool draws a boolean (0 -> false, 1 -> true).
// trueProb affects ONLY ModeCheck distribution; decoding is always (choice != 0).
func (s *Source) DrawBool(trueProb float64) bool {
	s.checkDrawLimit()

	var val uint64
	switch s.mode {
	case ModeCheck:
		val = s.drawCheckBool(trueProb)
	case ModeMutate:
		if s.replayPos < len(s.replayVals) {
			val = min(s.replayVals[s.replayPos], 1)
			s.replayPos++
		} else {
			val = s.drawCheckBool(trueProb)
		}
	case ModeFuzz:
		val = s.drawFuzz(1)
	case ModeReplay, ModeShrink:
		val = s.drawReplayOrShrink(1)
	default:
		panic(fmt.Sprintf("tape: unknown mode %d", s.mode))
	}

	s.choices = append(s.choices, Choice{Value: val, Max: 1})
	return val != 0
}

func (s *Source) drawCheckBool(trueProb float64) uint64 {
	if trueProb < 0 {
		trueProb = 0
	}
	if trueProb > 1 {
		trueProb = 1
	}
	if s.rng.Float64() < trueProb {
		return 1
	}
	return 0
}

// DrawContinue draws a sequence continuation bit (0 -> stop, 1 -> continue) for a sequence
// whose remaining capacity is up to maxExtra additional elements beyond minLen.
// In ModeCheck, continuation probability adapts to (maxExtra, size) so small and long sequences
// are both explored cleanly. In all other modes, decoding is purely (choice != 0).
func (s *Source) DrawContinue(maxExtra int) bool {
	if !s.isLiveDraw() {
		return s.DrawBool(0.5)
	}
	if maxExtra <= 0 {
		return s.DrawBool(0.0)
	}
	// Ramp size faster across early checks (reaching full ramp by ~50% of checks).
	ramp := min(s.size*2.0, 1.0)
	// Target expected length scales with min(maxExtra, 64) and ramp, with occasional empty/short runs.
	capExtra := float64(min(maxExtra, 64))
	target := 0.5 + ramp*(capExtra*0.6)
	if s.swarmEnabled && s.swarmLenScale > 0 {
		target *= s.swarmLenScale
	}
	if target < 0.25 {
		target = 0.25
	}
	// Geometric mean length = p / (1 - p) => p = target / (1 + target).
	p := target / (1.0 + target)
	if p > 0.985 {
		p = 0.985
	}
	return s.DrawBool(p)
}

// DrawWeighted draws an index in [0, len(weights)-1] with weights[index] > 0.
// weights are validated across ALL modes; zero-weight entries are excluded from the choice
// space so Fuzz/Shrink/Mutate can never select a zero-weight branch.
func (s *Source) DrawWeighted(weights []int) int {
	if len(weights) == 0 {
		panic("tape: DrawWeighted requires non-empty weights")
	}
	var posIdxBuf [8]int
	var posWeightsBuf [8]int
	posIdx := posIdxBuf[:0]
	posWeights := posWeightsBuf[:0]
	if len(weights) > len(posIdxBuf) {
		posIdx = make([]int, 0, len(weights))
		posWeights = make([]int, 0, len(weights))
	}
	var total uint64
	for i, w := range weights {
		if w < 0 {
			panic(fmt.Sprintf("tape: DrawWeighted negative weight %d at index %d", w, i))
		}
		if w == 0 {
			continue
		}
		if uint64(w) > math.MaxUint64-total {
			panic("tape: DrawWeighted total weight overflows uint64")
		}
		total += uint64(w)
		posIdx = append(posIdx, i)
		posWeights = append(posWeights, w)
	}
	if total == 0 {
		panic("tape: DrawWeighted requires at least one positive weight")
	}

	max := uint64(len(posIdx) - 1)
	if !s.isLiveDraw() {
		return posIdx[int(s.Draw(max))]
	}

	s.checkDrawLimit()
	effWeights := posWeights
	effTotal := total
	var swarmBuf [8]int
	if s.swarmEnabled && !s.swarmAllActive && len(posWeights) >= 3 {
		effWeights, effTotal = s.swarmMaskWeights(posWeights, total, swarmBuf[:0])
	}
	pick := s.rng.N(effTotal)
	var acc uint64
	var chosen uint64
	for i, w := range effWeights {
		acc += uint64(w)
		if pick < acc {
			chosen = uint64(i)
			break
		}
	}
	s.choices = append(s.choices, Choice{Value: chosen, Max: max})
	return posIdx[int(chosen)]
}

// swarmMaskWeights computes a deterministic per-attempt swarm weight mask for a discrete
// DrawWeighted site with >= 3 positive-weight branches. The mask is pure in (s.swarmSeed,
// posWeights), consumes zero RNG draws or tape choices, and preserves Choice.Max verbatim.
func (s *Source) swarmMaskWeights(posWeights []int, total uint64, scratch []int) ([]int, uint64) {
	// Derive site signature from branch count and weights so distinct DrawWeighted sites
	// in the same property get independent swarm subsets, while repeated draws at the same
	// site (e.g. stateful action selection across steps) share one coherent swarm profile.
	var sig uint64 = 14695981039346656037
	sig ^= uint64(len(posWeights))
	sig *= 1099511628211
	for _, w := range posWeights {
		sig ^= uint64(w)
		sig *= 1099511628211
	}
	siteHash := splitMix64(s.swarmSeed ^ sig)

	n := len(posWeights)
	var masked []int
	if cap(scratch) >= n {
		masked = scratch[:n]
		clear(masked)
	} else {
		masked = make([]int, n)
	}
	regime := s.swarmRegime

	var effTotal uint64
	activeCount := 0
	switch regime {
	case 0:
		// Regime 0: compact k-subset (k in [1, max(2, n/3)] for n>=4; [2, 2] for n==3) via
		// deterministic partial shuffle. Excels at reaching deep states blocked by destructive
		// actions (Reset/Clear/Crash/HealAll).
		minK := 2
		if n >= 4 {
			minK = 1
		}
		maxK := max(2, n/3)
		k := minK
		if maxK > minK {
			k = minK + int((siteHash>>8)%uint64(maxK-minK+1))
		}
		if k > n {
			k = n
		}
		var permBuf [16]int
		perm := permBuf[:0]
		if n > len(permBuf) {
			perm = make([]int, n)
		} else {
			perm = permBuf[:n]
		}
		for i := range n {
			perm[i] = i
		}
		for i := range k {
			h := splitMix64(siteHash ^ (uint64(i+1) * 0x9e3779b97f4a7c15))
			j := i + int(h%uint64(n-i))
			perm[i], perm[j] = perm[j], perm[i]
			idx := perm[i]
			w := posWeights[idx]
			if uint64(w) > math.MaxUint64-effTotal {
				return posWeights, total
			}
			masked[idx] = w
			effTotal += uint64(w)
		}
	case 1:
		// Regime 1: classic Swarm Testing coin flip (~50% active with mild 1x-2x weight jitter).
		for i, w := range posWeights {
			h := splitMix64(siteHash ^ (uint64(i+1) * 0x9e3779b97f4a7c15))
			if h%100 < 50 {
				mult := 1 + int((h>>8)&1)
				ew := w
				if mult == 2 && w <= math.MaxInt/2 {
					ew = w * 2
				}
				if uint64(ew) > math.MaxUint64-effTotal {
					return posWeights, total
				}
				masked[i] = ew
				effTotal += uint64(ew)
				activeCount++
			}
		}
		// Guarantee at least 2 distinct branches remain active when n >= 3.
		minActive := min(2, n)
		for k := 0; activeCount < minActive; k++ {
			pick := int(splitMix64(siteHash^uint64(k+0x12345)) % uint64(n))
			if masked[pick] == 0 {
				w := posWeights[pick]
				if uint64(w) > math.MaxUint64-effTotal {
					return posWeights, total
				}
				masked[pick] = w
				effTotal += uint64(w)
				activeCount++
			}
		}
	default:
		// Regime 2: focused boost — keep all branches active, boost 1-2 chosen branches 4x.
		boostA := int((siteHash >> 8) % uint64(n))
		boostB := int((siteHash >> 20) % uint64(n))
		for i, w := range posWeights {
			ew := w
			if i == boostA || i == boostB {
				if ew <= math.MaxInt/4 {
					ew *= 4
				}
			}
			if uint64(ew) > math.MaxUint64-effTotal {
				return posWeights, total
			}
			masked[i] = ew
			effTotal += uint64(ew)
		}
	}
	return masked, effTotal
}

func (s *Source) checkDrawLimit() {
	s.steps++
	if len(s.choices) >= s.limits.MaxDraws || s.steps > s.limits.MaxDraws {
		panic(DiscardSignal{Reason: "max draws exceeded"})
	}
}

func (s *Source) drawCheck(maxVal uint64, edgeProb float64, edges []uint64, useLogBias bool) uint64 {
	if maxVal == 0 {
		return 0
	}
	if s.swarmEnabled && edgeProb > 0 && s.swarmEdgeScale > 0 {
		edgeProb = min(edgeProb*s.swarmEdgeScale, 0.90)
	}
	if edgeProb > 0 && s.rng.Float64() < edgeProb {
		if len(edges) > 0 {
			e := min(edges[s.rng.N(len(edges))], maxVal)
			return e
		}
		switch s.rng.N(4) {
		case 0:
			return 0
		case 1:
			return 1
		case 2:
			return maxVal - 1
		default:
			return maxVal
		}
	}

	// For wide numeric ranges, mix log-uniform bit-width sampling with uniform sampling
	// so small values (0..100), medium values, and full-width values are all well-covered.
	if useLogBias && maxVal > 256 {
		ramp := min(s.size*2.0, 1.0)
		// Higher probability of log-uniform when size is small, still 50% at full size.
		logProb := 0.85 - 0.35*ramp
		if s.rng.Float64() < logProb {
			maxBits := bits.Len64(maxVal)
			// Scale max bit width smoothly during early ramp, full width once ramp == 1.
			effBits := maxBits
			if ramp < 1.0 {
				effBits = min(max(8, int(math.Ceil(float64(maxBits)*(0.25+0.75*ramp)))), maxBits)
			}
			bw := s.rng.N(effBits + 1) // 0..effBits
			if bw == 0 {
				return 0
			}
			if bw == 64 {
				if maxVal == math.MaxUint64 {
					return s.rng.Uint64()
				}
				return s.rng.N(maxVal + 1)
			}
			capVal := min((uint64(1)<<uint(bw))-1, maxVal)
			if capVal == math.MaxUint64 {
				return s.rng.Uint64()
			}
			return s.rng.N(capVal + 1)
		}
	}

	if maxVal == math.MaxUint64 {
		return s.rng.Uint64()
	}
	return s.rng.N(maxVal + 1)
}

func (s *Source) drawFuzz(max uint64) uint64 {
	if max == 0 {
		return 0
	}
	if max == math.MaxUint64 {
		return s.readFuzzLE(8)
	}
	nbytes := (bits.Len64(max) + 7) / 8
	raw := s.readFuzzLE(nbytes)
	return raw % (max + 1)
}

func (s *Source) readFuzzLE(n int) uint64 {
	var raw uint64
	for i := range n {
		var b byte
		if s.fuzzPos < len(s.fuzzBytes) {
			b = s.fuzzBytes[s.fuzzPos]
			s.fuzzPos++
		}
		// Bounded 0-fill past EOF (bounded by MaxDraws).
		raw |= uint64(b) << (8 * uint(i))
	}
	return raw
}

func (s *Source) drawReplayOrShrink(max uint64) uint64 {
	if s.replayPos >= len(s.replayVals) {
		panic(OverrunSignal{Reason: "tape EOF"})
	}
	val := s.replayVals[s.replayPos]
	s.replayPos++
	if val > max {
		// In ModeShrink, clamping out-of-range values to max lets deleted spans smoothly
		// realign downstream state-aware index domains (e.g. OneOf(activeKeys...)).
		// Canonical choices recorded on s.choices are always <= max, and ModeReplay
		// remains strictly non-clamping.
		if s.mode == ModeShrink {
			return max
		}
		panic(OverrunSignal{Reason: fmt.Sprintf("choice %d exceeds max %d", val, max)})
	}
	return val
}

// BeginSpan opens a nested structural span and returns its ID.
func (s *Source) BeginSpan(kind SpanKind, label string) int {
	parent := -1
	if n := len(s.spanStack); n > 0 {
		parent = s.spanStack[n-1]
	}
	id := len(s.spans)
	s.spans = append(s.spans, Span{
		Start:  len(s.choices),
		End:    len(s.choices),
		Parent: parent,
		Kind:   kind,
		Label:  label,
	})
	s.spanStack = append(s.spanStack, id)
	return id
}

// EndSpan closes a previously opened span.
func (s *Source) EndSpan(id int) {
	if id < 0 || id >= len(s.spans) {
		return
	}
	s.spans[id].End = len(s.choices)
	for len(s.spanStack) > 0 {
		top := s.spanStack[len(s.spanStack)-1]
		s.spanStack = s.spanStack[:len(s.spanStack)-1]
		s.spans[top].End = len(s.choices)
		if top == id {
			break
		}
	}
}

// CancelSpan pops and removes the most recently opened span when it turns out
// to be a stop marker rather than a deletable element.
func (s *Source) CancelSpan(id int) {
	if id < 0 || id >= len(s.spans) {
		return
	}
	if n := len(s.spanStack); n > 0 && s.spanStack[n-1] == id {
		s.spanStack = s.spanStack[:n-1]
		if id == len(s.spans)-1 {
			s.spans = s.spans[:id]
			return
		}
	} else {
		// Never truncate s.spans if id is not top of spanStack; unwind if nested.
		for _, v := range slices.Backward(s.spanStack) {
			if v == id {
				s.EndSpan(id)
				return
			}
		}
	}
	s.spans[id].End = s.spans[id].Start
}

// CloseOpenSpans finalizes any spans left open due to early failure/panic.
func (s *Source) CloseOpenSpans() {
	for len(s.spanStack) > 0 {
		top := s.spanStack[len(s.spanStack)-1]
		s.spanStack = s.spanStack[:len(s.spanStack)-1]
		s.spans[top].End = len(s.choices)
	}
}

// Choices returns the recorded canonical choices.
func (s *Source) Choices() []Choice { return s.choices }

// Spans returns the recorded structural spans.
func (s *Source) Spans() []Span { return s.spans }

// RawValues returns a freshly allocated slice of recorded Choice.Value entries.
func (s *Source) RawValues() []uint64 {
	out := make([]uint64, len(s.choices))
	for i, c := range s.choices {
		out[i] = c.Value
	}
	return out
}

// ValidateReplay checks strict ModeReplay invariants: exact consumption and schema hash match.
func (s *Source) ValidateReplay(expectedCount int, expectedSchemaHash uint64) Outcome {
	if s.mode != ModeReplay {
		return OutcomePass
	}
	if s.replayPos != len(s.replayVals) || len(s.choices) != expectedCount {
		return OutcomeSchemaMismatch
	}
	if SchemaHash(s.choices, s.spans) != expectedSchemaHash {
		return OutcomeSchemaMismatch
	}
	return OutcomePass
}
