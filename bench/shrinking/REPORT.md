# Shrink quality report

- Challenges from [jlink/shrinking-challenge](https://github.com/jlink/shrinking-challenge).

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
| Optimal (all found failures) | **99.5% (1293/1300)** | 63.7% (827/1299) |
| Challenges always optimal | **11/13** | 4/13 |
| Challenges always the same result | **10/13** | 1/13 |
| Failures found | **1300/1300** | 1299/1300 |
| Mean shrink evals per failure | **118** | 4529 |
| Total time | **454.9ms** | 11.99s |

| Challenge | Optimal<br>homun | Optimal<br>rapid | Distinct<br>homun | Distinct<br>rapid | Shrink evals<br>homun | Shrink evals<br>rapid | Median time<br>homun | Median time<br>rapid |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| bound5 | **94%** | 7% | **16** | 30 | **119** | 6322 | **264µs** | 12.4ms |
| large_union_list | **100%** | 86% | **1** | 11 | **281** | 9379 | **815µs** | 14.8ms |
| reverse | 100% | 100% | **1** | 2 | **32** | 1789 | **64µs** | 1.9ms |
| calculator | **100%** | 48% | **2** | 10 | **68** | 7811 | **157µs** | 16.8ms |
| lengthlist | **100%** | 51% | **1** | 2 | **71** | 1845 | **129µs** | 6.2ms |
| difference_must_not_be_zero | **100%** | 4% (99/100 found) | **1** | 23 | **201** | 1457 | **386µs** | 1.6ms |
| difference_must_not_be_small | 100% | 100% | 1 | 1 | **137** | 3415 | **349µs** | 2.5ms |
| difference_must_not_be_one | **100%** | 47% | **1** | 16 | **187** | 2356 | **379µs** | 2ms |
| binheap | 99% | **100%** | 5 | **2** | **156** | 6627 | **471µs** | 16.1ms |
| coupling | **100%** | 67% | **1** | 8 | **98** | 4048 | **161µs** | 5.6ms |
| deletion | **100%** | 71% | **1** | 9 | **30** | 1011 | **70µs** | 1.5ms |
| distinct | 100% | 100% | **1** | 2 | **70** | 3401 | **143µs** | 3.9ms |
| nestedlists | **100%** | 46% | **1** | 17 | **78** | 9391 | **266µs** | 19.4ms |

## Details

### bound5

5 lists of int16, each summing (with overflow) below 256; total sum must stay below 1280.

Optimum: two singleton lists holding -1 and -32768, the other three empty (any positions).

**homun**: found 100/100, optimal 94%, 16 distinct, shrink evals 119 / 622 (mean / max), time 264µs / 2.7ms (median / max).

- `[[] [] [-1] [] [-32768]]` (13%) ✓
- `[[-1] [] [] [] [-32768]]` (11%) ✓
- `[[-1] [] [] [-32768] []]` (10%) ✓
- `[[] [] [] [-1] [-32768]]` (10%) ✓
- `[[-1] [-32768] [] [] []]` (9%) ✓
- … 11 more

**rapid**: found 100/100, optimal 7%, 30 distinct, shrink evals 6322 / 14809 (mean / max), time 12.4ms / 39.8ms (median / max).

- `[[] [] [] [-1] [-32768]]` (7%) ✓
- `[[] [] [] [1 32767] [-1]]` (7%)
- `[[] [] [] [-467] [-32302]]` (5%)
- `[[] [] [] [-3526] [-29243]]` (5%)
- `[[] [] [] [8146 24622] [-1]]` (5%)
- … 25 more

### large_union_list

list of lists of int; at most 4 distinct integers across all lists.

Optimum: a single inner list of 5 elements, all with |v| <= 4.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 281 / 608 (mean / max), time 815µs / 1.7ms (median / max).

- `[[0 1 -1 2 -2]]` (100%) ✓

**rapid**: found 100/100, optimal 86%, 11 distinct, shrink evals 9379 / 13620 (mean / max), time 14.8ms / 19.1ms (median / max).

- `[[0 1 2 3 4]]` (71%) ✓
- `[[0 1 2 3 -1]]` (14%) ✓
- `[[0 1 2] [3 -1]]` (3%)
- `[[0 1 2] [3 4]]` (2%)
- `[[0] [1 2 3 -1]]` (2%)
- … 6 more

### reverse

reversing a list of int yields the same list.

Optimum: two elements, one 0 and one ±1 (e.g. [0 1]).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 32 / 79 (mean / max), time 64µs / 557µs (median / max).

- `[0 1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 1789 / 2344 (mean / max), time 1.9ms / 2.6ms (median / max).

- `[0 1]` (95%) ✓
- `[0 -1]` (5%) ✓

### calculator

expressions without a literal x/0 subterm evaluate without division by zero.

Optimum: 5 nodes: a division whose divisor evaluates to zero, e.g. (/ 0 (+ 0 0)).

**homun**: found 100/100, optimal 100%, 2 distinct, shrink evals 68 / 111 (mean / max), time 157µs / 706µs (median / max).

- `(/ 0 (/ 0 1))` (99%) ✓
- `(/ 0 (+ 1 -1))` (1%) ✓

**rapid**: found 100/100, optimal 48%, 10 distinct, shrink evals 7811 / 31130 (mean / max), time 16.8ms / 97.5ms (median / max).

- `(/ 0 (/ 0 1))` (35%) ✓
- `(+ 0 (/ 0 (+ 0 0)))` (12%)
- `(+ 0 (+ 0 (/ 0 (/ 0 1))))` (12%)
- `(+ 0 (+ 0 (+ 0 (/ 0 (+ 0 0)))))` (10%)
- `(/ 0 (+ 0 0))` (8%) ✓
- … 5 more

### lengthlist

length in [1, 100] drawn first (bind), elements in [0, 1000]; max element must stay below 900.

Optimum: [900].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 71 / 156 (mean / max), time 129µs / 779µs (median / max).

- `[900]` (100%) ✓

**rapid**: found 100/100, optimal 51%, 2 distinct, shrink evals 1845 / 2453 (mean / max), time 6.2ms / 14ms (median / max).

- `[900]` (51%) ✓
- `[1000]` (49%)

### difference_must_not_be_zero

x >= 10 implies |x-y| != 0.

Optimum: (10, 10).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 201 / 210 (mean / max), time 386µs / 1.1ms (median / max).

- `(10, 10)` (100%) ✓

**rapid**: found 99/100, optimal 4%, 23 distinct, shrink evals 1457 / 1785 (mean / max), time 1.6ms / 2.7ms (median / max).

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

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 137 / 211 (mean / max), time 349µs / 925µs (median / max).

- `(10, 6)` (100%) ✓

**rapid**: found 100/100, optimal 100%, 1 distinct, shrink evals 3415 / 20986 (mean / max), time 2.5ms / 14.6ms (median / max).

- `(10, 6)` (100%) ✓

### difference_must_not_be_one

x >= 10 implies |x-y| != 1.

Optimum: (10, 9).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 187 / 208 (mean / max), time 379µs / 830µs (median / max).

- `(10, 9)` (100%) ✓

**rapid**: found 100/100, optimal 47%, 16 distinct, shrink evals 2356 / 4084 (mean / max), time 2ms / 3.2ms (median / max).

- `(10, 9)` (47%) ✓
- `(25, 26)` (14%)
- `(17, 18)` (9%)
- `(57, 58)` (7%)
- `(16, 17)` (4%)
- … 11 more

### binheap

a wrong heap-to-sorted-list conversion must still produce the sorted elements.

Optimum: a heap with 4 nodes, e.g. (0, None, (0, (0, None, None), (1, None, None))).

**homun**: found 100/100, optimal 99%, 5 distinct, shrink evals 156 / 857 (mean / max), time 471µs / 3.2ms (median / max).

- `(0, None, (0, (0, None, None), (1, None, None)))` (43%) ✓
- `(0, (0, (0, None, None), (1, None, None)), None)` (30%) ✓
- `(0, (1, None, None), (0, (2, None, None), None))` (24%) ✓
- `(0, (0, (1, None, None), None), (0, None, None))` (2%) ✓
- `(0, (1, None, None), (0, (1, None, None), (0, None, None)))` (1%)

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 6627 / 11681 (mean / max), time 16.1ms / 35ms (median / max).

- `(0, None, (0, (0, None, None), (1, None, None)))` (82%) ✓
- `(0, (0, (1, None, None), None), (0, None, None))` (18%) ✓

### coupling

list of ints in [0, 10], each < len; no i != j with x[x[i]] == i.

Optimum: [1 0].

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 98 / 450 (mean / max), time 161µs / 1.1ms (median / max).

- `[1 0]` (100%) ✓

**rapid**: found 100/100, optimal 67%, 8 distinct, shrink evals 4048 / 13610 (mean / max), time 5.6ms / 22.4ms (median / max).

- `[1 0]` (67%) ✓
- `[0 2 1]` (10%)
- `[0 0 0 0 0 0 0 0 10 0 8]` (7%)
- `[0 0 3 2]` (6%)
- `[0 0 0 0 0 0 7 6]` (5%)
- … 3 more

### deletion

removing x[n] (first occurrence only) leaves no copy of it in the list.

Optimum: ([0 0], 0).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 30 / 159 (mean / max), time 70µs / 527µs (median / max).

- `([0 0], 0)` (100%) ✓

**rapid**: found 100/100, optimal 71%, 9 distinct, shrink evals 1011 / 3892 (mean / max), time 1.5ms / 9.1ms (median / max).

- `([0 0], 0)` (71%) ✓
- `([1 1], 0)` (11%)
- `([-3 -3], 0)` (5%)
- `([-1 -1], 0)` (4%)
- `([-9223372036854775808 -9223372036854775808], 0)` (4%)
- … 4 more

### distinct

a list of ints has fewer than 3 distinct elements.

Optimum: 3 elements with |a|+|b|+|c| <= 3 (e.g. [0 1 -1] or [0 1 2]).

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 70 / 157 (mean / max), time 143µs / 841µs (median / max).

- `[0 1 -1]` (100%) ✓

**rapid**: found 100/100, optimal 100%, 2 distinct, shrink evals 3401 / 4964 (mean / max), time 3.9ms / 5.2ms (median / max).

- `[0 1 2]` (87%) ✓
- `[0 1 -1]` (13%) ✓

### nestedlists

list of lists of zeros; total length must be at most 10.

Optimum: a single inner list of 11 zeros.

**homun**: found 100/100, optimal 100%, 1 distinct, shrink evals 78 / 213 (mean / max), time 266µs / 899µs (median / max).

- `[[0 0 0 0 0 0 0 0 0 0 0]]` (100%) ✓

**rapid**: found 100/100, optimal 46%, 17 distinct, shrink evals 9391 / 17323 (mean / max), time 19.4ms / 32.4ms (median / max).

- `[[0 0 0 0 0 0 0 0 0 0 0]]` (46%) ✓
- `[[0] [0 0 0 0 0 0 0 0 0 0]]` (9%)
- `[[0 0] [0 0 0 0 0 0 0 0 0]]` (7%)
- `[[0 0 0] [0 0 0 0 0 0 0 0]]` (6%)
- `[[0 0 0] [0 0 0 0] [0 0 0 0]]` (4%)
- … 12 more
