package gen

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/regexgen"
)

const (
	alphaNumChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	asciiChars    = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~\t\n"
)

// AlphaNumRune generates ASCII alphanumeric runes, with 'a' as rank 0.
func AlphaNumRune() homun.Gen[rune] {
	max := uint64(len(alphaNumChars) - 1)
	return homun.Custom(func(s *homun.Source) rune {
		return rune(alphaNumChars[s.DrawBiasedUint64(max, 0.1)])
	})
}

// ASCII generates printable ASCII runes plus tab/newline, with 'a' as rank 0.
func ASCII() homun.Gen[rune] {
	max := uint64(len(asciiChars) - 1)
	return homun.Custom(func(s *homun.Source) rune {
		return rune(asciiChars[s.DrawBiasedUint64(max, 0.1)])
	})
}

var (
	runeBucketWeights     = []int{80, 20}
	utf8EdgeBucketWeights = []int{65, 35}
)

// Rune generates valid Unicode runes (excluding UTF-16 surrogates), preferring ASCII 'a'..'z' at low ranks.
func Rune() homun.Gen[rune] {
	asciiGen := ASCII()
	return homun.Custom(func(s *homun.Source) rune {
		bucket := s.DrawWeighted(runeBucketWeights)
		if bucket == 0 {
			return s.Draw(asciiGen)
		}
		const totalValid = 0x10FFFF - (0xDFFF - 0xD800 + 1)
		v := rune(s.DrawBiasedUint64(totalValid, 0.1))
		if v >= 0xD800 {
			v += 0xE000 - 0xD800
		}
		if !utf8.ValidRune(v) {
			return 'a'
		}
		return v
	})
}

// String generates valid UTF-8 strings of length 0..64 runes.
func String() homun.Gen[string] {
	return StringUTF8(0, 64)
}

// StringN generates ASCII strings of length [minLen, maxLen].
func StringN(minLen, maxLen int) homun.Gen[string] {
	return stringOfRune(ASCII(), minLen, maxLen)
}

// StringAlphaNum generates ASCII alphanumeric strings of length [minLen, maxLen].
func StringAlphaNum(minLen, maxLen int) homun.Gen[string] {
	return stringOfRune(AlphaNumRune(), minLen, maxLen)
}

// StringUTF8 generates valid UTF-8 strings with rune count in [minLen, maxLen].
func StringUTF8(minLen, maxLen int) homun.Gen[string] {
	return stringOfRune(Rune(), minLen, maxLen)
}

var utf8EdgeRunes = []rune{
	'a',        // rank 0: minimal ASCII
	0x0000,     // NUL byte
	'\r',       // CR
	'\n',       // LF
	'\t',       // TAB
	'"',        // double quote
	'\'',       // single quote
	'\\',       // backslash
	'<',        // HTML/XML open
	'>',        // HTML/XML close
	'&',        // entity
	'/',        // path sep
	'\u00A0',   // NBSP
	'\u0301',   // combining acute accent
	'\u200B',   // zero-width space
	'\u200D',   // zero-width joiner
	'\u2028',   // Unicode line separator
	'\u2029',   // Unicode paragraph separator
	'\u202E',   // right-to-left override
	'\uFEFF',   // UTF-8 BOM
	'\uFFFD',   // Unicode replacement char
	'한',        // 3-byte CJK/Hangul
	'🚀',        // 4-byte emoji
	0x0010FFFF, // utf8.MaxRune
}

// StringUTF8Edge generates valid UTF-8 strings of rune length [minRunes, maxRunes] heavily
// biased toward parser- and codec-breaking boundary runes (NUL, CR/LF, quotes, backslashes,
// U+2028/U+2029 line/paragraph separators, UTF-8 BOM, zero-width space/joiner, combining
// marks, RTL override, CJK, 4-byte emoji, U+FFFD, and utf8.MaxRune). An all-zero tape
// produces minimal ASCII 'a' repeated minRunes times.
func StringUTF8Edge(minRunes, maxRunes int) homun.Gen[string] {
	edgeMax := uint64(len(utf8EdgeRunes) - 1)
	edgeChoices := []uint64{0, 1, edgeMax}
	runeGen := Rune()
	edgeRuneGen := homun.Custom(func(s *homun.Source) rune {
		if s.DrawWeighted(utf8EdgeBucketWeights) == 0 {
			return utf8EdgeRunes[s.DrawUniformEdges(edgeMax, 0.15, edgeChoices)]
		}
		return s.Draw(runeGen)
	})
	return stringOfRune(edgeRuneGen, minRunes, maxRunes)
}

