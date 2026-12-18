package tape

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestModeMutateEmptySeedMatchesCheck(t *testing.T) {
	const seed = uint64(0x123456789abcdef0)
	const size = 0.65

	runSeq := func(src *Source) []Choice {
		_ = src.Draw(100)
		_ = src.DrawBiased(100000, 0.1)
		_ = src.DrawBiasedEdges(1<<62, 0.2, []uint64{0, 1, 1 << 62})
		_ = src.DrawBool(0.73)
		_ = src.DrawContinue(30)
		_ = src.DrawWeighted([]int{1, 5, 20, 3})
		_ = src.Draw(0)
		return src.Choices()
	}

	rngCheck := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	rngMut := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	cSrc := NewCheckSource(rngCheck, size, Limits{})
	mSrc := NewMutateSource(nil, rngMut, size, Limits{})

	gotCheck := runSeq(cSrc)
	gotMut := runSeq(mSrc)
	if !slices.Equal(gotCheck, gotMut) {
		t.Fatalf("ModeMutate with empty seed diverged from ModeCheck:\ncheck: %v\nmut:   %v", gotCheck, gotMut)
	}
}

func TestModeMutatePrefixZeroRNGAndSuffixDistributions(t *testing.T) {
	// Prefix guides exact values (clamping out-of-range values and consuming Max==0 slots)
	// without advancing RNG; suffix past EOF uses live ModeCheck distributions.
	const seed = uint64(42)
	rngRef := rand.New(rand.NewPCG(seed, 99))
	rngMut := rand.New(rand.NewPCG(seed, 99))

	// Prefix: [999 (clamped to 10), 5 (clamped to 0), 7 (bool -> 1), 2 (weighted max 2 -> 2)]
	mSrc := NewMutateSource([]uint64{999, 5, 7, 2}, rngMut, 0.5, Limits{})

	if got := mSrc.Draw(10); got != 10 {
		t.Fatalf("Draw(10) = %d, want clamped 10", got)
	}
	if got := mSrc.Draw(0); got != 0 {
		t.Fatalf("Draw(0) = %d, want 0", got)
	}
	if got := mSrc.DrawBool(0.01); !got {
		t.Fatalf("DrawBool during prefix = false, want true (clamped from 7)")
	}
	if got := mSrc.DrawWeighted([]int{100, 1, 1}); got != 2 {
		t.Fatalf("DrawWeighted during prefix = %d, want 2", got)
	}

	// RNG must not have been consumed at all during prefix!
	// Now draw suffix items and compare with a fresh Check source starting at rngRef.
	cSrc := NewCheckSource(rngRef, 0.5, Limits{})
	if mb, cb := mSrc.DrawBool(0.8), cSrc.DrawBool(0.8); mb != cb {
		t.Fatalf("suffix DrawBool = %v, want %v", mb, cb)
	}
	if mc, cc := mSrc.DrawContinue(20), cSrc.DrawContinue(20); mc != cc {
		t.Fatalf("suffix DrawContinue = %v, want %v", mc, cc)
	}
	if mw, cw := mSrc.DrawWeighted([]int{1, 99}), cSrc.DrawWeighted([]int{1, 99}); mw != cw {
		t.Fatalf("suffix DrawWeighted = %d, want %d", mw, cw)
	}
	if md, cd := mSrc.DrawBiased(5000, 0.1), cSrc.DrawBiased(5000, 0.1); md != cd {
		t.Fatalf("suffix DrawBiased = %d, want %d", md, cd)
	}

	// Verify suffix DrawWeighted actually uses weights (not uniform) over many draws.
	rngDist := rand.New(rand.NewPCG(7, 13))
	hits1 := 0
	for range 200 {
		ms := NewMutateSource([]uint64{0}, rngDist, 0.5, Limits{})
		_ = ms.Draw(1) // consume prefix
		if ms.DrawWeighted([]int{1, 99}) == 1 {
			hits1++
		}
	}
	if hits1 < 180 {
		t.Fatalf("suffix DrawWeighted([1,99]) hit index 1 only %d/200 times, expected ~198", hits1)
	}
}

