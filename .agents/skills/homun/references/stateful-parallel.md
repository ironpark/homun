# homun Stateful, Bundle & Concurrent Linearizability Patterns

## 1. Call/Step Rules, Ergonomic Constructors & Functional Options

Separate side-effecting SUT calls (`call`) from pure reference model transitions (`step`) so the exact same rules drive both sequential `stateful.Run` and concurrent `stateful.RunParallel`. Go 1.27 infers all type parameters on the common path.

| Constructor | Signature Shape / Use Case | Options / Notes |
| --- | --- | --- |
| `StaticRule` / `Rule` | `call(sut, args) R`, `step(m, args, res) error` | `RuleOpts[M, A]`; `StaticRule` takes `Gen[A]`, `Rule` takes `func(M) Gen[A]` |
| `StaticRuleErr` / `RuleErr` | `call(sut, args) (R, error)`, `step(m, args, res, err) error` | Functional `RuleOpt[M, A]`: `WithPre`, `WithFormat`, `WithCloneArgs`; automatically checks `IndeterminateResult` on `R` **and** unwraps `err` via `%w` (`errors.AsType`) |
| `NoArgRule` / `NoArgRuleErr` | `call(sut) R` or `call(sut) (R, error)`, 0 arg choices | Functional `NoArgRuleOpt[M]`: `WithNoArgPre`, `WithNoArgFormat`; consumes **0** argument choices on Choice-Tape (replaces boilerplate `gen.Const(struct{}{})`) |
| `VoidRule` | `call(sut, args)` (no return), `step(m, args) error` | Functional `RuleOpt[M, A]`: `WithPre`, `WithFormat`, `WithCloneArgs` |
| `BundleRule` / `StaticBundleRule` | Draws live handle from `extract(m) Bundle[T]`; skips `genArgs` when empty | `BundleRule` takes `BundleRuleOpts`; `StaticBundleRule` takes static `Gen[A]` + `BundleRuleOpt[M, T, A]`: `WithBundlePre`, `WithBundleFormat`, `WithBundleCloneArgs` |
| `MixedBundleRule` | Live handle from `extract(m)` with prob `liveProb`, else `fallbackGen` | Functional `BundleRuleOpt[M, T, A]`; runs even when bundle is empty (ideal for testing stale/unknown handles) |
| `SeqRule` / `StaticSeqRule` | Single combined `exec(sut, m, args) error` callback | **Sequential-only**: panics in `RunParallel` / `ParallelProperty` during config validation — never pass to `RunParallel` |

```go
// Optional: implement stateful.IndeterminateResult on R (or an error type wrapped via %w) for timeouts.
type chargeRes struct {
	Status   int
	Balance  int
	TimedOut bool
}
func (r chargeRes) IsIndeterminate() bool { return r.TimedOut }

// 1) StaticRuleErr: handles (R, error) cleanly with functional options + %w IndeterminateResult unwrapping
loginRule := stateful.StaticRuleErr("Login", 4, gen.IntRange(10, 50),
	func(sut *Gateway, deposit int) (SessionID, error) { return sut.Login(deposit) },
	func(m *gwModel, deposit int, id SessionID, err error) error {
		if err != nil {
			return homun.WithFailureID("gw:login_err", err) // custom FailureID preserved on shrink
		}
		m.Sessions.Add(id)
		m.Balances[id] = deposit
		return nil
	},
	stateful.WithPre(func(m gwModel, _ int) bool { return m.Sessions.Len() < 20 }),
)

// 2) NoArgRule: 0 argument choices on the Choice-Tape
flushRule := stateful.NoArgRule("Flush", 2,
	func(sut *Gateway) error { return sut.Flush() },
	func(m *gwModel, err error) error { return err },
	stateful.WithNoArgPre(func(m gwModel) bool { return m.Sessions.Len() > 0 }),
)

// 3) StaticBundleRule / MixedBundleRule: live handles (and optional synthetic fallback handles)
chargeRule := stateful.StaticBundleRule("Charge", 5,
	func(m gwModel) stateful.Bundle[SessionID] { return m.Sessions },
	chargeArgsGen,
	func(sut *Gateway, id SessionID, a chargeArgs) chargeRes { return sut.Charge(id, a) },
	func(m *gwModel, id SessionID, a chargeArgs, got chargeRes) error {
		// MUST be total under RunParallel: handle concurrent deletion/expiry gracefully!
		if got.TimedOut {
			if bal, ok := m.Balances[id]; ok && bal >= a.Amount {
				m.Balances[id] = bal - a.Amount
			}
			return nil
		}
		return nil
	},
	// Omit WithBundleCloneArgs if chargeArgs implements stateful.Cloner[chargeArgs] (Clone() chargeArgs)!
)
```

