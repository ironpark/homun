package tape_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

func BenchmarkShrinkSumThreshold(b *testing.B) {
	// 20 elements each with continue bit + value 50 => sum 1000 >= 100; shrinks to [1, 50, 1, 50, 0].
	var initial []uint64
	for range 20 {
		initial = append(initial, 1, 50)
	}
	initial = append(initial, 0)

	eval := func(cand []uint64) tape.EvalResult {
		src := tape.NewShrinkSource(cand, tape.Limits{})
		var sum uint64
		var overrun bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					overrun = true
				}
			}()
			for i := range 20 {
				sp := src.BeginSpan(tape.SpanElement, "")
				cont := src.Draw(1)
				if cont == 0 {
					src.CancelSpan(sp)
					return
				}
				v := src.Draw(200)
				sum += v
				src.EndSpan(sp)
				if i == 19 {
					_ = src.Draw(0) // uniform frame stop sentinel at maxLen
				}
			}
		}()
		out := tape.OutcomePass
		if overrun {
			out = tape.OutcomeOverrun
		} else if sum >= 100 {
			out = tape.OutcomeFail
		}
		return tape.EvalResult{
			Outcome:   out,
			Choices:   src.Choices(),
			Canonical: src.RawValues(),
			Spans:     src.Spans(),
			Sig:       tape.FailureSig{Kind: tape.FailureAssert, ID: "sum"},
		}
	}

	initRes := eval(initial)
	want := []uint64{1, 50, 1, 50, 0}
	b.ResetTimer()
	for range b.N {
		res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 1000}, eval)
		if res.Status != tape.ShrinkConverged || !slices.Equal(res.Best, want) {
			b.Fatalf("expected converged %v, got status=%s best=%v", want, res.Status, res.Best)
		}
	}
}

func BenchmarkShrinkEqualPairBinarySearch(b *testing.B) {
	// Two equal values >= 6000 in [0..10000]; exercises Pass 4 binary search.
	eval := func(cand []uint64) tape.EvalResult {
		src := tape.NewShrinkSource(cand, tape.Limits{})
		var a, c uint64
		var overrun bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					overrun = true
				}
			}()
			a = src.Draw(10000)
			c = src.Draw(10000)
		}()
		out := tape.OutcomePass
		if overrun {
			out = tape.OutcomeOverrun
		} else if a == c && a >= 6000 {
			out = tape.OutcomeFail
		}
		return tape.EvalResult{
			Outcome:   out,
			Choices:   src.Choices(),
			Canonical: src.RawValues(),
			Spans:     src.Spans(),
			Sig:       tape.FailureSig{Kind: tape.FailureAssert, ID: "eq"},
		}
	}
	initRes := eval([]uint64{9999, 9999})
	b.ResetTimer()
	for range b.N {
		res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 1000}, eval)
		if res.Status != tape.ShrinkConverged || len(res.Best) != 2 || res.Best[0] != 6000 {
			b.Fatalf("unexpected shrink result: %+v", res)
		}
	}
}
