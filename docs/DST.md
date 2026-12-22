# homun — Deterministic Simulation Testing (`sim`)

`github.com/ironpark/homun/sim` provides zero-dependency deterministic simulation testing (DST) primitives built directly on Go 1.27's `testing/synctest` virtual-time bubbles and `homun`'s Choice-Tape engine.

By running `stateful.Property(cfg)` inside `homun.SyncTest`, distributed protocols using real Go `time.NewTimer` / `time.NewTicker` / `time.Now()` simulate minutes of heartbeats, leases, elections, partitions, delays, message drops/duplications, and crash/restarts in milliseconds — while automatically shrinking counterexamples to minimal fault sequences and emitting strict `v1:` replay tokens.

---

## 1. Core Model: Pull-Driven Virtual Network & Quiescent Sealing

### Why Quiescent Sealing Matters
Inside Go 1.27 `testing/synctest`, when multiple timers or tickers wake at the exact same virtual timestamp, the Go runtime intentionally randomizes their wake order (`runtime/time.go`). If a simulated network assigns global message IDs or trace order at `Send()` time, two runs of the exact same Choice-Tape produce different schedules, causing flaky shrinking (`ShrinkFlaky`) and failed replays.

`sim.Network[M]` solves this with **quiescent sealing**:
1. `Send(from, to, payload)` / `Endpoint.Send(to, payload)` (safe to call concurrently from node goroutines or synchronously from `Deliver`) clones `payload` (when `Config.Clone != nil`), assigns a per-link monotonic `LinkSeq` keyed by `(From, To)`, and places the message in an unsealed buffer.
2. When the single driver goroutine calls `Settle()` (or `Advance`, `Deliver`, `DeliverDue`, `Crash`, `Restart`), `Network` waits for bubble quiescence (`synctest.Wait()` / `synctest.Sleep(d)`), then canonically sorts all newly buffered sends by `(SentAt, fromIdx, toIdx, LinkSeq)` before assigning monotonic global `Envelope.ID`s, enforcing `MaxPending`, and appending `SEND` trace events.
3. Pending envelopes are ordered canonically by `(ReadyAt, SentAt, fromIdx, toIdx, LinkSeq, Copy)`. `DeliverDue(limit)` settles the bubble after **every individual delivery** so handlers never race across concurrent inbox deliveries.

---

## 2. API Overview (`github.com/ironpark/homun/sim`)

### `sim.New[M]` & `sim.Config[M]`

```go
net := sim.New(sim.Config[MyMsg]{
    Nodes:     []sim.NodeID{"n0", "n1", "n2"},
    Deliver:   func(env sim.Envelope[MyMsg]) { /* dispatch to node inbox */ },
    Clone:     cloneMyMsg, // required when MyMsg contains slices/maps/pointers
    OnCrash:   func(id sim.NodeID) { /* stop & join node goroutines */ },
    OnRestart: func(id sim.NodeID) { /* boot node from durable state */ },
})
```

- `sim.New` **must** be called inside `homun.SyncTest` or `testing/synctest.Test` (panics clearly if called outside a bubble).
- **Single-driver contract**: Driver methods (`Settle`, `Advance`, `Deliver`, `DeliverDue`, `Drop`, `Duplicate`, `Cut`, `Heal`, `Partition`, `Isolate`, `HealAll`, `SetDelay`, `ClearDelays`, `Crash`, `Restart`) must run sequentially on the bubble root goroutine (guarded by an atomic check that panics on concurrent or re-entrant driver calls). Node goroutines and `Deliver` callbacks may call `Send` or `Endpoint.Send`.
- **Do not use `sim.Network` with `stateful.RunParallel`**: `RunParallel` drives multiple concurrent worker goroutines; use sequential `stateful.Property(cfg)` wrapped in `homun.SyncTest`.

### Node Incarnation Safety (`Endpoint[M]`)

Call `ep := net.Endpoint(id)` when booting or restarting a node. `Crash(id)` increments the node's incarnation counter, immediately invalidating older `Endpoint` handles so stale goroutines cannot emit ghost messages after `Restart(id)`.

