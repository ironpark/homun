package explore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func makeTestV1Token(propID string, vals []uint64) string {
	ph := propHash(propID)
	var payload []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, v := range vals {
		n := binary.PutUvarint(tmp[:], v)
		payload = append(payload, tmp[:n]...)
	}
	return fmt.Sprintf("v1:%08x:%d:%016x:%s", ph, len(vals), uint64(0x0123456789abcdef), hex.EncodeToString(payload))
}

func TestValidateAndNormalizeOptions(t *testing.T) {
	// Default mixed mode auto-enables cover when -inject is unset.
	_, cover, norm, err := validateAndNormalizeOptions(Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cover || norm.Mode != ModeMixed || norm.Rounds != defaultRounds || norm.FailOn != FailOnAny {
		t.Fatalf("unexpected normalized defaults: cover=%v opts=%+v", cover, norm)
	}

	// Explicit -cover=false with -mode=coverage is honored.
	_, cover, _, err = validateAndNormalizeOptions(Options{Mode: ModeCoverage, Cover: false, CoverSet: true})
	if err != nil || cover {
		t.Fatalf("expected -cover=false to be honored, got cover=%v err=%v", cover, err)
	}

	// -inject auto-enables overlay coverage in mixed mode and honors explicit -cover=false.
	inj, cover, _, err := validateAndNormalizeOptions(Options{Mode: ModeMixed, Inject: "sched"})
	if err != nil {
		t.Fatalf("unexpected error with -inject=sched: %v", err)
	}
	if !inj.enabled || !inj.injectSched || !cover {
		t.Fatalf("expected inject=sched with overlay cover=true in mixed mode, got inj=%+v cover=%v", inj, cover)
	}
	_, cover, _, err = validateAndNormalizeOptions(Options{Mode: ModeMixed, Inject: "sched", Cover: false, CoverSet: true})
	if err != nil || cover {
		t.Fatalf("expected -cover=false with -inject=sched to be honored, got cover=%v err=%v", cover, err)
	}

	// Explicit -cover=true with -inject selects overlay coverage.
	_, cover, _, err = validateAndNormalizeOptions(Options{Mode: ModeDefault, Inject: "sched", Cover: true, CoverSet: true})
	if err != nil || !cover {
		t.Fatalf("expected -cover=true with -inject to enable overlay coverage, got cover=%v err=%v", cover, err)
	}

	// -coverpkg with -inject is a hard error.
	if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "os", CoverPkg: "./..."}); err == nil {
		t.Fatalf("expected error for -coverpkg with -inject")
	}

	// GOFLAGS=-cover with -inject is a hard error.
	t.Setenv("GOFLAGS", "-cover")
	if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "sched"}); err == nil {
		t.Fatalf("expected error for GOFLAGS=-cover with -inject")
	}
	t.Setenv("GOFLAGS", "")

	// Invalid granularity or granularity without sched fails.
	if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "sched", InjectGranularity: "default"}); err == nil {
		t.Fatalf("expected error for -inject-granularity=default")
	}
	if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "os", InjectGranularity: "atomic"}); err == nil {
		t.Fatalf("expected error for -inject-granularity=atomic without sched")
	}
	if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "sched", InjectGranularity: "atomic"}); err != nil {
		t.Fatalf("expected -inject=sched -inject-granularity=atomic to succeed, got %v", err)
	}
}

