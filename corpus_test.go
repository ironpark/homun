package homun_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func sanitizedSubprocessEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CI=") || strings.HasPrefix(kv, "HOMUN_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// TestLocalFailureCacheLifecycle verifies the out-of-tree UserCacheDir failure cache workflow:
//  1. Failing Check writes a minimal counterexample to cacheDir (source tree stays read-only).
//  2. Re-running Check immediately replays the cached failure and prints cache path + HOMUN_NO_CACHE=1.
//  3. After the bug is fixed, Check clears the cache entry and passes.
//  4. A stale schema entry is skipped gracefully with a log note.
//  5. Setting CI=true disables cache writes completely.
func TestLocalFailureCacheLifecycle(t *testing.T) {
	if mode := os.Getenv("HOMUN_CACHE_SUBPROC"); mode != "" {
		cacheDir := os.Getenv("HOMUN_CACHE_DIR")
		switch mode {
		case "fail_first", "fail_cached":
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 25 {
					ht.Fatalf("bug at %d", x)
				}
			}, homun.WithChecks(200), homun.WithSeed(42), homun.WithCacheDir(cacheDir))
		case "fixed":
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 100))
			}, homun.WithChecks(20), homun.WithSeed(42), homun.WithCacheDir(cacheDir))
		case "stale_schema":
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 200))
			}, homun.WithChecks(20), homun.WithSeed(42), homun.WithCacheDir(cacheDir))
		}
		return
	}

	runCase := func(mode, cacheDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLocalFailureCacheLifecycle$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_CACHE_SUBPROC=" + mode,
			"HOMUN_CACHE_DIR=" + cacheDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	countCacheFiles := func(dir string) int {
		n := 0
		_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".replay") {
				n++
			}
			return nil
		})
		return n
	}

	// Step 1: Failing run writes 1 cache file.
	cacheDir := t.TempDir()
	out1, err1 := runCase("fail_first", cacheDir)
	if err1 == nil {
		t.Fatalf("expected fail_first to fail")
	}
	if !strings.Contains(out1, "x = 25") {
		t.Fatalf("expected shrunk x=25, got:\n%s", out1)
	}
	if got := countCacheFiles(cacheDir); got != 1 {
		t.Fatalf("expected 1 cached replay file, got %d", got)
	}

	// Step 2: Re-running hits cached failure immediately and prints cache path + HOMUN_NO_CACHE=1.
	out2, err2 := runCase("fail_cached", cacheDir)
	if err2 == nil {
		t.Fatalf("expected fail_cached to fail")
	}
	if !strings.Contains(out2, "cached failure still reproduces") ||
		!strings.Contains(out2, cacheDir) ||
		!strings.Contains(out2, "HOMUN_NO_CACHE=1") {
		t.Fatalf("expected cached failure diagnostics with path & HOMUN_NO_CACHE=1, got:\n%s", out2)
	}

	// Step 3: Fixing the bug passes and removes the cache entry.
	out3, err3 := runCase("fixed", cacheDir)
	if err3 != nil {
		t.Fatalf("expected fixed run to pass, err=%v:\n%s", err3, out3)
	}
	if got := countCacheFiles(cacheDir); got != 0 {
		t.Fatalf("expected cache file to be removed after fix, got %d", got)
	}

	// Step 4: Re-populate cache, then run with changed schema -> skipped gracefully.
	_, _ = runCase("fail_first", cacheDir)
	out4, err4 := runCase("stale_schema", cacheDir)
	if err4 != nil {
		t.Fatalf("expected stale_schema run to pass gracefully, err=%v:\n%s", err4, out4)
	}
	if !strings.Contains(out4, "skipping stale cached failure") {
		t.Fatalf("expected stale cache log note, got:\n%s", out4)
	}

	// Step 5: CI=true must never write to cacheDir.
	ciCacheDir := t.TempDir()
	_, err5 := runCase("fail_first", ciCacheDir, "CI=true")
	if err5 == nil {
		t.Fatalf("expected fail_first in CI to fail")
	}
	if got := countCacheFiles(ciCacheDir); got != 0 {
		t.Fatalf("expected 0 cache files written when CI=true, got %d", got)
	}
}