### Fault Semantics

| Method | Semantics |
| --- | --- |
| `Advance(d)` | Advances bubble virtual clock via `synctest.Sleep(d)` and seals newly emitted messages. |
| `Deliver(id)` | Delivers sealed envelope `id` if `ReadyAt <= time.Now()`, recipient alive, and link uncut; settles afterwards. |
| `DeliverDue(limit)` | Delivers up to `limit` (`> 0`) due envelopes in canonical order, settling after each; returns `(delivered, more)`. |
| `Drop(id)` / `Duplicate(id)` | Drops or clones pending envelope `id` (duplicate keeps `(SentAt, ReadyAt, From, To, LinkSeq)` and increments `Copy`). |
| `Cut(from, to)` / `Heal(from, to)` | Asymmetric one-way link cut. Sends during cut drop immediately (`DROP_CUT`); pre-cut in-flight envelopes remain queued and resume after `Heal`. |
| `Partition(a, b)` / `Isolate(id)` / `HealAll()` | Symmetric cuts; `HealAll` clears cuts while preserving delays (`ClearDelays` resets delays). |
| `SetDelay(from, to, d)` | Applies propagation delay `d` to future sends on `from -> to`. |
| `Crash(id)` / `Restart(id)` | Marks `id` crashed, invalidates old `Endpoint(id)`, drops pending envelopes `To == id` (keeping already-sent `From == id` in flight), runs `OnCrash` / `OnRestart`, and settles. |
| `Stats()` / `Trace()` / `FormatTrace()` | Activity counters (for `t.Cover`/`t.Target`) and bounded, address-free chronological trace of sealed events (call `Settle()` first to flush newly sent messages). |
| `AttachTrace(t, title)` / `FormatHTMLTrace(...)` / `MarshalTraceJSON(...)` | Lazily attaches DST HTML (`HOMUN_HTML_TIMELINE`) and `homun.trace.v1` JSON (`HOMUN_TRACE_JSON`, viewable in `homun ui`) exporters to `*homun.T` on final shrunk failure with zero overhead on passing iterations. |

### `sim.Actions[S, Model, Msg]`

`sim.Actions(getNet, sim.DefaultFaultConfig(nodes, tickStep))` generates shrink-friendly `stateful.ActionSpec[S, Model]` rules in shortlex-optimal order (harmless progress actions `sim:DeliverDue` and quantized `sim:Advance` first; link-addressed `sim:DeliverLink`/`DropLink`/`DuplicateLink`, topology/delay faults, and `sim:CrashNode`/`RestartNode` after).

Link-addressed `(linkIdx, k)` selection keeps Choice-Tape indices stable when earlier steps are deleted during shrinking, dramatically improving minimal counterexample convergence compared to global queue modulo indexing.

---

## 3. Determinism & `testing/synctest` Contracts

To achieve deterministic shrinking and strict `homun.Replay` under `-race` (when every node follows these rules):

1. **One event-loop goroutine per node**: Avoid concurrent senders from the same node on the same link; avoid shared mutable memory between nodes.
2. **Stagger intra-node timers**: Give timers on the same node coprime or staggered intervals so a single node's `select` does not face same-instant timer ties.
3. **Protect node state with short mutexes**: `synctest.Wait()` does not create a happens-before edge for ticker/timer wakeups against unlocked driver reads under `-race`. Protect state read by `CheckInvariant` with a short `sync.Mutex` (never held across channel waits or `time.Sleep`).
4. **No mutex-across-channel blocking or `time.After(0)` spin loops**: Locking a `sync.Mutex` is not durably blocking in `testing/synctest`; a goroutine holding a mutex across a channel wait while another waits on that mutex will stall until `go test -timeout`.
5. **Join goroutines in `OnCrash` and `CloseSUT`**: Every node goroutine must exit before `OnCrash` returns and before `CloseSUT` returns so `synctest.Test` sees a quiescent bubble.
6. **Model async client workloads via `Submit` + history invariants**: In sequential `stateful.Run`, `ObserveIndeterminate` discards the entire iteration. Instead, submit client operations as actions (`ClientWrite`, `ClientLeaseRead`), let `sim.Actions` drive delivery/time/faults, and verify cluster-wide safety invariants inside `CheckInvariant`.
7. **Settle at boundaries**: Call `net.Settle()` at the end of `NewSUT` and after any client action `Invoke` that enqueues messages or signals node goroutines.

