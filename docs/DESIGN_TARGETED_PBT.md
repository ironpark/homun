# Targeted Property-Based Testing (`t.Target`) Design Specification (v2 — Post-Review)

This document specifies **Targeted Property-Based Testing (Targeted PBT)** for `homun`, revised after formal and empirical design reviews from Astra and Fable. It builds directly on `homun`'s unified Choice-Tape engine with **zero external runtime dependencies**.

---

## 1. Motivation & Core Goals

Pure random exploration struggles to reach narrow or deep regions of large input and stateful spaces:
- **Narrow scalar targets / worst-case boundaries**: hitting values near a hidden threshold or worst-case numeric corner.
- **Buffer / queue saturation**: filling a bounded slice, queue, or ring buffer when competing operations (`Push` vs `Pop`/`Clear`) cancel out randomly.
- **Deep stateful preconditions**: navigating multi-step state machines where bugs only trigger at depth `>= 12`.

With `t.Target(score float64)` and `t.TargetNamed(label string, score float64)`, users supply a real-valued heuristic score to **maximize** (pass `-metric` to minimize). `homun` automatically transitions from warmup random exploration into Choice-Tape hill-climbing with **adaptive line search** and **structure-aware span mutations** inside the existing `WithChecks(N)` budget — and any discovered failure flows straight into `homun`'s existing shortlex Choice-Tape shrinker and strict `Replay`.

### Non-Negotiable Invariants
1. **Zero external runtime dependencies**: 100% Go 1.27+ stdlib (`math`, `math/rand/v2`, `slices`).
2. **Zero overhead when unused**: Properties that never call `t.Target` / `t.TargetNamed` execute the exact same `ModeCheck` loop with bit-for-bit identical RNG trace and zero extra allocations (targeting lazily derives an independent `searchRNG` from `cfg.seed` on first activation). Passing `WithNoTargeting()` on a property that calls `t.Target` preserves the exact same `ModeCheck` RNG trace while passively recording `Result.TargetBest`.
3. **Strict Replay & Shrink invariance**: `t.Target` never runs search during `ModeReplay`, `ModeShrink`, or `ModeFuzz`, and NEVER alters `SchemaHash` or `EncodeReplay`.
4. **Deterministic under `HOMUN_SEED` (for deterministic properties)**: For deterministic properties and deterministic scores, `HOMUN_SEED` reproduces the exact search trace and failure. For non-deterministic scores (e.g., wall-clock latency), `HOMUN_REPLAY` still reproduces the exact input tape.

---

## 2. Public API Surface

### 2.1 Methods on `*homun.T` (`t.go`)

```go
// Target records a finite score for the default target ("") to maximize during
// Check/Run exploration. To minimize a metric, pass -score.
// Panics if score is NaN or Inf.
func (t *T) Target(score float64)

// TargetNamed records a finite score under label to maximize during Check/Run
// exploration. Multiple labels are optimized via deterministic round-robin hill-climbing.
// Panics if score is NaN or Inf.
func (t *T) TargetNamed(label string, score float64)
```

#### Semantics & Edge Cases
- **Validation (all modes)**: `math.IsNaN(score) || math.IsInf(score, 0)` panics immediately (`homun: T.Target score must be finite (got %v)`) in ALL modes (`Check`, `Mutate`, `Shrink`, `Replay`, `Fuzz`, and `WithNoTargeting`), catching `0.0/0.0` bugs everywhere. Normalize `-0.0` to `+0.0`.
- **Repeated calls for the same label within one iteration (Q1)**: keeps **`max(prev, score)`** initialized from map presence (so negative scores are never masked by `0.0`). This naturally models peak queue depth or peak latency across loops and `stateful` steps even if a late `Clear()` resets the state.
- **Concurrency safety**: protected by `t.mu` for valid finite scores from helper goroutines (as with Go panics generally, panics from invalid `NaN`/`Inf` in spawned goroutines cannot be recovered by `runSingle` — callers must only pass finite scores or join/recover helper goroutines).
- **Cleanup & outcome rules**: target snapshot is frozen AFTER `runCleanups()` finishes; only final `OutcomePass` runs update the search frontier (`OutcomeDiscard` and `OutcomeFail` never update the frontier; `OutcomeFail` immediately enters `shrinkFailure`).

