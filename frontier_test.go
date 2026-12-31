package homun

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/tape"
)

func TestFrontierPersistenceAndReload(t *testing.T) {
	frontierDir := filepath.Join(t.TempDir(), "frontier")

	prop := func(ht *T) {
		x := ht.Draw("x", Custom(func(s *Source) uint64 {
			return s.DrawUint64(100)
		}))
		ht.Cover("even", 10, x%2 == 0)
		ht.Cover("big", 10, x >= 50)
		if x >= 75 {
			ht.ObserveNovelty("bucket", 1)
		}
	}

	// Run 1: discovers seeds and persists *.frontier files (without touching testdata/homun).
	res1 := Run("frontier_persist_prop", prop,
		WithSeed(17),
		WithChecks(30),
		WithCoverageGuided(),
		WithFrontierDir(frontierDir),
		WithStats(),
	)
	if !res1.Passed {
		t.Fatalf("run 1 failed unexpectedly: %s", res1.FailureReport)
	}
	if _, err := os.Stat(filepath.Join("testdata", "homun", sanitizePropDir("frontier_persist_prop"))); !os.IsNotExist(err) {
		t.Fatalf("expected testdata/homun to remain untouched, got err=%v", err)
	}

	tokens := loadFrontierTokens(frontierDir, "frontier_persist_prop", tape.DefaultMaxDraws)
	if len(tokens) == 0 {
		t.Fatal("expected run 1 to persist at least one frontier token")
	}

	// Run 2: loads saved frontier tokens, keeps unbiased Cover denominator intact, and logs frontier=.
	res2 := Run("frontier_persist_prop", prop,
		WithSeed(23),
		WithChecks(30),
		WithCoverageGuided(),
		WithFrontierDir(frontierDir),
		WithStats(),
	)
	if !res2.Passed {
		t.Fatalf("run 2 failed unexpectedly: %s", res2.FailureReport)
	}
	if !strings.Contains(res2.StatsReport, "frontier=") {
		t.Fatalf("expected run 2 stats report to include frontier=, got:\n%s", res2.StatsReport)
	}
	if res2.CoverChecks <= 0 || res2.CoverChecks > 30 {
		t.Fatalf("expected unbiased CoverChecks in (0, 30], got %d", res2.CoverChecks)
	}

	// Different propID ignores mismatched PropHash tokens.
	if got := loadFrontierTokens(frontierDir, "other_prop", tape.DefaultMaxDraws); len(got) != 0 {
		t.Fatalf("expected 0 tokens for mismatched propID, got %d", len(got))
	}
}

func TestFrontierCapSizeAndSymlinkSafety(t *testing.T) {
	baseDir := t.TempDir()
	propID := "frontier_cap_test"

	// Oversized token (>64 KiB) is skipped cleanly.
	big := "v1:" + strings.Repeat("a", maxFrontierFileBytes+10)
	if saved := saveFrontierTokens(baseDir, propID, []string{big}); saved != 0 {
		t.Fatalf("expected oversized token to be skipped, saved=%d", saved)
	}

	// Save > maxFrontierFilesPerProp valid tokens; cap must hold at maxFrontierFilesPerProp.
	var toks []string
	for i := range maxFrontierFilesPerProp + 10 {
		ch := []tape.Choice{{Value: uint64(i), Max: 1000}}
		toks = append(toks, tape.EncodeReplay(propID, ch, nil))
	}
	saveFrontierTokens(baseDir, propID, toks)
	propDir := filepath.Join(baseDir, frontierPropSubdir(propID))
	entries, err := os.ReadDir(propDir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != maxFrontierFilesPerProp {
		t.Fatalf("expected %d capped frontier files, got %d", maxFrontierFilesPerProp, len(entries))
	}

	// Touch one entry's mtime so oldest eviction stays deterministic, then verify load cap.
	time.Sleep(5 * time.Millisecond)
	extraTok := tape.EncodeReplay(propID, []tape.Choice{{Value: 999, Max: 1000}}, nil)
	saveFrontierTokens(baseDir, propID, []string{extraTok})
	entries, _ = os.ReadDir(propDir)
	if len(entries) != maxFrontierFilesPerProp {
		t.Fatalf("expected cap to stay %d after extra write, got %d", maxFrontierFilesPerProp, len(entries))
	}

	// Symlink property dir and symlink token file are rejected safely.
	if runtime.GOOS != "windows" {
		symBase := t.TempDir()
		realTarget := t.TempDir()
		sub := frontierPropSubdir("sym_prop")
		if err := os.Symlink(realTarget, filepath.Join(symBase, sub)); err != nil {
			t.Fatal(err)
		}
		tok := tape.EncodeReplay("sym_prop", []tape.Choice{{Value: 1, Max: 10}}, nil)
		if saved := saveFrontierTokens(symBase, "sym_prop", []string{tok}); saved != 0 {
			t.Fatalf("expected symlink prop dir write to be refused, saved=%d", saved)
		}
		if loaded := loadFrontierTokens(symBase, "sym_prop", tape.DefaultMaxDraws); len(loaded) != 0 {
			t.Fatalf("expected symlink prop dir load to return empty, got %d", len(loaded))
		}

		// Symlink *.frontier file inside a real prop dir is skipped.
		symFileDir := filepath.Join(baseDir, frontierPropSubdir("sym_file_prop"))
		if err := os.MkdirAll(symFileDir, 0o700); err != nil {
			t.Fatal(err)
		}
		realTokFile := filepath.Join(t.TempDir(), "real.frontier")
		realTok := tape.EncodeReplay("sym_file_prop", []tape.Choice{{Value: 2, Max: 10}}, nil)
		if err := os.WriteFile(realTokFile, []byte(realTok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTokFile, filepath.Join(symFileDir, "linked.frontier")); err != nil {
			t.Fatal(err)
		}
		if loaded := loadFrontierTokens(baseDir, "sym_file_prop", tape.DefaultMaxDraws); len(loaded) != 0 {
			t.Fatalf("expected symlink frontier file to be skipped, got %d", len(loaded))
		}
	}

	// Verify PropHash filtering in loadFrontierTokens.
	loaded := loadFrontierTokens(baseDir, propID, tape.DefaultMaxDraws)
	if len(loaded) == 0 || len(loaded) > maxFrontierFilesPerProp {
		t.Fatalf("unexpected loaded count: %d", len(loaded))
	}
	for _, rd := range loaded {
		if rd.PropHash != tape.PropHash(propID) {
			t.Fatalf("unexpected PropHash %x", rd.PropHash)
		}
	}
	_ = fmt.Sprint(len(loaded))
}