---

## 4. Runnable Network DST Showcase

See [`examples/e2e/dst_leader_lease_kv_e2e_test.go`](../examples/e2e/dst_leader_lease_kv_e2e_test.go) for a complete 3-node Mini-Raft Leader-Lease Replicated KV simulation (`[]dstLogEntry`, `PrevLogIndex`/`PrevLogTerm`, `nextIndex`/`matchIndex`, current-term no-op barrier & commit rule, and `sim.Config.Clone` deep-copying) that:
- Runs heartbeats, staggered election timeouts, asymmetric partitions, link delays, and crash/restarts inside `homun.SyncTest(t, stateful.Property(cfg))` with `t.TargetNamed` and `HOMUN_STATS=1`.
- Verifies the fixed cluster (lease anchored to heartbeat `SentAt`, follower durable lease promise, and Raft Figure 2 / §5.4.1 / §5.4.2 / §8 rules) passes directed regression schedules and randomized DST under `-race`.
- Automatically discovers, shrinks (`status=converged` to a minimal fault sequence), prints a full `sim.FormatTrace()`, exports HTML (`HOMUN_HTML_TIMELINE=1`) and JSON (`HOMUN_TRACE_JSON=1`, viewable in `homun ui`) traces via `net.AttachTrace(t, ...)`, and strictly replays (`homun.Replay`) a split-brain dual-lease bug caused by extending leases on heartbeat ACK receipt time.

---

## 5. Deterministic Virtual Disk (`sim.Disk`)

`sim.Disk` models a deterministic, zero-dependency, POSIX-like crash-consistency filesystem in memory. Unlike `sim.Network`, `sim.NewDisk` does **not** require a `testing/synctest` bubble and can be used standalone in storage engine tests or paired with `sim.Network` (one disk per node, joined in `OnCrash` before calling `PowerLoss`).

### Two-Plane CoW Model & Journal Semantics

`sim.Disk` separates storage into three deterministic layers:

1. **Volatile plane** (OS page cache): served immediately to live reads/writes and validated against real `os` via differential tests (`testing/fstest.TestFS` and `homun.CheckDiff`).
2. **Durable plane** (stable media): keyed by stable `inodeID` (not path) with Copy-on-Write sector slices (`SectorSize` bytes, default 4096; configurable down to small powers of two like 16–64 for testing sector-boundary torn writes on tiny payloads). Keying by inode ensures that `Rename` over an existing file preserves the victim's durable sectors until post-recovery garbage collection, so crashing before `SyncDir` restores the old durable file intact.
3. **Ordered dirty journal**: every mutating operation appends a logical record (`Create`, `Mkdir`, `Write`, `Truncate`, `Chmod`, `Remove`, `Rename`) with a monotonic sequence number.

Key POSIX crash-consistency rules enforced by `sim.Disk`:
- **`file.Sync()` persists file data/size only — never the file's directory entry.** Persisting `Create`, `Mkdir`, `Remove`, or `Rename` requires `disk.SyncDir(dir)` (or the standard `os` idiom `dirFile.Sync()` on an opened directory).
- **`Rename` is one atomic journal record** referencing both source and destination parent directories, preventing impossible half-persisted renames.
- **Metadata closure**: persisting a directory op pulls in all earlier directory ops sharing its `(dir, name)` keys or creating ancestor directories. After replay, unreachable inodes and subtrees are garbage-collected.
- **Truncate-generation fencing**: in-order replay and dependency checks ensure older writes can never resurrect past a later `Truncate`, and re-extending a truncated file reads zeros.
- **Strict `os` flags**: `OpenFile` uses `os.O_*` constants and explicitly rejects unsupported flags (such as `os.O_SYNC`) instead of silently ignoring them. `WriteAt` on an `os.O_APPEND` handle returns an error, matching `os.File`.
- **Single pure projection**: `PowerLoss`, `ArmPowerLoss`/`Reboot`, `CloneAfterPowerLoss`, and `CrashStates` all share the exact same pure projection over `(durable, journal, CrashPlan)` — never mutating the live disk during cloning or oracle inspection.

