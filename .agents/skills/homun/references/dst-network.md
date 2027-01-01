# homun Network & TCP/HTTP DST (`sim.Network`, `sim.Transport`)

Combine Go 1.27 `testing/synctest` virtual time (`homun.SyncTest`) + sequential `stateful.Property` + `sim.Network[Msg]` + `sim.Actions` to test distributed protocols (heartbeats, leases, elections, partitions, delays, drops, duplicates, crash/restart) in milliseconds with deterministic shrinking and strict `homun.Replay`.

## 1. End-to-End `sim.Network` Pattern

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

1. **Bubble-only & single-driver**: `sim.New` panics outside `homun.SyncTest` / `testing/synctest.Test`. Driver methods (`Settle`, `Advance`, `Deliver`, `DeliverDue`, `DeliverAll`, `Pump`, `PumpFiltered`, `Drop`, `Duplicate`, `Cut`, `Heal`, `Partition`, `Isolate`, `HealAll`, `SetDelay`, `ClearDelays`, `Crash`, `Restart`) must run sequentially on the bubble root goroutine — **never combine `sim.Network` with `stateful.RunParallel`**.
2. **Quiescent sealing & network draining**: `Send` / `Endpoint.Send` buffer messages with per-link `LinkSeq`; `Settle()` / `Advance(d)` wait for bubble quiescence and sort same-timestamp sends by `(SentAt, fromIdx, toIdx, LinkSeq)` before assigning global `Envelope.ID`s. Keep one event-loop goroutine per node and call `net.Settle()` at the end of `NewSUT` and after client actions that enqueue messages.
   - `net.DeliverAll(maxSteps)` settles and drains all currently deliverable envelopes (including cascades, default `1000` when `maxSteps <= 0`).
   - `net.Pump(maxSteps, idleStep, until)` / `net.PumpFiltered(maxSteps, idleStep, allow, until)` settle and deliver due envelopes (or only those matching `allow`, leaving others pending), advancing virtual time by `idleStep` when idle until `until()` returns true, `maxSteps` is hit, or — when `until == nil` — stopping early once no future-ready pending envelopes remain.
   - `sim.HealAndConverge(net, sim.ConvergeConfig{Step, MaxSteps, DeliverLimit, KeepPartitions, KeepDelays, RestartCrashed, RestartNodes, Tick, Check})` heals faults (optionally keeping partitions/delays or restarting crashed nodes deterministically) and pumps virtual time + delivery until `Check()` returns `nil` or `MaxSteps` expires (wrapping `Check()`'s last error and any `homun.WithFailureID` tag). Ideal inside `stateful.Config.Final` for distributed liveness / leader-election / anti-entropy convergence checks.
3. **Node incarnation safety**: Call `ep := net.Endpoint(id)` on each boot/restart so `Crash(id)` invalidates stale goroutines.
4. **Payload isolation**: Always supply `Config.Clone` when `M` contains slices, maps, or pointers.
5. **`-race` & timer hygiene**: Protect node state read by `CheckInvariant` with a short `sync.Mutex` (never held across channel waits or `time.Sleep`); stagger intra-node timers to avoid same-instant ties; avoid `time.After(0)` spin loops; stop and join all node goroutines in `OnCrash` and `CloseSUT`.
6. **Async client operations**: Do not return `ObserveIndeterminate` directly from sequential `stateful.Run` — route through [dst-history-chaos.md](dst-history-chaos.md).

## 3. Visual Trace Debugging (`HOMUN_TRACE_JSON` & `homun ui`)

- Call `c.net.AttachTrace(t, "Title")` once per iteration (formatting is deferred until the final shrunk failure).
- Export and inspect:
  ```bash
  HOMUN_TRACE_JSON=/tmp/dst.json HOMUN_HTML_TIMELINE=/tmp go test -run '^TestMyDST$' ./...
  homun ui /tmp/dst.json
  ```

## 4. Zero-Socket Streaming HTTP (`sim.NewPipeHTTP`) & Deterministic TCP/HTTP (`sim.Transport`)

### In-Process Streaming HTTP without TCP (`sim.NewPipeHTTP`)
When you need real streaming HTTP (`http.Flusher`, SSE, ConnectRPC/gRPC-style streams, request cancellation) inside `homun.SyncTest` **without** simulated TCP packets or OS sockets, use `p := sim.NewPipeHTTP(handler)`:
- Implements `http.RoundTripper` over `io.Pipe` (`p.RoundTrip(req)` / `p.Client()`) — unblocks as soon as headers, first body byte, `Flush()`, or handler return occurs.
- Automatically suppresses response bodies on `HEAD` requests, cancels the handler's `req.Context()` when `resp.Body.Close()` is called, and tracks every in-flight handler goroutine (`p.Wait()`, `defer p.Close()` for bubble-safe teardown).

### Deterministic TCP / `net/http` Transport (`sim.Transport`)
Run unmodified Go `net/http.Server`, `http.Client`, and custom TCP protocols inside `homun.SyncTest` using `sim.NewTransport(sim.TransportConfig{...})`:
- Layered directly over `tr.Network()` (`*sim.Network[sim.Segment]`): `SYN`/`SYNACK`/`DATA`/`ACK`/`FIN`/`RST` frames flow through quiescent sealing, `sim.Actions`, `AttachTrace`, and `homun ui`.
- `tr.Listen(node, port)` returns `*sim.Listener` (`net.Listener`); `tr.DialContext(ctx, from, to, port)` returns `*sim.Conn` (`net.Conn` with half-close, out-of-order/duplicate reassembly, and virtual-time deadlines); `tr.Dialer(from)` plugs into `http.Transport.DialContext`.
- **Managed HTTP fixtures**:
  - `fix, err := tr.ServeHTTP(node, port, handler)` starts an `*http.Server` on `(node, port)` (ephemeral port when `port == 0`) and returns `*sim.HTTPServerFixture` (`Server`, `Listener`, `Addr`). `fix.Close()` cancels request contexts, closes `Server`/`Listener`, resets/aborts **only connections owned by this server fixture** (leaving other servers and outbound client connections on the same node untouched), and joins `Serve` and all in-flight handlers cleanly.
  - `client := tr.HTTPClient(from, timeout)` builds a keep-alive `*http.Client` dialed from `from` over `tr` (call `client.CloseIdleConnections()` or `tr.Close()` before exiting the bubble).
- Options: `MaxSegmentSize`, `RetransmitInterval` (>0 enables ACK + retransmission with `FIN_WAIT_1` linger), `ResetConn`/`ResetNodeConns`, `ActiveConns()`.
- **HTTP timeout/retry/idempotency tip**: Set `sim.TransportConfig{RetransmitInterval: 0}` when testing application-level HTTP timeout, retry, or idempotency logic so dropped packets actually surface as request timeouts/errors instead of being masked by TCP-level retransmission.
- `OnCrash` tears down local listeners/connections with `sim.ErrNodeCrashed` before invoking user `OnCrash`. Track and join in-flight HTTP handlers (or use `tr.ServeHTTP` + `fix.Close()`) before `sim.Disk.PowerLoss`, stagger concurrent per-request timeouts on the same link, and close idle HTTP connections, `fix.Close()`/`srv.Close()`, and `tr.Close()` in `CloseSUT`. See `examples/e2e/dst_http_transport_e2e_test.go`.
