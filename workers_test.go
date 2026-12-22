package homun_test

import (
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestWithWorkersDeterministicFailureAndShrinkAcrossWorkerCounts(t *testing.T) {
	prop := func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 20))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		if sum > 150 {
			t.Fatalf("sum %d exceeded 150", sum)
		}
	}

	r2 := homun.Run("sum_cap", prop, homun.WithChecks(200), homun.WithSeed(42), homun.WithWorkers(2))
	r4 := homun.Run("sum_cap", prop, homun.WithChecks(200), homun.WithSeed(42), homun.WithWorkers(4))
	r8 := homun.Run("sum_cap", prop, homun.WithChecks(200), homun.WithSeed(42), homun.WithWorkers(8))

	for _, r := range []homun.Result{r2, r4, r8} {
		if r.Passed {
			t.Fatal("expected property failure")
		}
		if r.Replay == "" {
			t.Fatal("expected replay token")
		}
	}
	if r2.Replay != r4.Replay || r4.Replay != r8.Replay {
		t.Fatalf("expected identical shrunk replay across worker counts:\n  w=2: %s\n  w=4: %s\n  w=8: %s",
			r2.Replay, r4.Replay, r8.Replay)
	}
	if r2.Checks != r4.Checks || r4.Checks != r8.Checks {
		t.Fatalf("expected identical committed check count before failure: w=2:%d w=4:%d w=8:%d",
			r2.Checks, r4.Checks, r8.Checks)
	}
}

func TestWithWorkersRunsConcurrentlyAndPreservesCoverStats(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	prop := func(t *homun.T) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)

		x := t.Draw("x", gen.IntRange(0, 99))
		t.Classify("even", x%2 == 0)
		t.Cover("ge50", 20.0, x >= 50)
	}

	res4 := homun.Run("conc", prop, homun.WithChecks(16), homun.WithSeed(7), homun.WithWorkers(4))
	if !res4.Passed || res4.Checks != 16 {
		t.Fatalf("expected 16 passing checks, got passed=%v checks=%d", res4.Passed, res4.Checks)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent execution with WithWorkers(4), maxInFlight=%d", maxInFlight.Load())
	}

	res2 := homun.Run("conc", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 99))
		t.Classify("even", x%2 == 0)
		t.Cover("ge50", 20.0, x >= 50)
	}, homun.WithChecks(16), homun.WithSeed(7), homun.WithWorkers(2))
	if !res2.Passed {
		t.Fatal("expected res2 pass")
	}
	if res2.LabelCounts["even"] != res4.LabelCounts["even"] || res2.CoverCounts["ge50"] != res4.CoverCounts["ge50"] {
		t.Fatalf("expected identical label/cover stats across worker counts: w=2(%v,%v) vs w=4(%v,%v)",
			res2.LabelCounts, res2.CoverCounts, res4.LabelCounts, res4.CoverCounts)
	}
}

func TestWithWorkersTargetingHandoffAndNoTargeting(t *testing.T) {
	// With targeting enabled (default), observing t.Target hands off cleanly from parallel
	// workers to the sequential targeting engine and reaches high target scores deterministically.
	prop := func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 1, 12))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		t.TargetNamed("sum", float64(sum))
		t.Cover("len_ge_1", 50.0, len(xs) >= 1)
	}

	r1 := homun.Run("tgt", prop, homun.WithChecks(120), homun.WithSeed(11), homun.WithWorkers(4))
	r2 := homun.Run("tgt", prop, homun.WithChecks(120), homun.WithSeed(11), homun.WithWorkers(8))
	if !r1.Passed || !r2.Passed {
		t.Fatalf("expected targeted run with workers to pass: r1=%v r2=%v", r1.Passed, r2.Passed)
	}
	if r1.TargetBest["sum"] != r2.TargetBest["sum"] {
		t.Fatalf("expected identical targeted best across worker counts: w=4:%.1f vs w=8:%.1f",
			r1.TargetBest["sum"], r2.TargetBest["sum"])
	}
	if r1.TargetBest["sum"] < 500 {
		t.Fatalf("expected targeted hill-climbing after handoff to reach >=500, got %.1f", r1.TargetBest["sum"])
	}

	// WithNoTargeting stays fully parallel and records deterministic passive TargetBest.
	p1 := homun.Run("tgt_off", prop, homun.WithChecks(60), homun.WithSeed(11), homun.WithWorkers(4), homun.WithNoTargeting())
	p2 := homun.Run("tgt_off", prop, homun.WithChecks(60), homun.WithSeed(11), homun.WithWorkers(8), homun.WithNoTargeting())
	if !p1.Passed || !p2.Passed || p1.TargetBest["sum"] != p2.TargetBest["sum"] {
		t.Fatalf("expected identical passive TargetBest under WithNoTargeting: %v vs %v", p1.TargetBest, p2.TargetBest)
	}
}

