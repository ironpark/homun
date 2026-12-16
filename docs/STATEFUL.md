# homun — Stateful Testing & Concurrent Linearizability

This document specifies sequential model-based testing (`stateful.Run`), dynamic resource pools (`stateful.Bundle[T]`), and concurrent linearizability verification (`stateful.RunParallel`, `internal/linearize`, `testing/synctest`).

---

## 1. Core Model: `Action` & `Observation`

A single specification drives both sequential (`stateful.Run`) and concurrent (`stateful.RunParallel`) testing by cleanly separating **SUT execution** from **pure reference model transition**:

```go
type Action[S any, M any] interface {
	String() string
	Pre(m M) bool
	Invoke(sut S) Observation[M]
}

type Observation[M any] interface {
	String() string
	Step(m *M) error
}
```

- `Action.Pre(m)` checks whether the action is applicable in model state `m`.
- `Action.Invoke(sut)` executes against the real system under test `S` and captures its return values inside an immutable `Observation[M]`.
- `Observation.Step(m *M)` validates the observed result against `*m` and applies the state transition. Returning a non-nil error fails the property with a spec-scoped failure ID (`stateful:spec:<SpecName>`).
- **Model vs. SUT panic classification**: Panics inside `NewModel`, `ActionSpec.Gen`, `Draw`, `String`, `Pre`, `Observation.String`, `Step`, `CheckInvariant`, or `AfterStep` are tagged `stateful:model_panic:*` (while re-panicking internal `homun` control signals untouched). Panics inside `NewSUT` or `Action.Invoke` remain genuine SUT failures (`stateful:parallel:sut_panic` in parallel mode).

---

## 2. Sequential Stateful Execution (`stateful.Run`)

`stateful.Property(cfg)` embeds directly into `homun.Check`, `homun.Fuzz`, or `homun.Replay` using the unified Choice-Tape:

1. Construct `sut := cfg.NewSUT()` (registering `cfg.CloseSUT` via `t.Cleanup`) and `model := cfg.NewModel()`.
2. Run initial `CheckInvariant(sut, model)` and `AfterStep(t, sut, model)` hooks if set.
3. Execute `t.Repeat(0, maxSteps, ...)`:
   - Draw an action spec via `DrawWeighted`, draw arguments from `spec.Gen(model)`, snapshot `act.String()`, and check `act.Pre(model)`.
   - If `Pre(model)` is `false`, skip the step cleanly (`ddmin` deletes skipped `SpanElement` frames during shrinking).
   - Invoke `obs := act.Invoke(sut)`. If `obs` is indeterminate (`ObserveIndeterminate`), discard sequentially via `t.Assume(false)`.
   - Advance `obs.Step(&model)`, then run `CheckInvariant` and `AfterStep` (for `t.Target` / `t.Cover`).

Because every step is a `SpanElement` on the same Choice-Tape, shrinking automatically deletes irrelevant steps, deletes coupled pairs (`Put` + `Delete`), and simplifies action arguments in one unified loop.

---

## 3. Dynamic Resource Pools (`stateful.Bundle[T]`)

`stateful.Bundle[T comparable]` is a copy-on-write, ordered, deduplicated resource container embedded directly inside reference model `M` for lifecycle testing (`Create -> Read/Update -> Delete`):

```go
type Bundle[T comparable] struct { items []T }

func (b *Bundle[T]) Add(v T)                    // CoW insert (panics on non-reflexive values like NaN)
func (b *Bundle[T]) Remove(v T) bool            // CoW remove preserving insertion order
func (b Bundle[T]) Contains(v T) bool
func (b Bundle[T]) Len() int
func (b Bundle[T]) Empty() bool
func (b Bundle[T]) Items() []T                  // defensive copy
func (b Bundle[T]) Clone() Bundle[T]
func (b Bundle[T]) Equal(other Bundle[T]) bool  // order-sensitive equality
func (b Bundle[T]) Gen() homun.Gen[T]           // constant 1-choice ordinal draw
func (b Bundle[T]) GenOr(pickProb float64, fallback homun.Gen[T]) homun.Gen[T]
```

### Key Properties & Contracts

- **Copy-on-write safety**: `Add` and `Remove` allocate fresh backing slices so shallow model copies never alias across linearizer DFS branches. (Treat handle values `T` themselves as immutable identifiers.)
- **Constant 1-choice ordinal draw**: `Bundle.Gen()` draws an ordinal index in `[0, Len()-1]` (or `DrawUint64(0)` + zero value when empty). Recording the ordinal index rather than concrete runtime IDs keeps strict `Replay` and `RunParallel` retry rebinding deterministic even when the SUT allocates fresh random IDs on every run.
- **`BundleSpec` helper**: Draws a handle from `extract(m)`, skips calling `build` when the bundle is empty, and automatically gates `Pre` on `extract(m).Contains(handle) && action.Pre(m)`.
- **Order-sensitive `Equal`**: `Equal` compares insertion order to match ordinal-index generation.
- **Parallel total-operation contract**: Under `RunParallel`, `Pre` gates step planning against the post-prefix model; concurrent worker steps are not re-gated by `Pre` inside the linearizer DFS, so actions must handle concurrent deletion/empty states cleanly inside `Observation.Step`.

