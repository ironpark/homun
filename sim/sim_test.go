package sim_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

func TestNewOutsideBubblePanics(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected sim.New outside synctest bubble to panic")
		}
		if msg, ok := r.(string); !ok || !strings.Contains(msg, "must be called inside") {
			t.Fatalf("unexpected panic: %#v", r)
		}
	}()
	_ = sim.New(sim.Config[int]{
		Nodes:   []sim.NodeID{"n0"},
		Deliver: func(sim.Envelope[int]) {},
	})
}

func TestQuiescentSealingDeterminismUnderSameTimestampTimers(t *testing.T) {
	// Regression for Go 1.27 runtime/time.go same-timestamp timer shuffling:
	// 3 node goroutines wake on the exact same 200ms ticker for 5 ticks and broadcast to peers.
	// Quiescent sealing must yield byte-for-byte identical Envelope IDs, delivery order,
	// and FormatTrace() across 50 independent synctest bubbles under -race.
	runDeterministic := func(t *testing.T) string {
		var out string
		synctest.Test(t, func(st *testing.T) {
			nodes := []sim.NodeID{"n0", "n1", "n2"}
			var (
				mu        sync.Mutex
				delivered []string
			)
			net := sim.New(sim.Config[string]{
				Nodes: nodes,
				Deliver: func(env sim.Envelope[string]) {
					mu.Lock()
					delivered = append(delivered, fmt.Sprintf("#%d:%s->%s:%s", env.ID, env.From, env.To, env.Payload))
					mu.Unlock()
				},
			})

			stop := make(chan struct{})
			var wg sync.WaitGroup
			for _, id := range nodes {
				ep := net.Endpoint(id)
				wg.Go(func() {
					tk := time.NewTicker(200 * time.Millisecond)
					defer tk.Stop()
					tick := 0
					for {
						select {
						case <-stop:
							return
						case <-tk.C:
							tick++
							for _, peer := range nodes {
								if peer != id {
									ep.Send(peer, fmt.Sprintf("hb-%s-%d", id, tick))
								}
							}
						}
					}
				})
			}
			defer func() {
				close(stop)
				wg.Wait()
			}()

			net.Settle()
			for range 5 {
				net.Advance(200 * time.Millisecond)
				_, _ = net.DeliverDue(32)
			}
			out = net.FormatTrace() + "\n---\n" + strings.Join(delivered, "\n")
		})
		return out
	}

	baseline := runDeterministic(t)
	if !strings.Contains(baseline, "DELIVER") || !strings.Contains(baseline, "ADVANCE") {
		t.Fatalf("unexpected empty trace:\n%s", baseline)
	}
	for i := range 50 {
		got := runDeterministic(t)
		if got != baseline {
			t.Fatalf("non-deterministic trace on run %d:\n--- baseline ---\n%s\n--- got ---\n%s", i, baseline, got)
		}
	}
}