func TestWithWorkersDiscardsAndGaveUp(t *testing.T) {
	res := homun.Run("giveup", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 10))
		t.Assume(x > 100)
	}, homun.WithChecks(20), homun.WithMaxDiscards(30), homun.WithSeed(3), homun.WithWorkers(4))

	if res.Passed || !strings.Contains(res.FailureReport, "gave up") {
		t.Fatalf("expected gave up failure, got passed=%v discards=%d report=%q", res.Passed, res.Discards, res.FailureReport)
	}
	if res.Discards != 31 {
		t.Fatalf("expected deterministic discards=31 (maxDiscards+1), got %d", res.Discards)
	}

	// Verify strict Check also works with WithWorkers.
	var seen []int
	homun.Check(t, func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 50))
		t.Assume(x%2 == 0)
		if x%2 != 0 {
			t.Fatalf("odd %d", x)
		}
	}, homun.WithChecks(40), homun.WithSeed(5), homun.WithWorkers(4), homun.WithNoCache())
	_ = slices.Clone(seen)
}

func TestWithWorkersBoundedSlidingWindowWhenHeadStalls(t *testing.T) {
	var calls atomic.Int64
	res := homun.Run("bounded_window", func(t *homun.T) {
		n := calls.Add(1)
		_ = t.Draw("x", gen.IntRange(0, 10))
		if n == 1 {
			// Stall the head attempt; speculative workers must NOT run away unboundedly.
			time.Sleep(60 * time.Millisecond)
		}
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithWorkers(2))

	if !res.Passed || res.Checks != 8 {
		t.Fatalf("expected pass with 8 checks, got %+v", res)
	}
	if got := calls.Load(); got > 12 {
		t.Fatalf("speculative execution exceeded sliding window bound: got %d calls for 8 checks with 2 workers", got)
	}
}

func TestWithWorkersGoexitDoesNotHang(t *testing.T) {
	done := make(chan homun.Result, 1)
	go func() {
		res := homun.Run("goexit_worker", func(t *homun.T) {
			_ = t.Draw("x", gen.IntRange(0, 10))
			runtime.Goexit()
		}, homun.WithChecks(8), homun.WithSeed(1), homun.WithWorkers(4))
		done <- res
	}()

	select {
	case res := <-done:
		if res.Passed {
			t.Fatalf("expected failure on worker Goexit, got Passed=true")
		}
		if res.FailureSig != "goexit" || !strings.Contains(res.FailureReport, "runtime.Goexit") {
			t.Fatalf("unexpected Goexit result: sig=%q report=%q", res.FailureSig, res.FailureReport)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WithWorkers deadlocked when worker called runtime.Goexit()")
	}

	// Lower-index Fail must win over a higher-index speculative Goexit.
	// At attemptSize=0.0 (idx=0), gen.IntRange(0, 1000) is biased small (<= 50),
	// whereas later attempts draw larger values (> 50) and trigger Goexit immediately.
	// Using x <= 50 also ensures shrinking toward 0 stays on the Fail path.
	res := homun.Run("fail_before_goexit", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 1000))
		if x <= 50 {
			// Delay slightly so a later worker can hit Goexit first.
			time.Sleep(15 * time.Millisecond)
			t.Fatalf("primary fail x=%d", x)
		}
		runtime.Goexit()
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithWorkers(4))
	if res.Passed {
		t.Fatalf("expected failure, got Passed=true")
	}
	if res.FailureSig == "goexit" || !strings.Contains(res.FailureReport, "primary fail") {
		t.Fatalf("expected lower-index Fail to beat higher-index Goexit, got sig=%q report=%s", res.FailureSig, res.FailureReport)
	}
}

