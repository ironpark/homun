package homun_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

// --- 1. Per-worker lifecycle fixtures (CheckWithFixture / RunWithFixture) ---

type workerFixture struct {
	id       int64
	calls    int // unsynchronized on purpose: any cross-worker sharing triggers -race
	scratch  []int
	cleaned  *atomic.Bool
	cleanSeq *atomic.Int64
}

func TestCheckWithFixtureSequentialAndParallelIsolation(t *testing.T) {
	t.Run("sequential_single_worker", func(t *testing.T) {
		var setups atomic.Int64
		var cleanups atomic.Int64
		var totalCalls atomic.Int64

		homun.CheckWithFixture(t,
			func(tb testing.TB) (*workerFixture, func()) {
				id := setups.Add(1)
				cleaned := &atomic.Bool{}
				f := &workerFixture{
					id:       id,
					scratch:  make([]int, 0, 8),
					cleaned:  cleaned,
					cleanSeq: &cleanups,
				}
				return f, func() {
					if !cleaned.CompareAndSwap(false, true) {
						tb.Errorf("cleanup invoked more than once for fixture %d", id)
					}
					cleanups.Add(1)
				}
			},
			func(ht *homun.T, f *workerFixture) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				f.calls++
				f.scratch = append(f.scratch[:0], x)
				totalCalls.Add(1)
				if f.cleaned.Load() {
					ht.Fatalf("fixture %d used after cleanup", f.id)
				}
			},
			homun.WithChecks(50),
			homun.WithSeed(11),
			homun.WithWorkers(1),
			homun.WithNoCache(),
		)

		if got := setups.Load(); got != 1 {
			t.Fatalf("expected 1 setup under WithWorkers(1), got %d", got)
		}
		if got := cleanups.Load(); got != 1 {
			t.Fatalf("expected 1 cleanup under WithWorkers(1), got %d", got)
		}
		if got := totalCalls.Load(); got != 50 {
			t.Fatalf("expected 50 property calls, got %d", got)
		}
	})

	t.Run("parallel_four_workers_race_free", func(t *testing.T) {
		var setups atomic.Int64
		var cleanups atomic.Int64

		homun.CheckWithFixture(t,
			func(tb testing.TB) (*workerFixture, func()) {
				id := setups.Add(1)
				cleaned := &atomic.Bool{}
				f := &workerFixture{
					id:       id,
					scratch:  make([]int, 0, 16),
					cleaned:  cleaned,
					cleanSeq: &cleanups,
				}
				return f, func() {
					if !cleaned.CompareAndSwap(false, true) {
						tb.Errorf("cleanup invoked more than once for fixture %d", id)
					}
					cleanups.Add(1)
				}
			},
			func(ht *homun.T, f *workerFixture) {
				xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 50), 0, 10))
				// Unsynchronized mutation of f.calls and f.scratch verifies strict per-worker isolation under -race.
				f.calls++
				f.scratch = append(f.scratch[:0], xs...)
				if len(f.scratch) != len(xs) {
					ht.Fatalf("scratch length mismatch")
				}
				if f.cleaned.Load() {
					ht.Fatalf("fixture %d used after cleanup", f.id)
				}
			},
			homun.WithChecks(80),
			homun.WithSeed(22),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)

		if got := setups.Load(); got != 4 {
			t.Fatalf("expected exactly 4 setups under WithWorkers(4), got %d", got)
		}
		if got := cleanups.Load(); got != 4 {
			t.Fatalf("expected exactly 4 cleanups under WithWorkers(4), got %d", got)
		}
	})

	t.Run("nil_cleanup_allowed", func(t *testing.T) {
		var setups atomic.Int64
		homun.CheckWithFixture(t,
			func(tb testing.TB) (int64, func()) {
				return setups.Add(1), nil
			},
			func(ht *homun.T, id int64) {
				_ = ht.Draw("b", gen.Bool())
				if id <= 0 {
					ht.Fatalf("unexpected fixture id %d", id)
				}
			},
			homun.WithChecks(20),
			homun.WithSeed(3),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)
		if got := setups.Load(); got != 4 {
			t.Fatalf("expected 4 setups with nil cleanup, got %d", got)
		}
	})
}

func TestRunWithFixtureLifecycleFailureShrinkAndReplay(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			var setups atomic.Int64
			var cleanups atomic.Int64

			res := homun.RunWithFixture("fixture_fail_shrink",
				func() (*workerFixture, func()) {
					id := setups.Add(1)
					f := &workerFixture{
						id:      id,
						scratch: make([]int, 0, 8),
						cleaned: &atomic.Bool{},
					}
					return f, func() {
						cleanups.Add(1)
						f.cleaned.Store(true)
					}
				},
				func(ht *homun.T, f *workerFixture) {
					x := ht.Draw("x", gen.IntRange(0, 100))
					f.calls++
					f.scratch = append(f.scratch[:0], x)
					if x >= 17 {
						ht.Fatalf("x=%d >= 17 on fixture %d", x, f.id)
					}
				},
				homun.WithChecks(200),
				homun.WithSeed(42),
				homun.WithWorkers(workers),
			)

			if res.Passed {
				t.Fatal("expected failure")
			}
			if res.Replay == "" {
				t.Fatal("expected replay token")
			}
			// Every setup must have a matching cleanup, even on failure + shrinking.
			if setups.Load() != cleanups.Load() {
				t.Fatalf("setup/cleanup mismatch: setups=%d cleanups=%d", setups.Load(), cleanups.Load())
			}
			if workers == 1 {
				if setups.Load() != 1 || cleanups.Load() != 1 {
					t.Fatalf("expected exactly 1 setup & 1 cleanup for sequential failure+shrink, got setups=%d cleanups=%d",
						setups.Load(), cleanups.Load())
				}
			} else {
				// 4 parallel ModeCheck workers + 4 shared parallel shrink workers = 8.
				if setups.Load() != 8 || cleanups.Load() != 8 {
					t.Fatalf("expected 8 setups & 8 cleanups (4 workers + 4 shrink workers), got setups=%d cleanups=%d",
						setups.Load(), cleanups.Load())
				}
			}

			// Verify strict Replay roundtrip reproduces exact failure and passes when fixed.
			out, schemaOut, err := homun.ReplayRawForTest(t, res.Replay, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 17 {
					ht.Fatalf("reproduced x=%d", x)
				}
			})
			if err != nil {
				t.Fatalf("ReplayRawForTest error: %v", err)
			}
			if out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
				t.Fatalf("expected strict Replay (Fail, Pass), got (%s, %s)", out, schemaOut)
			}
			homun.Replay(t, res.Replay, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 100))
			}, homun.WithPropID("fixture_fail_shrink"))
		})
	}
}