func TestFaultSemanticsCutDelayDuplicateCrashRestartAndEndpoint(t *testing.T) {
	synctest.Test(t, func(st *testing.T) {
		nodes := []sim.NodeID{"n0", "n1", "n2"}
		var (
			got         []sim.Envelope[[]byte]
			crashedLog  []sim.NodeID
			restarted   []sim.NodeID
			reentrantOK bool
		)
		var net *sim.Network[[]byte]
		net = sim.New(sim.Config[[]byte]{
			Nodes: nodes,
			Clone: slices.Clone[[]byte],
			Deliver: func(env sim.Envelope[[]byte]) {
				got = append(got, env)
				// Mutating delivered payload must not corrupt duplicates or returned snapshots.
				if len(env.Payload) > 0 {
					env.Payload[0] = 'X'
				}
				// Re-entrant Send from Deliver callback must be safe.
				if env.From == "n0" && env.To == "n1" && !reentrantOK {
					reentrantOK = net.Send("n1", "n0", []byte("ack"))
				}
			},
			OnCrash:   func(id sim.NodeID) { crashedLog = append(crashedLog, id) },
			OnRestart: func(id sim.NodeID) { restarted = append(restarted, id) },
		})

		ep0 := net.Endpoint("n0")
		ep1 := net.Endpoint("n1")
		if ep0.ID() != "n0" {
			t.Fatalf("expected endpoint ID n0, got %q", ep0.ID())
		}

		// 1. Pre-cut message stays pending during Cut, becomes deliverable on Heal;
		//    in-cut send drops immediately as DROP_CUT.
		payload := []byte("hello")
		if !ep0.Send("n1", payload) {
			t.Fatal("expected initial Send to succeed")
		}
		payload[0] = 'Z' // Caller mutation after Send must not corrupt buffered payload.
		net.Settle()

		net.Cut("n0", "n1")
		if !net.IsCut("n0", "n1") || net.IsCut("n1", "n0") {
			t.Fatal("expected asymmetric Cut n0->n1 only")
		}
		if ep0.Send("n1", []byte("during-cut")) {
			t.Fatal("expected send during active Cut to return false")
		}
		if len(net.Deliverable()) != 0 {
			t.Fatalf("expected 0 deliverable while cut, got %d", len(net.Deliverable()))
		}
		if len(net.Pending()) != 1 {
			t.Fatalf("expected pre-cut message to remain pending, got %d", len(net.Pending()))
		}

		// Duplicate pre-cut message while still pending.
		orig := net.Pending()[0]
		dup, ok := net.Duplicate(orig.ID)
		if !ok || dup.DupOf != orig.ID || dup.Copy != 1 || string(dup.Payload) != "hello" {
			t.Fatalf("unexpected duplicate envelope: ok=%v env=%+v", ok, dup)
		}

		// Heal restores both original and duplicate.
		net.Heal("n0", "n1")
		if len(net.Deliverable()) != 2 {
			t.Fatalf("expected 2 deliverable after Heal, got %d", len(net.Deliverable()))
		}

		// Deliver original (triggers re-entrant ack n1->n0) and verify duplicate payload untouched!
		deliv, ok := net.Deliver(orig.ID)
		if !ok || string(deliv.Payload) != "hello" {
			t.Fatalf("expected untouched returned payload 'hello', got ok=%v payload=%q", ok, string(deliv.Payload))
		}
		if !reentrantOK {
			t.Fatal("expected re-entrant Send from Deliver callback to succeed")
		}
		delivDup, ok := net.Deliver(dup.ID)
		if !ok || string(delivDup.Payload) != "hello" {
			t.Fatalf("expected untouched duplicate payload 'hello', got ok=%v payload=%q", ok, string(delivDup.Payload))
		}

		// 2. Delay defers delivery until Advance crosses ReadyAt; ClearDelays resets.
		net.SetDelay("n0", "n2", 500*time.Millisecond)
		if net.Delay("n0", "n2") != 500*time.Millisecond {
			t.Fatalf("unexpected delay: %v", net.Delay("n0", "n2"))
		}
		if !ep0.Send("n2", []byte("delayed")) {
			t.Fatal("expected delayed send to enqueue")
		}
		net.Settle()
		if len(net.DeliverableOnLink("n0", "n2")) != 0 {
			t.Fatal("expected delayed message not deliverable before Advance")
		}
		net.Advance(499 * time.Millisecond)
		if len(net.DeliverableOnLink("n0", "n2")) != 0 {
			t.Fatal("expected delayed message not deliverable at 499ms")
		}
		net.Advance(1 * time.Millisecond)
		if len(net.DeliverableOnLink("n0", "n2")) != 1 {
			t.Fatal("expected delayed message deliverable at 500ms")
		}
		if n, more := net.DeliverDue(1); n != 1 || !more {
			t.Fatalf("expected DeliverDue(1) -> (1, true) with pending ack remaining, got (%d, %v)", n, more)
		}
		net.ClearDelays()
		if net.Delay("n0", "n2") != 0 {
			t.Fatalf("expected delay cleared, got %v", net.Delay("n0", "n2"))
		}

		// Explicit Drop removes pending envelope cleanly.
		rem := net.Pending()
		if len(rem) == 0 {
			t.Fatal("expected remaining pending ack to drop")
		}
		if dropped, ok := net.Drop(rem[0].ID); !ok || dropped.ID != rem[0].ID {
			t.Fatalf("Drop failed: ok=%v env=%+v", ok, dropped)
		}

		// 3. Partition / Isolate / HealAll symmetry.
		net.Isolate("n2")
		if !net.IsCut("n2", "n0") || !net.IsCut("n0", "n2") || !net.IsCut("n2", "n1") || !net.IsCut("n1", "n2") || net.IsCut("n0", "n1") {
			t.Fatal("unexpected Isolate(n2) link cut state")
		}
		net.HealAll()
		for _, lk := range net.Links() {
			if net.IsCut(lk[0], lk[1]) {
				t.Fatalf("expected HealAll to clear cut %v", lk)
			}
		}

		// 4. Crash drops pending TO crashed node, keeps pending FROM crashed node, and invalidates old Endpoint.
		_ = ep1.Send("n2", []byte("ghost-from-n1"))
		_ = ep0.Send("n1", []byte("to-crashed-n1"))
		net.Settle()

		net.Crash("n1")
		if !net.IsCrashed("n1") || net.CrashedCount() != 1 {
			t.Fatal("expected n1 crashed")
		}
		if len(net.PendingOnLink("n0", "n1")) != 0 {
			t.Fatal("expected pending messages TO crashed n1 to be dropped")
		}
		if len(net.PendingOnLink("n1", "n2")) != 1 {
			t.Fatal("expected already-sent message FROM crashed n1 to remain in flight")
		}
		net.Restart("n1")
		if ep1.Send("n2", []byte("stale-incarnation")) {
			t.Fatal("expected old pre-crash Endpoint(n1) to be invalidated after Crash+Restart")
		}
		ep1Fresh := net.Endpoint("n1")
		if !ep1Fresh.Send("n2", []byte("fresh-incarnation")) {
			t.Fatal("expected fresh post-restart Endpoint(n1) to succeed")
		}
		net.Settle()

		if len(crashedLog) != 1 || crashedLog[0] != "n1" || len(restarted) != 1 || restarted[0] != "n1" {
			t.Fatalf("unexpected lifecycle hooks: crashed=%v restarted=%v", crashedLog, restarted)
		}

		trace := net.FormatTrace()
		for _, want := range []string{"SEND", "DELIVER", "DROP", "DUP", "CUT", "HEAL", "DROP_CUT", "DELAY", "ADVANCE", "CRASH", "RESTART", "DROP_CRASH"} {
			if !strings.Contains(trace, want) {
				t.Fatalf("FormatTrace missing %q:\n%s", want, trace)
			}
		}
		if strings.Contains(trace, "0x") {
			t.Fatalf("FormatTrace leaked raw pointer address:\n%s", trace)
		}
	})
}

