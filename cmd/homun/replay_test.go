package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplayInspectSnippetAndSafety(t *testing.T) {
	// Token with 3 choices: [1, 2, 128] -> varints 01, 02, 80 01.
	tok := "v1:A1B2C3D4:3:0123456789ABCDEF:01028001"

	// 1. Inline token inspect
	var out bytes.Buffer
	if err := runReplay([]string{tok}, &out); err != nil {
		t.Fatalf("runReplay inline failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"source:     inline token",
		"version:    v1",
		"prop_hash:  a1b2c3d4",
		"choices:    3",
		"schema:     0123456789abcdef",
		"values:     [1, 2, 128]",
		"token:      " + tok,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("inline inspect missing %q:\n%s", want, got)
		}
	}

	// 2. Preview -limit truncation
	out.Reset()
	if err := runReplay([]string{"-limit=2", tok}, &out); err != nil {
		t.Fatalf("runReplay -limit=2 failed: %v", err)
	}
	if !strings.Contains(out.String(), "values:     [1, 2] ... (+1 more)") {
		t.Fatalf("unexpected -limit=2 output:\n%s", out.String())
	}

	// 3. Regular .replay file inspect
	dir := t.TempDir()
	replayFile := filepath.Join(dir, "case.replay")
	if err := os.WriteFile(replayFile, []byte(tok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runReplay([]string{replayFile}, &out); err != nil {
		t.Fatalf("runReplay file failed: %v", err)
	}
	if !strings.Contains(out.String(), "source:     "+replayFile) || !strings.Contains(out.String(), "values:     [1, 2, 128]") {
		t.Fatalf("unexpected file inspect output:\n%s", out.String())
	}

	// 4. Symlink refusal
	sym := filepath.Join(dir, "link.replay")
	if err := os.Symlink(replayFile, sym); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := runReplay([]string{sym}, &out); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got err=%v", err)
	}

	// 5. Snippet generation
	out.Reset()
	if err := runReplay([]string{"-snippet=TestSortRegression", replayFile}, &out); err != nil {
		t.Fatalf("runReplay -snippet failed: %v", err)
	}
	snippet := out.String()
	if !strings.Contains(snippet, "func TestSortRegression(t *testing.T) {") ||
		!strings.Contains(snippet, "homun.Replay(t, \""+tok+"\", myProperty, homun.WithIgnorePropHash())") {
		t.Fatalf("unexpected snippet:\n%s", snippet)
	}

	// 6. Invalid -snippet names and mutually exclusive flags
	for _, bad := range []string{"NotATest", "Testbad", "Test Foo", "123"} {
		if err := runReplay([]string{"-snippet=" + bad, tok}, &out); err == nil {
			t.Fatalf("expected -snippet=%q to fail", bad)
		}
	}
	if err := runReplay([]string{"-snippet=TestOk", "-run=TestOk", tok}, &out); err == nil {
		t.Fatal("expected mutually exclusive -snippet and -run to fail")
	}
	if err := runReplay([]string{"-run=TestOk", "-pkg=-race", tok}, &out); err == nil {
		t.Fatal("expected invalid -pkg starting with '-' to fail")
	}

	// 7. Corrupt payload rejection
	for _, badTok := range []string{
		"v2:a1b2c3d4:1:0123456789abcdef:01",
		"v1:a1b2c3d4:2:0123456789abcdef:01",   // truncated
		"v1:a1b2c3d4:1:0123456789abcdef:80",   // bad varint
		"v1:a1b2c3d4:0:0123456789abcdef:01",   // trailing bytes
		"v1:a1b2c3d4:1:0123456789abcdef:zzzz", // bad hex
	} {
		if err := runReplay([]string{badTok}, &out); err == nil {
			t.Fatalf("expected corrupt token %q to fail", badTok)
		}
	}

	// 8. Large (>100k choices) token inspects cleanly (Astra S2).
	bigCount := 100001
	bigPayload := strings.Repeat("00", bigCount)
	bigTok := "v1:a1b2c3d4:100001:0123456789abcdef:" + bigPayload
	out.Reset()
	if err := runReplay([]string{"-limit=3", bigTok}, &out); err != nil {
		t.Fatalf("expected 100001-choice token inspect to succeed, got %v", err)
	}
	if !strings.Contains(out.String(), "choices:    100001") || !strings.Contains(out.String(), "(+99998 more)") {
		t.Fatalf("unexpected large token inspect output:\n%s", out.String())
	}

	// 9. Trailing flags produce a helpful flag-order hint (Opus S6).
	if err := runReplay([]string{tok, "-snippet=TestFoo"}, &out); err == nil || !strings.Contains(err.Error(), "must appear before") {
		t.Fatalf("expected flag-order hint error, got %v", err)
	}
}

func TestReplayRunIsolatesEnvAndDetectsNoTests(t *testing.T) {
	// Regression (Astra M2 + Astra S3 + Opus S5):
	//  - Inherited HOMUN_CORPUS_PRUNE=dry-run and HOMUN_CHECKS=10 must NOT hijack `homun replay -run`.
	//  - Non-matching -run pattern must return an error instead of silent exit 0.
	rootMod, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	goMod := "module example.com/replayfx\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => " + filepath.ToSlash(rootMod) + "\n"
	testSrc := `package replayfx

import (
	"os"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestReplayTarget(t *testing.T) {
	if os.Getenv("HOMUN_CORPUS_PRUNE") != "" {
		t.Fatalf("HOMUN_CORPUS_PRUNE leaked into replay -run: %q", os.Getenv("HOMUN_CORPUS_PRUNE"))
	}
	calls := 0
	homun.Check(t, func(ht *homun.T) {
		calls++
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	if calls != 1 {
		t.Fatalf("expected strict single replay run (calls=1), got calls=%d", calls)
	}
}

func TestNormalPass(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
}

func TestHardcodedReplay(t *testing.T) {
	// Explicit homun.Replay with a DIFFERENT payload sharing the same prop_hash as TestReplayTarget.
	homun.Replay(t, os.Getenv("OTHER_TOKEN"), func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithIgnorePropHash())
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "replay_fx_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// Obtain exact valid token from a helper test in the fixture module itself.
	genTokTest := `package replayfx

import (
	"fmt"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestMakeToken(t *testing.T) {
	res := homun.Run("TestReplayTarget", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
		ht.Fatalf("boom")
	}, homun.WithChecks(1), homun.WithSeed(1))
	fmt.Printf("TOKEN=%s\n", res.Replay)
}
`
	if err := os.WriteFile(filepath.Join(dir, "make_tok_test.go"), []byte(genTokTest), 0o644); err != nil {
		t.Fatal(err)
	}
	// Add a sibling package with NO test files (`[no test files]`) to verify default `-pkg=./...`
	// succeeds when the target property actually executes its strict replay (Astra M2 + Opus M1).
	emptyPkgDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyPkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyPkgDir, "empty.go"), []byte("package empty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Obtain exact valid token from the fixture module itself.
	tokCmd := exec.Command("go", "test", "-count=1", "-v", "-run=^TestMakeToken$", ".")
	tokOut, err := tokCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run TestMakeToken: %v\n%s", err, string(tokOut))
	}
	var realTok string
	for line := range strings.SplitSeq(string(tokOut), "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "TOKEN="); ok {
			realTok = strings.TrimSpace(after)
			break
		}
	}
	if !strings.HasPrefix(realTok, "v1:") {
		t.Fatalf("failed to capture real token from output:\n%s", string(tokOut))
	}

	// Pollute parent env with HOMUN_CORPUS_PRUNE=dry-run and HOMUN_CHECKS=20, and run with
	// default `-pkg=./...` (which includes `empty` with `[no test files]`).
	t.Setenv("HOMUN_CORPUS_PRUNE", "dry-run")
	t.Setenv("HOMUN_CHECKS", "20")

	var runOut bytes.Buffer
	if err := runReplay([]string{"-run=^TestReplayTarget$", realTok}, &runOut); err != nil {
		t.Fatalf("runReplay -run failed under HOMUN_CORPUS_PRUNE=dry-run with multi-pkg ./...: %v\n%s", err, runOut.String())
	}

	// Mismatched PropHash against an existing passing test MUST fail loudly (Astra M1).
	runOut.Reset()
	wrongHashTok := "v1:deadbeef:0:0000000000000000:"
	if err := runReplay([]string{"-run=^TestNormalPass$", "-pkg=.", wrongHashTok}, &runOut); err == nil || !strings.Contains(err.Error(), "no property consumed replay prop_hash") {
		t.Fatalf("expected mismatched prop_hash error, got err=%v\n%s", err, runOut.String())
	}

	// Explicit hardcoded homun.Replay with the SAME PropHash but different token payload
	// MUST NOT satisfy `homun replay -run` (Astra M1 + Fable S3).
	t.Setenv("OTHER_TOKEN", realTok)
	altTok := strings.TrimSuffix(realTok, "00") + "01"
	if altTok == realTok {
		altTok = realTok[:len(realTok)-2] + "02"
	}
	runOut.Reset()
	if err := runReplay([]string{"-run=^TestHardcodedReplay$", "-pkg=.", altTok}, &runOut); err == nil || !strings.Contains(err.Error(), "no property consumed replay prop_hash") {
		t.Fatalf("expected explicit homun.Replay with different token not to satisfy replay -run, got err=%v\n%s", err, runOut.String())
	}

	// Non-existent test name MUST return an explicit error (not exit 0).
	runOut.Reset()
	if err := runReplay([]string{"-run=^TestDoesNotExistAtAll$", "-pkg=.", realTok}, &runOut); err == nil || !strings.Contains(err.Error(), "matched no tests") {
		t.Fatalf("expected matched no tests error, got err=%v\n%s", err, runOut.String())
	}
}

func TestResolvedVersionFallback(t *testing.T) {
	v := resolvedVersion()
	if strings.TrimSpace(v) == "" {
		t.Fatal("resolvedVersion() returned empty string")
	}
}

func TestRunReplayEmitGo_PropertyAndStateful(t *testing.T) {
	// Flag validation checks.
	var errOut bytes.Buffer
	if err := runReplay([]string{"-emit-go=TestRepro", "v1:deadbeef:0:0000000000000000:"}, &errOut); err == nil || !strings.Contains(err.Error(), "requires -run") {
		t.Fatalf("expected -emit-go without -run error, got %v", err)
	}
	if err := runReplay([]string{"-out=/tmp/x.go", "v1:deadbeef:0:0000000000000000:"}, &errOut); err == nil || !strings.Contains(err.Error(), "-out requires -emit-go") {
		t.Fatalf("expected -out without -emit-go error, got %v", err)
	}

	rootMod, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	goMod := "module example.com/emitfx\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => " + filepath.ToSlash(rootMod) + "\n"
	testSrc := `package emitfx

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type Order struct {
	ID   int
	Note string
}

func TestEmitProp(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		ord := ht.Draw("order-1", homun.Custom(func(s *homun.Source) Order {
			return Order{
				ID:   s.Draw(gen.IntRange(1, 50)),
				Note: s.Draw(gen.StringAlphaNum(1, 6)),
			}
		}))
		_ = ht.Draw("type", gen.IntRange(0, 5))
		_ = ht.Draw("t", gen.Bool())
		_ = ht.Draw("order-1", gen.IntRange(0, 3))
		if ord.ID >= 10 {
			ht.Fatalf("bad order id=%d", ord.ID)
		}
	}, homun.WithChecks(50), homun.WithSeed(7), homun.WithNoCache())
}