### 2.2 Options, Env Vars & `Result` Fields (`homun.go`)

```go
// WithNoTargeting disables targeted hill-climbing even if the property calls t.Target,
// falling back to pure random ModeCheck while still collecting Result.TargetBest.
func WithNoTargeting() Option
```

- Environment variable: `HOMUN_NO_TARGET=1` disables targeted search in `Check`.
- `Result.TargetBest map[string]float64`: populated on ALL `Run` return paths (pass, fail, cover-fail, gave-up) whenever at least one passing run called `t.Target` / `t.TargetNamed` (even under `WithNoTargeting()`). Note that scores from the failing run itself are excluded (only passing runs update `TargetBest`).
- `Result.CoverChecks int`: denominator for `Result.CoverCounts` (`Checks` normally, or the post-warmup unbiased sample size when targeting was active).
- Distribution stats (`WithStats()` / `HOMUN_STATS=1`): appends a sorted `homun: targeted search` summary block showing each target's best observed score (`"(default)"` for `""`), total targeted evaluations, and any oversized runs skipped from the frontier. Also preserved on `Cover` failures.

### 2.3 Stateful Integration (`stateful/stateful.go`, Q3)

Add an optional `AfterStep` hook to `stateful.Config[S, M]`:

```go
// AfterStep is optionally called after initial invariant verification and after every
// executed step (skipping Pre == false steps) in sequential stateful.Run (and during the
// sequential prefix of RunParallel). It receives *homun.T so users can record t.Target,
// t.TargetNamed, t.Classify, or t.Cover without writing a custom Check wrapper.
AfterStep func(t *homun.T, sut S, m M)
```

- Runs under `callModelGuard` in sequential `stateful.Run` (`stateful:model_panic:AfterStep`) and under the harness guard in `stateful.RunParallel` (`stateful:parallel:model_panic`), always re-panicking homun control signals (`Assume`, `Fatal`, `SkipNow`).
- In `stateful.RunParallel`, invoked ONLY during Attempt 0's sequential prefix (never in concurrent workers or backtracking DFS branches).

---

## 3. Choice-Tape Hybrid Execution Mode: `ModeMutate`

### 3.1 Unified `live()` Contract Across ALL Primitives (`internal/tape/source.go`)

Add internal mode `ModeMutate` via:

```go
func NewMutateSource(seedVals []uint64, rng *rand.Rand, size float64, limits Limits) *Source
```

Define a single helper on `*tape.Source`:

```go
func (s *Source) isLiveDraw() bool {
    return s.mode == ModeCheck || (s.mode == ModeMutate && s.replayPos >= len(s.replayVals))
}
```

Every primitive draw entry point (`drawInternal`, `DrawBool`, `DrawContinue`, `DrawWeighted`) follows the exact same two-phase rule:
1. **Prefix guided (`s.mode == ModeMutate && s.replayPos < len(s.replayVals)`)**:
   - Consumes 1 value `v := s.replayVals[s.replayPos]; s.replayPos++` (including `Max == 0` sentinels!) with **zero RNG consumption**.
   - Clamps `v = min(v, max)` and records canonical `Choice{Value: v, Max: max}`.
2. **Suffix open (`s.isLiveDraw()`)**:
   - Delegates directly to the exact `ModeCheck` distribution (`trueProb`, `DrawContinue` geometric probability, `DrawWeighted` weights, `edgeProb`, log-uniform sampling, and `size` ramp).

Additional invariants:
- Fix existing `source.go` `bw == 64` bug: return `s.rng.Uint64()` ONLY when `max == math.MaxUint64`; otherwise `s.rng.N(max + 1)` so `max = 1<<63` never emits out-of-range choices.
- `AtReplayBoundary()` remains strictly `ModeReplay`-only.
- `(*homun.T).Replaying()` returns `false` in `ModeMutate`.
- Any unconsumed tail of `seedVals` is discarded; the newly recorded canonical `Choices` & `Spans` become the candidate's true tape (100% compatible with `shrinkFailure` and strict `ModeReplay`).

### 3.2 Separate `RepeatMeta` (Never Touches `SchemaHash`)

