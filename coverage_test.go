package homun_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestCoverageGuided_CracksMultiStageBranchesWithoutTarget(t *testing.T) {
	// 4 nested equality gates over [0, 15]:
	// Probability of random hit = (1/16)^4 = 1 / 65,536.
	// WithCoverageGuided discovers each stage via novelty (t.Label AND basic blocks under -cover),
	// saves it into the frontier corpus, and mutates it step-by-step to crack all 4 stages.
	prop := func(ht *homun.T) {
		a := ht.Draw("a", gen.IntRange(0, 15))
		b := ht.Draw("b", gen.IntRange(0, 15))
		c := ht.Draw("c", gen.IntRange(0, 15))
		d := ht.Draw("d", gen.IntRange(0, 15))
		if a == 7 {
			ht.Label("stage1")
			if b == 11 {
				ht.Label("stage2")
				if c == 13 {
					ht.Label("stage3")
					if d == 15 {
						ht.Fatalf("cracked 4-stage branch puzzle: (%d,%d,%d,%d)", a, b, c, d)
					}
				}
			}
		}
	}

	// Plain random exploration passes 600 checks without cracking 1-in-65k odds.
	plain := homun.Run("cov_maze_plain", prop,
		homun.WithSeed(2026),
		homun.WithChecks(600),
	)
	if !plain.Passed {
		t.Fatalf("sanity check: expected plain random search not to hit 1-in-65k branch at seed 2026")
	}

	// Coverage-guided exploration cracks all 4 stages cleanly without any t.Target calls!
	guided := homun.Run("cov_maze_guided", prop,
		homun.WithSeed(2026),
		homun.WithChecks(2000),
		homun.WithCoverageGuided(),
		homun.WithStats(),
	)
	if guided.Passed {
		t.Fatalf("expected WithCoverageGuided() to crack 4-stage puzzle, stats:\n%s", guided.StatsReport)
	}
	if guided.Replay == "" {
		t.Fatalf("expected non-empty Replay token")
	}
	if !strings.Contains(guided.FailureReport, "cracked 4-stage branch puzzle: (7,11,13,15)") {
		t.Fatalf("unexpected failure report:\n%s", guided.FailureReport)
	}

	// Strict Replay reproduces without WithCoverageGuided().
	fixedProp := func(ht *homun.T) {
		_ = ht.Draw("a", gen.IntRange(0, 15))
		_ = ht.Draw("b", gen.IntRange(0, 15))
		_ = ht.Draw("c", gen.IntRange(0, 15))
		_ = ht.Draw("d", gen.IntRange(0, 15))
	}
	homun.Replay(t, guided.Replay, fixedProp, homun.WithIgnorePropHash())
}

func TestCoverageGuided_RuntimeBasicBlocksUnderGoTestCover(t *testing.T) {
	if testing.CoverMode() == "" {
		t.Skip("run with `go test -cover` to verify runtime/coverage basic-block guidance")
	}
	// ZERO t.Label and ZERO t.Target: relies purely on Go 1.27 testing.Coverage() basic blocks
	// inside instrumented production code of package homun.
	prop := func(ht *homun.T) {
		a := ht.Draw("a", gen.IntRange(0, 64))
		b := ht.Draw("b", gen.Bool())
		if a == 0 && b {
			ht.Logf("branch zero+true")
		} else if a > 50 {
			ht.Logf("branch high=%d", a)
		}
	}
	res := homun.Run("cov_runtime_blocks", prop,
		homun.WithSeed(101),
		homun.WithChecks(80),
		homun.WithCoverageGuided(),
		homun.WithStats(),
	)
	if !res.Passed {
		t.Fatalf("unexpected failure: %s", res.FailureReport)
	}
	if !strings.Contains(res.StatsReport, "mode="+testing.CoverMode()) || !strings.Contains(res.StatsReport, "cov_hits=+") {
		t.Fatalf("expected runtime coverage mode & cov_hits stats in report, got:\n%s", res.StatsReport)
	}
	if testing.Coverage() <= 0 {
		t.Fatalf("expected testing.Coverage() to remain non-zero (never cleared)")
	}
}

func TestCoverageGuided_PreservesUnbiasedCoverAndComposesWithSwarmAndTarget(t *testing.T) {
	res := homun.Run("cov_compose", func(ht *homun.T) {
		xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 10), 0, 12))
		ht.Cover("non_empty", 50, len(xs) > 0)
		ht.Classify("long", len(xs) >= 6)
		ht.Target(float64(len(xs)))
	},
		homun.WithSeed(555),
		homun.WithChecks(120),
		homun.WithSwarm(),
		homun.WithCoverageGuided(),
		homun.WithStats(),
	)
	if !res.Passed {
		t.Fatalf("expected composed Swarm + CoverageGuided + Target + Cover run to pass: %s", res.FailureReport)
	}
	if !strings.Contains(res.StatsReport, "homun: coverage-guided (") {
		t.Fatalf("expected coverage-guided summary in StatsReport, got:\n%s", res.StatsReport)
	}
	if res.CoverChecks <= 0 {
		t.Fatalf("expected positive unbiased CoverChecks, got %d", res.CoverChecks)
	}
}

