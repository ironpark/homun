package homun_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

func TestCoverOneOfAndCoverBool(t *testing.T) {
	// CoverOneOf passes when all variants are hit and produces no vacuous warnings.
	passRes := homun.Run("cover_oneof_pass", func(ht *homun.T) {
		kind := ht.Draw("kind", gen.OneOf("alpha", "beta", "gamma"))
		ht.CoverOneOf("kind", 15, kind, "alpha", "beta", "gamma")
	}, homun.WithChecks(120), homun.WithSeed(7), homun.WithStats(), homun.WithStrictCoverage())
	if !passRes.Passed {
		t.Fatalf("expected CoverOneOf to pass, got:\n%s", passRes.FailureReport)
	}
	if len(passRes.VacuousWarnings) != 0 {
		t.Fatalf("expected no vacuous warnings for CoverOneOf, got %v", passRes.VacuousWarnings)
	}
	for _, k := range []string{"kind:alpha", "kind:beta", "kind:gamma"} {
		if passRes.CoverCounts[k] <= 0 {
			t.Fatalf("expected positive CoverCounts[%q], got %v", k, passRes.CoverCounts)
		}
	}

	// CoverOneOf fails when a declared variant is never hit.
	missRes := homun.Run("cover_oneof_miss", func(ht *homun.T) {
		kind := ht.Draw("kind", gen.OneOf("alpha", "beta"))
		ht.CoverOneOf("kind", 15, kind, "alpha", "beta", "missing")
	}, homun.WithChecks(120), homun.WithSeed(9))
	if missRes.Passed {
		t.Fatalf("expected CoverOneOf with missing variant to fail")
	}
	if !strings.Contains(missRes.FailureReport, "kind:missing") {
		t.Fatalf("expected kind:missing in FailureReport, got:\n%s", missRes.FailureReport)
	}

	// CoverBool passes when both branches hit and produces no vacuous warnings.
	boolPass := homun.Run("cover_bool_pass", func(ht *homun.T) {
		b := ht.Draw("b", gen.Bool())
		ht.CoverBool("flag", 25, 25, b)
	}, homun.WithChecks(100), homun.WithSeed(11), homun.WithStrictCoverage())
	if !boolPass.Passed {
		t.Fatalf("expected CoverBool to pass, got:\n%s", boolPass.FailureReport)
	}
	if len(boolPass.VacuousWarnings) != 0 {
		t.Fatalf("expected no vacuous warnings for CoverBool, got %v", boolPass.VacuousWarnings)
	}
	if boolPass.CoverCounts["flag:true"] <= 0 || boolPass.CoverCounts["flag:false"] <= 0 {
		t.Fatalf("expected both flag:true and flag:false hits, got %v", boolPass.CoverCounts)
	}

	// CoverBool fails when one side is never hit.
	boolFail := homun.Run("cover_bool_fail", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.CoverBool("always_nonneg", 50, 15, x >= 0)
	}, homun.WithChecks(120), homun.WithSeed(12))
	if boolFail.Passed {
		t.Fatalf("expected CoverBool to fail when false branch never hits")
	}
	if !strings.Contains(boolFail.FailureReport, "always_nonneg:false") {
		t.Fatalf("expected always_nonneg:false in FailureReport, got:\n%s", boolFail.FailureReport)
	}

	// Zero Choice-Tape draws: Replay token must match identical property without CoverOneOf/CoverBool.
	baseFail := homun.Run("cover_zero_draws", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		if x >= 5 {
			ht.Fatalf("boom %d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(3))
	withCoverFail := homun.Run("cover_zero_draws", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.CoverOneOf("x", 1, x, 0, 1, 2)
		ht.CoverBool("even", 10, 10, x%2 == 0)
		if x >= 5 {
			ht.Fatalf("boom %d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(3))
	if baseFail.Replay == "" || baseFail.Replay != withCoverFail.Replay {
		t.Fatalf("CoverOneOf/CoverBool must draw zero Choice-Tape values: base=%q got=%q", baseFail.Replay, withCoverFail.Replay)
	}
}

func TestCoverOneOfAndCoverBool_InvalidArgsPanic(t *testing.T) {
	checkPanic := func(name string, fn func(ht *homun.T)) {
		t.Helper()
		panicked := false
		res := homun.Run(name, func(ht *homun.T) {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn(ht)
		}, homun.WithChecks(1), homun.WithSeed(1))
		if !res.Passed || !panicked {
			t.Fatalf("expected %s to panic synchronously (passed=%v panicked=%v)", name, res.Passed, panicked)
		}
	}

	checkPanic("CoverOneOf_empty_prefix", func(ht *homun.T) { ht.CoverOneOf("", 10, 1, 1, 2) })
	checkPanic("CoverOneOf_empty_all", func(ht *homun.T) { ht.CoverOneOf("p", 10, 1) })
	checkPanic("CoverOneOf_neg_pct", func(ht *homun.T) { ht.CoverOneOf("p", -1, 1, 1) })
	checkPanic("CoverOneOf_gt100_pct", func(ht *homun.T) { ht.CoverOneOf("p", 101, 1, 1) })
	checkPanic("CoverOneOf_nan_pct", func(ht *homun.T) { ht.CoverOneOf("p", math.NaN(), 1, 1) })

	checkPanic("CoverBool_empty_name", func(ht *homun.T) { ht.CoverBool("", 10, 10, true) })
	checkPanic("CoverBool_neg_true", func(ht *homun.T) { ht.CoverBool("b", -1, 10, true) })
	checkPanic("CoverBool_gt100_true", func(ht *homun.T) { ht.CoverBool("b", 101, 10, true) })
	checkPanic("CoverBool_nan_true", func(ht *homun.T) { ht.CoverBool("b", math.NaN(), 10, true) })
	checkPanic("CoverBool_neg_false", func(ht *homun.T) { ht.CoverBool("b", 10, -1, true) })
	checkPanic("CoverBool_gt100_false", func(ht *homun.T) { ht.CoverBool("b", 10, 101, true) })
	checkPanic("CoverBool_nan_false", func(ht *homun.T) { ht.CoverBool("b", 10, math.NaN(), true) })
}

func TestVacuousCoverageAndSometimesDiagnostics(t *testing.T) {
	// 1. Dynamic Cover label ("k:" + v) + branch-local Sometimes trigger VacuousWarnings & [WARN] in StatsReport.
	warnRes := homun.Run("vacuous_warn", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 3))
		ht.Cover("k:"+strconv.Itoa(v), 5, true)
		if v == 2 {
			ht.Sometimes("branch_only_sometimes", true)
		}
	}, homun.WithChecks(80), homun.WithSeed(42), homun.WithStats())
	if !warnRes.Passed {
		t.Fatalf("expected non-strict vacuous run to pass, got:\n%s", warnRes.FailureReport)
	}
	if len(warnRes.VacuousWarnings) < 2 {
		t.Fatalf("expected vacuous warnings for dynamic cover and branch-local sometimes, got %v", warnRes.VacuousWarnings)
	}
	if !slices.IsSorted(warnRes.VacuousWarnings) {
		t.Fatalf("expected VacuousWarnings to be sorted deterministically, got %v", warnRes.VacuousWarnings)
	}
	if !strings.Contains(warnRes.StatsReport, "[WARN]") ||
		!strings.Contains(warnRes.StatsReport, `cover "k:0"`) ||
		!strings.Contains(warnRes.StatsReport, `sometimes "branch_only_sometimes"`) {
		t.Fatalf("expected [WARN] lines in StatsReport, got:\n%s", warnRes.StatsReport)
	}

	// 2. WithStrictCoverage turns vacuous warnings into a failure in Run.
	strictRes := homun.Run("vacuous_strict", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 3))
		ht.Cover("k:"+strconv.Itoa(v), 5, true)
		if v == 2 {
			ht.Sometimes("branch_only_sometimes", true)
		}
	}, homun.WithChecks(80), homun.WithSeed(42), homun.WithStrictCoverage())
	if strictRes.Passed {
		t.Fatalf("expected WithStrictCoverage to fail on vacuous observations")
	}
	if !strings.Contains(strictRes.FailureReport, "[WARN]") || !strings.Contains(strictRes.FailureReport, "branch_only_sometimes") {
		t.Fatalf("expected vacuous warnings in FailureReport, got:\n%s", strictRes.FailureReport)
	}
	if len(strictRes.VacuousWarnings) == 0 {
		t.Fatalf("expected VacuousWarnings populated on strict failure")
	}

	// 3. Branch-local Sometimes registered in WithExpectReached MUST NOT warn.
	expectRes := homun.Run("vacuous_expect_reached", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 3))
		if v == 2 {
			ht.Sometimes("expected_branch", true)
		}
	}, homun.WithChecks(80), homun.WithSeed(42), homun.WithExpectReached("expected_branch"), homun.WithStrictCoverage())
	if !expectRes.Passed {
		t.Fatalf("expected WithExpectReached to suppress vacuous Sometimes warning, got:\n%s", expectRes.FailureReport)
	}
	if len(expectRes.VacuousWarnings) != 0 {
		t.Fatalf("expected no vacuous warnings when Sometimes is in WithExpectReached, got %v", expectRes.VacuousWarnings)
	}

	// 4. Unconditional always-true Cover and Sometimes (hits == total) MUST NOT warn.
	alwaysTrueRes := homun.Run("vacuous_always_true", func(ht *homun.T) {
		_ = ht.Draw("v", gen.IntRange(0, 10))
		ht.Cover("always_true_cover", 50, true)
		ht.Sometimes("always_true_sometimes", true)
	}, homun.WithChecks(40), homun.WithSeed(5), homun.WithStrictCoverage())
	if !alwaysTrueRes.Passed {
		t.Fatalf("expected unconditional always-true Cover/Sometimes to pass under WithStrictCoverage, got:\n%s", alwaysTrueRes.FailureReport)
	}
	if len(alwaysTrueRes.VacuousWarnings) != 0 {
		t.Fatalf("expected no vacuous warnings when hits == total, got %v", alwaysTrueRes.VacuousWarnings)
	}

	// 5. Loop-based Sometimes that observes both false and true in the same iteration MUST NOT warn
	// even if other iterations skip the loop completely.
	loopRes := homun.Run("vacuous_loop_sometimes", func(ht *homun.T) {
		n := ht.Draw("n", gen.IntRange(0, 3))
		if n > 0 {
			ht.Sometimes("loop_cond", false)
			ht.Sometimes("loop_cond", true)
		}
	}, homun.WithChecks(40), homun.WithSeed(5), homun.WithStrictCoverage())
	if !loopRes.Passed {
		t.Fatalf("expected loop Sometimes observing false+true in same iteration to pass, got:\n%s", loopRes.FailureReport)
	}
	if len(loopRes.VacuousWarnings) != 0 {
		t.Fatalf("expected no vacuous warnings when false was observed in same iteration, got %v", loopRes.VacuousWarnings)
	}

	// 6. Parallel WithWorkers produces deterministic vacuous warnings.
	w2 := homun.Run("vacuous_workers", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 2))
		if v == 1 {
			ht.Cover("branch_cov", 5, true)
		}
	}, homun.WithChecks(60), homun.WithSeed(19), homun.WithWorkers(2), homun.WithStrictCoverage())
	w4 := homun.Run("vacuous_workers", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 2))
		if v == 1 {
			ht.Cover("branch_cov", 5, true)
		}
	}, homun.WithChecks(60), homun.WithSeed(19), homun.WithWorkers(4), homun.WithStrictCoverage())
	if w2.Passed || w4.Passed {
		t.Fatalf("expected strict vacuous coverage to fail under WithWorkers")
	}
	if !slices.Equal(w2.VacuousWarnings, w4.VacuousWarnings) {
		t.Fatalf("non-deterministic VacuousWarnings across workers: %v vs %v", w2.VacuousWarnings, w4.VacuousWarnings)
	}

	// 7. WithStrictCoverage is ignored during Replay and Fuzz.
	failForReplay := homun.Run("strict_ignored_replay", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 5))
		if v == 1 {
			ht.Fatalf("capture token")
		}
	}, homun.WithChecks(50), homun.WithSeed(1))
	if failForReplay.Replay == "" {
		t.Fatalf("expected replay token")
	}
	homun.Replay(t, failForReplay.Replay, func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 5))
		if v == 1 {
			ht.Cover("branch_only", 5, true)
			ht.Sometimes("branch_only_s", true)
		}
	}, homun.WithIgnorePropHash(), homun.WithStrictCoverage())

	if fOut := homun.EvalFuzzBytesForTest(t, []byte{1, 2, 3}, func(ht *homun.T) {
		v := ht.Draw("v", gen.IntRange(0, 5))
		if v == 1 {
			ht.Cover("branch_only", 5, true)
			ht.Sometimes("branch_only_s", true)
		}
	}); fOut != tape.OutcomePass {
		t.Fatalf("expected Fuzz to ignore vacuous coverage diagnostics, got %s", fOut)
	}
}

