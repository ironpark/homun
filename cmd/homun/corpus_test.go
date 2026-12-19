package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCorpusListAndPruneSafety(t *testing.T) {
	root := filepath.Join(t.TempDir(), "testdata", "homun")
	subA := filepath.Join(root, "TestAlpha_12345678")
	subCorrupt := filepath.Join(root, "TestCorrupt_abcdef01")
	subPreExistingEmpty := filepath.Join(root, "TestAlreadyEmpty_00000000")
	for _, d := range []string{subA, subCorrupt, subPreExistingEmpty} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Valid v1 token (uppercase hex must ALSO be accepted and deduplicated with lowercase!).
	validLower := "v1:a1b2c3d4:2:0123456789abcdef:0102"
	validUpper := "v1:A1B2C3D4:2:0123456789ABCDEF:0102"
	// Future v2 token -> MUST BE PRESERVED!
	futureV2 := "v2:a1b2c3d4:1:0123456789abcdef:01"
	// Unrelated non-v1 .replay file -> MUST BE PRESERVED!
	foreignFile := "custom session log"
	// Truly corrupt v1 payloads (truncated, bad varint, trailing bytes) -> MUST BE PRUNED!
	truncV1 := "v1:a1b2c3d4:2:0123456789abcdef:01"
	badVarintV1 := "v1:a1b2c3d4:1:0123456789abcdef:80"
	trailingV1 := "v1:a1b2c3d4:0:0123456789abcdef:01"

	fValid := filepath.Join(subA, "a_valid.replay")
	fDupUpper := filepath.Join(subA, "b_dup_upper.replay")
	fFuture := filepath.Join(subA, "c_future_v2.replay")
	fForeign := filepath.Join(subA, "d_foreign.replay")
	fTrunc := filepath.Join(subCorrupt, "1_trunc.replay")
	fBadVarint := filepath.Join(subCorrupt, "2_badvarint.replay")
	fTrailing := filepath.Join(subCorrupt, "3_trailing.replay")

	for path, content := range map[string]string{
		fValid:     validLower + "\n",
		fDupUpper:  validUpper + "\n",
		fFuture:    futureV2 + "\n",
		fForeign:   foreignFile + "\n",
		fTrunc:     truncV1 + "\n",
		fBadVarint: badVarintV1 + "\n",
		fTrailing:  trailingV1 + "\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sym := filepath.Join(subA, "link.replay")
	hasSymlink := true
	if err := os.Symlink(fValid, sym); err != nil {
		if runtime.GOOS == "windows" {
			hasSymlink = false
		} else {
			t.Fatal(err)
		}
	}

	// 1. list
	var listOut bytes.Buffer
	if err := runCorpus([]string{"list", "-dir=" + root}, &listOut); err != nil {
		t.Fatalf("corpus list failed: %v", err)
	}
	if !strings.Contains(listOut.String(), "prop=a1b2c3d4") || !strings.Contains(listOut.String(), "CORRUPT") || !strings.Contains(listOut.String(), "SKIPPED") {
		t.Fatalf("unexpected list output:\n%s", listOut.String())
	}

	// 2. prune -dry-run shows planned file removals AND rmdir, deletes nothing.
	var dryOut bytes.Buffer
	if err := runCorpus([]string{"prune", "-dir=" + root, "-dry-run"}, &dryOut); err != nil {
		t.Fatalf("corpus prune -dry-run failed: %v", err)
	}
	if !strings.Contains(dryOut.String(), "[dry-run] prune") || !strings.Contains(dryOut.String(), "[dry-run] rmdir") {
		t.Fatalf("expected dry-run prune and rmdir output, got:\n%s", dryOut.String())
	}
	for _, p := range []string{fDupUpper, fTrunc, fBadVarint, fTrailing} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("dry-run deleted %s: %v", p, err)
		}
	}

	// 3. prune executes safely.
	var pruneOut bytes.Buffer
	if err := runCorpus([]string{"prune", "-dir=" + root}, &pruneOut); err != nil {
		t.Fatalf("corpus prune failed: %v", err)
	}

	// Preserved: valid original, future v2, foreign file, symlink, and unrelated pre-existing empty dir!
	for _, kept := range []string{fValid, fFuture, fForeign, subPreExistingEmpty} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be preserved, got err=%v", kept, err)
		}
	}
	if hasSymlink {
		if _, err := os.Lstat(sym); err != nil {
			t.Fatalf("expected symlink to be preserved: %v", err)
		}
	}

	// Pruned: duplicate + 3 corrupt v1 files + now-empty subCorrupt!
	for _, removed := range []string{fDupUpper, fTrunc, fBadVarint, fTrailing, subCorrupt} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, err=%v", removed, err)
		}
	}

	// 4. Regression for Astra M2 & Fable S7:
	//    - -stale combined with custom -dir must be rejected.
	//    - -stale with flag-like -pkg must be rejected.
	//    - -stale without -dry-run under CI=true must refuse loudly instead of printing "no stale".
	var errOut bytes.Buffer
	if err := runCorpus([]string{"prune", "-stale", "-dir=" + root, "-pkg=."}, &errOut); err == nil {
		t.Fatalf("expected error when combining -stale with custom -dir")
	}
	if err := runCorpus([]string{"prune", "-stale", "-pkg=-v"}, &errOut); err == nil {
		t.Fatalf("expected error for flag-like -pkg")
	}
	t.Setenv("CI", "true")
	if err := runCorpus([]string{"prune", "-stale", "-pkg=."}, &errOut); err == nil || !strings.Contains(err.Error(), "CI") {
		t.Fatalf("expected CI refusal error for -stale without -dry-run, got: %v", err)
	}
}