func TestCoverageGuided_EnvOverrideAndPassiveTargetAndWorkersFallback(t *testing.T) {
	// 1. WithCoverageGuided + WithNoTargeting must still report passiveTargetBest in StatsReport
	//    and use "guided" (not "targeted") label headers when t.Target hill-climbing is disabled.
	res := homun.Run("cov_passive_target", func(ht *homun.T) {
		n := ht.Draw("n", gen.IntRange(0, 20))
		ht.Target(float64(n))
		ht.Classify("high", n > 10)
	}, homun.WithSeed(17), homun.WithChecks(40), homun.WithCoverageGuided(), homun.WithNoTargeting(), homun.WithWorkers(4), homun.WithStats())
	if !res.Passed {
		t.Fatalf("unexpected failure: %s", res.FailureReport)
	}
	if !strings.Contains(res.StatsReport, "homun: coverage-guided (") {
		t.Fatalf("expected coverage-guided summary, got:\n%s", res.StatsReport)
	}
	if !strings.Contains(res.StatsReport, "target") {
		t.Fatalf("expected passive Target summary preserved under WithNoTargeting + WithCoverageGuided, got:\n%s", res.StatsReport)
	}
	if !strings.Contains(res.StatsReport, "(all passing checks, guided)") {
		t.Fatalf("expected 'guided' label header when te==nil, got:\n%s", res.StatsReport)
	}

	// 2. HOMUN_COVERAGE_GUIDED=1 and HOMUN_COVERAGE_GUIDED=0 env overrides via Check.
	t.Run("env_enable", func(t *testing.T) {
		t.Setenv("HOMUN_COVERAGE_GUIDED", "1")
		t.Setenv("HOMUN_STATS", "1")
		homun.Check(t, func(ht *homun.T) {
			n := ht.Draw("n", gen.IntRange(0, 10))
			if n > 5 {
				ht.Label("high")
			} else {
				ht.Label("low")
			}
		}, homun.WithSeed(7), homun.WithChecks(30), homun.WithNoCache())
	})
	t.Run("env_disable", func(t *testing.T) {
		t.Setenv("HOMUN_COVERAGE_GUIDED", "0")
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("n", gen.IntRange(0, 10))
		}, homun.WithSeed(7), homun.WithChecks(20), homun.WithCoverageGuided(), homun.WithNoCache())
	})
}

func TestCoverageGuided_ObserveNoveltyCracksMultiStageWithoutLabels(t *testing.T) {
	// Zero t.Label and zero t.Target: uses ONLY t.ObserveNovelty to crack a 4-stage gate.
	prop := func(ht *homun.T) {
		a := ht.Draw("a", gen.IntRange(0, 15))
		b := ht.Draw("b", gen.IntRange(0, 15))
		c := ht.Draw("c", gen.IntRange(0, 15))
		d := ht.Draw("d", gen.IntRange(0, 15))
		stage := uint64(0)
		if a == 5 {
			stage = 1
			if b == 9 {
				stage = 2
				if c == 12 {
					stage = 3
					if d == 14 {
						ht.Fatalf("cracked novelty maze: (%d,%d,%d,%d)", a, b, c, d)
					}
				}
			}
		}
		if ht.CoverageGuided() {
			ht.ObserveNovelty("maze:stage", stage)
		}
	}

	plain := homun.Run("novelty_plain", prop, homun.WithSeed(2026), homun.WithChecks(500))
	if !plain.Passed {
		t.Fatal("sanity check: expected plain random run not to crack 1-in-65k maze")
	}

	guided := homun.Run("novelty_guided", prop,
		homun.WithSeed(2026),
		homun.WithChecks(2000),
		homun.WithCoverageGuided(),
		homun.WithStats(),
	)
	if guided.Passed {
		t.Fatalf("expected ObserveNovelty guidance to crack 4-stage maze, stats:\n%s", guided.StatsReport)
	}
	if !strings.Contains(guided.FailureReport, "cracked novelty maze: (5,9,12,14)") {
		t.Fatalf("unexpected failure report:\n%s", guided.FailureReport)
	}
	if !strings.Contains(guided.StatsReport, "novelty=+") {
		t.Fatalf("expected novelty=+N in coverage-guided summary, got:\n%s", guided.StatsReport)
	}

	// Verify CoverageGuided() is false during shrinking/replay even if WithCoverageGuided was passed.
	guidedSeenDuringReplay := false
	homun.Replay(t, guided.Replay, func(ht *homun.T) {
		if ht.CoverageGuided() {
			guidedSeenDuringReplay = true
		}
		_ = ht.Draw("a", gen.IntRange(0, 15))
		_ = ht.Draw("b", gen.IntRange(0, 15))
		_ = ht.Draw("c", gen.IntRange(0, 15))
		_ = ht.Draw("d", gen.IntRange(0, 15))
	}, homun.WithIgnorePropHash(), homun.WithCoverageGuided())
	if guidedSeenDuringReplay {
		t.Fatal("expected CoverageGuided() == false during Replay")
	}
}
