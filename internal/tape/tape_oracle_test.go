package tape_test

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/tape"
)

// TestExhaustiveSmallTapeOracle verifies shrinker invariants across all small tapes
// (len 1..4, values 0..3) using independent plain-Go failure oracles (no homun dependency).
func TestExhaustiveSmallTapeOracle(t *testing.T) {
	oracles := []struct {
		name  string
		fails func([]uint64) bool
	}{
		{
			name: "contains_value_2",
			fails: func(xs []uint64) bool {
				return slices.Contains(xs, 2)
			},
		},
		{
			name: "sum_at_least_4",
			fails: func(xs []uint64) bool {
				var sum uint64
				for _, x := range xs {
					sum += x
				}
				return sum >= 4
			},
		},
		{
			name: "non_monotonic_value_1_or_3",
			fails: func(xs []uint64) bool {
				return len(xs) >= 1 && (xs[0] == 1 || xs[0] == 3)
			},
		},
		{
			name: "two_equal_nonzero",
			fails: func(xs []uint64) bool {
				for i := 0; i < len(xs); i++ {
					for j := i + 1; j < len(xs); j++ {
						if xs[i] > 0 && xs[i] == xs[j] {
							return true
						}
					}
				}
				return false
			},
		},
	}

	makeEval := func(fails func([]uint64) bool) func([]uint64) tape.EvalResult {
		return func(cand []uint64) tape.EvalResult {
			choices := make([]tape.Choice, len(cand))
			spans := make([]tape.Span, len(cand))
			for i, v := range cand {
				choices[i] = tape.Choice{Value: v, Max: 3}
				spans[i] = tape.Span{Start: i, End: i + 1, Parent: -1, Kind: tape.SpanElement}
			}
			out := tape.OutcomePass
			if fails(cand) {
				out = tape.OutcomeFail
			}
			return tape.EvalResult{
				Outcome:   out,
				Choices:   choices,
				Canonical: slices.Clone(cand),
				Spans:     spans,
				Sig:       tape.FailureSig{ID: "oracle"},
			}
		}
	}

	var allTapes [][]uint64
	for length := 1; length <= 4; length++ {
		buf := make([]uint64, length)
		var genRec func(pos int)
		genRec = func(pos int) {
			if pos == length {
				allTapes = append(allTapes, slices.Clone(buf))
				return
			}
			for v := uint64(0); v <= 3; v++ {
				buf[pos] = v
				genRec(pos + 1)
			}
		}
		genRec(0)
	}

	for _, tc := range oracles {
		t.Run(tc.name, func(t *testing.T) {
			eval := makeEval(tc.fails)
			tested := 0
			for _, initTape := range allTapes {
				if !tc.fails(initTape) {
					continue
				}
				tested++
				initRes := eval(initTape)
				res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 500}, eval)

				if res.Status != tape.ShrinkConverged {
					t.Fatalf("init=%v: expected ShrinkConverged, got %s (runs=%d)", initTape, res.Status, res.Runs)
				}
				if tape.ShortlexLess(initTape, res.Best) {
					t.Fatalf("monotonicity violated: best=%v > init=%v", res.Best, initTape)
				}
				if !tc.fails(res.Best) {
					t.Fatalf("failure preservation violated: best=%v no longer fails", res.Best)
				}
				for i := range res.Best {
					withoutOne := slices.Concat(res.Best[:i], res.Best[i+1:])
					if len(withoutOne) > 0 && tc.fails(withoutOne) {
						t.Fatalf("1-minimality violated for init=%v: best=%v still fails without idx %d (%v)",
							initTape, res.Best, i, withoutOne)
					}
					if res.Best[i] > 0 {
						dec := slices.Clone(res.Best)
						dec[i]--
						if tc.fails(dec) {
							t.Fatalf("value minimality violated for init=%v: best=%v still fails with idx %d decremented (%v)",
								initTape, res.Best, i, dec)
						}
					}
				}
				for i := 0; i+2 <= len(res.Best); i++ {
					withoutPair := slices.Concat(res.Best[:i], res.Best[i+2:])
					if len(withoutPair) > 0 && tc.fails(withoutPair) {
						t.Fatalf("pairwise minimality violated for init=%v: best=%v still fails without [%d:%d]",
							initTape, res.Best, i, i+2)
					}
				}
			}
			if tested == 0 {
				t.Fatalf("oracle %s never failed", tc.name)
			}
		})
	}
}