func stringOfRune(rGen homun.Gen[rune], minLen, maxLen int) homun.Gen[string] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen: invalid string length range [%d, %d]", minLen, maxLen))
	}
	requireNonZeroGen("gen: stringOfRune", rGen)
	return homun.Custom(func(s *homun.Source) string {
		var b strings.Builder
		if minLen > 0 {
			b.Grow(min(minLen, maxPreallocCap))
		}
		s.Repeat(minLen, maxLen, func(_ int) bool {
			b.WriteRune(s.Draw(rGen))
			return true
		})
		return b.String()
	})
}

// StringOf generates strings of length [minRunes, maxRunes] by drawing runes from runeGen.
func StringOf(runeGen homun.Gen[rune], minRunes, maxRunes int) homun.Gen[string] {
	if minRunes < 0 || maxRunes < minRunes {
		panic(fmt.Sprintf("gen.StringOf: invalid string length range [%d, %d]", minRunes, maxRunes))
	}
	requireNonZeroGen("gen.StringOf", runeGen)
	return stringOfRune(runeGen, minRunes, maxRunes)
}

type runeInterval struct {
	lo  rune
	hi  rune
	cum uint64
}

func isValidScalarRune(r rune) bool {
	return r >= 0 && r <= utf8.MaxRune && !(r >= 0xD800 && r <= 0xDFFF)
}

func appendValidRuneRange(dst []runeInterval, lo, hi rune) []runeInterval {
	if hi < 0 || lo > utf8.MaxRune || lo > hi {
		return dst
	}
	if lo < 0 {
		lo = 0
	}
	if hi > utf8.MaxRune {
		hi = utf8.MaxRune
	}
	// Exclude UTF-16 surrogates [0xD800, 0xDFFF].
	const surLo, surHi rune = 0xD800, 0xDFFF
	if hi < surLo || lo > surHi {
		return append(dst, runeInterval{lo: lo, hi: hi})
	}
	if lo < surLo {
		dst = append(dst, runeInterval{lo: lo, hi: surLo - 1})
	}
	if hi > surHi {
		dst = append(dst, runeInterval{lo: surHi + 1, hi: hi})
	}
	return dst
}

