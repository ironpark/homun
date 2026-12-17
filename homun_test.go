package homun_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

// Compile-time check: *homun.T satisfies testify assert/require's TestingT contract
// without embedding testing.TB.
type testifyTestingT interface {
	Errorf(format string, args ...any)
	FailNow()
	Helper()
}

var _ testifyTestingT = (*homun.T)(nil)

// Compile-time check: CodegenV1 guard exists.
var _ = homun.CodegenV1

// TestTestingTBMethodDriftGuard ensures we notice immediately when a future Go release
// adds methods to testing.TB so tbAdapter stays safely isolated.
func TestTestingTBMethodDriftGuard(t *testing.T) {
	known := map[string]bool{
		"ArtifactDir": true,
		"Attr":        true,
		"Chdir":       true,
		"Cleanup":     true,
		"Context":     true,
		"Error":       true,
		"Errorf":      true,
		"Fail":        true,
		"FailNow":     true,
		"Failed":      true,
		"Fatal":       true,
		"Fatalf":      true,
		"Helper":      true,
		"Log":         true,
		"Logf":        true,
		"Name":        true,
		"Output":      true,
		"Setenv":      true,
		"Skip":        true,
		"SkipNow":     true,
		"Skipf":       true,
		"Skipped":     true,
		"TempDir":     true,
	}

	tbType := reflect.TypeFor[testing.TB]()
	actual := make(map[string]bool, tbType.NumMethod())
	for m := range tbType.Methods() {
		if !m.IsExported() {
			continue
		}
		actual[m.Name] = true
		if !known[m.Name] {
			t.Errorf("testing.TB gained new method %q; update tbAdapter in t.go and known list", m.Name)
		}
	}
	for name := range known {
		if !actual[name] {
			t.Errorf("known testing.TB method %q not found in current Go stdlib", name)
		}
	}
}

func TestGo127GenericMethodsAndInference(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var limit int64 = 50
		num := t.Draw("num", gen.IntRange(0, limit))
		if num < 0 || num > limit {
			t.Fatalf("out of range: %d", num)
		}

		g := gen.IntRange(0, 20).
			Filter(func(x int) bool { return x%2 == 0 }).
			Map(func(x int) string { return strconv.Itoa(x) }).
			FlatMap(func(s string) homun.Gen[string] {
				return gen.Const("even:" + s)
			})
		got := t.Draw("even_str", g)
		if !strings.HasPrefix(got, "even:") {
			t.Fatalf("unexpected value %q", got)
		}

		pairGen := homun.Custom(func(s *homun.Source) [2]int {
			a := s.Draw(gen.IntRange(0, 10))
			b := s.Draw(gen.IntRange(a, 10))
			return [2]int{a, b}
		})
		p := t.Draw("ordered_pair", pairGen)
		if p[0] > p[1] {
			t.Fatalf("expected p[0] <= p[1], got %v", p)
		}

		// Filter Example must retry cleanly on discards without propagating DiscardSignal.
		ex := gen.IntRange(0, 10).Filter(func(x int) bool { return x > 0 }).Example(1)
		if ex <= 0 {
			t.Fatalf("Example returned %d", ex)
		}
	}, homun.WithChecks(100), homun.WithSeed(42))
}

func TestTBAdapterIsolation(t *testing.T) {
	var createdDirs []string
	var canceledContexts int

	homun.Check(t, func(t *homun.T) {
		tb := t.TB()
		dir := tb.TempDir()
		createdDirs = append(createdDirs, dir)
		if _, err := os.Stat(dir); err != nil {
			tb.Fatalf("TempDir does not exist: %v", err)
		}

		ctx := tb.Context()
		tb.Cleanup(func() {
			if ctx.Err() != nil {
				canceledContexts++
			}
		})

		for _, tc := range []struct {
			name string
			fn   func()
		}{
			{"Setenv", func() { tb.Setenv("HOMUN_TEST_VAR", "1") }},
			{"Chdir", func() { tb.Chdir(".") }},
			{"ArtifactDir", func() { _ = tb.ArtifactDir() }},
		} {
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				tc.fn()
			}()
			if !panicked {
				t.Fatalf("expected tb.%s to panic inside homun iteration", tc.name)
			}
		}
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithWorkers(1))

	for _, dir := range createdDirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("TempDir %q was not cleaned up after iteration", dir)
		}
	}
	if canceledContexts != 5 {
		t.Fatalf("expected 5 canceled iteration contexts, got %d", canceledContexts)
	}
}

