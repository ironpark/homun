---
name: homun
description: >-
  Writes, migrates (from pgregory.net/rapid or testing/quick), and debugs Go 1.27+
  property-based, differential, stateful, concurrent linearizability, and
  deterministic simulation (DST) tests with github.com/ironpark/homun. Use when
  writing homun.Check, homun.WithWorkers / HOMUN_WORKERS, homun.WithSwarm /
  HOMUN_SWARM, homun.WithCoverageGuided / HOMUN_COVERAGE_GUIDED, homun.CheckDiff,
  homun.Fuzz, homun.SyncTest, t.Target, t.Cover, stateful.Run, stateful.RunParallel
  (StaticRule, Rule, BundleRule, Bundle, IndeterminateResult, UseSyncTest),
  sim.Network / sim.Transport / sim.Actions / sim.Disk / sim.DiskActions /
  sim.Clock / sim.ClockActions / sim.WithNode / sim.NodeEnv / sim.MountDisk /
  sim.BindDisk / sim.BindClock / sim.BindRand / sim.BindTransport /
  stateful.History / stateful.LivenessSpec / AttachTrace, sched.Run,
  homun test -inject=os,time,sched,net,rand, t.Always / t.Sometimes /
  t.Unreachable / WithExpectReached, homun/chaos (HTTPController, SQLController), gen.OrNil / gen.ComplexRange /
  gen.SQLNull, running homun gen with github.com/ironpark/homun/spec (spec.Struct, spec.PtrStruct, spec.Stateful,
  spec.Bundle / BindMixed, spec.Elem / NullElem, spec.ComplexRange, named
  variants, concrete generics, mutual recursion), running continuous exploration
  with homun explore, inspecting HOMUN_TRACE_JSON / HOMUN_HTML_TIMELINE in
  homun ui, or reproducing failures with HOMUN_REPLAY, homun replay, and homun corpus.
license: MIT
compatibility: Go 1.27+ projects using github.com/ironpark/homun (and optionally github.com/ironpark/homun/cmd/homun CLI).
---

# homun — Go 1.27+ PBT, Stateful, Linearizability & DST Testing

`homun` is a stdlib-only Go 1.27+ testing framework with zero-reflection generation & shrinking built on a unified Choice-Tape engine. Follow the decision table, strict invariants, and verification loop below; load only the reference file needed for the current task.

## 1. Pick the Right API

| Goal | Use | Reference |
| --- | --- | --- |
| Property invariants & generators | `homun.Check(t, func(t *homun.T) { ... })` + `homun/gen` | [references/generators.md](references/generators.md) |
| Multi-core exploration | `homun.WithWorkers(n)` / `HOMUN_WORKERS=n` (`WithWorkers(1)` to pin sequential) | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Compare Candidate vs Reference oracle | `homun.CheckDiff(t, homun.DiffSpec[In, Out]{...})` (with path-level diffs) | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Reach extreme values / deep states | `t.Target(score)` / `WithSwarm()` / `WithCoverageGuided()` (`HOMUN_SWARM`, `HOMUN_COVERAGE_GUIDED`) | [references/generators.md](references/generators.md) |
| Guard against vacuous passes / liveness | `t.Cover` / `t.Always` / `t.Sometimes` / `t.Unreachable` / `WithExpectReached` + `stateful.LivenessSpec` | [references/generators.md](references/generators.md) |
| Virtual-time property (TTL, timers) | `homun.SyncTest(t, func(t *homun.T) { ... })` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Sequential / parallel linearizability | `stateful.StaticRule` / `Rule` / `BundleRule` + `stateful.Run` / `RunParallel` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Dynamic handles & ambiguous timeouts | `stateful.Bundle[T]`, `BundleRule`, `stateful.IndeterminateResult` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Deterministic network/HTTP/TCP DST | `homun.SyncTest(t, stateful.Property(cfg))` + `sim.New` / `sim.NewTransport` (`net.Conn`/`net.Listener`) / `sim.Actions` | [references/dst-sim.md](references/dst-sim.md) |
| Crash-consistent virtual disk & per-node clock DST | `sim.NewDisk` / `sim.DiskActions` / `CrashStates` & `sim.NewClock` / `sim.ClockActions` | [references/dst-sim.md](references/dst-sim.md) |
| Async DST linearizability & bundles | `stateful.NewHistory` / `Config.Final` / `net.Elapsed` / `disk.AttachTrace` | [references/dst-sim.md](references/dst-sim.md) |
| HTTP & SQL backend chaos testing | `github.com/ironpark/homun/chaos` (`HTTPController`/`RoundTripper`, `SQLController`/`WrapConnector`) | [references/dst-sim.md](references/dst-sim.md) |
| Zero-leak stdlib `os`/`time`/`net`/`rand`/`sched` injection | `homun test -inject=os,time,net,rand,sched` + `sim.WithNode` / `MountDisk` / `sched.Run` | [references/sched-inject.md](references/sched-inject.md) |
| Zero-leak struct & interface codegen | `//go:generate homun gen` + `github.com/ironpark/homun/spec` in `*_test.go` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Continuous soak / CI bug-hunting | `homun explore -duration=10m -out=artifacts ./...` (dedup, replay verify, summary) | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Fuzzing, replay & GPU trace inspection | `homun.Fuzz`, `HOMUN_TRACE_JSON=1`, `homun ui [-corpus=...] [trace.json]` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Migrate from `rapid` or triage failures | Rapid mapping table & Symptom → Fix playbook | [references/migration-triage.md](references/migration-triage.md) |