func TestRandReader_DeterminismReplayZeroTapeAndConcurrency(t *testing.T) {
	// 1. T.RandReader determinism across strict homun.Replay with crypto/ed25519 + raw byte streams
	// (plus crypto/ecdsa compatibility; note stdlib ecdsa.GenerateKey intentionally injects
	// randutil.MaybeReadByte jitter, whereas ed25519.GenerateKey and direct Read are strictly deterministic).
	failRes := homun.Run("rand_reader_replay", func(ht *homun.T) {
		r := ht.RandReader()
		pub, _, err := ed25519.GenerateKey(r)
		if err != nil {
			ht.Fatalf("ed25519.GenerateKey: %v", err)
		}
		stream := make([]byte, 64)
		if _, err := io.ReadFull(r, stream); err != nil {
			ht.Fatalf("ReadFull: %v", err)
		}
		if _, err := ecdsa.GenerateKey(elliptic.P256(), r); err != nil {
			ht.Fatalf("ecdsa.GenerateKey: %v", err)
		}
		if len(pub) == ed25519.PublicKeySize && stream[0]&1 == 1 {
			ht.Fatalf("trigger failure on odd stream[0]=%02x pub=%x", stream[0], pub[:8])
		}
	}, homun.WithChecks(50), homun.WithSeed(12345))

	if failRes.Passed || failRes.Replay == "" {
		t.Fatalf("expected failure with replay token")
	}
	if !strings.Contains(failRes.FailureReport, "rand_reader = ") || !strings.Contains(failRes.FailureReport, "chacha8(") {
		t.Fatalf("expected compact rand_reader draw entry in FailureReport, got:\n%s", failRes.FailureReport)
	}

	runReplay := func() (pub []byte, stream []byte) {
		out, schemaOut, err := homun.ReplayRawForTest(t, failRes.Replay, func(ht *homun.T) {
			r := ht.RandReader()
			edPub, _, err := ed25519.GenerateKey(r)
			if err != nil {
				ht.Fatalf("ed25519.GenerateKey: %v", err)
			}
			buf := make([]byte, 64)
			if _, err := io.ReadFull(r, buf); err != nil {
				ht.Fatalf("ReadFull: %v", err)
			}
			if _, err := ecdsa.GenerateKey(elliptic.P256(), r); err != nil {
				ht.Fatalf("ecdsa.GenerateKey: %v", err)
			}
			pub = slices.Clone(edPub)
			stream = buf
			if buf[0]&1 == 1 {
				ht.Fatalf("trigger failure on odd stream[0]=%02x pub=%x", buf[0], edPub[:8])
			}
		})
		if err != nil || out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
			t.Fatalf("strict Replay failed: out=%s schema=%s err=%v", out, schemaOut, err)
		}
		return pub, stream
	}

	pub1, stream1 := runReplay()
	pub2, stream2 := runReplay()
	if !bytes.Equal(pub1, pub2) {
		t.Fatalf("ed25519 public key mismatch across Replays: %x vs %x", pub1, pub2)
	}
	if !bytes.Equal(stream1, stream2) {
		t.Fatalf("stream bytes mismatch across Replays: %x vs %x", stream1, stream2)
	}
	wantPubFragment := fmt.Sprintf("pub=%x", pub1[:8])
	if !strings.Contains(failRes.FailureReport, wantPubFragment) {
		t.Fatalf("replayed ed25519 key %s did not match shrunk FailureReport:\n%s", wantPubFragment, failRes.FailureReport)
	}

	// 2. Source.RandReader inside homun.Custom: all-zero tape produces all-zero 32-byte ChaCha8 seed.
	byteGen := homun.Custom(func(s *homun.Source) []byte {
		r := s.RandReader()
		buf := make([]byte, 32)
		if _, err := io.ReadFull(r, buf); err != nil {
			panic(err)
		}
		return buf
	})
	expectedZero := make([]byte, 32)
	_, _ = rand.NewChaCha8([32]byte{}).Read(expectedZero)

	// Force all-zero tape via a property that always fails (shrinking minimizes all 4 seed words to 0).
	var zeroShrunk []byte
	zeroRes := homun.Run("rand_reader_zero_tape", func(ht *homun.T) {
		b := ht.Draw("b", byteGen)
		zeroShrunk = b
		ht.Fatalf("always fail to shrink to zero tape: %s", hex.EncodeToString(b[:8]))
	}, homun.WithChecks(5), homun.WithSeed(99))
	if zeroRes.Passed {
		t.Fatalf("expected failure")
	}
	if !bytes.Equal(zeroShrunk, expectedZero) {
		t.Fatalf("expected shrunk zero-tape Source.RandReader to match ChaCha8(zero seed):\n  got:  %x\n  want: %x", zeroShrunk, expectedZero)
	}

	// Verify strict homun.Replay on zero-tape token passes when bug is fixed.
	var replayedZero []byte
	homun.Replay(t, zeroRes.Replay, func(ht *homun.T) {
		replayedZero = ht.Draw("b", byteGen)
	}, homun.WithIgnorePropHash())
	if !bytes.Equal(replayedZero, expectedZero) {
		t.Fatalf("Replay zero-tape mismatch: got %x want %x", replayedZero, expectedZero)
	}

	// 3. Concurrent Read safety under -race.
	homun.Check(t, func(ht *homun.T) {
		r := ht.RandReader()
		var wg sync.WaitGroup
		const goroutines = 8
		const chunkSize = 64
		for range goroutines {
			wg.Go(func() {
				buf := make([]byte, chunkSize)
				n, err := io.ReadFull(r, buf)
				if err != nil || n != chunkSize {
					ht.Errorf("concurrent ReadFull failed: n=%d err=%v", n, err)
				}
			})
		}
		wg.Wait()
	}, homun.WithChecks(10), homun.WithSeed(7), homun.WithNoCache())
}

