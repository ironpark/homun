package homun

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

func TestSaveCorpusEntryRejectsSymlinkEscape(t *testing.T) {
	// Regression (Astra M4): saveCorpusEntry must confine writes inside os.Root(baseDir)
	// and refuse to write into a symlinked property subdirectory.
	baseDir := t.TempDir()
	outsideDir := t.TempDir()

	const propID = "TestSymlinkEscapeProp"
	_, propSubdir := resolveCorpusBaseAndSubdir(config{corpusDir: baseDir}, propID)
	linkPath := filepath.Join(baseDir, propSubdir)
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Skipf("symlink unsupported in this environment: %v", err)
	}

	// Ensure CI is unset for this test so saveCorpusEntry executes its write path.
	t.Setenv("CI", "")
	cfg := config{
		corpusDir:  baseDir,
		saveCorpus: true,
	}
	saved, err := saveCorpusEntry(cfg, propID, "v1:deadbeef:1:0123456789abcdef:00")
	if err == nil {
		t.Fatalf("expected saveCorpusEntry to reject symlinked property dir, but succeeded writing %s", saved)
	}
	entries, rErr := os.ReadDir(outsideDir)
	if rErr != nil {
		t.Fatalf("readdir outsideDir: %v", rErr)
	}
	if len(entries) != 0 {
		t.Fatalf("saveCorpusEntry escaped via symlink and created %d file(s) in outsideDir", len(entries))
	}
}

func TestCleanupGoexitDrainsEarlierCleanups(t *testing.T) {
	// Regression (Astra S1): if a later-registered cleanup calls runtime.Goexit(),
	// earlier-registered cleanups must still execute in LIFO order.
	var firstRan atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run("cleanup_goexit_drain", func(ht *T) {
			ht.Cleanup(func() {
				firstRan.Store(true)
			})
			ht.Cleanup(func() {
				runtime.Goexit()
			})
		}, WithChecks(1), WithSeed(1))
	}()
	<-done
	if !firstRan.Load() {
		t.Fatal("earlier registered Cleanup did not run when a later Cleanup called runtime.Goexit()")
	}
}

func TestStrictCorpusFailsOnEmptyReplayFile(t *testing.T) {
	// Regression (Astra M7): HOMUN_CORPUS_STRICT=1 must fail on unverifiable/empty .replay
	// files in the executed property's corpus directory (previously logged only as a warning).
	if os.Getenv("HOMUN_STRICT_EMPTY_SUBPROC") == "1" {
		corpusDir := os.Getenv("HOMUN_STRICT_EMPTY_DIR")
		Check(t, func(ht *T) {
			_ = ht.src.DrawUint64(10)
		}, WithCorpusDir(corpusDir), WithPropID("StrictEmptyProp"), WithChecks(5), WithSeed(1), WithNoCache())
		return
	}

	corpusDir := t.TempDir()
	_, propSubdir := resolveCorpusBaseAndSubdir(config{corpusDir: corpusDir}, "StrictEmptyProp")
	propDir := filepath.Join(corpusDir, propSubdir)
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatalf("mkdir propDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "empty.replay"), []byte("   \n"), 0o644); err != nil {
		t.Fatalf("write empty.replay: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestStrictCorpusFailsOnEmptyReplayFile$", "-test.v")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOMUN_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOMUN_STRICT_EMPTY_SUBPROC=1",
		"HOMUN_STRICT_EMPTY_DIR="+corpusDir,
		"HOMUN_CORPUS_STRICT=1",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected HOMUN_CORPUS_STRICT=1 to fail on empty.replay, but passed:\n%s", string(out))
	}
	if !strings.Contains(string(out), "empty corpus file") {
		t.Fatalf("expected empty corpus file diagnostic in strict failure, got:\n%s", string(out))
	}
}