func TestDrawCheckBW64Bounds(t *testing.T) {
	// Regression test: bw == 64 with max < MaxUint64 (e.g. 1<<63) must never exceed max.
	rng := rand.New(rand.NewPCG(12345, 67890))
	const bound = uint64(1) << 63
	src := NewCheckSource(rng, 1.0, Limits{MaxDraws: 10000})
	for i := range 2000 {
		v := src.DrawBiased(bound, 0)
		if v > bound {
			t.Fatalf("iteration %d: DrawBiased(1<<63) returned %d > %d", i, v, bound)
		}
	}

	// And MaxUint64 itself must still work cleanly without overflow.
	src2 := NewCheckSource(rng, 1.0, Limits{MaxDraws: 1000})
	for range 200 {
		_ = src2.DrawBiased(math.MaxUint64, 0.1)
	}
}

func TestSchemaHashUnaffectedByRepeatTracking(t *testing.T) {
	runWith := func(track bool) (uint64, []RepeatMeta) {
		rng := rand.New(rand.NewPCG(11, 22))
		src := NewCheckSource(rng, 0.5, Limits{})
		if track {
			src.EnableRepeatTracking()
		}
		repIdx := src.BeginRepeat(0, 5)
		for range 3 {
			elemStart := src.ChoiceLen()
			sp := src.BeginSpan(SpanElement, "")
			_ = src.DrawBool(1.0)
			_ = src.Draw(100)
			src.EndSpan(sp)
			src.RecordRepeatElem(repIdx, elemStart, src.ChoiceLen())
		}
		stopPos := src.ChoiceLen()
		_ = src.DrawBool(0.0)
		src.RecordRepeatOptionalStop(repIdx, stopPos)
		return SchemaHash(src.Choices(), src.Spans()), src.Repeats()
	}

	hOff, repOff := runWith(false)
	hOn, repOn := runWith(true)
	if hOff != hOn {
		t.Fatalf("SchemaHash changed with RepeatTracking: off=%x on=%x", hOff, hOn)
	}
	if len(repOff) != 0 {
		t.Fatalf("expected 0 RepeatMeta when tracking disabled, got %d", len(repOff))
	}
	if len(repOn) != 1 || len(repOn[0].Elems) != 3 || repOn[0].OptionalStopIdx < 0 {
		t.Fatalf("unexpected RepeatMeta: %+v", repOn)
	}
}

func TestApplyLineStepAndDoubleStepOverflowSafety(t *testing.T) {
	tt := NewTargetTape(
		[]Choice{
			{Value: 0, Max: math.MaxUint64},
			{Value: math.MaxUint64, Max: math.MaxUint64},
			{Value: 50, Max: 100},
		},
		[]uint64{0, math.MaxUint64, 50},
		nil,
	)
	origRaw := slices.Clone(tt.Raw)

	// Stepping down from 0 fails cleanly.
	if _, _, ok := ApplyLineStep(tt, 0, -1, 10); ok {
		t.Fatal("expected ApplyLineStep down from 0 to return false")
	}
	// Stepping up from MaxUint64 fails cleanly.
	if _, _, ok := ApplyLineStep(tt, 1, +1, 10); ok {
		t.Fatal("expected ApplyLineStep up from MaxUint64 to return false")
	}
	// Stepping up from 0 by MaxUint64 succeeds without overflow.
	vals, mv, ok := ApplyLineStep(tt, 0, +1, math.MaxUint64)
	if !ok || vals[0] != math.MaxUint64 || !mv.Valid || mv.Step != math.MaxUint64 {
		t.Fatalf("ApplyLineStep(0, +1, MaxUint64) = (%v, %+v, %v)", vals, mv, ok)
	}
	// Stepping down from MaxUint64 by MaxUint64 reaches 0.
	vals2, mv2, ok := ApplyLineStep(tt, 1, -1, math.MaxUint64)
	if !ok || vals2[1] != 0 || mv2.Step != math.MaxUint64 {
		t.Fatalf("ApplyLineStep(MaxUint64, -1, MaxUint64) = (%v, %+v, %v)", vals2, mv2, ok)
	}
	// DoubleStep saturates safely at MaxUint64 without wrapping to 0.
	if got := DoubleStep(uint64(1)<<63, math.MaxUint64); got != math.MaxUint64 {
		t.Fatalf("DoubleStep(1<<63, MaxUint64) = %d, want MaxUint64", got)
	}
	if got := DoubleStep(60, 100); got != 100 {
		t.Fatalf("DoubleStep(60, 100) = %d, want 100", got)
	}
	// Parent slice was never mutated.
	if !slices.Equal(tt.Raw, origRaw) {
		t.Fatalf("parent TargetTape.Raw mutated: got %v, want %v", tt.Raw, origRaw)
	}
}

