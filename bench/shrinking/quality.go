package main

// Shrink-quality suite ported from Hypothesis's tests/quality/test_shrink_quality.py
// (https://github.com/HypothesisWorks/hypothesis, commit a9914c7, 2026-12-16).
//
// Hypothesis writes these as minimal(strategy, condition): find the simplest value
// satisfying condition. Here that becomes a property that fails when condition holds.
// Hypothesis's expected values assume its own value ordering (e.g. "0" is the
// simplest character), so each optimum below is restated in library-neutral terms
// and the original expectation is quoted in the challenge's Optimum text.
//
// Not ported: fractions, 2**256-sized integers (no Go equivalent; adapted to int64),
// mixed-type one_of, unique_by on tuples, sets of frozensets, and the Unicode
// case-folding text tests, which depend on Python's string model.

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"pgregory.net/rapid"
)

// QualityChallenges returns the ported Hypothesis shrink-quality tests.
func QualityChallenges() []Challenge {
	cs := []Challenge{
		// --- integers ------------------------------------------------------
		minimal("integers_from_minimizes_leftwards", "integers(min_value=101)", "101",
			eq(101), showV[int],
			func() homun.Gen[int] { return gen.IntRange(101, math.MaxInt) },
			func() *rapid.Generator[int] { return rapid.IntMin(101) }, nil),
		minimal("minimize_bounded_integers_to_zero", "integers(-10, 10)", "0",
			eq(0), showV[int],
			func() homun.Gen[int] { return gen.IntRange(-10, 10) },
			func() *rapid.Generator[int] { return rapid.IntRange(-10, 10) }, nil),
		minimal("minimize_bounded_integers_to_positive", "integers(-10, 10).filter(x != 0)", "±1 (Hypothesis: 1)",
			func(x int) bool { return abs(x) == 1 }, showV[int],
			func() homun.Gen[int] { return gen.IntRange(-10, 10).Filter(func(x int) bool { return x != 0 }) },
			func() *rapid.Generator[int] {
				return rapid.IntRange(-10, 10).Filter(func(x int) bool { return x != 0 })
			}, nil),
		minimal("perfectly_shrinks_integers_pos", "integers() with x >= 1234567", "1234567",
			eq(1234567), showV[int],
			func() homun.Gen[int] { return gen.Int() },
			func() *rapid.Generator[int] { return rapid.Int() },
			func(x int) bool { return x >= 1234567 }),
		minimal("perfectly_shrinks_integers_neg", "integers() with x <= -1234567", "-1234567",
			eq(-1234567), showV[int],
			func() homun.Gen[int] { return gen.Int() },
			func() *rapid.Generator[int] { return rapid.Int() },
			func(x int) bool { return x <= -1234567 }),
		minimal("one_of_slip", "integers(101, 200) | integers(0, 100)", "101",
			eq(101), showV[int],
			func() homun.Gen[int] { return gen.OneOfGen(gen.IntRange(101, 200), gen.IntRange(0, 100)) },
			func() *rapid.Generator[int] { return rapid.OneOf(rapid.IntRange(101, 200), rapid.IntRange(0, 100)) }, nil),

		// --- strings -------------------------------------------------------
		minimal("minimize_string_to_empty", "text()", `""`,
			func(s string) bool { return s == "" }, showQ,
			homunText(0), rapidText(0), nil),
		minimal("minimize_longer_string", "text() with len >= 10", `10 copies of one character (Hypothesis: "0"*10)`,
			func(s string) bool { r := []rune(s); return len(r) == 10 && allSame(r) }, showQ,
			homunText(0), rapidText(0),
			func(s string) bool { return len([]rune(s)) >= 10 }),
		minimal("minimize_longer_list_of_strings", "lists(text()) with len >= 10", `10 empty strings`,
			func(xs []string) bool {
				return len(xs) == 10 && !slices.ContainsFunc(xs, func(s string) bool { return s != "" })
			},
			showV[[]string],
			func() homun.Gen[[]string] { return gen.SliceOf(homunText(0)(), 0, maxLen) },
			func() *rapid.Generator[[]string] { return rapid.SliceOfN(rapidText(0)(), 0, maxLen) },
			func(xs []string) bool { return len(xs) >= 10 }),
		minimal("run_length_encoding", "text() where a buggy RLE round trip differs", `3 runes "aab"-shaped (Hypothesis: "001")`,
			func(s string) bool { r := []rune(s); return len(r) == 3 && r[0] == r[1] && r[1] != r[2] }, showQ,
			homunText(0), rapidText(0),
			func(s string) bool { return buggyRLERoundTrip(s) != s }),
		minimal("minimize_duplicated_characters_within_a_choice", "text(min_size=1), a rune 3+ times and 2+ distinct runes",
			`4 runes, one repeated 3 times (Hypothesis: "0001")`,
			func(s string) bool { r := []rune(s); return len(r) == 4 && maxCount(r) == 3 && distinctCount(r) == 2 }, showQ,
			homunText(1), rapidText(1),
			func(s string) bool { r := []rune(s); return maxCount(r) > 2 && distinctCount(r) > 1 }),

		// --- sets and maps -------------------------------------------------
		minimal("minimize_3_set", "sets(integers()) with len >= 3", "{0, 1, 2} or {-1, 0, 1}",
			func(xs []int) bool {
				s := sortedCopy(xs)
				return slices.Equal(s, []int{0, 1, 2}) || slices.Equal(s, []int{-1, 0, 1})
			}, showV[[]int],
			func() homun.Gen[[]int] { return gen.UniqueSliceOf(gen.Int(), 0, maxLen) },
			func() *rapid.Generator[[]int] { return rapid.SliceOfNDistinct(rapid.Int(), 0, maxLen, rapid.ID[int]) },
			func(xs []int) bool { return len(xs) >= 3 }),
		minimal("minimize_sets_sampled_from", "sets(sampled_from(range(10)), min_size=3)", "{0, 1, 2}",
			func(xs []int) bool { return slices.Equal(sortedCopy(xs), []int{0, 1, 2}) }, showV[[]int],
			func() homun.Gen[[]int] { return gen.UniqueSliceOf(gen.IntRange(0, 9), 3, 10) },
			func() *rapid.Generator[[]int] {
				return rapid.SliceOfNDistinct(rapid.IntRange(0, 9), 3, 10, rapid.ID[int])
			}, nil),
		minimal("dictionary", "dictionaries(integers(), text()) with len >= 3",
			`3 entries, all values "", keys contiguous through 0`,
			func(m map[int]string) bool {
				if len(m) != 3 {
					return false
				}
				for k, v := range m {
					if v != "" {
						return false
					}
					if _, ok := m[k+1]; k < 0 && !ok {
						return false
					}
					if _, ok := m[k-1]; k > 0 && !ok {
						return false
					}
				}
				return true
			}, showV[map[int]string],
			func() homun.Gen[map[int]string] { return gen.MapOf(gen.Int(), homunText(0)(), 0, maxLen) },
			func() *rapid.Generator[map[int]string] { return rapid.MapOfN(rapid.Int(), rapidText(0)(), 0, maxLen) },
			func(m map[int]string) bool { return len(m) >= 3 }),
		minimal("minimize_multi_key_dicts", "dictionaries(booleans(), booleans()), non-empty", "{false: false}",
			func(m map[bool]bool) bool { v, ok := m[false]; return len(m) == 1 && ok && !v }, showV[map[bool]bool],
			func() homun.Gen[map[bool]bool] { return gen.MapOf(gen.Bool(), gen.Bool(), 0, 2) },
			func() *rapid.Generator[map[bool]bool] { return rapid.MapOfN(rapid.Bool(), rapid.Bool(), 0, 2) },
			func(m map[bool]bool) bool { return len(m) > 0 }),
		minimal("find_large_union_list", "lists(sets(integers(), min_size=1), min_size=1), union >= 10",
			"one set of 10 consecutive integers",
			func(xs [][]int) bool {
				if len(xs) != 1 || len(xs[0]) != 10 {
					return false
				}
				return slices.Max(xs[0])-slices.Min(xs[0]) == 9
			}, showV[[][]int],
			func() homun.Gen[[][]int] {
				return gen.SliceOf(gen.UniqueSliceOf(gen.Int(), 1, maxLen), 1, maxLen)
			},
			func() *rapid.Generator[[][]int] {
				return rapid.SliceOfN(rapid.SliceOfNDistinct(rapid.Int(), 1, maxLen, rapid.ID[int]), 1, maxLen)
			},
			func(xs [][]int) bool {
				u := map[int]bool{}
				for _, s := range xs {
					for _, v := range s {
						u[v] = true
					}
				}
				return len(u) >= 10
			}),

		// --- flatmap / bind ------------------------------------------------
		minimal("can_simplify_flatmap_with_bounded_left_hand_size", "booleans().flatmap(x -> lists(just(x))) with len >= 10",
			"10 x false",
			func(xs []bool) bool { return len(xs) == 10 && !slices.Contains(xs, true) }, showV[[]bool],
			func() homun.Gen[[]bool] {
				return gen.Bool().FlatMap(func(b bool) homun.Gen[[]bool] { return gen.SliceOf(gen.Const(b), 0, maxLen) })
			},
			func() *rapid.Generator[[]bool] {
				return rbind(rapid.Bool(), func(b bool) *rapid.Generator[[]bool] { return rapid.SliceOfN(rapid.Just(b), 0, maxLen) })
			},
			func(xs []bool) bool { return len(xs) >= 10 }),
		minimal("can_simplify_across_flatmap_of_just", "integers().flatmap(just)", "0",
			eq(0), showV[int],
			func() homun.Gen[int] { return gen.Int().FlatMap(func(x int) homun.Gen[int] { return gen.Const(x) }) },
			func() *rapid.Generator[int] { return rbind(rapid.Int(), rapid.Just[int]) }, nil),
		minimal("can_simplify_on_right_hand_strategy_of_flatmap", "integers().flatmap(x -> lists(just(x)))", "[]",
			func(xs []int) bool { return len(xs) == 0 }, showV[[]int],
			homunIntJustList, rapidIntJustList, nil),
		minimal("can_ignore_left_hand_side_of_flatmap", "integers().flatmap(_ -> lists(integers())) with len >= 10",
			"10 x 0",
			func(xs []int) bool { return len(xs) == 10 && allZero(xs) }, showV[[]int],
			func() homun.Gen[[]int] {
				return gen.Int().FlatMap(func(int) homun.Gen[[]int] { return gen.SliceOf(gen.Int(), 0, maxLen) })
			},
			func() *rapid.Generator[[]int] {
				return rbind(rapid.Int(), func(int) *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Int(), 0, maxLen) })
			},
			func(xs []int) bool { return len(xs) >= 10 }),
		minimal("can_simplify_on_both_sides_of_flatmap", "integers().flatmap(x -> lists(just(x))) with len >= 10",
			"10 x 0",
			func(xs []int) bool { return len(xs) == 10 && allZero(xs) }, showV[[]int],
			homunIntJustList, rapidIntJustList,
			func(xs []int) bool { return len(xs) >= 10 }),
		minimal("flatmap_rectangles", "integers(0, 10).flatmap(w -> lists(lists(sampled_from(\"ab\"), size=w))) containing [a b]",
			"[[a b]]",
			func(xs [][]string) bool { return len(xs) == 1 && slices.Equal(xs[0], []string{"a", "b"}) }, showV[[][]string],
			func() homun.Gen[[][]string] {
				return gen.IntRange(0, 10).FlatMap(func(w int) homun.Gen[[][]string] {
					return gen.SliceOf(gen.SliceOf(gen.OneOf("a", "b"), w, w), 0, maxLen)
				})
			},
			func() *rapid.Generator[[][]string] {
				return rbind(rapid.IntRange(0, 10), func(w int) *rapid.Generator[[][]string] {
					return rapid.SliceOfN(rapid.SliceOfN(rapid.SampledFrom([]string{"a", "b"}), w, w), 0, maxLen)
				})
			},
			func(xs [][]string) bool {
				return slices.ContainsFunc(xs, func(s []string) bool { return slices.Equal(s, []string{"a", "b"}) })
			}),

		// --- lists ---------------------------------------------------------
		minimal("minimize_multiple_elements_in_large_int_range", "lists(int64) with len >= 20 (Hypothesis: ±2**256)",
			"20 x 0",
			func(xs []int64) bool { return len(xs) == 20 && allZero(xs) }, showV[[]int64],
			func() homun.Gen[[]int64] { return gen.SliceOf(gen.Int64(), 0, maxLen) },
			func() *rapid.Generator[[]int64] { return rapid.SliceOfN(rapid.Int64(), 0, maxLen) },
			func(xs []int64) bool { return len(xs) >= 20 }),
		minIsNotDupe(),
		minimal("containment_0", "(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 0", "([0], 0)",
			func(v ListAndInt) bool { return slices.Equal(v.Xs, []int{0}) && v.N == 0 }, showLI,
			homunListAndInt, rapidListAndInt,
			func(v ListAndInt) bool { return slices.Contains(v.Xs, v.N) && v.N >= 0 }),
		minimal("containment_1000", "(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 1000", "([1000], 1000)",
			func(v ListAndInt) bool { return slices.Equal(v.Xs, []int{1000}) && v.N == 1000 }, showLI,
			homunListAndInt, rapidListAndInt,
			func(v ListAndInt) bool { return slices.Contains(v.Xs, v.N) && v.N >= 1000 }),
		minimal("duplicate_containment", "(lists(integers()), integers()) with x[0].count(x[1]) > 1", "([0 0], 0)",
			func(v ListAndInt) bool { return slices.Equal(v.Xs, []int{0, 0}) && v.N == 0 }, showLI,
			homunListAndInt, rapidListAndInt,
			func(v ListAndInt) bool { return count(v.Xs, v.N) > 1 }),
		minimal("reordering_bytes", "lists(integers()) with sum >= 10 and len >= 3", "3 elements, sorted",
			func(xs []int) bool { return len(xs) == 3 && slices.IsSorted(xs) }, showV[[]int],
			homunInts, rapidInts,
			func(xs []int) bool { return sum(xs) >= 10 && len(xs) >= 3 }),
		minimal("minimize_long_list", "lists(booleans(), min_size=50) with len >= 70", "70 x false",
			func(xs []bool) bool { return len(xs) == 70 && !slices.Contains(xs, true) }, showV[[]bool],
			func() homun.Gen[[]bool] { return gen.SliceOf(gen.Bool(), 50, maxLen) },
			func() *rapid.Generator[[]bool] { return rapid.SliceOfN(rapid.Bool(), 50, maxLen) },
			func(xs []bool) bool { return len(xs) >= 70 }),
		minimal("minimize_list_of_longish_lists", "lists(lists(booleans())), >= 5 inner lists with a true and len >= 2",
			"5 x [false true]",
			func(xs [][]bool) bool {
				return len(xs) == 5 && !slices.ContainsFunc(xs, func(t []bool) bool { return !slices.Equal(t, []bool{false, true}) })
			}, showV[[][]bool],
			homunBoolLists, rapidBoolLists,
			func(xs [][]bool) bool {
				n := 0
				for _, t := range xs {
					if slices.Contains(t, true) && len(t) >= 2 {
						n++
					}
				}
				return n >= 5
			}),
		minimal("minimize_list_of_fairly_non_unique_ints", "lists(integers()) with a duplicate", "2 elements",
			func(xs []int) bool { return len(xs) == 2 }, showV[[]int],
			homunInts, rapidInts,
			func(xs []int) bool { return distinctCount(xs) < len(xs) }),
		minimal("list_with_complex_sorting_structure", "lists(lists(booleans())) with [reversed(t) for t in x] > x and len > 3",
			"4 inner lists",
			func(xs [][]bool) bool { return len(xs) == 4 }, showV[[][]bool],
			homunBoolLists, rapidBoolLists,
			func(xs [][]bool) bool {
				rev := make([][]bool, len(xs))
				for i, t := range xs {
					rev[i] = slices.Clone(t)
					slices.Reverse(rev[i])
				}
				return slices.CompareFunc(rev, xs, cmpBools) > 0 && len(xs) > 3
			}),
		minimal("list_with_wide_gap", "lists(integers()) with max(x) > min(x) + 10 > 0", "2 elements exactly 11 apart",
			func(xs []int) bool { return len(xs) == 2 && abs(xs[0]-xs[1]) == 11 }, showV[[]int],
			homunInts, rapidInts,
			func(xs []int) bool { return len(xs) > 0 && slices.Max(xs) > slices.Min(xs)+10 && slices.Min(xs)+10 > 0 }),
		minimal("minimize_list_of_lists", "lists(lists(integers())) with >= 3 non-empty", "[[0] [0] [0]]",
			func(xs [][]int) bool {
				return len(xs) == 3 && !slices.ContainsFunc(xs, func(t []int) bool { return !slices.Equal(t, []int{0}) })
			}, showV[[][]int],
			func() homun.Gen[[][]int] { return gen.SliceOf(gen.SliceOf(gen.Int(), 0, maxLen), 0, maxLen) },
			func() *rapid.Generator[[][]int] {
				return rapid.SliceOfN(rapid.SliceOfN(rapid.Int(), 0, maxLen), 0, maxLen)
			},
			func(xs [][]int) bool {
				n := 0
				for _, t := range xs {
					if len(t) > 0 {
						n++
					}
				}
				return n >= 3
			}),
		minimal("minimize_list_of_tuples", "lists(tuples(integers(), integers())) with len >= 2", "[(0,0) (0,0)]",
			func(xs []Pair) bool { return slices.Equal(xs, []Pair{{}, {}}) }, showV[[]Pair],
			func() homun.Gen[[]Pair] { return gen.SliceOf(homunPair(gen.Int()), 0, maxLen) },
			func() *rapid.Generator[[]Pair] { return rapid.SliceOfN(rapidPair(rapid.Int()), 0, maxLen) },
			func(xs []Pair) bool { return len(xs) >= 2 }),
		minimal("lists_forced_near_top", "lists(integers(), min_size=5, max_size=7) with len == 7", "7 x 0",
			func(xs []int) bool { return len(xs) == 7 && allZero(xs) }, showV[[]int],
			func() homun.Gen[[]int] { return gen.SliceOf(gen.Int(), 5, 7) },
			func() *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Int(), 5, 7) },
			func(xs []int) bool { return len(xs) == 7 }),

		// --- tuples and numeric pairs --------------------------------------
		minimal("minimize_namedtuple", "builds(T, integers(), integers()) with a < b", "b == a + 1",
			func(p Pair) bool { return p.Y == p.X+1 }, showPair,
			func() homun.Gen[Pair] { return homunPair(gen.Int()) },
			func() *rapid.Generator[Pair] { return rapidPair(rapid.Int()) },
			func(p Pair) bool { return p.X < p.Y }),
		minimal("minimize_dict", "fixed_dictionaries({a: booleans(), b: booleans()}) with a or b", "exactly one true",
			func(b BoolPair) bool { return b.A != b.B }, showV[BoolPair],
			func() homun.Gen[BoolPair] {
				return homun.Custom(func(s *homun.Source) BoolPair { return BoolPair{s.Draw(gen.Bool()), s.Draw(gen.Bool())} })
			},
			func() *rapid.Generator[BoolPair] {
				return rapid.Custom(func(t *rapid.T) BoolPair { return BoolPair{rapid.Bool().Draw(t, "a"), rapid.Bool().Draw(t, "b")} })
			},
			func(b BoolPair) bool { return b.A || b.B }),
		minimal("sum_of_pair_int", "(integers(0, 1000), integers(0, 1000)) with sum > 1000", "(1, 1000)",
			func(p Pair) bool { return p == Pair{1, 1000} }, showPair,
			func() homun.Gen[Pair] { return homunPair(gen.IntRange(0, 1000)) },
			func() *rapid.Generator[Pair] { return rapidPair(rapid.IntRange(0, 1000)) },
			func(p Pair) bool { return p.X+p.Y > 1000 }),
		minimal("sum_of_pair_float", "(floats(0, 1000), floats(0, 1000)) with sum > 1000", "(1, 1000)",
			func(p FloatPair) bool { return p == FloatPair{1, 1000} }, showV[FloatPair],
			func() homun.Gen[FloatPair] {
				f := gen.FloatRange(0.0, 1000.0)
				return homun.Custom(func(s *homun.Source) FloatPair { return FloatPair{s.Draw(f), s.Draw(f)} })
			},
			func() *rapid.Generator[FloatPair] {
				f := rapid.Float64Range(0, 1000)
				return rapid.Custom(func(t *rapid.T) FloatPair { return FloatPair{f.Draw(t, "x"), f.Draw(t, "y")} })
			},
			func(p FloatPair) bool { return p.X+p.Y > 1000 }),
		minimal("sum_of_pair_separated_int", "n1, text, bool, int, n2 drawn in sequence; n1 + n2 > 1000", "(1, 1000)",
			func(p Pair) bool { return p == Pair{1, 1000} }, showPair,
			func() homun.Gen[Pair] {
				n := gen.IntRange(0, 1000)
				return homun.Custom(func(s *homun.Source) Pair {
					a := s.Draw(n)
					s.Draw(homunText(0)())
					s.Draw(gen.Bool())
					s.Draw(gen.Int())
					return Pair{a, s.Draw(n)}
				})
			},
			func() *rapid.Generator[Pair] {
				n := rapid.IntRange(0, 1000)
				return rapid.Custom(func(t *rapid.T) Pair {
					a := n.Draw(t, "n1")
					rapidText(0)().Draw(t, "s")
					rapid.Bool().Draw(t, "b")
					rapid.Int().Draw(t, "i")
					return Pair{a, n.Draw(t, "n2")}
				})
			},
			func(p Pair) bool { return p.X+p.Y > 1000 }),
		lowering("lowering_together_positive", 0, 20, 7),
		lowering("lowering_together_negative", -20, 0, -7),
		lowering("lowering_together_mixed", -10, 10, 3),
		minimal("lowering_together_with_gap", "(integers(-10,10), text(), floats(), integers(-10,10)) with x0 + 3 == x3",
			`(0, "", 0, 3)`,
			func(v GapTuple) bool { return v == GapTuple{0, "", 0, 3} }, showV[GapTuple],
			func() homun.Gen[GapTuple] {
				i := gen.IntRange(-10, 10)
				return homun.Custom(func(s *homun.Source) GapTuple {
					return GapTuple{s.Draw(i), s.Draw(homunText(0)()), s.Draw(gen.Float64()), s.Draw(i)}
				})
			},
			func() *rapid.Generator[GapTuple] {
				i := rapid.IntRange(-10, 10)
				return rapid.Custom(func(t *rapid.T) GapTuple {
					return GapTuple{i.Draw(t, "a"), rapidText(0)().Draw(t, "s"), rapid.Float64().Draw(t, "f"), i.Draw(t, "b")}
				})
			},
			func(v GapTuple) bool { return v.A+3 == v.B }),
		minimal("bound5_redistribute", "5 lists of integers(-100, 0) with max_size=1, total < -150",
			"two singletons {-51, -100} (Hypothesis: ([], [], [], [-51], [-100]))",
			func(x [][]int) bool {
				var vals []int
				for _, s := range x {
					vals = append(vals, s...)
				}
				slices.Sort(vals)
				return slices.Equal(vals, []int{-100, -51})
			}, showV[[][]int],
			func() homun.Gen[[][]int] { return gen.SliceOf(gen.SliceOf(gen.IntRange(-100, 0), 0, 1), 5, 5) },
			func() *rapid.Generator[[][]int] {
				return rapid.SliceOfN(rapid.SliceOfN(rapid.IntRange(-100, 0), 0, 1), 5, 5)
			},
			func(x [][]int) bool {
				t := 0
				for _, s := range x {
					t += sum(s)
				}
				return t < -150
			}),
	}
	for i := range cs {
		cs[i].Suite = "quality"
	}
	return cs
}

