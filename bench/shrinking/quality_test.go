package main

import (
	"strings"
	"testing"
)

// hypothesisExpected holds, per ported test, the value Hypothesis itself asserts (or,
// where it asserts only a shape, one value of that shape). Each must pass the
// challenge's precondition, falsify its property and be judged optimal; otherwise the
// library-neutral restatement in quality.go has drifted from the original test.
var hypothesisExpected = map[string]any{
	"integers_from_minimizes_leftwards":                101,
	"minimize_bounded_integers_to_zero":                0,
	"minimize_bounded_integers_to_positive":            1,
	"perfectly_shrinks_integers_pos":                   1234567,
	"perfectly_shrinks_integers_neg":                   -1234567,
	"one_of_slip":                                      101,
	"minimize_string_to_empty":                         "",
	"minimize_longer_string":                           strings.Repeat("0", 10),
	"minimize_longer_list_of_strings":                  make([]string, 10),
	"run_length_encoding":                              "001",
	"minimize_duplicated_characters_within_a_choice":   "0001",
	"minimize_3_set":                                   []int{0, 1, 2},
	"minimize_sets_sampled_from":                       []int{0, 1, 2},
	"dictionary":                                       map[int]string{-1: "", 0: "", 1: ""},
	"minimize_multi_key_dicts":                         map[bool]bool{false: false},
	"find_large_union_list":                            [][]int{{0, 1, -1, 2, -2, 3, -3, 4, -4, 5}},
	"can_simplify_flatmap_with_bounded_left_hand_size": make([]bool, 10),
	"can_simplify_across_flatmap_of_just":              0,
	"can_simplify_on_right_hand_strategy_of_flatmap":   []int{},
	"can_ignore_left_hand_side_of_flatmap":             make([]int, 10),
	"can_simplify_on_both_sides_of_flatmap":            make([]int, 10),
	"flatmap_rectangles":                               [][]string{{"a", "b"}},
	"minimize_multiple_elements_in_large_int_range":    make([]int64, 20),
	"minimize_multiple_elements_min_is_not_dupe":       []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19},
	"containment_0":                                    ListAndInt{[]int{0}, 0},
	"containment_1000":                                 ListAndInt{[]int{1000}, 1000},
	"duplicate_containment":                            ListAndInt{[]int{0, 0}, 0},
	"reordering_bytes":                                 []int{0, 0, 10},
	"minimize_long_list":                               make([]bool, 70),
	"minimize_list_of_longish_lists":                   [][]bool{{false, true}, {false, true}, {false, true}, {false, true}, {false, true}},
	"minimize_list_of_fairly_non_unique_ints":          []int{0, 0},
	"list_with_complex_sorting_structure":              [][]bool{{}, {}, {}, {false, true}},
	"list_with_wide_gap":                               []int{0, 11},
	"minimize_list_of_lists":                           [][]int{{0}, {0}, {0}},
	"minimize_list_of_tuples":                          []Pair{{}, {}},
	"lists_forced_near_top":                            make([]int, 7),
	"minimize_namedtuple":                              Pair{0, 1},
	"minimize_dict":                                    BoolPair{false, true},
	"sum_of_pair_int":                                  Pair{1, 1000},
	"sum_of_pair_float":                                FloatPair{1, 1000},
	"sum_of_pair_separated_int":                        Pair{1, 1000},
	"lowering_together_positive":                       Pair{0, 7},
	"lowering_together_negative":                       Pair{0, -7},
	"lowering_together_mixed":                          Pair{0, 3},
	"lowering_together_with_gap":                       GapTuple{0, "", 0, 3},
	"bound5_redistribute":                              [][]int{{}, {}, {}, {-51}, {-100}},
}

func TestQualityOptimaMatchHypothesis(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range QualityChallenges() {
		seen[c.Name] = true
		want, ok := hypothesisExpected[c.Name]
		if !ok {
			t.Errorf("%s: no Hypothesis expected value recorded", c.Name)
			continue
		}
		if err := c.Check(want); err != nil {
			t.Error(err)
		}
	}
	for name := range hypothesisExpected {
		if !seen[name] {
			t.Errorf("expected value for unknown challenge %q", name)
		}
	}
}

func TestChallengeNamesUniqueAcrossSuites(t *testing.T) {
	seen := map[string]string{}
	for _, c := range append(Challenges(), QualityChallenges()...) {
		if prev, ok := seen[c.Name]; ok {
			t.Errorf("challenge %q appears in suites %q and %q", c.Name, prev, c.Suite)
		}
		seen[c.Name] = c.Suite
	}
}

func TestBuggyRLE(t *testing.T) {
	for s, ok := range map[string]bool{"": true, "0": true, "00": true, "01": true, "010": true, "011": true, "001": false} {
		if got := buggyRLERoundTrip(s) == s; got != ok {
			t.Errorf("round trip of %q preserved=%v, want %v", s, got, ok)
		}
	}
}
