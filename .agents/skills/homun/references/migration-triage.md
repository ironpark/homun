# homun Failure Triage, Tool Selection & Migration Guide

## 1. Which Concurrency / Simulation Tool Should I Pick?

| Scenario | Recommended Tool | Why |
| --- | --- | --- |
| Thread-safe API / cache / DB under OS goroutine races | `stateful.RunParallel` (+ `UseSyncTest: true` if timers) | Backtracking linearizer DFS with `BestPrefix`/`Blocked` |
| Distributed nodes, partitions, delays, packet drops, crash/restart | `homun.SyncTest` + `sim.Network` / `sim.Transport` / `sim.Disk` / `sim.Clock` + `stateful.History` | Deterministic single-driver DST with strict replay & bundle UI |
| Bug inside goroutine/channel/mutex/select interleaving | `sched.Run` (+ `homun test -inject=sched` for unmodified stdlib) | PCT priority scheduling, deadlock cycle & Goodlock warnings |
| Unmodified production code using `os`/`time`/`net`/`rand` | `homun test -inject=os,time,net,rand` + `sim.WithNode` | Zero-leak overlay routing to per-node `sim.NodeEnv` |

## 2. Failure Triage Playbook (Symptom → Cause → Fix)

| Symptom / Error | Likely Root Cause | Fix |
| --- | --- | --- |
| `status=flaky` or strict `Replay` passes | Unseeded randomness / Go `map` iteration order in SUT or generator; shared state across iterations; wall-clock `time.Now()` outside `SyncTest`; missing `net.Settle()` or concurrent same-link `Send` in `sim` | Sort map keys before branching; isolate per-iteration state; wrap virtual-time code in `homun.SyncTest`; settle at `NewSUT`/client `Invoke` boundaries and keep 1 event loop per `sim` node |
| `gave up after N discarded inputs` | Heavy `.Filter` / `t.Assume` rejection (>90% discarded), or `Pre`-starved stateful rules | Construct valid values directly via `FlatMap` or `homun.Custom`; run `HOMUN_STATS=1` to check `stateful:all_pre_skipped` and `action:<name>` counts |
| `DATA RACE` only under `HOMUN_WORKERS` / `WithWorkers(n)` | Property closure mutates test-local variables across concurrent workers | Synchronize shared test state (or remove it), or pin `homun.WithWorkers(1)` on that test |
| `property exited via runtime.Goexit` | Called outer `*testing.T.Fatal` / `SkipNow` instead of shadowed `t *homun.T` | Shadow parameter as `func(t *homun.T)` and call `t.Fatalf` / `t.Assume` on `*homun.T` |
| `synctest` hang / `go test -timeout` or `deadlock: all goroutines in bubble are blocked` | Holding `sync.Mutex` across `time.Sleep`/channel wait, `time.After(0)` spin loop, or leaked goroutine in `CloseSUT`/`OnCrash` | Replace lock-across-sleep with a 1-buffered channel semaphore; remove `time.After(0)` loops; stop & join all goroutines before `CloseSUT`/`OnCrash` returns |
| `schema_mismatch` on `Replay` or `HOMUN_CORPUS_STRICT=1` | Generator draw order/bounds changed after the `.replay` token was recorded | Re-capture failing token if regression still reproduces, then clean stale entries via `homun corpus prune -stale -dry-run` (and `-stale` without `-dry-run`) |
| High `Unknown` ratio in `stateful.RunParallel` | Linearizer DFS hitting `MaxLinearizeNodes` or `LinearizeTimeout` | Provide `EqualModel` + `HashModel` (10×+ memoization speedup), keep `MaxParallelSteps <= 5`, and ensure `FinalSnapshot` clones `finalM` before crash mutation |
| `With<Method>Args cannot be combined with spec.Bundle` | Method is bound by `spec.Bundle` (`Bind`/`BindMixed`) and also customized with `With<Method>Args` | Use `With<Method>UnboundArgs` for unbound/fallback params, or `BindMixed` + `With<Method>MixedProb` for live+synthetic `GenOr` |
| `homun gen`: `contains no-copy lock type` / `unexported field` / `orphaned` / platform suffix error | Target struct embeds `sync.Mutex` (`copylocks`), external struct has inaccessible fields, last spec was deleted leaving `gen_homun_test.go`, or spec lives in `*_darwin_test.go` | Do not generate value `Gen[T]` for lock-bearing structs; pass `spec.SkipUnexported()` for external plain-data structs; delete orphaned `gen_homun_test.go`; move specs out of OS/arch-suffixed files |
| `sched:untracked` / `sched:shared_lock` / `sched:stuck` | Untracked goroutine inside `sched.Run`, parallel `WithWorkers` sharing a package-level lock, or uninstrumented lock-across-callback stalling `synctest.Wait` | Spawn via `sched.Go` / `wg.Go` / `sched.Tracked(fn)` or add `-inject-deps`; pin `homun.WithWorkers(1)` for package-level locks; remove raw lock-across-callback |
| `sched:deadlock` / `sched:leak` / `sched:max_steps` | Wait-for lock/channel/`WaitGroup` cycle, background goroutine outliving root `fn`, or polling spin loop without yield | Inspect symbolized worker dump; cancel & join workers before return; call `runtime.Gosched()` (`sched.Yield()`) in spin loops |
| `homun test -inject` closed-world error (`http.Dir`/`ServeFile`/`ListenAndServe*`/`ServeTLS`, `os.Chown`, etc.) or `sim.ErrMountEscape` / `ErrUnmountedPath` / `ErrCrossDevice` | Unsupported stdlib bypass (`net/http.{Dir,ServeFile,ServeTLS,ListenAndServe*}`, `(*http.Server).{ListenAndServe*,ServeTLS}`, `os.Chown`, `filepath.Glob`, `io/ioutil`), `*os.File`/`*os.Root`/`*sync.*` escaping across uninstrumented boundary, `..` escaping mount, or cross-mount `Rename` | Replace `http.Dir`/`ServeFile` with `os.DirFS` + `http.ServeFileFS` and `ListenAndServe*`/`ServeTLS` with `net.Listen` + `srv.Serve(ln)`; include callers via `-inject-pkg` / `-inject-deps`; keep paths within mounted roots; avoid cross-mount renames or handle `*os.LinkError` |
| Vacuous `Cover`/`Sometimes` warning or `WithStrictCoverage()` failure | Dynamic-label `t.Cover("k:"+v, ...)` or branch-local `t.Cover`/`t.Sometimes` only observed with `cond=true` (0 false observations) | Call `t.CoverOneOf(prefix, minPct, got, all...)` or `t.CoverBool(name, minT, minF, cond)` unconditionally at the top level; pair `t.Sometimes` with `t.Cover` or `WithExpectReached` |
| `Exhaust` fails with `truncated` or `all_discarded` | Domain exceeds default 1024-case cap (`WithChecks(n)`) or `WithMaxDraws(n)`, rejection generator (e.g. `DistinctPair`), or `t.Assume`/`.Filter` discarded every finite path | Raise cap with `homun.WithChecks(n)` / `WithMaxDraws(n)` or switch to `homun.Check`; replace rejection gens with `DistinctIndexPair`/`Sample`/`Excluding`; loosen preconditions so at least one case passes |
| `SeqRule`/`StaticSeqRule` panic in `stateful.RunParallel` | `SeqRule` and `StaticSeqRule` combine `call` and `step` into one sequential callback and cannot be linearized concurrently | Switch to `Rule`/`StaticRule`/`RuleErr`/`StaticRuleErr`/`NoArgRule`/`VoidRule` (separate `call` and pure `step`) for `RunParallel` |
| `-cover` / `-coverpkg` rejected with `-inject` | Go's cover tool compiles original un-overlaid paths and silently bypasses `-overlay` | Run coverage without `-inject`, or drop `-cover` when running `-inject` (in `homun explore`, coverage mode still uses label/schema novelty) |
| `wait already in progress` creating `sim.NewClock`/`New` inside `sched.Run` | Older `homun` version calling `synctest.Wait()` inside `verifyInBubble`, or user code calling `synctest.Wait()` directly inside `sched.Run` | Upgrade `homun` (uses `BubbleID` check) and let `sched.Run` own `synctest.Wait()` |
| Node clock `Sleep(100ms)` elapsed `50ms` in bubble (at `rate = 2.0`) | `NodeClock.Sleep(d)` sleeps **node** time (`d / rate` true bubble time) | Compare `nc.Now()` deltas against `d`, or compare true bubble elapsed time against `d / rate` |
| Unread `sim.Ticker` triggers `deadlock: all goroutines in bubble are blocked` | `sim.Ticker.C()` is unbuffered to preserve `synctest` deadlock detection (auto-closed on bubble exit in `homun.SyncTest`, NOT in raw `testing/synctest.Test` or mid-test) | Use `homun.SyncTest` (registers automatic `sim.Clock` exit teardown), or call `defer clk.Close()` / `tk.Stop()` explicitly in raw `testing/synctest.Test` |
| `sched.Cond` panics on deferred raw `sync.Mutex.Unlock` after abort | Aborted `Wait` returns without re-locking `L` | Use `sched.Mutex`/`sched.RWMutex` (or `-inject=sched`) instead of raw stdlib `sync.Mutex` |

