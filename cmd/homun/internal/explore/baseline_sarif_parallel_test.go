package explore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBaselineDiffAndValidation(t *testing.T) {
	dir := t.TempDir()

	// Missing baseline rejected.
	if _, _, err := loadBaselineReport(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("expected error for missing baseline file")
	}

	// Wrong schema rejected.
	wrongPath := filepath.Join(dir, "wrong.json")
	if err := os.WriteFile(wrongPath, []byte(`{"schema":"other.v0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBaselineReport(wrongPath); err == nil {
		t.Fatal("expected error for unsupported baseline schema")
	}

	// Valid baseline with two findings: one stays (existing), one disappears (resolved).
	baseRep := &Report{
		Schema: "homun.explore.v1",
		Findings: []*Finding{
			{ID: "f_keep", Kind: "failure", Package: "example.com/a", PropID: "TestA", FailureSig: "assert(@a_test.go:10)", Summary: "keep me"},
			{ID: "f_gone", Kind: "failure", Package: "example.com/b", PropID: "TestB", FailureSig: "assert(@b_test.go:20)", Summary: "fixed"},
		},
	}
	raw, err := json.Marshal(baseRep)
	if err != nil {
		t.Fatal(err)
	}
	basePath := filepath.Join(dir, "baseline.json")
	if err := os.WriteFile(basePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlink baseline rejected.
	if runtime.GOOS != "windows" {
		symPath := filepath.Join(dir, "sym-baseline.json")
		if err := os.Symlink(basePath, symPath); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadBaselineReport(symPath); err == nil {
			t.Fatal("expected symlink baseline to be rejected")
		}
	}

	loadedRep, loadedMap, err := loadBaselineReport(basePath)
	if err != nil {
		t.Fatalf("loadBaselineReport failed: %v", err)
	}
	current := []*Finding{
		{ID: "f_keep", Kind: "failure", Package: "example.com/a", PropID: "TestA", FailureSig: "assert(@a_test.go:10)", Summary: "keep me"},
		{ID: "f_new", Kind: "failure", Package: "example.com/c", PropID: "TestC", FailureSig: "panic(@c_test.go:33)", Summary: "brand new"},
	}
	sum := applyBaselineDiff(basePath, loadedRep, loadedMap, current)
	if sum == nil {
		t.Fatal("expected non-nil BaselineSummary")
	}
	if sum.TotalFindings != 2 || sum.ExistingFindings != 1 || sum.NewFindings != 1 || sum.ResolvedFindings != 1 {
		t.Fatalf("unexpected baseline summary: %+v", sum)
	}
	if current[0].BaselineStatus != "existing" || current[1].BaselineStatus != "new" {
		t.Fatalf("unexpected finding statuses: %q, %q", current[0].BaselineStatus, current[1].BaselineStatus)
	}
	if len(sum.Resolved) != 1 || sum.Resolved[0].PropID != "TestB" {
		t.Fatalf("unexpected resolved list: %+v", sum.Resolved)
	}

	rep := &Report{
		Schema:         "homun.explore.v1",
		Mode:           "mixed",
		UniqueFindings: 2,
		NewFindings:    2,
		Baseline:       sum,
		Findings:       current,
	}
	md := RenderMarkdown(rep, false)
	for _, want := range []string{"Baseline Diff", "+1", "1", "baseline:existing", "baseline:new", "Resolved Since Baseline", "TestB"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
	console := FormatConsoleSummary(rep, "")
	for _, want := range []string{"baseline: +1 new, 1 existing, 1 resolved", "baseline:existing", "baseline:new"} {
		if !strings.Contains(console, want) {
			t.Errorf("console summary missing %q:\n%s", want, console)
		}
	}

	// Negative -p rejected.
	if _, _, _, err := validateAndNormalizeOptions(Options{Parallel: -1}); err == nil {
		t.Fatal("expected negative -p to be rejected")
	}
}

func TestRenderAndWriteSARIF(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg", "alpha")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rep := &Report{
		Schema: "homun.explore.v1",
		Findings: []*Finding{
			{
				ID:             "id_err",
				Kind:           "failure",
				Package:        "example.com/pkg/alpha",
				PropID:         "TestAlpha",
				TestName:       "TestAlpha",
				FailureSig:     "assert(@alpha_test.go:42)",
				Summary:        "boom",
				ReproduceCmd:   "go test -run=^TestAlpha$ example.com/pkg/alpha",
				BaselineStatus: "new",
			},
			{
				ID:         "id_warn",
				Kind:       "coverage_failure",
				Package:    "example.com/pkg/alpha",
				PropID:     "TestBeta",
				TestName:   "TestBeta",
				FailureSig: "coverage",
				Summary:    "threshold missed",
			},
		},
	}
	pkgMap := map[string]pkgInfo{
		"example.com/pkg/alpha": {
			ImportPath:  "example.com/pkg/alpha",
			Dir:         pkgDir,
			TestGoFiles: []string{"fallback_test.go"},
		},
	}

	data, err := RenderSARIF(rep, Options{Version: "v0.16.2"}, dir, pkgMap)
	if err != nil {
		t.Fatalf("RenderSARIF failed: %v", err)
	}
	var doc sarifLog
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("invalid SARIF JSON: %v", err)
	}
	if doc.Version != "2.1.0" || !strings.Contains(doc.Schema, "sarif-2.1.0") {
		t.Fatalf("unexpected SARIF header: version=%q schema=%q", doc.Version, doc.Schema)
	}
	if len(doc.Runs) != 1 || doc.Runs[0].Tool.Driver.Version != "v0.16.2" {
		t.Fatalf("unexpected SARIF runs/driver: %+v", doc.Runs)
	}
	if len(doc.Runs[0].Tool.Driver.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(doc.Runs[0].Tool.Driver.Rules))
	}
	results := doc.Runs[0].Results
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].Level != "error" || results[0].RuleID != "homun/failure" {
		t.Fatalf("unexpected result[0]: %+v", results[0])
	}
	loc0 := results[0].Locations[0].PhysicalLocation
	if loc0.ArtifactLocation.URI != "pkg/alpha/alpha_test.go" || loc0.Region.StartLine != 42 {
		t.Fatalf("unexpected result[0] location: %+v", loc0)
	}
	if results[0].PartialFingerprints["homunFindingId/v1"] != "id_err" {
		t.Fatalf("missing partialFingerprint: %+v", results[0].PartialFingerprints)
	}
	if results[1].Level != "warning" || results[1].RuleID != "homun/coverage_failure" {
		t.Fatalf("unexpected result[1]: %+v", results[1])
	}
	loc1 := results[1].Locations[0].PhysicalLocation
	if loc1.ArtifactLocation.URI != "pkg/alpha/fallback_test.go" || loc1.Region.StartLine != 1 {
		t.Fatalf("unexpected result[1] fallback location: %+v", loc1)
	}

	outPath := filepath.Join(dir, "out.sarif")
	if err := WriteSARIF(outPath, data); err != nil {
		t.Fatalf("WriteSARIF failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		sym := filepath.Join(dir, "sym.sarif")
		if err := os.Symlink(outPath, sym); err != nil {
			t.Fatal(err)
		}
		if err := WriteSARIF(sym, data); err == nil {
			t.Fatal("expected WriteSARIF to refuse symlink target")
		}
	}
}

func TestExploreE2E_ParallelBaselineAndSARIF(t *testing.T) {
	files := map[string]string{
		"pkgA/a_test.go": `package pkgA

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestBugA(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		if x >= 0 {
			ht.FailureID("bug_a")
			ht.Fatalf("pkgA fail %d", x)
		}
	}, homun.WithChecks(5))
}
`,
		"pkgB/b_test.go": `package pkgB

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestBugB(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 10))
		if x >= 0 {
			ht.FailureID("bug_b")
			ht.Fatalf("pkgB fail %d", x)
		}
	}, homun.WithChecks(5))
}
`,
	}
	modDir := writeTempGoModule(t, files)

	var out1, err1 bytes.Buffer
	rep1, err := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./..."},
		Rounds:   2,
		Parallel: 1,
		Mode:     ModeDefault,
		Seed:     42,
		Stdout:   &out1,
		Stderr:   &err1,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 for seq run, got %v", err)
	}

	baseOut := filepath.Join(t.TempDir(), "base-out")
	sarifPath := filepath.Join(t.TempDir(), "explore.sarif")
	var out2, err2 bytes.Buffer
	rep2, err := Run(context.Background(), Options{
		Dir:       modDir,
		Packages:  []string{"./..."},
		Rounds:    2,
		Parallel:  2,
		Mode:      ModeDefault,
		Seed:      42,
		OutDir:    baseOut,
		SARIFPath: sarifPath,
		Version:   "test-ver",
		Stdout:    &out2,
		Stderr:    &err2,
	})
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 for parallel run, got %v", err)
	}
	if rep2.Parallel != 2 {
		t.Fatalf("expected rep2.Parallel=2, got %d", rep2.Parallel)
	}
	if rep1.UniqueFindings != rep2.UniqueFindings || rep1.TotalOccurrences != rep2.TotalOccurrences || rep1.TotalRuns != rep2.TotalRuns {
		t.Fatalf("seq vs parallel mismatch: seq=(%d,%d,%d) par=(%d,%d,%d)",
			rep1.UniqueFindings, rep1.TotalOccurrences, rep1.TotalRuns,
			rep2.UniqueFindings, rep2.TotalOccurrences, rep2.TotalRuns)
	}
	for i := range rep1.Findings {
		a, b := rep1.Findings[i], rep2.Findings[i]
		if a.ID != b.ID || a.FirstRound != b.FirstRound || a.BestRound != b.BestRound || a.BestSeed != b.BestSeed {
			t.Fatalf("finding[%d] drift between -p 1 and -p 2:\nseq=%+v\npar=%+v", i, a, b)
		}
	}
	if !strings.Contains(out2.String(), "sarif: "+sarifPath) {
		t.Fatalf("expected console output to mention sarif path, got:\n%s", out2.String())
	}
	sarifRaw, err := os.ReadFile(sarifPath)
	if err != nil {
		t.Fatalf("read SARIF failed: %v", err)
	}
	var sarifDoc sarifLog
	if err := json.Unmarshal(sarifRaw, &sarifDoc); err != nil {
		t.Fatalf("invalid SARIF output: %v", err)
	}
	if len(sarifDoc.Runs) != 1 || len(sarifDoc.Runs[0].Results) != 2 {
		t.Fatalf("expected 2 SARIF results, got %+v", sarifDoc.Runs)
	}

	// Same findings against baseline with -fail-on=new -> exit 0.
	baseReportPath := filepath.Join(baseOut, "report.json")
	var out3, err3 bytes.Buffer
	rep3, err := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./..."},
		Rounds:       1,
		Parallel:     2,
		Mode:         ModeDefault,
		Seed:         42,
		BaselinePath: baseReportPath,
		FailOn:       FailOnNew,
		Stdout:       &out3,
		Stderr:       &err3,
	})
	if err != nil {
		t.Fatalf("expected exit 0 when all findings are in baseline with -fail-on=new, got %v", err)
	}
	if rep3.Baseline == nil || rep3.Baseline.ExistingFindings != 2 || rep3.Baseline.NewFindings != 0 || rep3.Baseline.ResolvedFindings != 0 {
		t.Fatalf("unexpected baseline summary on repeat run: %+v", rep3.Baseline)
	}

	// Add a new failing package -> -fail-on=new exits 1 with NewFindings == 1.
	pkgCDir := filepath.Join(modDir, "pkgC")
	if err := os.MkdirAll(pkgCDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgCDir, "c_test.go"), []byte(`package pkgC

import (
	"testing"

	"github.com/ironpark/homun"
)

func TestBugC(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		ht.FailureID("bug_c")
		ht.Fatal("new regression")
	}, homun.WithChecks(3))
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out4, err4 bytes.Buffer
	rep4, err := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./..."},
		Rounds:       1,
		Parallel:     2,
		Mode:         ModeDefault,
		Seed:         42,
		BaselinePath: baseReportPath,
		FailOn:       FailOnNew,
		Stdout:       &out4,
		Stderr:       &err4,
	})
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 for new finding vs baseline, got %v", err)
	}
	if rep4.Baseline == nil || rep4.Baseline.NewFindings != 1 || rep4.Baseline.ExistingFindings != 2 {
		t.Fatalf("unexpected baseline summary with pkgC: %+v", rep4.Baseline)
	}
	if !strings.Contains(out4.String(), "baseline: +1 new, 2 existing, 0 resolved") {
		t.Fatalf("expected console baseline summary, got:\n%s", out4.String())
	}
}
