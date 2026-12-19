---
name: homun
description: >-
  Writes, migrates (from rapid or testing/quick), and debugs Go 1.27+ property-based,
  differential, stateful, concurrent linearizability, and deterministic simulation tests
  with github.com/ironpark/homun. Use for homun.Check (including WithWorkers), stateful
  models, sim.Network/Disk/Clock DST, chaos adapters, sched.Run and homun test -inject
  overlays, github.com/ironpark/homun/spec codegen, homun explore soak runs, and
  HOMUN_TRACE_JSON debugging in homun ui.
license: MIT
compatibility: Go 1.27+ projects using github.com/ironpark/homun (and optionally github.com/ironpark/homun/cmd/homun CLI).
---

# homun — Go 1.27+ PBT, Stateful, Linearizability & DST Testing

`homun` is a stdlib-only Go 1.27+ testing framework with zero-reflection generation & shrinking built on a unified Choice-Tape engine. Follow the decision table, invariants, and verification loop below; load only the reference file needed for the current task.

## 1. Pick the Right API

| Goal | Use | Reference |
| --- | --- | --- |
| Property invariants, generators & coverage guards | `homun.Check` + `homun/gen`, `Cover`, `Always`, `Sometimes`, `Target`, `WithSwarm` | [references/generators.md](references/generators.md) |
| Differential, fuzz, `SyncTest` & multi-core | `CheckDiff`, `Fuzz`, `SyncTest`, `WithWorkers` / `HOMUN_WORKERS` | [references/diff-fuzz-synctest.md](references/diff-fuzz-synctest.md) |
| Sequential / parallel linearizability & bundles | `StaticRule` / `Rule` / `BundleRule` + `Run` / `RunParallel` / `LivenessSpec` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Deterministic network & TCP/HTTP DST | `sim.New`, `sim.NewTransport`, `sim.Actions`, `AttachTrace` | [references/dst-network.md](references/dst-network.md) |
| Virtual disk crash-consistency & clock DST | `sim.NewDisk` / `DiskActions` / `CrashStates` & `sim.NewClock` / `ClockActions` | [references/dst-disk-clock.md](references/dst-disk-clock.md) |
| Async DST linearizability & backend chaos | `stateful.NewHistory`, `Config.Final`, `homun/chaos` (`Controller[F]`, HTTP/SQL) | [references/dst-history-chaos.md](references/dst-history-chaos.md) |
| Controlled concurrency scheduling | `sched.Run`, `sched.Config`, `Mutex`/`RWMutex`/`Cond`/`Map`/`Pool` | [references/sched.md](references/sched.md) |
| Zero-leak stdlib overlay injection | `homun test -inject=os,time,net,rand,sched`, `sim.WithNode`, `MountDisk` | [references/inject-overlay.md](references/inject-overlay.md) |
| Zero-leak struct & interface codegen | `//go:generate homun gen` + `github.com/ironpark/homun/spec` in `*_test.go` | [references/codegen-spec.md](references/codegen-spec.md) |
| Replay, corpus, UI, soak runs & env vars | `homun replay`/`corpus`/`ui`/`explore`, `HOMUN_*` | [references/cli-debug-env.md](references/cli-debug-env.md) |
| Migrate from `rapid` or triage failures | Migration table & Symptom → Fix playbook | [references/migration-triage.md](references/migration-triage.md) |

## 2. Non-Negotiable Rules

### Core, Generators & Multi-Core
1. **Shadow `*testing.T` with `t *homun.T` & reuse helpers via `t.TB()`**: Always name the callback parameter `t *homun.T` inside `Check`/`Fuzz`/`Replay`/`SyncTest` (calling outer `*testing.T.Fatalf` triggers `runtime.Goexit`, bypassing shrinking). Pass `t.TB()` to existing `func(testing.TB)` helpers inside `Check`/`SyncTest` instead of duplicating `helper(testing.TB)` / `helperNoT()` variants.
2. **Go 1.27 API split**: Transformations are methods on `homun.Gen[T]` (`Map`, `FlatMap`, `Filter`, `IsZero`, `Example`); constructors/combinators are free functions in `github.com/ironpark/homun/gen`.
3. **Imperative composition, `t.Assume` & zero-tape termination**: Use `homun.Custom(func(s *homun.Source) T { ... })` and `t.Assume(cond)` (never bare `return`, which skews `Cover` denominators). Never put assertions inside generators; keep all-zero tapes terminating cleanly without discarding.
4. **Input isolation for mutable types**: Set `DiffSpec.Clone` in `CheckDiff` and `CloneArgs` in `RuleOpts`/`BundleRuleOpts` for slice/map/pointer inputs so SUT mutations never corrupt drawn logs or parallel retries.
5. **Multi-core safety (`WithWorkers` / `HOMUN_WORKERS`)**: Pin `homun.WithWorkers(1)` **only** when needed (shared mutable closure state, package-level globals/locks, global `sim.MountDisk`/`Bind*`). Do **not** pin for pure properties, per-iteration `t.TempDir()`, isolated `homun.SyncTest`, or read-only `sync.Once` fixtures.

