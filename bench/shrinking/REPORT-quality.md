# Shrink quality report

- Tests ported from Hypothesis's [test_shrink_quality.py](https://github.com/HypothesisWorks/hypothesis/blob/a9914c7/hypothesis/tests/quality/test_shrink_quality.py) (commit a9914c7). Each optimum is restated so that it does not depend on Hypothesis's own value ordering.

Every library runs with identical generators, seeds and length bounds.

| Setting | Value |
|---|---|
| Trials per challenge | 100 (seeds 1..100) |
| Checks per trial | 10000 |
| List length bound | 100 |
| Shrink budgets | library defaults |
| homun | `v0.4.0` (commit `1dccfcd`) |
| rapid | v1.3.0 |
| Go | go1.27.4 darwin/arm64 |

**Optimal** is the share of found failures that shrank to the optimum given per challenge. **Distinct** counts the different final counterexamples (1 means perfectly normalized). **Shrink evals** are property evaluations after the first failure, including each library's final replay. The better value of each metric is in bold; a parenthesised count means not every trial found a failure.

## Summary

| Overall | homun | rapid |
|---|---:|---:|
| Optimal (all found failures) | **100.0% (4600/4600)** | 79.4% (3650/4599) |
| Challenges always optimal | **46/46** | 34/46 |
| Challenges always the same result | **40/46** | 25/46 |
| Failures found | **4600/4600** | 4599/4600 |
| Mean shrink evals per failure | **90** | 4340 |
| Total time | **1.75s** | 39.51s |