---

## 4. Concurrent Linearizability (`stateful.RunParallel`)

`ParallelConfig[S, M]` embeds `Config[S, M]` and adds `CloneModel`, `EqualModel` (optional, enables DFS state memoization), `Workers`, `MaxPrefixSteps`, `MaxParallelSteps`, `ParallelRetries`, `ShrinkRetries`, `AttemptTimeout`, `AbortSUT`, `FinalSnapshot`, `MaxUnknownRatio`, `MaxLinearizeNodes`, `MaxLinearizeTime`, and `UseSyncTest`.

### 4.1 Execution & Retry Rebinding

1. **Attempt 0 (live planning + execution)**:
   - Runs the sequential prefix against SUT #0, advancing `model` step-by-step and capturing each step's `(specIdx, genChoices, genSchema, limits)`.
   - Plans concurrent worker steps (`Workers` goroutines) against the **post-prefix model snapshot**, filtering `Pre == false` and capturing each worker step's sub-tape and `SubSchemaHash`.
   - Synchronizes worker steps via per-step barriers so concurrent steps overlap maximally, recording atomic call/return sequence timestamps (`CallSeq`, `RetSeq`).
2. **Retries (`attempt >= 1`, `ParallelRetries` / `ShrinkRetries`)**:
   - Constructs a fresh SUT and fresh model.
   - Re-draws every prefix step and post-prefix worker step via `tape.ReplayChoices` backed by **`NewExactReplaySource`** (`AtReplayBoundary` disabled) verifying exact choice consumption AND exact `SubSchemaHash` equality. This rebinds `Bundle[T]` ordinal draws to the fresh retry's live SUT handles while rejecting silent draw-structure drift.
   - If a retry hits `rebindMismatch` or ends up with `< 2` active workers, it is marked inconclusive (`parallel:rebind_mismatch`) without clearing `allUnknown`.
   - If a retry skips steps via `Pre == false` (`rebindPreSkipped > 0`, labeled `parallel:rebind_pre_skip`), any real violation (`NonLinearizable`, panic, deadlock) is still reported, but a truncated `Linearizable` result never clears `allUnknown` from a full-plan `Unknown` attempt 0.
3. **Verdict handling**:
   - All-`Unknown` plans are discarded via `t.Assume(false)` (never counted as passing checks).
   - `MaxUnknownRatio` fails the test if aggregate `Unknown / totalAttempts` exceeds the configured threshold.

### 4.2 Incomplete / Indeterminate Operations & Backtracking Checker (`internal/linearize`)

- **`stateful.ObserveIndeterminate(desc, step)`**: Models operations whose effect on the SUT is ambiguous (e.g., RPC timeout, client disconnect) — the linearizer searches both "applied at some point after `CallSeq`" and "never applied" branches.
- **Bitset DFS + memoization**: Uses a compact `uint64` bitset for up to 64 operations (falling back to general slice bitsets above 64), caches failed `(doneMask, state)` pairs when `EqualModel` is provided, and bounds search via `MaxLinearizeNodes` and `MaxLinearizeTime` (returning `Unknown` instead of hanging).
- **Porcupine differential oracle**: `internal/difftest` verifies `internal/linearize` against Porcupine across 500 randomized histories (including incomplete/subset-OR operations) with 0 disagreements.

### 4.3 Deadlock Watchdog, `AbortSUT`, `FinalSnapshot` & `testing/synctest`

- **Deadlock watchdog (`AttemptTimeout`)**: Cancels step barriers and sets a mutex-guarded `cancelled` flag before each worker registers `inFlight` so zero new `Invoke` calls start after timeout. When `AbortSUT` is provided, `AbortSUT` and worker join share a unified grace window; if workers or `AbortSUT` fail to exit in time, `CloseSUT` is skipped to avoid blocking on a leaked lock or racing with a live worker.
- **Quiescent `FinalSnapshot`**: Captures SUT state once all workers finish (inside the bubble when `UseSyncTest` is enabled) and validates it against every candidate linearization's final model state inside `linearize.Check` without touching the live SUT during DFS backtracking.
- **Virtual-time testing (`UseSyncTest: true`)**: Executes each attempt inside Go 1.27 `testing/synctest.Test` (deterministic virtual clock for TTLs/timers; `linearize.Check` runs outside the bubble so wall-clock `MaxLinearizeTime` works normally).
- **HTML timeline export (`HOMUN_HTML_TIMELINE=1|<dir>`)**: Writes a self-contained, XSS-escaped swimlane HTML timeline once for the final shrunk parallel failure.
