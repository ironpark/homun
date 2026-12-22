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
| Differential, fuzz, fixtures, `Exhaust`, `SyncTest` & multi-core | `CheckDiff`, `CheckWithFixture`, `Exhaust`, `Fuzz`, `SyncTest`, `Settle`/`AdvanceUntil`, `WithWorkers` / `HOMUN_WORKERS` | [references/diff-fuzz-synctest.md](references/diff-fuzz-synctest.md) |
| Sequential / parallel linearizability & bundles | `Config.Init`, `StaticRuleErr` / `NoArgRule` / `BundleRule` / `ModelHasher` + `Run` / `RunParallel` / `LivenessSpec` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Deterministic network & TCP/HTTP DST | `sim.New`, `DeliverAll`/`Pump`, `sim.NewPipeHTTP`, `sim.NewTransport` (`ServeHTTP`), `sim.Actions`, `AttachTrace` | [references/dst-network.md](references/dst-network.md) |
| Virtual disk crash-consistency & clock DST | `sim.NewDisk` / `DiskActions` / `CrashStates` & `sim.NewClock` / `ClockActions` | [references/dst-disk-clock.md](references/dst-disk-clock.md) |
| Async DST linearizability & backend chaos | `stateful.NewHistory`, `Config.Final`, `homun/chaos` (`Controller[F]`, HTTP/SQL) | [references/dst-history-chaos.md](references/dst-history-chaos.md) |
| Controlled concurrency scheduling | `sched.Run`, `sched.Config`, `Mutex`/`RWMutex`/`Cond`/`Map`/`Pool` | [references/sched.md](references/sched.md) |
| Zero-leak stdlib overlay injection | `homun test -inject=os,time,net,rand,sched`, `sim.WithNode`, `MountDisk` | [references/inject-overlay.md](references/inject-overlay.md) |
| Zero-leak struct & interface codegen | `//go:generate homun gen` + `github.com/ironpark/homun/spec` in `*_test.go` | [references/codegen-spec.md](references/codegen-spec.md) |
| Replay, corpus, UI, SVG, soak runs & env vars | `homun replay`/`corpus`/`ui`/`svg`/`explore`, `HOMUN_*` | [references/cli-debug-env.md](references/cli-debug-env.md) |
| Migrate from `rapid` or triage failures | Migration table & Symptom → Fix playbook | [references/migration-triage.md](references/migration-triage.md) |

## 2. Non-Negotiable Rules

### Core, Generators & Multi-Core
1. **Shadow `*testing.T` with `t *homun.T` & reuse helpers via `t.TB()`**: Always name the callback parameter `t *homun.T` inside `Check`/`Fuzz`/`Replay`/`SyncTest` (calling outer `*testing.T.Fatalf` triggers `runtime.Goexit`, bypassing shrinking). Pass `t.TB()` to existing `func(testing.TB)` helpers inside `Check`/`SyncTest` instead of duplicating `helper(testing.TB)` / `helperNoT()` variants.
2. **Go 1.27 API split**: Transformations are methods on `homun.Gen[T]` (`Map`, `FlatMap`, `Filter`, `IsZero`, `Example`); constructors/combinators are free functions in `github.com/ironpark/homun/gen`.
3. **Imperative composition, anti-misuse & zero-tape termination**: Use `homun.Custom` and `t.Assume(cond)` (never bare `return`, which skews `Cover` denominators); never assert inside generators and keep all-zero tapes terminating cleanly. Avoid recurring traps: use `gen.BoolP`/`Chance` (never `IntRange(0,9)==0`), `gen.NonZeroByte()`/`Excluding` (never `.Filter` rejecting `0`), `t.RandReader()` (never `crypto/rand.Reader`), and `t.CoverOneOf`/`WithStrictCoverage()` (never dynamic-label `Cover` or unguarded branch-local `Sometimes`).
4. **Input isolation for mutable types**: Implement `Cloner[T]` (`Clone() T`) for automatic cloning in `CheckDiff` and `stateful` rules when explicit `DiffSpec.Clone`/`CloneArgs` is omitted, or pass `Clone`/`CloneArgs` explicitly for slice/map/pointer inputs so SUT mutations never corrupt drawn logs or parallel retries.
5. **Multi-core, per-worker fixtures & exhaustive tiny domains**: Pin `homun.WithWorkers(1)` **only** for shared mutable closure state, package-level globals/locks, or global `sim.MountDisk`/`Bind*` — **not** for pure properties, per-iteration `t.TempDir()`, isolated `homun.SyncTest`, read-only `sync.Once` fixtures, or expensive per-worker fixtures (use `homun.CheckWithFixture` instead of pinning `WithWorkers(1)`). Use `homun.Exhaust` for tiny finite domains or 0-draw checks (no dummy `gen.Const(struct{}{})`).