| Challenge | Optimal<br>homun | Optimal<br>rapid | Distinct<br>homun | Distinct<br>rapid | Shrink evals<br>homun | Shrink evals<br>rapid | Median time<br>homun | Median time<br>rapid |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| integers_from_minimizes_leftwards | 100% | 100% | 1 | 1 | **3** | 8 | **13µs** | 31µs |
| minimize_bounded_integers_to_zero | 100% | 100% | 1 | 1 | **3** | 8 | **12µs** | 28µs |
| minimize_bounded_integers_to_positive | 100% | 100% | **1** | 2 | **6** | 109 | **18µs** | 39µs |
| perfectly_shrinks_integers_pos | 100% | 100% | 1 | 1 | **152** | 1032 | **348µs** | 862µs |
| perfectly_shrinks_integers_neg | 100% | 100% | 1 | 1 | **152** | 1241 | **277µs** | 1ms |
| one_of_slip | 100% | 100% | 1 | 1 | **4** | 13 | **15µs** | 44µs |
| minimize_string_to_empty | 100% | 100% | 1 | 1 | **2** | 14 | **7µs** | 39µs |
| minimize_longer_string | 100% | 100% | 1 | 1 | **67** | 7017 | **233µs** | 9ms |
| minimize_longer_list_of_strings | 100% | 100% | 1 | 1 | **165** | 6285 | **800µs** | 10.2ms |
| run_length_encoding | 100% | 100% | **8** | 20 | **55** | 3075 | **173µs** | 3.2ms |
| minimize_duplicated_characters_within_a_choice | 100% | 100% | **2** | 13 | **73** | 5457 | **402µs** | 4.2ms |
| minimize_3_set | 100% | 100% | **1** | 2 | **43** | 3473 | **79µs** | 3.5ms |
| minimize_sets_sampled_from | **100%** | 93% | **1** | 2 | **35** | 999 | **63µs** | 5ms |
| dictionary | 100% | 100% | **1** | 2 | **58** | 3498 | **111µs** | 4.6ms |
| minimize_multi_key_dicts | 100% | 100% | 1 | 1 | **6** | 181 | **21µs** | 246µs |
| find_large_union_list | **100%** | 35% | **37** | 38 | **697** | 24548 | **1.9ms** | 44.9ms |
| can_simplify_flatmap_with_bounded_left_hand_size | 100% | 100% | 1 | 1 | **20** | 6288 | **117µs** | 8.9ms |
| can_simplify_across_flatmap_of_just | 100% | 100% | 1 | 1 | **3** | 14 | **13µs** | 60µs |
| can_simplify_on_right_hand_strategy_of_flatmap | 100% | 100% | 1 | 1 | **3** | 25 | **13µs** | 87µs |
| can_ignore_left_hand_side_of_flatmap | 100% | 100% | 1 | 1 | **65** | 6316 | **250µs** | 10.1ms |
| can_simplify_on_both_sides_of_flatmap | 100% | 100% | 1 | 1 | **23** | 6303 | **141µs** | 9.2ms |
| flatmap_rectangles | 100% | 100% | 1 | 1 | **14** | 1311 | **60µs** | 2.8ms |
| minimize_multiple_elements_in_large_int_range | 100% | 100% | 1 | 1 | **134** | 13041 | **1.3ms** | 25.1ms |
| minimize_multiple_elements_min_is_not_dupe | 100% | 100% | 1 | 1 | **565** | 38088 | **2.1ms** | 130.8ms |
| containment_0 | **100%** | 21% | **1** | 10 | **16** | 1334 | **61µs** | 2ms |
| containment_1000 | **100%** | 0% (99/100 found) | **1** | 2 | **447** | 2307 | **1.2ms** | 3.3ms |
| duplicate_containment | **100%** | 18% | **1** | 13 | **19** | 1911 | **246µs** | 2.6ms |
| reordering_bytes | 100% | 100% | 3 | **2** | **86** | 5099 | **102µs** | 4.3ms |
| minimize_long_list | 100% | 100% | 1 | 1 | **279** | 14599 | **4.8ms** | 48.7ms |
| minimize_list_of_longish_lists | 100% | 100% | 1 | 1 | **219** | 15820 | **787µs** | 17.7ms |
| minimize_list_of_fairly_non_unique_ints | 100% | 100% | **1** | 11 | **31** | 1764 | **55µs** | 1.6ms |
| list_with_complex_sorting_structure | 100% | 100% | 1 | 1 | **76** | 6101 | **138µs** | 5.7ms |
| list_with_wide_gap | 100% | 100% | **1** | 7 | **38** | 2518 | **65µs** | 2.3ms |
| minimize_list_of_lists | 100% | 100% | 1 | 1 | **58** | 3858 | **115µs** | 5.4ms |
| minimize_list_of_tuples | 100% | 100% | 1 | 1 | **15** | 1284 | **38µs** | 1.5ms |
| lists_forced_near_top | 100% | 100% | 1 | 1 | **40** | 450 | **95µs** | 1.2ms |
| minimize_namedtuple | 100% | 100% | **1** | 2 | **20** | 194 | **27µs** | 285µs |
| minimize_dict | 100% | 100% | 2 | **1** | **3** | 7 | **8µs** | 31µs |
| sum_of_pair_int | **100%** | 17% | **1** | 24 | **46** | 1702 | **42µs** | 1.6ms |
| sum_of_pair_float | 100% | 100% | 1 | 1 | **146** | 1038 | **154µs** | 2.5ms |
| sum_of_pair_separated_int | **100%** | 15% | **1** | 20 | **57** | 1769 | **69µs** | 2.2ms |
| lowering_together_positive | **100%** | 20% | **1** | 12 | **15** | 1101 | **29µs** | 989µs |
| lowering_together_negative | **100%** | 20% | **1** | 12 | **16** | 1101 | **29µs** | 1ms |
| lowering_together_mixed | **100%** | 2% | **1** | 16 | **20** | 1060 | **32µs** | 1ms |
| lowering_together_with_gap | **100%** | 0% | **1** | 14 | **28** | 1075 | **61µs** | 1.6ms |
| bound5_redistribute | **100%** | 9% | **10** | 28 | **99** | 5172 | **106µs** | 6.7ms |

## Details

### integers_from_minimizes_leftwards

integers(min_value=101).

Optimum: 101.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 13µs / 70µs (median / max).

- `101` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 8 / 9 (mean / max), time 31µs / 404µs (median / max).

- `101` (100%) ✓

### minimize_bounded_integers_to_zero

integers(-10, 10).

Optimum: 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 12µs / 23µs (median / max).

- `0` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 8 / 9 (mean / max), time 28µs / 162µs (median / max).

- `0` (100%) ✓

### minimize_bounded_integers_to_positive

integers(-10, 10).filter(x != 0).

