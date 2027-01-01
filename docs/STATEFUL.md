# homun — Stateful Testing & Concurrent Linearizability

This document specifies sequential model-based testing (`stateful.Run`), the Call/Step rule builders (`Rule`, `StaticRule`, `BundleRule`), dynamic resource pools (`stateful.Bundle[T]`), concurrent linearizability verification (`stateful.RunParallel`, `internal/linearize`, `testing/synctest`), and production concurrency/fault/crash-recovery recipes.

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

## 2. Call/Step Rules (`Rule`, `StaticRule`, `BundleRule`)

For most stateful tests, you do not need to define custom `Action` struct types by hand. `stateful.Rule`, `stateful.StaticRule`, and `stateful.BundleRule` build `ActionSpec[S, M]` directly from `call` (SUT side effect) and `step` (pure model transition) functions:

```go
type RuleOpts[M any, A any] struct {
	Pre       func(m M, args A) bool
	Format    func(args A) string
	CloneArgs func(args A) A
}

type BundleRuleOpts[M any, T comparable, A any] struct {
	Pre       func(m M, handle T, args A) bool
	Format    func(handle T, args A) string
	CloneArgs func(args A) A
}

func Rule[S any, M any, A any, R any](
	name string, weight int,
	genArgs func(m M) homun.Gen[A],
	call func(sut S, args A) R,
	step func(m *M, args A, res R) error,
	opts ...RuleOpts[M, A],
) ActionSpec[S, M]

func StaticRule[S any, M any, A any, R any](
	name string, weight int,
	genArgs homun.Gen[A],
	call func(sut S, args A) R,
	step func(m *M, args A, res R) error,
	opts ...RuleOpts[M, A],
) ActionSpec[S, M]

func BundleRule[S any, M any, T comparable, A any, R any](
	name string, weight int,
	extract func(m M) Bundle[T],
	genArgs func(handle T, m M) homun.Gen[A], // nil => zero A with 0 extra choices
	call func(sut S, handle T, args A) R,
	step func(m *M, handle T, args A, res R) error,
	opts ...BundleRuleOpts[M, T, A],
) ActionSpec[S, M]
```

### Contracts & Conventions

- **Zero explicit type parameters on the common path**: Go 1.27 infers `S`, `M`, `A`, `R` (and `T` for `BundleRule`) directly from the generator and `call`/`step` function signatures when no options are passed (and from `RuleOpts`/`BundleRuleOpts` when options are supplied).
- **Eager construction validation**: `Rule`, `StaticRule`, and `BundleRule` panic immediately at construction if required callbacks (`genArgs` on `Rule`, `extract` on `BundleRule`, `call`, or `step`) are `nil`, if `len(opts) > 1`, or if `StaticRule` receives a zero-value `homun.Gen[A]{}`.
- **Zero-argument conventions**:
  - For `Rule` / `StaticRule` with no arguments, pass `gen.Const(struct{}{})` (`A = struct{}`). Default formatting renders `name()` instead of `name(struct{}{})`.
  - For `BundleRule` with no extra arguments beyond the handle, pass `genArgs == nil` (consumes 0 extra choices beyond the bundle ordinal draw and formats as `name(handle)`). When `extract(m)` is empty, `BundleRule` consumes a single `DrawUint64(0)` sentinel, skips `genArgs`/`CloneArgs`/`Format`/`Pre`/`call`/`step`, and returns an empty sentinel action with `String() == "<empty bundle>"` and `Pre(m) == false` (matching `BundleSpec`).