func TestDriverReentrantCallPanicsCleanly(t *testing.T) {
	synctest.Test(t, func(st *testing.T) {
		var net *sim.Network[int]
		var panicMsg string
		net = sim.New(sim.Config[int]{
			Nodes: []sim.NodeID{"n0", "n1"},
			Deliver: func(sim.Envelope[int]) {
				defer func() {
					if r := recover(); r != nil {
						panicMsg = fmt.Sprint(r)
					}
				}()
				net.Advance(time.Millisecond)
			},
		})
		net.Send("n0", "n1", 1)
		net.Settle()
		_, _ = net.DeliverDue(1)
		if !strings.Contains(panicMsg, "concurrent or re-entrant driver call") {
			t.Fatalf("expected clear re-entrant driver call panic, got %q", panicMsg)
		}
	})
}

func TestActionsIntegrationAndTraceDeterminism(t *testing.T) {
	nodes := []sim.NodeID{"n0", "n1", "n2"}

	type miniSUT struct {
		net  *sim.Network[string]
		stop chan struct{}
		wg   sync.WaitGroup
	}

	passCfg := stateful.Config[*miniSUT, struct{}]{
		MaxSteps: 25,
		NewSUT: func() *miniSUT {
			s := &miniSUT{stop: make(chan struct{})}
			s.net = sim.New(sim.Config[string]{
				Nodes:   nodes,
				Deliver: func(sim.Envelope[string]) {},
			})
			ep0 := s.net.Endpoint("n0")
			s.wg.Go(func() {
				tk := time.NewTicker(100 * time.Millisecond)
				defer tk.Stop()
				for {
					select {
					case <-s.stop:
						return
					case <-tk.C:
						ep0.Send("n1", "hb")
						ep0.Send("n2", "hb")
					}
				}
			})
			s.net.Settle()
			return s
		},
		CloseSUT: func(s *miniSUT) {
			close(s.stop)
			s.wg.Wait()
		},
		NewModel: func() struct{} { return struct{}{} },
		Actions:  sim.Actions[*miniSUT, struct{}, string](func(s *miniSUT) *sim.Network[string] { return s.net }, sim.DefaultFaultConfig(nodes, 100*time.Millisecond)),
	}
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, stateful.Property(passCfg))
	}, homun.WithChecks(20), homun.WithSeed(7), homun.WithNoCache())

	// Verify exact trace determinism across two independent runs with identical Choice-Tape draws.
	runFixedScript := func() string {
		var tr string
		homun.Check(t, func(ht *homun.T) {
			homun.SyncTest(ht, func(ht *homun.T) {
				s := &miniSUT{stop: make(chan struct{})}
				s.net = sim.New(sim.Config[string]{
					Nodes:   nodes,
					Deliver: func(sim.Envelope[string]) {},
				})
				for i, id := range nodes {
					ep := s.net.Endpoint(id)
					peer := nodes[(i+1)%len(nodes)]
					s.wg.Go(func() {
						tk := time.NewTicker(100 * time.Millisecond)
						defer tk.Stop()
						for {
							select {
							case <-s.stop:
								return
							case <-tk.C:
								ep.Send(peer, "tick")
							}
						}
					})
				}
				ht.Cleanup(func() {
					close(s.stop)
					s.wg.Wait()
				})
				s.net.Settle()
				for range 4 {
					ticks := ht.Draw("ticks", gen.IntRange(1, 3))
					s.net.Advance(time.Duration(ticks) * 100 * time.Millisecond)
					_, _ = s.net.DeliverDue(8)
				}
				tr = s.net.FormatTrace()
			})
		}, homun.WithChecks(1), homun.WithSeed(42), homun.WithNoCache())
		return tr
	}
	trace1 := runFixedScript()
	trace2 := runFixedScript()
	if trace1 != trace2 || !strings.Contains(trace1, "DELIVER") {
		t.Fatalf("expected identical traces for same seed:\n--- 1 ---\n%s\n--- 2 ---\n%s", trace1, trace2)
	}
}