func TestMutateRepeatStructuralInvariants(t *testing.T) {
	// Uniform Repeat frame with MinLen=1, MaxLen=4, currently 2 elements:
	// elem 0: [1 (cont), 10]
	// elem 1: [1 (cont), 20]
	// stop:   [0]
	choices := []Choice{
		{Value: 1, Max: 1},
		{Value: 10, Max: 100},
		{Value: 1, Max: 1},
		{Value: 20, Max: 100},
		{Value: 0, Max: 1},
	}
	raw := []uint64{1, 10, 1, 20, 0}
	rm := RepeatMeta{
		MinLen:          1,
		MaxLen:          4,
		OptionalStopIdx: 4,
		Elems: []RepeatElem{
			{Start: 0, End: 2},
			{Start: 2, End: 4},
		},
	}
	tt := NewTargetTape(choices, raw, []RepeatMeta{rm})
	origRaw := slices.Clone(tt.Raw)

	rng := rand.New(rand.NewPCG(1, 2))
	var sawDup, sawDel, sawSwap, sawFlip, sawTrunc bool
	for range 400 {
		out, ok := mutateStructural(tt, rng, 100)
		if !ok {
			t.Fatal("mutateStructural returned false on eligible RepeatMeta")
		}
		switch {
		case len(out) == 7: // dup inserted 2 choices
			sawDup = true
		case len(out) == 3: // delete removed 2 choices
			sawDel = true
		case len(out) == 5 && slices.Equal(out, []uint64{1, 20, 1, 10, 0}): // swap
			sawSwap = true
		case len(out) == 5 && out[4] == 1: // optional stop flipped 0 -> 1
			sawFlip = true
		case len(out) == 2: // tail truncate at elem 1 start
			sawTrunc = true
		}
	}
	if !sawDup || !sawDel || !sawSwap || !sawFlip || !sawTrunc {
		t.Fatalf("missing structural op coverage: dup=%v del=%v swap=%v flip=%v trunc=%v",
			sawDup, sawDel, sawSwap, sawFlip, sawTrunc)
	}
	if !slices.Equal(tt.Raw, origRaw) {
		t.Fatalf("mutateStructural mutated parent Raw: got %v, want %v", tt.Raw, origRaw)
	}

	// Empty repeat with optional stop: flip OptionalStopIdx 0 -> 1 must work!
	emptyTT := NewTargetTape(
		[]Choice{{Value: 0, Max: 1}},
		[]uint64{0},
		[]RepeatMeta{{MinLen: 0, MaxLen: 5, OptionalStopIdx: 0}},
	)
	flipped, ok := mutateStructural(emptyTT, rng, 100)
	if !ok || !slices.Equal(flipped, []uint64{1}) {
		t.Fatalf("mutateStructural(empty) = (%v, %v), want ([1], true)", flipped, ok)
	}

	// At MinLen == len(Elems) with OptionalStopIdx == -1 (maxLen == minLen+0 or stopped at max),
	// delete must NOT be offered and length must never shrink below MinLen (only non-delete ops allowed).
	atMinTT := NewTargetTape(
		[]Choice{{Value: 1, Max: 1}, {Value: 10, Max: 100}, {Value: 0, Max: 1}},
		[]uint64{1, 10, 0},
		[]RepeatMeta{{MinLen: 1, MaxLen: 4, OptionalStopIdx: 2, Elems: []RepeatElem{{Start: 0, End: 2}}}},
	)
	for range 100 {
		out, ok := mutateStructural(atMinTT, rng, 100)
		if !ok {
			t.Fatal("expected dup/flip op when len==MinLen < MaxLen")
		}
		if len(out) < 3 {
			t.Fatalf("deleted element below MinLen: got %v", out)
		}
	}

	// Regression (Astra #3): duplicating elem 0 when minLen=2 and elem 1 has mandatory continue bit 0
	// must normalize elem 1's shifted continue bit to 1 so it does not prematurely stop the Repeat,
	// while keeping trailing choices untouched.
	shiftChoices := []Choice{
		{Value: 1, Max: 1}, {Value: 4, Max: 10}, // elem 0 (mandatory)
		{Value: 0, Max: 1}, {Value: 7, Max: 10}, // elem 1 (mandatory, bit 0 is valid!)
		{Value: 0, Max: 1},  // stop
		{Value: 9, Max: 10}, // trailing field after Repeat
	}
	shiftRaw := []uint64{1, 4, 0, 7, 0, 9}
	shiftRM := RepeatMeta{
		MinLen:          2,
		MaxLen:          4,
		OptionalStopIdx: 4,
		Elems: []RepeatElem{
			{Start: 0, End: 2},
			{Start: 2, End: 4},
		},
	}
	shiftTT := NewTargetTape(shiftChoices, shiftRaw, []RepeatMeta{shiftRM})
	sawNormalizedDup := false
	for range 400 {
		out, ok := mutateStructural(shiftTT, rng, 100)
		if !ok {
			t.Fatal("mutateStructural returned false on shiftTT")
		}
		if len(out) == 8 {
			// Element index 2 (choice pos 4, now >= minLen) MUST have continue bit 1,
			// and trailing [0, 9] must stay intact.
			if out[4] != 1 || out[6] != 0 || out[7] != 9 {
				t.Fatalf("dup left unnormalized optional continue bit or corrupted tail: %v", out)
			}
			if slices.Equal(out, []uint64{1, 4, 1, 4, 1, 7, 0, 9}) {
				sawNormalizedDup = true
			}
		}
	}
	if !sawNormalizedDup {
		t.Fatal("expected to observe normalized elem-0 duplication [1 4 1 4 1 7 0 9]")
	}
}