func TestWithFailureIDAndFailureIDOf(t *testing.T) {
	if got := homun.WithFailureID("id", nil); got != nil {
		t.Fatalf("expected nil for nil error, got %v", got)
	}
	if id, ok := homun.FailureIDOf(nil); ok || id != "" {
		t.Fatalf("expected (\"\", false) for nil error, got (%q, %v)", id, ok)
	}

	baseErr := errors.New("disk full")
	if got := homun.WithFailureID("", baseErr); got != baseErr {
		t.Fatalf("expected unchanged error when id is empty")
	}
	if id, ok := homun.FailureIDOf(baseErr); ok || id != "" {
		t.Fatalf("expected (\"\", false) for unwrapped error, got (%q, %v)", id, ok)
	}

	tagged := homun.WithFailureID("storage:enospc", baseErr)
	if tagged.Error() != "disk full" {
		t.Fatalf("expected Error()=%q, got %q", "disk full", tagged.Error())
	}
	if !errors.Is(tagged, baseErr) {
		t.Fatalf("expected errors.Is(tagged, baseErr) to be true")
	}
	if id, ok := homun.FailureIDOf(tagged); !ok || id != "storage:enospc" {
		t.Fatalf("expected (\"storage:enospc\", true), got (%q, %v)", id, ok)
	}

	wrapped := fmt.Errorf("commit failed: %w", tagged)
	if !errors.Is(wrapped, baseErr) {
		t.Fatalf("expected errors.Is through fmt.Errorf %%w to preserve baseErr")
	}
	if id, ok := homun.FailureIDOf(wrapped); !ok || id != "storage:enospc" {
		t.Fatalf("expected FailureIDOf through %%w to return (\"storage:enospc\", true), got (%q, %v)", id, ok)
	}
}