## 3. Migrating from `pgregory.net/rapid` & `testing/quick`

| `pgregory.net/rapid` / `testing/quick` | `homun` Equivalent | Notes |
| --- | --- | --- |
| `rapid.Check(t, func(t *rapid.T) { ... })` | `homun.Check(t, func(t *homun.T) { ... })` | Shadow `t *homun.T`; local failure cache + strict `v1:` replay |
| `rapid.IntRange(a, b).Draw(t, "x")` | `t.Draw("x", gen.IntRange(a, b))` | Go 1.27 generic method on `*homun.T` |
| `rapid.Map(g, fn)` / `rapid.Filter(g, pred)` | `g.Map(fn)` / `g.Filter(pred)` / `g.FlatMap(fn)` | Transformations are methods on `homun.Gen[T]`; constructors live in `homun/gen` |
| `rapid.Custom(func(t *rapid.T) T { ... })` | `homun.Custom(func(s *homun.Source) T { ... })` | Use `s.Draw(...)`; never put test assertions inside `Custom` |
| `rapid.Make[MyStruct]()` | `//go:generate homun gen` + `func _(x *MyStruct) { spec.Struct(x) }` in `*_test.go` | Zero-reflection static codegen via `homun/spec` (generics, self & mutual recursion, zero production edits) |
| `rapid.StateMachine` + `t.Repeat(actions)` | `stateful.StaticRule` / `Rule` / `BundleRule` + `stateful.Run` / `RunParallel` | Same rules drive sequential checks AND concurrent linearizability |
| `rapid.SyncTest(t, fn)` | `homun.SyncTest(t, fn)` (or `ParallelConfig.UseSyncTest: true`) | Plus `homun/sim` for multi-node deterministic network/fault simulation |
| `rapid.MakeFuzz(prop)` | `homun.Fuzz(f, prop, homun.WithPropID("id"))` | Shares `testdata/homun/*.replay` corpus with `homun.Check` via matching `WithPropID` |
| `quick.Check(fn, nil)` | `homun.Check(t, func(t *homun.T) { ... })` | Choice-Tape shrinking, `t.Cover`, `t.Target`, and `homun.CheckDiff` oracle comparisons |
