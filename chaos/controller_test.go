package chaos_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/chaos"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type rpcFault uint8

const (
	rpcFaultNone rpcFault = iota
	rpcFaultUnavailable
	rpcFaultTimeout
	rpcFaultAmbiguousCommit
)

func (f rpcFault) String() string {
	switch f {
	case rpcFaultNone:
		return "none"
	case rpcFaultUnavailable:
		return "unavailable"
	case rpcFaultTimeout:
		return "timeout"
	case rpcFaultAmbiguousCommit:
		return "ambiguous_commit"
	default:
		return fmt.Sprintf("rpcFault(%d)", uint8(f))
	}
}

func genRPCFault() homun.Gen[rpcFault] {
	kinds := []rpcFault{
		rpcFaultNone,
		rpcFaultUnavailable,
		rpcFaultTimeout,
		rpcFaultAmbiguousCommit,
	}
	weights := []int{5, 2, 2, 2}
	return homun.Custom(func(s *homun.Source) rpcFault {
		return kinds[s.DrawWeighted(weights)]
	})
}

func TestController_ZeroValue(t *testing.T) {
	var c chaos.Controller[rpcFault]

	st := c.Stats()
	if st.Total != 0 || st.Injected != 0 || st.Pending != 0 {
		t.Fatalf("zero-value initial stats = %+v, want all zeroes", st)
	}
	if st.ByFault == nil || len(st.ByFault) != 0 {
		t.Fatalf("zero-value initial ByFault = %#v, want non-nil empty map", st.ByFault)
	}

	// Next and NextFor on an empty zero-value controller return zero F and record stats.
	if got := c.Next(); got != rpcFaultNone {
		t.Fatalf("Next() = %v, want %v", got, rpcFaultNone)
	}
	if got := c.NextFor("Get"); got != rpcFaultNone {
		t.Fatalf("NextFor(Get) = %v, want %v", got, rpcFaultNone)
	}
	if got := c.NextFor(""); got != rpcFaultNone {
		t.Fatalf("NextFor(\"\") = %v, want %v", got, rpcFaultNone)
	}

	st = c.Stats()
	if st.Total != 3 || st.Injected != 0 || st.Pending != 0 || st.ByFault[rpcFaultNone] != 3 {
		t.Fatalf("unexpected stats after empty pops: %+v", st)
	}

	// Arm, ArmFor, SetSchedule, Clear all work on zero-value controller.
	c.Arm(rpcFaultUnavailable)
	c.ArmFor("Put", rpcFaultTimeout)
	if st := c.Stats(); st.Pending != 2 {
		t.Fatalf("Pending = %d, want 2", st.Pending)
	}
	if got := c.NextFor("Put"); got != rpcFaultTimeout {
		t.Fatalf("NextFor(Put) = %v, want %v", got, rpcFaultTimeout)
	}
	if got := c.Next(); got != rpcFaultUnavailable {
		t.Fatalf("Next() = %v, want %v", got, rpcFaultUnavailable)
	}
	c.SetSchedule(rpcFaultAmbiguousCommit)
	if st := c.Stats(); st.Pending != 1 {
		t.Fatalf("Pending after SetSchedule = %d, want 1", st.Pending)
	}
	c.Clear()
	if st := c.Stats(); st.Pending != 0 || st.Total != 5 || st.Injected != 2 {
		t.Fatalf("unexpected stats after Clear: %+v", st)
	}
}