// minimal ports minimal(strategy, condition): the property fails when cond holds
// (cond == nil means "any value").
func minimal[T any](name, strategy, optimum string, optimal func(T) bool, show func(T) string,
	hg func() homun.Gen[T], rg func() *rapid.Generator[T], cond func(T) bool) Challenge {
	if cond == nil {
		cond = func(T) bool { return true }
	}
	c := define(name, strategy, optimum, Prop[T]{
		Holds:   func(x T) bool { return !cond(x) },
		Show:    show,
		Optimal: optimal,
	}, hg, rg)
	c.SelfTest = nil // optima are checked against Hypothesis's expected values in quality_test.go
	return c
}

// minIsNotDupe uses assume(), which needs a precondition rather than a condition.
func minIsNotDupe() Challenge {
	target := make([]int, 20)
	for i := range target {
		target[i] = i
	}
	c := define("minimize_multiple_elements_min_is_not_dupe",
		"lists(integers(0, MaxInt)), assume len >= 20, all x[i] >= i", "[0 1 2 ... 19]",
		Prop[[]int]{
			Pre: func(xs []int) bool { return len(xs) >= 20 },
			Holds: func(xs []int) bool {
				for i := range target {
					if xs[i] < target[i] {
						return true
					}
				}
				return false
			},
			Show:    showV[[]int],
			Optimal: func(xs []int) bool { return slices.Equal(xs, target) },
		},
		func() homun.Gen[[]int] { return gen.SliceOf(gen.IntRange(0, math.MaxInt), 0, maxLen) },
		func() *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.IntMin(0), 0, maxLen) },
	)
	c.SelfTest = nil
	return c
}