func TestShrinkInitialReverifyDetectsSchemaDriftAsFlaky(t *testing.T) {
	// Regression (Astra S4): if initial re-verification produces the same values and same FailureSig
	// but different Choice.Max (schema drift), Shrink must report ShrinkFlaky instead of ShrinkConverged.
	sig := FailureSig{Kind: FailureAssert, Location: "x.go:1"}
	initial := EvalResult{
		Outcome:   OutcomeFail,
		Choices:   []Choice{{Value: 5, Max: 10}},
		Canonical: []uint64{5},
		Sig:       sig,
	}
	res := Shrink(initial, ShrinkConfig{MaxRuns: 10}, func(cand []uint64) EvalResult {
		return EvalResult{
			Outcome:   OutcomeFail,
			Choices:   []Choice{{Value: 5, Max: 99}}, // different Max on identical values!
			Canonical: []uint64{5},
			Sig:       sig,
		}
	})
	if res.Status != ShrinkFlaky {
		t.Fatalf("expected ShrinkFlaky on initial schema drift, got %s", res.Status)
	}
}

func TestDrawWeightedExcludesZeroWeightsAllModes(t *testing.T) {
	// Regression (Opus S1): zero-weight indices must NEVER be selected in Fuzz, Shrink, or Mutate.
	weights := []int{0, 1, 0, 2}
	for _, src := range []*Source{
		NewFuzzSource([]byte{0, 0, 0, 0}, Limits{}),
		NewShrinkSource([]uint64{0}, Limits{}),
		NewMutateSource([]uint64{0}, rand.New(rand.NewPCG(1, 2)), 0.5, Limits{}),
	} {
		idx := src.DrawWeighted(weights)
		if weights[idx] == 0 {
			t.Fatalf("mode %v selected zero-weight index %d from %v", src.Mode(), idx, weights)
		}
	}
}