func TestController_QueueSemanticsAndPrecedence(t *testing.T) {
	t.Run("NewController and SetSchedule make defensive copies", func(t *testing.T) {
		initSched := []rpcFault{rpcFaultUnavailable, rpcFaultTimeout}
		c := chaos.NewController(initSched...)
		initSched[0] = rpcFaultAmbiguousCommit

		if got := c.Next(); got != rpcFaultUnavailable {
			t.Fatalf("NewController aliased caller slice: got %v, want %v", got, rpcFaultUnavailable)
		}

		nextSched := []rpcFault{rpcFaultTimeout, rpcFaultAmbiguousCommit}
		c.SetSchedule(nextSched...)
		nextSched[0] = rpcFaultNone

		if got := c.Next(); got != rpcFaultTimeout {
			t.Fatalf("SetSchedule aliased caller slice: got %v, want %v", got, rpcFaultTimeout)
		}
		if got := c.Next(); got != rpcFaultAmbiguousCommit {
			t.Fatalf("second scheduled fault = %v, want %v", got, rpcFaultAmbiguousCommit)
		}
		if got := c.Next(); got != rpcFaultNone {
			t.Fatalf("exhausted queue returned %v, want %v", got, rpcFaultNone)
		}
	})

	t.Run("ArmFor priority, explicit zero fault precedence, fallback to global, and empty op", func(t *testing.T) {
		c := chaos.NewController(rpcFaultUnavailable)
		c.Arm()                       // no-op
		c.ArmFor("Get")               // no-op
		c.ArmFor("", rpcFaultTimeout) // delegates to Arm
		c.ArmFor("Get", rpcFaultAmbiguousCommit, rpcFaultNone)
		c.ArmFor("Delete", rpcFaultTimeout)

		if st := c.Stats(); st.Pending != 5 {
			t.Fatalf("Pending = %d, want 5", st.Pending)
		}

		// Op-specific queue has priority over global queue.
		if got := c.NextFor("Get"); got != rpcFaultAmbiguousCommit {
			t.Fatalf("NextFor(Get) #1 = %v, want %v", got, rpcFaultAmbiguousCommit)
		}
		// Explicit zero fault in op queue is popped instead of falling back to non-zero global fault.
		if got := c.NextFor("Get"); got != rpcFaultNone {
			t.Fatalf("NextFor(Get) #2 = %v, want explicit %v", got, rpcFaultNone)
		}
		// Once op queue is exhausted, NextFor("Get") falls back to global FIFO queue.
		if got := c.NextFor("Get"); got != rpcFaultUnavailable {
			t.Fatalf("NextFor(Get) #3 fallback = %v, want %v", got, rpcFaultUnavailable)
		}
		// NextFor("") pops from global queue directly.
		if got := c.NextFor(""); got != rpcFaultTimeout {
			t.Fatalf("NextFor(\"\") = %v, want %v", got, rpcFaultTimeout)
		}
		// Next() never consumes per-op queues (Delete is still pending).
		if got := c.Next(); got != rpcFaultNone {
			t.Fatalf("Next() with empty global = %v, want %v", got, rpcFaultNone)
		}
		if st := c.Stats(); st.Pending != 1 {
			t.Fatalf("Pending = %d, want 1 (Delete)", st.Pending)
		}
		// Delete queue still intact.
		if got := c.NextFor("Delete"); got != rpcFaultTimeout {
			t.Fatalf("NextFor(Delete) = %v, want %v", got, rpcFaultTimeout)
		}
		// Both empty now.
		if got := c.NextFor("Delete"); got != rpcFaultNone {
			t.Fatalf("NextFor(Delete) empty = %v, want %v", got, rpcFaultNone)
		}

		st := c.Stats()
		if st.Total != 7 || st.Injected != 4 || st.Pending != 0 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		if st.ByFault[rpcFaultNone] != 3 ||
			st.ByFault[rpcFaultUnavailable] != 1 ||
			st.ByFault[rpcFaultTimeout] != 2 ||
			st.ByFault[rpcFaultAmbiguousCommit] != 1 {
			t.Fatalf("unexpected ByFault: %+v", st.ByFault)
		}
	})

	t.Run("SetSchedule replaces global only and preserves op queues and Stats", func(t *testing.T) {
		c := chaos.NewController(rpcFaultUnavailable, rpcFaultUnavailable)
		c.ArmFor("Put", rpcFaultAmbiguousCommit)
		_ = c.Next()

		c.SetSchedule(rpcFaultTimeout)
		if st := c.Stats(); st.Total != 1 || st.Injected != 1 || st.Pending != 2 {
			t.Fatalf("stats after SetSchedule = %+v", st)
		}
		if got := c.NextFor("Put"); got != rpcFaultAmbiguousCommit {
			t.Fatalf("Put queue was lost by SetSchedule: got %v", got)
		}
		if got := c.Next(); got != rpcFaultTimeout {
			t.Fatalf("global queue after SetSchedule = %v, want %v", got, rpcFaultTimeout)
		}

		// SetSchedule() with no args empties global queue without resetting stats or op queues.
		c.Arm(rpcFaultUnavailable)
		c.ArmFor("Scan", rpcFaultTimeout)
		c.SetSchedule()
		if st := c.Stats(); st.Pending != 1 || st.Total != 3 || st.Injected != 3 {
			t.Fatalf("stats after empty SetSchedule = %+v", st)
		}
		if got := c.Next(); got != rpcFaultNone {
			t.Fatalf("Next() after empty SetSchedule = %v, want %v", got, rpcFaultNone)
		}
		if got := c.NextFor("Scan"); got != rpcFaultTimeout {
			t.Fatalf("NextFor(Scan) = %v, want %v", got, rpcFaultTimeout)
		}
	})

	t.Run("Clear drops global and all op queues while preserving Stats", func(t *testing.T) {
		c := chaos.NewController(rpcFaultUnavailable, rpcFaultTimeout)
		c.ArmFor("Get", rpcFaultAmbiguousCommit)
		c.ArmFor("Put", rpcFaultTimeout)
		_ = c.Next()

		c.Clear()
		st := c.Stats()
		if st.Pending != 0 || st.Total != 1 || st.Injected != 1 || st.ByFault[rpcFaultUnavailable] != 1 {
			t.Fatalf("unexpected stats after Clear: %+v", st)
		}
		if got := c.NextFor("Get"); got != rpcFaultNone {
			t.Fatalf("NextFor(Get) after Clear = %v, want %v", got, rpcFaultNone)
		}
		if got := c.NextFor("Put"); got != rpcFaultNone {
			t.Fatalf("NextFor(Put) after Clear = %v, want %v", got, rpcFaultNone)
		}
	})

	t.Run("Stats returns defensive clone of ByFault", func(t *testing.T) {
		c := chaos.NewController(rpcFaultUnavailable)
		_ = c.Next()

		st1 := c.Stats()
		st1.ByFault[rpcFaultUnavailable] = 999
		st1.ByFault[rpcFaultTimeout] = 42
		delete(st1.ByFault, rpcFaultNone)

		st2 := c.Stats()
		if st2.ByFault[rpcFaultUnavailable] != 1 || st2.ByFault[rpcFaultTimeout] != 0 {
			t.Fatalf("Stats().ByFault was mutated externally: %+v", st2.ByFault)
		}
	})

	t.Run("composite comparable struct fault type", func(t *testing.T) {
		type kvFault struct {
			op   string
			code int
		}
		c := chaos.NewController(kvFault{op: "read", code: 503})
		c.ArmFor("write", kvFault{op: "write", code: 409})

		if got := c.NextFor("write"); got != (kvFault{op: "write", code: 409}) {
			t.Fatalf("got %+v", got)
		}
		if got := c.NextFor("write"); got != (kvFault{op: "read", code: 503}) {
			t.Fatalf("got %+v", got)
		}
		if got := c.Next(); got != (kvFault{}) {
			t.Fatalf("got %+v, want zero struct", got)
		}
		st := c.Stats()
		if st.Total != 3 || st.Injected != 2 || st.ByFault[kvFault{}] != 1 {
			t.Fatalf("unexpected struct fault stats: %+v", st)
		}
	})
}

