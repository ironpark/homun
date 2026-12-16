package main

import (
	"bytes"
	"os"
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