Because adjacent `Repeat` calls can share a `Parent`, empty `Repeat`s call `CancelSpan`, and a normal `Bool` can also be `{Value: 0, Max: 1}`, `tape.Source` records lightweight `RepeatMeta` **only when targeting metadata capture is enabled** (or in `ModeCheck`/`ModeMutate` with minimal overhead, NEVER included in `SchemaHash` or `EncodeReplay`):

```go
type RepeatElem struct {
    Start int
    End   int
}

type RepeatMeta struct {
    MinLen          int
    MaxLen          int
    Elems           []RepeatElem // Actual executed SpanElement ranges in this Repeat frame
    OptionalStopIdx int          // Index of optional trailing stop choice (Value==0, Max==1), or -1
}
```

This guarantees exact, bug-free structural mutations without guessing from `Span.Parent` or raw `Max==1` choices.

---

## 4. Choice-Tape Mutation Operators (`internal/tape/target.go`)

Each candidate parent tape stores `Choices []Choice`, `Spans []Span`, and `Repeats []RepeatMeta`. Mutations ALWAYS allocate fresh slices (never mutating a parent's backing array) and enforce `len(out) <= maxDraws`.

### 4.1 Choice-Level Operators (with Overflow-Safe `uint64` Arithmetic)
Select a mutable index `i` with `Choices[i].Max > 0`:
1. **Small step (weight 30)**: `delta ∈ {1, 2}` (both linear ±1 and signed-zigzag same-sign ±2), direction `±1`, clamped safely via `inc = min(delta, Max-v)` / `dec = min(delta, v)`. Returns a `ChoiceMove{Idx, Dir, Step}` descriptor so the search loop can trigger **adaptive line search** on improvement!
2. **Log-scaled perturbation (weight 40)**: draw bit-width `k ∈ [1, max(1, bits.Len64(Max))]`; `bound = Max` if `k == 64` else `min(uint64(1)<<k, Max)`; `delta = 1 + rng.N(bound)`; add/sub safely. Also returns `ChoiceMove{Idx, Dir, Step}` for line search!
3. **Boundary / Random Reset (weight 10)**: jump to `0`, `Max`, or fresh draw in `[0, Max]` (handling `Max == math.MaxUint64` via `rng.Uint64()`).
4. **Correlated Multi-Choice Tweak (weight 20)**: apply 2–3 choice perturbations in one mutation (escapes diagonal ridges and `FloatRange` `[tier, sign, mag]` coupling).

### 4.2 Span-Level Structural Operators (Using Exact `RepeatMeta`)
Available when `len(Repeats) > 0`:
5. **Duplicate `RepeatElem` (weight 30)**: pick a `RepeatMeta` with `len(Elems) > 0 && len(Elems) < MaxLen` and `extra <= maxDraws - len(vals)`. Copy `vals[e.Start:e.End]`, set `copy[0] = 1`, insert right after `e.End`, and normalize top-level continue bits of subsequent elements in the same `RepeatMeta` to `1` (without touching nested frames) so mandatory elements with bit `0` shifted across `minLen` cannot prematurely stop the sequence.
6. **Grow `Repeat` via Optional Stop Flip (weight 15)**: pick a `RepeatMeta` with `OptionalStopIdx >= 0` (including empty repeats with 0 elements!), set `vals[OptionalStopIdx] = 1`, and truncate to `vals[:OptionalStopIdx+1]` so `ModeMutate` draws a fresh random element (and suffix).
7. **Delete `RepeatElem` (weight 20)**: pick a `RepeatMeta` with `len(Elems) > MinLen` and delete `[e.Start, e.End)`. Normalize continue bits of any remaining elements shifted from `< minLen` into `>= minLen` to `1`!
8. **Swap Sibling `RepeatElem`s (weight 15)**: pick a `RepeatMeta` with `len(Elems) >= 2`, swap two distinct elements' choice blocks (setting both continue bits to `1`).
9. **Tail Truncation at Element Boundary (weight 20)**: pick an element start `e.Start > 0` and return `vals[:e.Start]` to preserve a high-scoring prefix while exploring fresh continuations.

### 4.3 Operator Dispatch
- When at least one structural mutation is applicable (`len(Repeats) > 0`): 55% choice-level, 45% structural.
- Otherwise: 100% choice-level.
- If a tape is empty or has no mutable choices (`Max > 0`) and no applicable `Repeats`: fall back directly to a fresh `ModeCheck` run (no busy loop).

---

## 5. Search Algorithm & Budget Allocation (`executeCheck`)

Revised directly from Fable's 200-seed empirical measurements and Astra's formal checks:

### 5.1 Parameters
- **Warmup**: `warmupChecks = min(cfg.checks, max(8, cfg.checks/10))` pure random `ModeCheck` passes before targeting begins (10% warmup, min 8). Note: `EnableRepeatTracking()` activates lazily after the first `t.Target` call (so run 0 has no `RepeatMeta`, and runs `1..` capture full `RepeatMeta`).
- **Flat-score guard**: each frontier tracks `minScore` alongside `bestScore`; frontiers with `bestScore == minScore` (no observed gradient, e.g., constant `Target(0)`) are never mutated so diversity never degrades below pure `ModeCheck`.
- **Random exploration mix**: base `pRandom = 0.10`, raised to `0.25` when `t.Cover` is active (preserving statistical power) and `0.50` once all eligible frontiers have completed `>= 2` stagnation restarts without a new best (or when `mutDiscards > 32` and `mutDiscards > 4 * targetedRuns`, i.e., mutation discard rate > 80%), mitigating diversity loss for bugs orthogonal to the target score. Note: targeting inherently focuses search budget toward the score gradient, so bugs completely unrelated to the target may have lower detection rates than pure random search; keep `<= 3` named targets for default check budgets.
- **Stagnation limit**: `stagnationLimit = 36` consecutive non-improvements of `bestScore` → **always restart `cur` from `best`** (and clear active line search).
- **No downhill SA acceptance**: purely hill-climbing + plateau walk (simpler, zero `temp`/`scale`/`+Inf` edge cases, and empirically outperformed SA on all benchmarks).
- **Multi-target round-robin**: newly seen labels are sorted deterministically at the end of each iteration and appended to a stable RR queue (capped at `maxTrackedLabels = 32` frontiers; extra labels still record `TargetBest`). First pass gives 1 turn per label; subsequent epochs use `epochLen = min(8, max(2, remaining / len(labels)))`. For default check budgets (100–300), `<= 3` labels are recommended.
- **Memory cap & atomic updates**: frontier snapshots are lazily cloned ONLY upon adoption and capped at `maxFrontierChoices = 16384` choices. Larger runs still update global `TargetBest` and increment an `oversized-skipped` counter in `WithStats()`, but NEVER modify a frontier's `(score, tape)` pair so score and tape stay strictly atomic.

### 5.2 Adaptive Line Search (Key Breakthrough for Scalar & Float Targets)
Each label's frontier carries an optional `lineSearch`:

```go
type lineSearch struct {
    active  bool
    idx     int
    dir     int    // +1 or -1
    step    uint64 // current step size
    halving bool   // true once an overshoot occurred; only halve thereafter
}
```

- When a single-choice mutation `(idx, dir, step)` achieves **`candScore > curScore`** and choice layout at `idx` stays structurally stable (`len(choices)` and `choices[idx].Max` unchanged):
  - Start (or continue) line search with `nextStep = doubled(step)` (unless already `halving`, in which case keep `step`).
- When a line-search step does **not** improve (`candScore <= curScore`, discard, oversized, or score missing):
  - Set `halving = true`, `step /= 2`; if `step == 0`, deactivate line search.
- On plateau (`candScore == curScore`) when **not** mid-line-search, accept with probability `0.50` if `len(cand) <= len(cur)` else `0.15` (if mid-line-search, treat as non-improvement and halve).
- Opportunistic cross-label update: if ANY storable passing run improves label `B`'s `bestScore`, atomically update label `B`'s `(bestScore, bestTape)` (and if `B` is halfway to stagnation, promote `cur = best`).

### 5.3 Interaction with `OutcomeDiscard` & `t.Cover` (Q4 = Option B)
- **Mutation discards**: tracked separately (`mutDiscards`, capped at `maxMutDiscards = max(cfg.checks*4, 400)`), NOT counted against the unbiased `cfg.maxDiscards` gave-up budget. After `8` consecutive mutation discards, force the next iteration to be a fresh random `ModeCheck` (and reset `cur = best`) so `Assume` never traps hill-climbing. If mutation discard rate exceeds 80%, `pRandom` rises to `0.50`.
- **`t.Cover` & `Classify` / `Label` stats (Q4 Option B)**:
  - Once targeting executes at least one mutated run (`targetedRuns > 0`), post-warmup unbiased `ModeCheck` checks draw `size` from a golden-ratio low-discrepancy sequence `mod(0.5 + k*φ, 1.0)` over `[0, 1)` so `size`-dependent generators (e.g., `SliceOf`) are sampled without warmup (`size < 0.1`) bias.
  - Wilson `Cover` requirements and hits are collected and evaluated strictly over this post-warmup unbiased sample (exposed as `Result.CoverChecks`), ensuring `Cover` never falsely fails due to hill-climbing bias OR warmup size skew, and mutated-only `Cover` branches never spuriously fail `0/N`.
  - `Result.LabelCounts` counts hits across all passing checks; `WithStats()` labels the table explicitly (`homun: coverage (unbiased post-warmup random sample)` vs `homun: label distribution (all passing checks, targeted)` + `homun: targeted search`).

---

## 6. Acceptance & Benchmark Criteria

Verified via deterministic tests in `target_test.go`, `target_internal_test.go`, `internal/tape/target_test.go`, and `stateful/target_test.go` (comparing Targeted vs. `WithNoTargeting()` under identical `WithChecks` budget):
1. **Narrow Integer Peak**: `x ∈ [0, 100000]`, target `-|x - 42195|`, fail `|x - 42195| <= 5` (`WithChecks(300)`): targeted finds ≥80% of seeds (observed 40/40 vs 1/40 random), and shrunk failure replays strictly.
2. **Slice Sum Saturation**: `xs := SliceOf(IntRange(0, 100), 0, 50)`, target `sum(xs)`, fail `sum(xs) >= 3500` (`WithChecks(500)`): targeted finds ≥70% of seeds (observed 30/30 vs 0/30 random), and shrunk failure reproduces strictly via `homun.Replay`.
3. **Stateful Queue Saturation**: `Push`/`Pop`/`Clear` queue with bug at depth `>= 12`, using `stateful.Config.AfterStep` calling `t.Target(float64(len(q)))` (`WithChecks(300)`): targeted finds ≥75% of seeds (observed 30/30 vs 0/30 random) and shrinks cleanly to 12 `Push(0)` steps.
4. **Float Precision Target**: `x ∈ [0, 1]`, target `-|x - 0.7313|`, fail `|x - 0.7313| < 1e-4` (`WithChecks(1000)`): targeted finds ≥80% of seeds (observed 16–17/20 vs 1/20 random; wide float ranges benefit from higher check budgets like `WithChecks(1000)`).
5. **Multi-Target**: `t.TargetNamed("near_pi", -|x-314159|)` + `t.TargetNamed("near_e", -|y-271828|)` (`WithChecks(300)`): both labels reach dramatically higher scores than `WithNoTargeting()` (observed avg `-5.1 / -2.9` vs `-4076.8 / -3863.6`).
6. **Invariants & Meta-Tests**:
   - Bit-for-bit identical trace when `t.Target` is unused (or `WithNoTargeting()`), and when score is flat (`Target(0)`).
   - `NaN` / `±Inf` panics across `Check`, `Run`, `Replay`, `Fuzz`, and `WithNoTargeting()`.
   - `ModeMutate` suffix draws use exact `ModeCheck` distributions for `DrawBool`, `DrawContinue`, `DrawWeighted`, and `DrawBiased`; mutated failure → `Shrink` → strict `Replay` passes complete schema & consumption validation.
   - `RepeatMeta` structural `dup`/`del`/`swap` normalize continue bits across `minLen` boundaries without touching nested frames; oversized tapes (`> 16384` choices) never desync frontier score from tape.
   - `t.Cover` evaluated on post-warmup low-discrepancy unbiased `ModeCheck` runs avoids both targeting bias and warmup `size` skew, exposes `Result.CoverChecks`, and preserves `StatsReport` on cover failure.
   - Zero external deps (`make zero-dep-check`) and `-race` clean.