- **`Cloner[T]` auto-detection**: If an argument type `A` implements `stateful.Cloner[A]` (`Clone() A`, identical signature to `homun.Cloner[A]`), every rule constructor automatically double-clones args (at draw/rebind and pre-call) when explicit `CloneArgs` / `WithCloneArgs` / `WithBundleCloneArgs` is omitted. `CloneArgs` panics are automatically attributed to `stateful:model_panic:*`, not SUT panics.
- **`Config.Init` & `Config.CloseSUTErr`**:
  - `Config.Init func(t *homun.T) (S, M)` is a unified initializer mutually exclusive with `NewSUT`/`NewModel`. Use it when initial config/keys/temp dirs must be drawn once and shared between SUT and model; `t.Context()` and `t.Cleanup()` are scoped per attempt (including inside `UseSyncTest: true`), and `RunParallel` deterministically replays init choices on every retry.
  - `Config.CloseSUTErr func(S) error` (mutually exclusive with `CloseSUT`) runs teardown assertions (`stateful:close_sut` / `stateful:parallel:close_sut`, or a custom `homun.WithFailureID` tag) while always preserving any primary failure or panic `FailureSig.ID`.
- **`homun.WithFailureID(id, err)` propagation**: Returning `homun.WithFailureID("domain:kind", err)` from any rule `step`, `CheckInvariant`, `CloseSUTErr`, or `FinalSnapshot` propagates that exact `FailureID` to Choice-Tape `SameFailure` shrinking instead of collapsing distinct bugs under a generic stateful ID.
- **`BundleRule` choice cost**: `BundleRule` with `genArgs == nil` consumes exactly 1 choice (ordinal handle index); `NoArgRule` / `NoArgRuleErr` consume 0 argument choices.
- **Error-Atomicity / Rollback Verification (`Config.CheckOnError` & `ObserveErr`)**: Set `Config.CheckOnError func(sut S, m M, action string, callErr error) error` (sequential `stateful.Run` only; panics in `ParallelConfig`) to verify that failed SUT calls (via `RuleErr`/`StaticRuleErr`/`NoArgRuleErr`, single-`error` `Rule`/`StaticRule`/`NoArgRule`/`BundleRule`, or `ObserveErr`) leave zero partial state leaks in `sut` relative to `m`. Runs before `CheckInvariant` with distinct `FailureID("stateful:error_atomicity:<action>")`.
- **Stateful Novelty Guidance (`Config.HashModel`) & `HOMUN_STATS=1` Blind-Spot Diagnostics**: Setting `Config.HashModel` (e.g., via `stateful.ModelHasher`) automatically feeds initial and per-step state hashes into `t.ObserveNovelty("stateful:state", ...)` alongside automatic action bigram/trigram novelty whenever `homun.WithCoverageGuided()` is enabled (and is inherited automatically by `ParallelConfig` if `ParallelConfig.HashModel` is nil). Enabling `HOMUN_STATS=1` / `WithStats()` surfaces `[WARN] never-executed actions` (both `Run` and `RunParallel`) and active action transition pair coverage (`A->B`).
- **Sequential Liveness (`Config.Liveness []stateful.LivenessSpec[S, M]`)**: Specify `{Name, WithinSteps, ResetOnCancel, When, Hold}` (sequential `stateful.Run` / DST only; panics in `ParallelConfig`). When `WithinSteps > 0`, counts executed (non-skipped) steps after `When` triggers and fails with `stateful:liveness:<name>` only when `elapsed >= WithinSteps` without `Hold` (shorter runs emit `liveness:inconclusive:<name>` so shrinking cannot cheat by truncating steps). When `WithinSteps == 0`, requires `Config.Final != nil` and evaluates strictly after `Config.Final`.

## 2. Concurrent Linearizability (`stateful.RunParallel`) & `ModelHasher`

```go
hashGWModel := func(m gwModel) uint64 {
	h := stateful.NewModelHasher()
	m.Sessions.Hash(h, func(h *stateful.ModelHasher, id SessionID) { h.WriteString(string(id)) })
	stateful.HashMap(h, m.Balances,
		func(h *stateful.ModelHasher, id SessionID) { h.WriteString(string(id)) },
		func(h *stateful.ModelHasher, bal int) { h.WriteInt(bal) },
	)
	h.WriteInt(m.TotalCharged)
	return h.Sum64()
}

stateful.RunParallel(t, stateful.ParallelConfig[*Gateway, gwModel]{
	Config: stateful.Config[*Gateway, gwModel]{
		Init: func(t *homun.T) (*Gateway, gwModel) {
			cap := t.Draw("cap", gen.IntRange(4, 32))
			return newGateway(t.TempDir(), cap), newGWModel(cap)
		},
		CloseSUTErr: func(g *Gateway) error { return g.CloseAndVerify() }, // MUST stop & join all goroutines
		Actions:     []stateful.ActionSpec[*Gateway, gwModel]{loginRule, flushRule, chargeRule, revokeRule},
		AfterStep: func(t *homun.T, _ *Gateway, m gwModel) {
			// Prefix-only on attempt 0: steer prefix toward deep/contended states
			t.Target(float64(m.Sessions.Len()*10 + m.TotalCharged))
		},
		UseSyncTest: true, // Go 1.27 testing/synctest virtual-time bubble (inherited by ParallelConfig)
	},
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	AttemptTimeout:   2 * time.Second, // non-synctest deadlock watchdog; pair with AbortSUT if needed
	CloneModel:       cloneGWModel,
	EqualModel:       equalGWModel,    // enables collision-safe memoization (10x+ faster DFS)
	HashModel:        hashGWModel,
	FinalSnapshot: func(g *Gateway) func(gwModel) error {
		snap := g.Snapshot()          // invoked ONCE at quiescence before CloseSUT/CloseSUTErr
		return func(finalM gwModel) error {
			// Pure closure: NEVER touch g inside here
			if !maps.Equal(snap, finalM.Balances) {
				return homun.WithFailureID("gw:snap_mismatch", fmt.Errorf("snap=%v != model=%v", snap, finalM.Balances))
			}
			return nil
		}
	},
})
```

