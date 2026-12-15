package stateful_test

import (
	"fmt"
	"sync"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type exCounter struct {
	mu sync.Mutex
	n  int
}

func (c *exCounter) Add(delta int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += delta
	return c.n
}

type exAddAct struct {
	stateful.AlwaysPre[int]
	delta int
}

func (a exAddAct) String() string { return fmt.Sprintf("Add(%d)", a.delta) }
func (a exAddAct) Invoke(c *exCounter) stateful.Observation[int] {
	got := c.Add(a.delta)
	return stateful.Observe(fmt.Sprintf("%d", got), func(m *int) error {
		*m += a.delta
		if got != *m {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

func ExampleProperty() {
	cfg := stateful.Config[*exCounter, int]{
		MaxSteps: 15,
		NewSUT:   func() *exCounter { return &exCounter{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*exCounter, int]{
			stateful.StaticSpec[*exCounter, int]("Add", 1, gen.IntRange(1, 5).Map(func(d int) exAddAct {
				return exAddAct{delta: d}
			})),
		},
	}

	res := homun.Run("counter_model", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(30))
	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

type exTimeoutAct struct {
	stateful.AlwaysPre[int]
	delta int
}

func (a exTimeoutAct) String() string { return fmt.Sprintf("AddTimeout(%d)", a.delta) }
func (a exTimeoutAct) Invoke(c *exCounter) stateful.Observation[int] {
	// Simulate an RPC that succeeded on the server before timing out on the client.
	_ = c.Add(a.delta)
	return stateful.ObserveIndeterminate("timeout", func(m *int) error {
		*m += a.delta
		return nil
	})
}

func ExampleObserveIndeterminate() {
	cfg := stateful.ParallelConfig[*exCounter, int]{
		Config: stateful.Config[*exCounter, int]{
			NewSUT:   func() *exCounter { return &exCounter{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*exCounter, int]{
				stateful.StaticSpec[*exCounter, int]("AddTimeout", 1, gen.Const(exTimeoutAct{delta: 1})),
				stateful.StaticSpec[*exCounter, int]("Add", 1, gen.Const(exAddAct{delta: 1})),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 2,
		ParallelRetries:  3,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
		FinalSnapshot: func(c *exCounter) func(int) error {
			got := c.Add(0)
			return func(finalM int) error {
				if got != finalM {
					return fmt.Errorf("final sut=%d model=%d", got, finalM)
				}
				return nil
			}
		},
	}

	res := homun.Run("indeterminate_parallel", stateful.ParallelProperty(cfg), homun.WithSeed(1), homun.WithChecks(15))
	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}
