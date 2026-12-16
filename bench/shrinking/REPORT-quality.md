# Shrink quality report

- Tests ported from Hypothesis's [test_shrink_quality.py](https://github.com/HypothesisWorks/hypothesis/blob/a9914c7/hypothesis/tests/quality/test_shrink_quality.py) (commit a9914c7). Each optimum is restated so that it does not depend on Hypothesis's own value ordering.

Every library runs with identical generators, seeds and length bounds.

| Setting | Value |
|---|---|
| Trials per challenge | 100 (seeds 1..100) |
| Checks per trial | 10000 |
| List length bound | 100 |
| Shrink budgets | library defaults |
| homun | `v0.3.0-3-g37d96c5` (commit 37d96c5, clean export) |
| rapid | v1.3.0 |
| Go | go1.27.4 darwin/arm64 |

**Optimal** is the share of found failures that shrank to the optimum given per challenge. **Distinct** counts the different final counterexamples (1 means perfectly normalized). **Shrink evals** are property evaluations after the first failure, including each library's final replay. The better value of each metric is in bold; a parenthesised count means not every trial found a failure.

## Summary

| Overall | homun | rapid |
|---|---:|---:|
| Optimal (all found failures) | **93.7% (4310/4600)** | 79.4% (3650/4599) |
| Challenges always optimal | **41/46** | 34/46 |
| Challenges always the same result | **35/46** | 25/46 |
| Failures found | **4600/4600** | 4599/4600 |
| Mean shrink evals per failure | **102** | 4340 |
| Total time | **2.37s** | 42.33s |