func TestController_QueueCompactionUnderHighChurn(t *testing.T) {
	type seqFault struct {
		seq int
		tag string
	}

	const (
		window = 5
		churn  = 1000
	)

	var c chaos.Controller[seqFault]

	// Prime global and per-op queues with a non-empty sliding window so head crosses
	// the compaction threshold (> 64 and head*2 >= len) repeatedly without hitting empty.
	for i := 1; i <= window; i++ {
		c.Arm(seqFault{seq: i, tag: "global"})
		c.ArmFor("hot", seqFault{seq: i, tag: "hot"})
	}

	for i := 1; i <= churn; i++ {
		gotG := c.Next()
		if gotG.seq != i || gotG.tag != "global" {
			t.Fatalf("global FIFO mismatch at step %d: got %+v", i, gotG)
		}
		gotOp := c.NextFor("hot")
		if gotOp.seq != i || gotOp.tag != "hot" {
			t.Fatalf("op FIFO mismatch at step %d: got %+v", i, gotOp)
		}
		nextSeq := i + window
		c.Arm(seqFault{seq: nextSeq, tag: "global"})
		c.ArmFor("hot", seqFault{seq: nextSeq, tag: "hot"})

		if i%100 == 0 {
			if st := c.Stats(); st.Pending != 2*window {
				t.Fatalf("step %d: Pending = %d, want %d", i, st.Pending, 2*window)
			}
		}
	}

	// Drain remaining window elements in exact FIFO order.
	for i := churn + 1; i <= churn+window; i++ {
		if got := c.Next(); got.seq != i || got.tag != "global" {
			t.Fatalf("drain global mismatch at %d: got %+v", i, got)
		}
		if got := c.NextFor("hot"); got.seq != i || got.tag != "hot" {
			t.Fatalf("drain hot mismatch at %d: got %+v", i, got)
		}
	}

	// Exercise dynamic per-op key cleanup across many transient op names.
	for i := range 200 {
		op := fmt.Sprintf("ephemeral-%d", i)
		c.ArmFor(op, seqFault{seq: i + 1, tag: op})
		if got := c.NextFor(op); got.seq != i+1 || got.tag != op {
			t.Fatalf("ephemeral op %q mismatch: got %+v", op, got)
		}
	}

	st := c.Stats()
	wantTotal := 2*(churn+window) + 200
	if st.Pending != 0 || st.Total != wantTotal || st.Injected != wantTotal {
		t.Fatalf("final compaction stats = %+v, want Pending=0 Total=%d Injected=%d", st, wantTotal, wantTotal)
	}
}

