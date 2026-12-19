# homun — Controlled Concurrency (`sched`) & Overlay Injection (`homun test -inject`)

`github.com/ironpark/homun/sched` is a 100%-stdlib deterministic concurrency scheduler layered on Go 1.27 `testing/synctest` and `homun`'s Choice-Tape engine. Paired with `homun test -inject=os,time,sched`, it explores deterministic goroutine interleavings, virtual filesystems, and virtual clocks on unmodified production Go packages with strict `v1:` replay.

---

## 1. Quick Start

### Direct Mode (`sched` Primitives)

```go
func TestCounterRace(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var mu sched.Mutex
			count := 0
			var wg sched.WaitGroup
			for range 2 {
				wg.Go(func() {
					mu.Lock()
					v := count
					mu.Unlock()
					sched.Point() // explicit scheduling yield point
					mu.Lock()
					count = v + 1
					mu.Unlock()
				})
			}
			wg.Wait()
			if count != 2 {
				t.Fatalf("lost update: count=%d, want 2", count)
			}
		})
	})
}
```

### Zero-Leak Overlay Mode (`homun test -inject=sched`)

Keep production code 100% standard library (`sync.Mutex`, `sync.WaitGroup`, `go`, `<-ch`, `ch <- v`, `runtime.Gosched()`), wrap the test body in `sched.Run`, and invoke:

```bash
homun test -inject=sched -v ./...
homun test -inject=os,time,sched -inject-deps -v -race ./...
```

---

## 2. `sched.Config` & `sched.Report`

| Field | Default | Description |
| --- | --- | --- |
| `PCTDepth` | `2` | Maximum deletable PCT priority-change points drawn upfront via `sched.GenSchedule` (`< 0` disables priority drops; clamped to `8`). All-zero tape yields equal priorities with zero preemptions (canonical spawn-path order). |
| `MaxSteps` | `10_000` | Maximum scheduling dispatches per run. Exceeding fails with `sched:max_steps` (possible livelock). |
| `MaxVirtualTime` | `1h` | Virtual-time cap across timer wakes inside the bubble. Exceeding fails with `sched:max_virtual_time`. |
| `WatchdogTimeout` | `10s` | Real-time progress-based stall watchdog outside the bubble (`< 0` disables). Tracks wall time since the last coordinator step increment to diagnose uninstrumented blocking (`sched:stuck`) without penalizing healthy long runs. |
| `MaxTraceEvents` | `256` | Ring-buffer cap for symbolized `Report.Trace` events (`Step`, `Worker`, `PrevWorker`, `Kind`, `Preempted`, `LockID`, `Location`, `Detail`). |
| `DetectLockOrder` | `false` | Opt-in Goodlock potential AB-BA lock-order detector across `Mutex`/`RWMutex` (tracks read/write modes and `TryLock` outer holds; suppresses read-read and shared-gate-lock pairs; populates `Report.LockOrderWarnings`). |
| `FailOnLockOrder` | `false` | Implies `DetectLockOrder`; fails otherwise-clean runs with deterministic `FailureID("sched:lock_order:<sites>")` (yields behind `sched:deadlock`/panics). |

`sched.Run` returns a `sched.Report` containing `Steps`, `Preemptions`, `Goroutines`, `Deadlock`, `DeadlockCycle`, `PCTDepth`, `Workers`, `Schedule`, `Trace`, `OmittedEvents`, and `LockOrderWarnings`, and automatically attaches a `"sched"` `homun.trace.v1` JSON section viewable in `homun ui` Tab 5 (**Concurrency**, `Ctrl+5`).

---

## 3. Modeled Primitives & Tracking Rules

