package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestLoadExploreReportValidationAndSecurity(t *testing.T) {
	dir := t.TempDir()
	findingsDir := filepath.Join(dir, "findings")
	if err := os.MkdirAll(findingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	traceFile := filepath.Join(findingsDir, "f1.trace.json")
	if err := os.WriteFile(traceFile, []byte(`{"schema_version":1,"kind":"dst","title":"F1 DST","nodes":["n0","n1"],"events":[{"At":0,"Kind":"SEND","ID":1,"From":"n0","To":"n1","Detail":"ping"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := ExploreReport{
		Schema:          "homun.explore.v1",
		Mode:            "adaptive",
		RoundsCompleted: 6,
		TotalChecks:     600,
		UniqueFindings:  2,
		NewFindings:     1,
		KnownFindings:   1,
		Baseline: &ExploreBaselineSummary{
			Path:             "prev.json",
			NewFindings:      1,
			ExistingFindings: 1,
			ResolvedFindings: 1,
			Resolved: []ExploreBaselineRef{
				{ID: "res1", Kind: "failure", Package: "example.com/p", PropID: "TestOld", FailureSig: "assert(@a.go:10)", Summary: "fixed"},
			},
		},
		Findings: []ExploreFinding{
			{
				ID:             "f1",
				Kind:           "failure",
				Package:        "example.com/p",
				PropID:         "TestAlpha",
				TestName:       "TestAlpha",
				FailureSig:     "id=bug:1",
				Summary:        "alpha failed",
				BaselineStatus: "new",
				Verified:       true,
				OrigChoices:    20,
				MinChoices:     4,
				Occurrences:    2,
				BestRound:      2,
				BestMode:       "coverage",
				BestSeed:       42,
				BestSeedHex:    "0x000000000000002a",
				ReplayToken:    "v1:9ee8f7d7:4:2b51e07be041112d:01020000",
				TraceJSONFile:  "findings/f1.trace.json",
				ReproduceCmd:   "HOMUN_REPLAY='v1:9ee8f7d7:4:2b51e07be041112d:01020000' go test -run '^TestAlpha$' example.com/p",
			},
			{
				ID:            "f2_escape",
				Kind:          "failure",
				Package:       "example.com/p",
				PropID:        "TestEscape",
				TraceJSONFile: "../outside.json",
			},
		},
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	repPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(repPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadExploreReport(repPath)
	if err != nil {
		t.Fatalf("LoadExploreReport failed: %v", err)
	}
	if loaded.Mode != "adaptive" || len(loaded.Findings) != 2 {
		t.Fatalf("unexpected loaded report: %+v", loaded)
	}

	resolved, err := ResolveFindingTracePath(loaded, loaded.Findings[0])
	if err != nil || resolved != traceFile {
		t.Fatalf("ResolveFindingTracePath valid = (%q, %v), want %q", resolved, err, traceFile)
	}
	if _, err := ResolveFindingTracePath(loaded, loaded.Findings[1]); err == nil {
		t.Fatal("expected ResolveFindingTracePath to reject traversal path ../outside.json")
	}

	// Reject wrong schema.
	badSchema := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badSchema, []byte(`{"schema":"other.v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadExploreReport(badSchema); err == nil {
		t.Fatal("expected LoadExploreReport to reject wrong schema")
	}

	// Reject symlink report file (best-effort on platforms allowing symlinks).
	symPath := filepath.Join(dir, "sym.json")
	if err := os.Symlink(repPath, symPath); err == nil {
		if _, err := LoadExploreReport(symPath); err == nil {
			t.Fatal("expected LoadExploreReport to reject symlink target")
		}
	}

	// FormatEmitGoCmd formatting.
	emitCmd := FormatEmitGoCmd(loaded, loaded.Findings[0])
	if !strings.Contains(emitCmd, "homun replay -emit-go=TestRepro_TestAlpha") ||
		!strings.Contains(emitCmd, "-run='^TestAlpha$'") ||
		!strings.Contains(emitCmd, "v1:9ee8f7d7:4:2b51e07be041112d:01020000") {
		t.Fatalf("unexpected emit-go command: %s", emitCmd)
	}
	if got := FormatEmitGoCmd(loaded, loaded.Findings[1]); got != "" {
		t.Fatalf("expected empty emit-go cmd without token/replay file, got %q", got)
	}
}

func TestUIExploreTabHeadlessProbeAndOpenTrace(t *testing.T) {
	dir := t.TempDir()
	findingsDir := filepath.Join(dir, "findings")
	if err := os.MkdirAll(findingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tracePath := filepath.Join(findingsDir, "dst_case.trace.json")
	if err := os.WriteFile(tracePath, []byte(`{
  "schema_version": 1,
  "kind": "dst",
  "title": "Loaded From Explore",
  "failure": "split-brain detected",
  "nodes": ["n0", "n1"],
  "stats": {"Sent": 1, "Delivered": 1},
  "events": [{"At": 0, "Kind": "SEND", "ID": 1, "From": "n0", "To": "n1", "LinkSeq": 1, "Detail": "vote"}]
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := &ExploreReport{
		Schema:          "homun.explore.v1",
		Mode:            "adaptive",
		RoundsCompleted: 4,
		TotalChecks:     400,
		UniqueFindings:  1,
		NewFindings:     1,
		Baseline: &ExploreBaselineSummary{
			Path:             "base.json",
			NewFindings:      1,
			ResolvedFindings: 1,
			Resolved: []ExploreBaselineRef{
				{ID: "r1", Kind: "failure", Package: "example.com/pkg", PropID: "TestFixed", FailureSig: "assert(@a.go:1)", Summary: "resolved"},
			},
		},
		Coverage: &ExploreCoverageSummary{
			CovHits:     15,
			CovEdges:    22,
			CmpProgress: 5,
			StrategyStats: []ExploreStrategyArm{
				{Mode: "default", Rounds: 1, TotalReward: 1.0},
				{Mode: "swarm", Rounds: 1, TotalReward: 2.0},
				{Mode: "coverage", Rounds: 2, Findings: 1, TotalReward: 14.5},
			},
		},
		Findings: []ExploreFinding{
			{
				ID:             "dst_case",
				Kind:           "failure",
				Package:        "example.com/pkg",
				PropID:         "TestSplitBrain",
				TestName:       "TestSplitBrain",
				FailureSig:     "id=dst:split",
				Summary:        "dual leader lease",
				BaselineStatus: "new",
				Verified:       true,
				OrigChoices:    12,
				MinChoices:     5,
				Occurrences:    3,
				BestRound:      2,
				BestMode:       "coverage",
				BestSeed:       123,
				BestSeedHex:    "0x000000000000007b",
				ReplayToken:    "v1:9ee8f7d7:5:2b51e07be041112d:0102000001",
				TraceJSONFile:  "findings/dst_case.trace.json",
				ReproduceCmd:   "HOMUN_REPLAY='v1:9ee8f7d7:5:2b51e07be041112d:0102000001' go test -run '^TestSplitBrain$' example.com/pkg",
				DemoTab:        -1,
			},
		},
		ReportDir: dir,
	}

	doc := &Document{
		Source:         filepath.Join(dir, "report.json"),
		Explore:        rep,
		ExplorePrimary: true,
	}

	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(doc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()

	// Should open directly on Explore tab (5).
	if got := p.Read(m.Tab); got != 5 {
		t.Fatalf("expected initial Explore tab 5, got %d", got)
	}

	// Switch to Resolved view and back to New.
	p.Tap("Resolved")
	p.Frame()
	if got := p.Read(m.ExploreFilter); got != "Resolved" {
		t.Fatalf("expected ExploreFilter=Resolved, got %q", got)
	}
	p.Tap("New")
	p.Frame()
	if len(p.Read(m.VisibleFindings)) != 1 {
		t.Fatalf("expected 1 New finding, got %d", len(p.Read(m.VisibleFindings)))
	}

	// Tap "Open Trace" -> loads findings/dst_case.trace.json and jumps straight to DST tab (0)!
	p.Tap("Open Trace")
	p.Frame()
	if got := p.Read(m.Tab); got != 0 {
		t.Fatalf("expected Open Trace to jump to DST tab 0, got %d (status=%q)", got, p.Read(m.ExportStatus))
	}
	if m.doc.DST == nil || m.doc.DST.Title != "Loaded From Explore" {
		t.Fatalf("expected loaded DST trace, got %+v", m.doc.DST)
	}
	if p.Read(m.DocVersion) != 1 {
		t.Fatalf("expected DocVersion=1 after trace load, got %d", p.Read(m.DocVersion))
	}

	// Verify DemoDocument Explore tab renders cleanly in all 3 locales (en, ko, ja).
	for _, lang := range []locale{"en", "ko", "ja"} {
		demoDoc := DemoDocument()
		demoDoc.Language = string(lang)
		demoDoc.ExplorePrimary = true
		var dm *model
		dp := ggui.ProbeBuilder(func() ggui.Widget {
			dm = newModel(demoDoc)
			return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(dm), buildView(dm)))
		}, ggui.Sz(1280, 900))
		dp.StrictDiagnostics(t)
		dp.Frame()
		if dp.Read(dm.Tab) != 5 {
			t.Fatalf("locale %s: expected tab 5, got %d", lang, dp.Read(dm.Tab))
		}
		dp.Close()
	}
}