func lowering(name string, lo, hi, gap int) Challenge {
	want := Pair{0, gap}
	return minimal(name, fmt.Sprintf("(integers(%d, %d), integers(%d, %d)) with x0 + %d == x1", lo, hi, lo, hi, gap),
		showPair(want),
		func(p Pair) bool { return p == want }, showPair,
		func() homun.Gen[Pair] { return homunPair(gen.IntRange(lo, hi)) },
		func() *rapid.Generator[Pair] { return rapidPair(rapid.IntRange(lo, hi)) },
		func(p Pair) bool { return p.X+gap == p.Y })
}

// ---------------------------------------------------------------------------
// value types and shared generators

// ListAndInt is (lists(integers()), integers()).
type ListAndInt struct {
	Xs []int
	N  int
}

// BoolPair is fixed_dictionaries({"a": booleans(), "b": booleans()}).
type BoolPair struct{ A, B bool }

// FloatPair is two floats.
type FloatPair struct{ X, Y float64 }

// GapTuple is (int, text, float, int).
type GapTuple struct {
	A int
	S string
	F float64
	B int
}

func homunText(minRunes int) func() homun.Gen[string] {
	return func() homun.Gen[string] { return gen.StringUTF8(minRunes, maxLen) }
}

func rapidText(minRunes int) func() *rapid.Generator[string] {
	return func() *rapid.Generator[string] { return rapid.StringN(minRunes, maxLen, -1) }
}

