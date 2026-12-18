// Package regexgen generates strings matching a Go regexp/syntax AST using homun.Source.
//
// Properties:
//   - 100% Go standard library (regexp + regexp/syntax).
//   - Does NOT call syntax.Regexp.Simplify() so finite counted repeats like {0,50}
//     preserve Source.Repeat frames and rich length distributions.
//   - Precompiles character classes once into cumulative valid Unicode scalar intervals
//     (excluding UTF-16 surrogates) for O(log R) zero-alloc draw time, and validates every
//     emitted string with regexp.MatchString so unsatisfiable or context-dependent
//     assertions never return a non-matching string.
package regexgen

import (
	"cmp"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/ironpark/homun"
)

const (
	defaultMaxUnboundedRepeat = 16
	maxRegexMatchRetries      = 16
	defaultASCIIStart         = 'a'
	defaultASCIIEnd           = 'z'
)

type nodeKind uint8

const (
	nodeEmpty nodeKind = iota
	nodeNoMatch
	nodeLiteral
	nodeCharClass
	nodeAnyCharNotNL
	nodeAnyChar
	nodeConcat
	nodeAlternate
	nodeRepeat
)

type runeInterval struct {
	lo  rune
	hi  rune
	cum uint64 // inclusive cumulative count up through this interval
}

type regexNode struct {
	kind       nodeKind
	lit        string
	class      []runeInterval
	classTotal uint64
	subs       []*regexNode
	sub        *regexNode
	minR       int
	maxR       int
}

// printableRankOrder maps drawPrintable ranks 0..95 identically to the original arithmetic:
// ranks 0..25 are 'a'..'z', ranks 26..94 are the remaining printable ASCII 32..126 in order,
// and rank 95 is '\n' (when allowNL is true).
var printableRankOrder = func() [96]rune {
	var tbl [96]rune
	idx := 0
	for r := rune(defaultASCIIStart); r <= defaultASCIIEnd; r++ {
		tbl[idx] = r
		idx++
	}
	for r := rune(32); r <= 126; r++ {
		if r >= defaultASCIIStart && r <= defaultASCIIEnd {
			continue
		}
		tbl[idx] = r
		idx++
	}
	tbl[idx] = '\n'
	return tbl
}()

// Compile parses pattern using syntax.Perl and returns a homun.Gen[string] guaranteed
// to emit only strings whose entire content matches pattern (`\A(?:pattern)\z`).
// Panics if pattern is not a valid Go regular expression.
func Compile(pattern string) homun.Gen[string] {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		panic(fmt.Sprintf("gen.StringRegex: invalid regexp %q: %v", pattern, err))
	}
	fullMatcher, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
	if err != nil {
		panic(fmt.Sprintf("gen.StringRegex: compile anchored regexp %q: %v", pattern, err))
	}
	root := compileNode(re)
	return homun.Custom(func(s *homun.Source) string {
		var b strings.Builder
		for range maxRegexMatchRetries {
			b.Reset()
			emit(s, root, &b)
			out := b.String()
			if fullMatcher.MatchString(out) {
				return out
			}
		}
		s.Assume(false)
		return ""
	})
}

