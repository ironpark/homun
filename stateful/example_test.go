package stateful_test

import (
	"fmt"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type counterSUT struct{ n int }

type addAction struct {
	stateful.AlwaysPre[int]
	delta int
}

func (a addAction) String() string { return fmt.Sprintf("Add(%d)", a.delta) }
func (a addAction) Invoke(sut *counterSUT) stateful.Observation[int] {
	sut.n += a.delta
	got := sut.n
	return stateful.Observe(fmt.Sprintf("Add(%d) -> %d", a.delta, got), func(m *int) error {
		*m += a.delta
		if got != *m {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

func ExampleProperty() {
	cfg := stateful.Config[*counterSUT, int]{
		MaxSteps: 15,
		NewSUT:   func() *counterSUT { return &counterSUT{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*counterSUT, int]{
			stateful.StaticSpec[*counterSUT, int]("Add", 1, gen.IntRange(1, 5).Map(func(d int) addAction {
				return addAction{delta: d}
			})),
		},
	}

	res := homun.Run("counter_stateful", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(30))
	fmt.Printf("passed=%v checks=%d\n", res.Passed, res.Checks)
	// Output:
	// passed=true checks=30
}