func TestCleanupFailuresAndNestedCleanupAndCanceledContext(t *testing.T) {
	// 1. Passing body with t.Errorf in Cleanup must promote to OutcomeFail.
	out, msgs := homun.EvalCheckSingleForTest(t, 1, func(t *homun.T) {
		t.Cleanup(func() {
			t.Errorf("cleanup failed")
		})
	})
	if out != tape.OutcomeFail || !slices.Contains(msgs, "cleanup failed") {
		t.Fatalf("expected OutcomeFail with cleanup msg, got out=%s msgs=%v", out, msgs)
	}

	// 2. Passing body with panic in Cleanup must promote to OutcomeFail.
	out2, _ := homun.EvalCheckSingleForTest(t, 1, func(t *homun.T) {
		t.Cleanup(func() {
			panic("cleanup boom")
		})
	})
	if out2 != tape.OutcomeFail {
		t.Fatalf("expected OutcomeFail on cleanup panic, got %s", out2)
	}

	// 3. Cleanup registered inside another cleanup (e.g. tb.TempDir() inside cleanup) must run,
	//    and Context() lazily created inside cleanup must already be canceled.
	var innerDir string
	var ctxWasCanceled bool
	out3, _ := homun.EvalCheckSingleForTest(t, 1, func(t *homun.T) {
		tb := t.TB()
		t.Cleanup(func() {
			ctxWasCanceled = tb.Context().Err() != nil
			innerDir = tb.TempDir()
		})
	})
	if out3 != tape.OutcomePass {
		t.Fatalf("expected OutcomePass, got %s", out3)
	}
	if !ctxWasCanceled {
		t.Fatalf("expected tb.Context() lazily created inside cleanup to already be canceled")
	}
	if innerDir == "" {
		t.Fatalf("inner cleanup did not run")
	}
	if _, err := os.Stat(innerDir); !os.IsNotExist(err) {
		t.Fatalf("nested TempDir %q registered during cleanup was not removed", innerDir)
	}

	// 4. Regression for Fable M2: discarded iteration (Assume/Skip) with a mock expectation
	//    t.Errorf in Cleanup must stay OutcomeDiscard (NOT promoted to false failure!).
	out4, _ := homun.EvalCheckSingleForTest(t, 1, func(t *homun.T) {
		called := false
		t.Cleanup(func() {
			if !called {
				t.Errorf("expected mock call")
			}
		})
		t.Assume(false)
		called = true
	})
	if out4 != tape.OutcomeDiscard {
		t.Fatalf("expected OutcomeDiscard when Assume(false) precedes cleanup mock assertion, got %s", out4)
	}

	// 5. homun.Run must ignore HOMUN_* env vars and set t.Name() == propName.
	t.Setenv("HOMUN_CHECKS", "1")
	t.Setenv("HOMUN_SEED", "999999")
	var seenName string
	runRes := homun.Run("CustomPropName", func(t *homun.T) {
		seenName = t.Name()
		_ = t.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithWorkers(1))
	if !runRes.Passed || runRes.Checks != 5 || runRes.Seed != 1 || seenName != "CustomPropName" {
		t.Fatalf("homun.Run violated isolation: passed=%v checks=%d seed=%d name=%q",
			runRes.Passed, runRes.Checks, runRes.Seed, seenName)
	}
}

func assertViaHomunHelper(t *homun.T) {
	t.Helper()
	t.Fatalf("boom from homun helper")
}

func assertViaTBHelper(tb testing.TB) {
	tb.Helper()
	tb.Fatalf("boom from tb helper")
}

func TestTBAdapterHelperLocationMatchesDirectHelper(t *testing.T) {
	_, _, resDirect, _, _ := homun.RunAndShrinkForTest(t, func(t *homun.T) {
		assertViaHomunHelper(t) // direct helper call site
	}, homun.WithChecks(1))

	_, _, resTB, _, _ := homun.RunAndShrinkForTest(t, func(t *homun.T) {
		assertViaTBHelper(t.TB()) // tbAdapter helper call site
	}, homun.WithChecks(1))

	// Neither location should point inside the helper function lines; both must point to this test body.
	if resDirect.BestSig.Location == "" || resTB.BestSig.Location == "" {
		t.Fatalf("missing locations: direct=%q tb=%q", resDirect.BestSig.Location, resTB.BestSig.Location)
	}
	if strings.HasPrefix(resTB.BestSig.Location, "t.go:") {
		t.Fatalf("tbAdapter.Helper recorded internal t.go frame: %q", resTB.BestSig.Location)
	}
	// Verify both point inside TestTBAdapterHelperLocationMatchesDirectHelper (within ~5 lines of each other).
	parseLine := func(loc string) int {
		parts := strings.Split(loc, ":")
		n, _ := strconv.Atoi(parts[len(parts)-1])
		return n
	}
	diff := parseLine(resTB.BestSig.Location) - parseLine(resDirect.BestSig.Location)
	if diff < 1 || diff > 10 {
		t.Fatalf("expected tbAdapter helper location near direct helper call site, got direct=%q tb=%q",
			resDirect.BestSig.Location, resTB.BestSig.Location)
	}
}

func TestConcurrentTMethodsRaceFree(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				t.Logf("worker %d", id)
				t.Label("concurrent")
				t.Cleanup(func() {})
			}(i)
		}
		wg.Wait()
	}, homun.WithChecks(20), homun.WithSeed(3))
}

