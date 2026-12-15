package gen

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/ironpark/homun"
)

const (
	maxUniqueRetries = 32
	maxPreallocCap   = 1024
)

// SliceOf generates slices of length in [minLen, maxLen] using Source.Repeat's unified frame.
func SliceOf[E any](elem homun.Gen[E], minLen, maxLen int) homun.Gen[[]E] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.SliceOf: invalid length range [%d, %d]", minLen, maxLen))
	}
	return homun.Custom(func(s *homun.Source) []E {
		out := make([]E, 0, min(minLen, maxPreallocCap))
		s.Repeat(minLen, maxLen, func(_ int) bool {
			out = append(out, s.Draw(elem))
			return true
		})
		return out
	})
}

// SortedSliceOf generates slices of length in [minLen, maxLen] sorted in ascending order
// according to cmp.Ordered. Shrinking preserves slice element deletion and value reduction.
func SortedSliceOf[E cmp.Ordered](elem homun.Gen[E], minLen, maxLen int) homun.Gen[[]E] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.SortedSliceOf: invalid length range [%d, %d]", minLen, maxLen))
	}
	return SliceOf(elem, minLen, maxLen).Map(func(xs []E) []E {
		slices.Sort(xs)
		return xs
	})
}

// UniqueSliceOf generates slices of unique comparable elements with length in [minLen, maxLen].
func UniqueSliceOf[E comparable](elem homun.Gen[E], minLen, maxLen int) homun.Gen[[]E] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.UniqueSliceOf: invalid length range [%d, %d]", minLen, maxLen))
	}
	return homun.Custom(func(s *homun.Source) []E {
		preCap := min(minLen, maxPreallocCap)
		out := make([]E, 0, preCap)
		seen := make(map[E]struct{}, preCap)
		s.Repeat(minLen, maxLen, func(_ int) bool {
			for range maxUniqueRetries {
				v := s.Draw(elem)
				if _, dup := seen[v]; !dup {
					seen[v] = struct{}{}
					out = append(out, v)
					return true
				}
			}
			s.Assume(false)
			return false
		})
		return out
	})
}

// MapOf generates maps with entry count in [minLen, maxLen].
func MapOf[K comparable, V any](keyGen homun.Gen[K], valGen homun.Gen[V], minLen, maxLen int) homun.Gen[map[K]V] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.MapOf: invalid length range [%d, %d]", minLen, maxLen))
	}
	return homun.Custom(func(s *homun.Source) map[K]V {
		m := make(map[K]V, min(minLen, maxPreallocCap))
		s.Repeat(minLen, maxLen, func(_ int) bool {
			for range maxUniqueRetries {
				k := s.Draw(keyGen)
				if _, exists := m[k]; !exists {
					m[k] = s.Draw(valGen)
					return true
				}
			}
			s.Assume(false)
			return false
		})
		return m
	})
}

// PtrOrNil generates either nil (choice 0) or a pointer to a value drawn from elem (choice 1).
// nilProb affects Check mode distribution only; shrinking always prefers nil.
func PtrOrNil[E any](nilProb float64, elem homun.Gen[E]) homun.Gen[*E] {
	if math.IsNaN(nilProb) || nilProb < 0 || nilProb > 1 {
		panic(fmt.Sprintf("gen.PtrOrNil: nilProb (%g) must be in [0, 1]", nilProb))
	}
	nonNilProb := 1.0 - nilProb
	return homun.Custom(func(s *homun.Source) *E {
		if !s.DrawBool(nonNilProb) {
			return nil
		}
		v := s.Draw(elem)
		return &v
	})
}
