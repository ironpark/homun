# Shrink quality report

- Challenges from [jlink/shrinking-challenge](https://github.com/jlink/shrinking-challenge).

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
| Optimal (all found failures) | **99.5% (1293/1300)** | 63.7% (827/1299) |
| Challenges always optimal | **11/13** | 4/13 |
| Challenges always the same result | **10/13** | 1/13 |
| Failures found | **1300/1300** | 1299/1300 |
| Mean shrink evals per failure | **109** | 4529 |
| Total time | **340.8ms** | 10.91s |

| Challenge | Optimal<br>homun | Optimal<br>rapid | Distinct<br>homun | Distinct<br>rapid | Shrink evals<br>homun | Shrink evals<br>rapid | Median time<br>homun | Median time<br>rapid |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| bound5 | **94%** | 7% | **16** | 30 | **122** | 6322 | **186µs** | 12.3ms |
| large_union_list | **100%** | 86% | **1** | 11 | **228** | 9379 | **464µs** | 13.9ms |
| reverse | 100% | 100% | **1** | 2 | **19** | 1789 | **45µs** | 1.8ms |
| calculator | **100%** | 48% | **2** | 10 | **40** | 7811 | **92µs** | 14.5ms |
| lengthlist | **100%** | 51% | **1** | 2 | **79** | 1845 | **125µs** | 5.2ms |
| difference_must_not_be_zero | **100%** | 4% (99/100 found) | **1** | 23 | **209** | 1457 | **357µs** | 1.4ms |
| difference_must_not_be_small | 100% | 100% | 1 | 1 | **143** | 3415 | **369µs** | 2.4ms |
| difference_must_not_be_one | **100%** | 47% | **1** | 16 | **194** | 2356 | **394µs** | 1.9ms |
| binheap | 99% | **100%** | 5 | **2** | **129** | 6627 | **195µs** | 14.1ms |
| coupling | **100%** | 67% | **1** | 8 | **98** | 4048 | **154µs** | 4.7ms |
| deletion | **100%** | 71% | **1** | 9 | **31** | 1011 | **69µs** | 1.2ms |
| distinct | 100% | 100% | **1** | 2 | **43** | 3401 | **77µs** | 3.4ms |
| nestedlists | **100%** | 46% | **1** | 17 | **78** | 9391 | **245µs** | 16.1ms |

## Details

### bound5

5 lists of int16, each summing (with overflow) below 256; total sum must stay below 1280.

Optimum: two singleton lists holding -1 and -32768, the other three empty (any positions).

**homun**: found 100/100, optimal 94%, 16 distinct, shrink evals 122 / 683 (mean / max), time 186µs / 1.3ms (median / max).

- `[[] [] [-1] [] [-32768]]` (13%) ✓
- `[[-1] [] [-32768] [] []]` (10%) ✓
- `[[-1] [] [] [-32768] []]` (10%) ✓
- `[[] [] [] [-1] [-32768]]` (10%) ✓
- `[[-1] [-32768] [] [] []]` (9%) ✓
- … 11 more

**rapid**: found 100/100, optimal 7%, 30 distinct, shrink evals 6322 / 14809 (mean / max), time 12.3ms / 40.5ms (median / max).

- `[[] [] [] [-1] [-32768]]` (7%) ✓
- `[[] [] [] [1 32767] [-1]]` (7%)
- `[[] [] [] [-467] [-32302]]` (5%)
- `[[] [] [] [-3526] [-29243]]` (5%)
- `[[] [] [] [8146 24622] [-1]]` (5%)
- … 25 more

### large_union_list

list of lists of int; at most 4 distinct integers across all lists.

Optimum: a single inner list of 5 elements, all with |v| <= 4.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 228 / 627 (mean / max), time 464µs / 1ms (median / max).

- `[[0 1 -1 2 -2]]` (100%) ✓

**rapid**: found 100/100, optimal 86%, 11 distinct, shrink evals 9379 / 13620 (mean / max), time 13.9ms / 24ms (median / max).

- `[[0 1 2 3 4]]` (71%) ✓
- `[[0 1 2 3 -1]]` (14%) ✓
- `[[0 1 2] [3 -1]]` (3%)
- `[[0 1 2] [3 4]]` (2%)
- `[[0] [1 2 3 -1]]` (2%)
- … 6 more

### reverse

reversing a list of int yields the same list.

Optimum: two elements, one 0 and one ±1 (e.g. [0 1]).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 19 / 23 (mean / max), time 45µs / 341µs (median / max).

- `[0 1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 1789 / 2344 (mean / max), time 1.8ms / 2.5ms (median / max).

- `[0 1]` (95%) ✓
- `[0 -1]` (5%) ✓

### calculator

expressions without a literal x/0 subterm evaluate without division by zero.

Optimum: 5 nodes: a division whose divisor evaluates to zero, e.g. (/ 0 (+ 0 0)).

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 40 / 56 (mean / max), time 92µs / 371µs (median / max).

- `(/ 0 (/ 0 1))` (99%) ✓
- `(/ 0 (+ 0 0))` (1%) ✓

**rapid**: found 100/100, optimal 48%, 10 distinct, shrink evals 7811 / 31130 (mean / max), time 14.5ms / 105.3ms (median / max).

- `(/ 0 (/ 0 1))` (35%) ✓
- `(+ 0 (/ 0 (+ 0 0)))` (12%)
- `(+ 0 (+ 0 (/ 0 (/ 0 1))))` (12%)
- `(+ 0 (+ 0 (+ 0 (/ 0 (+ 0 0)))))` (10%)
- `(/ 0 (+ 0 0))` (8%) ✓
- … 5 more

### lengthlist

length in [1, 100] drawn first (bind), elements in [0, 1000]; max element must stay below 900.

Optimum: [900].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 79 / 172 (mean / max), time 125µs / 660µs (median / max).

- `[900]` (100%) ✓

**rapid**: found 100/100, optimal 51%, 2 distinct, shrink evals 1845 / 2453 (mean / max), time 5.2ms / 11.7ms (median / max).

- `[900]` (51%) ✓
- `[1000]` (49%)

### difference_must_not_be_zero

x >= 10 implies |x-y| != 0.

Optimum: (10, 10).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 209 / 218 (mean / max), time 357µs / 868µs (median / max).

- `(10, 10)` (100%) ✓

**rapid**: found 99/100, optimal 4%, 23 distinct, shrink evals 1457 / 1785 (mean / max), time 1.4ms / 2.3ms (median / max).

- `(9223372036854775807, 9223372036854775807)` (50%)
- `(14, 14)` (9%)
- `(11, 11)` (6%)
- `(12, 12)` (5%)
- `(10, 10)` (4%) ✓
- … 18 more
- _no failure found_ (1 trials)

### difference_must_not_be_small

x >= 10 implies |x-y| not in [1, 4].

Optimum: (10, 6).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 143 / 219 (mean / max), time 369µs / 682µs (median / max).

- `(10, 6)` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 3415 / 20986 (mean / max), time 2.4ms / 13.5ms (median / max).

- `(10, 6)` (100%) ✓

### difference_must_not_be_one

x >= 10 implies |x-y| != 1.

Optimum: (10, 9).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 194 / 216 (mean / max), time 394µs / 929µs (median / max).

- `(10, 9)` (100%) ✓

**rapid**: found 100/100, optimal 47%, 16 distinct, shrink evals 2356 / 4084 (mean / max), time 1.9ms / 2.7ms (median / max).

- `(10, 9)` (47%) ✓
- `(25, 26)` (14%)
- `(17, 18)` (9%)
- `(57, 58)` (7%)
- `(16, 17)` (4%)
- … 11 more

### binheap

a wrong heap-to-sorted-list conversion must still produce the sorted elements.

Optimum: a heap with 4 nodes, e.g. (0, None, (0, (0, None, None), (1, None, None))).

**homun**: found 100/100, optimal 99%, 5 distinct, shrink evals 129 / 843 (mean / max), time 195µs / 2.7ms (median / max).

- `(0, None, (0, (0, None, None), (1, None, None)))` (43%) ✓
- `(0, (0, (0, None, None), (1, None, None)), None)` (30%) ✓
- `(0, (1, None, None), (0, (2, None, None), None))` (24%) ✓
- `(0, (0, (1, None, None), None), (0, None, None))` (2%) ✓
- `(0, (1, None, None), (0, (1, None, None), (0, None, None)))` (1%)

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 6627 / 11681 (mean / max), time 14.1ms / 29.6ms (median / max).

- `(0, None, (0, (0, None, None), (1, None, None)))` (82%) ✓
- `(0, (0, (1, None, None), None), (0, None, None))` (18%) ✓

### coupling

list of ints in [0, 10], each < len; no i != j with x[x[i]] == i.

Optimum: [1 0].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 98 / 450 (mean / max), time 154µs / 1.2ms (median / max).

- `[1 0]` (100%) ✓

**rapid**: found 100/100, optimal 67%, 8 distinct, shrink evals 4048 / 13610 (mean / max), time 4.7ms / 18.3ms (median / max).

- `[1 0]` (67%) ✓
- `[0 2 1]` (10%)
- `[0 0 0 0 0 0 0 0 10 0 8]` (7%)
- `[0 0 3 2]` (6%)
- `[0 0 0 0 0 0 7 6]` (5%)
- … 3 more

### deletion

removing x[n] (first occurrence only) leaves no copy of it in the list.

Optimum: ([0 0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 31 / 165 (mean / max), time 69µs / 565µs (median / max).

- `([0 0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 71%, 9 distinct, shrink evals 1011 / 3892 (mean / max), time 1.2ms / 5.8ms (median / max).

- `([0 0], 0)` (71%) ✓
- `([1 1], 0)` (11%)
- `([-3 -3], 0)` (5%)
- `([-1 -1], 0)` (4%)
- `([-9223372036854775808 -9223372036854775808], 0)` (4%)
- … 4 more

### distinct

a list of ints has fewer than 3 distinct elements.

Optimum: 3 elements with |a|+|b|+|c| <= 3 (e.g. [0 1 -1] or [0 1 2]).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 43 / 68 (mean / max), time 77µs / 375µs (median / max).

- `[0 1 -1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3401 / 4964 (mean / max), time 3.4ms / 4.6ms (median / max).

- `[0 1 2]` (87%) ✓
- `[0 1 -1]` (13%) ✓

### nestedlists

list of lists of zeros; total length must be at most 10.

Optimum: a single inner list of 11 zeros.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 78 / 213 (mean / max), time 245µs / 759µs (median / max).

- `[[0 0 0 0 0 0 0 0 0 0 0]]` (100%) ✓

**rapid**: found 100/100, optimal 46%, 17 distinct, shrink evals 9391 / 17323 (mean / max), time 16.1ms / 30.9ms (median / max).

- `[[0 0 0 0 0 0 0 0 0 0 0]]` (46%) ✓
- `[[0] [0 0 0 0 0 0 0 0 0 0]]` (9%)
- `[[0 0] [0 0 0 0 0 0 0 0 0]]` (7%)
- `[[0 0 0] [0 0 0 0 0 0 0 0]]` (6%)
- `[[0 0 0] [0 0 0 0] [0 0 0 0]]` (4%)
- … 12 more