func TestTraceRingCapAndValidationPanics(t *testing.T) {
	synctest.Test(t, func(st *testing.T) {
		net := sim.New(sim.Config[int]{
			Nodes:          []sim.NodeID{"n0", "n1"},
			Deliver:        func(sim.Envelope[int]) {},
			MaxPending:     2,
			MaxTraceEvents: 4,
		})
		for i := range 5 {
			net.Send("n0", "n1", i)
		}
		net.Settle()
		stStats := net.Stats()
		if stStats.Sent != 2 || stStats.DroppedFull != 3 {
			t.Fatalf("expected Sent=2 DroppedFull=3 under MaxPending=2, got %+v", stStats)
		}
		trace := net.FormatTrace()
		if !strings.Contains(trace, "trace events omitted") || !strings.Contains(trace, "DROP_FULL") {
			t.Fatalf("expected ring omission header and DROP_FULL in trace:\n%s", trace)
		}
		if !strings.Contains(trace, "n0->n1#3") {
			t.Fatalf("expected LinkSeq on DROP_FULL trace event:\n%s", trace)
		}
		events := net.Trace()
		if len(events) != 4 {
			t.Fatalf("expected MaxTraceEvents=4 retained, got %d", len(events))
		}
		// Ring buffer wraparound must retain the latest 4 events in chronological LinkSeq order (#2..#5).
		for i, wantSeq := range []uint64{2, 3, 4, 5} {
			if events[i].LinkSeq != wantSeq {
				t.Fatalf("ring event[%d] expected LinkSeq=%d, got %+v", i, wantSeq, events[i])
			}
		}

		// Burst exceeding MaxPending + MaxTraceEvents on a single link must retain the LATEST tail (#9, #10).
		burst := sim.New(sim.Config[int]{
			Nodes:          []sim.NodeID{"a", "b"},
			Deliver:        func(sim.Envelope[int]) {},
			MaxPending:     1,
			MaxTraceEvents: 2,
		})
		for i := range 10 {
			burst.Send("a", "b", i)
		}
		burst.Settle()
		bEvents := burst.Trace()
		if len(bEvents) != 2 || bEvents[0].LinkSeq != 9 || bEvents[1].LinkSeq != 10 {
			t.Fatalf("expected burst trace to retain latest tail #9,#10, got %+v", bEvents)
		}
		if bFmt := burst.FormatTrace(); !strings.Contains(bFmt, "(8 trace events omitted)") {
			t.Fatalf("expected 8 omitted trace events in burst header, got:\n%s", bFmt)
		}

		// Same-timestamp LinkSeq=0 DROP_CUT events must preserve insertion order ("9" before "10"),
		// not lexicographic Detail order ("10" before "9").
		cutOrd := sim.New(sim.Config[string]{
			Nodes:          []sim.NodeID{"a", "b"},
			Deliver:        func(sim.Envelope[string]) {},
			MaxTraceEvents: 8,
		})
		cutOrd.Cut("a", "b")
		cutOrd.Send("a", "b", "9")
		cutOrd.Send("a", "b", "10")
		cutOrd.Settle()
		trCut := cutOrd.Trace()
		if len(trCut) != 3 || trCut[1].Detail != `"9"` || trCut[2].Detail != `"10"` {
			t.Fatalf("expected same-timestamp DROP_CUT insertion order \"9\" then \"10\", got %+v", trCut)
		}
		rawJSON, err := cutOrd.MarshalTraceJSON()
		if err != nil {
			t.Fatalf("MarshalTraceJSON failed: %v", err)
		}
		if !strings.Contains(string(rawJSON), `"kind": "dst"`) || !strings.Contains(string(rawJSON), `"DROP_CUT"`) {
			t.Fatalf("unexpected MarshalTraceJSON output:\n%s", rawJSON)
		}
		htmlOut := cutOrd.FormatHTMLTrace(`<script>alert(1)</script>`, `<b>bad</b>`, "v1:deadbeef:1:0000000000000000:00")
		if strings.Contains(htmlOut, "<script>") || strings.Contains(htmlOut, "<b>bad</b>") {
			t.Fatalf("FormatHTMLTrace failed to escape HTML:\n%s", htmlOut)
		}
		if !strings.Contains(htmlOut, "&lt;script&gt;") || !strings.Contains(htmlOut, "DROP_CUT") || !strings.Contains(htmlOut, "HOMUN_REPLAY=v1:deadbeef") {
			t.Fatalf("FormatHTMLTrace missing expected content:\n%s", htmlOut)
		}

		// DeliverDue(0) must panic.
		mustPanic(t, "DeliverDue(0)", func() { _, _ = net.DeliverDue(0) })
		// Negative delay must panic.
		mustPanic(t, "SetDelay(-1)", func() { net.SetDelay("n0", "n1", -time.Millisecond) })
		// Unknown node must panic.
		mustPanic(t, "unknown node", func() { net.Cut("n0", "nope") })
	})

	// Actions validation panics.
	getNet := func(n *sim.Network[int]) *sim.Network[int] { return n }
	mustPanic(t, "nil getNet", func() { sim.Actions[*sim.Network[int], struct{}, int](nil, sim.FaultConfig{}) })
	mustPanic(t, "negative weight", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{DeliverDueWeight: -1})
	})
	mustPanic(t, "link fault with 1 node", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{Nodes: []sim.NodeID{"n0"}, CutLinkWeight: 1})
	})
	mustPanic(t, "advance without TickStep", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{AdvanceWeight: 1})
	})
	mustPanic(t, "delay without DelayStep", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{Nodes: []sim.NodeID{"n0", "n1"}, SetDelayWeight: 1})
	})
	// Single-node DefaultFaultConfig must construct without panicking.
	singleSpecs := sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.DefaultFaultConfig([]sim.NodeID{"n0"}, 50*time.Millisecond))
	if len(singleSpecs) == 0 {
		t.Fatal("expected non-empty default actions for 1-node config")
	}

	// Negative limits and duration overflow must panic cleanly.
	mustPanic(t, "negative DeliverBatch", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{DeliverDueWeight: 1, DeliverBatch: -1})
	})
	mustPanic(t, "negative MaxTicks", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{AdvanceWeight: 1, TickStep: time.Millisecond, MaxTicks: -1})
	})
	mustPanic(t, "negative MaxLinkOrdinal", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{Nodes: []sim.NodeID{"n0", "n1"}, DeliverLinkWeight: 1, MaxLinkOrdinal: -1})
	})
	mustPanic(t, "negative MaxDelayTicks", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{Nodes: []sim.NodeID{"n0", "n1"}, SetDelayWeight: 1, DelayStep: time.Millisecond, MaxDelayTicks: -1})
	})
	mustPanic(t, "TickStep overflow", func() {
		sim.Actions[*sim.Network[int], struct{}, int](getNet, sim.FaultConfig{AdvanceWeight: 1, TickStep: time.Duration(1 << 62), MaxTicks: 4})
	})
}