func TestScope_NestedIDsRestoreExplicitIDAndPanics(t *testing.T) {
	// 1. Nested Scope stamps "outer:inner" on Fatalf/Errorf/Fail.
	nestedRes := homun.Run("scope_nested", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Scope("outer", func(ht *homun.T) {
			ht.Scope("inner", func(ht *homun.T) {
				if x >= 5 {
					ht.Errorf("bad x=%d", x)
				}
			})
		})
	}, homun.WithChecks(60), homun.WithSeed(3))
	if nestedRes.Passed {
		t.Fatalf("expected nested scope failure")
	}
	if nestedRes.FailureSig != "id=outer:inner" {
		t.Fatalf("expected FailureSig id=outer:inner, got %q", nestedRes.FailureSig)
	}
	if !strings.Contains(nestedRes.FailureReport, "bad x=5") {
		t.Fatalf("expected shrunk x=5, got:\n%s", nestedRes.FailureReport)
	}

	// 2. Scope via bare Fail().
	failRes := homun.Run("scope_fail", func(ht *homun.T) {
		ht.Scope("bare", func(ht *homun.T) {
			ht.Fail()
		})
	}, homun.WithChecks(5), homun.WithSeed(1))
	if failRes.Passed || failRes.FailureSig != "id=bare" {
		t.Fatalf("expected FailureSig id=bare for Fail(), got passed=%v sig=%q", failRes.Passed, failRes.FailureSig)
	}

	// 3. Clean exit restores scope stack so subsequent failures do NOT inherit the popped scope.
	restoreRes := homun.Run("scope_restore", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Scope("clean_scope", func(ht *homun.T) {
			if x < 0 {
				ht.Fatalf("unreachable")
			}
		})
		if x >= 3 {
			ht.Fatalf("outside failure x=%d", x)
		}
	}, homun.WithChecks(50), homun.WithSeed(2))
	if restoreRes.Passed {
		t.Fatalf("expected failure outside scope")
	}
	if strings.Contains(restoreRes.FailureSig, "clean_scope") {
		t.Fatalf("popped scope leaked into outside failure: sig=%q", restoreRes.FailureSig)
	}

	// 4. Explicit t.FailureID inside Scope is preserved.
	explicitRes := homun.Run("scope_explicit_id", func(ht *homun.T) {
		ht.Scope("outer", func(ht *homun.T) {
			ht.FailureID("custom_id")
			ht.Fatalf("boom")
		})
	}, homun.WithChecks(5), homun.WithSeed(1))
	if explicitRes.Passed || explicitRes.FailureSig != "id=custom_id" {
		t.Fatalf("expected explicit FailureID preserved, got passed=%v sig=%q", explicitRes.Passed, explicitRes.FailureSig)
	}

	// 5. Panic inside nested Scope carries the innermost scope's FailureID.
	panicRes := homun.Run("scope_panic", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		ht.Scope("outer", func(ht *homun.T) {
			ht.Scope("inner", func(ht *homun.T) {
				if x >= 4 {
					panic(fmt.Sprintf("boom %d", x))
				}
			})
		})
	}, homun.WithChecks(60), homun.WithSeed(5))
	if panicRes.Passed {
		t.Fatalf("expected panic failure")
	}
	if panicRes.FailureSig != "id=outer:inner" {
		t.Fatalf("expected panic FailureSig id=outer:inner, got %q", panicRes.FailureSig)
	}
	if !strings.Contains(panicRes.FailureReport, "boom 4") {
		t.Fatalf("expected shrunk panic boom 4, got:\n%s", panicRes.FailureReport)
	}

	// 6. Distinct scopes isolate failures under WithMaxFailures(2).
	multiRes := homun.Run("scope_multi", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Scope("inv_a", func(ht *homun.T) {
			if x == 2 {
				ht.Fatalf("a failed")
			}
		})
		ht.Scope("inv_b", func(ht *homun.T) {
			if x == 7 {
				ht.Fatalf("b failed")
			}
		})
	}, homun.WithChecks(100), homun.WithSeed(11), homun.WithMaxFailures(2))
	if multiRes.Passed || len(multiRes.Failures) != 2 {
		t.Fatalf("expected 2 distinct scoped failures, got passed=%v len=%d", multiRes.Passed, len(multiRes.Failures))
	}
	sigs := map[string]bool{}
	for _, f := range multiRes.Failures {
		sigs[f.FailureSig] = true
	}
	if !sigs["id=inv_a"] || !sigs["id=inv_b"] {
		t.Fatalf("expected both id=inv_a and id=inv_b, got %v", sigs)
	}

	// 7. Assume(false) inside Scope still discards cleanly without failing.
	assumeRes := homun.Run("scope_assume", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Scope("guarded", func(ht *homun.T) {
			ht.Assume(x%2 == 0)
		})
		if x%2 != 0 {
			ht.Fatalf("expected even x, got %d", x)
		}
	}, homun.WithChecks(30), homun.WithSeed(4))
	if !assumeRes.Passed {
		t.Fatalf("expected Assume inside Scope to discard cleanly, got:\n%s", assumeRes.FailureReport)
	}

	// 8. Validation panics on empty name or nil fn.
	for _, tc := range []struct {
		name string
		fn   func(ht *homun.T)
	}{
		{"Scope_empty_name", func(ht *homun.T) { ht.Scope("", func(*homun.T) {}) }},
		{"Scope_nil_fn", func(ht *homun.T) { ht.Scope("ok", nil) }},
	} {
		panicked := false
		res := homun.Run(tc.name, func(ht *homun.T) {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			tc.fn(ht)
		}, homun.WithChecks(1), homun.WithSeed(1))
		if !res.Passed || !panicked {
			t.Fatalf("expected %s to panic synchronously", tc.name)
		}
	}
}