- **Double-clone argument isolation (`CloneArgs`)**: When `CloneArgs != nil`, `planArgs := opt.CloneArgs(rawArgs)` runs once at draw/rebind time and `callArgs := opt.CloneArgs(planArgs)` runs immediately before invoking `call(sut, ...)`. `call` receives `callArgs`, while `Format`, `Pre`, and `step` always observe the untouched `planArgs`. This catches SUTs that mutate mutable arguments (such as `[]byte` or `map`) in place in both `stateful.Run` and `stateful.RunParallel`.
- **Immutable `R` snapshot contract**: `call` must return an immutable value or defensive snapshot `R` (never an alias into live SUT-owned mutable memory), because `step(m, args, res)` may be re-evaluated across multiple DFS backtracking branches during `stateful.RunParallel`. Immediately after `call` returns, `homun` formats the observation description (`"ok"` when `R` is `struct{}`, otherwise via value formatting) before constructing `Observe`, so subsequent external mutations cannot alter the recorded timeline label.
- **Indeterminate / incomplete outcomes**: `ObserveIndeterminate` intentionally stays on the lower-level `Spec` / `Action` interface. Use a custom `Action` whenever an operation can time out or leave an ambiguous partial effect on the SUT.

---

## 3. Sequential Stateful Execution (`stateful.Run`) & Execution Labels

`stateful.Property(cfg)` embeds directly into `homun.Check`, `homun.Fuzz`, or `homun.Replay` using the unified Choice-Tape:

1. Construct `sut := cfg.NewSUT()` (registering `cfg.CloseSUT` via `t.Cleanup`) and `model := cfg.NewModel()`.
2. Run initial `CheckInvariant(sut, model)` and `AfterStep(t, sut, model)` hooks if set.
3. Execute `t.Repeat(0, maxSteps, ...)`:
   - Draw an action spec via `DrawWeighted`, draw arguments from `spec.Gen(model)`, snapshot `act.String()`, and check `act.Pre(model)`.
   - If `Pre(model)` is `false`, skip the step cleanly (`ddmin` deletes skipped `SpanElement` frames during shrinking).
   - Invoke `obs := act.Invoke(sut)`. If `obs` is indeterminate (`ObserveIndeterminate`), discard sequentially via `t.Assume(false)`.
   - Advance `obs.Step(&model)`, then run `CheckInvariant` and `AfterStep` (for `t.Target` / `t.Cover`).

Because every step is a `SpanElement` on the same Choice-Tape, shrinking automatically deletes irrelevant steps, deletes coupled pairs (`Put` + `Delete`), and simplifies action arguments in one unified loop.

### Automatic Execution Labels (`HOMUN_STATS=1`)

Both `stateful.Property` and `stateful.ParallelProperty` emit automatic `[INFO]` execution labels on every passing iteration (visible under `HOMUN_STATS=1` or `homun.WithStats()`, and recorded in `Result.LabelCounts`):

- `action:<name>` — emitted once per passing iteration for each distinct action spec name that executed at least one step (across both the sequential prefix and concurrent workers in `ParallelProperty`, always recorded on the main property goroutine).
- `stateful:empty_plan` — emitted when 0 steps were planned for the iteration.
- `stateful:all_pre_skipped` — emitted when at least one step was planned, but every planned step was skipped because `Pre` returned `false`.

These labels make vacuous stateful runs (e.g., an overly strict `Pre` condition or misconfigured weights starving an action) immediately visible in `HOMUN_STATS=1` output.

---

## 4. Dynamic Resource Pools (`stateful.Bundle[T]`)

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
- **`BundleSpec` / `BundleRule` helpers**: Draw a handle from `extract(m)`, skip drawing extra arguments when the bundle is empty, and automatically gate `Pre` on `extract(m).Contains(handle) && ...`.
- **Order-sensitive `Equal`**: `Equal` compares insertion order to match ordinal-index generation.
- **Parallel total-operation contract**: Under `RunParallel`, `Pre` gates step planning against the post-prefix model; concurrent worker steps are not re-gated by `Pre` inside the linearizer DFS, so actions must handle concurrent deletion/empty states cleanly inside `Observation.Step`.

---

## 5. Concurrent Linearizability (`stateful.RunParallel`)