func TestDuplicateChainChronologicalTraceAndNodeIDEscape(t *testing.T) {
	synctest.Test(t, func(st *testing.T) {
		// 1. Chained Duplicate(1)->#2, Duplicate(2)->#3, Duplicate(3)->#4, Duplicate(4)->#5
		//    must keep DupOf == rootID (1) and strictly monotonic Copy = 0,1,2,3,4.
		net := sim.New(sim.Config[string]{
			Nodes:   []sim.NodeID{"n0", "n1", "n2"},
			Deliver: func(sim.Envelope[string]) {},
		})
		net.Send("n0", "n1", "orig")
		net.Settle()

		prevID := net.Pending()[0].ID
		for wantCopy := uint64(1); wantCopy <= 4; wantCopy++ {
			dup, ok := net.Duplicate(prevID)
			if !ok {
				t.Fatalf("Duplicate(%d) failed at copy %d", prevID, wantCopy)
			}
			if dup.Copy != wantCopy || dup.DupOf != 1 {
				t.Fatalf("expected Copy=%d DupOf=1, got Copy=%d DupOf=%d", wantCopy, dup.Copy, dup.DupOf)
			}
			prevID = dup.ID
		}
		pend := net.Pending()
		if len(pend) != 5 {
			t.Fatalf("expected 5 pending envelopes, got %d", len(pend))
		}
		for i, e := range pend {
			if e.Copy != uint64(i) {
				t.Fatalf("pending[%d] expected Copy=%d, got %+v", i, i, e)
			}
		}

		// 2. Chronological merge in sealLocked: SEND at +1ms must precede DROP_CUT at +2ms.
		net2 := sim.New(sim.Config[string]{
			Nodes:   []sim.NodeID{"n0", "n1", "n2"},
			Deliver: func(sim.Envelope[string]) {},
		})
		net2.Cut("n0", "n2")
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(1 * time.Millisecond)
			net2.Send("n0", "n1", "at-1ms")
			time.Sleep(1 * time.Millisecond)
			net2.Send("n0", "n2", "at-2ms-cut")
		})
		net2.Advance(3 * time.Millisecond)
		wg.Wait()
		tr := net2.FormatTrace()
		sendPos := strings.Index(tr, "SEND")
		dropPos := strings.Index(tr, "DROP_CUT")
		if sendPos < 0 || dropPos < 0 || sendPos > dropPos {
			t.Fatalf("expected +1ms SEND before +2ms DROP_CUT in chronological trace:\n%s", tr)
		}

		// 3. NodeID containing newline, TAB, or ESC control chars is escaped cleanly in FormatTrace().
		net3 := sim.New(sim.Config[string]{
			Nodes:   []sim.NodeID{"n0\n\t\x1bFAKE", "n1"},
			Deliver: func(sim.Envelope[string]) {},
		})
		net3.Send("n0\n\t\x1bFAKE", "n1", "hi")
		net3.Settle()
		tr3 := net3.FormatTrace()
		if len(strings.Split(tr3, "\n")) != 1 || !strings.Contains(tr3, `n0\n\t\x1bFAKE->n1`) {
			t.Fatalf("expected escaped single-line trace for control-char NodeID, got:\n%s", tr3)
		}
	})
}