func TestChoose_UniformWeightedLoggingShrinkingAndReplay(t *testing.T) {
	// 1. Uniform Case hits all branches and returns branch names.
	counts := map[string]int{}
	passRes := homun.Run("choose_uniform", func(ht *homun.T) {
		picked := ht.Choose("op",
			homun.Case("read", func(ht *homun.T) { ht.Label("read") }),
			homun.Case("write", func(ht *homun.T) { ht.Label("write") }),
			homun.Case("", func(ht *homun.T) { ht.Label("unnamed") }),
		)
		counts[picked]++
	}, homun.WithChecks(120), homun.WithSeed(17))
	if !passRes.Passed {
		t.Fatalf("expected choose_uniform to pass, got:\n%s", passRes.FailureReport)
	}
	for _, want := range []string{"read", "write", "case_2"} {
		if counts[want] == 0 {
			t.Fatalf("expected branch %q to be chosen at least once, got %v", want, counts)
		}
	}

	// 2. Shrinking prefers branch 0 and logs human-readable branch name in drawn output.
	shrinkRes := homun.Run("choose_shrink_zero", func(ht *homun.T) {
		var chosen string
		chosen = ht.Choose("op",
			homun.Case("minimal_branch", func(ht *homun.T) {
				ht.Fatalf("failed in %s", "minimal_branch")
			}),
			homun.Case("medium_branch", func(ht *homun.T) {
				_ = ht.Draw("extra", gen.IntRange(0, 100))
				ht.Fatalf("failed in %s", "medium_branch")
			}),
			homun.Case("heavy_branch", func(ht *homun.T) {
				_ = ht.Draw("extra1", gen.IntRange(0, 100))
				_ = ht.Draw("extra2", gen.IntRange(0, 100))
				ht.Fatalf("failed in %s", "heavy_branch")
			}),
		)
		_ = chosen
	}, homun.WithChecks(20), homun.WithSeed(99), homun.WithShrinkAnyFailure())
	if shrinkRes.Passed {
		t.Fatalf("expected failure")
	}
	if !strings.Contains(shrinkRes.FailureReport, `op = "minimal_branch"`) {
		t.Fatalf("expected Choose to shrink to branch 0 with readable name in drawn log, got:\n%s", shrinkRes.FailureReport)
	}

	// 3. WeightedCase strongly favors higher-weight branch and treats Weight==0 as 1.
	wCounts := map[string]int{}
	wRes := homun.Run("choose_weighted", func(ht *homun.T) {
		picked := ht.Choose("route",
			homun.Branch{Name: "zero_weight_default", Weight: 0, Fn: func(ht *homun.T) {}},
			homun.WeightedCase("heavy", 99, func(ht *homun.T) {}),
		)
		wCounts[picked]++
	}, homun.WithChecks(200), homun.WithSeed(23))
	if !wRes.Passed {
		t.Fatalf("expected choose_weighted to pass, got:\n%s", wRes.FailureReport)
	}
	if wCounts["heavy"] < 170 {
		t.Fatalf("expected WeightedCase(99) to strongly dominate, got %v", wCounts)
	}

	// 4. Weighted Choose shrinks toward branch 0 and roundtrips strictly through homun.Replay.
	wShrink := homun.Run("choose_weighted_shrink", func(ht *homun.T) {
		ht.Choose("mode",
			homun.WeightedCase("fast", 1, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				if x >= 3 {
					ht.Fatalf("fast failed at %d", x)
				}
			}),
			homun.WeightedCase("slow", 99, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				if x >= 3 {
					ht.Fatalf("slow failed at %d", x)
				}
			}),
		)
	}, homun.WithChecks(50), homun.WithSeed(31), homun.WithShrinkAnyFailure())
	if wShrink.Passed {
		t.Fatalf("expected weighted failure")
	}
	if !strings.Contains(wShrink.FailureReport, `mode = "fast"`) || !strings.Contains(wShrink.FailureReport, "fast failed at 3") {
		t.Fatalf("expected weighted Choose to shrink to branch 0 (fast, x=3), got:\n%s", wShrink.FailureReport)
	}
	out, schemaOut, err := homun.ReplayRawForTest(t, wShrink.Replay, func(ht *homun.T) {
		ht.Choose("mode",
			homun.WeightedCase("fast", 1, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				if x >= 3 {
					ht.Fatalf("fast failed at %d", x)
				}
			}),
			homun.WeightedCase("slow", 99, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 20))
				if x >= 3 {
					ht.Fatalf("slow failed at %d", x)
				}
			}),
		)
	})
	if err != nil || out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
		t.Fatalf("expected strict Replay match for Choose, got out=%s schema=%s err=%v", out, schemaOut, err)
	}

	// 5. All-zero tape (via Fuzz with zero bytes) deterministically picks branch 0 for both uniform and weighted Choose.
	var zeroUniform, zeroWeighted string
	if out := homun.EvalFuzzBytesForTest(t, make([]byte, 32), func(ht *homun.T) {
		zeroUniform = ht.Choose("u",
			homun.Case("first", func(*homun.T) {}),
			homun.Case("second", func(*homun.T) {}),
		)
		zeroWeighted = ht.Choose("w",
			homun.WeightedCase("first_w", 1, func(*homun.T) {}),
			homun.WeightedCase("second_w", 99, func(*homun.T) {}),
		)
	}); out != tape.OutcomePass {
		t.Fatalf("expected all-zero tape Choose to pass, got %s", out)
	}
	if zeroUniform != "first" || zeroWeighted != "first_w" {
		t.Fatalf("expected all-zero tape Choose to select branch 0, got uniform=%q weighted=%q", zeroUniform, zeroWeighted)
	}

	// 6. Validation panics on empty branches, nil Fn, non-positive WeightedCase, or negative Branch Weight.
	for _, tc := range []struct {
		name string
		fn   func(ht *homun.T)
	}{
		{"Choose_empty", func(ht *homun.T) { ht.Choose("op") }},
		{"Choose_nil_fn", func(ht *homun.T) { ht.Choose("op", homun.Case("bad", nil)) }},
		{"WeightedCase_zero_weight", func(ht *homun.T) { _ = homun.WeightedCase("bad", 0, func(*homun.T) {}) }},
		{"WeightedCase_neg_weight", func(ht *homun.T) { _ = homun.WeightedCase("bad", -1, func(*homun.T) {}) }},
		{"Choose_neg_branch_weight", func(ht *homun.T) {
			ht.Choose("op", homun.Branch{Name: "bad", Weight: -1, Fn: func(*homun.T) {}})
		}},
	} {
		panicked := false
		res := homun.Run(tc.name, func(ht *homun.T) {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			tc.fn(ht)
		}, homun.WithChecks(1), homun.WithSeed(1))
		if !res.Passed || !panicked {
			t.Fatalf("expected %s to panic synchronously", tc.name)
		}
	}
}