func TestShrinkMaxCandidatesExactAndEvalAccounting(t *testing.T) {
	// MaxCandidates=1 on [1] where [0] also fails MUST execute candidate [0] and adopt it.
	evalCalls := 0
	eval := func(cand []uint64) tape.EvalResult {
		evalCalls++
		return tape.EvalResult{
			Outcome:   tape.OutcomeFail,
			Canonical: slices.Clone(cand),
			Choices:   []tape.Choice{{Value: cand[0], Max: 10}},
			Sig:       tape.FailureSig{ID: "always"},
		}
	}

	initRes := tape.EvalResult{
		Outcome:   tape.OutcomeFail,
		Canonical: []uint64{1},
		Choices:   []tape.Choice{{Value: 1, Max: 10}},
		Sig:       tape.FailureSig{ID: "always"},
	}
	res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 10, MaxCandidates: 1}, eval)
	if !slices.Equal(res.Best, []uint64{0}) {
		t.Fatalf("MaxCandidates=1 failed to execute first candidate [0]: got best=%v", res.Best)
	}
	if res.Runs != evalCalls {
		t.Fatalf("res.Runs (%d) != actual eval calls (%d)", res.Runs, evalCalls)
	}
}

func TestShrinkEmptyTapeAndFlakyFinalBest(t *testing.T) {
	// 1. Empty tape that fails to reproduce must report ShrinkFlaky (not Converged).
	emptyInit := tape.EvalResult{
		Outcome:   tape.OutcomeFail,
		Canonical: nil,
		Sig:       tape.FailureSig{ID: "empty"},
	}
	resEmpty := tape.Shrink(emptyInit, tape.ShrinkConfig{MaxRuns: 10}, func(cand []uint64) tape.EvalResult {
		return tape.EvalResult{Outcome: tape.OutcomePass, Canonical: slices.Clone(cand)}
	})
	if resEmpty.Status != tape.ShrinkFlaky {
		t.Fatalf("expected ShrinkFlaky for flaky empty tape, got %s", resEmpty.Status)
	}

	// 2. [1] always fails, [0] fails ONCE then passes -> final re-verification must catch ShrinkFlaky!
	zeroSeen := 0
	evalFlakyZero := func(cand []uint64) tape.EvalResult {
		if len(cand) > 0 && cand[0] == 1 {
			return tape.EvalResult{
				Outcome:   tape.OutcomeFail,
				Canonical: []uint64{1},
				Choices:   []tape.Choice{{Value: 1, Max: 10}},
				Sig:       tape.FailureSig{ID: "f"},
			}
		}
		if len(cand) > 0 && cand[0] == 0 {
			zeroSeen++
			if zeroSeen == 1 {
				return tape.EvalResult{
					Outcome:   tape.OutcomeFail,
					Canonical: []uint64{0},
					Choices:   []tape.Choice{{Value: 0, Max: 10}},
					Sig:       tape.FailureSig{ID: "f"},
				}
			}
		}
		return tape.EvalResult{Outcome: tape.OutcomePass, Canonical: slices.Clone(cand)}
	}
	initOne := evalFlakyZero([]uint64{1})
	resFlaky := tape.Shrink(initOne, tape.ShrinkConfig{MaxRuns: 20}, evalFlakyZero)
	if resFlaky.Status != tape.ShrinkFlaky {
		t.Fatalf("expected ShrinkFlaky when final best [0] fails re-verification, got %s", resFlaky.Status)
	}
}