func TestController_PBT_ExactModel(t *testing.T) {
	type opKind uint8
	const (
		opArm opKind = iota
		opArmFor
		opSetSchedule
		opClear
		opNext
		opNextFor
	)
	type step struct {
		kind   opKind
		opName string
		faults []rpcFault
	}

	opNames := []string{"", "Get", "Put", "Delete"}
	stepGen := homun.Custom(func(s *homun.Source) step {
		k := opKind(s.DrawUint64(uint64(opNextFor)))
		opName := opNames[s.DrawUint64(uint64(len(opNames)-1))]
		var faults []rpcFault
		if k == opArm || k == opArmFor || k == opSetSchedule {
			faults = s.Draw(gen.SliceOf(genRPCFault(), 0, 4))
		}
		return step{kind: k, opName: opName, faults: faults}
	})

	homun.Check(t, func(ht *homun.T) {
		initSched := ht.Draw("init", gen.SliceOf(genRPCFault(), 0, 4))
		steps := ht.Draw("steps", gen.SliceOf(stepGen, 1, 40))

		ctrl := chaos.NewController(initSched...)
		modelGlobal := slices.Clone(initSched)
		modelOps := make(map[string][]rpcFault)
		modelTotal := 0
		modelInjected := 0
		modelByFault := make(map[rpcFault]int)

		popModelGlobal := func() rpcFault {
			if len(modelGlobal) == 0 {
				return rpcFaultNone
			}
			f := modelGlobal[0]
			modelGlobal = modelGlobal[1:]
			return f
		}
		recordModel := func(f rpcFault) rpcFault {
			modelTotal++
			if f != rpcFaultNone {
				modelInjected++
			}
			modelByFault[f]++
			return f
		}

		for i, stp := range steps {
			switch stp.kind {
			case opArm:
				ctrl.Arm(stp.faults...)
				modelGlobal = append(modelGlobal, stp.faults...)
			case opArmFor:
				ctrl.ArmFor(stp.opName, stp.faults...)
				if stp.opName == "" {
					modelGlobal = append(modelGlobal, stp.faults...)
				} else if len(stp.faults) > 0 {
					modelOps[stp.opName] = append(modelOps[stp.opName], stp.faults...)
				}
			case opSetSchedule:
				ctrl.SetSchedule(stp.faults...)
				modelGlobal = slices.Clone(stp.faults)
			case opClear:
				ctrl.Clear()
				modelGlobal = nil
				clear(modelOps)
			case opNext:
				got := ctrl.Next()
				want := recordModel(popModelGlobal())
				if got != want {
					ht.Fatalf("step %d Next() = %v, want %v", i, got, want)
				}
			case opNextFor:
				got := ctrl.NextFor(stp.opName)
				var want rpcFault
				if stp.opName != "" && len(modelOps[stp.opName]) > 0 {
					q := modelOps[stp.opName]
					want = q[0]
					modelOps[stp.opName] = q[1:]
				} else {
					want = popModelGlobal()
				}
				want = recordModel(want)
				if got != want {
					ht.Fatalf("step %d NextFor(%q) = %v, want %v", i, stp.opName, got, want)
				}
			}

			st := ctrl.Stats()
			wantPending := len(modelGlobal)
			for _, q := range modelOps {
				wantPending += len(q)
			}
			ht.Always("stats_total", st.Total == modelTotal)
			ht.Always("stats_injected", st.Injected == modelInjected)
			ht.Always("stats_pending", st.Pending == wantPending)
			for _, f := range []rpcFault{rpcFaultNone, rpcFaultUnavailable, rpcFaultTimeout, rpcFaultAmbiguousCommit} {
				ht.Always("stats_byfault_match", st.ByFault[f] == modelByFault[f])
			}
		}
	}, homun.WithChecks(80), homun.WithWorkers(4), homun.WithSeed(101), homun.WithNoCache())
}