func TestCoverOneOfAndCoverBool_OutsideAllAndCoverageGuided(t *testing.T) {
	// 1. CoverOneOf when got is sometimes outside all: all declared variants still record
	//    both true and false observations (zero vacuous warnings under WithStrictCoverage).
	outRes := homun.Run("cover_oneof_outside_all", func(ht *homun.T) {
		kind := ht.Draw("kind", gen.OneOf("a", "b", "other"))
		ht.CoverOneOf("kind", 15, kind, "a", "b")
	}, homun.WithChecks(120), homun.WithSeed(13), homun.WithStrictCoverage(), homun.WithStats())
	if !outRes.Passed {
		t.Fatalf("expected CoverOneOf with got outside all to pass, got:\n%s", outRes.FailureReport)
	}
	if len(outRes.VacuousWarnings) != 0 {
		t.Fatalf("expected zero vacuous warnings, got %v", outRes.VacuousWarnings)
	}
	if outRes.CoverCounts["kind:a"]+outRes.CoverCounts["kind:b"] >= outRes.Checks {
		t.Fatalf("expected some iterations with kind=='other' outside all, got counts=%v checks=%d", outRes.CoverCounts, outRes.Checks)
	}

	// 2. CoverOneOf + CoverBool paired with WithCoverageGuided + WithStrictCoverage.
	guidedRes := homun.Run("cover_guided_strict", func(ht *homun.T) {
		v := ht.Draw("v", gen.OneOf("red", "green", "blue"))
		flag := ht.Draw("flag", gen.Bool())
		ht.CoverOneOf("color", 15, v, "red", "green", "blue")
		ht.CoverBool("flag", 20, 20, flag)
	}, homun.WithChecks(150), homun.WithSeed(21), homun.WithCoverageGuided(), homun.WithStrictCoverage(), homun.WithStats())
	if !guidedRes.Passed {
		t.Fatalf("expected CoverOneOf+CoverBool with CoverageGuided+StrictCoverage to pass, got:\n%s", guidedRes.FailureReport)
	}
	if len(guidedRes.VacuousWarnings) != 0 {
		t.Fatalf("expected zero vacuous warnings under CoverageGuided, got %v", guidedRes.VacuousWarnings)
	}
}