### Crash Plans, Mid-Operation Power Loss & Crash-State Oracle

| API | Purpose |
| --- | --- |
| `sim.NewDisk(sim.DiskConfig{...})` | Creates an empty root disk (`SectorSize`, `CapacityBytes`, `MaxFiles`, `FsyncFailMode`, `MaxTraceEvents`, `Clock`). |
| `sim.CrashPlan{Keep, Skip, Torn}` | Monotone shrink-friendly crash descriptor. Zero value is `DropAllDirty` (`Keep=0, Skip=0, Torn=0`); `Keep` persists the first `min(Keep, n)` journal records; `Skip` omits kept record `(Skip-1)%Keep` and its dependents; `Torn` partially persists the first eligible unkept data record's size and leading sectors/bytes. |
| `disk.PowerLoss(plan) CrashReport` | Atomically projects `(durable, journal, plan)` into the new disk state, bumps boot generation (invalidating all previously opened `*sim.File` handles with `ErrFileClosed`), clears armed faults, and returns a deterministic `CrashReport` (or installs the captured armed image without double-counting if already dead). |
| `disk.ArmPowerLoss(after, plan)` / `disk.Reboot()` | Triggers power loss after `after` mutating calls (`after=0` = very next mutation), capturing the crash image and returning `sim.ErrPowerLoss` on all subsequent calls until `Reboot()` installs the image. Catches intra-operation ordering bugs (e.g., truncating WAL before `SyncDir` inside `Checkpoint`). |
| `disk.CloneAfterPowerLoss(plan) (*Disk, CrashReport)` | Pure read-only clone of what recovery would observe under `plan`; consumes no faults and emits no live trace/stats. |
| `disk.CrashStates(maxStates) iter.Seq2[CrashPlan, *Disk]` | Tape-free iterator yielding bounded-exhaustive journal prefix and torn-write crash images (`0..n`) for use inside `stateful.Config.CheckInvariant` with zero shrinking overhead. |
| `disk.AsFS() fs.FS` | Read-only `io/fs.FS` view compatible with `testing/fstest.TestFS`. |

### Runtime I/O Faults & `FsyncFailMode`

- **`FsyncClearDirty` (default, Linux 4.13+ semantics)**: a failed `file.Sync()` or `SyncDir()` returns `sim.ErrIO` and discards those dirty journal records without committing them to the durable plane, while live page-cache reads still see the volatile bytes. A subsequent `Sync()` will **not** resurrect the discarded pages — catching engines that ignore fsync errors or continue appending to a poisoned WAL.
- **`FsyncKeepDirty`**: retains dirty records in the journal so a later `Sync()` retries committing them.
- **Fault injectors**: `SetReadOnly(bool)`, `SetCapacity(bytes)` (enforces `ErrNoSpace` with short writes across sector boundaries; overwrites of already-allocated sectors succeed at capacity), `FailNextWrite(afterN, tornBytes, err)`, `FailNextSync(afterN, err)`, `FailNextRead(afterN, err)`, `CorruptByte(path, offset, mask)`, and `ClearFaults()`.
- **Trace & virtual clock**: set `DiskConfig.Clock: net.Elapsed` to stamp `DiskTraceEvent.At` with simulation virtual time, and call `disk.AttachTrace(t, nodeName)` to include the disk trace inside `homun.trace.v1` `kind: "bundle"` JSON files for `homun ui`.