func TestCheckWithFixtureCleanupRunsOnFailureSubprocess(t *testing.T) {
	markerPath := os.Getenv("HOMUN_FIXTURE_CLEANUP_MARKER")
	if markerPath != "" {
		homun.CheckWithFixture(t,
			func(tb testing.TB) (int, func()) {
				return 1, func() {
					_ = os.WriteFile(markerPath, []byte("cleaned"), 0o600)
				}
			},
			func(ht *homun.T, fix int) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				if x >= 5 {
					ht.Fatalf("boom %d (fix=%d)", x, fix)
				}
			},
			homun.WithChecks(50),
			homun.WithSeed(9),
			homun.WithWorkers(1),
			homun.WithNoCache(),
		)
		return
	}

	marker := filepath.Join(t.TempDir(), "cleanup.marker")
	cmd := exec.Command(os.Args[0], "-test.run=^TestCheckWithFixtureCleanupRunsOnFailureSubprocess$", "-test.v")
	cmd.Env = append(os.Environ(), "HOMUN_FIXTURE_CLEANUP_MARKER="+marker)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected subprocess test to fail, output:\n%s", string(out))
	}
	b, rErr := os.ReadFile(marker)
	if rErr != nil || string(b) != "cleaned" {
		t.Fatalf("expected deferred fixture cleanup to run on CheckWithFixture failure; read=%q err=%v\noutput:\n%s",
			string(b), rErr, string(out))
	}
}

func TestCheckWithFixtureReplayOverrideSubprocess(t *testing.T) {
	if os.Getenv("HOMUN_FIXTURE_REPLAY_SUB") == "1" {
		var setups, cleanups atomic.Int64
		t.Cleanup(func() {
			t.Logf("SETUP_COUNT=%d CLEANUP_COUNT=%d", setups.Load(), cleanups.Load())
		})
		homun.CheckWithFixture(t,
			func(tb testing.TB) (int, func()) {
				return int(setups.Add(1)), func() { cleanups.Add(1) }
			},
			func(ht *homun.T, _ int) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x < 0 {
					ht.Fatalf("impossible")
				}
			},
			homun.WithPropID("fixture_replay_override"),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)
		return
	}

	failRes := homun.Run("fixture_replay_override", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		if x >= 10 {
			ht.Fatalf("fail x=%d", x)
		}
	}, homun.WithChecks(100), homun.WithSeed(7))
	if failRes.Passed || failRes.Replay == "" {
		t.Fatalf("expected failing replay token")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestCheckWithFixtureReplayOverrideSubprocess$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOMUN_FIXTURE_REPLAY_SUB=1",
		"HOMUN_REPLAY="+failRes.Replay,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expected HOMUN_REPLAY override to pass on fixed prop: %v\n%s", err, string(out))
	}
	s := string(out)
	if !strings.Contains(s, "replay passed") || !strings.Contains(s, "SETUP_COUNT=1 CLEANUP_COUNT=1") {
		t.Fatalf("expected single sequential fixture setup/cleanup on HOMUN_REPLAY override, got:\n%s", s)
	}
}

func TestFixtureAndExhaustPanicsOnNilArgs(t *testing.T) {
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}

	assertPanics("CheckWithFixture nil t", func() {
		homun.CheckWithFixture[int](nil, func(testing.TB) (int, func()) { return 0, nil }, func(*homun.T, int) {})
	})
	assertPanics("CheckWithFixture nil setup", func() {
		homun.CheckWithFixture[int](t, nil, func(*homun.T, int) {})
	})
	assertPanics("CheckWithFixture nil prop", func() {
		homun.CheckWithFixture[int](t, func(testing.TB) (int, func()) { return 0, nil }, nil)
	})
	assertPanics("RunWithFixture nil setup", func() {
		homun.RunWithFixture[int]("p", nil, func(*homun.T, int) {})
	})
	assertPanics("RunWithFixture nil prop", func() {
		homun.RunWithFixture[int]("p", func() (int, func()) { return 0, nil }, nil)
	})
	assertPanics("Exhaust nil t", func() {
		homun.Exhaust(nil, func(*homun.T) {})
	})
	assertPanics("Exhaust nil prop", func() {
		homun.Exhaust(t, nil)
	})
	assertPanics("RunExhaust nil prop", func() {
		homun.RunExhaust("p", nil)
	})
}

// --- 2. Zero-draw properties across Check, Run, SyncTest, Replay, Corpus ---

func TestZeroDrawCheckRunSyncTestReplayAndCorpus(t *testing.T) {
	// Zero-draw Check (passing) without any dummy gen.Const.
	runs := 0
	homun.Check(t, func(ht *homun.T) {
		runs++
	}, homun.WithChecks(10), homun.WithSeed(1), homun.WithNoCache(), homun.WithPropID("zero_draw_check_pass"))
	if runs != 10 {
		t.Fatalf("expected 10 Check runs for 0-draw prop, got %d", runs)
	}

	// Zero-draw SyncTest inside Check.
	syncRuns := 0
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(bt *homun.T) {
			start := time.Now()
			homun.Advance(5 * time.Second)
			if time.Since(start) != 5*time.Second {
				bt.Fatalf("expected 5s virtual advance, got %v", time.Since(start))
			}
			syncRuns++
		})
	}, homun.WithChecks(5), homun.WithSeed(2), homun.WithNoCache(), homun.WithPropID("zero_draw_synctest"))
	if syncRuns != 5 {
		t.Fatalf("expected 5 SyncTest runs for 0-draw prop, got %d", syncRuns)
	}

	// Zero-draw Run (failing) -> valid v1: replay token with 0 choices -> strict Replay roundtrip.
	failRes := homun.Run("zero_draw_fail", func(ht *homun.T) {
		ht.Fatalf("deterministic zero-draw bug")
	}, homun.WithChecks(5), homun.WithSeed(3))
	if failRes.Passed {
		t.Fatal("expected 0-draw failure")
	}
	if failRes.OrigChoices != 0 || failRes.MinChoices != 0 {
		t.Fatalf("expected 0 choices, got orig=%d min=%d", failRes.OrigChoices, failRes.MinChoices)
	}
	if !strings.HasPrefix(failRes.Replay, "v1:") || !strings.Contains(failRes.Replay, ":0:") {
		t.Fatalf("expected valid 0-choice v1 replay token, got %q", failRes.Replay)
	}
	out, schemaOut, err := homun.ReplayRawForTest(t, failRes.Replay, func(ht *homun.T) {
		ht.Fatalf("deterministic zero-draw bug")
	})
	if err != nil {
		t.Fatalf("ReplayRawForTest error on 0-draw token: %v", err)
	}
	if out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
		t.Fatalf("expected strict 0-draw Replay (Fail, Pass), got (%s, %s)", out, schemaOut)
	}
	// Passing Replay on fixed 0-draw prop.
	homun.Replay(t, failRes.Replay, func(ht *homun.T) {}, homun.WithPropID("zero_draw_fail"))
}

