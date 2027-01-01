package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestExploreActionIntegrity verifies that .github/actions/explore/action.yml stays
// shell-injection safe, references valid homun explore flags, and declares expected outputs.
func TestExploreActionIntegrity(t *testing.T) {
	actionPath := filepath.Join("..", "..", ".github", "actions", "explore", "action.yml")
	raw, err := os.ReadFile(actionPath)
	if os.IsNotExist(err) {
		t.Skip("skipping action integrity check outside repository checkout")
	}
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	text := string(raw)

	// 1. Structural & contract sanity checks.
	for _, want := range []string{
		`using: "composite"`,
		"actions/cache@v4",
		"actions/upload-artifact@v4",
		"github/codeql-action/upload-sarif@v3",
		"exit-code:",
		"report-json:",
		"report-md:",
		"sarif-file:",
		"unique-findings:",
		"new-findings:",
		"known-findings:",
		"resolved-findings:",
		"rounds-completed:",
		"total-checks:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("action.yml missing required contract item %q", want)
		}
	}

	// 2. Shell injection guard: never interpolate ${{ inputs.* }} inside any `run: |` block.
	lines := strings.Split(text, "\n")
	inRunBlock := false
	runIndent := 0
	for i, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		indent := len(ln) - len(strings.TrimLeft(ln, " "))
		if inRunBlock {
			if trimmed != "" && indent <= runIndent {
				inRunBlock = false
			} else if strings.Contains(ln, "${{") && strings.Contains(ln, "inputs.") {
				t.Errorf("action.yml:%d: unsafe direct ${{ inputs.* }} interpolation inside run block; pass via step env instead: %s", i+1, trimmed)
			}
		}
		if strings.HasPrefix(trimmed, "run: |") || strings.HasPrefix(trimmed, "run: >") {
			inRunBlock = true
			runIndent = indent
		} else if strings.HasPrefix(trimmed, "run:") && strings.Contains(trimmed, "${{") && strings.Contains(trimmed, "inputs.") {
			t.Errorf("action.yml:%d: unsafe direct ${{ inputs.* }} interpolation in inline run: %s", i+1, trimmed)
		}
	}

	// 3. Every flag passed to `homun explore` inside action.yml must match a real flag in explore.go.
	exploreGo, err := os.ReadFile("explore.go")
	if err != nil {
		t.Fatalf("read explore.go: %v", err)
	}
	flagDeclRe := regexp.MustCompile(`fs\.(?:String|Bool|Int|Uint64|Duration|Var)\([^"]*"([a-z0-9-]+)"`)
	realFlags := make(map[string]bool)
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(exploreGo), -1) {
		realFlags[m[1]] = true
	}
	argFlagRe := regexp.MustCompile(`ARGS\+=\("-([a-z0-9-]+)(?:=|")`)
	foundAny := false
	for _, m := range argFlagRe.FindAllStringSubmatch(text, -1) {
		foundAny = true
		if !realFlags[m[1]] {
			t.Errorf("action.yml passes unknown homun explore flag -%s", m[1])
		}
	}
	if !foundAny {
		t.Fatal("failed to locate ARGS+= flag wiring in action.yml")
	}

	// 4. Verify workflows also avoid unsafe ${{ inputs.* }} inside run blocks.
	wfDir := filepath.Join("..", "..", ".github", "workflows")
	entries, err := os.ReadDir(wfDir)
	if err != nil {
		t.Fatalf("read workflows dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		wfBytes, err := os.ReadFile(filepath.Join(wfDir, e.Name()))
		if err != nil {
			t.Fatalf("read workflow %s: %v", e.Name(), err)
		}
		wfLines := strings.Split(string(wfBytes), "\n")
		wfInRun := false
		wfIndent := 0
		for i, ln := range wfLines {
			trimmed := strings.TrimSpace(ln)
			indent := len(ln) - len(strings.TrimLeft(ln, " "))
			if wfInRun {
				if trimmed != "" && indent <= wfIndent {
					wfInRun = false
				} else if strings.Contains(ln, "${{") && strings.Contains(ln, "inputs.") {
					t.Errorf("%s:%d: unsafe direct ${{ inputs.* }} interpolation inside run block", e.Name(), i+1)
				}
			}
			if strings.HasPrefix(trimmed, "run: |") || strings.HasPrefix(trimmed, "run: >") {
				wfInRun = true
				wfIndent = indent
			}
		}
	}
}