func TestSkipAfterFailPreservesFailure(t *testing.T) {
	found, _, sRes, _, _ := homun.RunAndShrinkForTest(t, func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 10))
		if x >= 3 {
			t.Errorf("failed at %d", x)
			t.Skip("should not hide prior failure")
		}
	}, homun.WithChecks(50), homun.WithSeed(7))

	if !found {
		t.Fatalf("expected failure to be preserved when Skip follows Errorf")
	}
	if sRes.Status != tape.ShrinkConverged {
		t.Fatalf("expected converged shrink, got %s", sRes.Status)
	}
}

// TestZeroTapeAndMinLenFuzzDiscardZero verifies:
//   - All generators terminate cleanly on all-zero fuzz input.
//   - Required minLen elements (StringAlphaNum(3, 10), SliceOf(Int(), 2, 10)) produce VALID values
//     on all-zero and random fuzz inputs with 0% discards!
func TestZeroTapeAndMinLenFuzzDiscardZero(t *testing.T) {
	// 1. All-zero empty bytes must PASS (not discard) for StringAlphaNum(3,10) and SliceOf(Int(),2,10).
	if out := homun.EvalFuzzBytesForTest(t, []byte{}, func(t *homun.T) {
		s := t.Draw("s", gen.StringAlphaNum(3, 10))
		if s != "aaa" {
			t.Fatalf("expected \"aaa\" on zero tape, got %q", s)
		}
	}); out != tape.OutcomePass {
		t.Fatalf("StringAlphaNum(3, 10) on zero tape got %s, want pass", out)
	}

	// 2. 500 random fuzz byte slices must have 0 discards for StringAlphaNum(3, 10).
	rng := rand.New(rand.NewPCG(99, 100))
	buf := make([]byte, 32)
	for range 500 {
		for j := range buf {
			buf[j] = byte(rng.N(256))
		}
		out := homun.EvalFuzzBytesForTest(t, buf, func(t *homun.T) {
			s := t.Draw("s", gen.StringAlphaNum(3, 10))
			if len(s) < 3 || len(s) > 10 {
				t.Fatalf("invalid len %d", len(s))
			}
		})
		if out != tape.OutcomePass {
			t.Fatalf("expected 0 discards on random fuzz input for StringAlphaNum(3,10), got %s", out)
		}
	}

	// 3. Huge fixed-length SliceOf(Const(1), 1_000_000, 1_000_000) hits MaxDraws budget cleanly without OOM.
	outOOM := homun.EvalFuzzBytesForTest(t, []byte{}, func(t *homun.T) {
		_ = t.Draw("big", gen.SliceOf(gen.Const(1), 1_000_000, 1_000_000))
	})
	if outOOM != tape.OutcomeDiscard {
		t.Fatalf("expected OutcomeDiscard when hitting MaxDraws on huge SliceOf(Const), got %s", outOOM)
	}
}