func TestController_ConcurrentRaceSafety(t *testing.T) {
	ops := []string{"", "Get", "Put", "Delete"}

	t.Run("direct goroutine stress under -race", func(t *testing.T) {
		var c chaos.Controller[rpcFault]
		var wg sync.WaitGroup
		const goroutines = 8
		const iters = 200

		for g := range goroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range iters {
					op := ops[(id+i)%len(ops)]
					switch (id + i) % 6 {
					case 0:
						c.Arm(rpcFaultUnavailable, rpcFaultNone)
					case 1:
						c.ArmFor(op, rpcFaultTimeout, rpcFaultAmbiguousCommit)
					case 2:
						_ = c.Next()
					case 3:
						_ = c.NextFor(op)
					case 4:
						if i%25 == 0 {
							c.Clear()
						} else {
							c.SetSchedule(rpcFaultUnavailable)
						}
					case 5:
						st := c.Stats()
						sum := 0
						for _, n := range st.ByFault {
							sum += n
						}
						if sum != st.Total || st.Injected != st.Total-st.ByFault[rpcFaultNone] || st.Pending < 0 {
							t.Errorf("inconsistent concurrent stats snapshot: %+v", st)
							return
						}
					}
				}
			}(g)
		}
		wg.Wait()

		st := c.Stats()
		sum := 0
		for _, n := range st.ByFault {
			sum += n
		}
		if sum != st.Total || st.Injected != st.Total-st.ByFault[rpcFaultNone] {
			t.Fatalf("inconsistent final stats: %+v", st)
		}
	})

	t.Run("homun.WithWorkers(4) parallel properties", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			sched := ht.Draw("sched", gen.SliceOf(genRPCFault(), 0, 16))
			ctrl := chaos.NewController(sched...)

			var wg sync.WaitGroup
			for g := range 6 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					op := ops[id%len(ops)]
					switch id % 3 {
					case 0:
						ctrl.Arm(rpcFaultTimeout)
						_ = ctrl.Next()
					case 1:
						ctrl.ArmFor(op, rpcFaultAmbiguousCommit)
						_ = ctrl.NextFor(op)
					case 2:
						_ = ctrl.NextFor(op)
						_ = ctrl.Stats()
					}
				}(g)
			}
			wg.Wait()

			st := ctrl.Stats()
			sum := 0
			for _, n := range st.ByFault {
				sum += n
			}
			ht.Always("total_matches_byfault", sum == st.Total)
			ht.Always("injected_matches_nonzero", st.Injected == st.Total-st.ByFault[rpcFaultNone])
			ht.Always("pending_non_negative", st.Pending >= 0)
		}, homun.WithChecks(60), homun.WithWorkers(4), homun.WithSeed(107), homun.WithNoCache())
	})
}

