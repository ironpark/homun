package regexgen_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/regexgen"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
)

func re2PatternGen() homun.Gen[string] {
	literalRune := gen.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.*+?()[]{}^$|\\ "))
	escapedLiteral := literalRune.Map(func(r rune) string {
		return regexp.QuoteMeta(string(r))
	})

	safeClass := gen.OneOf(
		`[a-z]`,
		`[A-Z]`,
		`[0-9]`,
		`[a-z0-9]`,
		`[A-Za-z_]`,
		`[a-f0-9]`,
		`[aeiou]`,
		`[0-3x-z]`,
	)

	negatedClass := gen.OneOf(
		`[^0-9]`,
		`[^a-z]`,
		`[^A-Z]`,
		`[^a-zA-Z0-9]`,
		`[^\n]`,
	)

	dynamicRangeClass := homun.Custom(func(s *homun.Source) string {
		lo := s.Draw(gen.IntRange('a', 'z'))
		hi := s.Draw(gen.IntRange(lo, 'z'))
		neg := ""
		if s.DrawBool(0.3) {
			neg = "^"
		}
		return fmt.Sprintf("[%s%c-%c]", neg, rune(lo), rune(hi))
	})

	baseAtom := gen.OneOfGen(
		escapedLiteral,
		safeClass,
		negatedClass,
		dynamicRangeClass,
		gen.OneOf(`.`, `(?s:.)`),
	)

	quantifier := gen.OneOf(`?`, `+`, `{0,4}`, `{1,3}`, `{2}`, `{0,2}`)

	bodyGen := gen.Recursive(3, baseAtom, func(sub homun.Gen[string]) homun.Gen[string] {
		return gen.OneOfGen(
			// Bounded quantifier on grouped sub-expression.
			homun.Custom(func(s *homun.Source) string {
				inner := s.Draw(sub)
				q := s.Draw(quantifier)
				return "(?:" + inner + ")" + q
			}),
			// Alternation.
			homun.Custom(func(s *homun.Source) string {
				left := s.Draw(sub)
				right := s.Draw(sub)
				return "(?:" + left + "|" + right + ")"
			}),
			// Concatenation.
			homun.Custom(func(s *homun.Source) string {
				left := s.Draw(sub)
				right := s.Draw(sub)
				return left + right
			}),
			// Scoped case-insensitive group.
			sub.Map(func(inner string) string {
				return "(?i:" + inner + ")"
			}),
		)
	})

	return homun.Custom(func(s *homun.Source) string {
		var b strings.Builder
		if s.DrawBool(0.25) {
			b.WriteString("(?i)")
		}
		if s.DrawBool(0.4) {
			b.WriteByte('^')
		}
		b.WriteString(s.Draw(bodyGen))
		if s.DrawBool(0.4) {
			b.WriteByte('$')
		}
		return b.String()
	})
}

func TestRegexGenRandomRE2SoundnessPBT(t *testing.T) {
	patGen := re2PatternGen()
	zeroTape := make([]uint64, tape.DefaultMaxDraws)

	homun.Check(t, func(t *homun.T) {
		pat := t.Draw("pattern", patGen)
		seed := t.Draw("seed", gen.UintRange(uint64(1), uint64(1<<32)))

		re, err := regexp.Compile(pat)
		if err != nil {
			t.Fatalf("generated invalid RE2 pattern %q: %v", pat, err)
		}
		fullRe, err := regexp.Compile(`\A(?:` + pat + `)\z`)
		if err != nil {
			t.Fatalf("anchored RE2 compile failed for %q: %v", pat, err)
		}

		g := regexgen.Compile(pat)

		// 1. Drawn strings must ALWAYS match both re and full-anchored fullRe (or cleanly discard).
		res := homun.Run("regexgen_draw", func(ht *homun.T) {
			s := ht.Draw("s", g)
			if !re.MatchString(s) {
				ht.Fatalf("pattern %q emitted non-matching string %q", pat, s)
			}
			if !fullRe.MatchString(s) {
				ht.Fatalf("pattern %q emitted partial-only string %q (fails \\A(?:pat)\\z)", pat, s)
			}
		}, homun.WithChecks(8), homun.WithMaxDiscards(16), homun.WithSeed(seed), homun.WithNoCache())
		if !res.Passed && !strings.Contains(res.FailureReport, "gave up after") {
			t.Fatalf("soundness violation for pattern %q:\n%s", pat, res.FailureReport)
		}

		// 2. All-zero tape decoding must never panic: either emits a valid matching string or cleanly discards.
		var zeroOut string
		var drew bool
		zRes := testhook.EvalShrinkTape(func(ht *homun.T) {
			zeroOut = ht.Draw("s", g)
			drew = true
		}, zeroTape)
		switch zRes.Outcome {
		case tape.OutcomePass:
			if !drew {
				t.Fatalf("zero-tape pass did not draw for pattern %q", pat)
			}
			if !re.MatchString(zeroOut) || !fullRe.MatchString(zeroOut) {
				t.Fatalf("zero-tape for pattern %q emitted non-matching string %q", pat, zeroOut)
			}
		case tape.OutcomeDiscard:
			// Clean discard is allowed (e.g., unsatisfiable patterns).
		default:
			t.Fatalf("zero-tape for pattern %q failed unexpectedly: outcome=%s sig=%s", pat, zRes.Outcome, zRes.Sig)
		}
	}, homun.WithChecks(100), homun.WithNoCache())
}
