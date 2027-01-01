package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunUIExploreFlagValidation(t *testing.T) {
	if err := runUI([]string{"-demo", "-explore=report.json"}); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected -demo + -explore error, got: %v", err)
	}
	if err := runUI([]string{"-explore=" + filepath.Join(t.TempDir(), "missing.json")}); err == nil {
		t.Fatal("expected error for missing -explore report")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"schema":"wrong"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runUI([]string{"-explore=" + bad}); err == nil || !strings.Contains(err.Error(), "unsupported schema") {
		t.Fatalf("expected schema error for bad -explore report, got: %v", err)
	}
	if err := runUI([]string{"-h"}); err != nil {
		t.Fatalf("expected -h to exit cleanly, got: %v", err)
	}
}
