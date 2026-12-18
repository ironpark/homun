// Package runeset provides cumulative Unicode scalar interval sets (excluding UTF-16
// surrogates [0xD800, 0xDFFF]) with O(log R) zero-allocation rank lookup for generators.
package runeset

import (
	"cmp"
	"slices"
	"unicode/utf8"
)

const (
	surrogateLo rune = 0xD800
	surrogateHi rune = 0xDFFF
)

// Interval represents an inclusive valid Unicode scalar range [Lo, Hi] with cumulative count Cum.
type Interval struct {
	Lo  rune
	Hi  rune
	Cum uint64
}

// IsValidScalar reports whether r is a valid Unicode scalar value (not a surrogate or out of range).
func IsValidScalar(r rune) bool {
	return r >= 0 && r <= utf8.MaxRune && !(r >= surrogateLo && r <= surrogateHi)
}

// AppendValidRange clamps [lo, hi] to [0, utf8.MaxRune], splits around UTF-16 surrogates
// [0xD800, 0xDFFF], and appends the resulting valid scalar intervals to dst.
func AppendValidRange(dst []Interval, lo, hi rune) []Interval {
	if hi < 0 || lo > utf8.MaxRune || lo > hi {
		return dst
	}
	if lo < 0 {
		lo = 0
	}
	if hi > utf8.MaxRune {
		hi = utf8.MaxRune
	}
	if hi < surrogateLo || lo > surrogateHi {
		return append(dst, Interval{Lo: lo, Hi: hi})
	}
	if lo < surrogateLo {
		dst = append(dst, Interval{Lo: lo, Hi: surrogateLo - 1})
	}
	if hi > surrogateHi {
		dst = append(dst, Interval{Lo: surrogateHi + 1, Hi: hi})
	}
	return dst
}

// BuildCumulative populates Cum in-place for every interval and returns the total rune count.
func BuildCumulative(intervals []Interval) uint64 {
	var total uint64
	for i := range intervals {
		total += uint64(intervals[i].Hi-intervals[i].Lo) + 1
		intervals[i].Cum = total
	}
	return total
}

// At returns the rune at 0-based rank idx across cumulative intervals in O(log len(intervals)).
// Caller guarantees len(intervals) > 0 and idx < intervals[len(intervals)-1].Cum.
func At(intervals []Interval, idx uint64) rune {
	pos, _ := slices.BinarySearchFunc(intervals, idx+1, func(iv Interval, target uint64) int {
		return cmp.Compare(iv.Cum, target)
	})
	if pos >= len(intervals) {
		return intervals[0].Lo
	}
	var prev uint64
	if pos > 0 {
		prev = intervals[pos-1].Cum
	}
	return intervals[pos].Lo + rune(idx-prev)
}
