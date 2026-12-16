package homun_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

func sharedDecodeBuggyProp(ht *homun.T) {
	x := ht.Draw("x", gen.IntRange(0, 100))
	if x >= 20 {
		ht.Fatalf("fuzz decode bug at %d", x)
	}
}

func sharedDecodeFixedProp(ht *homun.T) {
	_ = ht.Draw("x", gen.IntRange(0, 100))
}

// FuzzCorpusSaveSubprocess is a subprocess target driven by TestFuzzCorpusSaveAndCheckReplay.
// Under normal `go test ./...` (when HOMUN_FUZZ_CORPUS_SUBPROC is unset), it returns cleanly.
func FuzzCorpusSaveSubprocess(f *testing.F) {
	mode := os.Getenv("HOMUN_FUZZ_CORPUS_SUBPROC")
	if mode == "" {
		homun.Fuzz(f, sharedDecodeFixedProp)
		return
	}
	corpusDir := os.Getenv("HOMUN_FUZZ_CORPUS_DIR")

	switch mode {
	case "fail_shrink_save":
		f.Add([]byte{80})
		homun.Fuzz(f, sharedDecodeBuggyProp,
			homun.WithPropID("shared_decode"),
			homun.WithCorpusDir(corpusDir),
		)

	case "replaying_divergent":
		f.Add([]byte{80})
		homun.Fuzz(f, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			if !ht.Replaying() && x >= 20 {
				ht.Fatalf("fuzz-only bug at %d", x)
			}
		}, homun.WithPropID("replaying_divergent"), homun.WithCorpusDir(corpusDir))

	case "replay_verify_pass":
		// Fails in ModeFuzz (call 1) and ModeShrink Step 0 initCheck (call 2, with
		// MaxShrinks=1 so shrink terminates as ShrinkBudgetExhausted != ShrinkFlaky),
		// then passes during strict ModeReplay pre-save verification (call 3).
		f.Add([]byte{80})
		var calls atomic.Int64
		homun.Fuzz(f, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			if x >= 20 && calls.Add(1) <= 2 {
				ht.Fatalf("transient bug at %d", x)
			}
		}, homun.WithPropID("replay_verify_pass"), homun.WithCorpusDir(corpusDir), homun.WithMaxShrinks(1))

	case "replay_verify_sig_mismatch":
		// Fails in ModeFuzz (call 1) and ModeShrink Step 0 (call 2) with FailureID "sig_a",
		// then fails with a different FailureID "sig_b" on strict ModeReplay verification (call 3).
		f.Add([]byte{80})
		var calls atomic.Int64
		homun.Fuzz(f, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			if x >= 20 {
				if calls.Add(1) <= 2 {
					ht.FailureID("sig_a")
					ht.Fatalf("bug a at %d", x)
				}
				ht.FailureID("sig_b")
				ht.Fatalf("bug b at %d", x)
			}
		}, homun.WithPropID("replay_verify_sig_mismatch"), homun.WithCorpusDir(corpusDir), homun.WithMaxShrinks(1))
	}
}

// FuzzCheckfalse is a subprocess target used to verify that `-fuzz=false` (a valid Go fuzz
// regex matching this target's name) is treated as active fuzzing, never shrinking or saving.
func FuzzCheckfalse(f *testing.F) {
	if os.Getenv("HOMUN_FUZZ_CORPUS_SUBPROC") != "fuzz_regex_false" {
		homun.Fuzz(f, sharedDecodeFixedProp)
		return
	}
	corpusDir := os.Getenv("HOMUN_FUZZ_CORPUS_DIR")
	f.Add([]byte{80})
	homun.Fuzz(f, sharedDecodeBuggyProp,
		homun.WithPropID("shared_decode_false"),
		homun.WithCorpusDir(corpusDir),
	)
}