| Primitive | Behavior |
| --- | --- |
| `sched.Go(fn)` / `(*sched.WaitGroup).Go(fn)` | Spawns a tracked worker with deterministic spawn-path identity (`parentPath.childIdx`, never raw runtime GID). |
| `sched.Tracked(fn)` | Wraps a callback passed to external spawners (e.g., `errgroup.Group.Go(sched.Tracked(fn))`) so the spawned goroutine registers cleanly. |
| `sched.AfterFunc(ctx, fn)` | Tracks `context.AfterFunc` callbacks inside the controlled bubble. |
| `sched.Point()` / `sched.Yield()` | Preemption point (`Yield` also demotes the caller's priority so polling loops do not starve lower-priority workers). |
| `sched.Recv(ch)` / `sched.Recv2(ch)` / `sched.Send(ch, v)` | Expression-level channel wrappers preserving exact Go evaluation order and arrival registration. |
| `sched.Sleep(d)` | Controlled bubble sleep advancing virtual time deterministically. |
| `sched.Mutex` / `sched.RWMutex` | Per-run lock models with writer-pending `RWMutex` fairness (catches recursive `RLock` deadlocks) and cross-bubble contention checks. Outside a `sched.Run` bubble, transparently delegates to `sync.Mutex`/`sync.RWMutex`. |
| `sched.Cond` / `sched.NewCond(l)` | Modeled condition variable (`Wait`, `Signal`, `Broadcast`, dynamic forwarding `Locker`, `blocked_cond` trace state & `C1` lock IDs). `Wait` tolerates abort without re-locking; avoid deferring a raw stdlib `sync.Mutex.Unlock` across an abortable `Wait` (use `sched.Mutex` / `sched.RWMutex`). |
| `sched.Map` | Owned mutex + insertion-sequence-ordered map matching all 10 Go 1.27 `sync.Map` methods, providing deterministic insertion-order `Range` snapshots without holding locks across callbacks (`AtomicPoint()` spin-wait demotion on `Load`/`LoadOrStore`/`LoadAndDelete`/`Delete`/`Swap`/`CompareAndSwap`/`CompareAndDelete`; `Point()` on `Store`/`Clear`/`Range`). |
| `sched.Pool` | Per-run LIFO pool inside `sched.Run` (clearing popped slots, ignoring `nil`, calling `New` unlocked); transparently delegates to `sync.Pool` outside `sched.Run`. |
| `sched.WaitGroup` | Modeled wait queue (safe even for package-level `var wg sync.WaitGroup`). |
| `sched.Once` / `OnceFunc` / `OnceValue` / `OnceValues` | Modeled single-execution gate with panic/abort propagation. |

### Overlay Instrumentation Scope (`homun test -inject=sched`)

- **In-package `*_test.go` vs external `package foo_test`**: Under `-inject=sched`, in-package `*_test.go` files of instrumented packages are also rewritten so tests sharing `sync` types or spawning goroutines inside `sched.Run` remain tracked. External `package foo_test` files stay uninstrumented (use `sched.Go` / `sched.Tracked` when spawning directly from external tests).
- **`go` statement hoisting**: Parent evaluation order (receivers, call arguments, generic instantiations, shift operands) is preserved via `:=`-hoisted blocks while maintaining original line numbers.
- **Deterministic multi-ready `select`**: Under `-inject=sched`, `select` statements with 2+ communication clauses are lowered into zero-reflection, line-preserving non-blocking polling in fair, shrink-monotone `sched.SelectStart(n)` rotation order (with zero new `Point()` steps and exact Go evaluation-order/LHS/termination semantics). `for range ch` receives remain raw with a `sched.Point()` hook at loop-body entry.
- **Opt-in atomic granularity (`-inject-granularity=atomic`)**: Wraps `sync/atomic` function and method callees with type-preserving `sched.Wrap*` adapters calling `sched.AtomicPoint()` (auto-demoting priority after 16 consecutive atomic-only spins to avoid `for !flag.Load() {}` livelocks), without changing `sync/atomic` type identities.
- **Native `-race` remains complementary**: Because cooperative token serialization can mask low-level unsynchronized memory races, run regular `go test -race ./...` alongside `homun test -inject=sched`.

---

## 4. Failure Diagnostics (`FailureID`)

Every failure class assigns a distinct `t.FailureID(...)` so Choice-Tape shrinking never swaps one bug class for another:

| `FailureID` | Cause | Typical Fix |
| --- | --- | --- |
| `sched:deadlock` | All tracked workers are durably blocked (lock wait-for cycle, channel deadlock, `WaitGroup`, forgotten `Unlock`) with no pending timer | Inspect symbolized worker dump or `homun ui` `Ctrl+5` Concurrency tab; fix missing `Unlock`, channel close, or lock-order cycle |
| `sched:lock_order` | Opt-in Goodlock (`FailOnLockOrder: true`) found an unguarded cross-worker lock-order inversion (A→B vs B→A; only exclusive write holds act as gates) | Enforce a consistent lock hierarchy or protect both acquisitions with a shared outer exclusive gate lock |
| `sched:leak` | Root `fn` returned and `ctx` was canceled, but tracked background workers remained blocked or exceeded teardown budgets | Cancel and join all background goroutines before `fn` returns (or respect `ctx.Done()`) |
| `sched:untracked` | A goroutine inside the bubble hit a `sched` hook without being spawned via a tracked entrypoint | Spawn via `sched.Go`, `wg.Go`, `sched.AfterFunc`, `sched.Tracked(fn)`, or pass `-inject-deps` if spawned in a dependency |
| `sched:shared_lock` | Two parallel `WithWorkers(n > 1)` bubbles contended on the same package-level lock or `Once` | Pin `homun.WithWorkers(1)` on tests touching package-level locks/globals, or isolate state per iteration |
| `sched:unlock_of_unlocked` | `Unlock`/`RUnlock` called on an unlocked mutex or by a non-holder | Fix double-unlock or mismatched lock/unlock path |
| `sched:max_steps` | Exceeded `Config.MaxSteps` (spin loop / livelock) | Ensure polling loops call `runtime.Gosched()` (`sched.Yield()`) or block on a channel/condition, or raise `MaxSteps` |
| `sched:max_virtual_time` | Exceeded `Config.MaxVirtualTime` (unbounded ticker/sleep loop) | Bound virtual time or stop tickers/timers before exit |
| `sched:stuck` | Real-time `WatchdogTimeout` fired because an uninstrumented blocking op (e.g., raw stdlib `sync.Mutex` held across a callback into instrumented code) stalled `synctest.Wait()` | Pass `-inject-deps` to instrument the intermediate package, or remove lock-across-callback |

---

## 5. Multi-Node `sim.WithNode` & Binding `os`, `time`, `net`, `rand`

- **Goroutine-heritable multi-node context (`sim.NodeEnv` + `sim.WithNode`)**:
  - Bind per-node `Disk`, `Clock`, `Transport` (`tr.Node(id)`), and `Rand` (`sim.NewRand(seed)`) on a `&sim.NodeEnv{...}` and execute node code inside `sim.WithNode(env, fn)` (parallel-safe under `homun.WithWorkers`).
  - Under `homun test -inject=os,time,net,rand` (even **without** `-inject=sched`), the overlay automatically rewrites `go ...` → `sim.Go(...)`, `wg.Go(fn)` → `wg.Go(sim.BindFunc(fn))`, `context.AfterFunc` → `sim.AfterFunc`, and `time.AfterFunc` (when `-inject=time` is not active) via nil-safe `sim.TimeAfterFunc` so spawned goroutines inherit `sim.CurrentNode()`. For third-party spawners or coroutines (e.g., `errgroup`, `iter.Pull`), wrap callbacks explicitly with `sim.BindFunc(fn)`.
  - Because Go's stdlib `net/http` spawns uninstrumented connection/dial goroutines internally, wrap servers with `sim.WrapHTTPHandler(env, handler)` and construct clients with `sim.NewHTTPClient(env)` / `sim.NewHTTPTransport(env)`.
- **Resolution precedence**: `MountDisk` (disk only, longest-prefix match) → `sim.CurrentNode().*` → process-global `Bind*()` → host stdlib.
- **Multi-node / parallel disk mounts**: `defer sim.MountDisk(absDir, disk)()` routes paths under disjoint clean absolute prefixes to `disk` (`..` escape returns `sim.ErrMountEscape`; cross-mount rename returns `*os.LinkError` wrapping `sim.ErrCrossDevice`). Call `sim.SetStrictDiskMount(true)` to reject unmounted paths with `sim.ErrUnmountedPath`.
- **Single-node global fallbacks**: `sim.BindDisk(disk)`, `sim.BindClock(clk.Node("n0"))`, `sim.BindRand(sim.NewRand(seed))`, and `sim.BindTransport(tr.Node("n0"))` mutate process-wide bindings (panicking on nested bind) — always pin `homun.WithWorkers(1)` when using global `MountDisk`/`Bind*`.
- **Closed-world guard**: `inject/time` supports `Ticker` (`NewTicker`, `Tick`, unbuffered phase-aligned grid timestamps, canceling `Stop`/`Reset`, preserving `synctest` deadlock detection) and `AfterFunc` (always invokes `fn` unlocked, including immediate `d <= 0` and `Reset(<= 0)`; under `-inject=sched` without `-inject=time`, `time.AfterFunc` rewrites via nil-safe `sched.TimeAfterFunc`, and under `NodeEnv` without `-inject=sched`/`time`, via `sim.TimeAfterFunc`). `inject/os` supports `Truncate`, `SameFile`, `DirFS` (call-time resolution, `fs.ReadLinkFS`, `*inject/os.File`), `OpenRoot`/`OpenInRoot`/`Root` (inode- and `BootGen`-pinned, component-wise traversal, `fs.ReadLinkFS`; `Chown`/`Lchown`/`Chtimes`/`Link`/`Symlink`/`Readlink` return `errors.ErrUnsupported` on `sim.Disk` and delegate when host-backed), and `CopyFS` (destination-pinned, symlink `errors.ErrUnsupported` on `sim.Disk`). `inject/path/filepath` supports `Walk` and `WalkDir` (mount-root basename remapping). Remaining silent bypasses (`os.Chdir`/`Chown`/`Lchown`/`Chtimes`/`Link`/`Symlink`/`Readlink`/`Pipe`/`NewFile`, `filepath.Glob`/`EvalSymlinks`, `io/ioutil`, `net.LookupHost`/`DialTCP`/`ListenUDP`/`Interfaces`, `crypto/tls.Dial`/`Listen`, `net/http.{Get,Head,Post,PostForm,ListenAndServe*}`, `net/smtp.{Dial,SendMail}`, `net/rpc.{Dial,DialHTTP*}`, dot imports incl. `import . "time"` under `-inject=sched`/`NodeEnv`) and cross-package `*os.File` / `*os.Root` / `*time.Timer` / `*time.Ticker` / `*net.Dialer` / `*net.ListenConfig` / `*sync.*` escapes fail upfront during overlay re-typecheck. (`net.Conn`/`net.Listener`/`net.Addr` and `*rand.Rand` remain passthroughs.) Combining `-cover`/`-coverpkg`/`-coverprofile`/`-covermode` with `-inject` is rejected because Go's cover tool compiles original un-overlaid paths and bypasses `-overlay`.