// TestMultipleChecksInOneTestCacheAndReplay is a regression test for Fable M1:
// when a single test function calls homun.Check twice and the second Check fails,
// BOTH the local cache and the emitted HOMUN_REPLAY command must target ONLY the second Check.
func TestMultipleChecksInOneTestCacheAndReplay(t *testing.T) {
	if os.Getenv("HOMUN_MULTI_SUBPROC") != "" {
		cacheDir := os.Getenv("HOMUN_CACHE_DIR")
		// Check #1 (passes, draws bool [Max=1]).
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("flag", gen.Bool())
		}, homun.WithChecks(10), homun.WithSeed(1), homun.WithCacheDir(cacheDir))

		// Check #2 (fails when x >= 10, draws IntRange(0, 100)).
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			if x >= 10 {
				ht.Fatalf("second check failed at %d", x)
			}
		}, homun.WithChecks(200), homun.WithSeed(2), homun.WithCacheDir(cacheDir))
		return
	}

	cacheDir := t.TempDir()
	runSub := func(extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMultipleChecksInOneTestCacheAndReplay$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_MULTI_SUBPROC=1",
			"HOMUN_CACHE_DIR=" + cacheDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Run 1: Check #1 passes, Check #2 fails and shrinks to x=10.
	out1, err1 := runSub()
	if err1 == nil {
		t.Fatalf("expected Run 1 to fail on Check #2")
	}
	if !strings.Contains(out1, "second check failed at 10") {
		t.Fatalf("expected Check #2 shrunk to 10, got:\n%s", out1)
	}

	// Extract emitted HOMUN_REPLAY token.
	re := regexp.MustCompile(`HOMUN_REPLAY=(v1:[0-9a-f]+:\d+:[0-9a-f]+:[0-9a-f]*)`)
	m := re.FindStringSubmatch(out1)
	if len(m) != 2 {
		t.Fatalf("failed to find HOMUN_REPLAY in output:\n%s", out1)
	}
	replayToken := m[1]

	// Run 2: Replay with HOMUN_REPLAY must NOT intercept Check #1 (no overrun!) and MUST reproduce Check #2.
	out2, err2 := runSub("HOMUN_REPLAY=" + replayToken)
	if err2 == nil {
		t.Fatalf("expected Run 2 with HOMUN_REPLAY to fail on Check #2")
	}
	if strings.Contains(out2, "replay overrun") || !strings.Contains(out2, "second check failed at 10") {
		t.Fatalf("HOMUN_REPLAY failed to target Check #2 cleanly:\n%s", out2)
	}

	// Run 3: Re-run without HOMUN_REPLAY must hit Check #2's cache (NOT evicted as stale by Check #1!).
	out3, err3 := runSub()
	if err3 == nil {
		t.Fatalf("expected Run 3 to hit cached failure on Check #2")
	}
	if strings.Contains(out3, "skipping stale") || !strings.Contains(out3, "cached failure still reproduces") {
		t.Fatalf("expected Check #2 cached replay without stale eviction by Check #1:\n%s", out3)
	}
}

