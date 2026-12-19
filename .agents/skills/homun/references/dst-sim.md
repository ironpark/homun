# homun Deterministic Simulation Testing (`github.com/ironpark/homun/sim`)

Combine Go 1.27 `testing/synctest` virtual time (`homun.SyncTest`) + sequential `stateful.Property` + `sim.Network[Msg]` + `sim.Actions` to test distributed protocols (heartbeats, leases, elections, partitions, delays, drops, duplicates, crash/restart) in milliseconds with deterministic shrinking and strict `homun.Replay`.

## 1. End-to-End DST Pattern

```go
type cluster struct {
	net   *sim.Network[msg]
	nodes map[sim.NodeID]*node
}

func newCluster() *cluster {
	c := &cluster{nodes: make(map[sim.NodeID]*node)}
	c.net = sim.New(sim.Config[msg]{
		Nodes:     []sim.NodeID{"n0", "n1", "n2"},
		Deliver:   func(env sim.Envelope[msg]) { c.nodes[env.To].deliver(env) },
		Clone:     cloneMsg, // REQUIRED when msg contains slices, maps, or pointers
		OnCrash:   func(id sim.NodeID) { c.nodes[id].stopAndJoin() },
		OnRestart: func(id sim.NodeID) { c.nodes[id].boot(c.net.Endpoint(id)) },
	})
	for _, id := range c.net.Nodes() {
		c.nodes[id] = newNode(id)
		c.nodes[id].boot(c.net.Endpoint(id))
	}
	c.net.Settle() // REQUIRED: seal initial sends before step 0
	return c
}

cfg := stateful.Config[*cluster, struct{}]{
	MaxSteps: 100,
	NewSUT:   newCluster,
	CloseSUT: func(c *cluster) { c.stopAndJoinAll() }, // MUST join every node goroutine
	NewModel: func() struct{} { return struct{}{} },
	CheckInvariant: func(c *cluster, _ struct{}) error {
		if err := c.checkSafety(); err != nil {
			return fmt.Errorf("%w\n%s", err, c.net.FormatTrace())
		}
		return nil
	},
	AfterStep: func(t *homun.T, c *cluster, _ struct{}) {
		// Deferred HTML (HOMUN_HTML_TIMELINE) & JSON (HOMUN_TRACE_JSON -> homun ui) exporter
		c.net.AttachTrace(t, "MyProtocol DST")
		st := c.net.Stats()
		t.Cover("dst:had_fault", 20, st.Cuts+st.Crashes+st.Dropped > 0)
		t.TargetNamed("committed", float64(c.committedCount()))
	},
	Actions: append(
		sim.Actions[*cluster, struct{}, msg](
			func(c *cluster) *sim.Network[msg] { return c.net },
			sim.DefaultFaultConfig([]sim.NodeID{"n0", "n1", "n2"}, 100*time.Millisecond),
		),
		clientWriteRule, clientReadRule,
	),
}

homun.Check(t, func(t *homun.T) {
	homun.SyncTest(t, stateful.Property(cfg))
}, homun.WithChecks(120))
```

## 2. Non-Negotiable `sim` & `synctest` Contracts

1. **Bubble-only & single-driver**: `sim.New` panics outside `homun.SyncTest` / `testing/synctest.Test`. Driver methods (`Settle`, `Advance`, `Deliver`, `DeliverDue`, `Drop`, `Duplicate`, `Cut`, `Heal`, `Partition`, `Isolate`, `HealAll`, `SetDelay`, `ClearDelays`, `Crash`, `Restart`) must run sequentially on the bubble root goroutine — **never combine `sim.Network` with `stateful.RunParallel`**.
2. **Quiescent sealing & deterministic IDs**: `Send` / `Endpoint.Send` only buffer messages with per-link `LinkSeq`. `Settle()` / `Advance(d)` wait for bubble quiescence (`synctest.Wait` / `synctest.Sleep`) and canonically sort same-timestamp sends by `(SentAt, fromIdx, toIdx, LinkSeq)` before assigning global `Envelope.ID`s — eliminating Go's randomized same-timestamp timer wake order.
   - Keep **one event-loop goroutine per node** (avoid concurrent sends from two goroutines on the exact same link at the same instant).
   - Call `net.Settle()` at the end of `NewSUT` and at the end of any client action `Invoke` that enqueues messages or wakes node goroutines.