func TestFindingStore_DedupShortlexRankingAndSafeTraceStaging(t *testing.T) {
	tmp := t.TempDir()
	traceDir := filepath.Join(tmp, "traces")
	stagingDir := filepath.Join(tmp, "staged")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(traceDir, "big.trace.json"), []byte(`{"schema":"homun.trace.v1","id":"big"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(traceDir, "small.trace.json"), []byte(`{"schema":"homun.trace.v1","id":"small"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newFindingStore(2, 1000, stagingDir)
	propID := "TestOrder"
	tokBig := makeTestV1Token(propID, []uint64{10, 20, 30})
	tokMid := makeTestV1Token(propID, []uint64{5, 9})
	tokSmall := makeTestV1Token(propID, []uint64{5, 2})
	tokWrongProp := makeTestV1Token("OtherProp", []uint64{0})

	// 1. Flaky candidate arrives first.
	if !store.AddRuntimeEvent("example.com/p", 1, ModeDefault, 11, runtimeEvent{
		Kind: "failure", PropID: propID, TestName: propID, FailureSig: "id=bug",
		ReplayToken: tokSmall, Flaky: true, Summary: "flaky",
	}, traceDir) {
		t.Fatalf("expected first event to be new")
	}

	// 2. Non-flaky larger token beats flaky smaller token.
	if store.AddRuntimeEvent("example.com/p", 2, ModeSwarm, 22, runtimeEvent{
		Kind: "failure", PropID: propID, TestName: propID, FailureSig: "id=bug",
		ReplayToken: tokBig, Summary: "big", TraceJSONFile: "big.trace.json",
	}, traceDir) {
		t.Fatalf("expected duplicate key not to report isNew")
	}

	// 3. Strictly shorter token beats longer token.
	store.AddRuntimeEvent("example.com/p", 3, ModeCoverage, 33, runtimeEvent{
		Kind: "failure", PropID: propID, TestName: propID, FailureSig: "id=bug",
		ReplayToken: tokMid, Summary: "mid", TraceJSONFile: "../escape.json", // unsafe basename must be ignored
	}, traceDir)

	// 4. Same length, smaller values wins shortlex AND promotes matching trace.
	store.AddRuntimeEvent("example.com/p", 4, ModeDefault, 44, runtimeEvent{
		Kind: "failure", PropID: propID, TestName: propID, FailureSig: "id=bug",
		ReplayToken: tokSmall, Summary: "small", TraceJSONFile: "small.trace.json",
	}, traceDir)

	// 5. Mismatched PropHash token must be rejected (treated as invalid, cannot beat valid winner).
	store.AddRuntimeEvent("example.com/p", 5, ModeDefault, 55, runtimeEvent{
		Kind: "failure", PropID: propID, TestName: propID, FailureSig: "id=bug",
		ReplayToken: tokWrongProp, Summary: "wrongprop",
	}, traceDir)

	// 6. Cap enforcement (maxFindings=2).
	store.AddSynthesized("example.com/p", 1, ModeDefault, 1, "test_failure", "TestB", "sigB", "b")
	store.AddSynthesized("example.com/p", 1, ModeDefault, 1, "test_failure", "TestC", "sigC", "c")
	if !store.Truncated() {
		t.Fatalf("expected store.Truncated() == true after 3rd unique key with maxFindings=2")
	}

	findings := store.SortedFindings()
	if len(findings) != 2 {
		t.Fatalf("expected 2 capped findings, got %d", len(findings))
	}
	var orderFinding *Finding
	for _, f := range findings {
		if f.PropID == propID {
			orderFinding = f
		}
	}
	if orderFinding == nil {
		t.Fatalf("missing finding for %s", propID)
	}
	if orderFinding.ReplayToken != tokSmall || orderFinding.Occurrences != 5 || orderFinding.Flaky {
		t.Fatalf("unexpected winner: tok=%q occ=%d flaky=%v", orderFinding.ReplayToken, orderFinding.Occurrences, orderFinding.Flaky)
	}
	if orderFinding.StagedTracePath == "" {
		t.Fatalf("expected staged trace path for small.trace.json")
	}
	stagedBytes, err := os.ReadFile(orderFinding.StagedTracePath)
	if err != nil || !strings.Contains(string(stagedBytes), `"small"`) {
		t.Fatalf("expected staged trace to contain small payload, got %q (err=%v)", string(stagedBytes), err)
	}
}

func TestParseTest2JSONStream_LeafRacePanicAndTimeout(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"run","Package":"example.com/p","Test":"TestParent"}`,
		`{"Action":"run","Package":"example.com/p","Test":"TestParent/ChildFail"}`,
		`{"Action":"output","Package":"example.com/p","Test":"TestParent/ChildFail","Output":"    foo_test.go:42: expected 1 got 2\n"}`,
		`{"Action":"fail","Package":"example.com/p","Test":"TestParent/ChildFail","Elapsed":0.01}`,
		`{"Action":"fail","Package":"example.com/p","Test":"TestParent","Elapsed":0.01}`,
		`{"Action":"run","Package":"example.com/p","Test":"TestRace"}`,
		`{"Action":"output","Package":"example.com/p","Test":"TestRace","Output":"WARNING: DATA RACE\n"}`,
		`{"Action":"output","Package":"example.com/p","Test":"TestRace","Output":"      /work/pkg/store.go:88 +0x40\n"}`,
		`{"Action":"fail","Package":"example.com/p","Test":"TestRace","Elapsed":0.02}`,
		`{"Action":"output","Package":"example.com/p","Output":"panic: test timed out after 1s\n"}`,
		`{"Action":"output","Package":"example.com/p","Output":"running tests:\n"}`,
		`{"Action":"output","Package":"example.com/p","Output":"\tTestHang (1s)\n"}`,
	}, "\n") + "\n"

	sum := parseTest2JSONStream(strings.NewReader(stream))
	if sum.totalTestsStarted() != 3 {
		t.Fatalf("expected 3 started tests, got %d", sum.totalTestsStarted())
	}
	leaves := sum.failedLeafTests()
	if len(leaves) != 2 {
		t.Fatalf("expected 2 leaf failures (excluding TestParent), got %d", len(leaves))
	}
	if leaves[0].Name != "TestParent/ChildFail" || leaves[0].FirstFailLoc != "foo_test.go:42" {
		t.Fatalf("unexpected leaf[0]: %+v", leaves[0])
	}
	if leaves[1].Name != "TestRace" || !leaves[1].HasRace || len(leaves[1].RaceFrames) != 1 || leaves[1].RaceFrames[0] != "store.go:88" {
		t.Fatalf("unexpected leaf[1]: %+v", leaves[1])
	}
	if !sum.HasTimeout || len(sum.RunningTests) != 1 || sum.RunningTests[0] != "TestHang" {
		t.Fatalf("unexpected timeout state: hasTimeout=%v running=%v", sum.HasTimeout, sum.RunningTests)
	}
}

func TestFormatReproduceCmdAndMarkdownEscaping(t *testing.T) {
	f := &Finding{
		ID:          "test_bug_deadbeef",
		Kind:        "failure",
		Package:     "example.com/app",
		PropID:      "Test<XSS>|Prop",
		TestName:    "TestSub/Case(1)",
		FailureSig:  "id=bug|1",
		Summary:     "<script>alert(1)</script>\nnext",
		ValidToken:  true,
		ReplayToken: makeTestV1Token("Test<XSS>|Prop", []uint64{1, 2}),
		Occurrences: 3,
		BestRound:   2,
		BestMode:    "swarm",
		BestSeed:    12345,
		BestSeedHex: formatSeedHex(12345),
	}
	opts := Options{
		Inject:            "sched,time",
		InjectDeps:        true,
		InjectGranularity: "atomic",
		Tags:              "integration",
		Race:              true,
	}
	cmd := FormatReproduceCmd(f, opts, []string{"example.com/app", "example.com/lib"}, "50000")
	for _, want := range []string{
		"HOMUN_MAX_DRAWS=50000",
		"HOMUN_REPLAY=",
		"homun test -inject=sched,time",
		"-inject-pkg=example.com/app,example.com/lib",
		"-inject-deps",
		"-inject-granularity=atomic",
		"-- -count=1 -tags=integration -race",
		`-run='^TestSub$/^Case\(1\)$'`,
		"example.com/app",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("reproduce cmd missing %q:\n%s", want, cmd)
		}
	}

	f.ReproduceCmd = cmd
	rep := &Report{
		Schema:           "homun.explore.v1",
		MasterSeed:       99,
		MasterSeedHex:    formatSeedHex(99),
		Mode:             "mixed",
		StopReason:       "rounds_completed",
		RoundsCompleted:  3,
		TotalRuns:        3,
		UniqueFindings:   1,
		NewFindings:      1,
		TotalOccurrences: 3,
		Findings:         []*Finding{f},
	}
	md := RenderMarkdown(rep, false)
	if strings.Contains(md, "<script>") {
		t.Fatalf("expected raw <script> to be escaped in Markdown:\n%s", md)
	}
	if !strings.Contains(md, "&lt;script&gt;") {
		t.Fatalf("expected escaped &lt;script&gt; in Markdown:\n%s", md)
	}
}

func TestPromoteCorpus_ConfinedAndSymlinkSafe(t *testing.T) {
	modRoot := t.TempDir()
	pkgDir := filepath.Join(modRoot, "pkg")
	outsideDir := t.TempDir()
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tok := makeTestV1Token("TestOk", []uint64{1, 2})
	fOk := &Finding{
		Kind:         "failure",
		Package:      "example.com/pkg",
		PropID:       "TestOk",
		ValidToken:   true,
		Verified:     true,
		ReplayToken:  tok,
		CorpusSubdir: "TestOk_12345678",
	}
	fCustom := &Finding{
		Kind:            "failure",
		Package:         "example.com/pkg",
		PropID:          "TestCustom",
		ValidToken:      true,
		Verified:        true,
		ReplayToken:     tok,
		CorpusSubdir:    "TestCustom_12345678",
		CustomCorpusDir: true,
	}
	fOutside := &Finding{
		Kind:         "failure",
		Package:      "example.com/other",
		PropID:       "TestOut",
		ValidToken:   true,
		Verified:     true,
		ReplayToken:  tok,
		CorpusSubdir: "TestOut_12345678",
	}

	warns := promoteCorpus(modRoot, map[string]string{
		"example.com/pkg":   pkgDir,
		"example.com/other": outsideDir,
	}, []*Finding{fOk, fCustom, fOutside})
	if fOk.CorpusSavedFile == "" {
		t.Fatalf("expected fOk to be promoted; warns=%v", warns)
	}
	sum := sha256.Sum256([]byte(tok))
	wantRel := "testdata/homun/TestOk_12345678/" + hex.EncodeToString(sum[:8]) + ".replay"
	if fOk.CorpusSavedFile != wantRel {
		t.Fatalf("expected %q, got %q", wantRel, fOk.CorpusSavedFile)
	}
	if fCustom.CorpusSavedFile != "" || fOutside.CorpusSavedFile != "" {
		t.Fatalf("expected custom/outside findings not to be promoted")
	}

	// Symlinked testdata/homun must be rejected cleanly.
	symPkg := filepath.Join(modRoot, "sympkg")
	if err := os.MkdirAll(filepath.Join(symPkg, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outsideDir, filepath.Join(symPkg, "testdata", "homun")); err != nil {
			t.Fatal(err)
		}
		fSym := &Finding{
			Kind:         "failure",
			Package:      "example.com/sympkg",
			PropID:       "TestSym",
			ValidToken:   true,
			Verified:     true,
			ReplayToken:  tok,
			CorpusSubdir: "TestSym_12345678",
		}
		symWarns := promoteCorpus(modRoot, map[string]string{"example.com/sympkg": symPkg}, []*Finding{fSym})
		if fSym.CorpusSavedFile != "" || len(symWarns) == 0 {
			t.Fatalf("expected symlinked testdata/homun to be rejected, got saved=%q warns=%v", fSym.CorpusSavedFile, symWarns)
		}
	}
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	// Walk up from os.Getwd() first so tests work reliably under GOFLAGS=-trimpath
	// where runtime.Caller(0) returns a trimmed module path rather than a filesystem path.
	if wd, err := os.Getwd(); err == nil {
		dir := wd
		for {
			if raw, rErr := os.ReadFile(filepath.Join(dir, "go.mod")); rErr == nil {
				if strings.Contains(string(raw), "module github.com/ironpark/homun\n") ||
					strings.Contains(string(raw), "module github.com/ironpark/homun\r\n") {
					return dir
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// cmd/homun/internal/explore/explore_test.go -> repo root (4 levels up)
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "..", ".."))
}

func writeTempGoModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := repoRootDir(t)
	dir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/exploree2e\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %s\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestExploreE2E_MultiRoundDedupVerifySummaryAndSaveCorpus(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"bug_test.go": `package exploree2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestPassProp(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		if x < 0 {
			ht.Fatalf("impossible")
		}
	}, homun.WithChecks(10))
}