### `sim.DiskActions` & Storage E2E Showcase

`sim.DiskActions(hooks, sim.DefaultDiskFaultConfig())` generates shrink-friendly `stateful.ActionSpec[S, Model]` rules (`sim:DiskClearFaults`, `sim:DiskSetReadOnly`, `sim:DiskSetENOSPC`, `sim:DiskFailNextWrite`, `sim:DiskFailNextSync`, `sim:DiskArmPowerLoss`, `sim:DiskPowerLoss`, and opt-in `sim:DiskSyncAll` / `sim:DiskFailNextRead` / `sim:DiskCorruptByte`). Because `PowerLoss` requires reopening the storage engine and updating model state, `DiskActionHooks` takes explicit `OnPowerLoss` and optional `OnModelEvent` callbacks rather than assuming no-op model transitions.

See [`examples/e2e/dst_wal_disk_e2e_test.go`](../examples/e2e/dst_wal_disk_e2e_test.go) for a complete zero-leak WAL + atomic checkpoint KV engine tested with `sim.DiskActions` and `disk.CrashStates(32)`:
- Production engine depends only on tiny local `kvDisk`/`kvFile` interfaces (zero `homun` imports) bound by a ~30-line test adapter.
- Verified against all default disk faults + bounded-exhaustive crash-state inspection under `-race`, and proves 4 realistic seeded bugs (`missing_syncdir_after_rename`, `rename_before_fsync_tmp`, `ignored_fsync_error_clear_dirty`, and `intra_op_truncate_before_syncdir`) each converge (`status=converged`) and strictly replay via `homun.Replay`.

---

## 6. Deterministic Linearizability for DST (`stateful.History[M]`, `Config.Final` & `homun ui` Bundles)

While `stateful.RunParallel` verifies multi-goroutine OS concurrency against a single SUT, distributed protocols running under `sim.Network` and `sim.Disk` require a single sequential driver. **`stateful.History[M]`** bridges sequential DST directly to `homun`'s backtracking linearizability checker (`internal/linearize`), enabling overlapping async client RPCs and indeterminate failures ("Deterministic Jepsen") with 100% deterministic shrinking and strict `homun.Replay`.

### API & Single-Driver Contract

```go
h := stateful.NewHistory(stateful.HistoryConfig[MyModel]{
    InitModel:  newMyModel(),
    CloneModel: cloneMyModel,
    EqualModel: equalMyModel,
    HashModel:  hashMyModel,
    MaxNodes:   200_000,     // deterministic search budget (no wall-clock Timeout)
    Now:        net.Elapsed, // optional virtual clock for homun ui cross-linking only
})

// On async client submission (driver goroutine):
opID := h.Call(clientID, "Put(k1,1)", applyPut) // nil ifLost for read-only calls

// On client response delivery (driver goroutine / Config.Deliver):
h.Return(opID, stateful.Observe("ok", applyPut))
// Or for proven non-applied rejections:
h.Return(opID, stateful.Observe[MyModel]("ErrNotLeader", nil))
// Or for synchronous calls (e.g. disk writes, or ObserveIndeterminate on ErrPowerLoss):
h.Record(clientID, stateful.Observe("Get(k1)->1", checkGet))
```

- **Driver-only recording**: Call `History` methods strictly on the single DST driver goroutine (guarded by an atomic CAS check that panics on concurrent/re-entrant misuse). Do **not** return `stateful.ObserveIndeterminate` directly from a sequential `Action.Invoke` (which discards the iteration); record ambiguous outcomes in `History` via `Call`/`Return`/`Record` and return a normal `Observe` to the sequential driver.
- **Unresolved calls**: An in-flight `Call` with non-nil `ifLost` explores both applied and unapplied branches; an unresolved read-only `Call` (`ifLost == nil`) is cleanly omitted from search while remaining in traces with remapped `BestPrefix`/`Blocked` indices.
- **Quiescent checking via `stateful.Config.Final`**: Use `Config.Final = func(t *homun.T, sut S, m M) { sut.net.Settle(); sut.history.Check(t, nil) }` to verify linearizability once per iteration after all steps complete (draws zero choices; `ParallelConfig` rejects `Config.Final` in favor of `FinalSnapshot`).
- **Deterministic verdict handling**: `History.Check(t, final)` uses a fixed `MaxNodes` budget (no wall-clock timeout), sets distinct failure IDs (`stateful:history:non_linearizable`, `stateful:history:model_panic`), and discards budget-exhausted runs via `t.Label("history:unknown")` + `t.Assume(false)` so shrinking never swaps failure classes. Use `History.Verify(final)` for non-fatal checks in unit tests.