func TestShrinkBudgetAndFlaky(t *testing.T) {
	eval := func(cand []uint64) tape.EvalResult {
		ok := len(cand) > 0 && (cand[0] == 3 || cand[0] == 10)
		out := tape.OutcomePass
		if ok {
			out = tape.OutcomeFail
		}
		return tape.EvalResult{
			Outcome:   out,
			Canonical: slices.Clone(cand),
			Choices:   []tape.Choice{{Value: cand[0], Max: 100}},
			Sig:       tape.FailureSig{ID: "nonmono"},
		}
	}

	initRes := eval([]uint64{10})
	bRes := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 1}, eval)
	if bRes.Status != tape.ShrinkBudgetExhausted {
		t.Fatalf("expected ShrinkBudgetExhausted for MaxRuns=1, got %s", bRes.Status)
	}
	if bRes.Runs > 1 {
		t.Fatalf("exceeded MaxRuns=1: got %d", bRes.Runs)
	}
	if !slices.Equal(bRes.Best, []uint64{10}) {
		t.Fatalf("expected preserved initial [10], got %v", bRes.Best)
	}

	tRes := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 100, Timeout: time.Nanosecond}, func(cand []uint64) tape.EvalResult {
		time.Sleep(time.Millisecond)
		return eval(cand)
	})
	if tRes.Status != tape.ShrinkBudgetExhausted {
		t.Fatalf("expected ShrinkBudgetExhausted on timeout, got %s", tRes.Status)
	}

	flakyRes := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 50}, func(cand []uint64) tape.EvalResult {
		return tape.EvalResult{Outcome: tape.OutcomePass, Canonical: slices.Clone(cand)}
	})
	if flakyRes.Status != tape.ShrinkFlaky {
		t.Fatalf("expected ShrinkFlaky, got %s", flakyRes.Status)
	}
}

func TestShrinkSameFailureAndAlsoFoundBudgetAccounting(t *testing.T) {
	evalCalls := 0
	eval := func(cand []uint64) tape.EvalResult {
		evalCalls++
		if len(cand) == 0 {
			return tape.EvalResult{Outcome: tape.OutcomeOverrun}
		}
		x := cand[0]
		if x >= 10 {
			return tape.EvalResult{
				Outcome:   tape.OutcomeFail,
				Canonical: []uint64{x},
				Choices:   []tape.Choice{{Value: x, Max: 100}},
				Sig:       tape.FailureSig{ID: "bugB"},
			}
		}
		if x >= 2 {
			return tape.EvalResult{
				Outcome:   tape.OutcomeFail,
				Canonical: []uint64{x},
				Choices:   []tape.Choice{{Value: x, Max: 100}},
				Sig:       tape.FailureSig{ID: "bugA"},
			}
		}
		return tape.EvalResult{Outcome: tape.OutcomePass, Canonical: []uint64{x}}
	}

	initRes := eval([]uint64{50})
	evalCalls = 0 // Count only Shrink's own eval calls.

	sameRes := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 500, AnyFailure: false}, eval)
	if sameRes.BestSig.ID != "bugB" || !slices.Equal(sameRes.Best, []uint64{10}) {
		t.Fatalf("SameFailure failed: sig=%s best=%v (want bugB, [10])", sameRes.BestSig, sameRes.Best)
	}
	if sameRes.AlsoFound == nil {
		t.Fatalf("expected AlsoFound to record bugA")
	}
	if sameRes.AlsoFound.Sig.ID != "bugA" || !slices.Equal(sameRes.AlsoFound.Tape, []uint64{2}) {
		t.Fatalf("unexpected AlsoFound: sig=%s tape=%v (want bugA, [2])", sameRes.AlsoFound.Sig, sameRes.AlsoFound.Tape)
	}
	if sameRes.Runs != evalCalls {
		t.Fatalf("total Runs (%d) != exact eval calls (%d)", sameRes.Runs, evalCalls)
	}

	anyRes := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 500, AnyFailure: true}, eval)
	if anyRes.BestSig.ID != "bugA" || !slices.Equal(anyRes.Best, []uint64{2}) {
		t.Fatalf("AnyFailure failed: sig=%s best=%v (want bugA, [2])", anyRes.BestSig, anyRes.Best)
	}
}

func TestDrawWeightedOverflowAndModeConsistency(t *testing.T) {
	// [MaxInt, 1] must NOT overflow int (sum fits cleanly in uint64).
	rng := rand.New(rand.NewPCG(1, 2))
	src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
	idx := src.DrawWeighted([]int{math.MaxInt, 1})
	if idx != 0 && idx != 1 {
		t.Fatalf("unexpected index %d", idx)
	}

	// Negative weights must panic consistently across ALL modes (not just ModeCheck).
	sources := []*tape.Source{
		tape.NewCheckSource(rng, 0.5, tape.Limits{}),
		tape.NewFuzzSource([]byte{0}, tape.Limits{}),
		tape.NewReplaySource([]uint64{0}, tape.Limits{}),
	}
	for i, s := range sources {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = s.DrawWeighted([]int{1, -1})
		}()
		if !panicked {
			t.Fatalf("source mode %d did not reject negative weight", i)
		}
	}
}