func TestMultiBug(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 100))
		ht.AttachTraceJSON(func(title, replay, summary string) ([]byte, error) {
			return json.Marshal(map[string]any{
				"schema":  "homun.trace.v1",
				"kind":    "sched",
				"title":   title,
				"replay":  replay,
				"summary": summary,
			})
		})
		if x%2 == 0 && x >= 10 {
			ht.FailureID("even_bug")
			ht.Fatalf("even bug %d", x)
		}
		if x%2 == 1 && x >= 11 {
			ht.FailureID("odd_bug")
			ht.Fatalf("odd bug %d", x)
		}
	}, homun.WithChecks(60), homun.WithSaveCorpus(true))
}

// Verifies PID-scoped filtering: a passing parent test that spawns an expected-failure
// child process inheriting os.Environ() must NOT pollute the parent run's findings!
func TestExpectedFailureChild(t *testing.T) {
	if os.Getenv("RUN_CHILD_FAIL") == "1" {
		homun.Check(t, func(ht *homun.T) {
			ht.FailureID("child_only_bug")
			ht.Fatalf("expected child failure")
		}, homun.WithChecks(5))
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestExpectedFailureChild$")
	cmd.Env = append(os.Environ(), "RUN_CHILD_FAIL=1")
	if err := cmd.Run(); err == nil {
		t.Fatalf("expected child test to fail")
	}
}
`,
	})

	outDir := filepath.Join(t.TempDir(), "explore-out")
	ghSummary := filepath.Join(t.TempDir(), "gh-summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", ghSummary)

	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"./..."},
		Rounds:      3,
		Mode:        ModeMixed,
		Seed:        777,
		MaxFailures: 2,
		OutDir:      outDir,
		Summary:     "github",
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit code 1, got err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	// Verify HOMUN_SAVE_CORPUS=0 prevented WithSaveCorpus(true) from creating testdata/homun!
	if _, statErr := os.Stat(filepath.Join(modDir, "testdata", "homun")); !os.IsNotExist(statErr) {
		t.Fatalf("expected testdata/homun not to exist without -save-corpus")
	}

	if rep.RoundsCompleted != 3 || rep.TotalRuns != 3 || !rep.CoverEnabled {
		t.Fatalf("unexpected report counters: rounds=%d runs=%d cover=%v", rep.RoundsCompleted, rep.TotalRuns, rep.CoverEnabled)
	}
	if rep.UniqueFindings != 2 || rep.NewFindings != 2 || rep.KnownFindings != 0 {
		t.Fatalf("expected exactly 2 unique new findings (no child_only_bug!), got %+v", rep.Findings)
	}
	for _, f := range rep.Findings {
		if strings.Contains(f.FailureSig, "child_only_bug") {
			t.Fatalf("child subprocess event leaked into parent findings: %+v", f)
		}
		if !f.Verified {
			t.Fatalf("expected finding %s to be replay-verified", f.FailureSig)
		}
		if f.Occurrences != 3 {
			t.Fatalf("expected finding %s to be hit in all 3 rounds, got %d", f.FailureSig, f.Occurrences)
		}
		if f.ReplayFile == "" || f.TraceJSONFile == "" {
			t.Fatalf("expected replay and trace files for %s: %+v", f.FailureSig, f)
		}
		if _, err := os.Stat(filepath.Join(outDir, f.ReplayFile)); err != nil {
			t.Fatalf("missing replay artifact %s: %v", f.ReplayFile, err)
		}
		if _, err := os.Stat(filepath.Join(outDir, f.TraceJSONFile)); err != nil {
			t.Fatalf("missing trace artifact %s: %v", f.TraceJSONFile, err)
		}
	}

	// Verify report.json, report.md, and $GITHUB_STEP_SUMMARY.
	rawRep, err := os.ReadFile(filepath.Join(outDir, "report.json"))
	if err != nil {
		t.Fatalf("missing report.json: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(rawRep, &decoded); err != nil {
		t.Fatalf("invalid report.json: %v", err)
	}
	if decoded.Schema != "homun.explore.v1" || decoded.UniqueFindings != 2 {
		t.Fatalf("unexpected decoded report.json: %+v", decoded)
	}
	if _, err := os.Stat(filepath.Join(outDir, "report.md")); err != nil {
		t.Fatalf("missing report.md: %v", err)
	}
	ghRaw, err := os.ReadFile(ghSummary)
	if err != nil || !strings.Contains(string(ghRaw), "homun explore Report") {
		t.Fatalf("expected GITHUB_STEP_SUMMARY to be written, err=%v", err)
	}

	// Now run with -save-corpus and verify promotion + subsequent -fail-on=new (known corpus)!
	stdout.Reset()
	stderr.Reset()
	repSave, err := Run(context.Background(), Options{
		Dir:        modDir,
		Packages:   []string{"./..."},
		Rounds:     1,
		Mode:       ModeDefault,
		Seed:       777,
		RunPattern: "^TestMultiBug$",
		SaveCorpus: true,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 on save-corpus run, got %v", err)
	}
	promoted := 0
	for _, f := range repSave.Findings {
		if f.CorpusSavedFile != "" {
			promoted++
		}
	}
	if promoted == 0 {
		t.Fatalf("expected at least 1 finding promoted to testdata/homun, warns=%v", repSave.Warnings)
	}

	// Subsequent run hits Phase 0a known corpus entry: -fail-on=new exits 0, -fail-on=any exits 1!
	stdout.Reset()
	stderr.Reset()
	repNew, err := Run(context.Background(), Options{
		Dir:        modDir,
		Packages:   []string{"./..."},
		Rounds:     1,
		Mode:       ModeDefault,
		Seed:       777,
		RunPattern: "^TestMultiBug$",
		FailOn:     FailOnNew,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if err != nil {
		t.Fatalf("expected exit 0 with -fail-on=new when only known corpus entry fails, got %v (rep=%+v)", err, repNew)
	}
	if repNew.KnownFindings == 0 || repNew.NewFindings != 0 {
		t.Fatalf("expected known findings only, got new=%d known=%d", repNew.NewFindings, repNew.KnownFindings)
	}
}

func TestExploreE2E_InjectSched(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"counter.go": `package exploree2e

import "sync"

type Counter struct {
	mu sync.Mutex
	n  int
}

func (c *Counter) IncRacy() {
	c.mu.Lock()
	v := c.n
	c.mu.Unlock()
	c.mu.Lock()
	c.n = v + 1
	c.mu.Unlock()
}

func (c *Counter) Value() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
`,
		"counter_test.go": `package exploree2e

import (
	"context"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestCounterRacy(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var c Counter
		sched.Run(ht, sched.Config{}, func(_ context.Context) {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); c.IncRacy() }()
			go func() { defer wg.Done(); c.IncRacy() }()
			wg.Wait()
		})
		if c.Value() != 2 {
			ht.FailureID("lost_update")
			ht.Fatalf("lost update: got %d want 2", c.Value())
		}
	}, homun.WithChecks(20))
}
`,
	})

	outDir := filepath.Join(t.TempDir(), "inject-out")
	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./..."},
		Rounds:   2,
		Mode:     ModeMixed,
		Seed:     1234,
		Inject:   "sched",
		FailFast: true,
		OutDir:   outDir,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 finding lost_update under -inject=sched, got err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !rep.CoverEnabled || rep.CoverMode != "overlay" || rep.Inject == nil || !rep.Inject.OverlayCover {
		t.Fatalf("expected overlay coverage to be auto-enabled under -inject=sched in mixed mode, got cover=%v mode=%q inject=%+v",
			rep.CoverEnabled, rep.CoverMode, rep.Inject)
	}
	if rep.StopReason != "fail_fast" || rep.UniqueFindings != 1 {
		t.Fatalf("expected fail_fast with 1 finding, got stop=%s findings=%d", rep.StopReason, rep.UniqueFindings)
	}
	f := rep.Findings[0]
	if !f.Verified {
		t.Fatalf("expected -inject=sched finding to verify cleanly on replay")
	}
	if !strings.Contains(f.ReproduceCmd, "homun test -inject=sched -inject-pkg=example.com/exploree2e") {
		t.Fatalf("expected reproduce cmd to include homun test -inject=sched -inject-pkg, got:\n%s", f.ReproduceCmd)
	}
}

func TestExploreE2E_NonHomunFailuresTimeoutDurationAndNoMatch(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"misc_test.go": `package exploree2e