### Unified `kind: "bundle"` Traces & `homun ui`

Calling `net.AttachTrace(t, ...)`, `disk.AttachTrace(t, node)`, and `h.Check(t, ...)` / `h.AttachTrace(t, ...)` registers keyed lazy trace sections (`"dst"`, `"disk:<node>"`, `"linearize"`) on `*homun.T`:
- Single `"dst"` or `"linearize"` sections still emit flat `homun.trace.v1` JSON (100% backward compatible).
- Multiple sections or any disk section automatically compose a **`kind: "bundle"`** JSON document containing `dst`, `linearize` (with `"clock": "virtual"`, `call_at`, `return_at` when `Now` is set), and sorted `disks`. A late `net.AttachTrace` never overwrites `linearize` or `disks`.
- Open the exported file in `homun ui trace.json` to inspect all five tabs (`Ctrl+1` DST Sequence, `Ctrl+2` Linearize Timeline, `Ctrl+3` Corpus Explorer, `Ctrl+4` Disk Trace, `Ctrl+5` Concurrency) with bidirectional virtual-time cross-linking (`Inspect DST Window` ↔ coincident `LinearizeOp` pills), or press `Ctrl+E` (**Export SVG**) to save a static vector diagram.
- For headless CI artifacts, PR comments, and documentation, render any `HOMUN_TRACE_JSON` file directly with `homun svg [-o bug.svg] [-theme=auto|dark|light] [-section=all|dst|linearize|disk|sched] trace.json` (self-contained SVG 1.1 with zero external URLs, XML-escaped tooltips, and `@media (prefers-color-scheme: dark)` support under `-theme=auto`).

### Runnable Full-Stack Bundle Showcase

See [`examples/e2e/dst_linearize_bundle_e2e_test.go`](../examples/e2e/dst_linearize_bundle_e2e_test.go) for a complete 3-replica KV cluster combining `sim.Network`, per-node `sim.Disk` WAL durability (`Clock: net.Elapsed`), overlapping async multi-client requests checked solely by `stateful.History` inside `Config.Final`, automatic `kind: "bundle"` JSON export, 3x strict replay stability verification, and fixed-cluster replay pass.

## 7. Deterministic `net.Listener` / `net.Conn` Transport (`sim.Transport`)

`sim.NewTransport(sim.TransportConfig{...})` layers a deterministic TCP-like byte-stream transport (`net.Listener`, `net.Conn` with `CloseRead`/`CloseWrite` half-close, out-of-order/duplicate reassembly within `[readSeq, readSeq + MaxRecvBuffer)`, and virtual-time deadlines) directly on top of `*sim.Network[sim.Segment]`:

- Pass `tr.Dialer("client")` directly to `http.Transport.DialContext` and serve real Go `net/http.Server` handlers over `tr.Listen("api", 80)` inside `homun.SyncTest`.
- Every `SYN`/`SYNACK`/`DATA`/`ACK`/`FIN`/`RST` frame passes through `tr.Network()`, so `sim.Actions`, asymmetric cuts/delays, packet drops/reordering/duplication, `ResetConn` / `ResetNodeConns`, `ActiveConns`, `Crash`/`Restart`, and `AttachTrace` / `homun ui` work out of the box.
- Set `MaxSegmentSize` to force deterministic chunking/partial reads, and optional `RetransmitInterval > 0` for ACK + per-segment virtual-time retransmission recovery (including TCP `FIN_WAIT_1` linger on `Close()`).
- **Determinism & crash hygiene**: `http.Server.Close()` does not wait for active HTTP handler goroutines — track and join handlers before calling `sim.Disk.PowerLoss` inside `OnCrash`, and stagger per-request timeouts across concurrent client goroutines on the same link so simultaneous timeouts do not tie inside `synctest`.
- See [`examples/e2e/dst_http_transport_e2e_test.go`](../examples/e2e/dst_http_transport_e2e_test.go) for a production-style `net/http` payment ledger service backed by `sim.Disk` and verified with `stateful.History` linearizability under retries, timeouts, and network partitions.

## 8. Per-Node Virtual Clocks (`sim.Clock` & `sim.ClockActions`)

Go's `testing/synctest` bubble shares one global virtual clock across all goroutines. `sim.NewClock(sim.ClockConfig{...})` layers independent per-node piecewise-linear virtual clocks (exact integer PPM scaling) on top of that single bubble so distributed protocols can be tested under realistic clock faults without losing `synctest.Wait()` determinism:

- **Dual wall + monotonic clocks per node (`clk.Node(id)`)**:
  - `nc.Now()` returns the node's wall clock (stripped of Go's hidden bubble monotonic reading via `.Round(0)` so wall-clock arithmetic reflects `InitialOffsets`, `SetRate` drift, and forward/backward NTP `JumpWall`).
  - `nc.Mono()` / `nc.SinceMono(start)` return the node's strictly non-decreasing monotonic elapsed time (immune to `JumpWall`, affected by `SetRate` drift and forward `JumpMono`).
  - `nc.NewTimer(d)` / `nc.After(d)` / `nc.Sleep(d)` / `nc.SleepContext(ctx, d)` dynamically re-arm when `clk.SetRate` or `clk.JumpMono` alters the node's clock.
- **Fault injection & shrink-friendly rules**: `clk.SetRate(id, rate)` (`[0.1, 10.0]`), `clk.JumpWall(id, delta)` (positive or negative NTP step), `clk.JumpMono(id, delta)` (forward VM jump), `clk.ResetNode(id)`, `clk.ResetAll()`, and `sim.ClockActions(getClock, sim.DefaultClockFaultConfig(nodes, jumpStep))`.
- **Production zero-leak**: inject a tiny local `Clock` interface (`Now`, `Mono`, `NewTimer`/`Sleep`) into production code and bind `*sim.NodeClock` in tests.
- See [`examples/e2e/dst_clock_lease_e2e_test.go`](../examples/e2e/dst_clock_lease_e2e_test.go) for an E2E showcase catching both wall-clock NTP backward-jump split-brain and monotonic clock-drift lease overlap split-brain with 3x strict `homun.Replay`.

---

## 9. Zero-Leak Overlay Injection (`homun test -inject=os,time,sched,net,rand`)

Run unmodified Go production packages (importing only stdlib `os`, `path/filepath`, `time`, `net`, `math/rand`, `math/rand/v2`, `sync`, `runtime`, and native channels/`go`/`select`) directly against `sim.Disk`, `sim.NodeClock`, `sim.NodeEnv` (`sim.WithNode`), and `sched.Run` without editing source files on disk:

```bash
homun test -inject=os,time,net,rand -v -race ./...
homun test -inject=os,time,sched -v -race ./...
homun test -inject=sched -inject-pkg=./internal/cache -inject-deps -v ./...
```