func TestZeroDrawCorpusSaveAndReloadSubprocess(t *testing.T) {
	corpusDir := os.Getenv("HOMUN_ZERO_DRAW_CORPUS_DIR")
	mode := os.Getenv("HOMUN_ZERO_DRAW_CORPUS_MODE")
	if corpusDir != "" {
		homun.Check(t, func(ht *homun.T) {
			if mode == "fail" {
				ht.Fatalf("zero-draw regression")
			}
		},
			homun.WithPropID("zero_draw_corpus"),
			homun.WithCorpusDir(corpusDir),
			homun.WithSaveCorpus(mode == "fail"),
			homun.WithStrictCorpus(),
			homun.WithNoCache(),
			homun.WithChecks(3),
		)
		return
	}

	dir := t.TempDir()
	// Step 1: Failing 0-draw Check saves a 0-choice corpus file.
	cmdFail := exec.Command(os.Args[0], "-test.run=^TestZeroDrawCorpusSaveAndReloadSubprocess$", "-test.v")
	cmdFail.Env = append(os.Environ(),
		"CI=",
		"HOMUN_ZERO_DRAW_CORPUS_DIR="+dir,
		"HOMUN_ZERO_DRAW_CORPUS_MODE=fail",
	)
	outFail, err := cmdFail.CombinedOutput()
	if err == nil {
		t.Fatalf("expected fail mode to fail, output:\n%s", string(outFail))
	}
	if !strings.Contains(string(outFail), "saved regression corpus entry") {
		t.Fatalf("expected saved corpus entry for 0-draw prop, got:\n%s", string(outFail))
	}

	// Step 2: Fixed 0-draw Check reloads the 0-choice corpus entry under WithStrictCorpus and passes cleanly.
	cmdPass := exec.Command(os.Args[0], "-test.run=^TestZeroDrawCorpusSaveAndReloadSubprocess$", "-test.v")
	cmdPass.Env = append(os.Environ(),
		"CI=",
		"HOMUN_ZERO_DRAW_CORPUS_DIR="+dir,
		"HOMUN_ZERO_DRAW_CORPUS_MODE=pass",
	)
	outPass, err := cmdPass.CombinedOutput()
	if err != nil {
		t.Fatalf("expected 0-draw strict corpus reload to pass: %v\n%s", err, string(outPass))
	}
}

// --- 3. Bounded finite-domain exhaustive mode (Exhaust / RunExhaust) ---

func TestRunExhaustZeroDrawBoolProductAndDependentFlatMap(t *testing.T) {
	t.Run("zero_draw_runs_exactly_once", func(t *testing.T) {
		count := 0
		res := homun.RunExhaust("exhaust_zero_draw", func(ht *homun.T) {
			count++
		})
		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 1 || res.Discards != 0 || count != 1 {
			t.Fatalf("unexpected 0-draw ExhaustResult: %+v (count=%d)", res, count)
		}
	})

	t.Run("bool_visits_false_and_true", func(t *testing.T) {
		var seen []bool
		res := homun.RunExhaust("exhaust_bool", func(ht *homun.T) {
			seen = append(seen, ht.Draw("b", gen.Bool()))
		})
		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 2 || res.Discards != 0 {
			t.Fatalf("unexpected Bool ExhaustResult: %+v", res)
		}
		want := []bool{false, true}
		if !slices.Equal(seen, want) {
			t.Fatalf("expected %v, got %v", want, seen)
		}
	})

	t.Run("product_2x3_visits_all_6_combinations_once", func(t *testing.T) {
		type pair struct {
			b bool
			n int
		}
		seen := make(map[pair]int)
		var order []pair
		res := homun.RunExhaust("exhaust_2x3", func(ht *homun.T) {
			b := ht.Draw("b", gen.Bool())
			n := ht.Draw("n", gen.IntRange(0, 2))
			p := pair{b: b, n: n}
			seen[p]++
			order = append(order, p)
		}, homun.WithChecks(6)) // Exact boundary cap == domain size must still exhaust!

		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 6 || res.Discards != 0 {
			t.Fatalf("unexpected 2x3 ExhaustResult: %+v", res)
		}
		if len(seen) != 6 || len(order) != 6 {
			t.Fatalf("expected 6 distinct combinations, got len(seen)=%d order=%v", len(seen), order)
		}
		for _, b := range []bool{false, true} {
			for n := range 3 {
				if seen[pair{b, n}] != 1 {
					t.Fatalf("expected pair(%v,%d) visited once, got %d", b, n, seen[pair{b, n}])
				}
			}
		}
	})

	t.Run("dependent_flatmap_tree_2_plus_3_leaves", func(t *testing.T) {
		type leaf struct {
			branch int
			val    int
		}
		treeGen := gen.IntRange(0, 1).FlatMap(func(branch int) homun.Gen[leaf] {
			if branch == 0 {
				return gen.IntRange(0, 1).Map(func(v int) leaf { return leaf{branch: 0, val: v} })
			}
			return gen.IntRange(10, 12).Map(func(v int) leaf { return leaf{branch: 1, val: v} })
		})

		seen := make(map[leaf]int)
		res := homun.RunExhaust("exhaust_flatmap", func(ht *homun.T) {
			lf := ht.Draw("leaf", treeGen)
			seen[lf]++
		})
		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 5 || res.Discards != 0 {
			t.Fatalf("unexpected FlatMap ExhaustResult: %+v", res)
		}
		wantLeaves := []leaf{
			{0, 0}, {0, 1},
			{1, 10}, {1, 11}, {1, 12},
		}
		if len(seen) != len(wantLeaves) {
			t.Fatalf("expected %d distinct leaves, got %v", len(wantLeaves), seen)
		}
		for _, lf := range wantLeaves {
			if seen[lf] != 1 {
				t.Fatalf("expected leaf %v visited once, got %d", lf, seen[lf])
			}
		}
	})

	t.Run("assume_false_prunes_subtrees_without_spinning", func(t *testing.T) {
		// Partial subtree pruning: a==1 discarded before drawing huge inner domain.
		var pairs [][2]int
		res := homun.RunExhaust("exhaust_prune_partial", func(ht *homun.T) {
			a := ht.Draw("a", gen.IntRange(0, 2))
			ht.Assume(a != 1)
			b := ht.Draw("b", gen.IntRange(0, 2))
			pairs = append(pairs, [2]int{a, b})
		})
		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 6 || res.Discards != 1 {
			t.Fatalf("expected 6 cases, 1 pruned discard, Exhausted=true; got %+v", res)
		}
		if len(pairs) != 6 {
			t.Fatalf("expected 6 pairs, got %v", pairs)
		}

		// Full subtree pruning over a huge downstream domain completes in just 2 discards
		// and fails with all_discarded because 0 passing cases were evaluated.
		resAll := homun.RunExhaust("exhaust_prune_all", func(ht *homun.T) {
			_ = ht.Draw("flag", gen.Bool())
			ht.Assume(false)
			_ = ht.Draw("huge", gen.IntRange(0, 1_000_000))
		})
		if resAll.Passed || !resAll.Exhausted || resAll.Truncated || resAll.Cases != 0 || resAll.Discards != 2 || resAll.FailureSig != "all_discarded" {
			t.Fatalf("expected all_discarded failure with 0 cases, 2 pruned discards, Exhausted=true; got %+v", resAll)
		}
		if !strings.Contains(resAll.FailureReport, "discarded") {
			t.Fatalf("expected discarded explanation in FailureReport, got:\n%s", resAll.FailureReport)
		}
	})

	t.Run("assertions_sometimes_and_expect_reached", func(t *testing.T) {
		// Unmet Sometimes fails even after full exhaustion.
		resFail := homun.RunExhaust("exhaust_sometimes_fail", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 3))
			ht.Sometimes("gt_10", x > 10)
		})
		if resFail.Passed || !resFail.Exhausted || resFail.FailureSig != "assertions" {
			t.Fatalf("expected assertions failure after exhaustion, got %+v", resFail)
		}

		// Met Sometimes + Always + ExpectReached passes.
		resPass := homun.RunExhaust("exhaust_sometimes_pass", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 3))
			ht.Always("non_negative", x >= 0)
			ht.Sometimes("is_three", x == 3)
		}, homun.WithExpectReached("non_negative", "is_three"))
		if !resPass.Passed || !resPass.Exhausted || resPass.Cases != 4 {
			t.Fatalf("expected pass, got %+v", resPass)
		}
	})
}