### Stateful, Parallel, `synctest`, DST & `sched`
6. **Prefer ergonomic Call/Step rules & unified lifecycle**: Use `StaticRuleErr`/`RuleErr`/`NoArgRule`/`NoArgRuleErr`/`VoidRule`/`StaticBundleRule`/`MixedBundleRule` (and `StaticRule`/`Rule`/`BundleRule`), `Config.Init` for shared drawn setup, `Config.CloseSUTErr` for teardown assertions, and `IndeterminateResult` for ambiguous timeouts. Never pass sequential-only `SeqRule`/`StaticSeqRule` to `RunParallel`.
7. **Parallel total operations & `FinalSnapshot`**: Worker steps are not re-gated by `Pre` during linearizer DFS — handle concurrent deletion/expiry in `step`. Always set `EqualModel` + `HashModel` (use `stateful.ModelHasher`), and clone `finalM` before mutating inside `FinalSnapshot`.
8. **`SyncTest`, `UseSyncTest` & `sim.Network` bubble contracts**: Inside `homun.SyncTest`, `t.Draw`, `t.Sometimes`, `t.Cover`, and `t.Always` all work directly on the bubble root goroutine; `homun.Advance(d)`, `homun.Settle()`, and `homun.AdvanceUntil(target)` settle via `synctest.Wait`/`Sleep`. Use `sim.NewPipeHTTP` for zero-socket streaming HTTP, `net.DeliverAll`/`Pump` for network draining, and `tr.ServeHTTP`/`HTTPClient` for TCP HTTP fixtures. Join all goroutines in `CloseSUT`/`OnCrash`; never hold `sync.Mutex` across `time.Sleep`/channel waits; drive `sim.Network` sequentially inside `homun.SyncTest` (never `RunParallel`) and guard `CheckInvariant` reads with a short `sync.Mutex`.
9. **`homun test -inject` & `sched.Run` contracts**: Prefer per-goroutine `sim.WithNode(env, fn)` (parallel-safe; wrap `net/http` with `sim.WrapHTTPHandler`/`NewHTTPClient`). Pin `homun.WithWorkers(1)` when using global `MountDisk`/`Bind*` or package-level locks in `sched.Run`; wrap external spawners with `sched.Tracked(fn)` and run native `go test -race` alongside `-inject=sched`.

### Codegen, Replay & Visual Traces
10. **Production zero-leak**: Never import `homun` or `homun/spec` in production `.go` files; declare all specs in `*_test.go` (`//go:generate homun gen` → `gen_homun_test.go` / `ext_gen_homun_test.go`).
11. **`spec.Bundle` strict vs `BindMixed`**: `pool.Bind(s.M, "p")` rejects `With<M>Args` in `Validate()`. Use `pool.BindMixed(s.M, "p")` for mixed live+synthetic handles (`With<M>MixedProb`, `With<M>UnboundArgs`).
12. **Replay & corpus hygiene**: Never hand-edit `.replay` tokens. Single-`Check` top-level tests default to `t.Name()` and do **not** need manual `WithPropID`; set `homun.WithPropID("stable_id")` only for multi-`Check` tests or when sharing corpora with `homun.Fuzz`.

## 3. References (Load Only What You Need)

- [references/generators.md](references/generators.md) — `homun/gen` catalog, shrinking, `Custom`, `Assume`, `RandReader`, `Scope`, `Choose`, `Cover`/`CoverOneOf`/`CoverBool`/`Always`/`Sometimes`/`Target`, `WithSwarm`, `WithCoverageGuided`.
- [references/diff-fuzz-synctest.md](references/diff-fuzz-synctest.md) — `CheckDiff`, `CheckWithFixture`, `Exhaust`, `Fuzz`, `SyncTest`, `Settle`/`AdvanceUntil`, `WithWorkers`, `Cloner[T]`, `t.TB()`/`Context`/`TempDir`.
- [references/stateful-parallel.md](references/stateful-parallel.md) — `Config.Init`/`CloseSUTErr`, ergonomic rules (`StaticRuleErr`/`NoArgRule`/`VoidRule`/`StaticBundleRule`/`MixedBundleRule`), `ModelHasher`, `RunParallel`, `LivenessSpec`, `FinalSnapshot`.
- [references/dst-network.md](references/dst-network.md) — `sim.Network`, `DeliverAll`/`Pump`/`PumpFiltered`, `sim.NewPipeHTTP`, `sim.Transport` (`ServeHTTP`/`HTTPClient`), `sim.Actions`, `AttachTrace`.
- [references/dst-disk-clock.md](references/dst-disk-clock.md) — `sim.Disk` (`DiskActions`, `CrashPlan`, `CrashStates`, `Root`) & `sim.Clock` (`Ticker`, `AfterFunc`, `ClockActions`).
- [references/dst-history-chaos.md](references/dst-history-chaos.md) — async `stateful.History`, `Config.Final`, `kind: "bundle"`, `homun/chaos` (generic `Controller[F]`, HTTP & SQL).
- [references/sched.md](references/sched.md) — `sched.Run`, `Config`, `Mutex`/`RWMutex`/`Cond`/`Map`/`Pool`/`WaitGroup`/`Once`, `FailureID`s.
- [references/inject-overlay.md](references/inject-overlay.md) — `homun test -inject`, `sim.WithNode`, `MountDisk`/`Bind*`, closed-world shim policy.
- [references/codegen-spec.md](references/codegen-spec.md) — `homun gen` + `homun/spec` (`Struct`, `PtrStruct`, `Stateful`, `Bundle`, rules, pitfalls).
- [references/cli-debug-env.md](references/cli-debug-env.md) — `homun replay`, `corpus`, `ui`, `svg`, `explore`, and `HOMUN_*` env vars.
- [references/migration-triage.md](references/migration-triage.md) — `rapid`/`testing/quick` migration map and failure symptom → fix playbook.

## 4. Mandatory Verification Loop

```bash
go test -count=1 -race ./...                                     # 1. Race-clean, uncached test run
HOMUN_STATS=1 go test -v -count=1 -run '^TestTarget$' ./...      # 2. Non-vacuous Cover & action:<name>
go generate ./... && homun gen -check                            # 3. Zero drift if using homun gen
HOMUN_REPLAY='v1:...' go test -count=1 -run '^TestTarget$' ./... # 4. Strict single-token reproduction
HOMUN_TRACE_JSON=1 go test -run '^TestTarget$' ./...             # 5. Export JSON trace -> homun ui / homun svg <file.json>
```
