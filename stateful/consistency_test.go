package stateful_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestHistory_SequentialAndCausalConsistency(t *testing.T) {
	newRegHistory := func(model stateful.ConsistencyModel) *stateful.History[int] {
		return stateful.NewHistory(stateful.HistoryConfig[int]{
			InitModel:   0,
			CloneModel:  func(v int) int { return v },
			EqualModel:  func(a, b int) bool { return a == b },
			HashModel:   func(v int) uint64 { return uint64(v) },
			Consistency: model,
		})
	}
	writeObs := func(v int) stateful.Observation[int] {
		return stateful.Observe(fmt.Sprintf("W(%d)", v), func(m *int) error {
			*m = v
			return nil
		})
	}
	readObs := func(got int) stateful.Observation[int] {
		return stateful.Observe(fmt.Sprintf("R()->%d", got), func(m *int) error {
			if *m != got {
				return fmt.Errorf("read %d != model %d", got, *m)
			}
			return nil
		})
	}

	// 1. Stale cross-worker read fails Linearizable, passes Sequential.
	hLin := newRegHistory(stateful.ConsistencyLinearizable)
	hLin.Record(0, writeObs(1))
	hLin.Record(1, readObs(0))
	if res := hLin.Verify(nil); res.Verdict != stateful.VerdictNonLinearizable {
		t.Fatalf("Linearizable expected NonLinearizable, got %s", res.Verdict)
	}

	hSeq := newRegHistory(stateful.ConsistencySequential)
	hSeq.Record(0, writeObs(1))
	hSeq.Record(1, readObs(0))
	if res := hSeq.Verify(nil); res.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("Sequential expected valid verdict, got %s (%s)", res.Verdict, res.Reason)
	}

	// 2. Causal with CallWithDeps / RecordWithDeps catches causal violation.
	hCausal := newRegHistory(stateful.ConsistencyCausal)
	w1 := hCausal.Record(0, writeObs(1))
	r1 := hCausal.CallWithDeps(1, "Read", nil, w1)
	hCausal.Return(r1, readObs(0))
	if res := hCausal.Verify(nil); res.Verdict != stateful.VerdictNonLinearizable {
		t.Fatalf("Causal expected violation when Read depends on Write(1), got %s", res.Verdict)
	}

	// 3. Causal preserves transitive dependency across an omitted unresolved read-only Call.
	hBridge := newRegHistory(stateful.ConsistencyCausal)
	bw := hBridge.Record(0, writeObs(1))
	lostRead := hBridge.CallWithDeps(1, "LostRead", nil, bw) // never returns, omitted from projection
	hBridge.RecordWithDeps(2, readObs(0), lostRead)
	if res := hBridge.Verify(nil); res.Verdict != stateful.VerdictNonLinearizable {
		t.Fatalf("Causal expected violation bridged across omitted lost read, got %s", res.Verdict)
	}

	// 4. Stale OpID from before Reset must panic cleanly.
	hBridge.Reset()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on stale dep OpID after Reset")
			}
		}()
		hBridge.CallWithDeps(0, "bad", nil, bw)
	}()
}

// seqAsyncReg simulates a sequentially-consistent (not linearizable) eventually-visible
// register where worker 0 writes to a shared value while worker 1 may observe a stale
// pre-write snapshot (0) even after worker 0 returned.
type seqAsyncReg struct {
	mu  sync.Mutex
	val int
}

func TestRunParallel_SequentialConsistency(t *testing.T) {
	cfg := stateful.ParallelConfig[*seqAsyncReg, int]{
		Config: stateful.Config[*seqAsyncReg, int]{
			NewSUT:   func() *seqAsyncReg { return &seqAsyncReg{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*seqAsyncReg, int]{
				stateful.Rule("Write", 1,
					func(_ int) homun.Gen[int] { return gen.IntRange(1, 3) },
					func(s *seqAsyncReg, v int) struct{} {
						s.mu.Lock()
						s.val = v
						s.mu.Unlock()
						return struct{}{}
					},
					func(m *int, v int, _ struct{}) error {
						*m = v
						return nil
					},
				),
				stateful.Rule("Read", 1,
					func(_ int) homun.Gen[struct{}] { return gen.Const(struct{}{}) },
					func(s *seqAsyncReg, _ struct{}) int {
						s.mu.Lock()
						got := s.val
						s.mu.Unlock()
						return got
					},
					func(m *int, _ struct{}, got int) error {
						if *m != got {
							return fmt.Errorf("expected %d, got %d", *m, got)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxParallelSteps: 4,
		ParallelRetries:  2,
		CloneModel:       func(v int) int { return v },
		EqualModel:       func(a, b int) bool { return a == b },
		HashModel:        func(v int) uint64 { return uint64(v) },
		Consistency:      stateful.ConsistencySequential,
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(15), homun.WithSeed(42), homun.WithNoCache())
}
