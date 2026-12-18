# homun Controlled Concurrency (`sched`) & Zero-Leak Overlay Injection (`homun test -inject`)

Run unmodified Go stdlib `os`/`time`/`sync`/`runtime`/channel/`go` packages against `sim.Disk`, `sim.NodeClock`, and deterministic PCT concurrency scheduling (`github.com/ironpark/homun/sched`) with strict `v1:` replay.

## 1. CLI Usage (`homun test -inject`)

```bash
homun test -inject=os,time,sched -v -race ./...
homun test -inject=sched -inject-pkg=./internal/cache -inject-deps -v ./...
homun test -inject=all -dry-run ./...          # inspect overlay mapping without running go test
homun test -inject=os -keep-overlay -v ./...   # retain generated overlay dir for debugging
```

- **Flags**: `-inject=os,time,sched|all` (required), `-inject-pkg=<patterns>`, `-inject-deps`, `-keep-overlay`, `-dry-run`, followed by optional `--` and normal `go test` flags.
- Automatically mirrors build-affecting flags (`-race`, `-msan`, `-asan`, `-tags`, `-mod`, `-modfile`) into `go/packages` and re-typechecks all overlaid packages before invoking `go test`. Rejects user `-overlay` and `-C`.
- **In-package vs external tests under `-inject=sched`**: in-package `*_test.go` files of instrumented packages are rewritten so shared `sync` types and spawned goroutines stay tracked; external `package foo_test` files stay uninstrumented (use `sched.Go` / `sched.Tracked` when spawning directly from external tests).

## 2. Minimal Copy-Paste Pattern

```go
func TestConcurrentCache(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{})
		defer sim.MountDisk("/data", disk)()
		// Optional: sim.SetStrictDiskMount(true) to reject unmounted host paths

		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			// Call unmodified production code using os.*, sync.Mutex, go, <-ch ...
			// For external spawners (e.g. errgroup), wrap with sched.Tracked(fn).
		})
	}, homun.WithWorkers(1)) // REQUIRED whenever using MountDisk / BindDisk / BindClock
}
```

## 3. `sched.Config`, Primitives & Binding Rules

- **`sched.Config` defaults**: `PCTDepth: 2` (`<0` disables drops, clamped to `8`), `MaxSteps: 10_000`, `MaxVirtualTime: time.Hour`, `WatchdogTimeout: 10 * time.Second` (progress-based real-time stall guard; `<0` disables), `MaxTraceEvents: 256`.
- **Direct primitives**: `sched.Go`, `sched.Tracked`, `sched.AfterFunc`, `sched.Point`, `sched.Yield` (demotes priority to avoid spin starvation), `sched.Recv`/`Recv2`/`Send`, `sched.Sleep`, `sched.Mutex`, `sched.RWMutex` (writer-pending fairness), `sched.WaitGroup`, `sched.Once`/`OnceFunc`/`OnceValue`/`OnceValues`.
- **Disk & clock bindings**:
  - `defer sim.MountDisk(absDir, d)()`: disjoint clean absolute prefixes, longest-prefix match, `..` escape returns `sim.ErrMountEscape`, cross-mount rename returns `*os.LinkError` wrapping `sim.ErrCrossDevice`, optional `sim.SetStrictDiskMount(true)` (`sim.ErrUnmountedPath`).
  - `defer sim.BindDisk(d)()`: single-node fallback (panics on nested bind).
  - `defer sim.BindClock(clk.Node("n0"))()`: single-node sequential (`Now()` strips monotonic reading, so `Since`/`Until` measure wall deltas).
  - Always pin `homun.WithWorkers(1)` when using global `MountDisk`, `BindDisk`, `BindClock`, or package-level `sync` locks inside `sched.Run`.
- **Closed-world guard & caveats**:
  - Silent bypasses (`os.DirFS`, `os.OpenRoot`, `os.SameFile`, `filepath.Walk`/`WalkDir`/`Glob`, `time.NewTicker`, `time.AfterFunc`, dot imports) and cross-package `*os.File` / `*time.Timer` / `*sync.*` escapes fail upfront during overlay re-typecheck.
  - Native `select` with multiple simultaneously ready cases still uses Go runtime random choice; run standard `go test -race ./...` alongside `homun test -inject=sched` because token serialization can mask raw memory races.

## 4. `sched` FailureID Quick Reference

| `FailureID` | Root Cause | Fix |
| --- | --- | --- |
| `sched:deadlock` | All tracked workers blocked (wait-for cycle, channel, `WaitGroup`, forgotten `Unlock`) with no timer | Inspect symbolized worker dump; fix lock order, missing `Unlock`, or channel close |
| `sched:leak` | Background goroutines remained blocked or timed out after root `fn` returned and `ctx` canceled | Respect `ctx.Done()` and join all background goroutines before returning |
| `sched:untracked` | Goroutine inside bubble hit a `sched` hook without a tracked spawn | Spawn via `sched.Go` / `wg.Go` / `sched.AfterFunc` / `sched.Tracked(fn)` or add `-inject-deps` |
| `sched:shared_lock` | Parallel `WithWorkers(n > 1)` bubbles contended on a package-level lock/`Once` | Pin `homun.WithWorkers(1)` or move lock state inside the iteration |
| `sched:unlock_of_unlocked` | `Unlock`/`RUnlock` on unlocked lock or non-holder | Fix double unlock or mismatched lock ownership |
| `sched:max_steps` / `sched:max_virtual_time` | Spin loop / livelock or unbounded virtual-time loop | Call `runtime.Gosched()` (`sched.Yield()`) or block cleanly; bound ticker/sleep loops |
| `sched:stuck` | Progress watchdog fired on uninstrumented blocking (e.g., raw `sync.Mutex` held across callback) | Pass `-inject-deps` to instrument intermediate package or avoid lock-across-callback |