import (
	"testing"
	"time"
)

func TestPlainFail(t *testing.T) {
	t.Fatalf("plain assertion failed")
}

func TestSlowPass(t *testing.T) {
	time.Sleep(150 * time.Millisecond)
}

func TestTrueTimeout(t *testing.T) {
	time.Sleep(5 * time.Second)
}
`,
	})

	var stdout, stderr bytes.Buffer

	// 1. Plain non-homun test failure.
	rep1, err1 := Run(context.Background(), Options{
		Dir:        modDir,
		Packages:   []string{"./..."},
		Rounds:     1,
		Mode:       ModeDefault,
		RunPattern: "^TestPlainFail$",
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	var ee *ExitError
	if !errors.As(err1, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 for plain failure, got %v", err1)
	}
	if rep1.UniqueFindings != 1 || rep1.Findings[0].Kind != "test_failure" || !strings.HasPrefix(rep1.Findings[0].FailureSig, "test_failure(@misc_test.go:") {
		t.Fatalf("unexpected plain failure finding: %+v", rep1.Findings)
	}

	// 2. Genuine round timeout -> kind="timeout".
	stdout.Reset()
	stderr.Reset()
	rep2, err2 := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./..."},
		Rounds:       1,
		Mode:         ModeDefault,
		RunPattern:   "^TestTrueTimeout$",
		RoundTimeout: 700 * time.Millisecond,
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if !errors.As(err2, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 for genuine timeout, got %v", err2)
	}
	if rep2.UniqueFindings != 1 || rep2.Findings[0].Kind != "timeout" {
		t.Fatalf("expected 1 timeout finding, got %+v", rep2.Findings)
	}

	// 3. -duration cutoff mid-round must NOT manufacture a false timeout finding!
	stdout.Reset()
	stderr.Reset()
	rep3, err3 := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./..."},
		Duration:     250 * time.Millisecond,
		RoundTimeout: 30 * time.Second,
		Mode:         ModeDefault,
		RunPattern:   "^TestSlowPass$",
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if err3 != nil {
		t.Fatalf("expected exit 0 on duration expiry with 0 failures, got err=%v rep=%+v", err3, rep3)
	}
	if rep3.StopReason != "duration_elapsed" || rep3.UniqueFindings != 0 {
		t.Fatalf("expected duration_elapsed with 0 findings, got stop=%s findings=%+v", rep3.StopReason, rep3.Findings)
	}

	// 4. Zero matching tests -> exit 2!
	stdout.Reset()
	stderr.Reset()
	_, err4 := Run(context.Background(), Options{
		Dir:        modDir,
		Packages:   []string{"./..."},
		Rounds:     1,
		Mode:       ModeDefault,
		RunPattern: "^DoesNotMatchAnything$",
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if !errors.As(err4, &ee) || ee.Code != 2 {
		t.Fatalf("expected exit 2 when no tests match, got %v", err4)
	}
}

func TestExploreE2E_ReviewRegressions(t *testing.T) {
	// C1: Multi-package module with passing root and failing ./sub must compile & test ./sub!
	modDir := writeTempGoModule(t, map[string]string{
		"root_test.go": `package exploree2e

import "testing"

func TestRootPasses(t *testing.T) {}
`,
		"sub/sub_test.go": `package sub

import (
	"testing"
	"time"
)

func TestSubFailsQuickly(t *testing.T) {
	t.Log("benign log before fatal")
	t.Fatalf("sub package failure")
}

func TestSubSlowAfterFail(t *testing.T) {
	time.Sleep(3 * time.Second)
}
`,
		"testmain/main_test.go": `package testmain

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		os.Exit(1)
	}
	os.Exit(code)
}

func TestPassesInsideFailingTestMain(t *testing.T) {}
`,
		"initpanic/init_test.go": `package initpanic

import "testing"

func init() {
	panic("init boom")
}