func compileNode(re *syntax.Regexp) *regexNode {
	switch re.Op {
	case syntax.OpNoMatch:
		return &regexNode{kind: nodeNoMatch}
	case syntax.OpEmptyMatch,
		syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return &regexNode{kind: nodeEmpty}
	case syntax.OpLiteral:
		return &regexNode{kind: nodeLiteral, lit: string(re.Rune)}
	case syntax.OpCharClass:
		ivs, total := compileCharClass(re.Rune)
		return &regexNode{kind: nodeCharClass, class: ivs, classTotal: total}
	case syntax.OpAnyCharNotNL:
		return &regexNode{kind: nodeAnyCharNotNL}
	case syntax.OpAnyChar:
		return &regexNode{kind: nodeAnyChar}
	case syntax.OpCapture:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		return compileNode(re.Sub[0])
	case syntax.OpConcat:
		subs := make([]*regexNode, len(re.Sub))
		for i, sub := range re.Sub {
			subs[i] = compileNode(sub)
		}
		return &regexNode{kind: nodeConcat, subs: subs}
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		subs := make([]*regexNode, len(re.Sub))
		for i, sub := range re.Sub {
			subs[i] = compileNode(sub)
		}
		return &regexNode{kind: nodeAlternate, subs: subs}
	case syntax.OpQuest:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		return &regexNode{kind: nodeRepeat, sub: compileNode(re.Sub[0]), minR: 0, maxR: 1}
	case syntax.OpStar:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		return &regexNode{kind: nodeRepeat, sub: compileNode(re.Sub[0]), minR: 0, maxR: defaultMaxUnboundedRepeat}
	case syntax.OpPlus:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		return &regexNode{kind: nodeRepeat, sub: compileNode(re.Sub[0]), minR: 1, maxR: defaultMaxUnboundedRepeat}
	case syntax.OpRepeat:
		if len(re.Sub) == 0 {
			return &regexNode{kind: nodeEmpty}
		}
		minR := re.Min
		maxR := re.Max
		if maxR < 0 {
			maxR = minR + defaultMaxUnboundedRepeat
		}
		if maxR < minR {
			maxR = minR
		}
		return &regexNode{kind: nodeRepeat, sub: compileNode(re.Sub[0]), minR: minR, maxR: maxR}
	default:
		return &regexNode{kind: nodeEmpty}
	}
}

func emit(s *homun.Source, n *regexNode, b *strings.Builder) {
	switch n.kind {
	case nodeNoMatch:
		s.Assume(false)
	case nodeEmpty:
		// Zero-width assertions emit no characters; validated by matcher.MatchString at top level.
	case nodeLiteral:
		b.WriteString(n.lit)
	case nodeCharClass:
		if n.classTotal == 0 {
			s.Assume(false)
		}
		b.WriteRune(drawFromClass(s, n.class, n.classTotal))
	case nodeAnyCharNotNL:
		b.WriteRune(drawPrintable(s, false))
	case nodeAnyChar:
		b.WriteRune(drawPrintable(s, true))
	case nodeConcat:
		for _, sub := range n.subs {
			emit(s, sub, b)
		}
	case nodeAlternate:
		idx := s.DrawUint64(uint64(len(n.subs) - 1))
		emit(s, n.subs[idx], b)
	case nodeRepeat:
		s.Repeat(n.minR, n.maxR, func(_ int) bool {
			emit(s, n.sub, b)
			return true
		})
	}
}

// compileCharClass filters syntax.Regexp.Rune pairs into cumulative valid Unicode scalar intervals,
// excluding UTF-16 surrogates [0xD800, 0xDFFF] so WriteRune never emits U+FFFD outside the class.
func compileCharClass(pairs []rune) ([]runeInterval, uint64) {
	const (
		surrLo = 0xD800
		surrHi = 0xDFFF
		maxUni = 0x10FFFF
	)
	var out []runeInterval
	var total uint64
	appendInterval := func(lo, hi rune) {
		total += uint64(hi-lo) + 1
		out = append(out, runeInterval{lo: lo, hi: hi, cum: total})
	}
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
			appendInterval(lo, hi)
			continue
		}
		if lo < surrLo {
			appendInterval(lo, surrLo-1)
		}
		if hi > surrHi {
			appendInterval(surrHi+1, hi)
		}
	}
	return out, total
}

func drawFromClass(s *homun.Source, intervals []runeInterval, total uint64) rune {
	pick := s.DrawBiasedUint64(total-1, 0.1)
	idx, _ := slices.BinarySearchFunc(intervals, pick+1, func(iv runeInterval, target uint64) int {
		return cmp.Compare(iv.cum, target)
	})
	if idx >= len(intervals) {
		return intervals[0].lo
	}
	iv := intervals[idx]
	var prevCum uint64
	if idx > 0 {
		prevCum = intervals[idx-1].cum
	}
	return iv.lo + rune(pick-prevCum)
}

func drawPrintable(s *homun.Source, allowNL bool) rune {
	maxRank := uint64(94)
	if allowNL {
		maxRank = 95
	}
	return printableRankOrder[s.DrawBiasedUint64(maxRank, 0.1)]
}
