package stateful_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type buggyQueue struct {
	items []int
}

func (q *buggyQueue) Push(v int) {
	q.items = append(q.items, v)
	// Hidden bug triggered only when queue reaches depth >= 12.
	if len(q.items) >= 12 {
		q.items[0] = -1
	}
}

func (q *buggyQueue) Pop() (int, bool) {
	if len(q.items) == 0 {
		return 0, false
	}
	v := q.items[0]
	q.items = q.items[1:]
	return v, true
}

func (q *buggyQueue) Clear() {
	q.items = nil
}

type queuePush struct {
	stateful.AlwaysPre[[]int]
	V int
}

func (a queuePush) String() string { return fmt.Sprintf("Push(%d)", a.V) }
func (a queuePush) Invoke(s *buggyQueue) stateful.Observation[[]int] {
	s.Push(a.V)
	return stateful.Observe("ok", func(m *[]int) error {
		*m = append(*m, a.V)
		return nil
	})
}

type queuePop struct{}

func (queuePop) String() string   { return "Pop()" }
func (queuePop) Pre(m []int) bool { return len(m) > 0 }
func (queuePop) Invoke(s *buggyQueue) stateful.Observation[[]int] {
	got, ok := s.Pop()
	return stateful.Observe(fmt.Sprintf("(%d,%v)", got, ok), func(m *[]int) error {
		if !ok || len(*m) == 0 {
			return fmt.Errorf("unexpected empty pop")
		}
		want := (*m)[0]
		*m = (*m)[1:]
		if got != want {
			return fmt.Errorf("got %d want %d", got, want)
		}
		return nil
	})
}

type queueClear struct {
	stateful.AlwaysPre[[]int]
}

func (queueClear) String() string { return "Clear()" }
func (queueClear) Invoke(s *buggyQueue) stateful.Observation[[]int] {
	s.Clear()
	return stateful.Observe("ok", func(m *[]int) error {
		*m = nil
		return nil
	})
}

func TestStatefulTargetedQueueDepth(t *testing.T) {
	cfg := stateful.Config[*buggyQueue, []int]{
		MaxSteps: 30,
		NewSUT:   func() *buggyQueue { return &buggyQueue{} },
		NewModel: func() []int { return nil },
		CheckInvariant: func(s *buggyQueue, m []int) error {
			if len(s.items) != len(m) {
				return fmt.Errorf("len mismatch: sut=%d model=%d", len(s.items), len(m))
			}
			for i := range m {
				if s.items[i] != m[i] {
					return fmt.Errorf("item[%d] mismatch: sut=%d model=%d", i, s.items[i], m[i])
				}
			}
			return nil
		},
		AfterStep: func(ht *homun.T, _ *buggyQueue, m []int) {
			ht.Target(float64(len(m)))
		},
		Actions: []stateful.ActionSpec[*buggyQueue, []int]{
			stateful.StaticSpec[*buggyQueue, []int]("Push", 1, gen.IntRange(0, 100).Map(func(v int) queuePush { return queuePush{V: v} })),
			stateful.StaticSpec[*buggyQueue, []int]("Pop", 1, gen.Const(queuePop{})),
			stateful.StaticSpec[*buggyQueue, []int]("Clear", 1, gen.Const(queueClear{})),
		},
	}

	prop := stateful.Property(cfg)
	const seeds = 30
	targetedFound := 0
	randomFound := 0
	var sampleReplay string
	for seed := uint64(1); seed <= seeds; seed++ {
		resT := homun.Run("queue_depth", prop, homun.WithSeed(seed), homun.WithChecks(300))
		if !resT.Passed {
			targetedFound++
			if sampleReplay == "" {
				sampleReplay = resT.Replay
				// Verify shrunk trace is minimal: 12 Push(0) steps.
				if len(resT.Logs) != 12 {
					t.Errorf("seed %d: expected shrunk log of 12 steps, got %d:\n%s", seed, len(resT.Logs), strings.Join(resT.Logs, "\n"))
				}
			}
		}
		resR := homun.Run("queue_depth", prop, homun.WithSeed(seed), homun.WithChecks(300), homun.WithNoTargeting())
		if !resR.Passed {
			randomFound++
		}
	}
	t.Logf("stateful queue depth >= 12 (300 checks, %d seeds): targeted=%d, random=%d", seeds, targetedFound, randomFound)
	if targetedFound < seeds*75/100 {
		t.Fatalf("targeted found only %d/%d seeds (want >= 75%%)", targetedFound, seeds)
	}
	if targetedFound <= randomFound {
		t.Fatalf("targeted (%d) did not outperform random (%d)", targetedFound, randomFound)
	}

	// Verify strict Replay against a fixed SUT passes cleanly.
	fixedCfg := cfg
	fixedCfg.CheckInvariant = nil
	homun.Replay(t, sampleReplay, stateful.Property(fixedCfg), homun.WithIgnorePropHash())
}

func TestStatefulAfterStepSkipsFalsePreAndGuardsPanics(t *testing.T) {
	t.Run("skipped_pre_does_not_call_AfterStep", func(t *testing.T) {
		afterCalls := 0
		cfg := stateful.Config[*buggyQueue, []int]{
			MaxSteps: 5,
			NewSUT:   func() *buggyQueue { return &buggyQueue{} },
			NewModel: func() []int { return nil },
			AfterStep: func(ht *homun.T, _ *buggyQueue, m []int) {
				afterCalls++
				ht.Target(float64(len(m)))
			},
			Actions: []stateful.ActionSpec[*buggyQueue, []int]{
				// Pre is always false because model starts empty and nothing pushes!
				stateful.StaticSpec[*buggyQueue, []int]("Pop", 1, gen.Const(queuePop{})),
			},
		}
		res := homun.Run("skip_pre", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(10))
		if !res.Passed {
			t.Fatalf("unexpected failure: %s", res.FailureReport)
		}
		// Exactly 1 AfterStep(init) per check, 0 for skipped Pop steps.
		if afterCalls != 10 {
			t.Fatalf("AfterStep called %d times, want exactly 10 (init only)", afterCalls)
		}
	})

	t.Run("AfterStep_panic_classified_as_model_panic", func(t *testing.T) {
		cfg := stateful.Config[*buggyQueue, []int]{
			MaxSteps: 5,
			NewSUT:   func() *buggyQueue { return &buggyQueue{} },
			NewModel: func() []int { return nil },
			AfterStep: func(_ *homun.T, _ *buggyQueue, _ []int) {
				panic("bad metric")
			},
			Actions: []stateful.ActionSpec[*buggyQueue, []int]{
				stateful.StaticSpec[*buggyQueue, []int]("Clear", 1, gen.Const(queueClear{})),
			},
		}
		res := homun.Run("afterstep_panic", stateful.Property(cfg), homun.WithSeed(1), homun.WithChecks(5))
		if res.Passed {
			t.Fatal("expected failure on AfterStep panic")
		}
		if !strings.Contains(res.FailureSig, "stateful:model_panic:AfterStep") {
			t.Fatalf("expected FailureSig containing stateful:model_panic:AfterStep, got %q", res.FailureSig)
		}
	})
}
