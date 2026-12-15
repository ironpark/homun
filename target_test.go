package homun_test

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestTargetBenchmarks(t *testing.T) {
	t.Run("narrow_integer_window", func(t *testing.T) {
		const seeds = 40
		prop := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100_000))
			dist := x - 42_195
			if dist < 0 {
				dist = -dist
			}
			ht.Target(-float64(dist))
			if dist <= 5 {
				ht.Fatalf("hit narrow window: x=%d", x)
			}
		}

		targetedFound := 0
		randomFound := 0
		var sampleReplay string
		for seed := uint64(1); seed <= seeds; seed++ {
			resT := homun.Run("narrow_int", prop, homun.WithSeed(seed), homun.WithChecks(300))
			if !resT.Passed {
				targetedFound++
				if sampleReplay == "" {
					sampleReplay = resT.Replay
				}
			}
			resR := homun.Run("narrow_int", prop, homun.WithSeed(seed), homun.WithChecks(300), homun.WithNoTargeting())
			if !resR.Passed {
				randomFound++
			}
		}
		t.Logf("narrow integer (300 checks, %d seeds): targeted=%d, random=%d", seeds, targetedFound, randomFound)
		if targetedFound < seeds*80/100 {
			t.Fatalf("targeted found only %d/%d seeds (want >= 80%%)", targetedFound, seeds)
		}
		if targetedFound <= randomFound {
			t.Fatalf("targeted (%d) did not outperform random (%d)", targetedFound, randomFound)
		}
		// Verify strict Replay against fixed property succeeds with exact schema match and reproduces x in [42190, 42200].
		var replayedX int
		fixedProp := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100_000))
			replayedX = x
			dist := x - 42_195
			if dist < 0 {
				dist = -dist
			}
			ht.Target(-float64(dist))
		}
		homun.Replay(t, sampleReplay, fixedProp, homun.WithIgnorePropHash())
		if replayedX < 42_190 || replayedX > 42_200 {
			t.Fatalf("replayed x = %d, want in [42190, 42200]", replayedX)
		}
	})

	t.Run("slice_sum_growth", func(t *testing.T) {
		const seeds = 30
		prop := func(ht *homun.T) {
			xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
			sum := 0
			for _, v := range xs {
				sum += v
			}
			ht.Target(float64(sum))
			if sum >= 3500 {
				ht.Fatalf("sum too large: %d (len=%d)", sum, len(xs))
			}
		}

		targetedFound := 0
		randomFound := 0
		var sampleReplay string
		for seed := uint64(1); seed <= seeds; seed++ {
			resT := homun.Run("slice_sum", prop, homun.WithSeed(seed), homun.WithChecks(500))
			if !resT.Passed {
				targetedFound++
				if sampleReplay == "" {
					sampleReplay = resT.Replay
				}
			}
			resR := homun.Run("slice_sum", prop, homun.WithSeed(seed), homun.WithChecks(500), homun.WithNoTargeting())
			if !resR.Passed {
				randomFound++
			}
		}
		t.Logf("slice sum >= 3500 (500 checks, %d seeds): targeted=%d, random=%d", seeds, targetedFound, randomFound)
		if targetedFound < seeds*70/100 {
			t.Fatalf("targeted found only %d/%d seeds (want >= 70%%)", targetedFound, seeds)
		}
		if targetedFound <= randomFound {
			t.Fatalf("targeted (%d) did not outperform random (%d)", targetedFound, randomFound)
		}
		if sampleReplay == "" {
			t.Fatal("expected at least one replay token from slice sum failure")
		}
		fixedProp := func(ht *homun.T) {
			xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
			sum := 0
			for _, v := range xs {
				sum += v
			}
			ht.Target(float64(sum))
		}
		homun.Replay(t, sampleReplay, fixedProp, homun.WithIgnorePropHash())
	})

	t.Run("float_precision", func(t *testing.T) {
		const seeds = 20
		prop := func(ht *homun.T) {
			x := ht.Draw("x", gen.FloatRange(0.0, 1.0))
			dist := math.Abs(x - 0.7313)
			ht.Target(-dist)
			if dist < 1e-4 {
				ht.Fatalf("hit float target: x=%g", x)
			}
		}

		targetedFound := 0
		randomFound := 0
		for seed := uint64(1); seed <= seeds; seed++ {
			resT := homun.Run("float_target", prop, homun.WithSeed(seed), homun.WithChecks(1000))
			if !resT.Passed {
				targetedFound++
			}
			resR := homun.Run("float_target", prop, homun.WithSeed(seed), homun.WithChecks(1000), homun.WithNoTargeting())
			if !resR.Passed {
				randomFound++
			}
		}
		t.Logf("float precision (1000 checks, %d seeds): targeted=%d, random=%d", seeds, targetedFound, randomFound)
		if targetedFound < seeds*80/100 {
			t.Fatalf("float targeted found only %d/%d seeds (want >= 80%%)", targetedFound, seeds)
		}
		if targetedFound <= randomFound {
			t.Fatalf("float targeted (%d) did not outperform random (%d)", targetedFound, randomFound)
		}
	})

	t.Run("multi_target_named", func(t *testing.T) {
		prop := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 1_000_000))
			y := ht.Draw("y", gen.IntRange(0, 1_000_000))
			ht.TargetNamed("near_pi", -math.Abs(float64(x-314_159)))
			ht.TargetNamed("near_e", -math.Abs(float64(y-271_828)))
		}

		var sumXT, sumYT, sumXR, sumYR float64
		const seeds = 15
		for seed := uint64(1); seed <= seeds; seed++ {
			resT := homun.Run("multi", prop, homun.WithSeed(seed), homun.WithChecks(300))
			if !resT.Passed {
				t.Fatalf("seed %d unexpectedly failed: %s", seed, resT.FailureReport)
			}
			resR := homun.Run("multi", prop, homun.WithSeed(seed), homun.WithChecks(300), homun.WithNoTargeting())
			sumXT += resT.TargetBest["near_pi"]
			sumYT += resT.TargetBest["near_e"]
			sumXR += resR.TargetBest["near_pi"]
			sumYR += resR.TargetBest["near_e"]
		}
		avgXT, avgYT := sumXT/seeds, sumYT/seeds
		avgXR, avgYR := sumXR/seeds, sumYR/seeds
		t.Logf("multi-target avg best: targeted=(%.1f, %.1f), random=(%.1f, %.1f)", avgXT, avgYT, avgXR, avgYR)
		if avgXT <= avgXR || avgYT <= avgYR {
			t.Fatalf("multi-target did not beat random on both labels: targeted=(%.1f, %.1f) vs random=(%.1f, %.1f)", avgXT, avgYT, avgXR, avgYR)
		}
		if avgXT < -500 || avgYT < -500 {
			t.Fatalf("multi-target convergence too weak: targeted=(%.1f, %.1f)", avgXT, avgYT)
		}
	})
}