func TestExhaustFailureReplayAndSyncTest(t *testing.T) {
	prop := func(ht *homun.T) {
		a := ht.Draw("a", gen.IntRange(0, 3))
		b := ht.Draw("b", gen.IntRange(0, 3))
		ht.Logf("evaluating a=%d b=%d", a, b)
		if a == 2 && b == 3 {
			ht.Fatalf("bad pair (%d, %d)", a, b)
		}
	}

	res := homun.RunExhaust("exhaust_fail_replay", prop)
	if res.Passed || res.Exhausted || res.Truncated {
		t.Fatalf("expected immediate failure, got %+v", res)
	}
	if res.Replay == "" || !strings.HasPrefix(res.Replay, "v1:") {
		t.Fatalf("expected valid v1 replay token, got %q", res.Replay)
	}
	if len(res.Logs) == 0 || !strings.Contains(res.Logs[0], "a=2 b=3") {
		t.Fatalf("expected captured logs for failing case, got %v", res.Logs)
	}

	// Verify strict Replay reproduces failure with exact schema match.
	out, schemaOut, err := homun.ReplayRawForTest(t, res.Replay, prop)
	if err != nil {
		t.Fatalf("ReplayRawForTest error: %v", err)
	}
	if out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
		t.Fatalf("expected strict Replay (Fail, Pass), got (%s, %s)", out, schemaOut)
	}

	// Verify homun.Replay passes against fixed prop with same PropID.
	homun.Replay(t, res.Replay, func(ht *homun.T) {
		_ = ht.Draw("a", gen.IntRange(0, 3))
		_ = ht.Draw("b", gen.IntRange(0, 3))
	}, homun.WithPropID("exhaust_fail_replay"))

	// Verify Exhaust directly on *testing.T (passing + SyncTest).
	visited := 0
	homun.Exhaust(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(bt *homun.T) {
			b := bt.Draw("b", gen.Bool())
			d := time.Second
			if b {
				d = 2 * time.Second
			}
			start := time.Now()
			homun.Advance(d)
			if time.Since(start) != d {
				bt.Fatalf("expected %v, got %v", d, time.Since(start))
			}
			visited++
		})
	}, homun.WithPropID("exhaust_synctest"))
	if visited != 2 {
		t.Fatalf("expected 2 SyncTest cases in Exhaust, got %d", visited)
	}
}

func TestExhaustTruncationAndReplayOverrideSubprocess(t *testing.T) {
	// Direct RunExhaust truncation check at default 1024 cap.
	res := homun.RunExhaust("exhaust_oversized", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10000))
	})
	if res.Passed || res.Exhausted || !res.Truncated || res.Cases != 1024 {
		t.Fatalf("expected truncation at default cap 1024, got %+v", res)
	}
	if !strings.Contains(res.FailureReport, "WithChecks") || !strings.Contains(res.FailureReport, "homun.Check") {
		t.Fatalf("expected actionable truncation message, got:\n%s", res.FailureReport)
	}

	// Custom cap WithChecks(25) truncates at 25.
	resCustom := homun.RunExhaust("exhaust_custom_cap", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 100))
	}, homun.WithChecks(25))
	if resCustom.Passed || resCustom.Exhausted || !resCustom.Truncated || resCustom.Cases != 25 {
		t.Fatalf("expected truncation at custom cap 25, got %+v", resCustom)
	}

	// Verify Exhaust(t, ...) fails loudly on oversized domain in subprocess.
	mode := os.Getenv("HOMUN_EXHAUST_SUB_MODE")
	switch mode {
	case "truncate":
		homun.Exhaust(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, 10000))
		})
		return
	case "replay":
		homun.Exhaust(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, 10000))
		}, homun.WithPropID("exhaust_replay_override"))
		return
	}

	cmdTrunc := exec.Command(os.Args[0], "-test.run=^TestExhaustTruncationAndReplayOverrideSubprocess$", "-test.v")
	cmdTrunc.Env = append(os.Environ(), "HOMUN_EXHAUST_SUB_MODE=truncate")
	outTrunc, err := cmdTrunc.CombinedOutput()
	if err == nil {
		t.Fatalf("expected Exhaust to fail loudly on oversized domain, output:\n%s", string(outTrunc))
	}
	if !strings.Contains(string(outTrunc), "exceeded limit of 1024") {
		t.Fatalf("expected truncation diagnostic in output, got:\n%s", string(outTrunc))
	}

	// Verify HOMUN_REPLAY override works in Exhaust(t, ...).
	failRes := homun.RunExhaust("exhaust_replay_override", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10000))
		if x == 3 {
			ht.Fatalf("x==3")
		}
	})
	if failRes.Passed || failRes.Replay == "" {
		t.Fatalf("expected failing replay token, got %+v", failRes)
	}
	cmdRep := exec.Command(os.Args[0], "-test.run=^TestExhaustTruncationAndReplayOverrideSubprocess$", "-test.v")
	cmdRep.Env = append(os.Environ(),
		"HOMUN_EXHAUST_SUB_MODE=replay",
		"HOMUN_REPLAY="+failRes.Replay,
	)
	outRep, err := cmdRep.CombinedOutput()
	if err != nil {
		t.Fatalf("expected HOMUN_REPLAY override to pass in Exhaust: %v\n%s", err, string(outRep))
	}
	if !strings.Contains(string(outRep), "replay passed") {
		t.Fatalf("expected replay passed log, got:\n%s", string(outRep))
	}
}

// --- 4. Multi-Check without WithPropID diagnostic ---