func TestNeverReached(t *testing.T) {}
`,
	})

	var stdout, stderr bytes.Buffer
	var ee *ExitError

	// 1. C1 + H2: `./sub` fails TestSubFailsQuickly AND -duration cuts off TestSubSlowAfterFail;
	// the completed failure MUST be reported (exit 1) and must NOT be dropped!
	rep1, err1 := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./sub"},
		Duration:     1200 * time.Millisecond,
		RoundTimeout: 10 * time.Second,
		Mode:         ModeDefault,
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if !errors.As(err1, &ee) || ee.Code != 1 {
		t.Fatalf("C1/H2: expected exit 1 for ./sub completed failure under -duration, got err=%v rep=%+v", err1, rep1)
	}
	if rep1.UniqueFindings != 1 || rep1.Findings[0].Package != "example.com/exploree2e/sub" {
		t.Fatalf("C1/H2: expected finding in ./sub, got %+v", rep1.Findings)
	}
	// M14: summary must be from t.Fatalf (OutputType="error"), NOT from earlier t.Log!
	if !strings.Contains(rep1.Findings[0].Summary, "sub package failure") {
		t.Fatalf("M14: expected fatal summary, got %q", rep1.Findings[0].Summary)
	}

	// 2. H3: TestMain calling os.Exit(1) after passing m.Run() MUST be reported as exit 1!
	stdout.Reset()
	stderr.Reset()
	rep2, err2 := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./testmain"},
		Rounds:   1,
		Mode:     ModeDefault,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	if !errors.As(err2, &ee) || ee.Code != 1 || rep2.UniqueFindings != 1 {
		t.Fatalf("H3: expected exit 1 for TestMain os.Exit(1), got err=%v rep=%+v", err2, rep2)
	}

	// 3. M4: init() panic must report crash (exit 1), NOT "no tests matched" (exit 2)!
	stdout.Reset()
	stderr.Reset()
	rep3, err3 := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./initpanic"},
		Rounds:   1,
		Mode:     ModeDefault,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	if !errors.As(err3, &ee) || ee.Code != 1 || rep3.UniqueFindings != 1 || rep3.Findings[0].Kind != "crash" {
		t.Fatalf("M4: expected exit 1 crash for init() panic, got err=%v rep=%+v", err3, rep3)
	}

	// 4. M15: >2 KiB token reproduce_cmd with -out=<dir> must include <dir>/ prefix!
	longTok := makeTestV1Token("TestLong", make([]uint64, 1500))
	longF := &Finding{
		Kind:        "failure",
		Package:     "example.com/p",
		PropID:      "TestLong",
		TestName:    "TestLong",
		ValidToken:  true,
		ReplayToken: longTok,
		ReplayFile:  "findings/testlong.replay",
	}
	repro := FormatReproduceCmd(longF, Options{OutDir: "artifacts/nightly"}, nil, "")
	if !strings.Contains(repro, `$(cat artifacts/nightly/findings/testlong.replay)`) {
		t.Fatalf("M15: expected OutDir prefix in cat path, got:\n%s", repro)
	}
}

func TestValidateGOFLAGSQuotedAndTestCoverprofile(t *testing.T) {
	for _, gf := range []string{
		`'-cover'`,
		`"-overlay=x.json"`,
		`'-test.coverprofile=c.out'`,
		`-test.coverprofile=c.out`,
	} {
		t.Setenv("GOFLAGS", gf)
		if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "sched"}); err == nil {
			t.Errorf("GOFLAGS=%s: expected error with -inject=sched", gf)
		}
	}
	t.Setenv("GOFLAGS", "")
}

func TestReconcilePackageRound_PkgEventAfterKnownFailure(t *testing.T) {
	cases := []struct {
		name      string
		summary   pkgRunSummary
		timedOut  bool
		wantKind  string
		wantCount int
	}{
		{
			name: "package_timeout",
			summary: pkgRunSummary{
				Tests:        make(map[string]*testState),
				HasTimeout:   true,
				TimeoutLine:  "panic: test timed out after 1s",
				RunningTests: []string{"TestB"},
			},
			wantKind:  "timeout",
			wantCount: 2,
		},
		{
			name: "package_race",
			summary: pkgRunSummary{
				Tests:   make(map[string]*testState),
				HasRace: true,
			},
			wantKind:  "race",
			wantCount: 2,
		},
		{
			name: "package_panic",
			summary: pkgRunSummary{
				Tests:      make(map[string]*testState),
				HasPanic:   true,
				PanicFrame: "worker.go:42",
				PanicLine:  "panic: boom",
			},
			wantKind:  "crash",
			wantCount: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFindingStore(10, 1000, t.TempDir())
			var checks, discards int64
			res := pkgRoundResult{
				events: []runtimeEvent{
					{
						Kind:       "failure",
						PropID:     "TestA",
						TestName:   "TestA",
						FailureSig: "known_sig",
						Known:      true,
					},
				},
				summary:       &tc.summary,
				exitCode:      2,
				roundTimedOut: tc.timedOut,
			}
			rec := reconcilePackageRound(store, "example.com/p", 1, ModeDefault, 1, res, &checks, &discards)
			if !rec.addedNewNonKnown {
				t.Fatalf("expected addedNewNonKnown=true for %s when TestA was known", tc.name)
			}
			findings := store.SortedFindings()
			if len(findings) != tc.wantCount {
				t.Fatalf("got %d findings, want %d: %+v", len(findings), tc.wantCount, findings)
			}
			found := false
			for _, f := range findings {
				if f.Kind == tc.wantKind && !f.Known {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected new finding of kind %q, got %+v", tc.wantKind, findings)
			}
		})
	}
}

func TestRenderMarkdown_CodeFenceInjection(t *testing.T) {
	f := &Finding{
		ID:           "fence_test",
		Kind:         "test_failure",
		Package:      "example.com/app",
		PropID:       "TestFence",
		TestName:     "TestA\n```\n<script>",
		FailureSig:   "sig",
		ReproduceCmd: "go test -run='^TestA\n```\n<script>$' example.com/app",
		Occurrences:  1,
		BestRound:    1,
		BestMode:     "default",
		BestSeed:     1,
		BestSeedHex:  formatSeedHex(1),
	}
	rep := &Report{
		Schema:           "homun.explore.v1",
		MasterSeed:       1,
		MasterSeedHex:    formatSeedHex(1),
		Mode:             "default",
		StopReason:       "rounds_completed",
		UniqueFindings:   1,
		NewFindings:      1,
		TotalOccurrences: 1,
		Findings:         []*Finding{f},
	}
	md := RenderMarkdown(rep, false)
	if !strings.Contains(md, "\n````sh\n") || !strings.Contains(md, "\n````\n\n</details>") {
		t.Fatalf("expected 4-backtick fence to protect embedded triple backticks:\n%s", md)
	}
	// Ensure the embedded ```<script> remains strictly between the opening and closing ```` fences.
	start := strings.Index(md, "\n````sh\n")
	end := strings.Index(md[start+8:], "\n````\n")
	if start < 0 || end < 0 {
		t.Fatalf("could not locate outer 4-backtick fence bounds:\n%s", md)
	}
	inner := md[start+8 : start+8+end]
	if !strings.Contains(inner, "\n```\n<script>") {
		t.Fatalf("expected payload to remain intact inside fenced block, got:\n%s", inner)
	}
}