Optimum: ±1 (Hypothesis: 1).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 6 / 8 (mean / max), time 18µs / 171µs (median / max).

- `1` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 109 / 390 (mean / max), time 39µs / 2.3ms (median / max).

- `1` (92%) ✓
- `-1` (8%) ✓

### perfectly_shrinks_integers_pos

integers() with x >= 1234567.

Optimum: 1234567.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 152 / 155 (mean / max), time 348µs / 691µs (median / max).

- `1234567` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1032 / 1201 (mean / max), time 862µs / 1.2ms (median / max).

- `1234567` (100%) ✓

### perfectly_shrinks_integers_neg

integers() with x <= -1234567.

Optimum: -1234567.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 152 / 158 (mean / max), time 277µs / 606µs (median / max).

- `-1234567` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1241 / 1567 (mean / max), time 1ms / 1.4ms (median / max).

- `-1234567` (100%) ✓

### one_of_slip

integers(101, 200) | integers(0, 100).

Optimum: 101.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 4 / 4 (mean / max), time 15µs / 48µs (median / max).

- `101` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 13 / 15 (mean / max), time 44µs / 281µs (median / max).

- `101` (100%) ✓

### minimize_string_to_empty

text().

Optimum: "".

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 2 / 5 (mean / max), time 7µs / 32µs (median / max).

- `""` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 45 (mean / max), time 39µs / 499µs (median / max).

- `""` (100%) ✓

### minimize_longer_string

text() with len >= 10.

Optimum: 10 copies of one character (Hypothesis: "0"*10).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 67 / 79 (mean / max), time 233µs / 566µs (median / max).

- `"aaaaaaaaaa"` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 7017 / 9897 (mean / max), time 9ms / 12.9ms (median / max).

- `"AAAAAAAAAA"` (100%) ✓

### minimize_longer_list_of_strings

lists(text()) with len >= 10.

Optimum: 10 empty strings.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 165 / 290 (mean / max), time 800µs / 1.9ms (median / max).