func TestMultiCheckWithoutWithPropIDDiagnostic(t *testing.T) {
	mode := os.Getenv("HOMUN_MULTI_CHECK_DIAG_MODE")
	switch mode {
	case "single":
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("b", gen.Bool())
		}, homun.WithChecks(5), homun.WithNoCache())
		return
	case "multi":
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("b", gen.Bool())
		}, homun.WithChecks(5), homun.WithNoCache())
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("b", gen.Bool())
		}, homun.WithChecks(5), homun.WithNoCache())
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("b", gen.Bool())
		}, homun.WithChecks(5), homun.WithNoCache())
		return
	}

	// Single Check must be completely silent (no multi-Check note).
	cmdSingle := exec.Command(os.Args[0], "-test.run=^TestMultiCheckWithoutWithPropIDDiagnostic$", "-test.v")
	cmdSingle.Env = append(os.Environ(), "HOMUN_MULTI_CHECK_DIAG_MODE=single")
	outSingle, err := cmdSingle.CombinedOutput()
	if err != nil {
		t.Fatalf("single check subprocess failed: %v\n%s", err, string(outSingle))
	}
	if strings.Contains(string(outSingle), "calls Check multiple times") {
		t.Fatalf("expected single Check to be silent, got:\n%s", string(outSingle))
	}

	// Multiple Checks without WithPropID must log the diagnostic note exactly once (on 2nd call).
	cmdMulti := exec.Command(os.Args[0], "-test.run=^TestMultiCheckWithoutWithPropIDDiagnostic$", "-test.v")
	cmdMulti.Env = append(os.Environ(), "HOMUN_MULTI_CHECK_DIAG_MODE=multi")
	outMulti, err := cmdMulti.CombinedOutput()
	if err != nil {
		t.Fatalf("multi check subprocess failed: %v\n%s", err, string(outMulti))
	}
	s := string(outMulti)
	wantNote := `homun: note: TestMultiCheckWithoutWithPropIDDiagnostic calls Check multiple times without explicit WithPropID(...); using ordinal ID "TestMultiCheckWithoutWithPropIDDiagnostic#2" (add homun.WithPropID for stable replay/corpus identity across reorders)`
	if got := strings.Count(s, wantNote); got != 1 {
		t.Fatalf("expected exact one-time multi-Check note (%q) count=1, got %d\noutput:\n%s", wantNote, got, s)
	}
}

// --- 5. Cloner[T] auto-detection in CheckDiff / DiffProperty ---

type valueClonerInput struct {
	Items  []int
	clones *atomic.Int64
}

func (v valueClonerInput) Clone() valueClonerInput {
	if v.clones != nil {
		v.clones.Add(1)
	}
	return valueClonerInput{
		Items:  slices.Clone(v.Items),
		clones: v.clones,
	}
}

type ptrClonerInput struct {
	Items  []int
	clones *atomic.Int64
}

func (p *ptrClonerInput) Clone() *ptrClonerInput {
	// Intentionally dereference p without a nil check so a missing nil-pointer guard
	// in DiffProperty would immediately panic!
	if p.clones != nil {
		p.clones.Add(1)
	}
	return &ptrClonerInput{
		Items:  slices.Clone(p.Items),
		clones: p.clones,
	}
}

type ifaceCloner interface {
	homun.Cloner[ifaceCloner]
	MutateAndSum() int
}

type ifaceClonerImpl struct {
	Items  []int
	clones *atomic.Int64
}

func (p *ifaceClonerImpl) Clone() ifaceCloner {
	if p.clones != nil {
		p.clones.Add(1)
	}
	return &ifaceClonerImpl{
		Items:  slices.Clone(p.Items),
		clones: p.clones,
	}
}

func (p *ifaceClonerImpl) MutateAndSum() int {
	sum := 0
	for i := range p.Items {
		sum += p.Items[i]
		p.Items[i] ^= 0x5555 // destructive in-place mutation
	}
	return sum
}

func TestCheckDiffAutoDetectsCloner(t *testing.T) {
	t.Run("value_type_cloner", func(t *testing.T) {
		var cloneCount atomic.Int64
		spec := homun.DiffSpec[valueClonerInput, int]{
			Gen: gen.SliceOf(gen.IntRange(-50, 50), 1, 12).Map(func(xs []int) valueClonerInput {
				return valueClonerInput{Items: xs, clones: &cloneCount}
			}),
			// Clone intentionally left nil to verify Cloner[T] auto-detection.
			Reference: func(in valueClonerInput) (int, error) {
				sum := 0
				for i := range in.Items {
					sum += in.Items[i]
					in.Items[i] = 999999 // corrupts shared backing array if not cloned!
				}
				return sum, nil
			},
			Candidate: func(in valueClonerInput) (int, error) {
				sum := 0
				for i := range in.Items {
					sum += in.Items[i]
					in.Items[i] = -999999
				}
				return sum, nil
			},
			Equal: func(a, b int) bool { return a == b },
		}

		homun.CheckDiff(t, spec, homun.WithChecks(40), homun.WithSeed(1), homun.WithNoCache())
		if got := cloneCount.Load(); got != 80 {
			t.Fatalf("expected 2 Clone() calls per check (80 total), got %d", got)
		}
	})

	t.Run("pointer_type_cloner_including_nil_pointer", func(t *testing.T) {
		var cloneCount atomic.Int64
		var nilSeen atomic.Int64
		var nonNilSeen atomic.Int64

		ptrGen := gen.Bool().FlatMap(func(isNil bool) homun.Gen[*ptrClonerInput] {
			if isNil {
				return gen.Const[*ptrClonerInput](nil)
			}
			return gen.SliceOf(gen.IntRange(1, 20), 1, 8).Map(func(xs []int) *ptrClonerInput {
				return &ptrClonerInput{Items: xs, clones: &cloneCount}
			})
		})

		spec := homun.DiffSpec[*ptrClonerInput, int]{
			Gen: ptrGen,
			Reference: func(in *ptrClonerInput) (int, error) {
				if in == nil {
					nilSeen.Add(1)
					return -1, nil
				}
				nonNilSeen.Add(1)
				sum := 0
				for i := range in.Items {
					sum += in.Items[i]
					in.Items[i] = 0 // destructive mutation
				}
				return sum, nil
			},
			Candidate: func(in *ptrClonerInput) (int, error) {
				if in == nil {
					return -1, nil
				}
				sum := 0
				for i := range in.Items {
					sum += in.Items[i]
					in.Items[i] = -1
				}
				return sum, nil
			},
			Equal: func(a, b int) bool { return a == b },
		}

		homun.CheckDiff(t, spec, homun.WithChecks(60), homun.WithSeed(5), homun.WithNoCache())
		if nilSeen.Load() == 0 || nonNilSeen.Load() == 0 {
			t.Fatalf("expected both nil (%d) and non-nil (%d) pointers exercised", nilSeen.Load(), nonNilSeen.Load())
		}
		if got, want := cloneCount.Load(), nonNilSeen.Load()*2; got != want {
			t.Fatalf("expected Clone() called twice per non-nil input (%d), got %d", want, got)
		}
	})

	t.Run("interface_type_cloner_including_nil_interface_and_typed_nil", func(t *testing.T) {
		var cloneCount atomic.Int64
		ifaceGen := gen.IntRange(0, 2).FlatMap(func(kind int) homun.Gen[ifaceCloner] {
			switch kind {
			case 0:
				return gen.Const[ifaceCloner](nil)
			case 1:
				var typedNil *ifaceClonerImpl
				return gen.Const[ifaceCloner](typedNil)
			default:
				return gen.SliceOf(gen.IntRange(1, 10), 1, 5).Map(func(xs []int) ifaceCloner {
					return &ifaceClonerImpl{Items: xs, clones: &cloneCount}
				})
			}
		})

		spec := homun.DiffSpec[ifaceCloner, int]{
			Gen: ifaceGen,
			Reference: func(in ifaceCloner) (int, error) {
				if in == nil {
					return -1, nil
				}
				if impl, ok := in.(*ifaceClonerImpl); ok && impl == nil {
					return -2, nil
				}
				return in.MutateAndSum(), nil
			},
			Candidate: func(in ifaceCloner) (int, error) {
				if in == nil {
					return -1, nil
				}
				if impl, ok := in.(*ifaceClonerImpl); ok && impl == nil {
					return -2, nil
				}
				return in.MutateAndSum(), nil
			},
			Equal: func(a, b int) bool { return a == b },
		}

		homun.CheckDiff(t, spec, homun.WithChecks(60), homun.WithSeed(7), homun.WithNoCache())
		if cloneCount.Load() == 0 {
			t.Fatal("expected non-nil interface Cloner to be cloned")
		}
	})

	t.Run("explicit_clone_overrides_cloner", func(t *testing.T) {
		var autoClones atomic.Int64
		var customClones atomic.Int64

		spec := homun.DiffSpec[valueClonerInput, int]{
			Gen: gen.SliceOf(gen.IntRange(0, 10), 1, 5).Map(func(xs []int) valueClonerInput {
				return valueClonerInput{Items: xs, clones: &autoClones}
			}),
			Clone: func(v valueClonerInput) valueClonerInput {
				customClones.Add(1)
				return valueClonerInput{Items: slices.Clone(v.Items), clones: v.clones}
			},
			Reference: func(in valueClonerInput) (int, error) {
				in.Items[0] = 123
				return len(in.Items), nil
			},
			Candidate: func(in valueClonerInput) (int, error) {
				in.Items[0] = 456
				return len(in.Items), nil
			},
			Equal: func(a, b int) bool { return a == b },
		}

		homun.CheckDiff(t, spec, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())
		if customClones.Load() != 40 || autoClones.Load() != 0 {
			t.Fatalf("expected explicit Clone (40) to override Cloner.Clone (0), got custom=%d auto=%d",
				customClones.Load(), autoClones.Load())
		}
	})
}