## 2. Non-Negotiable Rules

### Core, Generators & Multi-Core
1. **Shadow `*testing.T` with `t *homun.T`**: Always name the callback parameter `t *homun.T` inside `Check`/`Fuzz`/`Replay`/`SyncTest`. Calling the outer `*testing.T`'s `Fatalf` triggers `runtime.Goexit`, bypassing shrinking.
2. **Go 1.27 API split**: Transformations are methods on `homun.Gen[T]` (`Map`, `FlatMap`, `Filter`, `IsZero`, `Example`); constructors/combinators are free functions in `github.com/ironpark/homun/gen`.
3. **Imperative composition & zero-tape termination**: Use `homun.Custom(func(s *homun.Source) T { ... })`. Never put assertions inside generators; keep all-zero tapes terminating cleanly without discarding.
4. **Input isolation for mutable types**: Set `DiffSpec.Clone` in `CheckDiff` and `CloneArgs` in `RuleOpts`/`BundleRuleOpts` for slice/map/pointer inputs so SUT mutations never corrupt drawn logs or parallel retries.
5. **Multi-core safety (`WithWorkers` / `HOMUN_WORKERS`)**: Properties run with `n > 1` workers must be concurrency-safe (no unsynchronized shared closure state or outer `*testing.T` calls). Results are identical across parallel counts `n >= 2` (distinct PRNG stream from `n = 1`). Pin `homun.WithWorkers(1)` on tests with shared local state so `HOMUN_WORKERS` env never overrides them.

### Stateful, Parallel, `synctest` & `sim` DST
6. **Prefer Call/Step rules over manual `Action` structs**: Use `stateful.StaticRule`, `Rule`, and `BundleRule`; use `gen.Const(struct{}{})` for 0-arg rules and implement `stateful.IndeterminateResult` (`IsIndeterminate() bool`) for ambiguous timeouts.
7. **Parallel total operations & `FinalSnapshot`**: Worker steps are not re-gated by `Pre` during linearizer DFS — handle concurrent deletion/expiry in `step`. Always set `EqualModel` + `HashModel`, and always `m := cloneModel(finalM)` before mutating inside `FinalSnapshot` closures.
8. **`UseSyncTest` & `sim.Network` bubble contracts**: Join all goroutines in `CloseSUT` and `OnCrash`; never hold `sync.Mutex` across `time.Sleep`/channel waits (use a 1-buffered channel semaphore); drive `sim.Network` only from sequential `stateful.Property` inside `homun.SyncTest` (never `RunParallel`) and protect state read by `CheckInvariant` with a short `sync.Mutex`.
9. **`homun test -inject` & `sim.WithNode` / `sched.Run` contracts**: Prefer per-goroutine `sim.WithNode(env, fn)` (parallel-safe, auto-inherited across `go`/`wg.Go`/`context.AfterFunc` without `-inject=sched`; wrap `net/http` servers with `sim.WrapHTTPHandler` and clients with `sim.NewHTTPClient`). Pin `homun.WithWorkers(1)` when using global `MountDisk`/`BindDisk`/`BindClock`/`BindRand`/`BindTransport` or package-level locks in `sched.Run`; wrap external spawners with `sched.Tracked(fn)` and run native `go test -race` alongside `-inject=sched`.

