package homun_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

func TestAssertions_AlwaysPassFailShrinkAndFormatting(t *testing.T) {
	// 1. Passing Always + AlwaysOrUnreachable records per-iteration counts (deduped) and clones maps.
	passRes := homun.Run("always_pass", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Always("non_negative", x >= 0)
		ht.Always("non_negative", x >= 0) // duplicate in same iteration counts once
		if x == 10 {
			ht.AlwaysOrUnreachable("exact_ten", x == 10)
		}
	}, homun.WithChecks(60), homun.WithSeed(11), homun.WithStats())
	if !passRes.Passed {
		t.Fatalf("expected always_pass to pass, got:\n%s", passRes.FailureReport)
	}
	if passRes.AlwaysCounts["non_negative"] != 60 {
		t.Fatalf("expected AlwaysCounts['non_negative']=60, got %v", passRes.AlwaysCounts)
	}
	if !strings.Contains(passRes.StatsReport, "[ALWAYS]") || !strings.Contains(passRes.StatsReport, "non_negative") {
		t.Fatalf("expected [ALWAYS] row in StatsReport, got:\n%s", passRes.StatsReport)
	}

	// 2. Failing Always shrinks to minimal counterexample with id=always:<name> and safe msg formatting.
	failRes := homun.Run("always_fail_shrink", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		ht.Always("under_ten", x < 10, "value %d exceeded limit %d", x, 9)
	}, homun.WithChecks(100), homun.WithSeed(7))
	if failRes.Passed {
		t.Fatalf("expected always_fail_shrink to fail")
	}
	if failRes.FailureSig != "id=always:under_ten" {
		t.Fatalf("expected FailureSig id=always:under_ten, got %q", failRes.FailureSig)
	}
	if !strings.Contains(failRes.FailureReport, "value 10 exceeded limit 9") {
		t.Fatalf("expected shrunk value 10 in FailureReport, got:\n%s", failRes.FailureReport)
	}

	// 3. Single-arg message with '%' must NOT suffer printf format-string bug.
	pctRes := homun.Run("always_pct_msg", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 5))
		ht.Always("pct_safe", false, "100% failed at %s %d")
	}, homun.WithChecks(5), homun.WithSeed(1))
	if pctRes.Passed {
		t.Fatalf("expected pct_safe to fail")
	}
	if strings.Contains(pctRes.FailureReport, "%!") {
		t.Fatalf("unexpected printf format error in FailureReport:\n%s", pctRes.FailureReport)
	}
	if !strings.Contains(pctRes.FailureReport, "100% failed at %s %d") {
		t.Fatalf("expected verbatim single-arg message in FailureReport, got:\n%s", pctRes.FailureReport)
	}

	// 4. Zero-arg and non-string multi-arg formatting.
	zeroArgRes := homun.Run("always_zero_arg", func(ht *homun.T) {
		ht.Always("zero_arg", false)
	}, homun.WithChecks(1), homun.WithSeed(1))
	if zeroArgRes.Passed || !strings.Contains(zeroArgRes.FailureReport, `homun: Always("zero_arg") failed`) {
		t.Fatalf("unexpected zero-arg report:\n%s", zeroArgRes.FailureReport)
	}
	nonStrRes := homun.Run("always_non_str_args", func(ht *homun.T) {
		ht.Always("non_str", false, 10, 20)
	}, homun.WithChecks(1), homun.WithSeed(1))
	if nonStrRes.Passed || !strings.Contains(nonStrRes.FailureReport, "10 20") {
		t.Fatalf("unexpected non-string multi-arg report:\n%s", nonStrRes.FailureReport)
	}
}

func TestAssertions_FailureIDIsolationAfterNonFatalError(t *testing.T) {
	// Non-fatal t.Error followed by failing t.Always must preserve the earlier failure's
	// location-based FailureSig rather than hijacking it with id=always:...
	res := homun.Run("always_after_error", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Error("earlier non-fatal failure", x)
		ht.Always("later_invariant", false, "should not overwrite FailureID")
	}, homun.WithChecks(5), homun.WithSeed(1))
	if res.Passed {
		t.Fatalf("expected failure")
	}
	if res.FailureSig == "id=always:later_invariant" || strings.Contains(res.FailureSig, "always:later_invariant") {
		t.Fatalf("Always overwrote prior t.Error FailureSig: got %q", res.FailureSig)
	}

	// Same isolation check for Unreachable after non-fatal t.Error.
	res2 := homun.Run("unreachable_after_error", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		ht.Error("earlier non-fatal failure")
		ht.Unreachable("later_unreachable", "100% bad")
	}, homun.WithChecks(5), homun.WithSeed(1))
	if res2.Passed {
		t.Fatalf("expected failure")
	}
	if strings.Contains(res2.FailureSig, "unreachable:later_unreachable") {
		t.Fatalf("Unreachable overwrote prior t.Error FailureSig: got %q", res2.FailureSig)
	}
	if strings.Contains(res2.FailureReport, "%!") {
		t.Fatalf("unexpected printf format bug in Unreachable report:\n%s", res2.FailureReport)
	}
}

