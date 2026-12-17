package regexgen_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/regexgen"
)

func TestRegexGenMatchSoundnessAndEdgeClasses(t *testing.T) {
	// 1. Valid patterns with word boundaries and surrogate-crossing classes must ONLY emit matches.
	for _, pat := range []string{
		`^\b[!a]$`,
		`[\x{D7FF}-\x{E000}]`,
		`^[a-z]{0,50}$`,
		`^[a-z]{10,20}$`,
		`^(?i)abc$`,
	} {
		re := regexp.MustCompile(pat)
		g := regexgen.Compile(pat)
		homun.Check(t, func(t *homun.T) {
			s := t.Draw("s", g)
			if !re.MatchString(s) {
				t.Fatalf("pattern %q emitted non-matching %q", pat, s)
			}
		}, homun.WithChecks(60), homun.WithSeed(1), homun.WithNoCache())
	}

	// 2. Unsatisfiable patterns (empty class, surrogate-only, impossible assertions) must discard,
	//    NEVER return a non-matching string!
	for _, pat := range []string{
		`[^\s\S]`,
		`[\x{D800}-\x{DFFF}]`,
		`^a\bb$`,
		`(?m)^a$^b$`,
	} {
		g := regexgen.Compile(pat)
		res := homun.Run("unsat", func(t *homun.T) {
			s := t.Draw("s", g)
			t.Fatalf("unsatisfiable pattern %q must never emit %q", pat, s)
		}, homun.WithChecks(10), homun.WithMaxDiscards(20), homun.WithSeed(1))
		if res.Passed || !strings.Contains(res.FailureReport, "gave up after") {
			t.Fatalf("pattern %q: expected discard give-up, got passed=%v report=%s", pat, res.Passed, res.FailureReport)
		}
	}

	// 3. Regression for Fable S3: removing Simplify() restores rich [a-z]{0,50} length distribution!
	maxLen := 0
	homun.Check(t, func(t *homun.T) {
		s := t.Draw("s", regexgen.Compile(`^[a-z]{0,50}$`))
		if len(s) > maxLen {
			maxLen = len(s)
		}
	}, homun.WithChecks(100), homun.WithSeed(7), homun.WithNoCache(), homun.WithWorkers(1))
	if maxLen < 25 {
		t.Fatalf("[a-z]{0,50} max length was only %d (want >= 25 after removing Simplify)", maxLen)
	}

	// 4. Shrink test verifies exact "b" counterexample.
	res := homun.Run("regex_shrink_b", func(t *homun.T) {
		s := t.Draw("s", regexgen.Compile(`^[a-z]+$`))
		if strings.ContainsRune(s, 'b') {
			t.Fatalf("found b: %q", s)
		}
	}, homun.WithChecks(300), homun.WithSeed(5))
	if res.Passed || !strings.Contains(res.FailureReport, `s = "b"`) {
		t.Fatalf("expected exact shrink to \"b\", got:\n%s", res.FailureReport)
	}

	// 5. Regression (Opus S2): anchored full-string validation prevents x\by|x from emitting "xy".
	rAnc := homun.Run("regex_anchored", func(t *homun.T) {
		s := t.Draw("s", regexgen.Compile(`x\by|x`))
		if s != "x" {
			t.Fatalf("anchored regex `x\\by|x` emitted non-matching string %q", s)
		}
	}, homun.WithChecks(200), homun.WithSeed(1))
	if !rAnc.Passed {
		t.Fatalf("anchored regexgen failed:\n%s", rAnc.FailureReport)
	}
}