func TestConcurrentOverflowPerLinkCapDeterminism(t *testing.T) {
	// Regression: with MaxPending=1, two goroutines concurrently bursting 4 messages on
	// a->b and b->a at the exact same virtual timestamp must ALWAYS canonically retain a->b#1
	// (100/100 runs, zero arrival-order bias) while keeping drop trace memory bounded.
	for trial := range 100 {
		synctest.Test(t, func(st *testing.T) {
			net := sim.New(sim.Config[int]{
				Nodes:          []sim.NodeID{"a", "b"},
				Deliver:        func(sim.Envelope[int]) {},
				MaxPending:     1,
				MaxTraceEvents: 8,
			})
			var wg sync.WaitGroup
			wg.Go(func() {
				for i := range 4 {
					net.Send("a", "b", i)
				}
			})
			wg.Go(func() {
				for i := range 4 {
					net.Send("b", "a", i)
				}
			})
			wg.Wait()
			net.Settle()

			pend := net.Pending()
			if len(pend) != 1 || pend[0].From != "a" || pend[0].To != "b" || pend[0].LinkSeq != 1 {
				t.Fatalf("trial %d: expected canonical winner a->b#1 under MaxPending=1, got %+v", trial, pend)
			}
			stStats := net.Stats()
			if stStats.Sent != 1 || stStats.DroppedFull != 7 {
				t.Fatalf("trial %d: expected Sent=1 DroppedFull=7, got %+v", trial, stStats)
			}
			if len(net.Trace()) > 8 {
				t.Fatalf("trial %d: trace exceeded MaxTraceEvents=8: %d", trial, len(net.Trace()))
			}
		})
	}
}

func mustPanic(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("expected panic for %s", label)
		}
	}()
	fn()
}
