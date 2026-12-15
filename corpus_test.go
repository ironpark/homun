package homun_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
