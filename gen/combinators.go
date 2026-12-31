package gen

import (
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/ironpark/homun"
)

// Const always returns v while consuming zero choices from the tape.
func Const[T any](v T) homun.Gen[T] {
	return homun.Custom(func(_ *homun.Source) T {
		return v
	})
}

// OneOf selects one of concrete values vals uniformly in Check mode, shrinking toward vals[0].
// For selecting among generators (homun.Gen[T]) instead of fixed values, use OneOfGen
// (passing generators to OneOf produces Gen[Gen[T]], not Gen[T]).
func OneOf[T any](vals ...T) homun.Gen[T] {
	if len(vals) == 0 {
		panic("gen.OneOf: requires at least one value")
	}
	copied := slices.Clone(vals)
	max := uint64(len(copied) - 1)
	return homun.Custom(func(s *homun.Source) T {
		return copied[s.DrawUint64(max)]
	})
}

// OneOfGen selects one of generators gens uniformly in Check mode and draws a value from it,
// shrinking toward gens[0]. For selecting among fixed concrete values, use OneOf.
func OneOfGen[T any](gens ...homun.Gen[T]) homun.Gen[T] {
	if len(gens) == 0 {
		panic("gen.OneOfGen: requires at least one generator")
	}
	copied := slices.Clone(gens)
	for i, g := range copied {
		if g.IsZero() {
			panic(fmt.Sprintf("gen.OneOfGen: generator %d must not be zero-value Gen", i))
		}
	}
	max := uint64(len(copied) - 1)
	return homun.Custom(func(s *homun.Source) T {
		idx := s.DrawUint64(max)
		return s.Draw(copied[idx])
	})
}

// WeightedGen pairs a positive integer weight with a generator for Weighted.
type WeightedGen[T any] struct {
	weight int
	gen    homun.Gen[T]
}

// Weight constructs a WeightedGen entry for Weighted.
func Weight[T any](w int, g homun.Gen[T]) WeightedGen[T] {
	if w <= 0 {
		panic(fmt.Sprintf("gen.Weight: weight (%d) must be positive", w))
	}
	requireNonZeroGen("gen.Weight", g)
	return WeightedGen[T]{weight: w, gen: g}
}

// Weighted selects among entries proportional to their weights in Check mode.
// Shrinking always prefers earlier entries (index 0 first).
func Weighted[T any](entries ...WeightedGen[T]) homun.Gen[T] {
	if len(entries) == 0 {
		panic("gen.Weighted: requires at least one entry")
	}
	weights := make([]int, len(entries))
	gens := make([]homun.Gen[T], len(entries))
	for i, e := range entries {
		if e.weight <= 0 {
			panic(fmt.Sprintf("gen.Weighted: entry %d has non-positive weight %d", i, e.weight))
		}
		if e.gen.IsZero() {
			panic(fmt.Sprintf("gen.Weighted: entry %d generator must not be zero-value Gen", i))
		}
		weights[i] = e.weight
		gens[i] = e.gen
	}
	return homun.Custom(func(s *homun.Source) T {
		idx := s.DrawWeighted(weights)
		return s.Draw(gens[idx])
	})
}

// OrNil generates either nil (choice 0) or a pointer drawn directly from g (choice 1)
// without dereferencing or copying T.
// When nilProb == 0, g is drawn directly with no bool choice (all-zero tape yields g's minimal value).
// When nilProb == 1, nil is returned with 0 draws without invoking g.
// For 0 < nilProb < 1, nilProb affects Check mode distribution only; shrinking always prefers
// nil and an all-zero tape produces nil.
func OrNil[T any](nilProb float64, g homun.Gen[*T]) homun.Gen[*T] {
	if math.IsNaN(nilProb) || nilProb < 0 || nilProb > 1 {
		panic(fmt.Sprintf("gen.OrNil: nilProb (%g) must be in [0, 1]", nilProb))
	}
	requireNonZeroGen("gen.OrNil", g)
	if nilProb == 0 {
		return homun.Custom(func(s *homun.Source) *T {
			return s.Draw(g)
		})
	}
	if nilProb == 1 {
		return homun.Custom(func(_ *homun.Source) *T {
			return nil
		})
	}
	nonNilProb := 1.0 - nilProb
	return homun.Custom(func(s *homun.Source) *T {
		if !s.DrawBool(nonNilProb) {
			return nil
		}
		return s.Draw(g)
	})
}

const maxRecursiveDepth = 1024

// Recursive builds a lazy, depth-bounded recursive generator (such as trees, ASTs, or JSON).
// At depth 0, values are drawn directly from base. At depth > 0, choice 0 draws from base
// (ensuring all-zero tapes terminate immediately and shrinking collapses deep trees to leaves)
// and choice 1 lazily constructs and draws from extend(sub), where sub recurses with depth-1.
//
// Contracts:
//   - maxDepth must be in [0, 1024].
//   - extend must be pure and deterministic (it may be invoked lazily during each recursive step).
//   - The Check-mode expansion probability decays with recursion level (`0.60 / (1 + 0.5*level)`)
//     so branching trees (binary ASTs, JSON) remain subcritical and rarely hit MaxDraws even at large maxDepth.
func Recursive[T any](maxDepth int, base homun.Gen[T], extend func(sub homun.Gen[T]) homun.Gen[T]) homun.Gen[T] {
	if maxDepth < 0 || maxDepth > maxRecursiveDepth {
		panic(fmt.Sprintf("gen.Recursive: maxDepth (%d) must be in [0, %d]", maxDepth, maxRecursiveDepth))
	}
	if extend == nil {
		panic("gen.Recursive: extend function must not be nil")
	}
	requireNonZeroGen("gen.Recursive", base)
	var atDepth func(depth int) homun.Gen[T]
	atDepth = func(depth int) homun.Gen[T] {
		level := maxDepth - depth
		var (
			extOnce sync.Once
			extGen  homun.Gen[T]
		)
		return homun.Custom(func(s *homun.Source) T {
			var out T
			s.Node("recursive", func() {
				if depth == 0 {
					// Emit zero-max sentinel so depth-0 leaves share the exact same leading
					// branch choice (`0` = base) as depth > 0 nodes, allowing direct unwrap
					// from any depth to any ancestor SpanNode without desynchronization.
					_ = s.DrawUint64(0)
					out = s.Draw(base)
					return
				}
				extendProb := 0.60 / (1.0 + 0.5*float64(level))
				if depth == 1 && extendProb > 0.5 {
					extendProb = 0.5
				}
				if !s.DrawBool(extendProb) {
					out = s.Draw(base)
					return
				}
				extOnce.Do(func() {
					extGen = extend(atDepth(depth - 1))
				})
				if extGen.IsZero() {
					panic("gen.Recursive: extend returned zero-value Gen")
				}
				out = s.Draw(extGen)
			})
			return out
		})
	}
	return atDepth(maxDepth)
}