func TestShrinkMutatedEmptyTapeStillReverified(t *testing.T) {
	// Regression (Astra S2): adopting a shorter empty tape during Step 0 must still run
	// final re-verification so flaky non-deterministic properties are marked ShrinkFlaky.
	sig := FailureSig{Kind: FailureAssert, Location: "f.go:1"}
	initial := EvalResult{
		Outcome:   OutcomeFail,
		Choices:   []Choice{{Value: 1, Max: 10}},
		Canonical: []uint64{1},
		Sig:       sig,
	}
	calls := 0
	res := Shrink(initial, ShrinkConfig{MaxRuns: 10}, func(cand []uint64) EvalResult {
		calls++
		if calls == 1 {
			// Step 0 returns shorter empty tape -> mutatedBest=true
			return EvalResult{Outcome: OutcomeFail, Sig: sig}
		}
		// Final re-verification passes -> must be ShrinkFlaky!
		return EvalResult{Outcome: OutcomePass}
	})
	if res.Status != ShrinkFlaky {
		t.Fatalf("expected ShrinkFlaky when mutated empty tape fails re-verification, got %s (calls=%d)", res.Status, calls)
	}
}

func TestSpliceTapeAndMutateCoverageTape(t *testing.T) {
	rng := rand.New(rand.NewPCG(99, 100))

	pa := NewTargetTape(
		[]Choice{{Value: 1, Max: 1}, {Value: 10, Max: 50}, {Value: 0, Max: 1}},
		[]uint64{1, 10, 0},
		[]RepeatMeta{{MinLen: 0, MaxLen: 5, OptionalStopIdx: 2, Elems: []RepeatElem{{Start: 0, End: 2}}}},
	)
	pb := NewTargetTape(
		[]Choice{{Value: 1, Max: 1}, {Value: 42, Max: 50}, {Value: 0, Max: 1}},
		[]uint64{1, 42, 0},
		[]RepeatMeta{{MinLen: 0, MaxLen: 5, OptionalStopIdx: 2, Elems: []RepeatElem{{Start: 0, End: 2}}}},
	)
	origA := slices.Clone(pa.Raw)
	origB := slices.Clone(pb.Raw)

	sawRepeatSplice := false
	sawRawSplice := false
	for range 100 {
		out, ok := SpliceTape(pa, pb, rng, 16)
		if !ok || len(out) == 0 || len(out) > 16 {
			t.Fatalf("SpliceTape returned invalid candidate: ok=%v out=%v", ok, out)
		}
		if len(out) == 5 && slices.Contains(out, 42) && slices.Contains(out, 10) {
			sawRepeatSplice = true
		}
		if len(out) != 5 {
			sawRawSplice = true
		}
	}
	if !sawRepeatSplice || !sawRawSplice {
		t.Fatalf("expected both Repeat and raw splice candidates: repeat=%v raw=%v", sawRepeatSplice, sawRawSplice)
	}
	if !slices.Equal(pa.Raw, origA) || !slices.Equal(pb.Raw, origB) {
		t.Fatalf("SpliceTape mutated parent tapes")
	}

	// MutateCoverageTape should reach distant discrete values directly without mutating parent.
	seenHigh := false
	for range 200 {
		out, ok := MutateCoverageTape(pa, rng, 16)
		if !ok || len(out) == 0 {
			t.Fatalf("MutateCoverageTape failed: ok=%v out=%v", ok, out)
		}
		if len(out) >= 2 && out[1] >= 40 {
			seenHigh = true
		}
	}
	if !seenHigh {
		t.Fatalf("expected MutateCoverageTape to explore distant discrete choice values")
	}
	if !slices.Equal(pa.Raw, origA) {
		t.Fatalf("MutateCoverageTape mutated parent tape")
	}

	// Regression: SpliceTape must never panic when len(parentA.Raw) > maxDraws or maxDraws < 2.
	longRaw := make([]uint64, 16)
	longChoices := make([]Choice, 16)
	for i := range longRaw {
		longRaw[i] = uint64(i)
		longChoices[i] = Choice{Value: uint64(i), Max: 20}
	}
	longParent := NewTargetTape(longChoices, longRaw, nil)
	for range 50 {
		out, ok := SpliceTape(longParent, pb, rng, 4)
		if !ok || len(out) == 0 || len(out) > 4 {
			t.Fatalf("SpliceTape(maxDraws=4) invalid: ok=%v out=%v", ok, out)
		}
	}
	if out, ok := SpliceTape(longParent, pb, rng, 1); ok || out != nil {
		t.Fatalf("expected SpliceTape(maxDraws=1) to return (nil, false), got (%v, %v)", out, ok)
	}

	// Regression: spliceRepeats must normalize shifted mandatory elements' continue bit 0 -> 1.
	shiftParent := NewTargetTape(
		[]Choice{
			{Value: 1, Max: 1}, {Value: 4, Max: 10}, // mandatory elem 0
			{Value: 0, Max: 1}, {Value: 7, Max: 10}, // mandatory elem 1 with bit 0!
			{Value: 0, Max: 1},  // stop
			{Value: 9, Max: 10}, // trailing field
		},
		[]uint64{1, 4, 0, 7, 0, 9},
		[]RepeatMeta{{
			MinLen:          2,
			MaxLen:          4,
			OptionalStopIdx: 4,
			Elems:           []RepeatElem{{Start: 0, End: 2}, {Start: 2, End: 4}},
		}},
	)
	donorParent := NewTargetTape(
		[]Choice{{Value: 1, Max: 1}, {Value: 8, Max: 10}, {Value: 0, Max: 1}},
		[]uint64{1, 8, 0},
		[]RepeatMeta{{
			MinLen:          2,
			MaxLen:          4,
			OptionalStopIdx: 2,
			Elems:           []RepeatElem{{Start: 0, End: 2}},
		}},
	)
	sawShiftedNorm := false
	for range 100 {
		out, ok := spliceRepeats(shiftParent, donorParent, rng, 16)
		if !ok || len(out) != 8 {
			t.Fatalf("spliceRepeats returned unexpected: ok=%v out=%v", ok, out)
		}
		// Trailing [0, 9] must remain intact, and shifted element at index 2 (pos 4) must have bit 1.
		if out[6] != 0 || out[7] != 9 {
			t.Fatalf("spliceRepeats corrupted trailing field: %v", out)
		}
		if out[4] != 1 {
			t.Fatalf("spliceRepeats left shifted optional element continue bit 0: %v", out)
		}
		if slices.Equal(out, []uint64{1, 8, 1, 4, 1, 7, 0, 9}) {
			sawShiftedNorm = true
		}
	}
	if !sawShiftedNorm {
		t.Fatalf("expected to observe insert-at-0 with shifted mandatory bit normalized")
	}
}