### Stateful, Parallel, `synctest`, DST & `sched`
6. **Prefer Call/Step rules over manual `Action` structs**: Use `StaticRule`, `Rule`, and `BundleRule`; use `gen.Const(struct{}{})` for 0-arg rules and implement `IndeterminateResult` for ambiguous timeouts.
7. **Parallel total operations & `FinalSnapshot`**: Worker steps are not re-gated by `Pre` during linearizer DFS — handle concurrent deletion/expiry in `step`. Always set `EqualModel` + `HashModel`, and clone `finalM` before mutating inside `FinalSnapshot`.
8. **`SyncTest`, `UseSyncTest` & `sim.Network` bubble contracts**: Inside `homun.SyncTest`, `t.Draw`, `t.Sometimes`, `t.Cover`, and `t.Always` all work directly on the bubble root goroutine, and `homun.Advance(d)` already settles via `synctest.Sleep` (no extra `synctest.Wait()` needed). Join all goroutines in `CloseSUT`/`OnCrash`; never hold `sync.Mutex` across `time.Sleep`/channel waits; drive `sim.Network` only sequentially inside `homun.SyncTest` (never `RunParallel`) and guard `CheckInvariant` reads with a short `sync.Mutex`.
9. **`homun test -inject` & `sched.Run` contracts**: Prefer per-goroutine `sim.WithNode(env, fn)` (parallel-safe; wrap `net/http` with `sim.WrapHTTPHandler`/`NewHTTPClient`). Pin `homun.WithWorkers(1)` when using global `MountDisk`/`Bind*` or package-level locks in `sched.Run`; wrap external spawners with `sched.Tracked(fn)` and run native `go test -race` alongside `-inject=sched`.

### Codegen, Replay & Visual Traces
10. **Production zero-leak**: Never import `homun` or `homun/spec` in production `.go` files; declare all specs in `*_test.go` (`//go:generate homun gen` → `gen_homun_test.go` / `ext_gen_homun_test.go`).
11. **`spec.Bundle` strict vs `BindMixed`**: `pool.Bind(s.M, "p")` rejects `With<M>Args` in `Validate()`. Use `pool.BindMixed(s.M, "p")` for mixed live+synthetic handles (`With<M>MixedProb`, `With<M>UnboundArgs`).
12. **Replay & corpus hygiene**: Never hand-edit `.replay` tokens. Set `homun.WithPropID("stable_id")` in multi-`Check` tests or when sharing corpora with `homun.Fuzz`.

## 3. References (Load Only What You Need)

- [references/generators.md](references/generators.md) — `homun/gen` catalog, shrinking, `Custom`, `Assume`, `RandReader`, `Scope`, `Choose`, `Cover`/`CoverOneOf`/`CoverBool`/`Always`/`Sometimes`/`Target`, `WithSwarm`, `WithCoverageGuided`.
- [references/diff-fuzz-synctest.md](references/diff-fuzz-synctest.md) — `CheckDiff`, `Fuzz`, `SyncTest`, `WithWorkers`, `t.TB()`/`Context`/`TempDir`/`Advance`.
- [references/stateful-parallel.md](references/stateful-parallel.md) — `StaticRule`/`Rule`/`BundleRule`/`Bundle[T]`, `RunParallel`, `LivenessSpec`, `UseSyncTest`, `FinalSnapshot`.
- [references/dst-network.md](references/dst-network.md) — `sim.Network`, `sim.Transport` (`net.Conn`/`net.Listener`/`http`), `sim.Actions`, `AttachTrace`.
- [references/dst-disk-clock.md](references/dst-disk-clock.md) — `sim.Disk` (`DiskActions`, `CrashPlan`, `CrashStates`, `Root`) & `sim.Clock` (`Ticker`, `AfterFunc`, `ClockActions`).
- [references/dst-history-chaos.md](references/dst-history-chaos.md) — async `stateful.History`, `Config.Final`, `kind: "bundle"`, `homun/chaos` (generic `Controller[F]`, HTTP & SQL).
- [references/sched.md](references/sched.md) — `sched.Run`, `Config`, `Mutex`/`RWMutex`/`Cond`/`Map`/`Pool`/`WaitGroup`/`Once`, `FailureID`s.
- [references/inject-overlay.md](references/inject-overlay.md) — `homun test -inject`, `sim.WithNode`, `MountDisk`/`Bind*`, closed-world shim policy.
- [references/codegen-spec.md](references/codegen-spec.md) — `homun gen` + `homun/spec` (`Struct`, `PtrStruct`, `Stateful`, `Bundle`, rules, pitfalls).
- [references/cli-debug-env.md](references/cli-debug-env.md) — `homun replay`, `corpus`, `ui`, `explore`, and `HOMUN_*` env vars.
- [references/migration-triage.md](references/migration-triage.md) — `rapid`/`testing/quick` migration map and failure symptom → fix playbook.

## 4. Mandatory Verification Loop

```bash
go test -count=1 -race ./...                                     # 1. Race-clean, uncached test run
HOMUN_STATS=1 go test -v -count=1 -run '^TestTarget$' ./...      # 2. Non-vacuous Cover & action:<name>
go generate ./... && homun gen -check                            # 3. Zero drift if using homun gen
HOMUN_REPLAY='v1:...' go test -count=1 -run '^TestTarget$' ./... # 4. Strict single-token reproduction
HOMUN_TRACE_JSON=1 go test -run '^TestTarget$' ./...             # 5. Export JSON trace -> homun ui <file.json>
```
