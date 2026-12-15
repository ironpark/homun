package tape_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

// TestShrinkModeClampStateAwareSequences verifies that ModeShrink's out-of-range clamping
// smoothly realigns downstream state-aware index domains (both single-ref and multi-ref)
// while keeping ModeReplay strictly non-clamping.
func TestShrinkModeClampStateAwareSequences(t *testing.T) {
	// Synthetic state-aware sequence:
	//   - Step kind 0: Acquire(key in 0..3) -> appends key to sorted active set
	//   - Step kind 1: Use(idx into active) -> records use of active[idx]
	//   - Failure: two Uses of key 3 (multi-ref scenario where deleting Acquire(0) shifts
	//     BOTH Use indices from 1 -> 0 simultaneously!).
	evalMultiRef := func(cand []uint64) tape.EvalResult {
		src := tape.NewShrinkSource(cand, tape.Limits{})
		var active []uint64
		usesOf3 := 0
		overrun := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					overrun = true
				}
			}()
			for range 10 {
				sp := src.BeginSpan(tape.SpanElement, "")
				cont := src.Draw(1)
				if cont == 0 {
					src.CancelSpan(sp)
					break
				}
				kind := src.Draw(1)
				if kind == 0 {
					k := src.Draw(3)
					if !slices.Contains(active, k) {
						active = append(active, k)
						slices.Sort(active)
					}
				} else if len(active) > 0 {
					idx := src.Draw(uint64(len(active) - 1))
					if active[idx] == 3 {
						usesOf3++
						if usesOf3 >= 2 {
							src.EndSpan(sp)
							return
						}
					}
				}
				src.EndSpan(sp)
			}
		}()
		out := tape.OutcomePass
		if overrun {
			out = tape.OutcomeOverrun
		} else if usesOf3 >= 2 {
			out = tape.OutcomeFail
		}
		return tape.EvalResult{
			Outcome:   out,
			Choices:   src.Choices(),
			Canonical: src.RawValues(),
			Spans:     src.Spans(),
			Sig:       tape.FailureSig{Kind: tape.FailureAssert, ID: "multi_ref"},
		}
	}

	// [1,0,0] Acquire(0) | [1,0,3] Acquire(3) | [1,1,1] Use(active[1]==3) | [1,1,1] Use(active[1]==3)
	initial := []uint64{1, 0, 0, 1, 0, 3, 1, 1, 1, 1, 1, 1}
	initRes := evalMultiRef(initial)
	if initRes.Outcome != tape.OutcomeFail {
		t.Fatalf("expected initial failure, got %s", initRes.Outcome)
	}
	res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 500}, evalMultiRef)
	if res.Status != tape.ShrinkConverged {
		t.Fatalf("expected converged, got %s", res.Status)
	}
	want := []uint64{1, 0, 3, 1, 1, 0, 1, 1, 0}
	if !slices.Equal(res.Best, want) {
		t.Fatalf("expected exact 3-step global minimum %v, got %v", want, res.Best)
	}

	// ModeReplay must STILL strictly reject out-of-range choices (no clamping in Replay!).
	rSrc := tape.NewReplaySource([]uint64{5}, tape.Limits{})
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				_, panicked = r.(tape.OverrunSignal)
			}
		}()
		_ = rSrc.Draw(1)
	}()
	if !panicked {
		t.Fatalf("ModeReplay must panic OverrunSignal on choice > max")
	}
}

// TestShrinkFinalVerificationRequiresBudget verifies Astra M2: when the run budget runs
// out right after adopting a new best so final canonical re-verification cannot execute,
// Shrink reports ShrinkBudgetExhausted rather than falsely claiming ShrinkConverged.
func TestShrinkFinalVerificationRequiresBudget(t *testing.T) {
	calls := 0
	eval := func(cand []uint64) tape.EvalResult {
		calls++
		// [1] always fails; [0] fails on the first evaluation only (flaky if re-verified).
		out := tape.OutcomePass
		if len(cand) == 1 && (cand[0] == 1 || (cand[0] == 0 && calls == 2)) {
			out = tape.OutcomeFail
		}
		return tape.EvalResult{
			Outcome:   out,
			Choices:   []tape.Choice{{Value: cand[0], Max: 1}},
			Canonical: slices.Clone(cand),
			Sig:       tape.FailureSig{Kind: tape.FailureAssert, ID: "budget_verify"},
		}
	}
	initRes := eval([]uint64{1})
	calls = 0 // reset for Shrink itself: run 1 verifies [1], run 2 adopts [0], 0 budget left to verify [0]
	res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 2}, eval)
	if res.Status != tape.ShrinkBudgetExhausted {
		t.Fatalf("expected ShrinkBudgetExhausted when final verification cannot run, got %s (runs=%d)", res.Status, res.Runs)
	}
}