`ParallelConfig[S, M]` embeds `Config[S, M]` (inheriting `UseSyncTest`, `HashModel`, `Init`, `CloseSUT`/`CloseSUTErr`, etc.) and adds `CloneModel`, `EqualModel` (optional, enables DFS state memoization), `Workers`, `MaxPrefixSteps`, `MaxParallelSteps`, `ParallelRetries`, `ShrinkRetries`, `AttemptTimeout`, `AbortSUT`, `FinalSnapshot`, `MaxUnknownRatio`, `MaxLinearizeNodes`, `LinearizeTimeout`, and `Consistency`.

### 5.1 Execution & Retry Rebinding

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

### 5.2 Incomplete / Indeterminate Operations & Backtracking Checker (`internal/linearize`)

- **`stateful.ObserveIndeterminate(desc, step)`**: Models operations whose effect on the SUT is ambiguous (e.g., RPC timeout, client disconnect) — the linearizer searches both "applied at some point after `CallSeq`" and "never applied" branches.
- **Bitset DFS + WGL pruning + memoization**: Uses a `sorted`-indexed single-word `uint64` bitmask (`math/bits.TrailingZeros64`) for up to 64 operations (falling back to multi-word bitsets above 64), applies O(1) WGL earliest-return real-time bound pruning, caches failed `(doneMask, state)` pairs with zero-allocation inline FNV-1a hashing when `EqualModel` is provided, and bounds search via `MaxLinearizeNodes` and `LinearizeTimeout` (returning `Unknown` instead of hanging).
- **Failure localization (`BestPrefix` & `Blocked`)**: On `NonLinearizable` verdicts, `internal/linearize` records the valid linearization prefix maximizing completed operations first (breaking ties by total length including incomplete operations) (`BestPrefix`) and the eligible next completed operations that failed `Step` (`Blocked`), annotating `[ok #k]` / `[BLOCKED]` directly in both ASCII timelines (`FormatTimelineWithResult`) and HTML timelines (`HOMUN_HTML_TIMELINE=1`).
- **Porcupine differential oracle**: `internal/difftest` verifies `internal/linearize` against Porcupine across 500 randomized histories (including incomplete/subset-OR operations) with 0 disagreements.

### 5.3 Deadlock Watchdog, `AbortSUT`, `FinalSnapshot` & `testing/synctest`

- **Deadlock watchdog (`AttemptTimeout`)**: Cancels step barriers and sets a mutex-guarded `cancelled` flag before each worker registers `inFlight` so zero new `Invoke` calls start after timeout. When `AbortSUT` is provided, `AbortSUT` and worker join share a unified grace window; if workers or `AbortSUT` fail to exit in time, `CloseSUT` is skipped to avoid blocking on a leaked lock or racing with a live worker.
- **Quiescent `FinalSnapshot`**: Captures SUT state once all workers finish (inside the bubble when `UseSyncTest` is enabled) and validates it against every candidate linearization's final model state inside `linearize.Check` without touching the live SUT during DFS backtracking.
- **Virtual-time testing (`Config.UseSyncTest: true`)**: Configured via `Config.UseSyncTest` for both sequential `stateful.Run` (via `homun.SyncTest`) and `stateful.RunParallel` (inherited via embedded `Config`, accessible as `cfg.UseSyncTest` with no field shadowing). Executes each attempt inside Go 1.27 `testing/synctest.Test` (deterministic virtual clock for TTLs/timers: use `homun.Advance(d)` in sequential/single-goroutine steps, and `time.Sleep(d)` — or channel-serialized `homun.Advance(d)` — inside concurrent `RunParallel` workers since `synctest.Wait` forbids concurrent callers in one bubble; `linearize.Check` runs outside the bubble so wall-clock `LinearizeTimeout` works normally).
- **HTML & JSON trace export (`HOMUN_HTML_TIMELINE=1|<dir>`, `HOMUN_TRACE_JSON=1|<dir>|<file.json>`)**: Writes a self-contained, XSS-escaped swimlane HTML timeline and/or a `homun.trace.v1` JSON trace (open directly in `homun ui <trace.json>`) once for the final shrunk parallel failure.