// TestPermanentCorpusSaveAndReplay verifies HOMUN_SAVE_CORPUS=1 opt-in behavior:
//   - Default run NEVER writes to corpusDir.
//   - HOMUN_SAVE_CORPUS=1 writes a .replay file under corpusDir.
//   - Subsequent runs replay the committed corpus entry BEFORE random exploration
//     (and never delete committed files even after the bug is fixed).
//   - CI=true disables writing even if HOMUN_SAVE_CORPUS=1 is set.
func TestPermanentCorpusSaveAndReplay(t *testing.T) {
	if mode := os.Getenv("HOMUN_CORPUS_SUBPROC"); mode != "" {
		corpusDir := os.Getenv("HOMUN_CORPUS_DIR")
		switch mode {
		case "fail":
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 30 {
					ht.Fatalf("corpus bug at %d", x)
				}
			}, homun.WithChecks(200), homun.WithSeed(9), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "fixed":
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 100))
			}, homun.WithChecks(10), homun.WithSeed(9), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "widened_still_fails":
			// Regression for Fable M2: widened range (0..2000) changes SchemaHash, yet x==30
			// still reproduces a genuine failure and MUST NOT be skipped as stale!
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 2000))
				if x == 30 {
					ht.Fatalf("widened corpus bug at %d", x)
				}
			}, homun.WithChecks(10), homun.WithSeed(9), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "fail_with_cache":
			// Regression for Astra #8: local cache enabled + corpusDir enabled.
			cacheDir := os.Getenv("HOMUN_CACHE_DIR")
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 30 {
					ht.Fatalf("cached corpus bug at %d", x)
				}
			}, homun.WithChecks(200), homun.WithSeed(9), homun.WithCacheDir(cacheDir), homun.WithCorpusDir(corpusDir))
		}
		return
	}

	runSub := func(mode, corpusDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPermanentCorpusSaveAndReplay$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_CORPUS_SUBPROC=" + mode,
			"HOMUN_CORPUS_DIR=" + corpusDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	countReplayFiles := func(dir string) int {
		n := 0
		_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".replay") {
				n++
			}
			return nil
		})
		return n
	}

	corpusDir := t.TempDir()

	// 1. Default run (no HOMUN_SAVE_CORPUS) leaves corpusDir empty.
	_, err1 := runSub("fail", corpusDir)
	if err1 == nil {
		t.Fatalf("expected failure")
	}
	if got := countReplayFiles(corpusDir); got != 0 {
		t.Fatalf("default run wrote %d corpus files (source tree must stay read-only)", got)
	}

	// 2. HOMUN_SAVE_CORPUS=1 in CI=true still leaves corpusDir empty.
	_, errCI := runSub("fail", corpusDir, "HOMUN_SAVE_CORPUS=1", "CI=true")
	if errCI == nil {
		t.Fatalf("expected failure in CI")
	}
	if got := countReplayFiles(corpusDir); got != 0 {
		t.Fatalf("CI=true wrote %d corpus files", got)
	}

	// 3. HOMUN_SAVE_CORPUS=1 locally saves 1 file under corpusDir.
	out3, err3 := runSub("fail", corpusDir, "HOMUN_SAVE_CORPUS=1")
	if err3 == nil {
		t.Fatalf("expected failure")
	}
	if got := countReplayFiles(corpusDir); got != 1 {
		t.Fatalf("expected 1 saved corpus file, got %d:\n%s", got, out3)
	}

	// 4. Re-running hits the permanent regression corpus entry immediately!
	out4, err4 := runSub("fail", corpusDir)
	if err4 == nil || !strings.Contains(out4, "regression corpus entry failed") {
		t.Fatalf("expected regression corpus failure, err=%v out:\n%s", err4, out4)
	}

	// 5. Fixing the bug passes AND preserves the committed corpus file (never deletes it).
	out5, err5 := runSub("fixed", corpusDir)
	if err5 != nil {
		t.Fatalf("expected fixed run to pass, err=%v:\n%s", err5, out5)
	}
	if got := countReplayFiles(corpusDir); got != 1 {
		t.Fatalf("committed corpus file was unexpectedly deleted (got %d)", got)
	}

	// 6. Regression for Fable M2: widening generator range (schema mismatch) when the corpus
	//    still reproduces a real bug at x==30 MUST FAIL (never silently skipped as stale!).
	out6, err6 := runSub("widened_still_fails", corpusDir)
	if err6 == nil || !strings.Contains(out6, "regression corpus entry failed") {
		t.Fatalf("expected widened_still_fails to fail on corpus entry, err=%v out:\n%s", err6, out6)
	}

	// 7. Regression for Astra #8: HOMUN_SAVE_CORPUS=no must NOT write; and re-running a
	//    previously local-cached failure with HOMUN_SAVE_CORPUS=1 MUST save to corpusDir!
	cacheDir2 := t.TempDir()
	corpusDir2 := t.TempDir()
	_, _ = runSub("fail_with_cache", corpusDir2, "HOMUN_CACHE_DIR="+cacheDir2, "HOMUN_SAVE_CORPUS=no")
	if got := countReplayFiles(corpusDir2); got != 0 {
		t.Fatalf("HOMUN_SAVE_CORPUS=no unexpectedly wrote %d corpus files", got)
	}
	out7, err7 := runSub("fail_with_cache", corpusDir2, "HOMUN_CACHE_DIR="+cacheDir2, "HOMUN_SAVE_CORPUS=1")
	if err7 == nil || !strings.Contains(out7, "cached failure still reproduces") {
		t.Fatalf("expected cache hit failure, err=%v out:\n%s", err7, out7)
	}
	if got := countReplayFiles(corpusDir2); got != 1 {
		t.Fatalf("HOMUN_SAVE_CORPUS=1 on cache hit failed to save corpus file (got %d):\n%s", got, out7)
	}
}