### Codegen, Replay & Visual Traces
10. **Production zero-leak**: Never import `homun` or `homun/spec` in production `.go` files; declare all codegen specs in `*_test.go` (`//go:generate homun gen` → `gen_homun_test.go` / `ext_gen_homun_test.go`).
11. **`spec.Bundle` strict vs `BindMixed` handles**: `pool.Bind(s.M, "p")` rejects `With<M>Args` in `Validate()`. Use `pool.BindMixed(s.M, "p")` for mixed live+synthetic `Bundle.GenOr` (no `Pre` `Contains` gate, customizable via `With<M>MixedProb` and `With<M>UnboundArgs`).
12. **Replay & corpus hygiene**: Never hand-edit `.replay` tokens. Set `homun.WithPropID("stable_id")` in multi-`Check` tests or when sharing corpora with `homun.Fuzz`.

## 3. References (Load Only What You Need)

- **[references/generators.md](references/generators.md)** — `homun/gen` catalog, Choice-Tape shrinking, `Custom`, `Cover`, `Target`, `WithSwarm`, `WithCoverageGuided`.
- **[references/stateful-parallel.md](references/stateful-parallel.md)** — `StaticRule`/`Rule`/`BundleRule`/`Bundle[T]`, `RunParallel`, `BestPrefix`/`Blocked`, `UseSyncTest`, `FinalSnapshot`.
- **[references/dst-sim.md](references/dst-sim.md)** — `homun/sim` deterministic `Network`, TCP/HTTP `Transport`, `Disk` (`DiskActions`, `CrashStates`), per-node `Clock` (`ClockActions`), async `stateful.History`, `AttachTrace`, `homun ui`.
- **[references/sched-inject.md](references/sched-inject.md)** — `homun/sched` controlled concurrency (`sched.Run`, `Config`, `FailureID`s), `homun test -inject=os,time,net,rand,sched`, `sim.WithNode`/`NodeEnv`/`WrapHTTPHandler`/`NewHTTPClient`, `MountDisk`/`Bind*`, closed-world rules.
- **[references/cli-codegen-debug.md](references/cli-codegen-debug.md)** — `homun gen` (`homun/spec`: `Struct`/`PtrStruct`, named variants, concrete generics, mutual recursion, `spec.Bundle`, `Elem`/`NullElem`, `ComplexRange`), `CheckDiff`, `Fuzz`, `SyncTest`, `homun ui`/`replay`/`corpus`, `HOMUN_*` env vars.
- **[references/migration-triage.md](references/migration-triage.md)** — Failure symptom → root cause → fix playbook and `pgregory.net/rapid` / `testing/quick` migration map.

## 4. Mandatory Verification Loop

```bash
go test -count=1 -race ./...                                     # 1. Race-clean, uncached test run
HOMUN_STATS=1 go test -v -count=1 -run '^TestTarget$' ./...      # 2. Check non-vacuous Cover & action:<name>
go generate ./... && homun gen -check                            # 3. Zero drift if using homun gen
HOMUN_REPLAY='v1:...' go test -count=1 -run '^TestTarget$' ./... # 4. Strict single-token reproduction
HOMUN_TRACE_JSON=1 go test -run '^TestTarget$' ./...             # 5. Export JSON trace -> homun ui <file.json>
```
