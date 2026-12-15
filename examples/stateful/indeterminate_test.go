package kvexample_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// rpcRegister models a replicated key-value register where client writes may time out
// ambiguously (the server may or may not have applied the write).
type rpcRegister struct {
	mu             sync.Mutex
	val            int
	applyOnTimeout bool
}

func (r *rpcRegister) writeAmbiguous(v int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applyOnTimeout {
		r.val = v
	}
}

func (r *rpcRegister) read() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.val
}

type writeTimeoutAct struct {
	stateful.AlwaysPre[int]
	v int
}

func (a writeTimeoutAct) String() string { return fmt.Sprintf("WriteAmbiguous(%d)", a.v) }
func (a writeTimeoutAct) Invoke(r *rpcRegister) stateful.Observation[int] {
	r.writeAmbiguous(a.v)
	// Returning ObserveIndeterminate lets homun's linearizability checker explore
	// BOTH "took effect after invocation" and "did not take effect".
	return stateful.ObserveIndeterminate("rpc timeout", func(m *int) error {
		*m = a.v
		return nil
	})
}

type readRegAct struct{ stateful.AlwaysPre[int] }

func (readRegAct) String() string { return "Read()" }
func (readRegAct) Invoke(r *rpcRegister) stateful.Observation[int] {
	got := r.read()
	return stateful.Observe(fmt.Sprintf("%d", got), func(m *int) error {
		if *m != got {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

// TestParallelObserveIndeterminate demonstrates linearizability verification with
// ambiguous/timed-out concurrent RPCs (and FinalSnapshot).
// Tip: run with HOMUN_HTML_TIMELINE=1 to inspect a visual swimlane timeline on failures.
func TestParallelObserveIndeterminate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		applyOnTimeout bool
	}{
		{"applied_before_timeout", true},
		{"dropped_before_timeout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := stateful.ParallelConfig[*rpcRegister, int]{
				Config: stateful.Config[*rpcRegister, int]{
					NewSUT:   func() *rpcRegister { return &rpcRegister{applyOnTimeout: tc.applyOnTimeout} },
					NewModel: func() int { return 0 },
					Actions: []stateful.ActionSpec[*rpcRegister, int]{
						stateful.StaticSpec[*rpcRegister, int]("WriteAmbiguous", 2, gen.IntRange(1, 5).Map(func(v int) writeTimeoutAct {
							return writeTimeoutAct{v: v}
						})),
						stateful.StaticSpec[*rpcRegister, int]("Read", 2, gen.Const(readRegAct{})),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   0,
				MaxParallelSteps: 3,
				ParallelRetries:  3,
				CloneModel:       func(m int) int { return m },
				EqualModel:       func(a, b int) bool { return a == b },
				FinalSnapshot: func(r *rpcRegister) func(int) error {
					snap := r.read()
					return func(finalM int) error {
						if snap != finalM {
							return fmt.Errorf("final register=%d != model=%d", snap, finalM)
						}
						return nil
					}
				},
			}
			stateful.RunParallel(t, cfg, homun.WithChecks(25), homun.WithSeed(1))
		})
	}
}
