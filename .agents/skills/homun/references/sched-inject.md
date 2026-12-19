# homun Controlled Concurrency (`sched`), Multi-Node `sim.WithNode` & Zero-Leak Overlay Injection (`homun test -inject`)

Run unmodified Go stdlib `os`/`time`/`net`/`math/rand`/`math/rand/v2`/`sync`/`runtime`/channel/`go` packages against per-node `sim.NodeEnv` (`Disk`, `NodeClock`, `NodeTransport`, `Rand`) and deterministic PCT concurrency scheduling (`github.com/ironpark/homun/sched`) with strict `v1:` replay.

## 1. CLI Usage (`homun test -inject`)

```bash
homun test -inject=os,time,net,rand -v -race ./...        # multi-node DST without sched.Run
homun test -inject=os,time,sched -v -race ./...           # controlled concurrency + disk/clock
homun test -inject=sched -inject-granularity=atomic ./... # include sync/atomic preemption points
homun test -inject=all -v -race ./...                     # enables os, time, sched, net, rand
homun test -inject=sched -inject-pkg=./internal/cache -inject-deps -v ./...
homun test -inject=all -dry-run ./...                     # inspect overlay without running go test
homun test -inject=os -keep-overlay -v ./...              # retain generated overlay dir for debugging
```

- **Flags**: `-inject=os,time,sched,net,rand|all` (required), `-inject-pkg=<patterns>`, `-inject-deps`, `-inject-granularity=sync|atomic` (default `sync`; `atomic` requires `-inject=sched` and injects type-preserving `sched.Wrap*` callee wrappers around `sync/atomic` ops with spin-wait demotion via `sched.AtomicPoint()`), `-keep-overlay`, `-dry-run`, followed by optional `--` and normal `go test` flags.
- Automatically mirrors build-affecting flags (`-race`, `-msan`, `-asan`, `-tags`, `-mod`, `-modfile`) into `go/packages` and re-typechecks all overlaid packages before invoking `go test`. Rejects user `-overlay`, `-C`, and `-cover`/`-coverpkg`/`-coverprofile`/`-covermode` (in CLI args or `GOFLAGS`, because Go's cover tool bypasses `-overlay`).
- **Automatic `NodeEnv` inheritance without `-inject=sched`**: When any of `os`/`time`/`net`/`rand` is enabled without `sched`, the overlay automatically rewrites `go ...` → `sim.Go(...)`, `wg.Go(fn)` → `wg.Go(sim.BindFunc(fn))`, `context.AfterFunc(ctx, fn)` → `sim.AfterFunc(ctx, fn)`, and `time.AfterFunc(d, fn)` callbacks (when `-inject=time` is off) via `sim.BindFunc(fn)` so spawned goroutines inherit `sim.CurrentNode()`. Wrap third-party spawners/iterators explicitly with `sim.BindFunc(fn)`.
- **In-package vs external tests under `-inject=sched`**: in-package `*_test.go` files of instrumented packages are rewritten for `sched` so shared `sync` types and spawned goroutines stay tracked; external `package foo_test` files stay uninstrumented (use `sched.Go` / `sched.Tracked` when spawning directly from external tests).

## 2. Minimal Copy-Paste Patterns

```go
// Multi-node unmodified os + time + net + rand DST inside homun.SyncTest (parallel-safe with WithWorkers!)
envA := &sim.NodeEnv{
	ID:        "n0",
	Disk:      diskA,
	Clock:     clk.Node("n0"),
	Transport: tr.Node("n0"),
	Rand:      sim.NewRand(seedA), // seed 0 is valid & deterministic
}
sim.WithNode(envA, func() {
	// Unmodified stdlib os.*, time.*, net.Listen/Dial, math/rand/v2.* automatically route to envA!
	// For net/http servers/clients (whose stdlib goroutines don't run through overlay):
	//   srv := &http.Server{Handler: sim.WrapHTTPHandler(envA, mux)}
	//   client := sim.NewHTTPClient(envA)
})
```

```go
func TestConcurrentCache(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{})
		defer sim.MountDisk("/data", disk)()
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			// Call unmodified production code using os.*, sync.Mutex, go, <-ch ...
			// For external spawners (e.g. errgroup), wrap with sched.Tracked(fn).
		})
	}, homun.WithWorkers(1)) // REQUIRED whenever using global MountDisk/BindDisk/BindClock/BindRand/BindTransport
}
```

## 3. `sched.Config`, Primitives & Binding Rules

- **`sched.Config` defaults**: `PCTDepth: 2` (`<0` disables drops, clamped to `8`), `MaxSteps: 10_000`, `MaxVirtualTime: time.Hour`, `WatchdogTimeout: 10 * time.Second` (progress-based real-time stall guard; `<0` disables), `MaxTraceEvents: 256`, `DetectLockOrder: false` (opt-in Goodlock potential AB-BA lock-order detector across `Mutex`/`RWMutex`), `FailOnLockOrder: false` (fails clean runs with `sched:lock_order:<sites>`).
- **Direct primitives & trace export**: `sched.Go`, `sched.Tracked`, `sched.AfterFunc`, `sched.Point`, `sched.Yield` (demotes priority to avoid spin starvation), `sched.AtomicPoint`, `sched.Recv`/`Recv2`/`Send`, `sched.Sleep`, `sched.Mutex`, `sched.RWMutex` (writer-pending fairness), `sched.WaitGroup`, `sched.Once`/`OnceFunc`/`OnceValue`/`OnceValues`. `sched.Run` automatically attaches a `"sched"` `homun.trace.v1` JSON section (flat `kind: "sched"` or inside `kind: "bundle"`) viewable in `homun ui` Tab 5 (`Ctrl+5` Concurrency).
- **Node & fallback bindings** (resolution precedence: `MountDisk` [disk only] → `sim.CurrentNode().*` → `sim.Bound*()` → host stdlib):
  - `sim.WithNode(env, fn)` / `sim.Go(fn)` / `sim.BindFunc(fn)` / `sim.AfterFunc(ctx, fn)`: goroutine-scoped & parallel-safe (`WithWorkers(n > 1)` safe); supports `Disk`, `Clock`, `Transport` (`tr.Node(id)`), and `Rand` (`sim.NewRand(seed)`). Use `sim.WrapHTTPHandler(env, h)` and `sim.NewHTTPTransport(env)` / `sim.NewHTTPClient(env)` for stdlib `net/http` goroutines.
  - `defer sim.MountDisk(absDir, d)()`: disjoint clean absolute prefixes, longest-prefix match, `..` escape returns `sim.ErrMountEscape`, cross-mount rename returns `*os.LinkError` wrapping `sim.ErrCrossDevice`, optional `sim.SetStrictDiskMount(true)` (`sim.ErrUnmountedPath`).
  - Process-global single-node fallbacks (panics on double bind; require `homun.WithWorkers(1)`): `sim.BindDisk(d)`, `sim.BindClock(clk.Node("n0"))`, `sim.BindRand(sim.NewRand(seed))`, `sim.BindTransport(tr.Node("n0"))`.
- **Closed-world guard & caveats**:
  - Silent bypasses (`os.DirFS`, `os.OpenRoot`, `os.SameFile`, `filepath.Walk`/`WalkDir`/`Glob`, `time.NewTicker`, `time.AfterFunc`, `net.LookupHost`/`DialTCP`/`ListenUDP`/`Interfaces`, `crypto/tls.Dial`/`Listen`, `net/http.{Get,Head,Post,PostForm,ListenAndServe*}`, `net/smtp.{Dial,SendMail}`, `net/rpc.{Dial,DialHTTP*}`, dot imports) and cross-package `*os.File` / `*time.Timer` / `*net.Dialer` / `*net.ListenConfig` / `*sync.*` escapes fail upfront during overlay re-typecheck. (`net.Conn`/`net.Listener`/`net.Addr` and `*rand.Rand` are passthroughs with zero boundary friction.)
  - Multi-ready `select` (`>= 2` communication clauses) is deterministically lowered via fair, shrink-monotone `sched.SelectStart(n)` rotation inside `sched.Run` (with zero extra `Point()` steps and pure native `select` outside `sched.Run`); run standard `go test -race ./...` alongside `homun test -inject=sched` because token serialization can mask raw memory races. Goodlock gate filtering recognizes only exclusive write holds (`Mutex.Lock` / `RWMutex.Lock`, never shared `RLock`).

## 4. `sched` FailureID Quick Reference

| `FailureID` | Root Cause | Fix |
| --- | --- | --- |
| `sched:deadlock` | All tracked workers blocked (wait-for cycle, channel, `WaitGroup`, forgotten `Unlock`) with no timer | Inspect symbolized worker dump or `homun ui` `Ctrl+5`; fix lock order, missing `Unlock`, or channel close |
| `sched:lock_order` | Opt-in Goodlock (`FailOnLockOrder: true`) detected unguarded cross-worker lock-order inversion (A→B vs B→A) | Enforce consistent lock acquisition order or guard with a shared outer lock |
| `sched:leak` | Background goroutines remained blocked or timed out after root `fn` returned and `ctx` canceled | Respect `ctx.Done()` and join all background goroutines before returning |
| `sched:untracked` | Goroutine inside bubble hit a `sched` hook without a tracked spawn | Spawn via `sched.Go` / `wg.Go` / `sched.AfterFunc` / `sched.Tracked(fn)` or add `-inject-deps` |
| `sched:shared_lock` | Parallel `WithWorkers(n > 1)` bubbles contended on a package-level lock/`Once` | Pin `homun.WithWorkers(1)` or move lock state inside the iteration |
| `sched:unlock_of_unlocked` | `Unlock`/`RUnlock` on unlocked lock or non-holder | Fix double unlock or mismatched lock ownership |
| `sched:max_steps` / `sched:max_virtual_time` | Spin loop / livelock or unbounded virtual-time loop | Call `runtime.Gosched()` (`sched.Yield()`) or block cleanly; bound ticker/sleep loops |
| `sched:stuck` | Progress watchdog fired on uninstrumented blocking (e.g., raw `sync.Mutex` held across callback) | Pass `-inject-deps` to instrument intermediate package or avoid lock-across-callback |
