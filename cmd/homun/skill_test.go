package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestSkillIntegrity verifies that .agents/skills/homun stays concise, link-clean,
// and synchronized with public HOMUN_* environment variables and CLI flags.
func TestSkillIntegrity(t *testing.T) {
	skillDir := filepath.Join("..", "..", ".agents", "skills", "homun")
	skillMDPath := filepath.Join(skillDir, "SKILL.md")
	skillRaw, err := os.ReadFile(skillMDPath)
	if os.IsNotExist(err) {
		t.Skip("skipping skill integrity check outside repository checkout")
	}
	if err != nil {
		t.Fatalf("read SKILL.md: %v", err)
	}
	skillText := string(skillRaw)

	// 1. Progressive disclosure line budget: keep SKILL.md <= 100 lines.
	lines := strings.Split(strings.TrimRight(skillText, "\n"), "\n")
	if len(lines) > 100 {
		t.Errorf("SKILL.md has %d lines; keep <= 100 lines and move details to references/", len(lines))
	}

	// 2. Frontmatter name & key trigger terms in description.
	if !strings.HasPrefix(skillText, "---\n") {
		t.Fatalf("SKILL.md missing YAML frontmatter")
	}
	fmEnd := strings.Index(skillText[4:], "\n---\n")
	if fmEnd < 0 {
		t.Fatalf("SKILL.md unterminated YAML frontmatter")
	}
	fm := skillText[4 : 4+fmEnd]
	for _, want := range []string{
		"name: homun",
		"description:",
		"homun.Check",
		"WithWorkers",
		"sim.Network",
		"sched.Run",
		"homun test -inject",
		"github.com/ironpark/homun/spec",
		"homun ui",
		"HOMUN_TRACE_JSON",
		"rapid",
	} {
		if !strings.Contains(fm, want) {
			t.Errorf("SKILL.md frontmatter missing expected trigger %q", want)
		}
	}

	// 3. Verify all relative markdown links and ensure no orphaned reference files.
	refDir := filepath.Join(skillDir, "references")
	refEntries, err := os.ReadDir(refDir)
	if err != nil {
		t.Fatalf("read references dir: %v", err)
	}
	var allSkillFiles []string
	allSkillFiles = append(allSkillFiles, skillMDPath)
	expectedRefs := make(map[string]bool)
	for _, e := range refEntries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			allSkillFiles = append(allSkillFiles, filepath.Join(refDir, e.Name()))
			expectedRefs["references/"+e.Name()] = false
		}
	}

	fencedRe := regexp.MustCompile("(?s)```.*?```")
	inlineCodeRe := regexp.MustCompile("`[^`]+`")
	linkRe := regexp.MustCompile(`\[[^\]]+\]\(([^)]+)\)`)

	var combined strings.Builder
	for _, path := range allSkillFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		combined.WriteString(text)
		combined.WriteByte('\n')

		stripped := inlineCodeRe.ReplaceAllString(fencedRe.ReplaceAllString(text, ""), "")
		for _, m := range linkRe.FindAllStringSubmatch(stripped, -1) {
			link := strings.TrimSpace(m[1])
			if strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") ||
				strings.HasPrefix(link, "#") || strings.HasPrefix(link, "mailto:") {
				continue
			}
			target, _, _ := strings.Cut(link, "#")
			if target == "" {
				continue
			}
			if path == skillMDPath {
				if _, tracked := expectedRefs[target]; tracked {
					expectedRefs[target] = true
				}
			}
			resolved := filepath.Join(filepath.Dir(path), target)
			if _, statErr := os.Stat(resolved); statErr != nil {
				t.Errorf("%s: broken relative link %q (%v)", path, link, statErr)
			}
		}
	}
	for ref, linked := range expectedRefs {
		if !linked {
			t.Errorf("orphaned reference file %q is not linked from SKILL.md", ref)
		}
	}
	allSkillText := combined.String()

	// 4. Verify every public HOMUN_* env var in root homun runtime files is documented in the skill.
	internalEnvs := map[string]bool{
		"HOMUN_REPLAY_EVENTS":       true,
		"HOMUN_REPLAY_TRACE":        true,
		"HOMUN_REPLAY_LOCAL_PKG":    true,
		"HOMUN_CORPUS_PRUNE_REPORT": true,
		"HOMUN_CORPUS_PRUNE_EVENTS": true,
		"HOMUN_EXPLORE_EVENTS":      true,
	}
	envRe := regexp.MustCompile(`(?:os\.Getenv|parseEnvPositiveInt|applyEnvBoolOverride|resolveArtifactPath\([^,]+,\s*)\("(HOMUN_[A-Z0-9_]+)"`)
	seenEnvs := make(map[string]bool)
	for _, rootFile := range []string{"homun.go", "options.go", "replay.go", "report.go"} {
		src, err := os.ReadFile(filepath.Join("..", "..", rootFile))
		if err != nil {
			t.Fatalf("read ../../%s: %v", rootFile, err)
		}
		for _, m := range envRe.FindAllStringSubmatch(string(src), -1) {
			env := m[1]
			if internalEnvs[env] || seenEnvs[env] {
				continue
			}
			seenEnvs[env] = true
			if !strings.Contains(allSkillText, env) {
				t.Errorf("public env var %s in %s is missing from .agents/skills/homun/", env, rootFile)
			}
		}
	}

	// 5. Verify CLI subcommands and real homun gen / homun ui flags stay in sync.
	mainGo, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	uiGo, err := os.ReadFile("ui.go")
	if err != nil {
		t.Fatalf("read ui.go: %v", err)
	}

	flagDeclRe := regexp.MustCompile(`fs\.(?:String|Bool|Int|Uint64|Duration|Var)\([^"]*"([a-z0-9-]+)"`)
	genFlags := make(map[string]bool)
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(mainGo), -1) {
		genFlags[m[1]] = true
	}
	for f := range genFlags {
		if !strings.Contains(allSkillText, "-"+f) {
			t.Errorf("homun gen flag -%s from main.go is missing from .agents/skills/homun/", f)
		}
	}

	uiFlags := make(map[string]bool)
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(uiGo), -1) {
		uiFlags[m[1]] = true
	}
	// Ensure any `homun ui ... -flag` invocation in the skill only uses real ui.go flags.
	uiCmdRe := regexp.MustCompile(`homun ui([^\n` + "`" + `|)]*)`)
	uiFlagUseRe := regexp.MustCompile(`(?:^|[\s\[])-([a-z][a-z0-9-]*)`)
	for _, m := range uiCmdRe.FindAllStringSubmatch(allSkillText, -1) {
		for _, fm := range uiFlagUseRe.FindAllStringSubmatch(m[1], -1) {
			if !uiFlags[fm[1]] {
				t.Errorf("skill references unknown `homun ui` flag -%s (valid: %v)", fm[1], sortedKeys(uiFlags))
			}
		}
	}

	// 6. Verify homun test flags from test.go stay documented in the skill.
	testGo, err := os.ReadFile("test.go")
	if err != nil {
		t.Fatalf("read test.go: %v", err)
	}
	testFlagCaseRe := regexp.MustCompile(`case\s+"([a-z][a-z0-9-]*)"\s*:`)
	for _, m := range testFlagCaseRe.FindAllStringSubmatch(string(testGo), -1) {
		flagName := m[1]
		switch flagName {
		case "os", "time", "sched", "net", "rand", "all":
			continue // -inject target values, not CLI flags
		}
		if !strings.Contains(allSkillText, "-"+flagName) {
			t.Errorf("homun test flag -%s from test.go is missing from .agents/skills/homun/", flagName)
		}
	}

	// 7. Verify exported spec marker functions from spec/spec.go stay documented in the skill.
	specGo, err := os.ReadFile(filepath.Join("..", "..", "spec", "spec.go"))
	if err != nil {
		t.Fatalf("read ../../spec/spec.go: %v", err)
	}
	specFuncRe := regexp.MustCompile(`(?m)^func (?:\([^)]+\) )?([A-Z][A-Za-z0-9_]*)[\[(]`)
	for _, m := range specFuncRe.FindAllStringSubmatch(string(specGo), -1) {
		fnName := m[1]
		if !strings.Contains(allSkillText, fnName) {
			t.Errorf("exported spec helper %s from spec/spec.go is missing from .agents/skills/homun/", fnName)
		}
	}
	// 8. Verify homun explore flags from explore.go stay documented in the skill.
	exploreGo, err := os.ReadFile("explore.go")
	if err != nil {
		t.Fatalf("read explore.go: %v", err)
	}
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(exploreGo), -1) {
		f := m[1]
		if !strings.Contains(allSkillText, "-"+f) {
			t.Errorf("homun explore flag -%s from explore.go is missing from .agents/skills/homun/", f)
		}
	}
	// 9. Verify homun svg flags from svg.go stay documented in the skill.
	svgGo, err := os.ReadFile("svg.go")
	if err != nil {
		t.Fatalf("read svg.go: %v", err)
	}
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(svgGo), -1) {
		f := m[1]
		if !strings.Contains(allSkillText, "-"+f) {
			t.Errorf("homun svg flag -%s from svg.go is missing from .agents/skills/homun/", f)
		}
	}
	// 10. Verify homun replay flags from replay.go stay documented in the skill.
	replayGo, err := os.ReadFile("replay.go")
	if err != nil {
		t.Fatalf("read replay.go: %v", err)
	}
	for _, m := range flagDeclRe.FindAllStringSubmatch(string(replayGo), -1) {
		f := m[1]
		if !strings.Contains(allSkillText, "-"+f) {
			t.Errorf("homun replay flag -%s from replay.go is missing from .agents/skills/homun/", f)
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