func TestAssertions_AlwaysOrUnreachableAndUnreachable(t *testing.T) {
	// AlwaysOrUnreachable never reached -> passes by default.
	unreached := homun.Run("aou_unreached", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		if x < 0 {
			ht.AlwaysOrUnreachable("never_entered", false)
		}
	}, homun.WithChecks(30), homun.WithSeed(2))
	if !unreached.Passed {
		t.Fatalf("expected AlwaysOrUnreachable unreached branch to pass, got:\n%s", unreached.FailureReport)
	}
	if unreached.AlwaysCounts != nil {
		t.Fatalf("expected nil AlwaysCounts when never reached, got %v", unreached.AlwaysCounts)
	}

	// AlwaysOrUnreachable reached with false -> fails immediately with id=always:<name>.
	aouFail := homun.Run("aou_fail", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 50))
		if x >= 5 {
			ht.AlwaysOrUnreachable("cap_below_5", x < 5, "got %d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(3))
	if aouFail.Passed || aouFail.FailureSig != "id=always:cap_below_5" {
		t.Fatalf("expected id=always:cap_below_5, got passed=%v sig=%q", aouFail.Passed, aouFail.FailureSig)
	}
	if !strings.Contains(aouFail.FailureReport, "got 5") {
		t.Fatalf("expected shrunk counterexample got 5, report:\n%s", aouFail.FailureReport)
	}

	// Unreachable reached -> fails immediately with id=unreachable:<name> and shrinks.
	unrFail := homun.Run("unr_fail", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 50))
		if x >= 7 {
			ht.Unreachable("impossible_branch", "x=%d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(5))
	if unrFail.Passed || unrFail.FailureSig != "id=unreachable:impossible_branch" {
		t.Fatalf("expected id=unreachable:impossible_branch, got passed=%v sig=%q", unrFail.Passed, unrFail.FailureSig)
	}
	if !strings.Contains(unrFail.FailureReport, "x=7") {
		t.Fatalf("expected shrunk x=7, report:\n%s", unrFail.FailureReport)
	}
}

func TestAssertions_SometimesHitMissAndCombinedCoverFailure(t *testing.T) {
	// 1. Sometimes hit passes and records per-iteration hits.
	hitRes := homun.Run("sometimes_hit", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Sometimes("is_zero", x == 0)
		ht.Sometimes("is_zero", x == 0) // duplicate hit in same iter counts once
	}, homun.WithChecks(80), homun.WithSeed(42), homun.WithStats())
	if !hitRes.Passed {
		t.Fatalf("expected sometimes_hit to pass, got:\n%s", hitRes.FailureReport)
	}
	if hitRes.SometimesCounts["is_zero"] <= 0 || hitRes.SometimesCounts["is_zero"] > 80 {
		t.Fatalf("unexpected SometimesCounts: %v", hitRes.SometimesCounts)
	}
	if !strings.Contains(hitRes.StatsReport, "[SOMETIMES]") || !strings.Contains(hitRes.StatsReport, "PASS") {
		t.Fatalf("expected [SOMETIMES] PASS in StatsReport, got:\n%s", hitRes.StatsReport)
	}

	// 2. Sometimes never hit fails post-run.
	missRes := homun.Run("sometimes_miss", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Sometimes("impossible", x > 100)
	}, homun.WithChecks(40), homun.WithSeed(42))
	if missRes.Passed {
		t.Fatalf("expected sometimes_miss to fail")
	}
	if missRes.FailureSig != "assertions" {
		t.Fatalf("expected FailureSig=assertions, got %q", missRes.FailureSig)
	}
	if missRes.SometimesCounts["impossible"] != 0 {
		t.Fatalf("expected SometimesCounts['impossible']==0, got %v", missRes.SometimesCounts)
	}
	if !strings.Contains(missRes.FailureReport, "[SOMETIMES]") || !strings.Contains(missRes.FailureReport, "impossible") {
		t.Fatalf("unexpected FailureReport:\n%s", missRes.FailureReport)
	}

	// 3. Combined Cover + Sometimes + WithExpectReached failures are ALL reported together.
	combRes := homun.Run("combined_post_run_fail", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 1000))
		ht.Cover("impossible_cover", 99, x == 7)
		ht.Sometimes("impossible_sometimes", x < 0)
	}, homun.WithChecks(50), homun.WithSeed(3), homun.WithExpectReached("never_called_branch"))
	if combRes.Passed {
		t.Fatalf("expected combined_post_run_fail to fail")
	}
	if combRes.FailureSig != "coverage+assertions" {
		t.Fatalf("expected FailureSig=coverage+assertions, got %q", combRes.FailureSig)
	}
	for _, want := range []string{"[FAIL] impossible_cover", "[SOMETIMES] impossible_sometimes", "[EXPECT]    never_called_branch"} {
		if !strings.Contains(combRes.FailureReport, want) {
			t.Fatalf("expected %q in combined FailureReport, got:\n%s", want, combRes.FailureReport)
		}
	}
}