- `[         ]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6285 / 6829 (mean / max), time 10.2ms / 12.6ms (median / max).

- `[         ]` (100%) ✓

### run_length_encoding

text() where a buggy RLE round trip differs.

Optimum: 3 runes "aab"-shaped (Hypothesis: "001").

**homun**: found 100/100, optimal 100%, 8 distinct, shrink evals 55 / 129 (mean / max), time 173µs / 616µs (median / max).

- `"bba"` (72%) ✓
- `"\x00\x00a"` (15%) ✓
- `"aab"` (7%) ✓
- `"\n\na"` (2%) ✓
- `"))a"` (1%) ✓
- … 3 more

**rapid**: found 100/100, optimal 100%, 20 distinct, shrink evals 3075 / 5431 (mean / max), time 3.2ms / 6.4ms (median / max).

- `"aaA"` (20%) ✓
- `"??A"` (16%) ✓
- `"AAa"` (14%) ✓
- `"��A"` (12%) ✓
- `"~~A"` (7%) ✓
- … 15 more

### minimize_duplicated_characters_within_a_choice

text(min_size=1), a rune 3+ times and 2+ distinct runes.

Optimum: 4 runes, one repeated 3 times (Hypothesis: "0001").

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 73 / 129 (mean / max), time 402µs / 891µs (median / max).

- `"aaab"` (71%) ✓
- `"aaa\x00"` (29%) ✓

**rapid**: found 100/100, optimal 100%, 13 distinct, shrink evals 5457 / 11061 (mean / max), time 4.2ms / 11ms (median / max).

- `"AAAa"` (36%) ✓
- `"Aaaa"` (24%) ✓
- `"A???"` (9%) ✓
- `"A~~~"` (8%) ✓
- `"A���"` (7%) ✓
- … 8 more

### minimize_3_set

sets(integers()) with len >= 3.

Optimum: {0, 1, 2} or {-1, 0, 1}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 43 / 68 (mean / max), time 79µs / 361µs (median / max).

- `[0 1 -1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3473 / 4841 (mean / max), time 3.5ms / 4.4ms (median / max).

- `[0 1 2]` (94%) ✓
- `[0 1 -1]` (6%) ✓

### minimize_sets_sampled_from

sets(sampled_from(range(10)), min_size=3).

Optimum: {0, 1, 2}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 35 / 74 (mean / max), time 63µs / 364µs (median / max).

- `[0 1 2]` (100%) ✓

**rapid**: found 100/100, optimal 93%, 2 distinct, shrink evals 999 / 1729 (mean / max), time 5ms / 8.7ms (median / max).

- `[0 1 2]` (93%) ✓
- `[0 1 9]` (7%)

### dictionary

dictionaries(integers(), text()) with len >= 3.

Optimum: 3 entries, all values "", keys contiguous through 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 58 / 317 (mean / max), time 111µs / 731µs (median / max).

- `map[-1: 0: 1:]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3498 / 5366 (mean / max), time 4.6ms / 6ms (median / max).

- `map[-1: 0: 1:]` (52%) ✓
- `map[0: 1: 2:]` (48%) ✓

### minimize_multi_key_dicts

dictionaries(booleans(), booleans()), non-empty.

Optimum: {false: false}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 6 / 10 (mean / max), time 21µs / 34µs (median / max).

- `map[false:false]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 181 / 195 (mean / max), time 246µs / 555µs (median / max).

- `map[false:false]` (100%) ✓

### find_large_union_list

lists(sets(integers(), min_size=1), min_size=1), union >= 10.

Optimum: one set of 10 consecutive integers.

**homun**: found 100/100, optimal 100%, 37 distinct, shrink evals 697 / 856 (mean / max), time 1.9ms / 2.5ms (median / max).

- `[[0 1 -1 2 -2 3 -3 4 -4 5]]` (55%) ✓
- `[[1 -1 2 -2 0 3 -3 4 -4 5]]` (5%) ✓
- `[[1 -1 2 -2 3 -3 4 0 -4 5]]` (4%) ✓
- `[[0 -1 2 -2 3 -3 4 1 -4 5]]` (2%) ✓
- `[[0 1 -1 2 5 -2 3 -3 4 -4]]` (2%) ✓
- … 32 more

**rapid**: found 100/100, optimal 35%, 38 distinct, shrink evals 24548 / 38689 (mean / max), time 44.9ms / 69.9ms (median / max).

- `[[0 1 2 3 4 5 6 7 8 9]]` (16%) ✓
- `[[0 1 2 3 4 5 6 7 8 -1]]` (16%) ✓
- `[[0] [1 2 3 4 5 6 7 8 -1]]` (8%)
- `[[0 1 2 3 4 5 6] [7 8 9]]` (5%)
- `[[0] [1 2 3 4 5 6 7 8 9]]` (5%)
- … 33 more

### can_simplify_flatmap_with_bounded_left_hand_size

booleans().flatmap(x -> lists(just(x))) with len >= 10.

Optimum: 10 x false.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 20 / 25 (mean / max), time 117µs / 538µs (median / max).

- `[false false false false false false false false false false]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6288 / 6756 (mean / max), time 8.9ms / 10.1ms (median / max).

- `[false false false false false false false false false false]` (100%) ✓

### can_simplify_across_flatmap_of_just

integers().flatmap(just).

Optimum: 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 13µs / 43µs (median / max).

- `0` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 15 (mean / max), time 60µs / 327µs (median / max).

- `0` (100%) ✓

### can_simplify_on_right_hand_strategy_of_flatmap

integers().flatmap(x -> lists(just(x))).

Optimum: [].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 6 (mean / max), time 13µs / 35µs (median / max).

- `[]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 25 / 71 (mean / max), time 87µs / 494µs (median / max).

- `[]` (100%) ✓

### can_ignore_left_hand_side_of_flatmap

integers().flatmap(_ -> lists(integers())) with len >= 10.

Optimum: 10 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 65 / 76 (mean / max), time 250µs / 599µs (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6316 / 6862 (mean / max), time 10.1ms / 11.3ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### can_simplify_on_both_sides_of_flatmap

integers().flatmap(x -> lists(just(x))) with len >= 10.

Optimum: 10 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 23 / 25 (mean / max), time 141µs / 674µs (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6303 / 6776 (mean / max), time 9.2ms / 11ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### flatmap_rectangles

integers(0, 10).flatmap(w -> lists(lists(sampled_from("ab"), size=w))) containing [a b].

Optimum: [[a b]].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 18 (mean / max), time 60µs / 803µs (median / max).

- `[[a b]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1311 / 3866 (mean / max), time 2.8ms / 6ms (median / max).

- `[[a b]]` (100%) ✓

### minimize_multiple_elements_in_large_int_range

lists(int64) with len >= 20 (Hypothesis: ±2**256).

Optimum: 20 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 134 / 155 (mean / max), time 1.3ms / 2.5ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 13041 / 13698 (mean / max), time 25.1ms / 39ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### minimize_multiple_elements_min_is_not_dupe

lists(integers(0, MaxInt)), assume len >= 20, all x[i] >= i.

Optimum: [0 1 2 ... 19].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 565 / 583 (mean / max), time 2.1ms / 2.9ms (median / max).

- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 38088 / 40231 (mean / max), time 130.8ms / 166.7ms (median / max).

- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19]` (100%) ✓

### containment_0

(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 0.

Optimum: ([0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 16 / 148 (mean / max), time 61µs / 572µs (median / max).

- `([0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 21%, 10 distinct, shrink evals 1334 / 2268 (mean / max), time 2ms / 2.8ms (median / max).

- `([1], 1)` (29%)
- `([3], 3)` (28%)
- `([0], 0)` (21%) ✓
- `([2], 2)` (8%)
- `([9223372036854775807], 9223372036854775807)` (7%)
- … 5 more

### containment_1000

(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 1000.

Optimum: ([1000], 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 447 / 454 (mean / max), time 1.2ms / 2.8ms (median / max).

- `([1000], 1000)` (100%) ✓

**rapid**: found 99/100, optimal 0%, 2 distinct, shrink evals 2307 / 2621 (mean / max), time 3.3ms / 8.2ms (median / max).

- `([9223372036854775807], 9223372036854775807)` (98%)
- `([12042], 12042)` (1%)
- _no failure found_ (1 trials)

### duplicate_containment

(lists(integers()), integers()) with x[0].count(x[1]) > 1.

Optimum: ([0 0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 19 / 238 (mean / max), time 246µs / 834µs (median / max).

- `([0 0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 18%, 13 distinct, shrink evals 1911 / 4262 (mean / max), time 2.6ms / 6.6ms (median / max).

- `([1 1], 1)` (28%)
- `([-1 -1], -1)` (20%)
- `([0 0], 0)` (18%) ✓
- `([-2 -2], -2)` (14%)
- `([-3 -3], -3)` (4%)
- … 8 more

### reordering_bytes

lists(integers()) with sum >= 10 and len >= 3.

Optimum: 3 elements, sorted.

**homun**: found 100/100, optimal 100%, 3 distinct, shrink evals 86 / 334 (mean / max), time 102µs / 1ms (median / max).

- `[0 0 10]` (90%) ✓
- `[0 1 9]` (9%) ✓
- `[1 1 8]` (1%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 5099 / 6572 (mean / max), time 4.3ms / 5.8ms (median / max).

- `[0 0 10]` (97%) ✓
- `[0 1 9]` (3%) ✓

### minimize_long_list

lists(booleans(), min_size=50) with len >= 70.

Optimum: 70 x false.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 279 / 308 (mean / max), time 4.8ms / 5.7ms (median / max).

- `[false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false f…` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14599 / 15106 (mean / max), time 48.7ms / 53ms (median / max).

- `[false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false f…` (100%) ✓

### minimize_list_of_longish_lists

lists(lists(booleans())), >= 5 inner lists with a true and len >= 2.

Optimum: 5 x [false true].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 219 / 335 (mean / max), time 787µs / 1.1ms (median / max).

- `[[false true] [false true] [false true] [false true] [false true]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 15820 / 16493 (mean / max), time 17.7ms / 24.6ms (median / max).

- `[[false true] [false true] [false true] [false true] [false true]]` (100%) ✓

### minimize_list_of_fairly_non_unique_ints

lists(integers()) with a duplicate.

Optimum: 2 elements.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 31 / 161 (mean / max), time 55µs / 591µs (median / max).

- `[0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 11 distinct, shrink evals 1764 / 3219 (mean / max), time 1.6ms / 3.1ms (median / max).

- `[1 1]` (31%) ✓
- `[-1 -1]` (18%) ✓
- `[-2 -2]` (18%) ✓
- `[-3 -3]` (11%) ✓
- `[0 0]` (10%) ✓
- … 6 more

### list_with_complex_sorting_structure

lists(lists(booleans())) with [reversed(t) for t in x] > x and len > 3.

Optimum: 4 inner lists.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 76 / 117 (mean / max), time 138µs / 519µs (median / max).

- `[[] [] [] [false true]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6101 / 6364 (mean / max), time 5.7ms / 7.8ms (median / max).

- `[[] [] [] [false true]]` (100%) ✓

### list_with_wide_gap

lists(integers()) with max(x) > min(x) + 10 > 0.

Optimum: 2 elements exactly 11 apart.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 38 / 62 (mean / max), time 65µs / 394µs (median / max).

- `[0 11]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 7 distinct, shrink evals 2518 / 4070 (mean / max), time 2.3ms / 3.5ms (median / max).

- `[0 11]` (78%) ✓
- `[9 -2]` (9%) ✓
- `[8 -3]` (7%) ✓
- `[7 -4]` (2%) ✓
- `[10 -1]` (2%) ✓
- … 2 more

### minimize_list_of_lists

lists(lists(integers())) with >= 3 non-empty.

Optimum: [[0] [0] [0]].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 58 / 75 (mean / max), time 115µs / 442µs (median / max).

- `[[0] [0] [0]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 3858 / 4474 (mean / max), time 5.4ms / 8.2ms (median / max).

- `[[0] [0] [0]]` (100%) ✓

### minimize_list_of_tuples

lists(tuples(integers(), integers())) with len >= 2.

Optimum: [(0,0) (0,0)].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 15 / 18 (mean / max), time 38µs / 227µs (median / max).

- `[{0 0} {0 0}]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1284 / 1474 (mean / max), time 1.5ms / 1.7ms (median / max).

- `[{0 0} {0 0}]` (100%) ✓

### lists_forced_near_top

lists(integers(), min_size=5, max_size=7) with len == 7.

Optimum: 7 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 40 / 41 (mean / max), time 95µs / 395µs (median / max).

- `[0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 450 / 467 (mean / max), time 1.2ms / 1.3ms (median / max).

- `[0 0 0 0 0 0 0]` (100%) ✓

### minimize_namedtuple

builds(T, integers(), integers()) with a < b.

Optimum: b == a + 1.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 20 / 146 (mean / max), time 27µs / 241µs (median / max).

- `(0, 1)` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 194 / 566 (mean / max), time 285µs / 946µs (median / max).

- `(-1, 0)` (57%) ✓
- `(0, 1)` (43%) ✓

### minimize_dict

fixed_dictionaries({a: booleans(), b: booleans()}) with a or b.

Optimum: exactly one true.

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 3 / 4 (mean / max), time 8µs / 194µs (median / max).

- `{false true}` (69%) ✓
- `{true false}` (31%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 7 / 8 (mean / max), time 31µs / 187µs (median / max).

- `{false true}` (100%) ✓

### sum_of_pair_int

(integers(0, 1000), integers(0, 1000)) with sum > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 46 / 89 (mean / max), time 42µs / 341µs (median / max).

- `(1, 1000)` (100%) ✓

**rapid**: found 100/100, optimal 17%, 24 distinct, shrink evals 1702 / 2281 (mean / max), time 1.6ms / 2.9ms (median / max).

- `(1, 1000)` (17%) ✓
- `(296, 705)` (10%)
- `(13, 988)` (9%)
- `(99, 902)` (9%)
- `(221, 780)` (9%)
- … 19 more

### sum_of_pair_float

(floats(0, 1000), floats(0, 1000)) with sum > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 146 / 351 (mean / max), time 154µs / 667µs (median / max).

- `{1 1000}` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1038 / 1867 (mean / max), time 2.5ms / 3.8ms (median / max).

- `{1 1000}` (100%) ✓

### sum_of_pair_separated_int

n1, text, bool, int, n2 drawn in sequence; n1 + n2 > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 57 / 100 (mean / max), time 69µs / 386µs (median / max).

- `(1, 1000)` (100%) ✓

**rapid**: found 100/100, optimal 15%, 20 distinct, shrink evals 1769 / 2305 (mean / max), time 2.2ms / 3.6ms (median / max).

- `(1, 1000)` (15%) ✓
- `(17, 984)` (10%)
- `(386, 615)` (10%)
- `(89, 912)` (9%)
- `(372, 629)` (9%)
- … 15 more

### lowering_together_positive

(integers(0, 20), integers(0, 20)) with x0 + 7 == x1.

Optimum: (0, 7).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 15 / 20 (mean / max), time 29µs / 197µs (median / max).

- `(0, 7)` (100%) ✓

**rapid**: found 100/100, optimal 20%, 12 distinct, shrink evals 1101 / 1555 (mean / max), time 989µs / 3.5ms (median / max).

- `(0, 7)` (20%) ✓
- `(13, 20)` (19%)
- `(7, 14)` (11%)
- `(8, 15)` (10%)
- `(1, 8)` (8%)
- … 7 more

### lowering_together_negative

(integers(-20, 0), integers(-20, 0)) with x0 + -7 == x1.

Optimum: (0, -7).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 16 / 20 (mean / max), time 29µs / 291µs (median / max).

- `(0, -7)` (100%) ✓

**rapid**: found 100/100, optimal 20%, 12 distinct, shrink evals 1101 / 1555 (mean / max), time 1ms / 3.4ms (median / max).

- `(0, -7)` (20%) ✓
- `(-13, -20)` (19%)
- `(-7, -14)` (11%)
- `(-8, -15)` (10%)
- `(-1, -8)` (8%)
- … 7 more

### lowering_together_mixed

(integers(-10, 10), integers(-10, 10)) with x0 + 3 == x1.

Optimum: (0, 3).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 20 / 26 (mean / max), time 32µs / 217µs (median / max).

- `(0, 3)` (100%) ✓

**rapid**: found 100/100, optimal 2%, 16 distinct, shrink evals 1060 / 1936 (mean / max), time 1ms / 1.9ms (median / max).

- `(-4, -1)` (16%)
- `(-3, 0)` (11%)
- `(-8, -5)` (11%)
- `(1, 4)` (10%)
- `(2, 5)` (10%)
- … 11 more

### lowering_together_with_gap

(integers(-10,10), text(), floats(), integers(-10,10)) with x0 + 3 == x3.

Optimum: (0, "", 0, 3).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 28 / 38 (mean / max), time 61µs / 362µs (median / max).

- `{0  0 3}` (100%) ✓

**rapid**: found 100/100, optimal 0%, 14 distinct, shrink evals 1075 / 1825 (mean / max), time 1.6ms / 3.8ms (median / max).

- `{3  1 6}` (24%)
- `{-4  1 -1}` (14%)
- `{-3  1 0}` (12%)
- `{-2  1 1}` (11%)
- `{7  1 10}` (9%)
- … 9 more

### bound5_redistribute

5 lists of integers(-100, 0) with max_size=1, total < -150.

Optimum: two singletons {-51, -100} (Hypothesis: ([], [], [], [-51], [-100])).

**homun**: found 100/100, optimal 100%, 10 distinct, shrink evals 99 / 277 (mean / max), time 106µs / 583µs (median / max).

- `[[] [] [] [-51] [-100]]` (22%) ✓
- `[[] [] [-51] [-100] []]` (14%) ✓
- `[[-51] [] [-100] [] []]` (10%) ✓
- `[[] [-51] [] [-100] []]` (9%) ✓
- `[[] [-51] [] [] [-100]]` (9%) ✓
- … 5 more

**rapid**: found 100/100, optimal 9%, 28 distinct, shrink evals 5172 / 7627 (mean / max), time 6.7ms / 10.7ms (median / max).

- `[[] [] [] [-53] [-98]]` (17%)
- `[[] [] [] [-61] [-90]]` (12%)
- `[[] [] [] [-51] [-100]]` (9%) ✓
- `[[] [] [] [-74] [-77]]` (7%)
- `[[] [] [] [-66] [-85]]` (6%)
- … 23 more