func TestTargetInvariantsAndEdgeCases(t *testing.T) {
	t.Run("non_targeted_bit_for_bit_identical", func(t *testing.T) {
		var seqNoCall, seqWithNoTarget []int
		propNoCall := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(-1000, 1000))
			seqNoCall = append(seqNoCall, x)
		}
		propWithCall := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(-1000, 1000))
			ht.Target(float64(x))
			seqWithNoTarget = append(seqWithNoTarget, x)
		}

		res1 := homun.Run("plain", propNoCall, homun.WithSeed(777), homun.WithChecks(60))
		res2 := homun.Run("disabled", propWithCall, homun.WithSeed(777), homun.WithChecks(60), homun.WithNoTargeting())
		if !res1.Passed || !res2.Passed {
			t.Fatalf("unexpected failure: res1=%v res2=%v", res1.Passed, res2.Passed)
		}
		if !slices.Equal(seqNoCall, seqWithNoTarget) {
			t.Fatalf("WithNoTargeting changed generated trace:\nplain:    %v\ndisabled: %v", seqNoCall, seqWithNoTarget)
		}
		if res1.TargetBest != nil {
			t.Fatalf("expected nil TargetBest when Target never called, got %v", res1.TargetBest)
		}
		if _, ok := res2.TargetBest[""]; !ok {
			t.Fatalf("expected passive TargetBest[\"\"] under WithNoTargeting, got %v", res2.TargetBest)
		}
	})

	t.Run("determinism_under_same_seed", func(t *testing.T) {
		prop := func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 50_000))
			ht.Target(-math.Abs(float64(x - 12_345)))
			if x == 12_345 {
				ht.Fatalf("found 12345")
			}
		}
		r1 := homun.Run("det", prop, homun.WithSeed(2026), homun.WithChecks(250))
		r2 := homun.Run("det", prop, homun.WithSeed(2026), homun.WithChecks(250))
		if r1.Passed != r2.Passed || r1.Checks != r2.Checks || r1.Replay != r2.Replay || r1.TargetBest[""] != r2.TargetBest[""] {
			t.Fatalf("non-deterministic targeted run:\nr1=%+v\nr2=%+v", r1, r2)
		}
	})

	t.Run("negative_scores_and_negative_zero_and_repeated_max", func(t *testing.T) {
		res := homun.Run("neg", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(10, 20))
			// Multiple calls per iteration must keep max; negative values must not be masked by 0.
			ht.Target(-1000.0)
			ht.Target(-float64(x))
			ht.Target(-500.0)
			ht.TargetNamed("negzero", math.Copysign(0, -1))
		}, homun.WithSeed(9), homun.WithChecks(80))
		if !res.Passed {
			t.Fatalf("unexpected failure: %s", res.FailureReport)
		}
		if got := res.TargetBest[""]; got != -10.0 {
			t.Fatalf("TargetBest[\"\"] = %g, want -10", got)
		}
		if nz := res.TargetBest["negzero"]; nz != 0 || math.Signbit(nz) {
			t.Fatalf("TargetBest[\"negzero\"] = %g (signbit=%v), want +0.0", nz, math.Signbit(nz))
		}
	})

	t.Run("nan_and_inf_panic_in_all_modes", func(t *testing.T) {
		badScores := []struct {
			name  string
			score float64
		}{
			{"NaN", math.NaN()},
			{"+Inf", math.Inf(1)},
			{"-Inf", math.Inf(-1)},
		}
		for _, tc := range badScores {
			prop := func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
				ht.Target(tc.score)
			}
			// Normal Run
			res := homun.Run("bad_"+tc.name, prop, homun.WithSeed(1), homun.WithChecks(5))
			if res.Passed || !strings.Contains(res.FailureReport, "finite") {
				t.Fatalf("Run(%s): expected non-finite panic failure, got passed=%v report=%s", tc.name, res.Passed, res.FailureReport)
			}
			// WithNoTargeting must STILL reject NaN/±Inf
			resOff := homun.Run("bad_off_"+tc.name, prop, homun.WithSeed(1), homun.WithChecks(5), homun.WithNoTargeting())
			if resOff.Passed || !strings.Contains(resOff.FailureReport, "finite") {
				t.Fatalf("WithNoTargeting(%s): expected non-finite panic failure, got passed=%v report=%s", tc.name, resOff.Passed, resOff.FailureReport)
			}
		}
	})

	t.Run("assume_discards_do_not_exhaust_budget_or_poison_frontier", func(t *testing.T) {
		res := homun.Run("discard_safe", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 1000))
			// Emit high score before Assume(false) on odd values; discarded runs must NOT update TargetBest.
			if x%2 != 0 {
				ht.Target(999_999.0)
				ht.Assume(false)
			}
			ht.Target(float64(x))
		}, homun.WithSeed(17), homun.WithChecks(120), homun.WithMaxDiscards(500))
		if !res.Passed {
			t.Fatalf("unexpected failure (gave up or failed): %s", res.FailureReport)
		}
		if got := res.TargetBest[""]; got > 1000.0 {
			t.Fatalf("discarded run poisoned TargetBest: got %g, want <= 1000", got)
		}
		if got := res.TargetBest[""]; got < 900.0 {
			t.Fatalf("targeted search failed to approach 1000 under Assume filter: got %g", got)
		}
	})

	t.Run("cover_evaluated_on_unbiased_sample", func(t *testing.T) {
		// Targeting drives x toward 1000, away from x < 300; Cover("low", 20, x < 300)
		// holds ~30% in unbiased ModeCheck runs and must NOT spuriously fail under targeting.
		falseFails := 0
		for seed := uint64(1); seed <= 25; seed++ {
			res := homun.Run("cover_unbiased", func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 1000))
				ht.Target(float64(x))
				ht.Cover("low", 20, x < 300)
			}, homun.WithSeed(seed), homun.WithChecks(400), homun.WithStats())
			if !res.Passed {
				falseFails++
			}
			if res.CoverChecks <= 0 || res.CoverChecks >= res.Checks {
				t.Fatalf("seed %d: expected 0 < CoverChecks < Checks, got CoverChecks=%d Checks=%d", seed, res.CoverChecks, res.Checks)
			}
			if seed == 1 && !strings.Contains(res.StatsReport, "homun: targeted search") {
				t.Fatalf("WithStats missing target summary:\n%s", res.StatsReport)
			}
		}
		if falseFails > 0 {
			t.Fatalf("Cover had %d/25 false failures when targeting biased away from covered region", falseFails)
		}
	})

	t.Run("cover_no_warmup_size_bias", func(t *testing.T) {
		// Regression (Astra #1): SliceOf length depends on size ramp. Evaluating Cover on
		// post-warmup low-discrepancy full-ramp samples avoids warmup (size < 0.1) skew.
		prop := func(ht *homun.T) {
			xs := ht.Draw("xs", gen.SliceOf(gen.Const(1), 0, 64))
			ht.Target(float64(len(xs)))
			ht.Cover("long", 55, len(xs) >= 10)
		}
		res := homun.Run("cover_size_ramp", prop, homun.WithSeed(1), homun.WithChecks(2000), homun.WithStats())
		if !res.Passed {
			t.Fatalf("size-dependent Cover falsely failed under targeting:\n%s\nstats:\n%s", res.FailureReport, res.StatsReport)
		}
		if res.CoverChecks < 200 {
			t.Fatalf("expected substantial post-warmup unbiased sample, got CoverChecks=%d", res.CoverChecks)
		}
	})

	t.Run("cover_failure_preserves_stats_and_ignores_mutated_only_cover", func(t *testing.T) {
		// Regression (Astra S1): Cover called ONLY on a mutated branch must not fail 0/N on unbiased sample.
		resOnlyMut := homun.Run("cover_only_mut", func(ht *homun.T) {
			b := ht.Draw("b", homun.Custom(func(s *homun.Source) bool { return s.DrawBool(0.0) }))
			x := ht.Draw("x", gen.IntRange(0, 100))
			ht.Target(float64(x))
			if b {
				ht.Cover("onlymut", 90, true)
			}
		}, homun.WithSeed(1), homun.WithChecks(150))
		if !resOnlyMut.Passed {
			t.Fatalf("mutated-only Cover falsely failed: %s", resOnlyMut.FailureReport)
		}

		// Regression (Astra S2): Cover failure must still populate StatsReport when WithStats() is set.
		resFail := homun.Run("cover_fail_stats", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 1000))
			ht.Target(float64(x))
			ht.Cover("impossible", 50, false)
		}, homun.WithSeed(1), homun.WithChecks(200), homun.WithStats())
		if resFail.Passed || resFail.FailureSig != "coverage" {
			t.Fatalf("expected coverage failure, got passed=%v sig=%q", resFail.Passed, resFail.FailureSig)
		}
		if !strings.Contains(resFail.StatsReport, "homun: targeted search") {
			t.Fatalf("expected StatsReport on coverage failure, got %q", resFail.StatsReport)
		}
	})

	t.Run("flat_target_preserves_random_diversity", func(t *testing.T) {
		// Regression (Fable M1): constant Target(0) must not activate mutations or alter trace/CoverChecks.
		var seqFlat, seqNoTarget []int
		resFlat := homun.Run("flat", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 1000))
			ht.Target(0)
			ht.Cover("half", 20, x < 500)
			seqFlat = append(seqFlat, x)
		}, homun.WithSeed(33), homun.WithChecks(100))
		resNoTarget := homun.Run("flat_off", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 1000))
			ht.Target(0)
			ht.Cover("half", 20, x < 500)
			seqNoTarget = append(seqNoTarget, x)
		}, homun.WithSeed(33), homun.WithChecks(100), homun.WithNoTargeting())
		if !resFlat.Passed || !resNoTarget.Passed {
			t.Fatalf("unexpected failure: flat=%v off=%v", resFlat.Passed, resNoTarget.Passed)
		}
		if !slices.Equal(seqFlat, seqNoTarget) {
			t.Fatal("flat Target(0) diverged from pure ModeCheck")
		}
		if resFlat.CoverChecks != resFlat.Checks {
			t.Fatalf("flat Target(0) CoverChecks=%d, want Checks=%d", resFlat.CoverChecks, resFlat.Checks)
		}
	})

	t.Run("cover_checks_eq_warmup_plus_one_never_drops_cover", func(t *testing.T) {
		// Regression (Astra M6): checks=9 (warmup=8, 1 check left) must NOT start the first
		// mutation on the final check and drop existing Cover requirements with CoverChecks=0.
		res := homun.Run("cover_edge_9", func(ht *homun.T) {
			v := ht.Draw("v", gen.UintRange[uint64](0, 100))
			ht.Target(float64(v))
			ht.Cover("never", 100, false)
		}, homun.WithSeed(1), homun.WithChecks(9), homun.WithStats())
		if res.Passed || res.FailureSig != "coverage" {
			t.Fatalf("expected coverage failure at checks=9, got passed=%v sig=%q coverChecks=%d",
				res.Passed, res.FailureSig, res.CoverChecks)
		}
		if res.CoverChecks == 0 {
			t.Fatalf("expected non-zero CoverChecks, got 0")
		}
		if !strings.Contains(res.StatsReport, "never") {
			t.Fatalf("expected 'never' cover row in StatsReport, got:\n%s", res.StatsReport)
		}
	})

	t.Run("conditional_warmup_cover_not_dropped", func(t *testing.T) {
		// Regression (Subagent M3): a conditional Cover registered during warmup
		// must NOT be silently dropped when that branch is not hit in post-warmup unbiased checks.
		calls := 0
		res := homun.Run("cond_warmup_cover", func(ht *homun.T) {
			calls++
			x := ht.Draw("x", gen.IntRange(0, 100))
			if calls <= 3 {
				ht.Cover("warmup_only_impossible", 99, false)
			}
			ht.Target(float64(x))
		}, homun.WithSeed(1), homun.WithChecks(100))
		if res.Passed || res.FailureSig != "coverage" {
			t.Fatalf("expected conditional warmup Cover to fail coverage, got passed=%v sig=%q coverChecks=%d",
				res.Passed, res.FailureSig, res.CoverChecks)
		}
	})

	t.Run("signed_int_zigzag_shrink_converges", func(t *testing.T) {
		// Regression (Opus M2): gen.Int() uses zigzag encoding where positives are odd ranks;
		// parity-preserving binary search must converge cleanly to 1001 across all seeds.
		for seed := uint64(1); seed <= 10; seed++ {
			var shrunkVal int
			res := homun.Run("int_zigzag_shrink", func(ht *homun.T) {
				x := ht.Draw("x", gen.Int())
				if x > 1000 {
					shrunkVal = x
					ht.Fatalf("x=%d > 1000", x)
				}
			}, homun.WithSeed(seed), homun.WithChecks(200))
			if res.Passed {
				continue
			}
			if res.ShrinkStatus != "converged" || shrunkVal != 1001 {
				t.Fatalf("seed %d: expected converged x=1001, got status=%s x=%d (runs=%d)",
					seed, res.ShrinkStatus, shrunkVal, res.ShrinkRuns)
			}
		}
	})
}
