package explore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExploreE2E_FrontierDirPersistsWithoutTouchingCorpus(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"pkg/p_test.go": `package pkg

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestFrontierExplore(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		n := ht.Draw("n", gen.IntRange(0, 50))
		if n > 25 {
			ht.Label("high")
		} else {
			ht.Label("low")
		}
	}, homun.WithChecks(15))
}
`,
	})

	// Reject symlink -frontier-dir cleanly with exit code 2.
	if runtime.GOOS != "windows" {
		realDir := t.TempDir()
		symDir := filepath.Join(t.TempDir(), "sym-frontier")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatal(err)
		}
		_, err := Run(context.Background(), Options{
			Dir:         modDir,
			Packages:    []string{"./..."},
			Rounds:      1,
			Mode:        ModeCoverage,
			FrontierDir: symDir,
		})
		var ee *ExitError
		if !errors.As(err, &ee) || ee.Code != 2 {
			t.Fatalf("expected exit 2 for symlink -frontier-dir, got %v", err)
		}
	}

	frontierDir := filepath.Join(t.TempDir(), "frontier")
	var out1, err1 bytes.Buffer
	rep1, err := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"./..."},
		Rounds:      1,
		Mode:        ModeCoverage,
		Seed:        77,
		FrontierDir: frontierDir,
		Stdout:      &out1,
		Stderr:      &err1,
	})
	if err != nil {
		t.Fatalf("run 1 failed: %v\nstderr:\n%s", err, err1.String())
	}
	if rep1.Frontier == nil || rep1.Frontier.InitialSeeds != 0 || rep1.Frontier.FinalSeeds == 0 || rep1.Frontier.AddedSeeds == 0 {
		t.Fatalf("expected run 1 to persist frontier seeds, got %+v", rep1.Frontier)
	}
	if !strings.Contains(out1.String(), "frontier: 0 ->") {
		t.Fatalf("expected console summary to report frontier growth, got:\n%s", out1.String())
	}
	if _, statErr := os.Stat(filepath.Join(modDir, "pkg", "testdata", "homun")); !os.IsNotExist(statErr) {
		t.Fatalf("expected testdata/homun not to be created without -save-corpus, err=%v", statErr)
	}

	// Second run starts with InitialSeeds > 0.
	var out2, err2 bytes.Buffer
	rep2, err := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"./..."},
		Rounds:      1,
		Mode:        ModeCoverage,
		Seed:        88,
		FrontierDir: frontierDir,
		Stdout:      &out2,
		Stderr:      &err2,
	})
	if err != nil {
		t.Fatalf("run 2 failed: %v\nstderr:\n%s", err, err2.String())
	}
	if rep2.Frontier == nil || rep2.Frontier.InitialSeeds != rep1.Frontier.FinalSeeds {
		t.Fatalf("expected run 2 InitialSeeds=%d, got %+v", rep1.Frontier.FinalSeeds, rep2.Frontier)
	}
}