func TestAssertions_WithExpectReached(t *testing.T) {
	// Accumulates across multiple WithExpectReached calls and catches dead branches.
	failRes := homun.Run("expect_dead_branch", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Always("reached_always", x >= 0)
		ht.Sometimes("reached_sometimes", x == 5)
		ht.Sometimes("seen_but_zero_hits", x < 0)
		if x < 0 {
			ht.Always("dead_branch", true)
		}
	}, homun.WithChecks(60), homun.WithSeed(10),
		homun.WithExpectReached("reached_always", "dead_branch"),
		homun.WithExpectReached("reached_sometimes", "seen_but_zero_hits"),
	)
	if failRes.Passed {
		t.Fatalf("expected expect_dead_branch to fail")
	}
	if !strings.Contains(failRes.FailureReport, "dead_branch") || !strings.Contains(failRes.FailureReport, "seen_but_zero_hits") {
		t.Fatalf("expected dead_branch and seen_but_zero_hits in report, got:\n%s", failRes.FailureReport)
	}

	// Satisfied by Always, AlwaysOrUnreachable, and Sometimes(_, true).
	passRes := homun.Run("expect_all_reached", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Always("a1", x >= 0)
		if x >= 5 {
			ht.AlwaysOrUnreachable("aou1", x >= 5)
		}
		ht.Sometimes("s1", x == 0)
	}, homun.WithChecks(80), homun.WithSeed(12),
		homun.WithExpectReached("a1"),
		homun.WithExpectReached("aou1", "s1"),
	)
	if !passRes.Passed {
		t.Fatalf("expected expect_all_reached to pass, got:\n%s", passRes.FailureReport)
	}
}

func TestAssertions_AssumeDiscardExclusion(t *testing.T) {
	res := homun.Run("discard_exclusion", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		if x%2 == 0 {
			ht.Always("only_in_discarded", true)
			ht.Sometimes("hit_only_in_discarded", true)
			ht.Assume(false)
		}
		ht.Always("in_passing", true)
		ht.Sometimes("hit_only_in_discarded", false)
	}, homun.WithChecks(40), homun.WithSeed(9), homun.WithExpectReached("only_in_discarded", "in_passing"))

	if res.Passed {
		t.Fatalf("expected discard_exclusion to fail because discarded runs must not count")
	}
	if res.AlwaysCounts["only_in_discarded"] != 0 {
		t.Fatalf("discarded Always was counted: %v", res.AlwaysCounts)
	}
	if res.AlwaysCounts["in_passing"] != 40 {
		t.Fatalf("expected in_passing=40, got %v", res.AlwaysCounts)
	}
	if res.SometimesCounts["hit_only_in_discarded"] != 0 {
		t.Fatalf("discarded Sometimes hit was counted: %v", res.SometimesCounts)
	}
}