3. **Node incarnation safety (`Endpoint[M]`)**: Obtain `ep := net.Endpoint(id)` on each boot/restart and use `ep.Send(to, payload)` inside node goroutines. `Crash(id)` increments the incarnation counter so stale goroutines can never emit ghost messages after `Restart(id)`.
4. **Payload isolation (`Config.Clone`)**: Always supply `Clone` when `M` contains slices, maps, or pointers so `Send`, `Duplicate`, and `Deliver` never alias mutable payloads.
5. **`-race` & timer hygiene**:
   - `synctest.Wait()` does NOT create a happens-before edge for ticker/timer wakeups against unlocked driver reads under `-race`. Protect node state read by `CheckInvariant` with a short `sync.Mutex` (never held across channel waits or `time.Sleep`).
   - Stagger intra-node timers (e.g., `100ms` heartbeat vs `600ms/850ms/1100ms` election timeouts) so a single node's `select` does not face same-instant timer ties.
   - Never use `time.After(0)` retry spin loops (blocks virtual clock advancement).
   - Stop and join every node goroutine in both `OnCrash` and `CloseSUT`.
6. **Async client operations**: Do **not** use `ObserveIndeterminate` in sequential `stateful.Run` (it discards the entire iteration via `Assume(false)`). Model client RPCs as submit/observe actions and assert cluster-wide safety invariants in `CheckInvariant`.

## 3. Visual Trace Debugging (`HOMUN_TRACE_JSON` & `homun ui`)

- Call `c.net.AttachTrace(t, "Title")` once per iteration (e.g., in `AfterStep` or right after `NewSUT`). Snapshot & formatting are deferred until the final shrunk failure reported to `*testing.T`.
- Export artifacts on failure:
  ```bash
  HOMUN_TRACE_JSON=/tmp/dst.json HOMUN_HTML_TIMELINE=/tmp go test -run '^TestMyDST$' ./...
  homun ui /tmp/dst.json
  ```
- Inspect causal `SEND`/`DELIVER`/`DROP`/`DUP` arcs, click steps to view live cluster topology (cuts, delays, crashed nodes), and copy the embedded `HOMUN_REPLAY` command.

## 4. Deterministic Virtual Disk (`sim.Disk` & `sim.DiskActions`)

Use `sim.NewDisk(sim.DiskConfig{...})` (does **not** require `homun.SyncTest`) to test WAL, checkpoint, and crash-consistency storage engines without real filesystem flakiness.

- **Two-plane + journal model**: writes go to the volatile page cache and append to an ordered journal. `file.Sync()` persists only that inode's data/size — **never** its directory entry (`Create`/`Mkdir`/`Remove`/`Rename` require `disk.SyncDir(dir)` or `dirFile.Sync()`).
- **Production zero-leak**: define a tiny local filesystem interface in production code and wrap `*sim.Disk`/`*sim.File` in a ~30-line test adapter (see `examples/e2e/dst_wal_disk_e2e_test.go`).
- **Crash injection & oracle**:
  - `sim.CrashPlan{Keep, Skip, Torn}`: zero value is `DropAllDirty`; monotone fields shrink cleanly.
  - `disk.PowerLoss(plan)`: installs projected crash image and invalidates all open `*sim.File` handles (`sim.ErrFileClosed`).
  - `disk.ArmPowerLoss(after, plan)` + `disk.Reboot()`: triggers after `after` mutating ops (`after=0` = very next mutation) and fails subsequent ops with `sim.ErrPowerLoss` to catch intra-operation ordering bugs (e.g., truncating WAL before `SyncDir`).
  - `disk.CrashStates(maxStates)`: tape-free `iter.Seq2[sim.CrashPlan, *sim.Disk]` iterator for bounded-exhaustive crash-recovery checks inside `stateful.Config.CheckInvariant` with zero shrink impact.
