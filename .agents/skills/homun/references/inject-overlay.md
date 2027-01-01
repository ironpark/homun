# homun Zero-Leak Overlay Injection (`homun test -inject`) & `sim.WithNode`

Run unmodified Go stdlib `os`, `path/filepath`, `time`, `net`, `math/rand`, `math/rand/v2`, `sync`, `runtime`, channel, `go`, and `select` code against per-node `sim.NodeEnv` and `sched.Run` without modifying production source files on disk.

## 1. CLI Usage & Flags

```bash
homun test -inject=os,time,net,rand -v -race ./...        # multi-node DST without sched.Run
homun test -inject=os,time,sched -v -race ./...           # controlled concurrency + disk/clock
homun test -inject=sched -inject-granularity=atomic ./... # include sync/atomic preemption points
homun test -inject=all -v -race ./...                     # enables os, time, sched, net, rand
homun test -inject=sched -inject-pkg=./internal/cache -inject-deps -v ./...
homun test -inject=all -dry-run ./...                     # inspect overlay without running go test
homun test -inject=os -keep-overlay -v ./...              # retain generated overlay dir for debugging
```

- **Flags**: `-inject=os,time,sched,net,rand|all` (required), `-inject-pkg=<patterns>`, `-inject-deps`, `-inject-cover` (instruments production basic blocks with lock-free directed-edge counters AND non-constant integer/string comparisons with bounded `CmpLog` probes via `github.com/ironpark/homun/inject/cov`, consumed automatically by `WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1` for Redqueen operand-guided Choice-Tape mutation), `-inject-granularity=sync|atomic` (default `sync`; `atomic` requires `-inject=sched` and injects type-preserving `sched.Wrap*` callee wrappers with `sched.AtomicPoint()` spin demotion), `-keep-overlay`, `-dry-run`, followed by optional `--` and normal `go test` flags.
- Mirrors build-affecting flags (`-race`, `-msan`, `-asan`, `-tags`, `-mod`, `-modfile`) into `go/packages` and re-typechecks overlaid packages before running `go test`. Rejects user `-overlay`, `-C`, and stdlib `-cover`/`-coverpkg`/`-coverprofile`/`-covermode` (CLI or `GOFLAGS`, because Go's cover tool bypasses `-overlay`; use `-inject-cover` for overlay-level coverage). Target modules must require `github.com/ironpark/homun` so injected shim imports resolve (and vendor it under `-mod=vendor`).
- **Combine `-inject=time,sched` for `NodeClock` inside `sched.Run`**: Without `-inject=time`, stdlib `time.Now()` / `time.Sleep()` hit the true `synctest` bubble clock instead of `NodeEnv.Clock`. When using `-inject=sched` without `-inject=time`, `time.AfterFunc` callbacks are still automatically wrapped via nil-safe `sched.TimeAfterFunc`.
- **In-package vs external tests under `-inject=sched`**: In-package `*_test.go` files of instrumented packages are rewritten for `sched` so shared `sync` types and spawned goroutines stay tracked; external `package foo_test` files stay uninstrumented (use `sched.Go` / `sched.Tracked` when spawning directly from external tests).
- **Multi-ready `select` & `-race`**: `select` with `>= 2` communication clauses is lowered via fair, shrink-monotone `sched.SelectStart(n)` rotation inside `sched.Run` (zero extra `Point()` steps; native `select` outside `sched.Run`). Run regular `go test -race ./...` alongside `-inject=sched` because cooperative token serialization can mask low-level races.

## 2. Multi-Node `sim.WithNode` & Global Bindings

Resolution precedence: `MountDisk` (disk only, longest-prefix match) → `sim.CurrentNode().*` → `sim.Bound*()` → host stdlib.

```go
envA := &sim.NodeEnv{
	ID:        "n0",
	Disk:      diskA,
	Clock:     clk.Node("n0"),
	Transport: tr.Node("n0"),
	Rand:      sim.NewRand(seedA), // seed 0 is valid & deterministic
}
sim.WithNode(envA, func() {
	// Unmodified stdlib os.*, filepath.Walk/WalkDir, time.*, net.Listen/Dial, math/rand/v2.* route to envA!
	// For net/http servers/clients (whose internal stdlib goroutines bypass overlays):
	//   srv := &http.Server{Handler: sim.WrapHTTPHandler(envA, mux)}
	//   client := sim.NewHTTPClient(envA)
})
```

- **Automatic `NodeEnv` inheritance without `-inject=sched`**: Rewrites `go ...` → `sim.Go(...)`, `wg.Go(fn)` → `wg.Go(sim.BindFunc(fn))`, `context.AfterFunc` → `sim.AfterFunc`, and `time.AfterFunc` (when `-inject=time` is off) via nil-safe `sim.TimeAfterFunc`. Wrap third-party spawners/iterators explicitly with `sim.BindFunc(fn)`.
- **Global single-node helpers** (require `homun.WithWorkers(1)`):
  - `defer sim.MountDisk(absDir, d)()`: disjoint clean absolute prefixes; `..` escape returns `sim.ErrMountEscape`; cross-mount rename returns `*os.LinkError` wrapping `sim.ErrCrossDevice`; optional `sim.SetStrictDiskMount(true)` (`sim.ErrUnmountedPath`).
  - `sim.BindDisk(d)`, `sim.BindClock(clk.Node("n0"))`, `sim.BindRand(sim.NewRand(seed))`, `sim.BindTransport(tr.Node("n0"))` (panic on double bind).

## 3. Closed-World Shim Coverage & Bypass Policy

- **Supported shims**:
  - `inject/time`: `Now`, `Since`, `Until`, `Sleep`, `After`, `NewTimer`/`Timer`, `NewTicker`/`Ticker`/`Tick` (unbuffered, phase-aligned, canceling `Stop`/`Reset`, preserves `synctest` deadlock detection; matches Go 1.27 nil/uninitialized receiver panics and `Ticker.Reset(<=0)` non-positive interval check before receiver validation), `AfterFunc` (always invokes `fn` unlocked, including immediate `d <= 0` and `Reset(<= 0)`, wrapped via `sched.Tracked`; when `-inject=time` is off, `time.AfterFunc` selectors rewrite to nil-safe `sched.TimeAfterFunc` / `sim.TimeAfterFunc`).
  - `inject/os`: `Open`/`Create`/`OpenFile`/`File`/`ReadFile`/`WriteFile`/`ReadDir`/`Stat`/`Lstat`/`Mkdir`/`MkdirAll`/`Remove`/`RemoveAll`/`Rename`/`Chmod`/`CreateTemp`/`MkdirTemp`, plus `Truncate`, `SameFile`, `DirFS` (call-time, `*inject/os.File`, `fs.ReadLinkFS`), `OpenRoot`/`OpenInRoot`/`Root` (inode- & `BootGen`-pinned, component-wise checks, `fs.ReadLinkFS`; `Chown`/`Lchown`/`Chtimes`/`Link`/`Symlink`/`Readlink` return `errors.ErrUnsupported` on `sim.Disk` and delegate when host-backed), and `CopyFS` (destination-pinned, symlink `errors.ErrUnsupported` on `sim.Disk`). Note: `os.Getwd` and `filepath.Abs` remain passthrough (resolving against the host working directory).
  - `inject/path/filepath`: `Walk`, `WalkDir` (mount-root basename remapping; `Abs` stays host-cwd passthrough).
  - `inject/sync`: `Mutex`, `RWMutex`, `Cond`/`NewCond`, `Map`, `Pool`, `WaitGroup`, `Once`/`OnceFunc`/`OnceValue`/`OnceValues`.
  - `inject/net`: `Dial`, `DialTimeout`, `Dialer`, `Listen`, `ListenConfig` (`net.Conn`/`Listener`/`Addr` stay passthroughs; `Dialer.DialTCP/UDP/IP/Unix` fail explicitly under `sim.Transport`).
  - `inject/math/rand` & `inject/math/rand/v2`: top-level global PRNG calls (`*rand.Rand` stays passthrough).
- **Rejected upfront during overlay re-typecheck**: `os.Chown`/`Lchown`/`Chdir`/`Chtimes`/`Link`/`Symlink`/`Readlink`/`Pipe`/`NewFile`, `filepath.Glob`/`EvalSymlinks`, `io/ioutil`, `net.LookupHost`/`DialTCP`/`ListenUDP`/`Interfaces`, `crypto/tls.Dial`/`Listen`, `net/http.{Get,Head,Post,PostForm,Dir,ServeFile,ServeTLS,ListenAndServe,ListenAndServeTLS}`, `(*net/http.Server).{ListenAndServe,ListenAndServeTLS,ServeTLS}` (use `os.DirFS` + `http.ServeFileFS` for files and `net.Listen` + `srv.Serve(ln)` for servers), `net/smtp.{Dial,SendMail}`, `net/rpc.{Dial,DialHTTP*}`, dot imports, and cross-package `*os.File` / `*os.Root` / `*time.Timer` / `*time.Ticker` / `*net.Dialer` / `*net.ListenConfig` / `*sync.*` type-assertion escapes.