func TestAssertions_WorkersAndTargetHandoff(t *testing.T) {
	prop := func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Always("valid_range", x >= 0 && x <= 20)
		if x >= 15 {
			ht.AlwaysOrUnreachable("high_branch", x >= 15)
		}
		ht.Sometimes("hit_high", x >= 15)
	}

	r2 := homun.Run("workers_assert", prop, homun.WithChecks(80), homun.WithSeed(77), homun.WithWorkers(2))
	r4 := homun.Run("workers_assert", prop, homun.WithChecks(80), homun.WithSeed(77), homun.WithWorkers(4))
	if !r2.Passed || !r4.Passed {
		t.Fatalf("expected parallel runs to pass: r2=%s r4=%s", r2.FailureReport, r4.FailureReport)
	}
	if r2.AlwaysCounts["valid_range"] != 80 || r4.AlwaysCounts["valid_range"] != 80 {
		t.Fatalf("unexpected valid_range counts: r2=%v r4=%v", r2.AlwaysCounts, r4.AlwaysCounts)
	}
	if r2.AlwaysCounts["high_branch"] != r4.AlwaysCounts["high_branch"] ||
		r2.SometimesCounts["hit_high"] != r4.SometimesCounts["hit_high"] {
		t.Fatalf("non-deterministic worker counts: r2=(%v,%v) r4=(%v,%v)",
			r2.AlwaysCounts, r2.SometimesCounts, r4.AlwaysCounts, r4.SometimesCounts)
	}

	// Parallel-to-sequential handoff when t.Target activates mid-run:
	// pre-handoff Always/Sometimes counts must be preserved and combined with sequential runs.
	handoffRes := homun.Run("workers_target_handoff", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		ht.Always("always_seen", x >= 0)
		ht.Sometimes("reached_95", x >= 95)
		ht.Target(float64(x))
	}, homun.WithChecks(80), homun.WithSeed(33), homun.WithWorkers(4), homun.WithExpectReached("always_seen", "reached_95"))
	if !handoffRes.Passed {
		t.Fatalf("expected handoff run to pass, got:\n%s", handoffRes.FailureReport)
	}
	if handoffRes.AlwaysCounts["always_seen"] != 80 {
		t.Fatalf("expected AlwaysCounts['always_seen']==80 across parallel+sequential handoff, got %d", handoffRes.AlwaysCounts["always_seen"])
	}
	if handoffRes.SometimesCounts["reached_95"] <= 0 {
		t.Fatalf("expected targeted search to hit reached_95, got %v", handoffRes.SometimesCounts)
	}
}

func TestAssertions_CoverageGuidedUnlocksRareSometimes(t *testing.T) {
	// 4 nested equality gates over [0, 15] using ONLY t.Sometimes (no t.Label, no t.Target).
	// Random chance of hitting stage4 = 1 / 65,536.
	prop := func(ht *homun.T) {
		a := ht.Draw("a", gen.IntRange(0, 15))
		b := ht.Draw("b", gen.IntRange(0, 15))
		c := ht.Draw("c", gen.IntRange(0, 15))
		d := ht.Draw("d", gen.IntRange(0, 15))
		s1 := a == 7
		ht.Sometimes("s1", s1)
		s2 := s1 && b == 11
		ht.Sometimes("s2", s2)
		s3 := s2 && c == 13
		ht.Sometimes("s3", s3)
		s4 := s3 && d == 15
		ht.Sometimes("s4", s4)
	}

	plain := homun.Run("sometimes_maze_plain", prop, homun.WithSeed(2026), homun.WithChecks(500))
	if plain.Passed {
		t.Fatalf("sanity check: expected plain random run to miss 1-in-65k Sometimes s4")
	}

	guided := homun.Run("sometimes_maze_guided", prop,
		homun.WithSeed(2026),
		homun.WithChecks(2000),
		homun.WithCoverageGuided(),
		homun.WithSwarm(),
		homun.WithStats(),
	)
	if !guided.Passed {
		t.Fatalf("expected WithCoverageGuided() to unlock rare Sometimes s4, got:\n%s\nstats:\n%s",
			guided.FailureReport, guided.StatsReport)
	}
	if guided.SometimesCounts["s4"] <= 0 {
		t.Fatalf("expected s4 hits > 0, got %v", guided.SometimesCounts)
	}
}

func TestAssertions_WithMaxFailures(t *testing.T) {
	res := homun.Run("multi_fail_assertions", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Sometimes("never_hit_suppressed_by_failures", false)
		if x >= 15 {
			ht.Always("under_15", false, "x=%d", x)
		}
		if x == 3 {
			ht.Unreachable("forbidden_three", "got 3")
		}
	}, homun.WithChecks(200), homun.WithSeed(42), homun.WithMaxFailures(2), homun.WithExpectReached("never_called"))
	if res.Passed {
		t.Fatalf("expected multi-failure run to fail")
	}
	if len(res.Failures) != 2 {
		t.Fatalf("expected 2 distinct collected failures, got %d:\n%s", len(res.Failures), res.FailureReport)
	}
	sigs := map[string]bool{}
	for _, f := range res.Failures {
		sigs[f.FailureSig] = true
	}
	if !sigs["id=always:under_15"] || !sigs["id=unreachable:forbidden_three"] {
		t.Fatalf("expected both always:under_15 and unreachable:forbidden_three, got %v", sigs)
	}
}