// TestShrinkingBenchmarks verifies sharp minimal counterexamples across classic PBT scenarios
// including Pass 4 binary search on high correlated thresholds.
func TestShrinkingBenchmarks(t *testing.T) {
	t.Run("01_positive_threshold", func(t *testing.T) {
		found, _, sRes, rep, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			x := t.Draw("x", gen.IntRange(0, 10_000))
			if x >= 42 {
				t.Fatalf("too large: %d", x)
			}
		}, homun.WithChecks(200), homun.WithSeed(101))
		if !found || drawn["x"] != 42 {
			t.Fatalf("expected exact shrink to 42, got found=%v x=%v status=%s", found, drawn["x"], sRes.Status)
		}
		assertStrictReplayFails(t, rep, func(t *homun.T) {
			x := t.Draw("x", gen.IntRange(0, 10_000))
			if x >= 42 {
				t.Fatalf("too large: %d", x)
			}
		})
	})

	t.Run("02_negative_threshold", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			x := t.Draw("x", gen.IntRange(-5000, 5000))
			if x <= -17 {
				t.Fatalf("too negative: %d", x)
			}
		}, homun.WithChecks(200), homun.WithSeed(102))
		if !found || drawn["x"] != -17 {
			t.Fatalf("expected exact shrink to -17, got found=%v x=%v", found, drawn["x"])
		}
	})

	t.Run("03_pair_sum_threshold", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			a := t.Draw("a", gen.IntRange(0, 1000))
			b := t.Draw("b", gen.IntRange(0, 1000))
			if a+b >= 100 {
				t.Fatalf("sum %d >= 100", a+b)
			}
		}, homun.WithChecks(200), homun.WithSeed(103))
		if !found {
			t.Fatalf("expected failure")
		}
		a, b := drawn["a"].(int), drawn["b"].(int)
		if a+b != 100 {
			t.Fatalf("expected minimal sum 100, got a=%d b=%d (sum=%d)", a, b, a+b)
		}
	})

	t.Run("04_duplicate_in_slice", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 50), 0, 20))
			seen := make(map[int]bool, len(xs))
			for _, v := range xs {
				if seen[v] {
					t.Fatalf("duplicate %d in %v", v, xs)
				}
				seen[v] = true
			}
		}, homun.WithChecks(300), homun.WithSeed(104))
		if !found {
			t.Fatalf("expected duplicate failure")
		}
		xs := drawn["xs"].([]int)
		if !slices.Equal(xs, []int{0, 0}) {
			t.Fatalf("expected minimal duplicate [0 0], got %v", xs)
		}
	})

	t.Run("05_substring_bug", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			s := t.Draw("s", gen.StringAlphaNum(0, 30))
			if strings.Contains(s, "ab") {
				t.Fatalf("contains forbidden substring: %q", s)
			}
		}, homun.WithChecks(2000), homun.WithSeed(105))
		if !found {
			t.Fatalf("expected substring failure")
		}
		if drawn["s"] != "ab" {
			t.Fatalf("expected exact shrink to \"ab\", got %q", drawn["s"])
		}
	})

	t.Run("06_slice_element_threshold_with_maxLen", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 1000), 0, 5))
			for _, v := range xs {
				if v >= 50 {
					t.Fatalf("element %d >= 50", v)
				}
			}
		}, homun.WithChecks(200), homun.WithSeed(106))
		if !found {
			t.Fatalf("expected failure")
		}
		xs := drawn["xs"].([]int)
		if !slices.Equal(xs, []int{50}) {
			t.Fatalf("expected exact shrink to [50], got %v", xs)
		}
	})

	t.Run("07_minLen_slice_deletes_index_0_cleanly", func(t *testing.T) {
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 2, 10))
			for _, v := range xs {
				if v >= 10 {
					t.Fatalf("elem %d >= 10", v)
				}
			}
		}, homun.WithChecks(200), homun.WithSeed(107))
		if !found {
			t.Fatalf("expected failure")
		}
		xs := drawn["xs"].([]int)
		if len(xs) != 2 || !(slices.Equal(xs, []int{0, 10}) || slices.Equal(xs, []int{10, 0})) {
			t.Fatalf("expected minimal len-2 slice [0 10] or [10 0], got %v", xs)
		}
	})

	t.Run("08_correlated_high_threshold_binary_search", func(t *testing.T) {
		// Regression for S2: Pass 4 must binary-search high correlated thresholds quickly.
		found, _, sRes, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			a := t.Draw("a", gen.IntRange(0, 10_000))
			b := t.Draw("b", gen.IntRange(0, 10_000))
			if a == b && a >= 6000 {
				t.Fatalf("collision at %d", a)
			}
		}, homun.WithChecks(500), homun.WithSeed(108))
		// Construct directly via Repeat/seed if random checks didn't hit exact 1/10000 collision:
		if !found {
			// Verify directly with deterministic initial tape [9969, 9969] through Check+Replay-style shrink:
			prop := func(t *homun.T) {
				v := t.Draw("a", gen.IntRange(0, 10_000))
				b := t.Draw("b", gen.IntRange(0, 10_000))
				if v == b && v >= 6000 {
					t.Fatalf("collision at %d", v)
				}
			}
			// Drive tape.Shrink directly on [9969, 9969] with MaxRuns=100.
			initEv := tape.EvalResult{
				Outcome:   tape.OutcomeFail,
				Canonical: []uint64{9969, 9969},
				Choices:   []tape.Choice{{Value: 9969, Max: 10000}, {Value: 9969, Max: 10000}},
				Sig:       tape.FailureSig{ID: "col"},
			}
			res := tape.Shrink(initEv, tape.ShrinkConfig{MaxRuns: 100}, func(cand []uint64) tape.EvalResult {
				_ = prop
				if len(cand) != 2 || cand[0] != cand[1] || cand[0] < 6000 {
					return tape.EvalResult{Outcome: tape.OutcomePass, Canonical: slices.Clone(cand)}
				}
				return tape.EvalResult{
					Outcome:   tape.OutcomeFail,
					Canonical: slices.Clone(cand),
					Choices:   []tape.Choice{{Value: cand[0], Max: 10000}, {Value: cand[1], Max: 10000}},
					Sig:       tape.FailureSig{ID: "col"},
				}
			})
			if res.Status != tape.ShrinkConverged || !slices.Equal(res.Best, []uint64{6000, 6000}) {
				t.Fatalf("Pass 4 binary search failed: status=%s best=%v runs=%d", res.Status, res.Best, res.Runs)
			}
			return
		}
		if drawn["a"] != 6000 || drawn["b"] != 6000 || sRes.Runs > 100 {
			t.Fatalf("expected (6000, 6000) in <=100 runs, got (%v, %v) runs=%d", drawn["a"], drawn["b"], sRes.Runs)
		}
	})

	t.Run("09_dependent_flatmap", func(t *testing.T) {
		pairGen := gen.IntRange(0, 100).FlatMap(func(n int) homun.Gen[[2]int] {
			return gen.IntRange(n, n+50).Map(func(m int) [2]int {
				return [2]int{n, m}
			})
		})
		found, _, _, _, drawn := homun.RunAndShrinkForTest(t, func(t *homun.T) {
			p := t.Draw("pair", pairGen)
			if p[1]-p[0] >= 5 {
				t.Fatalf("gap too wide: %v", p)
			}
		}, homun.WithChecks(200), homun.WithSeed(109))
		if !found {
			t.Fatalf("expected failure")
		}
		p := drawn["pair"].([2]int)
		if p != [2]int{0, 5} {
			t.Fatalf("expected [0 5], got %v", p)
		}
	})

	t.Run("10_same_failure_and_also_found", func(t *testing.T) {
		prop := func(t *homun.T) {
			x := t.Draw("x", gen.IntRange(0, 100))
			if x >= 50 {
				t.FailureID("high_bug")
				t.Fatalf("high bug at %d", x)
			}
			if x >= 3 && x < 35 {
				t.FailureID("low_bug")
				t.Fatalf("low bug at %d", x)
			}
		}
		found, _, sRes, _, drawn := homun.RunAndShrinkForTest(t, prop,
			homun.WithChecks(500), homun.WithSeed(42),
		)
		if !found {
			t.Fatalf("expected failure")
		}
		switch sRes.BestSig.ID {
		case "high_bug":
			if drawn["x"] != 50 {
				t.Fatalf("expected high_bug shrunk to 50, got %v", drawn["x"])
			}
			if sRes.AlsoFound == nil || sRes.AlsoFound.Sig.ID != "low_bug" {
				t.Fatalf("expected AlsoFound to capture low_bug, got %+v", sRes.AlsoFound)
			}
		case "low_bug":
			if drawn["x"] != 3 {
				t.Fatalf("expected low_bug shrunk to 3, got %v", drawn["x"])
			}
		default:
			t.Fatalf("unexpected signature %q", sRes.BestSig.ID)
		}
	})
}