func homunInts() homun.Gen[[]int]        { return gen.SliceOf(gen.Int(), 0, maxLen) }
func rapidInts() *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Int(), 0, maxLen) }
func homunBoolLists() homun.Gen[[][]bool] {
	return gen.SliceOf(gen.SliceOf(gen.Bool(), 0, maxLen), 0, maxLen)
}
func rapidBoolLists() *rapid.Generator[[][]bool] {
	return rapid.SliceOfN(rapid.SliceOfN(rapid.Bool(), 0, maxLen), 0, maxLen)
}

func homunIntJustList() homun.Gen[[]int] {
	return gen.Int().FlatMap(func(x int) homun.Gen[[]int] { return gen.SliceOf(gen.Const(x), 0, maxLen) })
}

func rapidIntJustList() *rapid.Generator[[]int] {
	return rbind(rapid.Int(), func(x int) *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Just(x), 0, maxLen) })
}

func homunListAndInt() homun.Gen[ListAndInt] {
	return homun.Custom(func(s *homun.Source) ListAndInt {
		return ListAndInt{s.Draw(homunInts()), s.Draw(gen.Int())}
	})
}

func rapidListAndInt() *rapid.Generator[ListAndInt] {
	return rapid.Custom(func(t *rapid.T) ListAndInt {
		return ListAndInt{rapidInts().Draw(t, "xs"), rapid.Int().Draw(t, "n")}
	})
}