type oversizedThenTailReader struct {
	remaining int
	tail      []byte
	tailPos   int
}

func (r *oversizedThenTailReader) Read(p []byte) (int, error) {
	if r.remaining > 0 {
		n := min(len(p), r.remaining)
		for i := range n {
			p[i] = 'a'
		}
		r.remaining -= n
		return n, nil
	}
	if r.tailPos < len(r.tail) {
		n := copy(p, r.tail[r.tailPos:])
		r.tailPos += n
		return n, nil
	}
	return 0, io.EOF
}

func TestParseTest2JSONStream_BoundedLine(t *testing.T) {
	r := &oversizedThenTailReader{
		remaining: maxEventLineBytes + 1024,
		tail: []byte("\n" +
			`{"Action":"run","Package":"example.com/p","Test":"TestAfterHuge"}` + "\n" +
			`{"Action":"fail","Package":"example.com/p","Test":"TestAfterHuge","Elapsed":0.01}` + "\n"),
	}
	sum := parseTest2JSONStream(r)
	ts, ok := sum.Tests["TestAfterHuge"]
	if !ok || !ts.Started || !ts.Failed {
		t.Fatalf("expected TestAfterHuge to be parsed after oversized line, got %+v", sum.Tests)
	}
}

func TestExploreE2E_LeakedGrandchildDoesNotHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh background child")
	}
	modDir := writeTempGoModule(t, map[string]string{
		"child_test.go": `package exploree2e

import (
	"os"
	"os/exec"
	"testing"
)

func TestLeakedGrandchild(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 &")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start grandchild: %v", err)
	}
}
`,
	})
	var stdout, stderr bytes.Buffer
	start := time.Now()
	_, err := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"./..."},
		Rounds:       1,
		Mode:         ModeDefault,
		RoundTimeout: 5 * time.Second,
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if elapsed > 10*time.Second {
		t.Fatalf("expected leaked grandchild to be reaped promptly, took %s", elapsed)
	}
}

func TestExploreE2E_FailOnNewMaxFindingsSaturation(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"sat_test.go": `package exploree2e

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestA_Known1(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 5))
		ht.FailureID("known_1")
		ht.Fatalf("known 1")
	}, homun.WithChecks(5))
}

func TestB_Known2(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 5))
		ht.FailureID("known_2")
		ht.Fatalf("known 2")
	}, homun.WithChecks(5))
}

func TestZ_BrandNew(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 5))
		ht.FailureID("brand_new")
		ht.Fatalf("brand new")
	}, homun.WithChecks(5))
}
`,
	})

	// Seed corpus entries for TestA_Known1 and TestB_Known2 so they become known failures.
	var stdout, stderr bytes.Buffer
	seedRep, seedErr := Run(context.Background(), Options{
		Dir:        modDir,
		Packages:   []string{"."},
		RunPattern: "^(TestA_Known1|TestB_Known2)$",
		Rounds:     1,
		Mode:       ModeDefault,
		SaveCorpus: true,
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	var ee *ExitError
	if !errors.As(seedErr, &ee) || ee.Code != 1 || seedRep.UniqueFindings != 2 {
		t.Fatalf("seed run: err=%v rep=%+v", seedErr, seedRep)
	}
	for _, f := range seedRep.Findings {
		if !f.Verified || f.CorpusSavedFile == "" {
			t.Fatalf("expected corpus saved for %s, got %+v", f.PropID, f)
		}
	}

	// Case 1: Both TestA_Known1 and TestB_Known2 are known; MaxFindings=1 drops TestB_Known2 (known).
	// FailOnNew must exit 0, while FailOnAny must exit 1!
	stdout.Reset()
	stderr.Reset()
	repKnownNew, errKnownNew := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"."},
		RunPattern:  "^(TestA_Known1|TestB_Known2)$",
		Rounds:      1,
		Mode:        ModeDefault,
		MaxFindings: 1,
		FailOn:      FailOnNew,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	if errKnownNew != nil {
		t.Fatalf("FailOnNew with only known findings (and dropped known finding) should exit 0, got %v", errKnownNew)
	}
	if !repKnownNew.FindingsTruncated || repKnownNew.UniqueFindings != 1 || repKnownNew.KnownFindings != 1 || repKnownNew.NewFindings != 0 {
		t.Fatalf("unexpected report for known saturation: %+v", repKnownNew)
	}

	stdout.Reset()
	stderr.Reset()
	repKnownAny, errKnownAny := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"."},
		RunPattern:  "^(TestA_Known1|TestB_Known2)$",
		Rounds:      1,
		Mode:        ModeDefault,
		MaxFindings: 1,
		FailOn:      FailOnAny,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	if !errors.As(errKnownAny, &ee) || ee.Code != 1 {
		t.Fatalf("FailOnAny with known findings should exit 1, got err=%v rep=%+v", errKnownAny, repKnownAny)
	}

	// Case 2: TestA_Known1 fills the single slot (known), TestZ_BrandNew is dropped (new).
	// FailOnNew must STILL exit 1 because store.DroppedNew() > 0!
	stdout.Reset()
	stderr.Reset()
	repDroppedNew, errDroppedNew := Run(context.Background(), Options{
		Dir:         modDir,
		Packages:    []string{"."},
		RunPattern:  "^(TestA_Known1|TestZ_BrandNew)$",
		Rounds:      1,
		Mode:        ModeDefault,
		MaxFindings: 1,
		FailOn:      FailOnNew,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	if !errors.As(errDroppedNew, &ee) || ee.Code != 1 {
		t.Fatalf("FailOnNew when dropped finding is new must exit 1, got err=%v rep=%+v", errDroppedNew, repDroppedNew)
	}
	if !repDroppedNew.FindingsTruncated || repDroppedNew.UniqueFindings != 1 || repDroppedNew.NewFindings != 0 {
		t.Fatalf("expected TestA_Known1 kept and TestZ_BrandNew dropped, got %+v", repDroppedNew)
	}
}

func TestExploreE2E_MultiPackageDiscoveryReplayAndSorting(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"notests/lib.go": `package notests

func Helper() int { return 42 }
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
	})

	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./..."},
		Rounds:   2,
		Mode:     ModeDefault,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1, got err=%v rep=%+v", err, rep)
	}
	wantSkipped := []string{"example.com/exploree2e/notests"}
	wantPkgs := []string{"example.com/exploree2e/pkgA", "example.com/exploree2e/pkgB"}
	if strings.Join(rep.SkippedPackages, ",") != strings.Join(wantSkipped, ",") {
		t.Fatalf("SkippedPackages = %v, want %v", rep.SkippedPackages, wantSkipped)
	}
	if strings.Join(rep.Packages, ",") != strings.Join(wantPkgs, ",") {
		t.Fatalf("Packages = %v, want %v", rep.Packages, wantPkgs)
	}
	if rep.TotalRuns != 4 || rep.RoundsCompleted != 2 {
		t.Fatalf("expected TotalRuns=4 RoundsCompleted=2, got runs=%d rounds=%d", rep.TotalRuns, rep.RoundsCompleted)
	}
	if len(rep.Findings) != 2 {
		t.Fatalf("expected 2 findings, got %d: %+v", len(rep.Findings), rep.Findings)
	}
	if rep.Findings[0].Package != "example.com/exploree2e/pkgA" || rep.Findings[1].Package != "example.com/exploree2e/pkgB" {
		t.Fatalf("findings not sorted by package: %+v", rep.Findings)
	}
	for _, f := range rep.Findings {
		if !f.Verified || !f.ValidToken {
			t.Fatalf("expected per-package replay verification to succeed for %s, got %+v", f.Package, f)
		}
	}
}

func TestExploreE2E_VerifyReplayNegativeCases(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"neg_test.go": `package exploree2e

import (
	"os"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestFlakyPassOnReplay(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		if os.Getenv("HOMUN_REPLAY") == "" {
			ht.FailureID("flaky_sig")
			ht.Fatalf("fails only during explore")
		}
	}, homun.WithChecks(5))
}

func TestDifferentSigOnReplay(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		if os.Getenv("HOMUN_REPLAY") == "" {
			ht.FailureID("sig_explore")
			ht.Fatalf("explore failure")
		} else {
			ht.FailureID("sig_replay_other")
			ht.Fatalf("different failure on replay")
		}
	}, homun.WithChecks(5))
}