| Challenge | Optimal<br>homun | Optimal<br>rapid | Distinct<br>homun | Distinct<br>rapid | Shrink evals<br>homun | Shrink evals<br>rapid | Median time<br>homun | Median time<br>rapid |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| integers_from_minimizes_leftwards | 100% | 100% | 1 | 1 | **3** | 8 | **25µs** | 54µs |
| minimize_bounded_integers_to_zero | 100% | 100% | 1 | 1 | **3** | 8 | **22µs** | 50µs |
| minimize_bounded_integers_to_positive | 100% | 100% | **1** | 2 | **6** | 109 | **31µs** | 55µs |
| perfectly_shrinks_integers_pos | 100% | 100% | 1 | 1 | **149** | 1032 | **363µs** | 923µs |
| perfectly_shrinks_integers_neg | 100% | 100% | 1 | 1 | **149** | 1241 | **299µs** | 1.1ms |
| one_of_slip | 100% | 100% | 1 | 1 | **4** | 13 | **15µs** | 48µs |
| minimize_string_to_empty | 100% | 100% | 1 | 1 | **2** | 14 | **7µs** | 41µs |
| minimize_longer_string | 100% | 100% | 1 | 1 | **67** | 7017 | **267µs** | 9.6ms |
| minimize_longer_list_of_strings | 100% | 100% | 1 | 1 | **165** | 6285 | **823µs** | 11.2ms |
| run_length_encoding | 100% | 100% | **8** | 20 | **54** | 3075 | **179µs** | 3.7ms |
| minimize_duplicated_characters_within_a_choice | 100% | 100% | **2** | 13 | **72** | 5457 | **458µs** | 4.6ms |
| minimize_3_set | 100% | 100% | **1** | 2 | **69** | 3473 | **133µs** | 3.8ms |
| minimize_sets_sampled_from | **100%** | 93% | **1** | 2 | **34** | 999 | **67µs** | 5.2ms |
| dictionary | 100% | 100% | **1** | 2 | **86** | 3498 | **218µs** | 4.8ms |
| minimize_multi_key_dicts | 100% | 100% | 1 | 1 | **6** | 181 | **20µs** | 257µs |
| find_large_union_list | 7% | **35%** | 85 | **38** | **700** | 24548 | **2.8ms** | 52.2ms |
| can_simplify_flatmap_with_bounded_left_hand_size | 100% | 100% | 1 | 1 | **20** | 6288 | **128µs** | 10.2ms |
| can_simplify_across_flatmap_of_just | 100% | 100% | 1 | 1 | **3** | 14 | **14µs** | 65µs |
| can_simplify_on_right_hand_strategy_of_flatmap | 100% | 100% | 1 | 1 | **3** | 25 | **14µs** | 99µs |
| can_ignore_left_hand_side_of_flatmap | 100% | 100% | 1 | 1 | **65** | 6316 | **300µs** | 12.5ms |
| can_simplify_on_both_sides_of_flatmap | 100% | 100% | 1 | 1 | **23** | 6303 | **131µs** | 9.6ms |
| flatmap_rectangles | 100% | 100% | 1 | 1 | **14** | 1311 | **48µs** | 2ms |
| minimize_multiple_elements_in_large_int_range | 100% | 100% | 1 | 1 | **134** | 13041 | **807µs** | 25.9ms |
| minimize_multiple_elements_min_is_not_dupe | 69% | **100%** | 32 | **1** | **989** | 38088 | **6.7ms** | 139.2ms |
| containment_0 | **100%** | 21% | **1** | 10 | **16** | 1334 | **69µs** | 2.1ms |
| containment_1000 | **100%** | 0% (99/100 found) | **1** | 2 | **429** | 2307 | **1.3ms** | 3.7ms |
| duplicate_containment | **100%** | 18% | **1** | 13 | **19** | 1911 | **245µs** | 2.8ms |
| reordering_bytes | 100% | 100% | 3 | **2** | **128** | 5099 | **302µs** | 4.4ms |
| minimize_long_list | 100% | 100% | 1 | 1 | **279** | 14599 | **4.8ms** | 51.3ms |
| minimize_list_of_longish_lists | 100% | 100% | 1 | 1 | **219** | 15820 | **825µs** | 18.1ms |
| minimize_list_of_fairly_non_unique_ints | 100% | 100% | **1** | 11 | **30** | 1764 | **54µs** | 1.6ms |
| list_with_complex_sorting_structure | 100% | 100% | 1 | 1 | **76** | 6101 | **148µs** | 6.1ms |
| list_with_wide_gap | 100% | 100% | **1** | 7 | **71** | 2518 | **98µs** | 2.4ms |
| minimize_list_of_lists | 100% | 100% | 1 | 1 | **58** | 3858 | **119µs** | 5.4ms |
| minimize_list_of_tuples | 100% | 100% | 1 | 1 | **15** | 1284 | **37µs** | 1.5ms |
| lists_forced_near_top | 100% | 100% | 1 | 1 | **40** | 450 | **93µs** | 1.1ms |
| minimize_namedtuple | 100% | 100% | 2 | 2 | **73** | 194 | **47µs** | 265µs |
| minimize_dict | 100% | 100% | 2 | **1** | **3** | 7 | **7µs** | 33µs |
| sum_of_pair_int | **100%** | 17% | **1** | 24 | **41** | 1702 | **44µs** | 1.6ms |
| sum_of_pair_float | 88% | **100%** | 12 | **1** | **140** | 1038 | **170µs** | 2.5ms |
| sum_of_pair_separated_int | **100%** | 15% | **1** | 20 | **51** | 1769 | **71µs** | 2.3ms |
| lowering_together_positive | **100%** | 20% | **1** | 12 | **15** | 1101 | **29µs** | 1ms |
| lowering_together_negative | **100%** | 20% | **1** | 12 | **16** | 1101 | **29µs** | 1ms |
| lowering_together_mixed | **21%** | 2% | **3** | 16 | **18** | 1060 | **30µs** | 1ms |
| lowering_together_with_gap | **25%** | 0% | **3** | 14 | **26** | 1075 | **57µs** | 1.7ms |
| bound5_redistribute | **100%** | 9% | **10** | 28 | **93** | 5172 | **100µs** | 7.3ms |

## Details

### integers_from_minimizes_leftwards

integers(min_value=101).

Optimum: 101.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 25µs / 569µs (median / max).

- `101` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 8 / 9 (mean / max), time 54µs / 1.1ms (median / max).

- `101` (100%) ✓

### minimize_bounded_integers_to_zero

integers(-10, 10).

Optimum: 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 22µs / 326µs (median / max).

- `0` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 8 / 9 (mean / max), time 50µs / 227µs (median / max).

- `0` (100%) ✓

### minimize_bounded_integers_to_positive

integers(-10, 10).filter(x != 0).