func TestRunWithFixtureSequentialSetupPanicLatched(t *testing.T) {
	var setups atomic.Int64
	res := homun.RunWithFixture("fixture_seq_setup_panic_latch",
		func() (int, func()) {
			setups.Add(1)
			panic("seq setup boom")
		},
		func(ht *homun.T, fix int) {
			_ = ht.Draw("x", gen.IntRange(0, 10))
		},
		homun.WithChecks(10),
		homun.WithSeed(1),
		homun.WithWorkers(1),
	)
	if res.Passed {
		t.Fatal("expected failure when sequential setup panics")
	}
	if !strings.Contains(res.FailureReport, "seq setup boom") {
		t.Fatalf("expected setup panic in FailureReport, got:\n%s", res.FailureReport)
	}
	if got := setups.Load(); got != 1 {
		t.Fatalf("expected sequential setup to be called once (latched on panic), got %d", got)
	}
}

func TestRunWithFixtureParallelSetupAndCleanupPanic(t *testing.T) {
	t.Run("all_workers_setup_panic", func(t *testing.T) {
		res := homun.RunWithFixture("fixture_par_setup_panic_all",
			func() (int, func()) {
				panic("worker setup boom")
			},
			func(ht *homun.T, _ int) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			},
			homun.WithChecks(20),
			homun.WithSeed(1),
			homun.WithWorkers(4),
		)
		if res.Passed {
			t.Fatal("expected failure on worker setup panic")
		}
		if !strings.Contains(res.FailureReport, "worker setup boom") {
			t.Fatalf("expected setup panic in FailureReport, got:\n%s", res.FailureReport)
		}
	})

	t.Run("single_worker_setup_panic_others_cleanup", func(t *testing.T) {
		var seq atomic.Int64
		var cleanups atomic.Int64
		res := homun.RunWithFixture("fixture_par_setup_panic_one",
			func() (int64, func()) {
				id := seq.Add(1)
				if id == 2 {
					panic("worker 2 setup boom")
				}
				return id, func() { cleanups.Add(1) }
			},
			func(ht *homun.T, _ int64) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			},
			homun.WithChecks(20),
			homun.WithSeed(2),
			homun.WithWorkers(4),
		)
		if res.Passed {
			t.Fatal("expected failure when one worker setup panics")
		}
		if !strings.Contains(res.FailureReport, "worker 2 setup boom") {
			t.Fatalf("expected worker 2 setup panic in FailureReport, got:\n%s", res.FailureReport)
		}
		if got := cleanups.Load(); got != seq.Load()-1 {
			t.Fatalf("expected all non-panicking workers to run cleanup: setups=%d cleanups=%d", seq.Load(), got)
		}
	})

	t.Run("worker_cleanup_panic", func(t *testing.T) {
		var seq atomic.Int64
		res := homun.RunWithFixture("fixture_par_cleanup_panic",
			func() (int64, func()) {
				id := seq.Add(1)
				return id, func() {
					if id == 1 {
						panic("worker cleanup boom")
					}
				}
			},
			func(ht *homun.T, _ int64) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			},
			homun.WithChecks(20),
			homun.WithSeed(3),
			homun.WithWorkers(4),
		)
		if res.Passed {
			t.Fatal("expected failure when worker cleanup panics")
		}
		if !strings.Contains(res.FailureReport, "worker cleanup boom") {
			t.Fatalf("expected cleanup panic in FailureReport, got:\n%s", res.FailureReport)
		}
	})
}

func TestCheckWithFixtureParallelSetupPanicAndSkipSubprocess(t *testing.T) {
	mode := os.Getenv("HOMUN_PAR_LIFECYCLE_SUB")
	switch mode {
	case "setup_panic":
		homun.CheckWithFixture(t,
			func(tb testing.TB) (int, func()) {
				panic("parallel check setup boom")
			},
			func(ht *homun.T, _ int) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			},
			homun.WithChecks(20),
			homun.WithSeed(1),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)
		return
	case "skip_prop":
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, 10))
			t.Skip("skipping parallel check")
		}, homun.WithChecks(20), homun.WithSeed(1), homun.WithWorkers(4), homun.WithNoCache())
		return
	case "skip_fixture_setup":
		homun.CheckWithFixture(t,
			func(tb testing.TB) (int, func()) {
				tb.Skip("skipping in fixture setup")
				return 0, nil
			},
			func(ht *homun.T, _ int) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			},
			homun.WithChecks(20),
			homun.WithSeed(1),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)
		return
	}

	t.Run("setup_panic_fails_cleanly_without_crashing_binary", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCheckWithFixtureParallelSetupPanicAndSkipSubprocess$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMUN_PAR_LIFECYCLE_SUB=setup_panic")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected setup_panic subprocess to fail, output:\n%s", string(out))
		}
		s := string(out)
		if !strings.Contains(s, "--- FAIL: TestCheckWithFixtureParallelSetupPanicAndSkipSubprocess") ||
			!strings.Contains(s, "parallel check setup boom") {
			t.Fatalf("expected clean test failure with setup panic message, got:\n%s", s)
		}
	})

	for _, skipMode := range []string{"skip_prop", "skip_fixture_setup"} {
		t.Run(skipMode+"_reports_SKIP_not_FAIL", func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCheckWithFixtureParallelSetupPanicAndSkipSubprocess$", "-test.v")
			cmd.Env = append(os.Environ(), "HOMUN_PAR_LIFECYCLE_SUB="+skipMode)
			out, err := cmd.CombinedOutput()
			s := string(out)
			if err != nil {
				t.Fatalf("expected %s subprocess to skip cleanly (exit 0), err=%v\noutput:\n%s", skipMode, err, s)
			}
			if !strings.Contains(s, "--- SKIP: TestCheckWithFixtureParallelSetupPanicAndSkipSubprocess") ||
				strings.Contains(s, "--- FAIL:") {
				t.Fatalf("expected SKIP without FAIL for %s, got:\n%s", skipMode, s)
			}
		})
	}
}