func TestReplayPassAfterFixAndSchemaMismatch(t *testing.T) {
	_, _, _, rep, _ := homun.RunAndShrinkForTest(t, func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 100))
		if x >= 10 {
			t.Fatalf("fail %d", x)
		}
	}, homun.WithChecks(200), homun.WithSeed(1))

	// 1. Fixed property with matching schema PASSES Replay cleanly!
	homun.Replay(t, rep, func(t *homun.T) {
		_ = t.Draw("x", gen.IntRange(0, 100))
	})

	// 2. Modified schema (0..200) must report OutcomeSchemaMismatch.
	_, schemaOut, err := homun.ReplayRawForTest(t, rep, func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 200))
		if x >= 10 {
			t.Fatalf("fail %d", x)
		}
	})
	if err != nil {
		t.Fatalf("unexpected decode error: %v", err)
	}
	if schemaOut != tape.OutcomeSchemaMismatch {
		t.Fatalf("expected OutcomeSchemaMismatch on modified generator range, got %s", schemaOut)
	}
}

// TestGoexitDiagnosticViaSubprocess exercises real public Check + runtime.Goexit and Fuzz + HOMUN_REPLAY.
func TestPublicCheckFuzzGoexitSubprocess(t *testing.T) {
	if os.Getenv("HOMUN_SUBPROC_CASE") != "" {
		switch os.Getenv("HOMUN_SUBPROC_CASE") {
		case "goexit":
			homun.Check(t, func(_ *homun.T) {
				t.Fatalf("accidental outer fatal")
			}, homun.WithChecks(5), homun.WithSeed(777), homun.WithNoCache())
		case "replay_invalid_prop_ignored":
			// Unrelated HOMUN_REPLAY (valid format for another test) must NOT break this Check.
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
		case "replay_prop_mismatch_fails":
			rep := tape.EncodeReplay("TestOther", []tape.Choice{{Value: 1, Max: 10}}, nil)
			homun.Replay(t, rep, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 10))
			})
		}
		return
	}

	runSub := func(caseName string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPublicCheckFuzzGoexitSubprocess$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMUN_SUBPROC_CASE="+caseName)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Goexit via outer t.Fatalf emits homun's diagnostic hint + seed!
	out, err := runSub("goexit")
	if err == nil {
		t.Fatalf("expected goexit subprocess to fail")
	}
	if !strings.Contains(out, "runtime.Goexit") || !strings.Contains(out, "HOMUN_SEED=777") {
		t.Fatalf("expected Goexit diagnostic + seed in output, got:\n%s", out)
	}

	// 2. HOMUN_REPLAY belonging to another test is safely ignored by unrelated Check tests.
	otherRep := tape.EncodeReplay("TestSomeOtherTest", []tape.Choice{{Value: 1, Max: 10}}, nil)
	out2, err2 := runSub("replay_invalid_prop_ignored", "HOMUN_REPLAY="+otherRep)
	if err2 != nil {
		t.Fatalf("unrelated HOMUN_REPLAY broke Check:\n%s", out2)
	}

	// 3. Explicit Replay with mismatched PropHash must fail loudly.
	out3, err3 := runSub("replay_prop_mismatch_fails")
	if err3 == nil || !strings.Contains(out3, "prop hash mismatch") {
		t.Fatalf("expected explicit Replay prop hash mismatch failure, err=%v out:\n%s", err3, out3)
	}

	// 4. Verify HOMUN_REPLAY with invalid format fails FuzzReverseRoundTrip loudly (not silently passing!).
	cmdFuzz := exec.Command(os.Args[0], "-test.run=^FuzzReverseRoundTrip$", "-test.v")
	cmdFuzz.Env = append(os.Environ(), "HOMUN_REPLAY=invalid")
	outFuzz, errFuzz := cmdFuzz.CombinedOutput()
	if errFuzz == nil || !strings.Contains(string(outFuzz), "invalid replay format") {
		t.Fatalf("expected invalid HOMUN_REPLAY to fail FuzzReverseRoundTrip, err=%v out:\n%s", errFuzz, string(outFuzz))
	}

	// 5. Verify direct runtime.Goexit probe records error on mockTB.
	var wg sync.WaitGroup
	wg.Add(1)
	var diag strings.Builder
	go func() {
		defer wg.Done()
		homun.RunGoexitProbeForTest(&captureTB{TB: t, buf: &diag}, func(_ *homun.T) {
			runtime.Goexit()
		})
	}()
	wg.Wait()
	if !strings.Contains(diag.String(), "probe_hint=ok") {
		t.Fatalf("expected Goexit probe hint, got %q", diag.String())
	}
}

