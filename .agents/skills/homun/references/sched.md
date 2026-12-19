# homun Controlled Concurrency (`github.com/ironpark/homun/sched`)

Run deterministic PCT goroutine interleavings inside Go 1.27 `testing/synctest` bubbles with strict `v1:` replay, deadlock cycle reporting, optional Goodlock lock-order detection, and `homun ui` Tab 5 (`Ctrl+5`) trace visualization.

## 1. Quick Start

```go
func TestConcurrentCache(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var mu sched.Mutex
			var wg sched.WaitGroup
			// Or keep stdlib sync/go/channels/select and run via `homun test -inject=sched`.
			// For external spawners (e.g. errgroup), wrap callbacks with sched.Tracked(fn).
			_ = mu
			_ = wg
		})
	}, homun.WithWorkers(1)) // Pin when touching package-level locks or global Bind*/MountDisk
}
```

## 2. `sched.Config` Defaults & Direct Primitives

- **Config**: `PCTDepth: 2` (`<0` disables drops, clamped to `8`), `MaxSteps: 10_000`, `MaxVirtualTime: time.Hour`, `WatchdogTimeout: 10 * time.Second` (progress-based real-time stall guard; `<0` disables), `MaxTraceEvents: 256`, `DetectLockOrder: false` (Goodlock AB-BA detector across `Mutex`/`RWMutex`), `FailOnLockOrder: false` (fails clean runs with `sched:lock_order:<sites>`).
- **Primitives**: `sched.Go`, `sched.Tracked`, `sched.AfterFunc`, `sched.Point`, `sched.Yield` (demotes priority to avoid spin starvation), `sched.AtomicPoint`, `sched.Recv`/`Recv2`/`Send`, `sched.Sleep`, `sched.Mutex`, `sched.RWMutex` (writer-pending fairness), `sched.Cond`/`NewCond` (abort-safe wait, `"blocked_cond"` trace state, `C1` lock IDs, dynamic forwarding `Locker`, enforces cross-bubble `FailureSharedLock` across `WithWorkers(n > 1)` and fails fast with `FailureUntracked` + panic if used concurrently outside `sched.Run` while owned by an active bubble; safe with `sched.Mutex`/`RWMutex`/`RLocker()` — avoid deferring raw stdlib `sync.Mutex.Unlock` across an abortable `Wait`), `sched.Map` (all 10 Go 1.27 methods, deterministic insertion-order `Range` snapshots without holding locks across callbacks, `AtomicPoint()` spin-wait demotion on `Load`/`LoadOrStore`/`LoadAndDelete`/`Delete`/`Swap`/`CompareAndSwap`/`CompareAndDelete`, `Point()` on `Store`/`Clear`/`Range`), `sched.Pool` (per-run LIFO clearing popped slots and ignoring `nil` inside `sched.Run`, `sync.Pool` outside), `sched.WaitGroup`, `sched.Once`/`OnceFunc`/`OnceValue`/`OnceValues`.
- **Report & trace export**: `sched.Run` returns `sched.Report` (`Steps`, `Preemptions`, `Goroutines`, `Deadlock`, `DeadlockCycle`, `PCTDepth`, `Workers`, `Schedule`, `Trace`, `OmittedEvents`, `LockOrderWarnings`) and automatically attaches a `"sched"` `homun.trace.v1` JSON section (flat `kind: "sched"` or inside `kind: "bundle"`) viewable in `homun ui` Tab 5 (`Ctrl+5` Concurrency).
- **Select & `-race`**: Multi-ready `select` (`>= 2` communication clauses) uses fair, shrink-monotone `sched.SelectStart(n)` rotation under `-inject=sched` (zero extra `Point()` steps; pure native `select` outside `sched.Run`). Run native `go test -race ./...` alongside `sched.Run` because cooperative token serialization can mask low-level races.

## 3. `sched` FailureID Reference

| `FailureID` | Root Cause | Fix |
| --- | --- | --- |
| `sched:deadlock` | All tracked workers blocked (wait-for cycle, channel, `WaitGroup`, forgotten `Unlock`) with no timer | Inspect symbolized worker dump or `homun ui` `Ctrl+5`; fix lock order, missing `Unlock`, or channel close |
| `sched:lock_order` | Opt-in Goodlock (`FailOnLockOrder: true`) detected unguarded cross-worker lock-order inversion (A→B vs B→A; only exclusive write holds act as gates) | Enforce consistent lock acquisition order or guard with a shared outer exclusive lock |
| `sched:leak` | Background goroutines remained blocked or timed out after root `fn` returned and `ctx` canceled | Respect `ctx.Done()` and join all background goroutines before returning |
| `sched:untracked` | Goroutine inside bubble hit a `sched` hook without a tracked spawn | Spawn via `sched.Go` / `wg.Go` / `sched.AfterFunc` / `sched.Tracked(fn)` or add `-inject-deps` |
| `sched:shared_lock` | Parallel `WithWorkers(n > 1)` bubbles contended on a package-level lock/`Once`/`Cond` | Pin `homun.WithWorkers(1)` or move lock/`Cond` state inside the iteration |
| `sched:unlock_of_unlocked` | `Unlock`/`RUnlock` on unlocked lock or non-holder | Fix double unlock or mismatched lock ownership |
| `sched:max_steps` / `sched:max_virtual_time` | Spin loop / livelock or unbounded virtual-time loop | Call `runtime.Gosched()` (`sched.Yield()`) or block cleanly; bound ticker/sleep loops |
| `sched:stuck` | Progress watchdog fired on uninstrumented blocking (e.g., raw `sync.Mutex` held across callback) | Pass `-inject-deps` to instrument intermediate package or avoid lock-across-callback |

> To inject unmodified stdlib `os`/`time`/`net`/`rand`/`sync`/`go`/`select` code without importing `sched` in production, see [inject-overlay.md](inject-overlay.md).