Optimum: ±1 (Hypothesis: 1).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 6 / 7 (mean / max), time 31µs / 324µs (median / max).

- `1` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 109 / 390 (mean / max), time 55µs / 2.9ms (median / max).

- `1` (92%) ✓
- `-1` (8%) ✓

### perfectly_shrinks_integers_pos

integers() with x >= 1234567.

Optimum: 1234567.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 149 / 152 (mean / max), time 363µs / 683µs (median / max).

- `1234567` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1032 / 1201 (mean / max), time 923µs / 1.3ms (median / max).

- `1234567` (100%) ✓

### perfectly_shrinks_integers_neg

integers() with x <= -1234567.

Optimum: -1234567.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 149 / 152 (mean / max), time 299µs / 707µs (median / max).

- `-1234567` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1241 / 1567 (mean / max), time 1.1ms / 1.5ms (median / max).

- `-1234567` (100%) ✓

### one_of_slip

integers(101, 200) | integers(0, 100).

Optimum: 101.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 4 / 4 (mean / max), time 15µs / 246µs (median / max).

- `101` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 13 / 15 (mean / max), time 48µs / 271µs (median / max).

- `101` (100%) ✓

### minimize_string_to_empty

text().

Optimum: "".

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 2 / 5 (mean / max), time 7µs / 274µs (median / max).

- `""` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 45 (mean / max), time 41µs / 390µs (median / max).

- `""` (100%) ✓

### minimize_longer_string

text() with len >= 10.

Optimum: 10 copies of one character (Hypothesis: "0"*10).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 67 / 79 (mean / max), time 267µs / 647µs (median / max).

- `"aaaaaaaaaa"` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 7017 / 9897 (mean / max), time 9.6ms / 13.4ms (median / max).

- `"AAAAAAAAAA"` (100%) ✓

### minimize_longer_list_of_strings

lists(text()) with len >= 10.

Optimum: 10 empty strings.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 165 / 290 (mean / max), time 823µs / 2.6ms (median / max).