func TestFaultAction_DefaultsFormatNilCtrlAndPanics(t *testing.T) {
	type sut struct {
		ctrl *chaos.Controller[rpcFault]
	}

	t.Run("default name and weight, custom name and format, nil controller no-op", func(t *testing.T) {
		specDefault := chaos.FaultAction[*sut, struct{}, rpcFault](
			"",
			0,
			func(s *sut) *chaos.Controller[rpcFault] { return s.ctrl },
			gen.Const(rpcFaultTimeout),
		)
		if specDefault.Name != "chaos:Fault" {
			t.Fatalf("default Name = %q, want %q", specDefault.Name, "chaos:Fault")
		}
		if specDefault.Weight != 1 {
			t.Fatalf("default Weight = %d, want 1", specDefault.Weight)
		}

		actDefault := specDefault.Gen(struct{}{}).Example()
		if got := actDefault.String(); got != "chaos:Fault(timeout)" {
			t.Fatalf("default Format = %q, want %q", got, "chaos:Fault(timeout)")
		}

		// Nil controller must be a safe no-op returning "no-controller".
		obsNil := actDefault.Invoke(&sut{ctrl: nil})
		if !strings.Contains(obsNil.String(), "no-controller") {
			t.Fatalf("nil controller observation = %q, want to contain %q", obsNil.String(), "no-controller")
		}
		if err := obsNil.Step(&struct{}{}); err != nil {
			t.Fatalf("Step error: %v", err)
		}

		// Non-nil controller arms fault.
		s := &sut{ctrl: chaos.NewController[rpcFault]()}
		obsArmed := actDefault.Invoke(s)
		if !strings.Contains(obsArmed.String(), "timeout") {
			t.Fatalf("armed observation = %q, want to contain %q", obsArmed.String(), "timeout")
		}
		if got := s.ctrl.Next(); got != rpcFaultTimeout {
			t.Fatalf("controller Next() = %v, want %v", got, rpcFaultTimeout)
		}

		// Custom name and weight.
		specCustom := chaos.FaultAction[*sut, struct{}, rpcFault](
			"grpc:Fault",
			3,
			func(s *sut) *chaos.Controller[rpcFault] { return s.ctrl },
			gen.Const(rpcFaultUnavailable),
		)
		if specCustom.Name != "grpc:Fault" || specCustom.Weight != 3 {
			t.Fatalf("custom spec = (%q, %d), want (%q, 3)", specCustom.Name, specCustom.Weight, "grpc:Fault")
		}
		actCustom := specCustom.Gen(struct{}{}).Example()
		if got := actCustom.String(); got != "grpc:Fault(unavailable)" {
			t.Fatalf("custom Format = %q, want %q", got, "grpc:Fault(unavailable)")
		}
	})

	t.Run("invalid arguments panic", func(t *testing.T) {
		expectPanic := func(label string, fn func()) {
			t.Helper()
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for %s", label)
				}
			}()
			fn()
		}

		getCtrl := func(s *sut) *chaos.Controller[rpcFault] { return s.ctrl }

		expectPanic("nil getCtrl", func() {
			chaos.FaultAction[*sut, struct{}, rpcFault]("rpc:Fault", 1, nil, genRPCFault())
		})
		expectPanic("zero faultGen", func() {
			var zeroGen homun.Gen[rpcFault]
			chaos.FaultAction[*sut, struct{}, rpcFault]("rpc:Fault", 1, getCtrl, zeroGen)
		})
		expectPanic("negative weight", func() {
			chaos.FaultAction[*sut, struct{}, rpcFault]("rpc:Fault", -1, getCtrl, genRPCFault())
		})
	})
}

// customLedgerSUT models a custom RPC client + backend protected by *chaos.Controller[rpcFault].
// When idempotent == false, an rpcFaultAmbiguousCommit causes a retry to double-apply the write.
type customLedgerSUT struct {
	ctrl       *chaos.Controller[rpcFault]
	idempotent bool

	mu      sync.Mutex
	seen    map[string]bool
	applied int
	nextID  atomic.Int64
}

func newCustomLedgerSUT(idempotent bool) *customLedgerSUT {
	return &customLedgerSUT{
		ctrl:       chaos.NewController[rpcFault](),
		idempotent: idempotent,
		seen:       make(map[string]bool),
	}
}

func (s *customLedgerSUT) applyRPC(reqID string) error {
	switch s.ctrl.NextFor("Apply") {
	case rpcFaultUnavailable, rpcFaultTimeout:
		return fmt.Errorf("transient rpc error")
	case rpcFaultAmbiguousCommit:
		s.applyBackend(reqID)
		return fmt.Errorf("ambiguous commit: response dropped")
	default:
		s.applyBackend(reqID)
		return nil
	}
}

func (s *customLedgerSUT) applyBackend(reqID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idempotent && s.seen[reqID] {
		return
	}
	s.seen[reqID] = true
	s.applied++
}

func (s *customLedgerSUT) incWithRetry() bool {
	reqID := fmt.Sprintf("req-%d", s.nextID.Add(1))
	for range 16 {
		if err := s.applyRPC(reqID); err == nil {
			return true
		}
	}
	return false
}

func (s *customLedgerSUT) snapshotApplied() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied
}