func homunPair(g homun.Gen[int]) homun.Gen[Pair] {
	return homun.Custom(func(s *homun.Source) Pair { return Pair{s.Draw(g), s.Draw(g)} })
}

func rapidPair(g *rapid.Generator[int]) *rapid.Generator[Pair] {
	return rapid.Custom(func(t *rapid.T) Pair { return Pair{g.Draw(t, "x"), g.Draw(t, "y")} })
}

// rbind is flatmap for rapid, which has no FlatMap combinator.
func rbind[A, B any](g *rapid.Generator[A], f func(A) *rapid.Generator[B]) *rapid.Generator[B] {
	return rapid.Custom(func(t *rapid.T) B { return f(g.Draw(t, "a")).Draw(t, "b") })
}

// ---------------------------------------------------------------------------
// helpers

func eq[T comparable](want T) func(T) bool { return func(x T) bool { return x == want } }
func showV[T any](x T) string              { return fmt.Sprint(x) }
func showQ(s string) string                { return fmt.Sprintf("%q", s) }
func showPair(p Pair) string               { return fmt.Sprintf("(%d, %d)", p.X, p.Y) }
func showLI(v ListAndInt) string           { return fmt.Sprintf("(%v, %d)", v.Xs, v.N) }

func allZero[T comparable](xs []T) bool {
	var zero T
	return !slices.ContainsFunc(xs, func(v T) bool { return v != zero })
}