func TestTimeoutOnReplay(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		if os.Getenv("HOMUN_REPLAY") != "" {
			time.Sleep(5 * time.Second)
		}
		ht.FailureID("timeout_replay_sig")
		ht.Fatalf("fails quickly in explore")
	}, homun.WithChecks(5))
}
`,
	})

	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:          modDir,
		Packages:     []string{"."},
		Rounds:       1,
		Mode:         ModeDefault,
		RoundTimeout: 700 * time.Millisecond,
		SaveCorpus:   true,
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1, got err=%v rep=%+v", err, rep)
	}
	if len(rep.Findings) != 3 {
		t.Fatalf("expected 3 findings, got %d: %+v", len(rep.Findings), rep.Findings)
	}
	for _, f := range rep.Findings {
		if f.Verified {
			t.Fatalf("expected %s to fail replay verification (Verified=false), got Verified=true: %+v", f.PropID, f)
		}
		if f.CorpusSavedFile != "" {
			t.Fatalf("expected unverified %s to skip -save-corpus promotion, got %q", f.PropID, f.CorpusSavedFile)
		}
	}
}

func TestFormatReproduceCmdNonTokenAndShellQuote(t *testing.T) {
	// 1. Non-token ModeSwarm + Cover + CoverPkg + SkipPattern + Timeout + Workers + Checks + MaxFailures.
	fSwarm := &Finding{
		Kind:       "timeout",
		Package:    "example.com/app",
		PropID:     "<package>",
		TestName:   "",
		BestMode:   string(ModeSwarm),
		BestSeed:   777,
		ValidToken: false,
	}
	cmdSwarm := FormatReproduceCmd(fSwarm, Options{
		Checks:       250,
		Workers:      4,
		MaxFailures:  3,
		RoundTimeout: 5 * time.Second,
		Cover:        true,
		CoverPkg:     "./...",
		RunPattern:   "TestFoo",
		SkipPattern:  "TestSlow",
	}, nil, "")
	for _, want := range []string{
		"HOMUN_NO_CACHE=1",
		"HOMUN_SEED=777",
		"HOMUN_SWARM=1",
		"HOMUN_CHECKS=250",
		"HOMUN_WORKERS=4",
		"HOMUN_MAX_FAILURES=3",
		"-timeout=5s",
		"-cover",
		"-coverpkg=./...",
		"-run=TestFoo",
		"-skip=TestSlow",
	} {
		if !strings.Contains(cmdSwarm, want) {
			t.Fatalf("swarm reproduce cmd missing %q:\n%s", want, cmdSwarm)
		}
	}

	// 2. Non-token ModeCoverage MUST omit HOMUN_WORKERS even when opts.Workers > 0.
	fCov := &Finding{
		Kind:       "test_failure",
		Package:    "example.com/app",
		TestName:   "TestCov",
		BestMode:   string(ModeCoverage),
		BestSeed:   888,
		ValidToken: false,
	}
	cmdCov := FormatReproduceCmd(fCov, Options{
		Workers:     4,
		SkipPattern: "TestSkipIgnoredWhenTestNameSet",
	}, nil, "")
	if !strings.Contains(cmdCov, "HOMUN_COVERAGE_GUIDED=1") {
		t.Fatalf("coverage reproduce cmd missing HOMUN_COVERAGE_GUIDED=1:\n%s", cmdCov)
	}
	if strings.Contains(cmdCov, "HOMUN_WORKERS=") {
		t.Fatalf("coverage reproduce cmd must omit HOMUN_WORKERS:\n%s", cmdCov)
	}
	if strings.Contains(cmdCov, "-skip=") {
		t.Fatalf("reproduce cmd with explicit TestName must omit -skip:\n%s", cmdCov)
	}

	// 3. shellQuote edge cases.
	quoteCases := []struct{ in, want string }{
		{"", "''"},
		{"abc_123-./:@,=+Z", "abc_123-./:@,=+Z"},
		{"hello world", "'hello world'"},
		{"it's$bad;rm", `'it'\''s$bad;rm'`},
		{"line1\nline2", "'line1\nline2'"},
	}
	for _, tc := range quoteCases {
		if got := shellQuote(tc.in); got != tc.want {
			t.Fatalf("shellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWriteArtifactsSymlinkRefusalAndWriteSummary(t *testing.T) {
	rep := &Report{
		Schema:           "homun.explore.v1",
		MasterSeed:       1,
		MasterSeedHex:    formatSeedHex(1),
		Mode:             "default",
		StopReason:       "rounds_completed",
		UniqueFindings:   1,
		NewFindings:      1,
		TotalOccurrences: 1,
		Findings: []*Finding{{
			ID:           "f1",
			Kind:         "failure",
			Package:      "example.com/p",
			PropID:       "TestF1",
			FailureSig:   "sig",
			ValidToken:   true,
			ReplayToken:  makeTestV1Token("TestF1", []uint64{1}),
			ReproduceCmd: "go test example.com/p",
		}},
	}

	// 1. Refuse symlinked -out directory.
	realTarget := t.TempDir()
	symOut := filepath.Join(t.TempDir(), "out-link")
	if err := os.Symlink(realTarget, symOut); err == nil {
		if err := WriteArtifacts(symOut, rep, Options{}, nil, ""); err == nil {
			t.Fatal("expected WriteArtifacts to refuse symlink -out path")
		}
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}

	// 2. Refuse symlinked -out/findings directory.
	outDir := t.TempDir()
	symFindings := filepath.Join(outDir, "findings")
	if err := os.Symlink(realTarget, symFindings); err == nil {
		if err := WriteArtifacts(outDir, rep, Options{}, nil, ""); err == nil {
			t.Fatal("expected WriteArtifacts to refuse symlink -out/findings path")
		}
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}

	// 3. WriteSummary to a regular file.
	sumFile := filepath.Join(t.TempDir(), "sub", "summary.md")
	if err := WriteSummary(sumFile, "# Report\n", nil); err != nil {
		t.Fatalf("WriteSummary to file failed: %v", err)
	}
	gotSum, err := os.ReadFile(sumFile)
	if err != nil || string(gotSum) != "# Report\n" {
		t.Fatalf("summary file mismatch: %q err=%v", string(gotSum), err)
	}

	// 4. WriteSummary("github", ...) when GITHUB_STEP_SUMMARY is unset emits warning & returns nil.
	t.Setenv("GITHUB_STEP_SUMMARY", "")
	var stderr bytes.Buffer
	if err := WriteSummary("github", "# Report\n", &stderr); err != nil {
		t.Fatalf("WriteSummary(github) with unset env should return nil, got %v", err)
	}
	if !strings.Contains(stderr.String(), "GITHUB_STEP_SUMMARY is unset") {
		t.Fatalf("expected warning on stderr, got %q", stderr.String())
	}

	// 5. WriteSummary("", ...) is a no-op.
	if err := WriteSummary("", "# Report\n", &stderr); err != nil {
		t.Fatalf("WriteSummary empty target failed: %v", err)
	}
}

func TestValidateAndNormalizeOptionsEdgeCases(t *testing.T) {
	t.Setenv("GOFLAGS", "")

	badOpts := []struct {
		name string
		opts Options
	}{
		{"invalid_mode", Options{Mode: Mode("bogus")}},
		{"invalid_fail_on", Options{FailOn: FailOn("bogus")}},
		{"neg_duration", Options{Duration: -time.Second}},
		{"neg_rounds", Options{Rounds: -1}},
		{"neg_checks", Options{Checks: -1}},
		{"neg_workers", Options{Workers: -1}},
		{"dash_pkg", Options{Packages: []string{"-race"}}},
		{"coverpkg_without_cover_default_mode", Options{Mode: ModeDefault, CoverPkg: "./..."}},
		{"coverpkg_with_cover_false", Options{Mode: ModeMixed, CoverSet: true, Cover: false, CoverPkg: "./..."}},
		{"inject_deps_without_inject", Options{InjectDeps: true}},
		{"inject_pkg_without_inject", Options{InjectPkgs: []string{"./a"}}},
		{"inject_gran_without_inject", Options{InjectGranularity: "atomic"}},
		{"inject_unknown_target", Options{Inject: "os,bogus"}},
		{"inject_empty_commas", Options{Inject: " , , "}},
	}
	for _, tc := range badOpts {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := validateAndNormalizeOptions(tc.opts); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// GOFLAGS variants with -inject.
	for _, gf := range []string{"-covermode=atomic", "--cover", "-coverpkg=./...", "-coverprofile=c.out"} {
		t.Run("goflags_"+gf, func(t *testing.T) {
			t.Setenv("GOFLAGS", gf)
			if _, _, _, err := validateAndNormalizeOptions(Options{Inject: "os"}); err == nil {
				t.Fatalf("expected GOFLAGS=%q to be rejected with -inject", gf)
			}
		})
	}
	t.Setenv("GOFLAGS", "")

	// Cross-compile GOOS / GOARCH rejection.
	t.Run("cross_goos", func(t *testing.T) {
		otherOS := "linux"
		if runtime.GOOS == "linux" {
			otherOS = "darwin"
		}
		t.Setenv("GOOS", otherOS)
		if err := checkNativeExecutionTarget(); err == nil {
			t.Fatalf("expected error for GOOS=%s on host %s", otherOS, runtime.GOOS)
		}
	})
	t.Run("cross_goarch", func(t *testing.T) {
		otherArch := "arm64"
		if runtime.GOARCH == "arm64" {
			otherArch = "amd64"
		}
		t.Setenv("GOARCH", otherArch)
		if err := checkNativeExecutionTarget(); err == nil {
			t.Fatalf("expected error for GOARCH=%s on host %s", otherArch, runtime.GOARCH)
		}
	})
}

func TestPromoteCorpusRejections(t *testing.T) {
	// 1. Empty modRoot returns warning immediately.
	if warns := promoteCorpus("", nil, nil); len(warns) != 1 || !strings.Contains(warns[0], "main module root") {
		t.Fatalf("expected empty modRoot warning, got %v", warns)
	}

	modRoot := t.TempDir()
	pkgDir := filepath.Join(modRoot, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkgDirs := map[string]string{"example.com/pkg": pkgDir}
	tok := makeTestV1Token("TestRej", []uint64{1, 2})

	// Pre-create a symlink at the exact target .replay path for fSymTarget.
	sum := sha256.Sum256([]byte(tok))
	targetName := hex.EncodeToString(sum[:8]) + ".replay"
	symSubdir := "TestSymTarget_12345678"
	symPropDir := filepath.Join(pkgDir, "testdata", "homun", symSubdir)
	if err := os.MkdirAll(symPropDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "victim.replay")
	if err := os.WriteFile(outsideFile, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hasSymTarget := true
	if err := os.Symlink(outsideFile, filepath.Join(symPropDir, targetName)); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		hasSymTarget = false
	}

	findings := []*Finding{
		{Kind: "failure", Package: "example.com/pkg", PropID: "Dup", ValidToken: true, Verified: true, ReplayToken: tok, DuplicatePropID: true, CorpusSubdir: "Dup_12345678"},
		{Kind: "failure", Package: "example.com/pkg", PropID: "Flaky", ValidToken: true, Verified: true, ReplayToken: tok, Flaky: true, CorpusSubdir: "Flaky_12345678"},
		{Kind: "failure", Package: "example.com/pkg", PropID: "Also", ValidToken: true, Verified: true, ReplayToken: tok, AlsoFound: true, CorpusSubdir: "Also_12345678"},
		{Kind: "failure", Package: "example.com/pkg", PropID: "Unverified", ValidToken: true, Verified: false, ReplayToken: tok, CorpusSubdir: "Unver_12345678"},
		{Kind: "failure", Package: "example.com/pkg", PropID: "BadSubdir", ValidToken: true, Verified: true, ReplayToken: tok, CorpusSubdir: "bad subdir!"},
		{Kind: "failure", Package: "example.com/pkg", PropID: "LongSubdir", ValidToken: true, Verified: true, ReplayToken: tok, CorpusSubdir: strings.Repeat("a", 81)},
	}
	if hasSymTarget {
		findings = append(findings, &Finding{Kind: "failure", Package: "example.com/pkg", PropID: "SymTarget", ValidToken: true, Verified: true, ReplayToken: tok, CorpusSubdir: symSubdir})
	}

	warns := promoteCorpus(modRoot, pkgDirs, findings)
	for _, f := range findings {
		if f.CorpusSavedFile != "" {
			t.Fatalf("expected %s to be rejected from corpus promotion, got %q", f.PropID, f.CorpusSavedFile)
		}
	}
	joined := strings.Join(warns, "\n")
	for _, wantSub := range []string{
		"duplicate explicit WithPropID",
		"unsafe corpus_subdir",
		"refusing to overwrite non-regular or symlink corpus file",
	} {
		if !strings.Contains(joined, wantSub) {
			t.Fatalf("expected warning containing %q, got:\n%s", wantSub, joined)
		}
	}
	// Verify outside file was never overwritten.
	victimData, err := os.ReadFile(outsideFile)
	if err != nil || string(victimData) != "original\n" {
		t.Fatalf("symlink victim file modified: %q err=%v", string(victimData), err)
	}
}
