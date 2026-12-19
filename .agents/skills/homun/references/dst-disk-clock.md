# homun Virtual Disk & Per-Node Clock DST (`sim.Disk`, `sim.Clock`)

## 1. Deterministic Virtual Disk (`sim.Disk` & `sim.DiskActions`)

Use `sim.NewDisk(sim.DiskConfig{...})` (does **not** require `homun.SyncTest`) to test WAL, checkpoint, and crash-consistency storage engines without real filesystem flakiness.

- **Two-plane + journal model**: Writes go to the volatile page cache and append to an ordered journal. `file.Sync()` persists only that inode's data/size — **never** its directory entry (`Create`/`Mkdir`/`Remove`/`Rename` require `disk.SyncDir(dir)` or `dirFile.Sync()`).
- **Production zero-leak**: Define a tiny local filesystem interface in production code and wrap `*sim.Disk`/`*sim.File` in a test adapter (see `examples/e2e/dst_wal_disk_e2e_test.go`), or use `homun test -inject=os` ([inject-overlay.md](inject-overlay.md)).
- **Crash injection & oracle**:
  - `sim.CrashPlan{Keep, Skip, Torn}`: Zero value is `DropAllDirty`; monotone fields shrink cleanly.
  - `disk.PowerLoss(plan)`: Installs projected crash image and invalidates all open `*sim.File` and `*sim.Root` handles (`sim.ErrFileClosed`).
  - `disk.ArmPowerLoss(after, plan)` + `disk.Reboot()`: Triggers after `after` mutating ops (`after=0` = very next mutation) and fails subsequent ops with `sim.ErrPowerLoss` to catch intra-operation ordering bugs (e.g., truncating WAL before `SyncDir`).
  - `disk.CrashStates(maxStates)`: Tape-free `iter.Seq2[sim.CrashPlan, *sim.Disk]` iterator for bounded-exhaustive crash-recovery checks inside `stateful.Config.CheckInvariant` with zero shrink impact.
- **Linux `fsync` semantics & I/O faults**: Default `sim.FsyncClearDirty` discards failed dirty journal records without committing (a later `Sync()` will not resurrect failed pages); `SetReadOnly(bool)`, `SetCapacity(bytes)` (`ErrNoSpace`), `FailNextWrite`, `FailNextSync`, `FailNextRead`, `CorruptByte`.
- **Inode-pinned roots & identity**: `disk.OpenRoot(dir)` pins directory inode + `BootGen` (rename/recreate does not retarget; component-wise checks reject `missing/../x`, `file/`, `RemoveAll(".")`, self-descendant `Rename`, and high perm bits; `Root.FS()` implements `fs.ReadLinkFS`). Unlinked pinned `*sim.Root` handles keep entries created inside reachable/alive while `r` remains open and reclaim all unlinked inodes cleanly on `r.Close()`. `sim.SameFile(fi1, fi2)` compares `(diskID, inodeID)`.
- **Stateful rules & traces**: Pass `sim.DiskActionHooks[S, Model]{Disk, OnPowerLoss, OnModelEvent}` to `sim.DiskActions(hooks, sim.DefaultDiskFaultConfig())`. On `sim.ErrPowerLoss`, call `disk.Reboot()` and reopen the engine. Set `DiskConfig.Clock: net.Elapsed` and call `disk.AttachTrace(t, node)` to include disk traces in `homun ui` bundles (keep one writer goroutine per disk and join before `PowerLoss`).

## 2. Per-Node Virtual Clocks (`sim.Clock` & `sim.ClockActions`)

Simulate clock skew, drift rates, and NTP step jumps across cluster nodes inside a single `homun.SyncTest` or `sched.Run` bubble using `sim.NewClock(sim.ClockConfig{Nodes, BaseTime, InitialOffsets, InitialRates})`:

- Each node handle `nc := clk.Node(id)` provides dual clocks: `nc.Now()` (wall clock with monotonic stripped so `JumpWall` affects wall comparisons), `nc.Mono()` / `nc.SinceMono(start)` (monotonic clock immune to `JumpWall`), and rate-aware `nc.NewTimer(d)` / `nc.NewTicker(d)` (unbuffered, phase-aligned, canceling `Stop`/`Reset` waiting for in-flight delivery exit, preserves `synctest` deadlock detection) / `nc.After(d)` / `nc.AfterFunc(d, fn)` (always invokes `fn` unlocked, including immediate `d <= 0` and `Reset(<= 0)`) / `nc.Sleep(d)` / `nc.SleepContext(ctx, d)`.
- **Node-time vs true bubble-time gotcha**: `nc.Sleep(100ms)` sleeps `100ms` of **node** time — at `rate = 2.0`, true bubble elapsed time is `50ms` (not `100ms`). Conversely, `sched.Sleep(5s)` advances true bubble time by `5s` and node local time by `10s`.
- **Unread ticker cleanup & bubble teardown**: Because `sim.Ticker.C()` is unbuffered, an unread ticker preserves `synctest` deadlock detection during the test. Inside `homun.SyncTest`, `sim.Clock` automatically registers a deterministic bubble-exit teardown hook so unstopped tickers exit cleanly on return without masking in-test deadlocks; in raw `testing/synctest.Test`, explicit `defer clk.Close()` (or `tk.Stop()`) is still required before bubble exit.
- Driver faults (sequential on the bubble root goroutine): `clk.SetRate(id, rate)` (`[0.1, 10.0]`, re-arms active timers/tickers), `clk.JumpWall(id, delta)`, `clk.JumpMono(id, delta)`, `clk.ResetNode(id)`, `clk.ResetAll()`, and `sim.ClockActions(getClock, sim.DefaultClockFaultConfig(nodes, jumpStep))`.
- Always call `clk.Close()` in `CloseSUT` (or `defer clk.Close()`). See `examples/e2e/dst_clock_lease_e2e_test.go`.
