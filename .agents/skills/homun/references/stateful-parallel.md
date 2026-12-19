# homun Stateful, Bundle & Concurrent Linearizability Patterns

## 1. Call/Step Rules (`StaticRule`, `Rule`, `BundleRule`, `IndeterminateResult`)

Separate side-effecting SUT calls (`call`) from pure reference model transitions (`step`) so the exact same rules drive both sequential `stateful.Run` and concurrent `stateful.RunParallel`. Go 1.27 infers all type parameters on the common path.

```go
// Optional: implement stateful.IndeterminateResult on R for ambiguous RPC timeouts.
type chargeRes struct {
	Status   int
	Balance  int
	TimedOut bool
}
func (r chargeRes) IsIndeterminate() bool { return r.TimedOut }

// 1) StaticRule: args generator does not depend on model M
loginRule := stateful.StaticRule("Login", 4, gen.IntRange(10, 50),
	func(sut *Gateway, deposit int) SessionID { return sut.Login(deposit) },
	func(m *gwModel, deposit int, id SessionID) error {
		m.Sessions.Add(id)
		m.Balances[id] = deposit
		return nil
	},
)

// 2) Rule with RuleOpts: model-dependent genArgs + Pre + double-clone CloneArgs
batchRule := stateful.Rule("BatchPut", 3,
	func(_ gwModel) homun.Gen[[]kvPair] { return gen.SliceOf(pairGen, 1, 3) },
	func(sut *Gateway, pairs []kvPair) error { return sut.BatchPut(pairs) },
	func(m *gwModel, pairs []kvPair, err error) error { /* verify & update m */ return nil },
	stateful.RuleOpts[gwModel, []kvPair]{
		Pre:       func(m gwModel, _ []kvPair) bool { return len(m.Balances) < 20 },
		CloneArgs: slices.Clone[[]kvPair], // cloned at draw/rebind AND immediately pre-call
	},
)

// 3) BundleRule: draws live handle from Bundle[T], skips genArgs when empty
chargeRule := stateful.BundleRule("Charge", 5,
	func(m gwModel) stateful.Bundle[SessionID] { return m.Sessions },
	func(_ SessionID, _ gwModel) homun.Gen[chargeArgs] { return chargeArgsGen }, // nil for handle-only rules
	func(sut *Gateway, id SessionID, a chargeArgs) chargeRes { return sut.Charge(id, a) },
	func(m *gwModel, id SessionID, a chargeArgs, got chargeRes) error {
		// MUST be total under RunParallel: handle concurrent deletion/expiry gracefully!
		if got.TimedOut {
			// Indeterminate branch: apply effect if valid; linearizer also explores skipping.
			if bal, ok := m.Balances[id]; ok && bal >= a.Amount {
				m.Balances[id] = bal - a.Amount
			}
			return nil
		}
		// Check deterministic outcome against m...
		return nil
	},
)
```

- Use `gen.Const(struct{}{})` for 0-argument `StaticRule` / `Rule` (formats cleanly as `Fsync()` and `ok`).
- `BundleRule` with `genArgs == nil` consumes exactly 1 choice (ordinal handle index).
- `CloneArgs` panics are automatically attributed to `stateful:model_panic:*`, not SUT panics.
- **Sequential Liveness (`Config.Liveness []stateful.LivenessSpec[S, M]`)**: Specify `{Name, WithinSteps, ResetOnCancel, When, Hold}` (sequential `stateful.Run` / DST only; panics in `ParallelConfig`). When `WithinSteps > 0`, counts executed (non-skipped) steps after `When` triggers and fails with `stateful:liveness:<name>` only when `elapsed >= WithinSteps` without `Hold` (shorter runs emit `liveness:inconclusive:<name>` so shrinking cannot cheat by truncating steps). When `WithinSteps == 0`, requires `Config.Final != nil` and evaluates strictly after `Config.Final`.

## 2. Concurrent Linearizability (`stateful.RunParallel`)

```go
stateful.RunParallel(t, stateful.ParallelConfig[*Gateway, gwModel]{
	Config: stateful.Config[*Gateway, gwModel]{
		NewSUT:   newGateway,
		CloseSUT: func(g *Gateway) { g.Close() }, // MUST stop & join all background goroutines
		NewModel: newGWModel,
		Actions:  []stateful.ActionSpec[*Gateway, gwModel]{loginRule, chargeRule, revokeRule},
		AfterStep: func(t *homun.T, _ *Gateway, m gwModel) {
			// Prefix-only on attempt 0: steer prefix toward deep/contended states
			t.Target(float64(m.Sessions.Len()*10 + m.TotalCharged))
		},
	},
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	AttemptTimeout:   2 * time.Second, // non-synctest deadlock watchdog; pair with AbortSUT if needed
	CloneModel:       cloneGWModel,
	EqualModel:       equalGWModel,    // enables collision-safe memoization (10x+ faster DFS)
	HashModel:        hashGWModel,
	UseSyncTest:      true,            // Go 1.27 testing/synctest virtual-time bubble
	FinalSnapshot: func(g *Gateway) func(gwModel) error {
		snap := g.Snapshot()          // invoked ONCE at quiescence before CloseSUT
		return func(finalM gwModel) error {
			// Pure closure: NEVER touch g inside here
			if !maps.Equal(snap, finalM.Balances) {
				return fmt.Errorf("snap=%v != model=%v", snap, finalM.Balances)
			}
			return nil
		}
	},
})
```

### Critical Parallel Contracts
- **Retry handle rebinding**: On retries (`attempt >= 1`), `RunParallel` re-draws prefix and worker sub-tapes via `NewExactReplaySource` so `Bundle[T]` ordinal indices re-bind to each retry's newly allocated SUT handles.
- **`UseSyncTest: true` virtual time (supported on both `stateful.Config` and `ParallelConfig`)**:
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
