package gen

import (
	"fmt"
	"strings"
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

// Rune generates valid Unicode runes (excluding UTF-16 surrogates), preferring ASCII 'a'..'z' at low ranks.
func Rune() homun.Gen[rune] {
	return homun.Custom(func(s *homun.Source) rune {
		bucket := s.DrawWeighted([]int{80, 20})
		if bucket == 0 {
			return s.Draw(ASCII())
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
	edgeRuneGen := homun.Custom(func(s *homun.Source) rune {
		if s.DrawWeighted([]int{65, 35}) == 0 {
			return utf8EdgeRunes[s.DrawUniformEdges(edgeMax, 0.15, []uint64{0, 1, edgeMax})]
		}
		return s.Draw(Rune())
	})
	return stringOfRune(edgeRuneGen, minRunes, maxRunes)
}

func stringOfRune(rGen homun.Gen[rune], minLen, maxLen int) homun.Gen[string] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen: invalid string length range [%d, %d]", minLen, maxLen))
	}
	return SliceOf(rGen, minLen, maxLen).Map(func(rs []rune) string {
		var b strings.Builder
		b.Grow(len(rs))
		for _, r := range rs {
			b.WriteRune(r)
		}
		return b.String()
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