---

## 6. Concurrency, Fault Injection & Crash-Recovery Recipes

Complete, runnable `-race`-clean implementations of these three patterns live in [`examples/stateful/recipes_test.go`](../examples/stateful/recipes_test.go).

### 6.1 Cooperative Yield Gaps (`runtime.Gosched()`)

Real storage engines and lock-free data structures often hide narrow race windows between a read and a subsequent write or CAS. When testing against a fake I/O layer or in-memory store, insert `runtime.Gosched()` at the fake I/O or lock-free boundary:

- Gives the Go scheduler a reliable preemption point between concurrent workers in `stateful.RunParallel`.
- Makes lost-update and stale-read races reproduce consistently across `ParallelRetries` and `ShrinkRetries`, letting the shrinker collapse the schedule to the minimal 2-worker interleaving cleanly.

### 6.2 Per-Action Fault Enums (`0 = FaultNone`)

Model transient I/O and disk faults directly as an integer enum field inside action arguments, with **`0` assigned to `FaultNone`**:

```go
type WriteFault uint8

const (
	FaultNone       WriteFault = iota // 0: shrinking always prefers dropping unneeded faults
	FaultShortWrite                   // 1: partial write returning (n, err)
	FaultDiskFull                     // 2: full failure leaving durable state unchanged
)
```

- Because Choice-Tape shrinking minimizes values toward `0` in shortlex order, extraneous faults in non-triggering steps automatically shrink to `FaultNone`, isolating the single minimal fault that triggers a bug.
- For partial failures such as `FaultShortWrite`, return the partial outcome `(n, err)` from `call` and apply the matching partial transition in `step` so the model tracks exact durable/in-memory semantics.

### 6.3 Quiescent Crash-Recovery via `FinalSnapshot`

To verify durability and WAL/crash recovery under concurrency without touching live SUT handles inside the linearizer DFS, implement crash-and-reopen inside `ParallelConfig.FinalSnapshot`:

```go
FinalSnapshot: func(sut *WALStore) func(walModel) error {
	// 1. Crash without flushing volatile buffers, reopen from durable storage,
	//    and capture the recovered state ONCE at quiescence.
	recovered := sut.CrashAndReopenSnapshot()
	return func(finalM walModel) error {
		// 2. CRITICAL: clone finalM before simulating the model crash!
		//    internal/linearize invokes this closure across candidate branches;
		//    mutating finalM's maps/slices in place would corrupt other DFS branches.
		m := cloneWALModel(finalM)
		onModelCrash(&m)
		return compareRecovered(recovered, m)
	}
},
```

- Always run `m := cloneModel(finalM)` before calling `onModelCrash(&m)` inside the returned closure so `internal/linearize` backtracking branches are never corrupted in place.
- Combine with `stateful.ObserveIndeterminate` (or implement `stateful.IndeterminateResult` on a `Rule`/`StaticRule`/`BundleRule` return type `R`) for in-flight writes or gateway RPC timeouts whose durability/effect is ambiguous, while keeping fsynced writes strictly durable across `onModelCrash`.
- For full-stack end-to-end examples combining these patterns, see [`examples/e2e/wal_kv_e2e_test.go`](../examples/e2e/wal_kv_e2e_test.go) (CRC-framed WAL + checkpoint compaction + fault injection + `t.TargetNamed` + crash recovery) and [`examples/e2e/http_session_server_e2e_test.go`](../examples/e2e/http_session_server_e2e_test.go) (HTTP session & wallet gateway combining `Bundle[T]`, `UseSyncTest`, `IndeterminateResult`/`ObserveIndeterminate`, and `t.Target`).
