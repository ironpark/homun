# homun Async DST Linearizability & Backend Chaos (`stateful.History`, `homun/chaos`)

## 1. Async DST Linearizability (`stateful.History[M]` & `homun ui` Bundles)

Verify overlapping async client RPCs and indeterminate outcomes inside sequential DST (without `stateful.RunParallel`):

- Create `h := stateful.NewHistory(stateful.HistoryConfig[M]{InitModel, CloneModel, EqualModel, HashModel, MaxNodes, Now: net.Elapsed, Consistency: stateful.ConsistencyLinearizable})`.
  - `Consistency` selects `ConsistencyLinearizable` (default real-time order), `ConsistencySequential` (per-worker program order only), or `ConsistencyCausal` (per-worker program order + explicit causal `deps` edges closed transitively with cycle detection).
- Record strictly on the single DST driver goroutine (CAS-guarded):
  - `id := h.Call(client, desc, ifLost)` or `h.CallWithDeps(client, desc, ifLost, deps...)` (`ifLost == nil` for read-only calls whose lost replies are omitted from DFS with remapped indices and transitive dep bridging).
  - `h.Return(id, stateful.Observe(desc, step))` (pass `Observe[M](desc, nil)` for proven no-op rejections; `ObserveIndeterminate` keeps it open).
  - `h.Record(client, obs)` or `h.RecordWithDeps(client, obs, deps...)` for synchronous calls (including `ObserveIndeterminate` on `ErrPowerLoss`).
  - Never return `ObserveIndeterminate` directly from sequential `Action.Invoke` (it discards the iteration); route ambiguity through `History` and return a plain `Observe`.
- Verify once at quiescence in `stateful.Config.Final = func(t *homun.T, sut S, m M) { sut.net.Settle(); sut.h.Check(t, nil) }` (draws zero choices; rejected in `ParallelConfig`).
- Keyed trace sections (`net.AttachTrace`, `disk.AttachTrace`, `h.Check`/`h.AttachTrace`, `sched.Run`) compose automatically into a single `homun.trace.v1` `kind: "bundle"` JSON viewable across all 5 `homun ui` tabs (`Ctrl+1..5`: DST, Linearize, Corpus, Disk, Concurrency) with bidirectional virtual-time cross-linking when `Now: net.Elapsed` is set. See `examples/e2e/dst_linearize_bundle_e2e_test.go`.

## 2. Backend HTTP, SQL & Generic Chaos Adapters (`github.com/ironpark/homun/chaos`)

100%-stdlib deterministic fault-injection wrappers for everyday Go web/DB services and custom domain interfaces (mutex-guarded pre-drawn fault schedules — never holds `*homun.Source`, safe under concurrent requests and `WithWorkers(n > 1)`, zero-tape minimal = zero-value no-fault):

- **Generic Domain Controller (`chaos.Controller[F]`)**: For custom domain interfaces (gRPC, Redis, S3, message queues, payment gateways) where the zero value of `F` (`comparable`) means no fault (zero value of `Controller[F]` is also ready to use):
  - Construct with `ctrl := chaos.NewController[MyFault](schedule...)`; manage mutex-guarded FIFO queues via `Arm(faults...)` (append to global queue), `ArmFor(op, faults...)` (append to `op`'s dedicated queue), `SetSchedule(faults...)` (replace global queue), `Next()` / `NextFor(op)` (pop `op` queue then fallback to global queue, or zero `F` when empty), `Clear()` (clear queues, keep counters), and `Stats()` (`Total`, `Injected`, `Pending`, `ByFault`).
  - Integrate into stateful models via `chaos.FaultAction[S, M, F](name, weight, getCtrl, faultGen)` so Choice-Tape shrinking drops unneeded injected faults toward zero.
- **HTTP (`chaos.HTTPController`)**: `ctrl := chaos.NewHTTPController(schedule...)` + `client := &http.Client{Transport: ctrl.Wrap(base)}` (forwards `CloseIdleConnections`; or stateful `chaos.HTTPFaultAction`).
  - Faults (`chaos.GenHTTPFault`): `HTTPFaultNone`, `HTTPFaultStatus` (429/500/502/503/504 + `Retry-After`; empty body on `HEAD`/1xx/204/304), `HTTPFaultConnReset`, `HTTPFaultTimeout`, `HTTPFaultTruncatedBody` (`io.ErrUnexpectedEOF`, bounded drain on `Close`), `HTTPFaultAmbiguousCommit` (executes real upstream request, bounded-drains & closes `resp.Body`, then returns `ErrHTTPAmbiguousCommit` to test idempotency keys). Always closes `req.Body` on synthetic faults.
- **SQL (`chaos.SQLController`)**: `ctrl := chaos.NewSQLController(cfg, schedule...)` + `db := sql.OpenDB(ctrl.WrapConnector(conn))` or `ctrl.WrapDriver(drv, dsn)` (zero global `sql.Register` pollution; preserves `NamedValueChecker` delegation; or stateful `chaos.SQLFaultAction`).
  - Faults (`chaos.GenSQLFault`): `SQLFaultNone`, `SQLFaultBadConn` (`driver.ErrBadConn` + pool eviction), `SQLFaultSerialization` (default `SQLSTATE 40001`), `SQLFaultQueryTimeout`, `SQLFaultAmbiguousCommit` (commits underlying `driver.Tx` returning `driver.ErrBadConn`, or executes autocommit `Exec` returning `chaos.ErrSQLAmbiguousCommit` with connection poisoning so `database/sql` does not silently retry; never head-of-line blocks `Query` faults).
