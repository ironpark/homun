package linearize_test

import (
	"fmt"
	"testing"

	"github.com/ironpark/homun/internal/linearize"
)

// buildConcurrentRegisterOps constructs a realistic 3-worker concurrent history where
// each worker's own operations are strictly sequential (ReturnSeq(prev) < CallSeq(next))
// while operations across different workers overlap.
func buildConcurrentRegisterOps(opsPerWorker int, impossible bool) []linearize.Op[int] {
	const workers = 3
	ops := make([]linearize.Op[int], 0, workers*opsPerWorker)
	// Assign unique monotonic logical sequence numbers: each wave k has all 3 workers
	// call before any returns in that wave, then all 3 return before wave k+1 starts.
	seq := int64(0)
	for step := range opsPerWorker {
		callSeqs := make([]int64, workers)
		for w := range workers {
			seq++
			callSeqs[w] = seq
		}
		retSeqs := make([]int64, workers)
		for w := range workers {
			seq++
			retSeqs[w] = seq
		}
		for w := range workers {
			id := len(ops)
			v := (id % 3) + 1
			var stepFn func(*int) error
			var desc string
			if w == 0 || step%2 == 0 {
				val := v
				desc = fmt.Sprintf("Write(%d)", val)
				stepFn = func(m *int) error {
					*m = val
					return nil
				}
			} else {
				desc = "Read() -> 1"
				stepFn = func(m *int) error {
					if *m != 1 {
						return fmt.Errorf("got %d, want 1", *m)
					}
					return nil
				}
			}
			ops = append(ops, linearize.Op[int]{
				ID:        id,
				Worker:    w,
				CallSeq:   callSeqs[w],
				ReturnSeq: retSeqs[w],
				Desc:      desc,
				Step:      stepFn,
			})
		}
	}
	if impossible && len(ops) > 0 {
		ops[len(ops)-1].Desc = "Read() -> 999 (impossible)"
		ops[len(ops)-1].Step = func(m *int) error { return fmt.Errorf("got 999, want %d", *m) }
	}
	return ops
}

func BenchmarkLinearizeRegister12OpsWithCache(b *testing.B) {
	ops := buildConcurrentRegisterOps(4, true) // 12 ops, exhaustive NonLinearizable
	cfg := linearize.Config[int]{
		InitModel:  1,
		CloneModel: func(m int) int { return m },
		EqualModel: func(a, b int) bool { return a == b },
		HashModel:  func(m int) uint64 { return uint64(m) },
	}
	var lastNodes int
	b.ResetTimer()
	for range b.N {
		res := linearize.Check(ops, cfg)
		if res.Verdict != linearize.NonLinearizable {
			b.Fatalf("expected non-linearizable, got %s", res.Verdict)
		}
		lastNodes = res.Nodes
	}
	b.ReportMetric(float64(lastNodes), "nodes/op")
}

func BenchmarkLinearizeRegister12OpsNoCache(b *testing.B) {
	ops := buildConcurrentRegisterOps(4, true) // same 12 ops without EqualModel cache
	cfg := linearize.Config[int]{
		InitModel:  1,
		CloneModel: func(m int) int { return m },
	}
	var lastNodes int
	b.ResetTimer()
	for range b.N {
		res := linearize.Check(ops, cfg)
		if res.Verdict != linearize.NonLinearizable {
			b.Fatalf("expected non-linearizable, got %s", res.Verdict)
		}
		lastNodes = res.Nodes
	}
	b.ReportMetric(float64(lastNodes), "nodes/op")
}
