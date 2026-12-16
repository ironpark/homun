package stateful_test

import (
	"fmt"
	"maps"
	"slices"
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

func ExampleStaticRule() {
	cfg := stateful.Config[*exCounter, int]{
		MaxSteps: 15,
		NewSUT:   func() *exCounter { return &exCounter{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*exCounter, int]{
			stateful.StaticRule("Add", 1, gen.IntRange(1, 5),
				func(sut *exCounter, delta int) int { return sut.Add(delta) },
				func(m *int, delta int, got int) error {
					*m += delta
					if got != *m {
						return fmt.Errorf("got %d, want %d", got, *m)
					}
					return nil
				},
			),
		},
	}

	res := homun.Run("static_rule_counter", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(30))
	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleRule() {
	type logSUT struct {
		entries [][]byte
	}
	type logModel struct {
		count int
	}

	appendRule := stateful.Rule("Append", 2,
		func(_ logModel) homun.Gen[[]byte] { return gen.Bytes(1, 4) },
		func(sut *logSUT, payload []byte) int {
			// Even if the SUT mutates payload in place, CloneArgs keeps the model's copy isolated.
			payload[0] ^= 0xff
			sut.entries = append(sut.entries, slices.Clone(payload))
			return len(sut.entries)
		},
		func(m *logModel, _ []byte, gotLen int) error {
			m.count++
			if gotLen != m.count {
				return fmt.Errorf("len=%d want %d", gotLen, m.count)
			}
			return nil
		},
		stateful.RuleOpts[logModel, []byte]{
			Pre:       func(m logModel, _ []byte) bool { return m.count < 10 },
			CloneArgs: slices.Clone[[]byte],
		},
	)

	cfg := stateful.Config[*logSUT, logModel]{
		MaxSteps: 12,
		NewSUT:   func() *logSUT { return &logSUT{} },
		NewModel: func() logModel { return logModel{} },
		Actions:  []stateful.ActionSpec[*logSUT, logModel]{appendRule},
	}

	res := homun.Run("rule_with_opts", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(20))
	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

type exSessStore struct {
	mu     sync.Mutex
	nextID int
	data   map[string]int
}

func newExSessStore() *exSessStore {
	return &exSessStore{data: make(map[string]int)}
}

func (s *exSessStore) Create(v int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("s%d", s.nextID)
	s.data[id] = v
	return id
}

func (s *exSessStore) Get(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[id]
	return v, ok
}

func (s *exSessStore) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.data[id]
	delete(s.data, id)
	return ok
}

func ExampleBundleRule() {
	type model struct {
		ids  stateful.Bundle[string]
		vals map[string]int
	}
	type getRes struct {
		val int
		ok  bool
	}

	cfg := stateful.ParallelConfig[*exSessStore, model]{
		Config: stateful.Config[*exSessStore, model]{
			NewSUT:   newExSessStore,
			NewModel: func() model { return model{vals: make(map[string]int)} },
			Actions: []stateful.ActionSpec[*exSessStore, model]{
				stateful.StaticRule("Create", 3, gen.IntRange(1, 10),
					func(s *exSessStore, v int) string { return s.Create(v) },
					func(m *model, v int, id string) error {
						m.ids.Add(id)
						m.vals[id] = v
						return nil
					},
				),
				stateful.BundleRule("Get", 3,
					func(m model) stateful.Bundle[string] { return m.ids },
					nil,
					func(s *exSessStore, id string, _ struct{}) getRes {
						v, ok := s.Get(id)
						return getRes{val: v, ok: ok}
					},
					func(m *model, id string, _ struct{}, got getRes) error {
						want, ok := m.vals[id]
						if got.ok != ok || (ok && got.val != want) {
							return fmt.Errorf("get(%s)=(%d,%v) want (%d,%v)", id, got.val, got.ok, want, ok)
						}
						return nil
					},
				),
				stateful.BundleRule("Delete", 2,
					func(m model) stateful.Bundle[string] { return m.ids },
					nil,
					func(s *exSessStore, id string, _ struct{}) bool { return s.Delete(id) },
					func(m *model, id string, _ struct{}, deleted bool) error {
						_, existed := m.vals[id]
						if deleted != existed {
							return fmt.Errorf("delete(%s)=%v want %v", id, deleted, existed)
						}
						delete(m.vals, id)
						m.ids.Remove(id)
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 2,
		ParallelRetries:  3,
		CloneModel: func(m model) model {
			return model{ids: m.ids.Clone(), vals: maps.Clone(m.vals)}
		},
		EqualModel: func(a, b model) bool {
			return a.ids.Equal(b.ids) && maps.Equal(a.vals, b.vals)
		},
	}

	res := homun.Run("bundle_rule_parallel", stateful.ParallelProperty(cfg), homun.WithSeed(1), homun.WithChecks(20))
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

type exAmbiguousRes struct {
	val      int
	timedOut bool
}

func (r exAmbiguousRes) IsIndeterminate() bool { return r.timedOut }

func ExampleIndeterminateResult() {
	cfg := stateful.ParallelConfig[*exCounter, int]{
		Config: stateful.Config[*exCounter, int]{
			NewSUT:   func() *exCounter { return &exCounter{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*exCounter, int]{
				stateful.StaticRule("AddWithTimeout", 1, gen.Const(1),
					func(c *exCounter, delta int) exAmbiguousRes {
						_ = c.Add(delta) // applied on server, but client saw timeout
						return exAmbiguousRes{timedOut: true}
					},
					func(m *int, delta int, _ exAmbiguousRes) error {
						*m += delta
						return nil
					},
				),
				stateful.StaticRule("Read", 1, gen.Const(struct{}{}),
					func(c *exCounter, _ struct{}) exAmbiguousRes {
						return exAmbiguousRes{val: c.Add(0)}
					},
					func(m *int, _ struct{}, got exAmbiguousRes) error {
						if got.val != *m {
							return fmt.Errorf("got %d, want %d", got.val, *m)
						}
						return nil
					},
				),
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

	res := homun.Run("indeterminate_result_rule", stateful.ParallelProperty(cfg), homun.WithSeed(1), homun.WithChecks(15))
	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}
