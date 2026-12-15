// Package regexgen generates strings matching a Go regexp/syntax AST using homun.Source.
//
// Properties:
//   - 100% Go standard library (regexp + regexp/syntax).
//   - Does NOT call syntax.Regexp.Simplify() so finite counted repeats like {0,50}
//     preserve Source.Repeat frames and rich length distributions.
//   - Splits character classes to valid Unicode scalar values (excluding UTF-16 surrogates)
//     and validates every emitted string with regexp.MatchString so unsatisfiable or
//     context-dependent assertions never return a non-matching string.
package regexgen

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"

	"github.com/ironpark/homun"
)

const (
	defaultMaxUnboundedRepeat = 16
	maxRegexMatchRetries      = 16
	defaultASCIIStart         = 'a'
	defaultASCIIEnd           = 'z'
)

// Compile parses pattern using syntax.Perl and returns a homun.Gen[string] guaranteed
// to emit only strings whose entire content matches pattern (`\A(?:pattern)\z`).
// Panics if pattern is not a valid Go regular expression.
func Compile(pattern string) homun.Gen[string] {
	if _, err := regexp.Compile(pattern); err != nil {
		panic(fmt.Sprintf("gen.StringRegex: invalid regexp %q: %v", pattern, err))
	}
	fullMatcher, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
	if err != nil {
		panic(fmt.Sprintf("gen.StringRegex: compile anchored regexp %q: %v", pattern, err))
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		panic(fmt.Sprintf("gen.StringRegex: parse regexp %q: %v", pattern, err))
	}
	return homun.Custom(func(s *homun.Source) string {
		for range maxRegexMatchRetries {
			var b strings.Builder
			emit(s, re, &b)
			out := b.String()
			if fullMatcher.MatchString(out) {
				return out
			}
		}
		s.Assume(false)
		return ""
	})
}

func emit(s *homun.Source, re *syntax.Regexp, b *strings.Builder) {
	switch re.Op {
	case syntax.OpNoMatch:
		s.Assume(false)
	case syntax.OpEmptyMatch,
		syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		// Zero-width assertions emit no characters; validated by matcher.MatchString at top level.
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			b.WriteRune(r)
		}
	case syntax.OpCharClass:
		r, ok := drawFromClass(s, re.Rune)
		if !ok {
			s.Assume(false)
		}
		b.WriteRune(r)
	case syntax.OpAnyCharNotNL:
		b.WriteRune(drawPrintable(s, false))
	case syntax.OpAnyChar:
		b.WriteRune(drawPrintable(s, true))
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			emit(s, re.Sub[0], b)
		}
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			emit(s, sub, b)
		}
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return
		}
		idx := s.DrawUint64(uint64(len(re.Sub) - 1))
		emit(s, re.Sub[idx], b)
	case syntax.OpQuest:
		if len(re.Sub) == 0 {
			return
		}
		s.Repeat(0, 1, func(_ int) bool {
			emit(s, re.Sub[0], b)
			return true
		})
	case syntax.OpStar:
		if len(re.Sub) == 0 {
			return
		}
		s.Repeat(0, defaultMaxUnboundedRepeat, func(_ int) bool {
			emit(s, re.Sub[0], b)
			return true
		})
	case syntax.OpPlus:
		if len(re.Sub) == 0 {
			return
		}
		s.Repeat(1, defaultMaxUnboundedRepeat, func(_ int) bool {
			emit(s, re.Sub[0], b)
			return true
		})
	case syntax.OpRepeat:
		if len(re.Sub) == 0 {
			return
		}
		minR := re.Min
		maxR := re.Max
		if maxR < 0 {
			maxR = minR + defaultMaxUnboundedRepeat
		}
		if maxR < minR {
			maxR = minR
		}
		s.Repeat(minR, maxR, func(_ int) bool {
			emit(s, re.Sub[0], b)
			return true
		})
	}
}

type runeRange struct {
	lo rune
	hi rune
}

// validScalarRanges filters syntax.Regexp.Rune pairs into valid Unicode scalar intervals,
// excluding UTF-16 surrogates [0xD800, 0xDFFF] so WriteRune never emits U+FFFD outside the class.
func validScalarRanges(pairs []rune) []runeRange {
	const (
		surrLo = 0xD800
		surrHi = 0xDFFF
		maxUni = 0x10FFFF
	)
	var out []runeRange
	for i := 0; i+1 < len(pairs); i += 2 {
		lo, hi := pairs[i], pairs[i+1]
		if lo < 0 {
			lo = 0
		}
		if hi > maxUni {
			hi = maxUni
		}
		if hi < lo {
			continue
		}
		// Keep huge negated ASCII-including classes compact while preserving explicit non-ASCII classes.
		if lo <= 0x7E && hi > 0x7E && (hi-lo) > 1024 {
			hi = 0x7E
		}
		// Split around surrogate hole [0xD800, 0xDFFF].
		if hi < surrLo || lo > surrHi {
			out = append(out, runeRange{lo: lo, hi: hi})
			continue
		}
		if lo < surrLo {
			out = append(out, runeRange{lo: lo, hi: surrLo - 1})
		}
		if hi > surrHi {
			out = append(out, runeRange{lo: surrHi + 1, hi: hi})
		}
	}
	return out
}

func drawFromClass(s *homun.Source, pairs []rune) (rune, bool) {
	ranges := validScalarRanges(pairs)
	if len(ranges) == 0 {
		return 0, false
	}
	var total uint64
	for _, r := range ranges {
		total += uint64(r.hi-r.lo) + 1
	}
	if total == 0 {
		return 0, false
	}
	pick := s.DrawBiasedUint64(total-1, 0.1)
	var acc uint64
	for _, r := range ranges {
		width := uint64(r.hi-r.lo) + 1
		if pick < acc+width {
			return r.lo + rune(pick-acc), true
		}
		acc += width
	}
	return ranges[0].lo, true
}

func drawPrintable(s *homun.Source, allowNL bool) rune {
	const (
		lowCount = defaultASCIIEnd - defaultASCIIStart + 1
		allCount = 126 - 32 + 1
	)
	maxRank := uint64(allCount - 1)
	if allowNL {
		maxRank++
	}
	r := s.DrawBiasedUint64(maxRank, 0.1)
	if r < lowCount {
		return rune(defaultASCIIStart) + rune(r)
	}
	if allowNL && r == maxRank {
		return '\n'
	}
	idx := r - lowCount
	ch := rune(32) + rune(idx)
	if ch >= defaultASCIIStart {
		ch += lowCount
	}
	if ch > 126 {
		return 'a'
	}
	return ch
}