func TestIndependentReviewRegressions(t *testing.T) {
	t.Run("repeat_minLen_respected_on_short_replay", func(t *testing.T) {
		// Regression (Astra + Opus M1): AtReplayBoundary() must NOT trigger while i < minLen,
		// so replaying a short/old tape against Repeat(minLen=3, maxLen=5) triggers Overrun
		// instead of returning a 0-length slice that violates minLen and causes false panics.
		shortFail := Run("repeat_min_prop", func(ht *T) {
			_ = ht.src.DrawUint64(10)
			ht.Fatalf("old bug before Repeat")
		}, WithPropID("repeat_min_prop"), WithChecks(5), WithSeed(1))
		if shortFail.Passed {
			t.Fatal("expected initial failure")
		}
		rd, err := tape.DecodeReplay(shortFail.Replay, tape.DefaultMaxDraws)
		if err != nil {
			t.Fatalf("decode replay: %v", err)
		}
		src := tape.NewReplaySource(rd.Values, tape.Limits{})
		var gotLen int
		out := runSingle(nil, "repeat_min_prop", src, func(ht *T) {
			_ = ht.src.DrawUint64(10)
			ht.src.Repeat(3, 5, func(_ int) bool {
				_ = ht.src.DrawUint64(9)
				gotLen++
				return true
			})
			if gotLen < 3 {
				ht.Fatalf("minLen contract violated: gotLen=%d", gotLen)
			}
		}, nil)
		if out.outcome != tape.OutcomeOverrun {
			t.Fatalf("expected OutcomeOverrun on short tape for Repeat(3,5), got %s (gotLen=%d)", out.outcome, gotLen)
		}
	})

	t.Run("error_before_overrun_preserves_failure", func(t *testing.T) {
		// Regression (Astra M3): t.Error("regression") followed by a Draw hitting tape EOF
		// must preserve OutcomeFail rather than turning into OutcomeOverrun.
		shortFail := Run("err_overrun_prop", func(ht *T) {
			if ht.src.DrawUint64(1) == 0 {
				ht.Error("regression")
			}
		}, WithPropID("err_overrun_prop"), WithChecks(20), WithSeed(1))
		if shortFail.Passed {
			t.Fatal("expected initial failure")
		}
		rd, err := tape.DecodeReplay(shortFail.Replay, tape.DefaultMaxDraws)
		if err != nil {
			t.Fatalf("decode replay: %v", err)
		}
		src := tape.NewReplaySource(rd.Values, tape.Limits{})
		out := runSingle(nil, "err_overrun_prop", src, func(ht *T) {
			if ht.src.DrawUint64(1) == 0 {
				ht.Error("regression")
			}
			_ = ht.src.DrawUint64(1) // new field -> hits EOF after Error!
		}, nil)
		if out.outcome != tape.OutcomeFail {
			t.Fatalf("expected OutcomeFail preserved over subsequent Overrun, got %s", out.outcome)
		}
	})

	t.Run("formatDrawnValue_cyclic_pointer_safe", func(t *testing.T) {
		// Regression (Subagent S4): cyclic pointer must not stack-overflow formatDrawnValue.
		type cycPtr *cycPtr
		var p cycPtr
		p = &p
		got := formatDrawnValue(p)
		if !strings.Contains(got, "<cycle>") {
			t.Fatalf("expected cycle-broken cyclic pointer format, got %q", got)
		}
	})

	t.Run("homun_replay_ignores_unrelated_max_draws", func(t *testing.T) {
		// Regression (Subagent S2): HOMUN_REPLAY token with 20 choices for PropA must not
		// fail unrelated PropB that specifies WithMaxDraws(5).
		bigChoices := make([]tape.Choice, 20)
		for i := range bigChoices {
			bigChoices[i] = tape.Choice{Value: 1, Max: 10}
		}
		tok := tape.EncodeReplay("PropA_Target", bigChoices, nil)
		t.Setenv("HOMUN_REPLAY", tok)
		Check(t, func(ht *T) {
			_ = ht.src.DrawUint64(5)
		}, WithPropID("PropB_Unrelated"), WithMaxDraws(5), WithChecks(5), WithSeed(1), WithNoCache())
	})

	t.Run("cancel_span_non_top_does_not_panic", func(t *testing.T) {
		src := tape.NewReplaySource([]uint64{1, 2}, tape.Limits{})
		id1 := src.BeginSpan(tape.SpanElement, "outer")
		_ = src.Draw(10)
		id2 := src.BeginSpan(tape.SpanElement, "inner")
		_ = src.Draw(10)
		// End id2 first so id1 is on top, then cancel id2 (not on top, equals len(spans)-1).
		src.EndSpan(id2)
		src.CancelSpan(id2)
		// Now open another span so id1 is NOT on top and cancel id1.
		_ = src.BeginSpan(tape.SpanElement, "nested")
		src.CancelSpan(id1)
		src.CloseOpenSpans()
	})

	t.Run("decode_replay_rejects_oversized_hex_before_alloc", func(t *testing.T) {
		oversizedHex := strings.Repeat("ff", 100)
		tok := fmt.Sprintf("v1:12345678:1:0000000000000000:%s", oversizedHex)
		if _, err := tape.DecodeReplay(tok, 100); err == nil {
			t.Fatal("expected oversized hex payload to fail DecodeReplay")
		}
	})
}

func TestSubtestSharedWithPropIDRefusesPrematurePrune(t *testing.T) {
	// Regression (Astra M4): sequential subtests sharing WithPropID("same") must not let
	// subtest 1's t.Cleanup delete a corpus file before subtest 2 executes.
	if os.Getenv("HOMUN_SUBTEST_PRUNE_SUBPROC") == "1" {
		corpusDir := os.Getenv("HOMUN_SUBTEST_PRUNE_DIR")
		t.Run("sub1_different_schema", func(t *testing.T) {
			Check(t, func(ht *T) {
				_ = ht.src.DrawUint64(10)
				_ = ht.src.DrawUint64(10)
			}, WithPropID("shared_subtest_id"), WithCorpusDir(corpusDir), WithChecks(2), WithSeed(1), WithNoCache())
		})
		t.Run("sub2_matching_schema", func(t *testing.T) {
			Check(t, func(ht *T) {
				_ = ht.src.DrawUint64(10)
			}, WithPropID("shared_subtest_id"), WithCorpusDir(corpusDir), WithChecks(2), WithSeed(1), WithNoCache())
		})
		return
	}

	corpusDir := t.TempDir()
	_, propSubdir := resolveCorpusBaseAndSubdir(config{corpusDir: corpusDir}, "shared_subtest_id")
	propDir := filepath.Join(corpusDir, propSubdir)
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatalf("mkdir propDir: %v", err)
	}
	tok := tape.EncodeReplay("shared_subtest_id", []tape.Choice{{Value: 3, Max: 10}}, nil)
	entryPath := filepath.Join(propDir, "keep.replay")
	if err := os.WriteFile(entryPath, []byte(tok+"\n"), 0o644); err != nil {
		t.Fatalf("write keep.replay: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSubtestSharedWithPropIDRefusesPrematurePrune$", "-test.v")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOMUN_") && !strings.HasPrefix(kv, "CI=") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOMUN_SUBTEST_PRUNE_SUBPROC=1",
		"HOMUN_SUBTEST_PRUNE_DIR="+corpusDir,
		"HOMUN_CORPUS_PRUNE=1",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subtest prune subprocess failed: %v\n%s", err, string(out))
	}
	if _, statErr := os.Stat(entryPath); statErr != nil {
		t.Fatalf("subtest 1 prematurely pruned shared WithPropID corpus file %s! Output:\n%s", entryPath, string(out))
	}
}