func TestFaultAction_StatefulRunShrinkAndReplay(t *testing.T) {
	var lastStats chaos.Stats[rpcFault]

	makeCfg := func(idempotent bool, recordStats bool) stateful.Config[*customLedgerSUT, int] {
		return stateful.Config[*customLedgerSUT, int]{
			MaxSteps: 16,
			NewSUT:   func() *customLedgerSUT { return newCustomLedgerSUT(idempotent) },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*customLedgerSUT, int]{
				chaos.FaultAction[*customLedgerSUT, int, rpcFault](
					"rpc:Fault",
					2,
					func(s *customLedgerSUT) *chaos.Controller[rpcFault] { return s.ctrl },
					genRPCFault(),
				),
				stateful.StaticRule(
					"Apply",
					3,
					gen.Const(struct{}{}),
					func(s *customLedgerSUT, _ struct{}) bool {
						return s.incWithRetry()
					},
					func(m *int, _ struct{}, ok bool) error {
						if ok {
							*m++
						}
						return nil
					},
				),
			},
			CheckInvariant: func(s *customLedgerSUT, m int) error {
				if recordStats {
					lastStats = s.ctrl.Stats()
				}
				if got := s.snapshotApplied(); got != m {
					return fmt.Errorf("applied count mismatch: got %d, want %d", got, m)
				}
				return nil
			},
		}
	}

	const propID = "chaos_controller_fault_action_stateful_run"
	res := homun.Run(propID, stateful.Property(makeCfg(false, true)), homun.WithChecks(100), homun.WithSeed(19), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected non-idempotent SUT to fail under FaultAction(rpcFaultAmbiguousCommit)")
	}
	if !strings.HasPrefix(res.Replay, "v1:") {
		t.Fatalf("expected v1: replay token, got %q", res.Replay)
	}
	// Shrinking must eliminate all unneeded faults, leaving only a single rpcFaultAmbiguousCommit.
	if lastStats.Injected != 1 || lastStats.ByFault[rpcFaultAmbiguousCommit] != 1 {
		t.Fatalf("expected shrunk schedule to inject exactly 1 ambiguous_commit fault, got stats=%+v", lastStats)
	}
	if lastStats.ByFault[rpcFaultUnavailable] != 0 || lastStats.ByFault[rpcFaultTimeout] != 0 {
		t.Fatalf("expected shrinking to eliminate unneeded faults, got ByFault=%+v", lastStats.ByFault)
	}

	// Strict v1: replay deterministically reproduces the bug on the non-idempotent SUT.
	var replayReproduced bool
	reproCfg := makeCfg(false, false)
	reproCfg.CheckInvariant = nil
	reproCfg.Final = func(ht *homun.T, s *customLedgerSUT, m int) {
		if s.snapshotApplied() <= m {
			ht.Fatalf("expected v1: replay to reproduce double-apply, got applied=%d model=%d", s.snapshotApplied(), m)
		}
		replayReproduced = true
	}
	homun.Replay(t, res.Replay, stateful.Property(reproCfg), homun.WithPropID(propID), homun.WithNoCache())
	if !replayReproduced {
		t.Fatalf("expected buggy SUT replay Final hook to run")
	}

	// Strict v1: replay passes against the fixed idempotent SUT.
	homun.Replay(t, res.Replay, stateful.Property(makeCfg(true, false)), homun.WithPropID(propID), homun.WithNoCache())

	// Zero-tape shrinking: when a failure only requires *any* FaultAction step to execute,
	// shortlex shrinking eliminates the fault payload down to zero-value rpcFaultNone.
	var shrunkArmed rpcFault = rpcFaultAmbiguousCommit
	zeroTapeCfg := stateful.Config[*customLedgerSUT, struct{}]{
		MaxSteps: 10,
		NewSUT:   func() *customLedgerSUT { return newCustomLedgerSUT(true) },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[*customLedgerSUT, struct{}]{
			chaos.FaultAction[*customLedgerSUT, struct{}, rpcFault](
				"",
				0,
				func(s *customLedgerSUT) *chaos.Controller[rpcFault] { return s.ctrl },
				genRPCFault(),
			),
		},
		CheckInvariant: func(s *customLedgerSUT, _ struct{}) error {
			if s.ctrl.Stats().Pending > 0 {
				shrunkArmed = s.ctrl.Next()
				return fmt.Errorf("armed fault observed: %v", shrunkArmed)
			}
			return nil
		},
	}
	zeroRes := homun.Run("chaos_controller_fault_action_zero_tape", stateful.Property(zeroTapeCfg), homun.WithChecks(64), homun.WithSeed(7), homun.WithNoCache())
	if zeroRes.Passed {
		t.Fatalf("expected failure once FaultAction runs")
	}
	if shrunkArmed != rpcFaultNone {
		t.Fatalf("expected FaultAction to shrink unneeded fault to zero value %v, got %v", rpcFaultNone, shrunkArmed)
	}

	// Fixed idempotent SUT passes full stateful.Run exploration with WithWorkers(4).
	stateful.Run(t, makeCfg(true, false), homun.WithChecks(50), homun.WithWorkers(4), homun.WithSeed(23), homun.WithNoCache())
}