func TestFuzzCorpusSaveAndCheckReplay(t *testing.T) {
	if os.Getenv("HOMUN_FUZZ_CORPUS_SUBPROC") != "" {
		return
	}
	if mode := os.Getenv("HOMUN_FUZZ_CHECK_SUBPROC"); mode != "" {
		corpusDir := os.Getenv("HOMUN_FUZZ_CORPUS_DIR")
		switch mode {
		case "check_buggy":
			homun.Check(t, sharedDecodeBuggyProp,
				homun.WithPropID("shared_decode"),
				homun.WithCorpusDir(corpusDir),
				homun.WithChecks(1),
				homun.WithSeed(1),
				homun.WithNoCache(),
			)
		case "check_fixed":
			homun.Check(t, sharedDecodeFixedProp,
				homun.WithPropID("shared_decode"),
				homun.WithCorpusDir(corpusDir),
				homun.WithChecks(5),
				homun.WithSeed(1),
				homun.WithNoCache(),
			)
		}
		return
	}

	runFuzzSub := func(mode, corpusDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^FuzzCorpusSaveSubprocess$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_FUZZ_CORPUS_SUBPROC=" + mode,
			"HOMUN_FUZZ_CORPUS_DIR=" + corpusDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	runCheckSub := func(mode, corpusDir string, extraEnv ...string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFuzzCorpusSaveAndCheckReplay$", "-test.v")
		cmd.Env = sanitizedSubprocessEnv(append([]string{
			"HOMUN_FUZZ_CHECK_SUBPROC=" + mode,
			"HOMUN_FUZZ_CORPUS_DIR=" + corpusDir,
		}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	listReplays := func(dir string) []string {
		var files []string
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".replay") {
				files = append(files, p)
			}
			return nil
		})
		return files
	}

	// 1. Default plain `go test` run (no HOMUN_SAVE_CORPUS) shrinks to x=20 and writes 0 corpus files.
	corpusDir := t.TempDir()
	outDefault, errDefault := runFuzzSub("fail_shrink_save", corpusDir, "CI=")
	if errDefault == nil {
		t.Fatalf("expected failing fuzz seed to fail")
	}
	if !strings.Contains(outDefault, "fuzz decode bug at 20") {
		t.Fatalf("expected failing fuzz seed to shrink to 20, got:\n%s", outDefault)
	}
	if got := listReplays(corpusDir); len(got) != 0 {
		t.Fatalf("default Fuzz run must not write corpus files, got %v", got)
	}

	// 2. CI=true disables saving even when HOMUN_SAVE_CORPUS=1 is set.
	outCI, errCI := runFuzzSub("fail_shrink_save", corpusDir, "HOMUN_SAVE_CORPUS=1", "CI=true")
	if errCI == nil {
		t.Fatalf("expected failing fuzz seed in CI to fail")
	}
	if got := listReplays(corpusDir); len(got) != 0 {
		t.Fatalf("CI=true must disable Fuzz corpus saving, got %v:\n%s", got, outCI)
	}

	// 3. Plain `go test` with HOMUN_SAVE_CORPUS=1 and CI=false shrinks and saves a valid v1: .replay file.
	outSave, errSave := runFuzzSub("fail_shrink_save", corpusDir, "HOMUN_SAVE_CORPUS=1", "CI=false")
	if errSave == nil {
		t.Fatalf("expected failing fuzz seed to fail")
	}
	if !strings.Contains(outSave, "homun: saved regression corpus entry to ") ||
		!strings.Contains(outSave, "fuzz decode bug at 20") {
		t.Fatalf("expected saved corpus log and shrunk failure at 20, got:\n%s", outSave)
	}
	saved := listReplays(corpusDir)
	if len(saved) != 1 {
		t.Fatalf("expected exactly 1 saved .replay file, got %d (%v):\n%s", len(saved), saved, outSave)
	}
	rawBytes, err := os.ReadFile(saved[0])
	if err != nil {
		t.Fatalf("failed to read saved corpus file: %v", err)
	}
	savedReplay := strings.TrimSpace(string(rawBytes))
	if !strings.HasPrefix(savedReplay, "v1:") {
		t.Fatalf("expected v1: replay token, got %q", savedReplay)
	}
	rd, err := tape.DecodeReplay(savedReplay, tape.DefaultMaxDraws)
	if err != nil {
		t.Fatalf("saved replay failed to decode: %v", err)
	}
	if rd.PropHash != tape.PropHash("shared_decode") {
		t.Fatalf("saved replay PropHash=%08x, want %08x for shared_decode", rd.PropHash, tape.PropHash("shared_decode"))
	}

	// 4. Shared WithPropID("shared_decode"): homun.Check automatically loads and replays the
	//    Fuzz-saved .replay file as an immediate regression failure.
	outCheckBuggy, errCheckBuggy := runCheckSub("check_buggy", corpusDir)
	if errCheckBuggy == nil {
		t.Fatalf("expected Check to fail on Fuzz-saved regression corpus entry")
	}
	if !strings.Contains(outCheckBuggy, "regression corpus entry failed") ||
		!strings.Contains(outCheckBuggy, "fuzz decode bug at 20") {
		t.Fatalf("expected Check regression corpus replay failure at 20, got:\n%s", outCheckBuggy)
	}

	// Strict homun.Replay on the fixed property passes with matching WithPropID("shared_decode"),
	// and Check on the fixed property passes while preserving the saved corpus file.
	homun.Replay(t, savedReplay, sharedDecodeFixedProp, homun.WithPropID("shared_decode"))
	if outCheckFixed, errCheckFixed := runCheckSub("check_fixed", corpusDir); errCheckFixed != nil {
		t.Fatalf("expected fixed Check to pass with saved corpus, err=%v:\n%s", errCheckFixed, outCheckFixed)
	}
	if len(listReplays(corpusDir)) != 1 {
		t.Fatalf("expected saved corpus file to be preserved after fixed Check")
	}

	// 5. t.Replaying()-divergent property skips saving cleanly (fails in Fuzz, writes 0 corpus files).
	divergentDir := t.TempDir()
	outDiv, errDiv := runFuzzSub("replaying_divergent", divergentDir, "HOMUN_SAVE_CORPUS=1", "CI=")
	if errDiv == nil {
		t.Fatalf("expected replaying_divergent Fuzz seed to fail")
	}
	if got := listReplays(divergentDir); len(got) != 0 {
		t.Fatalf("replaying_divergent property must not save corpus entry, got %v:\n%s", got, outDiv)
	}

	// 6. Strict ModeReplay pre-save verification skips saving and logs a clear note when
	//    ModeReplay does not reproduce the shrunk failure (outcome pass or signature mismatch).
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"replay_verify_pass", "skipping corpus save"},
		{"replay_verify_sig_mismatch", "skipping corpus save"},
	} {
		dir := t.TempDir()
		outV, errV := runFuzzSub(tc.mode, dir, "HOMUN_SAVE_CORPUS=1", "CI=")
		if errV == nil {
			t.Fatalf("%s: expected Fuzz seed to fail", tc.mode)
		}
		if !strings.Contains(outV, tc.want) {
			t.Fatalf("%s: expected %q in output, got:\n%s", tc.mode, tc.want, outV)
		}
		if got := listReplays(dir); len(got) != 0 {
			t.Fatalf("%s: expected 0 saved corpus files when ModeReplay verification fails, got %v", tc.mode, got)
		}
	}

	// 7. Active fuzzing (-test.fuzz=...) must NEVER shrink or save corpus entries.
	activeFuzzCorpusDir := t.TempDir()
	activeFuzzWorkDir := t.TempDir()
	cmdFuzz := exec.Command(os.Args[0],
		"-test.run=^$",
		"-test.fuzz=^FuzzCorpusSaveSubprocess$",
		"-test.fuzztime=1x",
		"-test.fuzzcachedir="+t.TempDir(),
		"-test.v",
	)
	cmdFuzz.Dir = activeFuzzWorkDir
	cmdFuzz.Env = sanitizedSubprocessEnv(
		"HOMUN_FUZZ_CORPUS_SUBPROC=fail_shrink_save",
		"HOMUN_FUZZ_CORPUS_DIR="+activeFuzzCorpusDir,
		"HOMUN_SAVE_CORPUS=1",
		"CI=",
	)
	outActive, errActive := cmdFuzz.CombinedOutput()
	if errActive == nil {
		t.Fatalf("expected active fuzzing run to fail on failing seed")
	}
	if !strings.Contains(string(outActive), "fuzz decode bug at 80") {
		t.Fatalf("expected active fuzzing to report unshrunk seed failure (80), got:\n%s", string(outActive))
	}
	if got := listReplays(activeFuzzCorpusDir); len(got) != 0 {
		t.Fatalf("active fuzzing must NEVER save homun corpus entries, got %v:\n%s", got, string(outActive))
	}

	// 8. Regression (Astra M5): `-test.fuzz=false` is a valid regex matching FuzzCheckfalse
	//    and MUST still be treated as active fuzzing (no shrinking, no corpus saving).
	falseFuzzCorpusDir := t.TempDir()
	falseFuzzWorkDir := t.TempDir()
	cmdFalseFuzz := exec.Command(os.Args[0],
		"-test.run=^$",
		"-test.fuzz=false",
		"-test.parallel=1",
		"-test.fuzztime=1x",
		"-test.fuzzcachedir="+t.TempDir(),
		"-test.v",
	)
	cmdFalseFuzz.Dir = falseFuzzWorkDir
	cmdFalseFuzz.Env = sanitizedSubprocessEnv(
		"HOMUN_FUZZ_CORPUS_SUBPROC=fuzz_regex_false",
		"HOMUN_FUZZ_CORPUS_DIR="+falseFuzzCorpusDir,
		"HOMUN_SAVE_CORPUS=1",
		"CI=false",
	)
	outFalseFuzz, errFalseFuzz := cmdFalseFuzz.CombinedOutput()
	if errFalseFuzz == nil {
		t.Fatalf("expected active -fuzz=false run to fail on failing seed")
	}
	if !strings.Contains(string(outFalseFuzz), "fuzz decode bug at 80") {
		t.Fatalf("expected -fuzz=false to report unshrunk seed failure (80), got:\n%s", string(outFalseFuzz))
	}
	if got := listReplays(falseFuzzCorpusDir); len(got) != 0 {
		t.Fatalf("-fuzz=false active fuzzing must NEVER save corpus entries, got %v:\n%s", got, string(outFalseFuzz))
	}
}