- **Linux `fsync` semantics & I/O faults**: default `sim.FsyncClearDirty` discards failed dirty journal records without committing (so a later `Sync()` will not resurrect failed pages); `SetReadOnly(bool)`, `SetCapacity(bytes)` (`ErrNoSpace`), `FailNextWrite`, `FailNextSync`, `FailNextRead`, `CorruptByte`.
- **Stateful rules**: pass `sim.DiskActionHooks[S, Model]{Disk, OnPowerLoss, OnModelEvent}` to `sim.DiskActions(hooks, sim.DefaultDiskFaultConfig())`. On `sim.ErrPowerLoss` inside SUT actions, call `disk.Reboot()` and reopen the storage engine. Set `DiskConfig.Clock: net.Elapsed` and call `disk.AttachTrace(t, node)` to include disk traces in `homun ui` bundles (keep one writer goroutine per disk and join before `PowerLoss`).

## 5. Async DST Linearizability (`stateful.History[M]` & `homun ui` Bundles)

Verify overlapping async client RPCs and indeterminate outcomes inside sequential DST (without `stateful.RunParallel`):

- Create `h := stateful.NewHistory(stateful.HistoryConfig[M]{InitModel, CloneModel, EqualModel, HashModel, MaxNodes, Now: net.Elapsed})`.
- Record strictly on the single DST driver goroutine (CAS-guarded):
  - `id := h.Call(client, desc, ifLost)` (`ifLost == nil` for read-only calls whose lost replies should be omitted from DFS with remapped indices).
  - `h.Return(id, stateful.Observe(desc, step))` (pass `Observe[M](desc, nil)` for proven no-op rejections; `ObserveIndeterminate` keeps it open).
  - `h.Record(client, obs)` for synchronous calls (including `ObserveIndeterminate` on `ErrPowerLoss`).
  - Never return `ObserveIndeterminate` directly from sequential `Action.Invoke` (it discards the iteration); route ambiguity through `History` and return a plain `Observe`.
- Verify once at quiescence in `stateful.Config.Final = func(t *homun.T, sut S, m M) { sut.net.Settle(); sut.h.Check(t, nil) }` (draws zero choices; rejected in `ParallelConfig`).
- Keyed trace sections (`net.AttachTrace`, `disk.AttachTrace`, `h.Check`/`h.AttachTrace`) compose automatically into a single `homun.trace.v1` `kind: "bundle"` JSON viewable across all 4 `homun ui` tabs (`Ctrl+1..4`: DST, Linearize, Corpus, Disk) with bidirectional virtual-time cross-linking when `Now: net.Elapsed` is set. See `examples/e2e/dst_linearize_bundle_e2e_test.go`.

## 6. Deterministic `net.Listener` / `net.Conn` & `net/http` Transport (`sim.Transport`)

Run unmodified Go `net/http.Server`, `http.Client`, and custom TCP protocols inside `homun.SyncTest` using `sim.NewTransport(sim.TransportConfig{...})`:

- Layered directly over `tr.Network()` (`*sim.Network[sim.Segment]`): every `SYN`/`SYNACK`/`DATA`/`ACK`/`FIN`/`RST` frame flows through quiescent sealing, `sim.Actions`, `AttachTrace`, and `homun ui`.
- `tr.Listen(node, port)` returns a `net.Listener` (`*sim.Listener`); `tr.DialContext(ctx, from, to, port)` returns a `net.Conn` (`*sim.Conn` with `CloseRead`/`CloseWrite` half-close, out-of-order/duplicate byte-stream reassembly, and virtual-time `SetDeadline`/`SetReadDeadline`/`SetWriteDeadline`); `tr.Dialer(from)` plugs directly into `http.Transport.DialContext`.
- Options: `MaxSegmentSize` (chunk writes to exercise partial reads), `RetransmitInterval` (>0 enables ACK + per-segment virtual-time retransmission with TCP `FIN_WAIT_1` linger), `ResetConn`/`ResetNodeConns` (TCP RST injection), `ActiveConns()`.
- `OnCrash` tears down local listeners/connections with `sim.ErrNodeCrashed` BEFORE invoking user `OnCrash` so `http.Server.Serve` goroutines exit cleanly. Note that `http.Server.Close()` does not wait for in-flight handler goroutines — track and join handlers before calling `sim.Disk.PowerLoss`, stagger concurrent per-request timeouts on the same `(from, to)` link to avoid `synctest` timer ties, and close idle HTTP connections (`httpTr.CloseIdleConnections()`), `srv.Close()`, and `tr.Close()` in `CloseSUT`. See `examples/e2e/dst_http_transport_e2e_test.go`.