type captureTB struct {
	testing.TB
	buf *strings.Builder
}

func (c *captureTB) Errorf(format string, args ...any) {
	fmt.Fprintf(c.buf, format, args...)
}

func assertStrictReplayFails(t *testing.T, rep string, prop func(t *homun.T)) {
	t.Helper()
	out, schemaOut, err := homun.ReplayRawForTest(t, rep, prop)
	if err != nil {
		t.Fatalf("ReplayRawForTest decode error: %v", err)
	}
	if out != tape.OutcomeFail {
		t.Fatalf("expected Replay outcome Fail, got %s", out)
	}
	if schemaOut != tape.OutcomePass {
		t.Fatalf("expected Replay schema validation Pass, got %s", schemaOut)
	}
}

func reverseBytes(b []byte) []byte {
	out := slices.Clone(b)
	slices.Reverse(out)
	return out
}

// FuzzReverseRoundTrip verifies native Go testing.F integration via homun.Fuzz.
func FuzzReverseRoundTrip(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		bs := t.Draw("bs", gen.Bytes(0, 32))
		if !slices.Equal(reverseBytes(reverseBytes(bs)), bs) {
			t.Fatalf("double reverse mismatch for %x", bs)
		}
	})
}

func cleanHomunEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func TestCoverClassifyAndStats(t *testing.T) {
	switch os.Getenv("HOMUN_COVER_SUBPROC") {
	case "stats_env":
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 10))
			ht.Classify("zero", x == 0)
			ht.Cover("positive", 20, x > 0)
		}, homun.WithChecks(60), homun.WithSeed(1), homun.WithNoCache())
		return
	case "stats_opt":
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 10))
			ht.Classify("zero", x == 0)
			ht.Cover("positive", 20, x > 0)
		}, homun.WithChecks(60), homun.WithSeed(1), homun.WithNoCache(), homun.WithStats())
		return
	case "fail_cover":
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			ht.Cover("rare_exact_42", 80, x == 42)
		}, homun.WithChecks(50), homun.WithSeed(1), homun.WithNoCache())
		return
	}

	// 1. Passing Cover + Classify + multi-call per-iteration dedup + separate Label/Cover namespaces.
	res := homun.Run("cover_pass", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Classify("small", x <= 5)
		// Same name in Label and Cover(false) must NOT contradict each other.
		ht.Label("shared")
		ht.Cover("shared", 0, false)
		// Calling Cover twice in the same iteration must NOT double-count hits (>100%).
		ht.Cover("any_nonneg", 95, x >= 0)
		ht.Cover("any_nonneg", 95, x >= 0)
	}, homun.WithChecks(80), homun.WithSeed(42), homun.WithStats())
	if !res.Passed {
		t.Fatalf("expected cover_pass to pass, got report:\n%s", res.FailureReport)
	}
	if res.CoverCounts["any_nonneg"] != 80 {
		t.Fatalf("expected per-iteration dedup CoverCounts=80, got %d", res.CoverCounts["any_nonneg"])
	}
	if res.LabelCounts["shared"] != 80 || res.CoverCounts["shared"] != 0 {
		t.Fatalf("expected independent LabelCounts['shared']=80 and CoverCounts['shared']=0, got label=%d cover=%d",
			res.LabelCounts["shared"], res.CoverCounts["shared"])
	}
	if res.LabelCounts["small"] == 0 {
		t.Fatalf("expected Classify('small') > 0, got %v", res.LabelCounts)
	}
	if !strings.Contains(res.StatsReport, "[PASS] any_nonneg") {
		t.Fatalf("expected WithStats() to populate Result.StatsReport, got:\n%s", res.StatsReport)
	}

	// 2. Wilson upper-bound statistical guard (Fable M1): small sample size (checks=10)
	//    with true rate ~48% vs minPct=40% must have ZERO false failures across 50 seeds!
	for seed := uint64(1); seed <= 50; seed++ {
		r := homun.Run("small_sample_cover", func(ht *homun.T) {
			b := ht.Draw("b", gen.Bool())
			ht.Cover("true_half", 40, b)
		}, homun.WithChecks(10), homun.WithSeed(seed))
		if !r.Passed {
			t.Fatalf("seed %d: false positive Cover failure on small sample:\n%s", seed, r.FailureReport)
		}
	}

	// 3. Real coverage deficit fails reliably with FailureSig="coverage".
	failRes := homun.Run("cover_fail", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 1000))
		ht.Cover("impossible_99pct", 99, x == 7)
	}, homun.WithChecks(50), homun.WithSeed(3))
	if failRes.Passed {
		t.Fatalf("expected cover_fail to fail coverage threshold")
	}
	if failRes.FailureSig != "coverage" || !strings.Contains(failRes.FailureReport, "[FAIL] impossible_99pct") {
		t.Fatalf("unexpected coverage failure: sig=%q report:\n%s", failRes.FailureSig, failRes.FailureReport)
	}

	// 4. Property failure still preserves LabelCounts from prior passing iterations ONLY
	//    (excluding failing, discarded, and shrinking re-evaluations; Astra M1).
	iter := 0
	propFailRes := homun.Run("label_on_fail", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		iter++
		if iter == 1 {
			ht.Label("ok_pass")
			return
		}
		if iter == 2 {
			ht.Label("discarded_should_not_count")
			ht.Assume(false)
		}
		ht.Label("failed_should_not_count")
		ht.Fatalf("fail on iter %d", iter)
	}, homun.WithChecks(10), homun.WithSeed(1), homun.WithStats())
	if propFailRes.Passed {
		t.Fatalf("expected propFailRes to fail")
	}
	if propFailRes.Checks != 1 || propFailRes.LabelCounts["ok_pass"] != 1 {
		t.Fatalf("expected Checks=1 and LabelCounts['ok_pass']=1 on failing Run, got checks=%d labels=%v",
			propFailRes.Checks, propFailRes.LabelCounts)
	}
	if propFailRes.LabelCounts["discarded_should_not_count"] != 0 || propFailRes.LabelCounts["failed_should_not_count"] != 0 {
		t.Fatalf("discarded/failed/shrink labels must not be counted in LabelCounts: %v", propFailRes.LabelCounts)
	}

	// 5. Invalid Cover arguments panic inside the property (caught as FailurePanic by homun).
	for _, tc := range []struct {
		name   string
		minPct float64
	}{
		{"", 10},
		{"neg", -1},
		{"over100", 101},
	} {
		badRes := homun.Run("bad_cover", func(ht *homun.T) {
			ht.Cover(tc.name, tc.minPct, true)
		}, homun.WithChecks(1), homun.WithSeed(1))
		if badRes.Passed || !strings.Contains(badRes.FailureReport, "T.Cover") {
			t.Errorf("Cover(%q, %v): expected T.Cover panic failure, got passed=%v report=%s",
				tc.name, tc.minPct, badRes.Passed, badRes.FailureReport)
		}
	}

	// 6. Single-tape Replay does NOT enforce Cover percentage thresholds.
	seedRes := homun.Run(t.Name(), func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		if x >= 0 {
			ht.Fatalf("capture valid tape")
		}
	}, homun.WithChecks(1), homun.WithMaxShrinks(1), homun.WithSeed(1))
	homun.Replay(t, seedRes.Replay, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		ht.Cover("never_hit", 99, x == 999)
	})

	// 7. Subprocesses with isolated HOMUN_* env: HOMUN_STATS=1, WithStats() option, and failing Cover.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCoverClassifyAndStats$", "-test.v")
	cmd.Env = cleanHomunEnv("HOMUN_COVER_SUBPROC=stats_env", "HOMUN_STATS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("HOMUN_STATS=1 subprocess failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "homun: label distribution") || !strings.Contains(string(out), "[PASS] positive") {
		t.Fatalf("expected label distribution table in HOMUN_STATS=1 output, got:\n%s", string(out))
	}

	cmdOpt := exec.Command(os.Args[0], "-test.run=^TestCoverClassifyAndStats$", "-test.v")
	cmdOpt.Env = cleanHomunEnv("HOMUN_COVER_SUBPROC=stats_opt")
	outOpt, errOpt := cmdOpt.CombinedOutput()
	if errOpt != nil {
		t.Fatalf("WithStats() subprocess failed: %v\n%s", errOpt, string(outOpt))
	}
	if !strings.Contains(string(outOpt), "homun: label distribution") || !strings.Contains(string(outOpt), "[PASS] positive") {
		t.Fatalf("expected label distribution table from WithStats() option, got:\n%s", string(outOpt))
	}

	cmd2 := exec.Command(os.Args[0], "-test.run=^TestCoverClassifyAndStats$", "-test.v")
	cmd2.Env = cleanHomunEnv("HOMUN_COVER_SUBPROC=fail_cover")
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil {
		t.Fatalf("expected fail_cover subprocess to fail, got:\n%s", string(out2))
	}
	if !strings.Contains(string(out2), "[FAIL] rare_exact_42") {
		t.Fatalf("expected [FAIL] rare_exact_42 in output, got:\n%s", string(out2))
	}
}