- `[         ]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6285 / 6829 (mean / max), time 11.2ms / 14.3ms (median / max).

- `[         ]` (100%) ✓

### run_length_encoding

text() where a buggy RLE round trip differs.

Optimum: 3 runes "aab"-shaped (Hypothesis: "001").

**homun**: found 100/100, optimal 100%, 8 distinct, shrink evals 54 / 121 (mean / max), time 179µs / 557µs (median / max).

- `"bba"` (72%) ✓
- `"\x00\x00a"` (15%) ✓
- `"aab"` (7%) ✓
- `"\n\na"` (2%) ✓
- `"))a"` (1%) ✓
- … 3 more

**rapid**: found 100/100, optimal 100%, 20 distinct, shrink evals 3075 / 5431 (mean / max), time 3.7ms / 7.6ms (median / max).

- `"aaA"` (20%) ✓
- `"??A"` (16%) ✓
- `"AAa"` (14%) ✓
- `"��A"` (12%) ✓
- `"~~A"` (7%) ✓
- … 15 more

### minimize_duplicated_characters_within_a_choice

text(min_size=1), a rune 3+ times and 2+ distinct runes.

Optimum: 4 runes, one repeated 3 times (Hypothesis: "0001").

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 72 / 125 (mean / max), time 458µs / 1.2ms (median / max).

- `"aaab"` (71%) ✓
- `"aaa\x00"` (29%) ✓

**rapid**: found 100/100, optimal 100%, 13 distinct, shrink evals 5457 / 11061 (mean / max), time 4.6ms / 11.4ms (median / max).

- `"AAAa"` (36%) ✓
- `"Aaaa"` (24%) ✓
- `"A???"` (9%) ✓
- `"A~~~"` (8%) ✓
- `"A���"` (7%) ✓
- … 8 more

### minimize_3_set

sets(integers()) with len >= 3.

Optimum: {0, 1, 2} or {-1, 0, 1}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 69 / 157 (mean / max), time 133µs / 806µs (median / max).

- `[0 1 -1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3473 / 4841 (mean / max), time 3.8ms / 4.9ms (median / max).

- `[0 1 2]` (94%) ✓
- `[0 1 -1]` (6%) ✓

### minimize_sets_sampled_from

sets(sampled_from(range(10)), min_size=3).

Optimum: {0, 1, 2}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 34 / 72 (mean / max), time 67µs / 401µs (median / max).

- `[0 1 2]` (100%) ✓

**rapid**: found 100/100, optimal 93%, 2 distinct, shrink evals 999 / 1729 (mean / max), time 5.2ms / 8.9ms (median / max).

- `[0 1 2]` (93%) ✓
- `[0 1 9]` (7%)

### dictionary

dictionaries(integers(), text()) with len >= 3.

Optimum: 3 entries, all values "", keys contiguous through 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 86 / 310 (mean / max), time 218µs / 1.1ms (median / max).

- `map[-1: 0: 1:]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3498 / 5366 (mean / max), time 4.8ms / 6.7ms (median / max).

- `map[-1: 0: 1:]` (52%) ✓
- `map[0: 1: 2:]` (48%) ✓

### minimize_multi_key_dicts

dictionaries(booleans(), booleans()), non-empty.

Optimum: {false: false}.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 6 / 10 (mean / max), time 20µs / 352µs (median / max).

- `map[false:false]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 181 / 195 (mean / max), time 257µs / 599µs (median / max).

- `map[false:false]` (100%) ✓

### find_large_union_list

lists(sets(integers(), min_size=1), min_size=1), union >= 10.

Optimum: one set of 10 consecutive integers.

**homun**: found 100/100, optimal 7%, 85 distinct, shrink evals 700 / 855 (mean / max), time 2.8ms / 4ms (median / max).

- `[[0 1 -1 2 -2 3 -3 4 -4 5]]` (4%) ✓
- `[[0 1 -1 2] [-2 3 -3 4] [-4 5]]` (4%)
- `[[0 1 -1 2 -2 3] [-3 4 -4 5]]` (3%)
- `[[0 1 -1 2 -2] [3 -3 4 -4 5]]` (3%)
- `[[0 1 -1] [2 -2] [3 -3] [4 -4 5]]` (3%)
- … 80 more

**rapid**: found 100/100, optimal 35%, 38 distinct, shrink evals 24548 / 38689 (mean / max), time 52.2ms / 77.6ms (median / max).

- `[[0 1 2 3 4 5 6 7 8 9]]` (16%) ✓
- `[[0 1 2 3 4 5 6 7 8 -1]]` (16%) ✓
- `[[0] [1 2 3 4 5 6 7 8 -1]]` (8%)
- `[[0 1 2 3 4 5 6] [7 8 9]]` (5%)
- `[[0] [1 2 3 4 5 6 7 8 9]]` (5%)
- … 33 more

### can_simplify_flatmap_with_bounded_left_hand_size

booleans().flatmap(x -> lists(just(x))) with len >= 10.

Optimum: 10 x false.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 20 / 25 (mean / max), time 128µs / 883µs (median / max).

- `[false false false false false false false false false false]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6288 / 6756 (mean / max), time 10.2ms / 11.5ms (median / max).

- `[false false false false false false false false false false]` (100%) ✓

### can_simplify_across_flatmap_of_just

integers().flatmap(just).

Optimum: 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 3 (mean / max), time 14µs / 362µs (median / max).

- `0` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 15 (mean / max), time 65µs / 331µs (median / max).

- `0` (100%) ✓

### can_simplify_on_right_hand_strategy_of_flatmap

integers().flatmap(x -> lists(just(x))).

Optimum: [].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 3 / 6 (mean / max), time 14µs / 161µs (median / max).

- `[]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 25 / 71 (mean / max), time 99µs / 666µs (median / max).

- `[]` (100%) ✓

### can_ignore_left_hand_side_of_flatmap

integers().flatmap(_ -> lists(integers())) with len >= 10.

Optimum: 10 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 65 / 76 (mean / max), time 300µs / 835µs (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6316 / 6862 (mean / max), time 12.5ms / 13.8ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### can_simplify_on_both_sides_of_flatmap

integers().flatmap(x -> lists(just(x))) with len >= 10.

Optimum: 10 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 23 / 25 (mean / max), time 131µs / 549µs (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6303 / 6776 (mean / max), time 9.6ms / 10.8ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### flatmap_rectangles

integers(0, 10).flatmap(w -> lists(lists(sampled_from("ab"), size=w))) containing [a b].

Optimum: [[a b]].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 14 / 18 (mean / max), time 48µs / 372µs (median / max).

- `[[a b]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1311 / 3866 (mean / max), time 2ms / 4.3ms (median / max).

- `[[a b]]` (100%) ✓

### minimize_multiple_elements_in_large_int_range

lists(int64) with len >= 20 (Hypothesis: ±2**256).

Optimum: 20 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 134 / 155 (mean / max), time 807µs / 1ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 13041 / 13698 (mean / max), time 25.9ms / 30.1ms (median / max).

- `[0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0]` (100%) ✓

### minimize_multiple_elements_min_is_not_dupe

lists(integers(0, MaxInt)), assume len >= 20, all x[i] >= i.

Optimum: [0 1 2 ... 19].

**homun**: found 100/100, optimal 69%, 32 distinct, shrink evals 989 / 1000 (mean / max), time 6.7ms / 9ms (median / max).

- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19]` (69%) ✓
- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 20]` (1%)
- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 22]` (1%)
- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 33366]` (1%)
- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 1566295]` (1%)
- … 27 more

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 38088 / 40231 (mean / max), time 139.2ms / 189.6ms (median / max).

- `[0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19]` (100%) ✓

### containment_0

(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 0.

Optimum: ([0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 16 / 142 (mean / max), time 69µs / 1.4ms (median / max).

- `([0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 21%, 10 distinct, shrink evals 1334 / 2268 (mean / max), time 2.1ms / 3.1ms (median / max).

- `([1], 1)` (29%)
- `([3], 3)` (28%)
- `([0], 0)` (21%) ✓
- `([2], 2)` (8%)
- `([9223372036854775807], 9223372036854775807)` (7%)
- … 5 more

### containment_1000

(lists(integers()), integers()) with x[1] in x[0] and x[1] >= 1000.

Optimum: ([1000], 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 429 / 436 (mean / max), time 1.3ms / 3ms (median / max).

- `([1000], 1000)` (100%) ✓

**rapid**: found 99/100, optimal 0%, 2 distinct, shrink evals 2307 / 2621 (mean / max), time 3.7ms / 8.9ms (median / max).

- `([9223372036854775807], 9223372036854775807)` (98%)
- `([12042], 12042)` (1%)
- _no failure found_ (1 trials)

### duplicate_containment

(lists(integers()), integers()) with x[0].count(x[1]) > 1.

Optimum: ([0 0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 19 / 229 (mean / max), time 245µs / 1.1ms (median / max).

- `([0 0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 18%, 13 distinct, shrink evals 1911 / 4262 (mean / max), time 2.8ms / 6.5ms (median / max).

- `([1 1], 1)` (28%)
- `([-1 -1], -1)` (20%)
- `([0 0], 0)` (18%) ✓
- `([-2 -2], -2)` (14%)
- `([-3 -3], -3)` (4%)
- … 8 more

### reordering_bytes

lists(integers()) with sum >= 10 and len >= 3.

Optimum: 3 elements, sorted.

**homun**: found 100/100, optimal 100%, 3 distinct, shrink evals 128 / 409 (mean / max), time 302µs / 1.3ms (median / max).

- `[0 0 10]` (90%) ✓
- `[0 1 9]` (9%) ✓
- `[1 1 8]` (1%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 5099 / 6572 (mean / max), time 4.4ms / 5.9ms (median / max).

- `[0 0 10]` (97%) ✓
- `[0 1 9]` (3%) ✓

### minimize_long_list

lists(booleans(), min_size=50) with len >= 70.

Optimum: 70 x false.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 279 / 308 (mean / max), time 4.8ms / 6.5ms (median / max).

- `[false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false f…` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 14599 / 15106 (mean / max), time 51.3ms / 59.1ms (median / max).

- `[false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false false f…` (100%) ✓

### minimize_list_of_longish_lists

lists(lists(booleans())), >= 5 inner lists with a true and len >= 2.

Optimum: 5 x [false true].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 219 / 335 (mean / max), time 825µs / 1.4ms (median / max).

- `[[false true] [false true] [false true] [false true] [false true]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 15820 / 16493 (mean / max), time 18.1ms / 19.8ms (median / max).

- `[[false true] [false true] [false true] [false true] [false true]]` (100%) ✓

### minimize_list_of_fairly_non_unique_ints

lists(integers()) with a duplicate.

Optimum: 2 elements.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 30 / 155 (mean / max), time 54µs / 357µs (median / max).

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

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 76 / 117 (mean / max), time 148µs / 569µs (median / max).

- `[[] [] [] [false true]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 6101 / 6364 (mean / max), time 6.1ms / 7.7ms (median / max).

- `[[] [] [] [false true]]` (100%) ✓

### list_with_wide_gap

lists(integers()) with max(x) > min(x) + 10 > 0.

Optimum: 2 elements exactly 11 apart.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 71 / 178 (mean / max), time 98µs / 798µs (median / max).

- `[0 11]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 7 distinct, shrink evals 2518 / 4070 (mean / max), time 2.4ms / 3.8ms (median / max).

- `[0 11]` (78%) ✓
- `[9 -2]` (9%) ✓
- `[8 -3]` (7%) ✓
- `[7 -4]` (2%) ✓
- `[10 -1]` (2%) ✓
- … 2 more

### minimize_list_of_lists

lists(lists(integers())) with >= 3 non-empty.

Optimum: [[0] [0] [0]].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 58 / 75 (mean / max), time 119µs / 420µs (median / max).

- `[[0] [0] [0]]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 3858 / 4474 (mean / max), time 5.4ms / 8ms (median / max).

- `[[0] [0] [0]]` (100%) ✓

### minimize_list_of_tuples

lists(tuples(integers(), integers())) with len >= 2.

Optimum: [(0,0) (0,0)].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 15 / 18 (mean / max), time 37µs / 322µs (median / max).

- `[{0 0} {0 0}]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1284 / 1474 (mean / max), time 1.5ms / 1.8ms (median / max).

- `[{0 0} {0 0}]` (100%) ✓

### lists_forced_near_top

lists(integers(), min_size=5, max_size=7) with len == 7.

Optimum: 7 x 0.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 40 / 41 (mean / max), time 93µs / 365µs (median / max).

- `[0 0 0 0 0 0 0]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 450 / 467 (mean / max), time 1.1ms / 1.3ms (median / max).

- `[0 0 0 0 0 0 0]` (100%) ✓

### minimize_namedtuple

builds(T, integers(), integers()) with a < b.

Optimum: b == a + 1.

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 73 / 815 (mean / max), time 47µs / 1.5ms (median / max).

- `(0, 1)` (68%) ✓
- `(-1, 0)` (32%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 194 / 566 (mean / max), time 265µs / 970µs (median / max).

- `(-1, 0)` (57%) ✓
- `(0, 1)` (43%) ✓

### minimize_dict

fixed_dictionaries({a: booleans(), b: booleans()}) with a or b.

Optimum: exactly one true.

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 3 / 4 (mean / max), time 7µs / 26µs (median / max).

- `{false true}` (69%) ✓
- `{true false}` (31%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 7 / 8 (mean / max), time 33µs / 185µs (median / max).

- `{false true}` (100%) ✓

### sum_of_pair_int

(integers(0, 1000), integers(0, 1000)) with sum > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 41 / 76 (mean / max), time 44µs / 404µs (median / max).

- `(1, 1000)` (100%) ✓

**rapid**: found 100/100, optimal 17%, 24 distinct, shrink evals 1702 / 2281 (mean / max), time 1.6ms / 3.1ms (median / max).

- `(1, 1000)` (17%) ✓
- `(296, 705)` (10%)
- `(13, 988)` (9%)
- `(99, 902)` (9%)
- `(221, 780)` (9%)
- … 19 more

### sum_of_pair_float

(floats(0, 1000), floats(0, 1000)) with sum > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 88%, 12 distinct, shrink evals 140 / 283 (mean / max), time 170µs / 668µs (median / max).

- `{1 1000}` (88%) ✓
- `{251 750}` (2%)
- `{46 955}` (1%)
- `{93 908}` (1%)
- `{166 835}` (1%)
- … 7 more

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 1038 / 1867 (mean / max), time 2.5ms / 4.1ms (median / max).

- `{1 1000}` (100%) ✓

### sum_of_pair_separated_int

n1, text, bool, int, n2 drawn in sequence; n1 + n2 > 1000.

Optimum: (1, 1000).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 51 / 89 (mean / max), time 71µs / 403µs (median / max).

- `(1, 1000)` (100%) ✓

**rapid**: found 100/100, optimal 15%, 20 distinct, shrink evals 1769 / 2305 (mean / max), time 2.3ms / 3.8ms (median / max).

- `(1, 1000)` (15%) ✓
- `(17, 984)` (10%)
- `(386, 615)` (10%)
- `(89, 912)` (9%)
- `(372, 629)` (9%)
- … 15 more

### lowering_together_positive

(integers(0, 20), integers(0, 20)) with x0 + 7 == x1.

Optimum: (0, 7).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 15 / 19 (mean / max), time 29µs / 224µs (median / max).

- `(0, 7)` (100%) ✓

**rapid**: found 100/100, optimal 20%, 12 distinct, shrink evals 1101 / 1555 (mean / max), time 1ms / 3.3ms (median / max).

- `(0, 7)` (20%) ✓
- `(13, 20)` (19%)
- `(7, 14)` (11%)
- `(8, 15)` (10%)
- `(1, 8)` (8%)
- … 7 more

### lowering_together_negative

(integers(-20, 0), integers(-20, 0)) with x0 + -7 == x1.

Optimum: (0, -7).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 16 / 19 (mean / max), time 29µs / 222µs (median / max).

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

**homun**: found 100/100, optimal 21%, 3 distinct, shrink evals 18 / 24 (mean / max), time 30µs / 169µs (median / max).

- `(-3, 0)` (44%)
- `(1, 4)` (35%)
- `(0, 3)` (21%) ✓

**rapid**: found 100/100, optimal 2%, 16 distinct, shrink evals 1060 / 1936 (mean / max), time 1ms / 1.8ms (median / max).

- `(-4, -1)` (16%)
- `(-3, 0)` (11%)
- `(-8, -5)` (11%)
- `(1, 4)` (10%)
- `(2, 5)` (10%)
- … 11 more

### lowering_together_with_gap

(integers(-10,10), text(), floats(), integers(-10,10)) with x0 + 3 == x3.

Optimum: (0, "", 0, 3).

**homun**: found 100/100, optimal 25%, 3 distinct, shrink evals 26 / 37 (mean / max), time 57µs / 380µs (median / max).

- `{-3  0 0}` (45%)
- `{1  0 4}` (30%)
- `{0  0 3}` (25%) ✓

**rapid**: found 100/100, optimal 0%, 14 distinct, shrink evals 1075 / 1825 (mean / max), time 1.7ms / 3.5ms (median / max).

- `{3  1 6}` (24%)
- `{-4  1 -1}` (14%)
- `{-3  1 0}` (12%)
- `{-2  1 1}` (11%)
- `{7  1 10}` (9%)
- … 9 more

### bound5_redistribute

5 lists of integers(-100, 0) with max_size=1, total < -150.

Optimum: two singletons {-51, -100} (Hypothesis: ([], [], [], [-51], [-100])).

**homun**: found 100/100, optimal 100%, 10 distinct, shrink evals 93 / 260 (mean / max), time 100µs / 556µs (median / max).

- `[[] [] [] [-51] [-100]]` (22%) ✓
- `[[] [] [-51] [-100] []]` (14%) ✓
- `[[-51] [] [-100] [] []]` (10%) ✓
- `[[] [-51] [] [-100] []]` (9%) ✓
- `[[] [-51] [] [] [-100]]` (9%) ✓
- … 5 more

**rapid**: found 100/100, optimal 9%, 28 distinct, shrink evals 5172 / 7627 (mean / max), time 7.3ms / 11.6ms (median / max).

- `[[] [] [] [-53] [-98]]` (17%)
- `[[] [] [] [-61] [-90]]` (12%)
- `[[] [] [] [-51] [-100]]` (9%) ✓
- `[[] [] [] [-74] [-77]]` (7%)
- `[[] [] [] [-66] [-85]]` (6%)
- … 23 more