func TestEmitStateful(t *testing.T) {
	type box struct{ n int }
	cfg := stateful.Config[*box, int]{
		MaxSteps: 8,
		NewSUT:   func() *box { return &box{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*box, int]{
			stateful.StaticRule("Add", 1, gen.IntRange(1, 10),
				func(b *box, v int) int { b.n += v; return b.n },
				func(m *int, v int, _ int) error { *m += v; return nil },
			),
		},
		CheckInvariant: func(b *box, _ int) error {
			if b.n >= 5 {
				return errors.New("exceeded 5")
			}
			return nil
		},
	}
	stateful.Run(t, cfg, homun.WithChecks(50), homun.WithSeed(3), homun.WithNoCache())
}

func TestCaptureTokens(t *testing.T) {
	rProp := homun.Run("TestEmitProp", func(ht *homun.T) {
		ord := ht.Draw("order-1", homun.Custom(func(s *homun.Source) Order {
			return Order{
				ID:   s.Draw(gen.IntRange(1, 50)),
				Note: s.Draw(gen.StringAlphaNum(1, 6)),
			}
		}))
		_ = ht.Draw("type", gen.IntRange(0, 5))
		_ = ht.Draw("t", gen.Bool())
		_ = ht.Draw("order-1", gen.IntRange(0, 3))
		if ord.ID >= 10 {
			ht.Fatalf("bad order id=%d", ord.ID)
		}
	}, homun.WithChecks(50), homun.WithSeed(7))
	fmt.Printf("PROP_TOK=%s\n", rProp.Replay)

	type box struct{ n int }
	cfg := stateful.Config[*box, int]{
		MaxSteps: 8,
		NewSUT:   func() *box { return &box{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*box, int]{
			stateful.StaticRule("Add", 1, gen.IntRange(1, 10),
				func(b *box, v int) int { b.n += v; return b.n },
				func(m *int, v int, _ int) error { *m += v; return nil },
			),
		},
		CheckInvariant: func(b *box, _ int) error {
			if b.n >= 5 {
				return errors.New("exceeded 5")
			}
			return nil
		},
	}
	rState := homun.Run("TestEmitStateful", stateful.Property(cfg), homun.WithChecks(50), homun.WithSeed(3))
	fmt.Printf("STATE_TOK=%s\n", rState.Replay)
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "emit_fx_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	tokOut, err := exec.Command("go", "test", "-count=1", "-v", "-run=^TestCaptureTokens$", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("TestCaptureTokens failed: %v\n%s", err, string(tokOut))
	}
	var propTok, stateTok string
	for line := range strings.SplitSeq(string(tokOut), "\n") {
		s := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(s, "PROP_TOK="); ok {
			propTok = strings.TrimSpace(after)
		}
		if after, ok := strings.CutPrefix(s, "STATE_TOK="); ok {
			stateTok = strings.TrimSpace(after)
		}
	}
	if !strings.HasPrefix(propTok, "v1:") || !strings.HasPrefix(stateTok, "v1:") {
		t.Fatalf("failed to capture tokens:\n%s", string(tokOut))
	}

	// 1. Property reproducer emitted to stdout using default -pkg=./... (must still strip local pkg!).
	var propOut bytes.Buffer
	if err := runReplay([]string{"-emit-go=TestOrderRepro", "-run=^TestEmitProp$", propTok}, &propOut); err != nil {
		t.Fatalf("runReplay -emit-go (prop) failed: %v", err)
	}
	gotProp := propOut.String()
	if strings.Contains(gotProp, "github.com/ironpark/homun") {
		t.Fatalf("emitted standalone reproducer must not reference homun imports:\n%s", gotProp)
	}
	for _, want := range []string{"func TestOrderRepro(t *testing.T)", "order_1 := Order{ID: 10", "v_type :=", "t2 :=", "order_12 :="} {
		if !strings.Contains(gotProp, want) {
			t.Fatalf("emitted property reproducer missing %q:\n%s", want, gotProp)
		}
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "repro_test.go", "package emitfx\nimport \"testing\"\n"+gotProp, parser.ParseComments); err != nil {
		t.Fatalf("emitted property reproducer failed go/parser: %v\n%s", err, gotProp)
	}

	// 2. Stateful reproducer written via -out: emits a complete compilable Go test file (package + import).
	outFile := filepath.Join(dir, "repro_stateful_test.go")
	var stateOut bytes.Buffer
	if err := runReplay([]string{"-emit-go=TestBoxRepro", "-run=^TestEmitStateful$", "-out=" + outFile, stateTok}, &stateOut); err != nil {
		t.Fatalf("runReplay -emit-go (stateful) failed: %v", err)
	}
	rawFile, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read -out file: %v", err)
	}
	gotState := string(rawFile)
	for _, want := range []string{"package emitfx", `"testing"`, "func TestBoxRepro(t *testing.T)", "Executed stateful sequence", "Add("} {
		if !strings.Contains(gotState, want) {
			t.Fatalf("expected %q in emitted -out reproducer:\n%s", want, gotState)
		}
	}
	if _, err := parser.ParseFile(token.NewFileSet(), outFile, gotState, parser.ParseComments); err != nil {
		t.Fatalf("emitted -out stateful reproducer failed go/parser: %v\n%s", err, gotState)
	}
	// Verify the emitted -out file actually compiles and runs via `go test`!
	if compileOut, err := exec.Command("go", "test", "-count=1", "-run=^TestBoxRepro$", ".").CombinedOutput(); err != nil {
		t.Fatalf("emitted -out reproducer failed `go test`: %v\n%s", err, string(compileOut))
	}
}
