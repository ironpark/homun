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
	requireNonZeroGen("gen.SliceOf", elem)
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
	requireNonZeroGen("gen.SortedSliceOf", elem)
	return SliceOf(elem, minLen, maxLen).Map(func(xs []E) []E {
		slices.Sort(xs)
		return xs
	})
}

func requireNonZeroGen[T any](caller string, g homun.Gen[T]) {
	if g.IsZero() {
		panic(fmt.Sprintf("%s: generator must not be zero-value Gen", caller))
	}
}

// UniqueSliceOf generates slices of unique comparable elements with length in [minLen, maxLen].
func UniqueSliceOf[E comparable](elem homun.Gen[E], minLen, maxLen int) homun.Gen[[]E] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.UniqueSliceOf: invalid length range [%d, %d]", minLen, maxLen))
	}
	requireNonZeroGen("gen.UniqueSliceOf", elem)
	return UniqueSliceBy(elem, minLen, maxLen, func(v E) E { return v })
}

// UniqueSliceBy generates slices of length in [minLen, maxLen] whose elements have unique
// keys extracted by keyFn. Unlike UniqueSliceOf, E does not need to be comparable (e.g.
// domain structs containing slices or maps deduplicated by ID).
func UniqueSliceBy[E any, K comparable](elem homun.Gen[E], minLen, maxLen int, keyFn func(E) K) homun.Gen[[]E] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.UniqueSliceBy: invalid length range [%d, %d]", minLen, maxLen))
	}
	if keyFn == nil {
		panic("gen.UniqueSliceBy: keyFn must not be nil")
	}
	requireNonZeroGen("gen.UniqueSliceBy", elem)
	return homun.Custom(func(s *homun.Source) []E {
		preCap := min(minLen, maxPreallocCap)
		out := make([]E, 0, preCap)
		seen := make(map[K]struct{}, preCap)
		s.Repeat(minLen, maxLen, func(_ int) bool {
			for range maxUniqueRetries {
				v := s.Draw(elem)
				k := keyFn(v)
				if _, dup := seen[k]; !dup {
					seen[k] = struct{}{}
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
	requireNonZeroGen("gen.MapOf", keyGen)
	requireNonZeroGen("gen.MapOf", valGen)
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

// MapOfValues generates maps with entry count in [minLen, maxLen] by drawing values from
// valGen and keying each entry with keyFn(v).
func MapOfValues[K comparable, V any](valGen homun.Gen[V], minLen, maxLen int, keyFn func(V) K) homun.Gen[map[K]V] {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("gen.MapOfValues: invalid length range [%d, %d]", minLen, maxLen))
	}
	if keyFn == nil {
		panic("gen.MapOfValues: keyFn must not be nil")
	}
	requireNonZeroGen("gen.MapOfValues", valGen)
	return homun.Custom(func(s *homun.Source) map[K]V {
		m := make(map[K]V, min(minLen, maxPreallocCap))
		s.Repeat(minLen, maxLen, func(_ int) bool {
			for range maxUniqueRetries {
				v := s.Draw(valGen)
				k := keyFn(v)
				if _, exists := m[k]; !exists {
					m[k] = v
					return true
				}
			}
			s.Assume(false)
			return false
		})
		return m
	})
}

// Permutation generates uniform random permutations of xs using Fisher-Yates swaps on a
// defensive copy. Choice 0 at every position performs no swap, so an all-zero tape yields
// xs in its original order and shrinking converges toward the original slice order.
func Permutation[S ~[]E, E any](xs S) homun.Gen[S] {
	isNil := xs == nil
	base := slices.Clone(xs)
	return homun.Custom(func(s *homun.Source) S {
		if len(base) == 0 {
			if isNil {
				return nil
			}
			return S{}
		}
		out := slices.Clone(base)
		for i := 0; i < len(out)-1; i++ {
			offset := int(s.DrawUint64(uint64(len(out) - 1 - i)))
			if offset != 0 {
				out[i], out[i+offset] = out[i+offset], out[i]
			}
		}
		return out
	})
}

// PtrOrNil generates either nil (choice 0) or a pointer to a value drawn from elem (choice 1).
// When nilProb == 0, elem is drawn directly with no bool choice (all-zero tape yields non-nil).
// When nilProb == 1, nil is returned with 0 draws without invoking elem.
// For 0 < nilProb < 1, nilProb affects Check mode distribution only; shrinking always prefers nil.
func PtrOrNil[E any](nilProb float64, elem homun.Gen[E]) homun.Gen[*E] {
	if math.IsNaN(nilProb) || nilProb < 0 || nilProb > 1 {
		panic(fmt.Sprintf("gen.PtrOrNil: nilProb (%g) must be in [0, 1]", nilProb))
	}
	requireNonZeroGen("gen.PtrOrNil", elem)
	if nilProb == 0 {
		return homun.Custom(func(s *homun.Source) *E {
			v := s.Draw(elem)
			return &v
		})
	}
	if nilProb == 1 {
		return homun.Custom(func(_ *homun.Source) *E {
			return nil
		})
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