func TestAssumeSizeRampDoesNotStallAtZero(t *testing.T) {
	// Regression: bidirectional golden-ratio sweep on >=3 consecutive Assume discards must:
	//  1. Unblock large-input preconditions (`len >= 10, 20, 30`).
	//  2. NOT regress small-input preconditions (`len <= 2` over 1000 checks, Fable S1).
	//  3. Preserve unbiased `t.Cover("empty_slice", ...)` under size-independent 50% Assume (Carbon SF-1).
	for _, minLen := range []int{10, 20, 30} {
		res := homun.Run("assume_size_ramp_large", func(ht *homun.T) {
			xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 10), 0, 100))
			ht.Assume(len(xs) >= minLen)
		}, homun.WithChecks(100), homun.WithSeed(1))
		if !res.Passed || res.Checks != 100 {
			t.Fatalf("minLen=%d: expected 100 passed checks without giving up, got passed=%v checks=%d discards=%d\n%s",
				minLen, res.Passed, res.Checks, res.Discards, res.FailureReport)
		}
	}

	resSmall := homun.Run("assume_size_ramp_small", func(ht *homun.T) {
		xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 9), 0, 100))
		ht.Assume(len(xs) <= 2)
	}, homun.WithChecks(1000), homun.WithSeed(1))
	if !resSmall.Passed || resSmall.Checks != 1000 {
		t.Fatalf("len<=2 (1000 checks): expected pass, got passed=%v checks=%d discards=%d",
			resSmall.Passed, resSmall.Checks, resSmall.Discards)
	}

	resCov := homun.Run("assume_cover_unbiased", func(ht *homun.T) {
		n := ht.Draw("n", gen.IntRange(0, 100))
		ht.Assume(n%2 == 0)
		xs := ht.Draw("xs", gen.SliceOf(gen.IntRange(0, 10), 0, 64))
		ht.Cover("empty_slice", 5.0, len(xs) == 0)
	}, homun.WithChecks(2000), homun.WithSeed(7))
	if !resCov.Passed {
		t.Fatalf("expected Cover(empty_slice, 5%%) under size-independent Assume to pass:\n%s", resCov.FailureReport)
	}
}