- **How it works**: `homun test` builds a temporary Go compiler overlay (`go test -overlay=<tmp>/overlay.json`) using type-checked qualifier swaps (`os`, `path/filepath`, `time`, `net`, `math/rand`, `math/rand/v2`, `sync` → `github.com/ironpark/homun/inject/*`) and line-preserving concurrency/node-env rewrites (`go` → parent-evaluated `sched.Go` or `sim.Go`, `<-ch` / `v, ok := <-ch` / `ch <- v` → `sched.Recv`/`Recv2`/`SendTo`, `runtime.Gosched` → `sched.Yield`, `context.AfterFunc` → `sched.AfterFunc` or `sim.AfterFunc`, `time.AfterFunc` → nil-safe `sched.TimeAfterFunc`/`sim.TimeAfterFunc` when `-inject=time` is off, `select` with 2+ communication clauses lowered into fair, shrink-monotone `sched.SelectStart(n)` rotation with zero extra `Point()` steps, plus `for range ch` `Point()` hooks), preserving exact line numbers and embedded field names (`struct{ *os.File }`, `struct{ sync.Mutex }`). Under `-inject=sched`, in-package `*_test.go` files belonging to instrumented packages are also instrumented so tests sharing `sync` types or spawning goroutines inside `sched.Run` stay tracked (external `*_test` packages remain uninstrumented).
- **Controlled concurrency (`sched.Run`)**: Wrap test entrypoints in `sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) { ... })` to explore deterministic 1-token PCT schedules driven by `homun`'s Choice-Tape inside Go 1.27's `testing/synctest` bubble — catching TOCTOU races, AB-BA / recursive `RLock` / `Once` / `WaitGroup` / channel deadlocks (`sched:deadlock`), leaked goroutines (`sched:leak`), and untracked bubble goroutines (`sched:untracked`) with strict `v1:` replay.
- **Multi-node binding (`sim.NodeEnv` + `sim.WithNode`)**: Bind per-node `Disk`, `Clock`, `Transport` (`tr.Node(id)`), and `Rand` (`sim.NewRand(seed)`) on `&sim.NodeEnv{...}` and execute inside `sim.WithNode(env, fn)` (parallel-safe under `homun.WithWorkers`). Resolution precedence is `MountDisk` (disk only, longest-prefix match) → `sim.CurrentNode().*` → process-global `Bind*()` → host stdlib.
- **Single-node global bindings** (pin `homun.WithWorkers(1)`):
  - `defer sim.MountDisk(absDir, disk)()` routes all paths under `absDir` to `disk` (disjoint absolute clean roots, cross-mount rename returns `*os.LinkError` wrapping `sim.ErrCrossDevice`, `..` escape returns `sim.ErrMountEscape`). Enable `sim.SetStrictDiskMount(true)` to fail on unmounted paths instead of falling back to host OS.
  - `defer sim.BindDisk(disk)()` / `defer sim.BindClock(clk.Node("n0"))()` / `defer sim.BindRand(sim.NewRand(seed))()` / `defer sim.BindTransport(tr.Node("n0"))()` bind process-wide fallbacks (panicking on nested bind; note that because `NodeClock.Now()` strips Go's hidden monotonic reading, `Since`/`Until` and `t1.Sub(t0)` measure wall-clock deltas).
- **Closed-world safety**: Remaining unsupported bypass APIs (`os.Chdir`/`Chown`/`Lchown`/`Chtimes`/`Link`/`Symlink`/`Readlink`/`Pipe`/`NewFile`, `filepath.Glob`/`EvalSymlinks`, `io/ioutil`, `net.LookupHost`/`DialTCP`/`ListenUDP`/`Interfaces`, `crypto/tls.Dial`/`Listen`, `net/http.{Get,Head,Post,PostForm,ListenAndServe*}`, `net/smtp.{Dial,SendMail}`, `net/rpc.{Dial,DialHTTP*}`, dot imports) and cross-package `*os.File` / `*os.Root` / `*time.Timer` / `*time.Ticker` / `*net.Dialer` / `*net.ListenConfig` / `*sync.*` escapes or type assertions fail upfront during overlay re-typecheck at original `file:line` positions.
- For the complete `sched.Config`, `FailureID` reference, `sched.Tracked` patterns, `sim.NodeEnv` / `net/http` helpers, and overlay rewriting rules, see [`docs/SCHED.md`](SCHED.md).
