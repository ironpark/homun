package explore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateOptionsRejectsNegativeBudgets(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"max_failures", Options{MaxFailures: -1}},
		{"max_findings", Options{MaxFindings: -1}},
		{"round_timeout", Options{RoundTimeout: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := validateAndNormalizeOptions(tc.opts); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestFormatConsoleSummaryStripsANSIAllFields(t *testing.T) {
	rep := &Report{
		StopReason: "rounds_completed",
		Warnings:   []string{"\x1b[31mwarn\x1b[0m"},
		Findings: []*Finding{{
			Package:      "pkg/\x1b[31mevil\x1b[0m",
			PropID:       "id-\x1b]0;title\x07",
			FailureSig:   "sig-\x1b[1mX\x1b[0m",
			Summary:      "sum-\x1b[32mY\x1b[0m",
			ReproduceCmd: "cmd \x1b[33mZ\x1b[0m",
			InspectCmd:   "ins \x1b[34mW\x1b[0m",
		}},
	}
	out := FormatConsoleSummary(rep, "")
	if strings.Contains(out, "\x1b") {
		t.Fatalf("ANSI escape leaked into FormatConsoleSummary output:\n%q", out)
	}
}

func TestFindingStore_PreservesTraceOnFailedTieBreakAndMonotonicKnown(t *testing.T) {
	tmp := t.TempDir()
	traceDir := filepath.Join(tmp, "traces")
	stagingDir := filepath.Join(tmp, "staging")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goodTrace := filepath.Join(traceDir, "good.json")
	if err := os.WriteFile(goodTrace, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newFindingStore(10, 1000, stagingDir)
	tok := "v1:00000001:1:0000000000000001:05"
	store.AddRuntimeEvent("pkg", 1, ModeDefault, 1, runtimeEvent{
		Kind:          "corpus_failure",
		PropID:        "p",
		Known:         true,
		FailureSig:    "sig",
		ReplayToken:   tok,
		TraceJSONFile: "good.json",
	}, traceDir)
	f := store.SortedFindings()[0]
	if f.StagedTracePath == "" {
		t.Fatal("expected initial trace to be staged")
	}
	// Candidate with missing trace file and same rank must NOT wipe existing trace.
	store.AddRuntimeEvent("pkg", 2, ModeDefault, 2, runtimeEvent{
		Kind:          "failure",
		PropID:        "p",
		Known:         false,
		FailureSig:    "sig",
		ReplayToken:   "v1:00000001:1:0000000000000001:01",
		TraceJSONFile: "missing.json",
	}, traceDir)
	f2 := store.SortedFindings()[0]
	if f2.StagedTracePath == "" {
		t.Fatal("expected existing staged trace to be preserved when candidate staging failed")
	}
	if !f2.Known {
		t.Fatal("expected Known to remain monotonic (true)")
	}
}

func TestRunReturnsCanceledOnCallerContextCancel(t *testing.T) {
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/c\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "a_test.go"), []byte("package c\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	_, err := Run(ctx, Options{
		Dir:      modDir,
		Packages: []string{"."},
		Rounds:   1,
		Stdout:   &buf,
		Stderr:   &buf,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