func TestGenIsZeroAndWithStrictCorpus(t *testing.T) {
	var zero homun.Gen[int]
	if !zero.IsZero() {
		t.Fatal("zero-value Gen[int].IsZero() = false, want true")
	}
	if gen.Int().IsZero() {
		t.Fatal("gen.Int().IsZero() = true, want false")
	}

	// Verify WithStrictCorpus fails loudly on a corrupt .replay file without HOMUN_CORPUS_STRICT env var.
	corpusDir := t.TempDir()
	const propID = "strict_opt_prop"
	sum := sha256.Sum256([]byte(propID))
	propDir := filepath.Join(corpusDir, propID+"_"+hex.EncodeToString(sum[:4]))
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "bad.replay"), []byte("v1:notvalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run Check in a subprocess so t.Fatalf from strict corpus failure can be asserted cleanly.
	cmd := exec.Command(os.Args[0], "-test.run=^TestStrictCorpusOptionHelper$")
	cmd.Env = append(os.Environ(), "HOMUN_STRICT_OPT_DIR="+corpusDir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected WithStrictCorpus() to fail on corrupt corpus file, got PASS:\n%s", string(out))
	}
	if !strings.Contains(string(out), "strict") && !strings.Contains(string(out), "corrupt") && !strings.Contains(string(out), "invalid") {
		t.Fatalf("unexpected strict corpus failure output:\n%s", string(out))
	}
}

func TestStrictCorpusOptionHelper(t *testing.T) {
	dir := os.Getenv("HOMUN_STRICT_OPT_DIR")
	if dir == "" {
		return
	}
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithPropID("strict_opt_prop"), homun.WithCorpusDir(dir), homun.WithStrictCorpus(), homun.WithNoCache(), homun.WithChecks(5))
}
