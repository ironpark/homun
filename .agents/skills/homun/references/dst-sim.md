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