func TestScope_PrecedenceSkipCleanupAndWorkers(t *testing.T) {
	// 1. Always / Unreachable explicit assertion IDs take precedence over enclosing Scope.
	alwaysRes := homun.Run("scope_vs_always", func(ht *homun.T) {
		ht.Scope("outer_scope", func(ht *homun.T) {
			ht.Always("my_inv", false, "broken")
		})
	}, homun.WithChecks(5), homun.WithSeed(1))
	if alwaysRes.Passed || alwaysRes.FailureSig != "id=always:my_inv" {
		t.Fatalf("expected Always ID to win over Scope, got passed=%v sig=%q", alwaysRes.Passed, alwaysRes.FailureSig)
	}

	unreachRes := homun.Run("scope_vs_unreachable", func(ht *homun.T) {
		ht.Scope("outer_scope", func(ht *homun.T) {
			ht.Unreachable("dead_path", "hit")
		})
	}, homun.WithChecks(5), homun.WithSeed(1))
	if unreachRes.Passed || unreachRes.FailureSig != "id=unreachable:dead_path" {
		t.Fatalf("expected Unreachable ID to win over Scope, got passed=%v sig=%q", unreachRes.Passed, unreachRes.FailureSig)
	}

	// 2. t.Skip inside Scope discards cleanly without failing or stamping scope ID.
	skipRes := homun.Run("scope_skip", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		ht.Scope("skip_scope", func(ht *homun.T) {
			if x%2 == 1 {
				ht.Skip("odd skipped")
			}
		})
		if x%2 != 0 {
			ht.Fatalf("expected even after skip, got %d", x)
		}
	}, homun.WithChecks(30), homun.WithSeed(7))
	if !skipRes.Passed || skipRes.Discards == 0 {
		t.Fatalf("expected Skip inside Scope to discard cleanly and pass: passed=%v discards=%d report=%s",
			skipRes.Passed, skipRes.Discards, skipRes.FailureReport)
	}

	// 3. t.Cleanup registered inside Scope panicking after Scope exits must NOT inherit popped Scope.
	cleanupRes := homun.Run("scope_cleanup_after_exit", func(ht *homun.T) {
		ht.Scope("transient_scope", func(ht *homun.T) {
			ht.Cleanup(func() {
				panic("cleanup boom after scope")
			})
		})
	}, homun.WithChecks(5), homun.WithSeed(1))
	if cleanupRes.Passed {
		t.Fatal("expected cleanup panic to fail")
	}
	if strings.Contains(cleanupRes.FailureSig, "transient_scope") {
		t.Fatalf("cleanup panic after exiting Scope unexpectedly inherited scope: sig=%q", cleanupRes.FailureSig)
	}
	if !strings.Contains(cleanupRes.FailureReport, "cleanup boom after scope") {
		t.Fatalf("expected cleanup panic message in report, got:\n%s", cleanupRes.FailureReport)
	}

	// 4. Scope under WithWorkers(4) is race-free and produces deterministic FailureSig.
	parRes := homun.Run("scope_workers4", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 50))
		ht.Scope("w_outer", func(ht *homun.T) {
			ht.Scope("w_inner", func(ht *homun.T) {
				if x >= 12 {
					ht.Fatalf("failed at %d", x)
				}
			})
		})
	}, homun.WithChecks(120), homun.WithSeed(19), homun.WithWorkers(4))
	if parRes.Passed || parRes.FailureSig != "id=w_outer:w_inner" {
		t.Fatalf("expected id=w_outer:w_inner under WithWorkers(4), got passed=%v sig=%q", parRes.Passed, parRes.FailureSig)
	}
	if !strings.Contains(parRes.FailureReport, "failed at 12") {
		t.Fatalf("expected shrunk failure at 12, got:\n%s", parRes.FailureReport)
	}
}

func TestWithFailureID_NestedAndErrorsJoin(t *testing.T) {
	base := errors.New("root cause")
	inner := homun.WithFailureID("inner_id", base)
	outer := homun.WithFailureID("outer_id", inner)

	if id, ok := homun.FailureIDOf(outer); !ok || id != "outer_id" {
		t.Fatalf("nested WithFailureID: FailureIDOf = (%q, %v), want (\"outer_id\", true)", id, ok)
	}
	if !errors.Is(outer, base) {
		t.Fatal("nested WithFailureID must preserve errors.Is chain to base")
	}

	joined := errors.Join(errors.New("other"), homun.WithFailureID("joined_id", base))
	if id, ok := homun.FailureIDOf(joined); !ok || id != "joined_id" {
		t.Fatalf("errors.Join WithFailureID: FailureIDOf = (%q, %v), want (\"joined_id\", true)", id, ok)
	}
	if !errors.Is(joined, base) {
		t.Fatal("errors.Join must preserve errors.Is chain to base")
	}
}