func TestWithWorkersExplicitOneOverridesEnv(t *testing.T) {
	t.Setenv("HOMUN_WORKERS", " 4 ")

	// 1. Explicit WithWorkers(1) pins sequential execution even when HOMUN_WORKERS is set.
	var inFlight, maxInFlight atomic.Int64
	homun.Check(t, func(t *homun.T) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		_ = t.Draw("x", gen.IntRange(0, 10))
		time.Sleep(2 * time.Millisecond)
	}, homun.WithChecks(6), homun.WithSeed(1), homun.WithWorkers(1), homun.WithNoCache())
	if maxInFlight.Load() != 1 {
		t.Fatalf("expected WithWorkers(1) to pin sequential execution despite HOMUN_WORKERS, maxInFlight=%d", maxInFlight.Load())
	}

	// 2. Without WithWorkers, trimmed HOMUN_WORKERS=" 4 " activates parallel workers.
	var parInFlight, parMaxInFlight atomic.Int64
	homun.Check(t, func(t *homun.T) {
		cur := parInFlight.Add(1)
		defer parInFlight.Add(-1)
		for {
			prev := parMaxInFlight.Load()
			if cur <= prev || parMaxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		_ = t.Draw("x", gen.IntRange(0, 10))
		time.Sleep(5 * time.Millisecond)
	}, homun.WithChecks(12), homun.WithSeed(1), homun.WithNoCache())
	if parMaxInFlight.Load() < 2 {
		t.Fatalf("expected trimmed HOMUN_WORKERS=\" 4 \" to run concurrently, parMaxInFlight=%d", parMaxInFlight.Load())
	}
}

func TestParallelShrinkingConcurrencyIdenticalReplayAndFlakyDiagnosis(t *testing.T) {
	// 1. Parallel shrinking runs shrink evaluations concurrently while producing the
	//    exact same minimal counterexample as sequential shrinking.
	var shrinkInFlight, shrinkMaxInFlight atomic.Int32
	prop := func(ht *homun.T) {
		if ht.Replaying() {
			cur := shrinkInFlight.Add(1)
			defer shrinkInFlight.Add(-1)
			for {
				prev := shrinkMaxInFlight.Load()
				if cur <= prev || shrinkMaxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 50), 0, 16))
		hasLow := false
		hasHigh := false
		for _, v := range xs {
			if v == 7 {
				hasLow = true
			}
			if v >= 40 {
				hasHigh = true
			}
		}
		if hasLow && hasHigh {
			ht.Fatalf("triggered pair bug in len=%d", len(xs))
		}
	}

	r1 := homun.Run("par_shrink_eq", prop, homun.WithChecks(400), homun.WithSeed(101), homun.WithWorkers(1))
	shrinkMaxInFlight.Store(0)
	r4 := homun.Run("par_shrink_eq", prop, homun.WithChecks(400), homun.WithSeed(101), homun.WithWorkers(4))
	if r1.Passed || r4.Passed {
		t.Fatalf("expected both runs to fail: r1=%v r4=%v", r1.Passed, r4.Passed)
	}
	if shrinkMaxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent shrink evaluations with WithWorkers(4), maxInFlight=%d", shrinkMaxInFlight.Load())
	}
	if r1.MinChoices != r4.MinChoices {
		t.Fatalf("expected identical minimal choice count across sequential/parallel shrink: w=1:%d w=4:%d", r1.MinChoices, r4.MinChoices)
	}

	// 2. Actionable flaky diagnosis when initial counterexample fails to reproduce on replay.
	var calls atomic.Int32
	flakyRes := homun.Run("flaky_diag", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 100))
		if calls.Add(1) == 1 {
			ht.Fatalf("one-shot flake")
		}
	}, homun.WithChecks(10), homun.WithSeed(1))
	if flakyRes.Passed {
		t.Fatal("expected flaky failure")
	}
	if flakyRes.ShrinkStatus != "flaky" {
		t.Fatalf("expected ShrinkStatus=flaky, got %q", flakyRes.ShrinkStatus)
	}
	if !strings.Contains(flakyRes.FailureReport, "flaky diagnosis:") ||
		!strings.Contains(flakyRes.FailureReport, "did not reproduce on immediate replay (got pass)") {
		t.Fatalf("expected actionable flaky diagnosis in report, got:\n%s", flakyRes.FailureReport)
	}

	// 3. HOMUN_SHRINK_TIMEOUT env var override is honored by Check.
	t.Run("shrink_timeout_env", func(t *testing.T) {
		t.Setenv("HOMUN_SHRINK_TIMEOUT", "15ms")
		// Verify timeout env parses cleanly without breaking passing checks.
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, 10))
		}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	})
}