## 7. Per-Node Virtual Clocks (`sim.Clock` & `sim.ClockActions`)

Simulate clock skew, drift rates, and NTP step jumps across cluster nodes inside a single `homun.SyncTest` bubble using `sim.NewClock(sim.ClockConfig{Nodes, BaseTime, InitialOffsets, InitialRates})`:

- Each node handle `nc := clk.Node(id)` provides dual clocks: `nc.Now()` (wall clock with hidden monotonic reading stripped so `JumpWall` affects wall comparisons), `nc.Mono()` / `nc.SinceMono(start)` (monotonic clock immune to `JumpWall`), and rate-aware `nc.NewTimer(d)` / `nc.After(d)` / `nc.Sleep(d)` / `nc.SleepContext(ctx, d)`.
- Driver faults (sequential on the bubble root goroutine): `clk.SetRate(id, rate)` (`[0.1, 10.0]`, re-arms active timers), `clk.JumpWall(id, delta)` (forward/backward NTP jump), `clk.JumpMono(id, delta)` (forward jump firing newly due timers), `clk.ResetNode(id)`, `clk.ResetAll()`, and `sim.ClockActions(getClock, sim.DefaultClockFaultConfig(nodes, jumpStep))`.
- Always call `clk.Close()` in `CloseSUT`. See `examples/e2e/dst_clock_lease_e2e_test.go`.

## 8. Backend HTTP & SQL Chaos Adapters (`github.com/ironpark/homun/chaos`)

100%-stdlib deterministic fault-injection wrappers for everyday Go web/DB services (mutex-guarded pre-drawn fault schedules — never holds `*homun.Source`, safe under concurrent requests and `WithWorkers(n > 1)`, zero-tape minimal = `FaultNone`):

- **HTTP (`chaos.HTTPController`)**: `ctrl := chaos.NewHTTPController(schedule...)` + `client := &http.Client{Transport: ctrl.Wrap(base)}` (forwards `CloseIdleConnections`; or stateful `chaos.HTTPFaultAction`). Faults (`chaos.GenHTTPFault`): `HTTPFaultNone`, `HTTPFaultStatus` (429/500/502/503/504 + `Retry-After`; empty body on `HEAD`/1xx/204/304), `HTTPFaultConnReset`, `HTTPFaultTimeout`, `HTTPFaultTruncatedBody` (`io.ErrUnexpectedEOF`, bounded drain on `Close`), `HTTPFaultAmbiguousCommit` (executes real upstream request, bounded-drains & closes `resp.Body`, then returns `ErrHTTPAmbiguousCommit` to test idempotency keys). Always closes `req.Body` on synthetic faults.
- **SQL (`chaos.SQLController`)**: `ctrl := chaos.NewSQLController(cfg, schedule...)` + `db := sql.OpenDB(ctrl.WrapConnector(conn))` or `ctrl.WrapDriver(drv, dsn)` (zero global `sql.Register` pollution; preserves `NamedValueChecker` delegation; or stateful `chaos.SQLFaultAction`). Faults (`chaos.GenSQLFault`): `SQLFaultNone`, `SQLFaultBadConn` (`driver.ErrBadConn` + pool eviction), `SQLFaultSerialization` (default `SQLSTATE 40001`), `SQLFaultQueryTimeout`, `SQLFaultAmbiguousCommit` (commits underlying `driver.Tx` returning `driver.ErrBadConn`, or executes autocommit `Exec` returning `chaos.ErrSQLAmbiguousCommit` with connection poisoning so `database/sql` does not silently retry; never head-of-line blocks `Query` faults).

> For zero-leak stdlib overlay injection (`homun test -inject=os,time,net,rand,sched`), goroutine-heritable multi-node `sim.WithNode`, and deterministic controlled concurrency (`github.com/ironpark/homun/sched`), see [sched-inject.md](sched-inject.md).