func TestExhaustMaxDrawsAndCoverThresholds(t *testing.T) {
	t.Run("max_draws_truncates_exhaust", func(t *testing.T) {
		res := homun.RunExhaust("exhaust_max_draws", func(ht *homun.T) {
			_ = ht.Draw("a", gen.Bool())
			_ = ht.Draw("b", gen.Bool())
			_ = ht.Draw("c", gen.Bool())
		}, homun.WithMaxDraws(2))
		if res.Passed || res.Exhausted || !res.Truncated || res.FailureSig != "truncated" {
			t.Fatalf("expected Truncated=true Exhausted=false Passed=false on WithMaxDraws hit, got %+v", res)
		}
		if !strings.Contains(res.FailureReport, "WithMaxDraws") {
			t.Fatalf("expected WithMaxDraws in FailureReport, got:\n%s", res.FailureReport)
		}
	})

	t.Run("cover_threshold_failure_and_pass", func(t *testing.T) {
		failRes := homun.RunExhaust("exhaust_cover_fail", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 99))
			ht.Cover("never_hit", 25, x > 200)
		})
		if failRes.Passed || !failRes.Exhausted || failRes.FailureSig != "coverage" {
			t.Fatalf("expected coverage failure after exhaustion, got %+v", failRes)
		}
		if !strings.Contains(failRes.FailureReport, "never_hit") {
			t.Fatalf("expected never_hit in FailureReport, got:\n%s", failRes.FailureReport)
		}

		passRes := homun.RunExhaust("exhaust_cover_pass", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 99))
			ht.Cover("half", 40, x < 50)
		})
		if !passRes.Passed || !passRes.Exhausted || passRes.Cases != 100 {
			t.Fatalf("expected passing Cover under Exhaust, got %+v", passRes)
		}
	})
}

func TestExhaustDynamicGrowthOverrunStrictCoverageChooseAndStats(t *testing.T) {
	t.Run("dynamic_tape_growth_over_1024_choices", func(t *testing.T) {
		var seen []bool
		res := homun.RunExhaust("exhaust_grow_gt1024", func(ht *homun.T) {
			for range 1099 {
				_ = ht.Draw("z", gen.IntRange(0, 0))
			}
			b := ht.Draw("tail", gen.Bool())
			seen = append(seen, b)
		}, homun.WithMaxDraws(2048))

		if !res.Passed || !res.Exhausted || res.Truncated || res.Cases != 2 || res.Discards != 0 {
			t.Fatalf("expected dynamic >1024-choice exhaust to pass with 2 cases, got %+v", res)
		}
		if !slices.Equal(seen, []bool{false, true}) {
			t.Fatalf("expected [false true], got %v", seen)
		}
	})

	t.Run("nondeterministic_choice_overrun", func(t *testing.T) {
		calls := 0
		res := homun.RunExhaust("exhaust_overrun", func(ht *homun.T) {
			calls++
			if calls == 1 {
				// First call establishes Max=5 so odometer advances choice[0] to 1.
				_ = ht.Draw("x", gen.IntRange(0, 5))
			} else {
				// Second call shrinks Max to 0 while odometer feeds choice[0]=1 -> choice overrun!
				_ = ht.Draw("x", gen.IntRange(0, 0))
			}
		})
		if res.Passed || res.Exhausted || res.FailureSig != "overrun" {
			t.Fatalf("expected FailureSig=overrun, got %+v", res)
		}
		if !strings.Contains(res.FailureReport, "overrun") {
			t.Fatalf("expected overrun explanation in FailureReport, got:\n%s", res.FailureReport)
		}
	})

	t.Run("strict_coverage_with_CoverOneOf_CoverBool_and_combined_sig", func(t *testing.T) {
		// 1. CoverOneOf + CoverBool with WithStrictCoverage passes cleanly.
		passRes := homun.RunExhaust("exhaust_strict_cov_pass", func(ht *homun.T) {
			k := ht.Draw("k", gen.OneOf("a", "b"))
			b := ht.Draw("b", gen.Bool())
			ht.CoverOneOf("k", 40, k, "a", "b")
			ht.CoverBool("b", 40, 40, b)
		}, homun.WithStrictCoverage())
		if !passRes.Passed || !passRes.Exhausted || passRes.Cases != 4 {
			t.Fatalf("expected strict coverage exhaust to pass, got %+v", passRes)
		}

		// 2. Vacuous branch-local Cover fails with FailureSig == "vacuous_coverage".
		vacRes := homun.RunExhaust("exhaust_strict_cov_vacuous", func(ht *homun.T) {
			b := ht.Draw("b", gen.Bool())
			if b {
				ht.Cover("branch_only", 10, true)
			}
		}, homun.WithStrictCoverage())
		if vacRes.Passed || !vacRes.Exhausted || vacRes.FailureSig != "vacuous_coverage" {
			t.Fatalf("expected vacuous_coverage failure, got %+v", vacRes)
		}

		// 3. Combined failure: unmet Cover + unmet Sometimes + vacuous Cover (50 cases so Wilson UCB < 50%).
		combRes := homun.RunExhaust("exhaust_strict_cov_combined", func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 49))
			ht.Cover("unmet_cov", 50, x > 100)
			ht.Sometimes("unmet_sometimes", x > 100)
			if x == 1 {
				ht.Cover("branch_vacuous", 10, true)
			}
		}, homun.WithStrictCoverage())
		if combRes.Passed || !combRes.Exhausted || combRes.FailureSig != "coverage+assertions+vacuous_coverage" {
			t.Fatalf("expected combined FailureSig coverage+assertions+vacuous_coverage, got %+v", combRes)
		}
	})

	t.Run("choose_uniform_and_weighted_in_RunExhaust", func(t *testing.T) {
		seen := make(map[string]int)
		res := homun.RunExhaust("exhaust_choose", func(ht *homun.T) {
			u := ht.Choose("u",
				homun.Case("u0", func(*homun.T) {}),
				homun.Case("u1", func(*homun.T) {}),
			)
			w := ht.Choose("w",
				homun.WeightedCase("w0", 1, func(*homun.T) {}),
				homun.WeightedCase("w1", 10, func(*homun.T) {}),
				homun.WeightedCase("w2", 100, func(*homun.T) {}),
			)
			seen[u+":"+w]++
		})
		if !res.Passed || !res.Exhausted || res.Cases != 6 {
			t.Fatalf("expected 6 Choose combinations in RunExhaust, got %+v", res)
		}
		if len(seen) != 6 {
			t.Fatalf("expected 6 distinct combinations, got %v", seen)
		}
		for k, n := range seen {
			if n != 1 {
				t.Fatalf("combination %q visited %d times, want 1", k, n)
			}
		}
	})

	t.Run("Exhaust_WithPropID_and_WithStats", func(t *testing.T) {
		homun.Exhaust(t, func(ht *homun.T) {
			b := ht.Draw("b", gen.Bool())
			ht.Classify("true_branch", b)
			ht.CoverBool("b", 40, 40, b)
		}, homun.WithPropID("exhaust_with_propid_and_stats"), homun.WithStats())
	})
}