// RuneFrom generates valid Unicode scalar runes drawn uniformly from the union of explicit
// runes and unicode.RangeTables (excluding invalid/surrogate codepoints). When explicit
// runes are provided, the first valid rune in runes has rank 0 (minimal shrink target);
// otherwise the lowest codepoint in tables has rank 0. Panics if the resulting set is empty.
func RuneFrom(runes []rune, tables ...*unicode.RangeTable) homun.Gen[rune] {
	var spans []runeInterval
	explicitSet := make(map[rune]struct{}, len(runes))
	var explicitSorted []rune
	for _, r := range runes {
		if !isValidScalarRune(r) {
			continue
		}
		if _, dup := explicitSet[r]; dup {
			continue
		}
		explicitSet[r] = struct{}{}
		explicitSorted = append(explicitSorted, r)
		spans = append(spans, runeInterval{lo: r, hi: r})
	}
	slices.Sort(explicitSorted)

	var rawTableSpans []runeInterval
	for _, tbl := range tables {
		if tbl == nil {
			continue
		}
		for _, r16 := range tbl.R16 {
			if r16.Stride == 0 || r16.Lo > r16.Hi {
				panic(fmt.Sprintf("gen.RuneFrom: invalid unicode.Range16 {Lo:%#x, Hi:%#x, Stride:%d}", r16.Lo, r16.Hi, r16.Stride))
			}
			if r16.Stride == 1 {
				rawTableSpans = appendValidRuneRange(rawTableSpans, rune(r16.Lo), rune(r16.Hi))
				continue
			}
			for c := uint32(r16.Lo); c <= uint32(r16.Hi); {
				rawTableSpans = appendValidRuneRange(rawTableSpans, rune(c), rune(c))
				if c > uint32(r16.Hi)-uint32(r16.Stride) {
					break
				}
				c += uint32(r16.Stride)
			}
		}
		for _, r32 := range tbl.R32 {
			if r32.Stride == 0 || r32.Lo > r32.Hi {
				panic(fmt.Sprintf("gen.RuneFrom: invalid unicode.Range32 {Lo:%#x, Hi:%#x, Stride:%d}", r32.Lo, r32.Hi, r32.Stride))
			}
			if r32.Lo > uint32(utf8.MaxRune) {
				continue
			}
			hi := min(r32.Hi, uint32(utf8.MaxRune))
			if r32.Stride == 1 {
				rawTableSpans = appendValidRuneRange(rawTableSpans, rune(r32.Lo), rune(hi))
				continue
			}
			for c := r32.Lo; c <= hi; {
				rawTableSpans = appendValidRuneRange(rawTableSpans, rune(c), rune(c))
				if c > hi-r32.Stride {
					break
				}
				c += r32.Stride
			}
		}
	}

	if len(rawTableSpans) > 0 {
		slices.SortFunc(rawTableSpans, func(a, b runeInterval) int {
			if c := cmp.Compare(a.lo, b.lo); c != 0 {
				return c
			}
			return cmp.Compare(a.hi, b.hi)
		})
		merged := make([]runeInterval, 0, len(rawTableSpans))
		for _, iv := range rawTableSpans {
			if len(merged) == 0 || iv.lo > merged[len(merged)-1].hi+1 {
				merged = append(merged, iv)
			} else if iv.hi > merged[len(merged)-1].hi {
				merged[len(merged)-1].hi = iv.hi
			}
		}
		// Subtract any explicit runes so every rune in the union has equal weight 1.
		for _, iv := range merged {
			curLo := iv.lo
			startIdx := sort.Search(len(explicitSorted), func(i int) bool {
				return explicitSorted[i] >= curLo
			})
			for i := startIdx; i < len(explicitSorted) && explicitSorted[i] <= iv.hi; i++ {
				ex := explicitSorted[i]
				if curLo < ex {
					spans = append(spans, runeInterval{lo: curLo, hi: ex - 1})
				}
				curLo = ex + 1
			}
			if curLo <= iv.hi {
				spans = append(spans, runeInterval{lo: curLo, hi: iv.hi})
			}
		}
	}

	var total uint64
	for i := range spans {
		total += uint64(spans[i].hi-spans[i].lo) + 1
		spans[i].cum = total
	}
	if total == 0 {
		panic("gen.RuneFrom: rune set must not be empty")
	}

	return homun.Custom(func(s *homun.Source) rune {
		idx := s.DrawUint64(total - 1)
		pos := sort.Search(len(spans), func(i int) bool {
			return spans[i].cum > idx
		})
		var prev uint64
		if pos > 0 {
			prev = spans[pos-1].cum
		}
		return spans[pos].lo + rune(idx-prev)
	})
}

// Bytes generates byte slices of length [minLen, maxLen].
func Bytes(minLen, maxLen int) homun.Gen[[]byte] {
	return SliceOf(Byte(), minLen, maxLen)
}

// StringRegex generates strings matching the given Go regular expression pattern.
// Panics if pattern is not a valid regular expression.
func StringRegex(pattern string) homun.Gen[string] {
	return regexgen.Compile(pattern)
}

// BytesRegex generates UTF-8 encoded byte slices matching the given Go regular expression
// pattern (following Go regexp Unicode scalar semantics; use Bytes for arbitrary non-UTF-8
// raw byte slices). Panics if pattern is not a valid regular expression.
func BytesRegex(pattern string) homun.Gen[[]byte] {
	return StringRegex(pattern).Map(func(s string) []byte { return []byte(s) })
}