func TestRandReader_TwiceInIterReadNilAndChunkedParity(t *testing.T) {
	// 1. Calling RandReader twice in one iteration produces two independent streams
	//    and replays strictly with byte-for-byte parity.
	var capturedA, capturedB []byte
	failRes := homun.Run("rand_reader_twice", func(ht *homun.T) {
		r1 := ht.RandReader()
		r2 := ht.RandReader()

		// Read(nil) must return (0, nil) without advancing the stream.
		if n, err := r1.Read(nil); n != 0 || err != nil {
			ht.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}

		a := make([]byte, 64)
		b := make([]byte, 64)
		if _, err := io.ReadFull(r1, a); err != nil {
			ht.Fatalf("r1 ReadFull: %v", err)
		}
		if _, err := io.ReadFull(r2, b); err != nil {
			ht.Fatalf("r2 ReadFull: %v", err)
		}
		if a[0] != b[0] {
			capturedA = a
			capturedB = b
			ht.Fatalf("capture two distinct streams")
		}
	}, homun.WithChecks(40), homun.WithSeed(77))
	if failRes.Passed || failRes.Replay == "" {
		t.Fatalf("expected failure with replay token")
	}
	if bytes.Equal(capturedA, capturedB) {
		t.Fatal("two RandReader calls unexpectedly produced identical streams")
	}

	// Strict replay reading r1 in one full Read and r2 in odd-sized chunks (1, 3, 7, 13, 40)
	// must match capturedA and capturedB byte-for-byte.
	var replayFull, replayChunked []byte
	homun.Replay(t, failRes.Replay, func(ht *homun.T) {
		r1 := ht.RandReader()
		r2 := ht.RandReader()

		// Read(nil) before and between chunks must not perturb stream output.
		if n, err := r2.Read(nil); n != 0 || err != nil {
			ht.Fatalf("r2 Read(nil) = (%d, %v)", n, err)
		}

		replayFull = make([]byte, 64)
		if _, err := io.ReadFull(r1, replayFull); err != nil {
			ht.Fatalf("replay r1 ReadFull: %v", err)
		}

		for _, sz := range []int{1, 3, 7, 13, 40} {
			if n, err := r2.Read(nil); n != 0 || err != nil {
				ht.Fatalf("r2 mid Read(nil) = (%d, %v)", n, err)
			}
			chunk := make([]byte, sz)
			if _, err := io.ReadFull(r2, chunk); err != nil {
				ht.Fatalf("replay r2 chunk(%d): %v", sz, err)
			}
			replayChunked = append(replayChunked, chunk...)
		}
	}, homun.WithPropID("rand_reader_twice"))

	if !bytes.Equal(replayFull, capturedA) {
		t.Fatalf("r1 strict replay mismatch:\ngot:  %x\nwant: %x", replayFull, capturedA)
	}
	if !bytes.Equal(replayChunked, capturedB) {
		t.Fatalf("r2 chunked vs full Read parity mismatch:\ngot:  %x\nwant: %x", replayChunked, capturedB)
	}
}

func TestChoose_SingleBranchNestedInScopeAndWorkers(t *testing.T) {
	// 1. Single-branch Choose (Max==0) runs cleanly and exhausts in 1 case.
	var ranSingle int
	exRes := homun.RunExhaust("choose_single_branch", func(ht *homun.T) {
		got := ht.Choose("only", homun.Case("sole", func(ht *homun.T) {
			ranSingle++
		}))
		if got != "sole" {
			ht.Fatalf("got %q, want sole", got)
		}
	})
	if !exRes.Passed || !exRes.Exhausted || exRes.Cases != 1 || ranSingle != 1 {
		t.Fatalf("single-branch Choose exhaust failed: %+v ran=%d", exRes, ranSingle)
	}

	// 2. Nested Choose inside Scope shrinks to (outer0, inner0) and stamps enclosing Scope FailureID.
	nestedRes := homun.Run("choose_nested_scope", func(ht *homun.T) {
		ht.Scope("choose_scope", func(ht *homun.T) {
			ht.Choose("outer",
				homun.Case("o0", func(ht *homun.T) {
					ht.Choose("inner",
						homun.Case("i0", func(ht *homun.T) { ht.Fatalf("boom o0:i0") }),
						homun.Case("i1", func(ht *homun.T) { ht.Fatalf("boom o0:i1") }),
					)
				}),
				homun.Case("o1", func(ht *homun.T) {
					ht.Choose("inner",
						homun.Case("i0", func(ht *homun.T) { ht.Fatalf("boom o1:i0") }),
						homun.Case("i1", func(ht *homun.T) { ht.Fatalf("boom o1:i1") }),
					)
				}),
			)
		})
	}, homun.WithChecks(30), homun.WithSeed(55))
	if nestedRes.Passed {
		t.Fatal("expected nested Choose failure")
	}
	if nestedRes.FailureSig != "id=choose_scope" {
		t.Fatalf("expected FailureSig id=choose_scope, got %q", nestedRes.FailureSig)
	}
	if !strings.Contains(nestedRes.FailureReport, `outer = "o0"`) ||
		!strings.Contains(nestedRes.FailureReport, `inner = "i0"`) ||
		!strings.Contains(nestedRes.FailureReport, "boom o0:i0") {
		t.Fatalf("expected nested Choose to shrink to (o0, i0), got:\n%s", nestedRes.FailureReport)
	}

	// 3. Choose under WithWorkers(4) is race-free and covers all branches.
	parRes := homun.Run("choose_workers4", func(ht *homun.T) {
		picked := ht.Choose("branch",
			homun.Case("alpha", func(ht *homun.T) {}),
			homun.Case("beta", func(ht *homun.T) {}),
			homun.Case("gamma", func(ht *homun.T) {}),
		)
		ht.CoverOneOf("branch", 15, picked, "alpha", "beta", "gamma")
	}, homun.WithChecks(120), homun.WithSeed(41), homun.WithWorkers(4), homun.WithStrictCoverage())
	if !parRes.Passed {
		t.Fatalf("expected Choose under WithWorkers(4) to pass, got:\n%s", parRes.FailureReport)
	}
}