func TestRuntimeStaleCorpusPruneAndWithPropID(t *testing.T) {
	if mode := os.Getenv("HOMUN_PRUNE_SUBPROC"); mode != "" {
		corpusDir := os.Getenv("HOMUN_CORPUS_DIR")
		switch mode {
		case "save_initial":
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 20 {
					ht.Fatalf("fail at %d", x)
				}
			}, homun.WithPropID("stable_prop"), homun.WithChecks(200), homun.WithSeed(3), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "fixed_same_schema":
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 100))
			}, homun.WithPropID("stable_prop"), homun.WithChecks(10), homun.WithSeed(1), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "fixed_changed_schema":
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 500)) // widened max -> Pass + !schemaOK (stale!)
			}, homun.WithPropID("stable_prop"), homun.WithChecks(10), homun.WithSeed(1), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "discard_entry":
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x == 20 {
					ht.Assume(false) // discard saved entry -> MUST NOT BE PRUNED!
				}
			}, homun.WithPropID("stable_prop"), homun.WithChecks(10), homun.WithSeed(1), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "ordinal_save":
			homun.Check(t, func(ht *homun.T) {
				x := ht.Draw("x", gen.IntRange(0, 100))
				if x >= 20 {
					ht.Fatalf("ordinal fail at %d", x)
				}
			}, homun.WithChecks(200), homun.WithSeed(3), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		case "ordinal_shift_prune":
			// A new Check was inserted before the original Check without WithPropID;
			// its schema differs (overrun on the old file), yet t has 2 ordinal Checks so
			// deferred cleanup MUST refuse to auto-prune the old file!
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("a", gen.Bool())
				_ = ht.Draw("b", gen.Bool())
			}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
			homun.Check(t, func(ht *homun.T) {
				_ = ht.Draw("x", gen.IntRange(0, 100))
			}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache(), homun.WithCorpusDir(corpusDir))
		}
		return
	}

	runSub := func(mode, corpusDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRuntimeStaleCorpusPruneAndWithPropID$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_PRUNE_SUBPROC=" + mode,
			"HOMUN_CORPUS_DIR=" + corpusDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	listReplays := func(dir string) []string {
		var files []string
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".replay") {
				files = append(files, p)
			}
			return nil
		})
		return files
	}

	corpusDir := t.TempDir()

	// 1. Save a real failure using explicit WithPropID("stable_prop").
	if _, err := runSub("save_initial", corpusDir, "HOMUN_SAVE_CORPUS=1"); err == nil {
		t.Fatalf("expected initial failure")
	}
	saved := listReplays(corpusDir)
	if len(saved) != 1 {
		t.Fatalf("expected 1 saved corpus file, got %d", len(saved))
	}
	propSubdir := filepath.Dir(saved[0])

	// Plant a future v2 file & a wrong-propHash file in the same subdir -> MUST NEVER BE PRUNED!
	v2File := filepath.Join(propSubdir, "future_v2.replay")
	otherPropFile := filepath.Join(propSubdir, "other_prop.replay")
	_ = os.WriteFile(v2File, []byte("v2:00000000:1:0000000000000000:00\n"), 0o644)
	_ = os.WriteFile(otherPropFile, []byte("v1:deadbeef:1:0000000000000000:00\n"), 0o644)

	// 2. Valid passing regression guard is NEVER pruned even with HOMUN_CORPUS_PRUNE=1.
	if out, err := runSub("fixed_same_schema", corpusDir, "HOMUN_CORPUS_PRUNE=1"); err != nil {
		t.Fatalf("fixed_same_schema failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(saved[0]); err != nil {
		t.Fatalf("valid passing regression corpus file must be preserved: %v", err)
	}

	// 3. Discarded corpus entry is NEVER pruned even with HOMUN_CORPUS_PRUNE=1 (Q5).
	if out, err := runSub("discard_entry", corpusDir, "HOMUN_CORPUS_PRUNE=1"); err != nil {
		t.Fatalf("discard_entry failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(saved[0]); err != nil {
		t.Fatalf("discarded corpus file must be preserved: %v", err)
	}

	// 4. Dry-run previews stale file into HOMUN_CORPUS_PRUNE_REPORT without deleting it.
	repFile := filepath.Join(t.TempDir(), "prune.log")
	if out, err := runSub("fixed_changed_schema", corpusDir, "HOMUN_CORPUS_PRUNE=dry-run", "HOMUN_CORPUS_PRUNE_REPORT="+repFile); err != nil {
		t.Fatalf("dry-run failed: %v\n%s", err, out)
	}
	repBytes, _ := os.ReadFile(repFile)
	if !strings.Contains(string(repBytes), "[dry-run] prune stale") {
		t.Fatalf("expected dry-run report line, got %q", string(repBytes))
	}
	if _, err := os.Stat(saved[0]); err != nil {
		t.Fatalf("dry-run deleted stale file: %v", err)
	}

	// 5. CI=true ignores HOMUN_CORPUS_PRUNE=1 (source tree stays read-only in CI).
	if out, err := runSub("fixed_changed_schema", corpusDir, "HOMUN_CORPUS_PRUNE=1", "CI=true"); err != nil {
		t.Fatalf("CI prune check failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(saved[0]); err != nil {
		t.Fatalf("CI=true deleted stale file: %v", err)
	}

	// 6. HOMUN_CORPUS_PRUNE=1 locally removes ONLY the confirmed stale file; preserves v2 & otherProp!
	repFile2 := filepath.Join(t.TempDir(), "prune2.log")
	if out, err := runSub("fixed_changed_schema", corpusDir, "HOMUN_CORPUS_PRUNE=1", "HOMUN_CORPUS_PRUNE_REPORT="+repFile2); err != nil {
		t.Fatalf("apply prune failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(saved[0]); !os.IsNotExist(err) {
		t.Fatalf("expected confirmed stale file to be pruned, err=%v", err)
	}
	if _, err := os.Stat(v2File); err != nil {
		t.Fatalf("future v2 file must be preserved: %v", err)
	}
	if _, err := os.Stat(otherPropFile); err != nil {
		t.Fatalf("other-propHash file must be preserved: %v", err)
	}
	repBytes2, _ := os.ReadFile(repFile2)
	if !strings.Contains(string(repBytes2), "pruned stale") {
		t.Fatalf("expected 'pruned stale' in report, got %q", string(repBytes2))
	}

	// 7. Regression for Astra M1: symlinked propSubdir pointing outside corpusDir MUST NOT be traversed or pruned!
	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "victim.replay")
	_ = os.WriteFile(extFile, []byte("v1:deadbeef:1:0000000000000000:80\n"), 0o644)
	symCorpusBase := t.TempDir()
	// Compute the exact propSubdir name for "stable_prop" by re-using filepath.Base(propSubdir).
	symLinkPath := filepath.Join(symCorpusBase, filepath.Base(propSubdir))
	if err := os.Symlink(extDir, symLinkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("skipping symlink escape subcheck on windows: %v", err)
		} else {
			t.Fatalf("symlink setup failed: %v", err)
		}
	} else {
		if out, err := runSub("fixed_changed_schema", symCorpusBase, "HOMUN_CORPUS_PRUNE=1"); err != nil {
			t.Fatalf("symlinked propSubdir run failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(extFile); err != nil {
			t.Fatalf("Astra M1 regression: symlinked propSubdir deleted external file %s!", extFile)
		}
	}

	// 8. Regression for Astra M6: homun.Run & homun.Replay both honor WithPropID("stable_prop") without WithIgnorePropHash!
	rRun := homun.Run("ignored_display_name", func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		if x >= 25 {
			ht.Fatalf("hit %d", x)
		}
	}, homun.WithPropID("stable_prop"), homun.WithChecks(200), homun.WithSeed(3))
	if rRun.Passed {
		t.Fatalf("expected rRun failure")
	}
	// Replay with matching WithPropID("stable_prop") on a fixed prop MUST pass without WithIgnorePropHash!
	homun.Replay(t, rRun.Replay, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 100))
	}, homun.WithPropID("stable_prop"))

	// 9. Regression for Fable M1: ordinal shift (2 Checks in one test without WithPropID) MUST refuse to auto-prune!
	ordDir := t.TempDir()
	if _, err := runSub("ordinal_save", ordDir, "HOMUN_SAVE_CORPUS=1"); err == nil {
		t.Fatalf("expected ordinal_save failure")
	}
	ordSaved := listReplays(ordDir)
	if len(ordSaved) != 1 {
		t.Fatalf("expected 1 ordinal saved file, got %d", len(ordSaved))
	}
	if out, err := runSub("ordinal_shift_prune", ordDir, "HOMUN_CORPUS_PRUNE=1"); err != nil {
		t.Fatalf("ordinal_shift_prune unexpected error: %v\n%s", err, out)
	}
	if _, err := os.Stat(ordSaved[0]); err != nil {
		t.Fatalf("Fable M1 regression: ordinal shift deleted valid corpus file %s!", ordSaved[0])
	}

	// 10. HOMUN_CORPUS_STRICT=1 fails loudly on stale/invalid corpus entries (preserving valid passing ones).
	strictDir := t.TempDir()
	if _, err := runSub("save_initial", strictDir, "HOMUN_SAVE_CORPUS=1"); err == nil {
		t.Fatalf("expected save_initial failure")
	}
	// Valid passing corpus entry passes under HOMUN_CORPUS_STRICT=1.
	if out, err := runSub("fixed_same_schema", strictDir, "HOMUN_CORPUS_STRICT=1"); err != nil {
		t.Fatalf("expected valid corpus to pass under HOMUN_CORPUS_STRICT=1: %v\n%s", err, out)
	}
	// Stale schema-changed corpus entry MUST FAIL under HOMUN_CORPUS_STRICT=1 (and not delete the file!).
	outStrict, errStrict := runSub("fixed_changed_schema", strictDir, "HOMUN_CORPUS_STRICT=1")
	if errStrict == nil || !strings.Contains(outStrict, "HOMUN_CORPUS_STRICT=1") {
		t.Fatalf("expected HOMUN_CORPUS_STRICT=1 failure on stale entry, err=%v out:\n%s", errStrict, outStrict)
	}
	if len(listReplays(strictDir)) != 1 {
		t.Fatalf("HOMUN_CORPUS_STRICT=1 must never delete corpus files")
	}
}