func TestExhaustEnvChecksOverrideSubprocess(t *testing.T) {
	mode := os.Getenv("HOMUN_EXHAUST_ENV_CHECKS_SUB")
	if mode == "run" {
		homun.Exhaust(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, 49))
		}, homun.WithPropID("exhaust_env_checks"))
		return
	}

	// HOMUN_CHECKS=10 truncates a 50-case domain loudly.
	cmdTrunc := exec.Command(os.Args[0], "-test.run=^TestExhaustEnvChecksOverrideSubprocess$", "-test.v")
	cmdTrunc.Env = append(os.Environ(), "HOMUN_EXHAUST_ENV_CHECKS_SUB=run", "HOMUN_CHECKS=10")
	outTrunc, err := cmdTrunc.CombinedOutput()
	if err == nil {
		t.Fatalf("expected HOMUN_CHECKS=10 to truncate 50-case Exhaust, output:\n%s", string(outTrunc))
	}
	if !strings.Contains(string(outTrunc), "exceeded limit of 10") {
		t.Fatalf("expected limit of 10 message, got:\n%s", string(outTrunc))
	}

	// HOMUN_CHECKS=50 allows the 50-case domain to exhaust completely.
	cmdPass := exec.Command(os.Args[0], "-test.run=^TestExhaustEnvChecksOverrideSubprocess$", "-test.v")
	cmdPass.Env = append(os.Environ(), "HOMUN_EXHAUST_ENV_CHECKS_SUB=run", "HOMUN_CHECKS=50")
	outPass, err := cmdPass.CombinedOutput()
	if err != nil {
		t.Fatalf("expected HOMUN_CHECKS=50 to pass Exhaust: %v\n%s", err, string(outPass))
	}
}

func TestFixtureTargetHandoffCoverageGuidedMaxFailuresAndSeqCleanupPanic(t *testing.T) {
	t.Run("workers4_with_target_handoff_setups_eq_cleanups_eq_5", func(t *testing.T) {
		var setups atomic.Int64
		var cleanups atomic.Int64
		homun.CheckWithFixture(t,
			func(tb testing.TB) (*workerFixture, func()) {
				id := setups.Add(1)
				f := &workerFixture{id: id, cleaned: &atomic.Bool{}}
				return f, func() {
					cleanups.Add(1)
					f.cleaned.Store(true)
				}
			},
			func(ht *homun.T, f *workerFixture) {
				x := ht.Draw("x", gen.IntRange(0, 1000))
				f.calls++
				ht.Target(float64(x))
				if f.cleaned.Load() {
					ht.Fatalf("fixture %d used after cleanup", f.id)
				}
			},
			homun.WithChecks(60),
			homun.WithSeed(11),
			homun.WithWorkers(4),
			homun.WithNoCache(),
		)
		if setups.Load() != 5 || cleanups.Load() != 5 {
			t.Fatalf("expected setups==cleanups==5 (4 workers + 1 sequential target handoff), got setups=%d cleanups=%d",
				setups.Load(), cleanups.Load())
		}
	})

	t.Run("coverage_guided_with_workers4_forces_sequential_1_fixture", func(t *testing.T) {
		var setups atomic.Int64
		var cleanups atomic.Int64
		res := homun.RunWithFixture("fixture_cov_guided_workers4",
			func() (*workerFixture, func()) {
				id := setups.Add(1)
				f := &workerFixture{id: id, cleaned: &atomic.Bool{}}
				return f, func() {
					cleanups.Add(1)
					f.cleaned.Store(true)
				}
			},
			func(ht *homun.T, f *workerFixture) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				f.calls++
				ht.Sometimes("hit_high", x >= 15)
			},
			homun.WithChecks(60),
			homun.WithSeed(17),
			homun.WithCoverageGuided(),
			homun.WithWorkers(4),
		)
		if !res.Passed {
			t.Fatalf("expected pass, got:\n%s", res.FailureReport)
		}
		if setups.Load() != 1 || cleanups.Load() != 1 {
			t.Fatalf("expected setups==cleanups==1 under WithCoverageGuided()+WithWorkers(4), got setups=%d cleanups=%d",
				setups.Load(), cleanups.Load())
		}
	})

	t.Run("max_failures_2_with_workers4", func(t *testing.T) {
		var setups atomic.Int64
		var cleanups atomic.Int64
		res := homun.RunWithFixture("fixture_maxfail2_workers4",
			func() (*workerFixture, func()) {
				id := setups.Add(1)
				f := &workerFixture{id: id, cleaned: &atomic.Bool{}}
				return f, func() {
					cleanups.Add(1)
					f.cleaned.Store(true)
				}
			},
			func(ht *homun.T, f *workerFixture) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				f.calls++
				if x == 3 {
					ht.FailureID("bug_a")
					ht.Fatalf("bug a on fix %d", f.id)
				}
				if x == 14 {
					ht.FailureID("bug_b")
					ht.Fatalf("bug b on fix %d", f.id)
				}
			},
			homun.WithChecks(200),
			homun.WithSeed(9),
			homun.WithMaxFailures(2),
			homun.WithWorkers(4),
		)
		if res.Passed {
			t.Fatal("expected failure")
		}
		if len(res.Failures) != 2 {
			t.Fatalf("expected 2 distinct failures, got %d", len(res.Failures))
		}
		if setups.Load() != cleanups.Load() || setups.Load() != 8 {
			t.Fatalf("expected setups==cleanups==8 (4 workers + 4 shared parallel shrink workers), got setups=%d cleanups=%d",
				setups.Load(), cleanups.Load())
		}
	})

	t.Run("sequential_cleanup_panic_propagates", func(t *testing.T) {
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = homun.RunWithFixture("fixture_seq_cleanup_panic",
				func() (int, func()) {
					return 1, func() { panic("seq cleanup boom") }
				},
				func(ht *homun.T, _ int) {
					_ = ht.Draw("b", gen.Bool())
				},
				homun.WithChecks(5),
				homun.WithSeed(1),
				homun.WithWorkers(1),
			)
		}()
		if recovered != "seq cleanup boom" {
			t.Fatalf("expected sequential cleanup panic %q, got %#v", "seq cleanup boom", recovered)
		}
	})
}