func TestFuzzCodecRoundTrip(t *testing.T) {
	choices := []tape.Choice{
		{Value: 0, Max: 0},
		{Value: 1, Max: 1},
		{Value: 0, Max: 1},
		{Value: 255, Max: 255},
		{Value: 256, Max: 256},
		{Value: 12345, Max: 65535},
		{Value: 0xdeadbeef, Max: 0xffffffff},
		{Value: math.MaxUint64 - 7, Max: math.MaxUint64},
	}

	encoded := tape.EncodeFuzzBytes(choices)
	src := tape.NewFuzzSource(encoded, tape.Limits{})
	for i, want := range choices {
		got := src.Draw(want.Max)
		if got != want.Value {
			t.Fatalf("choice %d (Max=%d): fuzz decode got %d, want %d", i, want.Max, got, want.Value)
		}
	}
}

func TestReplayCodecAndStrictValidation(t *testing.T) {
	choices := []tape.Choice{
		{Value: 0, Max: 1},
		{Value: 42, Max: 100},
		{Value: math.MaxUint64, Max: math.MaxUint64},
	}
	spans := []tape.Span{
		{Start: 0, End: 3, Parent: -1, Kind: tape.SpanLabel, Label: "x"},
	}

	encoded := tape.EncodeReplay("TestDemo", choices, spans)
	rd, err := tape.DecodeReplay(encoded, tape.DefaultMaxDraws)
	if err != nil {
		t.Fatalf("DecodeReplay failed: %v", err)
	}
	if rd.Count != 3 || !slices.Equal(rd.Values, []uint64{0, 42, math.MaxUint64}) {
		t.Fatalf("unexpected decoded data: %+v", rd)
	}

	// Exact replay succeeds validation.
	src := tape.NewReplaySource(rd.Values, tape.Limits{})
	id := src.BeginSpan(tape.SpanLabel, "x")
	_ = src.Draw(1)
	_ = src.Draw(100)
	_ = src.Draw(math.MaxUint64)
	src.EndSpan(id)
	if out := src.ValidateReplay(rd.Count, rd.SchemaHash); out != tape.OutcomePass {
		t.Fatalf("exact replay validation failed: %s", out)
	}

	// Swapped label name must fail schema hash validation even with identical Max & Values!
	srcLabel := tape.NewReplaySource(rd.Values, tape.Limits{})
	idL := srcLabel.BeginSpan(tape.SpanLabel, "y")
	_ = srcLabel.Draw(1)
	_ = srcLabel.Draw(100)
	_ = srcLabel.Draw(math.MaxUint64)
	srcLabel.EndSpan(idL)
	if out := srcLabel.ValidateReplay(rd.Count, rd.SchemaHash); out != tape.OutcomeSchemaMismatch {
		t.Fatalf("expected OutcomeSchemaMismatch on changed label, got %s", out)
	}

	// Swapped Max (100 -> 200) must fail schema hash validation.
	src2 := tape.NewReplaySource(rd.Values, tape.Limits{})
	id2 := src2.BeginSpan(tape.SpanLabel, "x")
	_ = src2.Draw(1)
	_ = src2.Draw(200)
	_ = src2.Draw(math.MaxUint64)
	src2.EndSpan(id2)
	if out := src2.ValidateReplay(rd.Count, rd.SchemaHash); out != tape.OutcomeSchemaMismatch {
		t.Fatalf("expected OutcomeSchemaMismatch on changed Max, got %s", out)
	}

	// Custom maxDraws > DefaultMaxDraws must be honored by DecodeReplay.
	if _, err := tape.DecodeReplay("v1:00000000:5:0000000000000000:00", 10); err == nil {
		t.Fatalf("expected error on truncated replay payload")
	}
	if _, err := tape.DecodeReplay("v2:00000000:0:0000000000000000:", 10); err == nil {
		t.Fatalf("expected error on unsupported version")
	}
}