- **`stateful.ModelHasher` & `Bundle.Hash`**: Use `stateful.NewModelHasher()` (`WriteBool`, `WriteInt`, `WriteInt64`, `WriteUint64`, `WriteFloat64` [normalizes `-0.0`/`NaN`], `WriteString`, `WriteBytes`, `Sum64`), `stateful.HashSlice(h, xs, writeElem)`, `stateful.HashMap(h, m, writeKey, writeVal)` (sorted-key deterministic), and `b.Hash(h, writeItem)` (order-sensitive, matching `Bundle.Equal`) for collision-safe deterministic `HashModel` without `hash/maphash` seed randomization or boundary collisions.
- **Consistency models (`ParallelConfig.Consistency`)**: Defaults to `stateful.ConsistencyLinearizable` (real-time order + WGL earliest-return pruning). Set `stateful.ConsistencySequential` to enforce per-worker program order while permitting cross-worker reordering (useful for caches, async-replicated reads, or lock-free queues); for explicit cross-client causal dependencies (`CallWithDeps`/`RecordWithDeps`), use `stateful.History` with `stateful.ConsistencyCausal` ([dst-history-chaos.md](dst-history-chaos.md)).

### Critical Parallel Contracts
- **Retry handle rebinding**: On retries (`attempt >= 1`), `RunParallel` re-draws prefix and worker sub-tapes via `NewExactReplaySource` so `Bundle[T]` ordinal indices re-bind to each retry's newly allocated SUT handles.
- **`Config.UseSyncTest: true` virtual time (shared across `stateful.Config` and embedded `ParallelConfig`)**:
  - Use `homun.Advance(15 * time.Minute)` in sequential steps (single goroutine per bubble — `synctest.Wait` panics if called concurrently) and `time.Sleep` (or channel-serialized `homun.Advance`) inside concurrent `RunParallel` workers, plus `time.NewTicker(time.Minute)` to advance virtual time in microseconds when all bubble goroutines are durably blocked.
  - Never hold a `sync.Mutex` across `time.Sleep` or channel waits (mutex lock is not durably blocked in `synctest`). Serialize concurrent virtual-time sleeps with a 1-buffered channel semaphore (`clockGate := make(chan struct{}, 1)`).
  - Invoke `http.Handler` in-process via `httptest.NewRequest` / `httptest.NewRecorder` (avoid OS sockets inside bubbles).
- **Quiescent crash-recovery in `FinalSnapshot`**:
  ```go
  FinalSnapshot: func(sut *WALStore) func(walModel) error {
      recovered := sut.CrashAndRecover() // once at quiescence
      return func(finalM walModel) error {
          m := cloneWALModel(finalM)     // CRITICAL: clone before crash mutation!
          m.mem = maps.Clone(m.durable)
          if !maps.Equal(recovered, m.mem) {
              return fmt.Errorf("recovered=%v != durable=%v", recovered, m.mem)
          }
          return nil
      }
  }
  ```
- **Fault injection shrinking**: Define fault enums with `0 = FaultNone` (`FaultNone`, `FaultTornTail`, `FaultENOSPC`) so Choice-Tape shortlex shrinking strips unneeded faults automatically.
- **Failure localization (`BestPrefix` & `Blocked`)**: On `NonLinearizable` verdicts, ASCII timelines annotate `[ok #k]` (longest valid linearization prefix maximizing completed ops) and `[BLOCKED]` (eligible next completed ops whose `Step` failed at that prefix, with exact per-op errors).
- **Visual debugging**: Export self-contained HTML swimlanes with `HOMUN_HTML_TIMELINE=1` (or `<dir>`) and `homun.trace.v1` JSON with `HOMUN_TRACE_JSON=1` (or `<file.json>`), then open the JSON in `homun ui <trace.json>` for synchronized `BestPrefix` playback and clickable `Blocked` quick-jumps. Use `HOMUN_STATS=1` to verify automatic `action:<name>` execution coverage.

> For distributed protocols with simulated networks, partitions, delays, and virtual-time nodes (`homun/sim`), see [dst-network.md](dst-network.md).
