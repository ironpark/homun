package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderStandaloneReproducer_ASTImportDetection(t *testing.T) {
	rec := capturedReplayTrace{
		PropID:     "ast_imports",
		TestName:   "TestFoo",
		PkgName:    "mypkg",
		Token:      "v1:00000001:0:0000000000000000:",
		Outcome:    "fail",
		FailureSig: "assert",
		FailureMsg: "exceeded time.Second while calling math.Sqrt and netip.ParseAddr and uuid.Parse",
		Draws: []capturedReplayDraw{
			{Label: "s", Type: "string", GoLit: `"time.Now() math.Pi"`, Exact: true, Text: `"time.Now() math.Pi"`},
		},
		Logs: []string{"hint: time.Sleep(0)"},
	}
	out, err := renderStandaloneReproducer("TestRepro", rec, true)
	if err != nil {
		t.Fatalf("renderStandaloneReproducer: %v", err)
	}
	for _, unwanted := range []string{`"time"`, `"math"`, `"net/netip"`, `"uuid"`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("unexpected unused import %s in:\n%s", unwanted, out)
		}
	}

	// Real selector references in GoLit MUST still be imported.
	rec2 := rec
	rec2.Draws = []capturedReplayDraw{
		{Label: "d", Type: "time.Duration", GoLit: "time.Duration(1000)", Exact: true, Text: "1µs"},
	}
	out2, err := renderStandaloneReproducer("TestRepro2", rec2, true)
	if err != nil {
		t.Fatalf("renderStandaloneReproducer (time): %v", err)
	}
	if !strings.Contains(out2, `"time"`) {
		t.Fatalf("expected \"time\" import for real time.Duration literal, got:\n%s", out2)
	}
}

func TestRemoveStaleEventConfinedRejectsUnsafeNames(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		propSubdir string
		fileName   string
	}{
		{"a/b", "x.replay"},
		{"..", "x.replay"},
		{"sub", "../x.replay"},
		{"sub", "important.txt"},
		{"sub", "a\nb.replay"},
	}
	for _, tc := range cases {
		if err := removeStaleEventConfined(dir, tc.propSubdir, tc.fileName); err == nil {
			t.Errorf("expected error for propSubdir=%q fileName=%q", tc.propSubdir, tc.fileName)
		}
	}
	// Symlink baseDir must be rejected.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		if err := removeStaleEventConfined(link, "sub", "x.replay"); err == nil {
			t.Errorf("expected symlink baseDir to be rejected")
		}
	}
}

func TestWriteFileAtomicNoSymlinkRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "out_test.go")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := writeFileAtomicNoSymlink(link, []byte("overwrite"), 0o644); err == nil {
		t.Fatal("expected symlink write refusal")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "keep" {
		t.Fatalf("symlink target was modified: %q", string(got))
	}
}

func TestRunUIArgValidationAndCorpusPruneCIRefusal(t *testing.T) {
	if err := runUI([]string{"-lang=xx"}); err == nil || !strings.Contains(err.Error(), "homun ui:") {
		t.Fatalf("expected invalid -lang error, got %v", err)
	}
	if err := runUI([]string{"a.json", "b.json"}); err == nil || !strings.Contains(err.Error(), "at most 1") {
		t.Fatalf("expected multi-arg error, got %v", err)
	}
	if err := runUI([]string{"-demo", "a.json"}); err == nil || !strings.Contains(err.Error(), "-demo cannot be combined") {
		t.Fatalf("expected -demo conflict error, got %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.json")
	if err := runUI([]string{missing}); err == nil || !strings.HasPrefix(err.Error(), "homun ui: ") {
		t.Fatalf("expected 'homun ui: ' prefix on LoadFile error, got %v", err)
	}

	t.Setenv("CI", "true")
	var out bytes.Buffer
	if err := runCorpus([]string{"prune", "-stale"}, &out); err == nil || !strings.Contains(err.Error(), "refusing to delete stale corpus entries in CI") {
		t.Fatalf("expected CI refusal for corpus prune -stale, got %v", err)
	}
}