func TestAssertions_ReplayBehaviorAndZeroTapeDraws(t *testing.T) {
	// Capture a replay token for an Always failure without extra choices.
	baseFail := homun.Run("replay_assert_prop", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		if x >= 5 {
			ht.Fatalf("boom %d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(9))

	assertFail := homun.Run("replay_assert_prop", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Sometimes("s", x == 0)
		ht.Always("lt5", x < 5)
	}, homun.WithChecks(50), homun.WithSeed(9))

	if baseFail.Replay == "" || baseFail.Replay != assertFail.Replay {
		t.Fatalf("assertions must draw zero Choice-Tape values: base=%q assert=%q", baseFail.Replay, assertFail.Replay)
	}

	// Replaying the same tape against the failing Always property MUST fail immediately with matching schema.
	out, schemaOut, err := homun.ReplayRawForTest(t, assertFail.Replay, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Sometimes("s", x == 0)
		ht.Always("lt5", x < 5)
	})
	if err != nil || out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
		t.Fatalf("expected Replay Always failure with matching schema, got out=%s schema=%s err=%v", out, schemaOut, err)
	}

	// Replaying against Unreachable MUST fail immediately.
	outU, schemaU, errU := homun.ReplayRawForTest(t, assertFail.Replay, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 20))
		ht.Unreachable("replayed_unreachable")
	})
	if errU != nil || outU != tape.OutcomeFail || schemaU != tape.OutcomePass {
		t.Fatalf("expected Replay Unreachable failure with matching schema, got out=%s schema=%s err=%v", outU, schemaU, errU)
	}

	// Replaying the same tape against a fixed property that has an unhit Sometimes + WithExpectReached
	// MUST PASS (post-run checks are disabled in Replay).
	homun.Replay(t, assertFail.Replay, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Sometimes("never_hit_in_single_replay", false)
		ht.Always("fixed_lt100", x < 100)
	}, homun.WithIgnorePropHash(), homun.WithExpectReached("never_reached_in_replay"))

	// Fuzz mode: Always(_, false) and Unreachable fail immediately; Sometimes(_, false) passes.
	if fOut := homun.EvalFuzzBytesForTest(t, []byte{1, 2, 3}, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 20))
		ht.Sometimes("never_hit_in_fuzz", false)
		ht.Always("ok", true)
	}); fOut != tape.OutcomePass {
		t.Fatalf("expected Fuzz with unhit Sometimes to pass, got %s", fOut)
	}
	if fOut := homun.EvalFuzzBytesForTest(t, []byte{1, 2, 3}, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 20))
		ht.Always("always_bad", false)
	}); fOut != tape.OutcomeFail {
		t.Fatalf("expected Fuzz Always(false) to fail, got %s", fOut)
	}
	if fOut := homun.EvalFuzzBytesForTest(t, []byte{1, 2, 3}, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 20))
		ht.Unreachable("fuzz_unreachable")
	}); fOut != tape.OutcomeFail {
		t.Fatalf("expected Fuzz Unreachable to fail, got %s", fOut)
	}
}

func TestAssertions_EnvStatsFormatting(t *testing.T) {
	t.Setenv("HOMUN_STATS", "1")
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Always("nonneg", x >= 0)
		ht.Sometimes("is_even", x%2 == 0)
	}, homun.WithChecks(30), homun.WithSeed(5), homun.WithNoCache())
}

func TestAssertions_EmptyNamePanics(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected WithExpectReached empty name to panic")
			}
		}()
		homun.WithExpectReached("ok", "")
	}()

	checkIterPanic := func(label string, fn func(ht *homun.T)) {
		t.Helper()
		panicked := false
		res := homun.Run(label, func(ht *homun.T) {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn(ht)
		}, homun.WithChecks(1), homun.WithSeed(1))
		if !res.Passed || !panicked {
			t.Fatalf("expected %s to panic synchronously (passed=%v panicked=%v)", label, res.Passed, panicked)
		}
	}

	checkIterPanic("Always_empty", func(ht *homun.T) { ht.Always("", true) })
	checkIterPanic("AlwaysOrUnreachable_empty", func(ht *homun.T) { ht.AlwaysOrUnreachable("", true) })
	checkIterPanic("Sometimes_empty", func(ht *homun.T) { ht.Sometimes("", true) })
	checkIterPanic("Unreachable_empty", func(ht *homun.T) { ht.Unreachable("") })
}