func TestCorpusPruneStaleProtectDupPropIDDryRunAndSymlink(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	modDir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/staleprune\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %q\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	testSrc := `package staleprune

import (
	"os"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestStaleProp(t *testing.T) {
	failMode := os.Getenv("SEED_FAIL") == "1"
	maxVal := 100 // schema changed from 10 -> 100 so seeded replay is structurally stale
	if failMode {
		maxVal = 10
	}
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, maxVal))
		if failMode && x >= 0 {
			ht.Fatalf("seed failure %d", x)
		}
	}, homun.WithChecks(5), homun.WithSaveCorpus(true))
}

func TestDupPropID(t *testing.T) {
	failMode := os.Getenv("SEED_FAIL") == "1"
	maxVal := 100
	if failMode {
		maxVal = 10
	}
	t.Run("First", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, maxVal))
			if failMode && x >= 0 {
				ht.Fatalf("seed dup failure %d", x)
			}
		}, homun.WithPropID("shared_dup_prop"), homun.WithChecks(5), homun.WithSaveCorpus(true))
	})
	t.Run("Second", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			_ = ht.Draw("x", gen.IntRange(0, maxVal))
		}, homun.WithPropID("shared_dup_prop"), homun.WithChecks(5))
	})
}

func TestProtectEmitter(t *testing.T) {
	failMode := os.Getenv("SEED_FAIL") == "1"
	maxVal := 100
	if failMode {
		maxVal = 10
	}
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, maxVal))
		if failMode && x >= 0 {
			ht.Fatalf("seed protect failure %d", x)
		}
	}, homun.WithPropID("TestProtectGuard"), homun.WithChecks(5), homun.WithSaveCorpus(true))
}

func TestProtectGuard(t *testing.T) {
	// Keeps original schema (0..10), so corpus entry validates cleanly and emits PROTECT.
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(5))
}
`
	if err := os.WriteFile(filepath.Join(modDir, "stale_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed real corpus .replay files for all 3 scenarios (clear CI so WithSaveCorpus writes in CI runners).
	seedTest := func(runPat string) {
		t.Helper()
		cmd := exec.Command("go", "test", "-count=1", "-run", runPat, ".")
		cmd.Dir = modDir
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "CI=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, "CI=", "SEED_FAIL=1")
		_ = cmd.Run() // Expected to fail while saving corpus entries.
	}
	seedTest("^TestStaleProp$")
	seedTest("^TestDupPropID/First$")
	seedTest("^TestProtectEmitter$")

	corpusDir := filepath.Join(modDir, "testdata", "homun")
	beforeFiles, err := collectReplayFiles(corpusDir)
	if err != nil || len(beforeFiles) != 3 {
		t.Fatalf("expected 3 seeded corpus files, got %v (err=%v)", beforeFiles, err)
	}
	var staleFile, dupFile, protectFile string
	for _, f := range beforeFiles {
		switch {
		case strings.Contains(f, "TestStaleProp"):
			staleFile = f
		case strings.Contains(f, "shared_dup_prop"):
			dupFile = f
		case strings.Contains(f, "TestProtectGuard"):
			protectFile = f
		}
	}
	if staleFile == "" || dupFile == "" || protectFile == "" {
		t.Fatalf("missing expected seeded files: %v", beforeFiles)
	}

	t.Chdir(modDir)

	// 1. `-stale -dry-run` MUST succeed even when CI=true, previewing STALE and preserving DUP_PROPID & PROTECT!
	t.Setenv("CI", "true")
	var dryOut bytes.Buffer
	if err := runCorpus([]string{"prune", "-stale", "-dry-run", "-pkg=."}, &dryOut); err != nil {
		t.Fatalf("corpus prune -stale -dry-run under CI=true failed: %v\nout=%s", err, dryOut.String())
	}
	for _, want := range []string{
		"[dry-run] prune stale",
		"duplicate WithPropID",
		"validated by another Check in this run",
	} {
		if !strings.Contains(dryOut.String(), want) {
			t.Fatalf("expected %q in dry-run output:\n%s", want, dryOut.String())
		}
	}
	for _, f := range []string{staleFile, dupFile, protectFile} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("dry-run deleted %s: %v", f, err)
		}
	}

	// 2. Real `-stale` prune (with CI unset): deletes staleFile, preserves dupFile & protectFile!
	t.Setenv("CI", "")
	var pruneOut bytes.Buffer
	if err := runCorpus([]string{"prune", "-stale", "-pkg=."}, &pruneOut); err != nil {
		t.Fatalf("corpus prune -stale failed: %v\nout=%s", err, pruneOut.String())
	}
	for _, want := range []string{
		"pruned stale",
		"duplicate WithPropID",
		"validated by another Check in this run",
	} {
		if !strings.Contains(pruneOut.String(), want) {
			t.Fatalf("expected %q in prune output:\n%s", want, pruneOut.String())
		}
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale file %s to be removed, err=%v", staleFile, err)
	}
	for _, kept := range []string{dupFile, protectFile} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected protected file %s to be preserved, err=%v", kept, err)
		}
	}

	// 3. Verify PROTECT event handling (when a single test emits both STALE and PROTECT for same file,
	//    or when removeStaleEventConfined refuses symlinks).
	t.Run("symlink_refusal", func(t *testing.T) {
		baseDir := t.TempDir()
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim.replay")
		if err := os.WriteFile(victim, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Symlinked propSubdir refused.
		if err := os.Symlink(outside, filepath.Join(baseDir, "symdir")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := removeStaleEventConfined(baseDir, "symdir", "victim.replay"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink subdir refusal, got: %v", err)
		}

		// Symlinked .replay file inside real subdir refused.
		realSub := filepath.Join(baseDir, "realsub")
		if err := os.MkdirAll(realSub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(realSub, "link.replay")); err != nil {
			t.Fatal(err)
		}
		if err := removeStaleEventConfined(baseDir, "realsub", "link.replay"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink file refusal, got: %v", err)
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("victim file should still exist: %v", err)
		}
	})
}