func allSame[T comparable](xs []T) bool {
	return len(xs) == 0 || !slices.ContainsFunc(xs, func(v T) bool { return v != xs[0] })
}

func sortedCopy(xs []int) []int { s := slices.Clone(xs); slices.Sort(s); return s }

func sum(xs []int) int {
	t := 0
	for _, v := range xs {
		t += v
	}
	return t
}

func count(xs []int, v int) int {
	n := 0
	for _, x := range xs {
		if x == v {
			n++
		}
	}
	return n
}

func distinctCount[T comparable](xs []T) int {
	m := map[T]bool{}
	for _, v := range xs {
		m[v] = true
	}
	return len(m)
}

func maxCount[T comparable](xs []T) int {
	m := map[T]int{}
	best := 0
	for _, v := range xs {
		m[v]++
		best = max(best, m[v])
	}
	return best
}

// cmpBools orders bool slices like Python lists (False < True, prefix first).
func cmpBools(a, b []bool) int {
	return slices.CompareFunc(a, b, func(x, y bool) int {
		return cmp.Compare(b2i(x), b2i(y))
	})
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// buggyRLERoundTrip is decode(encode(s)) with the original's missing `count = 1`.
func buggyRLERoundTrip(s string) string {
	rs := []rune(s)
	if len(rs) == 0 {
		return ""
	}
	type entry struct {
		n int
		r rune
	}
	var out []entry
	count, havePrev := 1, false
	var prev rune
	for _, r := range rs {
		if !havePrev || r != prev {
			if havePrev {
				out = append(out, entry{count, prev})
			}
			// BUG (preserved from the original): count is not reset to 1.
			prev, havePrev = r, true
		} else {
			count++
		}
	}
	out = append(out, entry{count, rs[len(rs)-1]})
	var b []rune
	for _, e := range out {
		for range e.n {
			b = append(b, e.r)
		}
	}
	return string(b)
}