func TestFaultAction_StatefulRunParallelShrinkAndReplay(t *testing.T) {
	var lastStats chaos.Stats[rpcFault]
	var lastStatsMu sync.Mutex

	makeParallelCfg := func(idempotent bool, recordStats bool) stateful.ParallelConfig[*customLedgerSUT, int] {
		return stateful.ParallelConfig[*customLedgerSUT, int]{
			Config: stateful.Config[*customLedgerSUT, int]{
				NewSUT: func() *customLedgerSUT { return newCustomLedgerSUT(idempotent) },
				CloseSUT: func(s *customLedgerSUT) {
					if recordStats {
						st := s.ctrl.Stats()
						lastStatsMu.Lock()
						lastStats = st
						lastStatsMu.Unlock()
					}
				},
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*customLedgerSUT, int]{
					chaos.FaultAction[*customLedgerSUT, int, rpcFault](
						"rpc:Fault",
						2,
						func(s *customLedgerSUT) *chaos.Controller[rpcFault] { return s.ctrl },
						genRPCFault(),
					),
					stateful.StaticRule(
						"Apply",
						3,
						gen.Const(struct{}{}),
						func(s *customLedgerSUT, _ struct{}) bool {
							return s.incWithRetry()
						},
						func(m *int, _ struct{}, ok bool) error {
							if ok {
								*m++
							}
							return nil
						},
					),
					stateful.StaticRule(
						"Read",
						2,
						gen.Const(struct{}{}),
						func(s *customLedgerSUT, _ struct{}) int {
							return s.snapshotApplied()
						},
						func(m *int, _ struct{}, got int) error {
							if got != *m {
								return fmt.Errorf("read %d != model %d", got, *m)
							}
							return nil
						},
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   4,
			MaxParallelSteps: 4,
			ParallelRetries:  4,
			ShrinkRetries:    8,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			HashModel:        func(m int) uint64 { return uint64(m) },
			FinalSnapshot: func(s *customLedgerSUT) func(int) error {
				got := s.snapshotApplied()
				return func(m int) error {
					if got != m {
						return fmt.Errorf("final applied=%d, want %d", got, m)
					}
					return nil
				}
			},
		}
	}

	// 1. Buggy non-idempotent SUT must fail under RunParallel, shrink unneeded faults away, and produce v1: replay.
	const propID = "chaos_controller_fault_action_parallel"
	res := homun.Run(propID, stateful.ParallelProperty(makeParallelCfg(false, true)), homun.WithChecks(80), homun.WithSeed(41), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected non-idempotent SUT to fail under ParallelProperty with FaultAction")
	}
	if !strings.HasPrefix(res.Replay, "v1:") {
		t.Fatalf("expected v1: replay token, got %q", res.Replay)
	}
	lastStatsMu.Lock()
	shrunk := lastStats
	lastStatsMu.Unlock()
	if shrunk.Injected != 1 || shrunk.ByFault[rpcFaultAmbiguousCommit] != 1 {
		t.Fatalf("expected shrunk parallel run to inject 1 ambiguous_commit, got stats=%+v", shrunk)
	}

	// 2. Strict v1: replay passes against the fixed idempotent SUT.
	homun.Replay(t, res.Replay, stateful.ParallelProperty(makeParallelCfg(true, false)), homun.WithPropID(propID), homun.WithNoCache())

	// 3. Fixed idempotent SUT passes full stateful.RunParallel with FaultAction and WithWorkers(4).
	stateful.RunParallel(t, makeParallelCfg(true, false), homun.WithChecks(30), homun.WithWorkers(4), homun.WithSeed(43))
}
