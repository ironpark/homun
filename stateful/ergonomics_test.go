package stateful_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
	"github.com/ironpark/homun/stateful"
)

func assertPanicsWith(t *testing.T, substr string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic containing %q, got no panic", substr)
		}
		if !strings.Contains(fmt.Sprint(r), substr) {
			t.Fatalf("expected panic containing %q, got %q", substr, fmt.Sprint(r))
		}
	}()
	fn()
}

// =============================================================================
// 1. Unified Config.Init & Config.CloseSUTErr
// =============================================================================

func TestConfigInitAndCloseSUTErrValidation(t *testing.T) {
	noopAction := stateful.NoArgRule(
		"Noop", 1,
		func(sut *int) int { return *sut },
		func(m *int, res int) error { return nil },
	)

	assertPanicsWith(t, "Config.NewSUT", func() {
		stateful.Property(stateful.Config[*int, int]{
			Actions: []stateful.ActionSpec[*int, int]{noopAction},
		})
	})
	assertPanicsWith(t, "mutually exclusive", func() {
		stateful.Property(stateful.Config[*int, int]{
			Init:    func(t *homun.T) (*int, int) { v := 0; return &v, 0 },
			NewSUT:  func() *int { v := 0; return &v },
			Actions: []stateful.ActionSpec[*int, int]{noopAction},
		})
	})
	assertPanicsWith(t, "mutually exclusive", func() {
		stateful.Property(stateful.Config[*int, int]{
			Init:     func(t *homun.T) (*int, int) { v := 0; return &v, 0 },
			NewModel: func() int { return 0 },
			Actions:  []stateful.ActionSpec[*int, int]{noopAction},
		})
	})
	assertPanicsWith(t, "CloseSUTErr", func() {
		stateful.Property(stateful.Config[*int, int]{
			Init:        func(t *homun.T) (*int, int) { v := 0; return &v, 0 },
			CloseSUT:    func(*int) {},
			CloseSUTErr: func(*int) error { return nil },
			Actions:     []stateful.ActionSpec[*int, int]{noopAction},
		})
	})
}

type boundedCounterSUT struct {
	mu       sync.Mutex
	val      int
	capacity int
	buggy    bool
	closed   bool
}

func (c *boundedCounterSUT) add(delta int) int {
	if c.buggy {
		// Deliberate race / overflow bug when buggy is true.
		cur := c.val
		if cur+delta <= c.capacity {
			c.val = cur + delta
		}
		return c.val
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.val+delta <= c.capacity {
		c.val += delta
	}
	return c.val
}

func (c *boundedCounterSUT) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.val
}

type boundedCounterModel struct {
	val      int
	capacity int
}

func TestConfigInitSequentialWithWorkersAndReplay(t *testing.T) {
	// 1. Passing run with Config.Init drawing initial state + capacity under WithWorkers(4).
	var opened, closed atomic.Int64
	passCfg := stateful.Config[*boundedCounterSUT, boundedCounterModel]{
		MaxSteps: 15,
		Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
			capacity := ht.Draw("capacity", gen.IntRange(5, 30))
			start := ht.Draw("start", gen.IntRange(0, capacity))
			opened.Add(1)
			return &boundedCounterSUT{val: start, capacity: capacity}, boundedCounterModel{val: start, capacity: capacity}
		},
		CloseSUTErr: func(s *boundedCounterSUT) error {
			s.closed = true
			closed.Add(1)
			return nil
		},
		Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
			stateful.StaticRule(
				"Add", 2,
				gen.IntRange(1, 5),
				func(s *boundedCounterSUT, d int) int { return s.add(d) },
				func(m *boundedCounterModel, d int, got int) error {
					if m.val+d <= m.capacity {
						m.val += d
					}
					if got != m.val {
						return fmt.Errorf("got %d, want %d", got, m.val)
					}
					return nil
				},
			),
			stateful.NoArgRule(
				"Get", 1,
				func(s *boundedCounterSUT) int { return s.get() },
				func(m *boundedCounterModel, got int) error {
					if got != m.val {
						return fmt.Errorf("get=%d, want %d", got, m.val)
					}
					return nil
				},
			),
		},
	}
	stateful.Run(t, passCfg, homun.WithChecks(60), homun.WithSeed(42), homun.WithWorkers(4), homun.WithNoCache())
	if closed.Load() < 60 || opened.Load() != closed.Load() {
		t.Fatalf("expected CloseSUTErr to match all Init calls (>=60), got opened=%d closed=%d", opened.Load(), closed.Load())
	}

	// 2. Failing run where bug depends on Init-drawn capacity; verify shrink + strict Replay.
	bugCfg := func(enableBug bool) stateful.Config[*boundedCounterSUT, boundedCounterModel] {
		return stateful.Config[*boundedCounterSUT, boundedCounterModel]{
			MaxSteps: 12,
			Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
				capacity := ht.Draw("capacity", gen.IntRange(3, 20))
				return &boundedCounterSUT{capacity: capacity}, boundedCounterModel{capacity: capacity}
			},
			Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
				stateful.StaticRule(
					"Add", 1,
					gen.IntRange(1, 6),
					func(s *boundedCounterSUT, d int) int {
						s.mu.Lock()
						defer s.mu.Unlock()
						if enableBug && s.capacity >= 7 && s.val+d >= 7 {
							s.val = -1 // bug triggered only when capacity >= 7 and sum >= 7
							return s.val
						}
						if s.val+d <= s.capacity {
							s.val += d
						}
						return s.val
					},
					func(m *boundedCounterModel, d int, got int) error {
						if m.val+d <= m.capacity {
							m.val += d
						}
						if got != m.val {
							return fmt.Errorf("got %d, want %d", got, m.val)
						}
						return nil
					},
				),
			},
		}
	}

	res := homun.Run("init_seq_bug", stateful.Property(bugCfg(true)), homun.WithChecks(100), homun.WithSeed(7))
	if res.Passed {
		t.Fatalf("expected Init-dependent sequential bug to fail")
	}
	if res.FailureSig != "id=stateful:spec:Add" {
		t.Fatalf("unexpected failure sig: %q", res.FailureSig)
	}
	// Fixed SUT must pass strict Replay on the shrunk token.
	homun.Replay(t, res.Replay, stateful.Property(bugCfg(false)), homun.WithIgnorePropHash())
}

func TestConfigInitParallelRetriesAndStrictReplay(t *testing.T) {
	// Verify that on RunParallel retries (attempt >= 1), Config.Init replays the exact
	// choices drawn on attempt 0 so every retry sees identical initial config!
	var (
		mu             sync.Mutex
		seenCapsPerRun = make(map[int]bool)
		retryInitCalls atomic.Int64
	)

	makeCfg := func(nonLinearizable bool, trackRetries bool) stateful.ParallelConfig[*boundedCounterSUT, boundedCounterModel] {
		return stateful.ParallelConfig[*boundedCounterSUT, boundedCounterModel]{
			Config: stateful.Config[*boundedCounterSUT, boundedCounterModel]{
				Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
					capVal := ht.Draw("capacity", gen.IntRange(4, 20))
					start := ht.Draw("start", gen.IntRange(0, 3))
					_ = ht.TempDir() // also verify retry cleanups run safely after attempt ends
					if trackRetries {
						retryInitCalls.Add(1)
						mu.Lock()
						seenCapsPerRun[capVal] = true
						mu.Unlock()
					}
					return &boundedCounterSUT{
						val:      start,
						capacity: capVal,
						buggy:    false,
					}, boundedCounterModel{val: start, capacity: capVal}
				},
				Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
					stateful.StaticRule(
						"Add", 2,
						gen.IntRange(1, 3),
						func(s *boundedCounterSUT, d int) int {
							if nonLinearizable {
								s.mu.Lock()
								// Return a bogus value that violates capacity-aware model once val+d >= 5.
								if s.val+d <= s.capacity {
									s.val += d
								}
								v := s.val
								s.mu.Unlock()
								if v >= 5 {
									return v + 99
								}
								return v
							}
							return s.add(d)
						},
						func(m *boundedCounterModel, d int, got int) error {
							if m.val+d <= m.capacity {
								m.val += d
							}
							if got != m.val {
								return fmt.Errorf("got %d, want %d", got, m.val)
							}
							return nil
						},
					),
					stateful.NoArgRule(
						"Get", 1,
						func(s *boundedCounterSUT) int { return s.get() },
						func(m *boundedCounterModel, got int) error {
							if got != m.val {
								return fmt.Errorf("get=%d, want %d", got, m.val)
							}
							return nil
						},
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   2,
			MaxParallelSteps: 3,
			ParallelRetries:  4,
			ShrinkRetries:    4,
			CloneModel:       func(m boundedCounterModel) boundedCounterModel { return m },
			EqualModel:       func(a, b boundedCounterModel) bool { return a == b },
			HashModel: func(m boundedCounterModel) uint64 {
				h := stateful.NewModelHasher()
				h.WriteInt(m.val)
				h.WriteInt(m.capacity)
				return h.Sum64()
			},
		}
	}

	// 1. Single-check run verifies all retries inside one plan see the exact same Init capacity.
	res1 := homun.Run("init_par_single", stateful.ParallelProperty(makeCfg(false, true)), homun.WithChecks(1), homun.WithSeed(101))
	if !res1.Passed {
		t.Fatalf("expected linearizable parallel run with Init to pass, got:\n%s", res1.FailureReport)
	}
	if len(seenCapsPerRun) != 1 {
		t.Fatalf("expected all retries within one check to replay identical capacity, saw %d distinct values: %v", len(seenCapsPerRun), seenCapsPerRun)
	}

	// 2. Multi-check linearizable run passes (including multiple retries).
	stateful.RunParallel(t, makeCfg(false, false), homun.WithChecks(20), homun.WithSeed(102))

	// 3. Buggy SUT fails, shrinks, and strict Replay passes on fixed SUT (and reproduces on buggy SUT).
	failRes := homun.Run("init_par_bug", stateful.ParallelProperty(makeCfg(true, false)), homun.WithChecks(50), homun.WithSeed(103))
	if failRes.Passed {
		t.Fatalf("expected buggy parallel SUT with Init to fail")
	}
	// Fixed SUT passes strict Replay with zero schema mismatch.
	homun.Replay(t, failRes.Replay, stateful.ParallelProperty(makeCfg(false, false)), homun.WithIgnorePropHash())

	// Buggy SUT reproduces under strict EvalStrictReplay with exact SchemaStatus == OutcomePass.
	ev, err := testhook.EvalStrictReplay("init_par_bug", stateful.ParallelProperty(makeCfg(true, false)), failRes.Replay)
	if err != nil {
		t.Fatalf("EvalStrictReplay failed: %v", err)
	}
	if ev.Outcome != tape.OutcomeFail || ev.SchemaStatus != tape.OutcomePass {
		t.Fatalf("expected Fail + SchemaPass on strict replay, got outcome=%s schema=%s", ev.Outcome, ev.SchemaStatus)
	}
}

func TestConfigInitParallelZeroDrawsAndSyncTest(t *testing.T) {
	// Zero-draw Init inside UseSyncTest parallel bubble.
	cfg := stateful.ParallelConfig[*boundedCounterSUT, boundedCounterModel]{
		Config: stateful.Config[*boundedCounterSUT, boundedCounterModel]{
			Init: func(_ *homun.T) (*boundedCounterSUT, boundedCounterModel) {
				return &boundedCounterSUT{capacity: 100}, boundedCounterModel{capacity: 100}
			},
			Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
				stateful.StaticRule(
					"Add", 1,
					gen.IntRange(1, 3),
					func(s *boundedCounterSUT, d int) int { return s.add(d) },
					func(m *boundedCounterModel, d int, got int) error {
						m.val += d
						if got != m.val {
							return fmt.Errorf("got %d, want %d", got, m.val)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxParallelSteps: 3,
		ParallelRetries:  3,
		UseSyncTest:      true,
		CloneModel:       func(m boundedCounterModel) boundedCounterModel { return m },
		EqualModel:       func(a, b boundedCounterModel) bool { return a == b },
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(10), homun.WithSeed(99))
}

func TestConfigCloseSUTErrSequentialAndParallel(t *testing.T) {
	noop := stateful.NoArgRule(
		"Noop", 1,
		func(s *int) int { return *s },
		func(m *int, r int) error { return nil },
	)

	// 1. Sequential default FailureID.
	seqDefault := homun.Run("close_seq_default", stateful.Property(stateful.Config[*int, int]{
		MaxSteps:    3,
		Init:        func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
		CloseSUTErr: func(*int) error { return errors.New("unclosed handle") },
		Actions:     []stateful.ActionSpec[*int, int]{noop},
	}), homun.WithChecks(5), homun.WithSeed(1))
	if seqDefault.Passed || seqDefault.FailureSig != "id=stateful:close_sut" {
		t.Fatalf("expected id=stateful:close_sut, got passed=%v sig=%q\n%s", seqDefault.Passed, seqDefault.FailureSig, seqDefault.FailureReport)
	}

	// 2. Sequential custom FailureID via homun.WithFailureID.
	seqCustom := homun.Run("close_seq_custom", stateful.Property(stateful.Config[*int, int]{
		MaxSteps: 3,
		Init:     func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
		CloseSUTErr: func(*int) error {
			return fmt.Errorf("teardown: %w", homun.WithFailureID("storage:fd_leak", errors.New("leaked fd")))
		},
		Actions: []stateful.ActionSpec[*int, int]{noop},
	}), homun.WithChecks(5), homun.WithSeed(1))
	if seqCustom.Passed || seqCustom.FailureSig != "id=storage:fd_leak" {
		t.Fatalf("expected id=storage:fd_leak, got passed=%v sig=%q\n%s", seqCustom.Passed, seqCustom.FailureSig, seqCustom.FailureReport)
	}

	// 3. Parallel default FailureID (even though history is linearizable!).
	parDefault := homun.Run("close_par_default", stateful.ParallelProperty(stateful.ParallelConfig[*int, int]{
		Config: stateful.Config[*int, int]{
			Init:        func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
			CloseSUTErr: func(*int) error { return errors.New("dirty shutdown") },
			Actions:     []stateful.ActionSpec[*int, int]{noop},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(5), homun.WithSeed(2))
	if parDefault.Passed || parDefault.FailureSig != "id=stateful:parallel:close_sut" {
		t.Fatalf("expected id=stateful:parallel:close_sut, got passed=%v sig=%q\n%s", parDefault.Passed, parDefault.FailureSig, parDefault.FailureReport)
	}

	// 4. Parallel custom FailureID.
	parCustom := homun.Run("close_par_custom", stateful.ParallelProperty(stateful.ParallelConfig[*int, int]{
		Config: stateful.Config[*int, int]{
			Init: func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
			CloseSUTErr: func(*int) error {
				return homun.WithFailureID("pool:orphan_conn", errors.New("1 conn still open"))
			},
			Actions: []stateful.ActionSpec[*int, int]{noop},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(5), homun.WithSeed(2))
	if parCustom.Passed || parCustom.FailureSig != "id=pool:orphan_conn" {
		t.Fatalf("expected id=pool:orphan_conn, got passed=%v sig=%q\n%s", parCustom.Passed, parCustom.FailureSig, parCustom.FailureReport)
	}

	// 5. Parallel CloseSUTErr still fails even when prefix hits ObserveIndeterminate!
	indetSpec := stateful.ActionSpec[*int, int]{
		Name:   "Indet",
		Weight: 1,
		Gen: func(int) homun.Gen[stateful.Action[*int, int]] {
			return gen.Const[stateful.Action[*int, int]](indetTestAction{})
		},
	}
	parIndetClose := homun.Run("close_par_indet", stateful.ParallelProperty(stateful.ParallelConfig[*int, int]{
		Config: stateful.Config[*int, int]{
			NewSUT:      func() *int { v := 0; return &v },
			NewModel:    func() int { return 0 },
			CloseSUTErr: func(*int) error { return homun.WithFailureID("close:after_indet", errors.New("corrupt WAL")) },
			Actions:     []stateful.ActionSpec[*int, int]{indetSpec},
		},
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 1,
		ParallelRetries:  1,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(10), homun.WithSeed(3))
	if parIndetClose.Passed || parIndetClose.FailureSig != "id=close:after_indet" {
		t.Fatalf("expected id=close:after_indet, got passed=%v sig=%q\n%s", parIndetClose.Passed, parIndetClose.FailureSig, parIndetClose.FailureReport)
	}
}

type indetTestAction struct{ stateful.AlwaysPre[int] }

func (indetTestAction) String() string { return "Indet()" }
func (indetTestAction) Invoke(*int) stateful.Observation[int] {
	return stateful.ObserveIndeterminate("timeout", func(*int) error { return nil })
}

// =============================================================================
// 2. FailureID Error Propagation
// =============================================================================

func TestFailureIDErrorPropagationSequentialAndParallel(t *testing.T) {
	// Sequential: step error with custom FailureID.
	resSeqStep := homun.Run("fid_seq_step", stateful.Property(stateful.Config[struct{}, int]{
		MaxSteps: 5,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.NoArgRule(
				"Fail", 1,
				func(struct{}) int { return 1 },
				func(*int, int) error {
					return fmt.Errorf("wrapped: %w", homun.WithFailureID("domain:bad_balance", errors.New("negative")))
				},
			),
		},
	}), homun.WithChecks(20), homun.WithSeed(10))
	if resSeqStep.Passed || resSeqStep.FailureSig != "id=domain:bad_balance" {
		t.Fatalf("expected id=domain:bad_balance, got passed=%v sig=%q", resSeqStep.Passed, resSeqStep.FailureSig)
	}

	// Sequential: init CheckInvariant with custom FailureID.
	resSeqInitInv := homun.Run("fid_seq_init_inv", stateful.Property(stateful.Config[struct{}, int]{
		MaxSteps: 3,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() int { return 0 },
		CheckInvariant: func(struct{}, int) error {
			return homun.WithFailureID("inv:init_broken", errors.New("init bad"))
		},
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.NoArgRule("Noop", 1, func(struct{}) int { return 0 }, func(*int, int) error { return nil }),
		},
	}), homun.WithChecks(10), homun.WithSeed(10))
	if resSeqInitInv.Passed || resSeqInitInv.FailureSig != "id=inv:init_broken" {
		t.Fatalf("expected id=inv:init_broken, got passed=%v sig=%q", resSeqInitInv.Passed, resSeqInitInv.FailureSig)
	}

	// Sequential: step CheckInvariant with custom FailureID.
	resSeqStepInv := homun.Run("fid_seq_step_inv", stateful.Property(stateful.Config[struct{}, int]{
		MaxSteps: 5,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() int { return 0 },
		CheckInvariant: func(_ struct{}, m int) error {
			if m >= 1 {
				return homun.WithFailureID("inv:step_broken", errors.New("step bad"))
			}
			return nil
		},
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.NoArgRule("Inc", 1, func(struct{}) int { return 1 }, func(m *int, _ int) error { *m++; return nil }),
		},
	}), homun.WithChecks(20), homun.WithSeed(10))
	if resSeqStepInv.Passed || resSeqStepInv.FailureSig != "id=inv:step_broken" {
		t.Fatalf("expected id=inv:step_broken, got passed=%v sig=%q", resSeqStepInv.Passed, resSeqStepInv.FailureSig)
	}

	// Parallel: init CheckInvariant with custom FailureID.
	resParInitInv := homun.Run("fid_par_init_inv", stateful.ParallelProperty(stateful.ParallelConfig[struct{}, int]{
		Config: stateful.Config[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			CheckInvariant: func(struct{}, int) error {
				return homun.WithFailureID("par:init_inv", errors.New("bad init"))
			},
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.NoArgRule("Noop", 1, func(struct{}) int { return 0 }, func(*int, int) error { return nil }),
			},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(10), homun.WithSeed(11))
	if resParInitInv.Passed || resParInitInv.FailureSig != "id=par:init_inv" {
		t.Fatalf("expected id=par:init_inv, got passed=%v sig=%q", resParInitInv.Passed, resParInitInv.FailureSig)
	}

	// Parallel: prefix step error with custom FailureID.
	// Use WithMaxFailures(2) so even if a 0-prefix-step plan fails in the parallel phase first,
	// homun also collects the prefix spec violation and verifies its custom FailureID.
	resParPrefixSpec := homun.Run("fid_par_prefix_spec", stateful.ParallelProperty(stateful.ParallelConfig[struct{}, int]{
		Config: stateful.Config[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.NoArgRule("FailPrefix", 1, func(struct{}) int { return 1 }, func(*int, int) error {
					return homun.WithFailureID("par:prefix_spec_custom", errors.New("bad prefix"))
				}),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 1,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(30), homun.WithSeed(12), homun.WithMaxFailures(2))
	foundPrefixSpecID := false
	for _, f := range resParPrefixSpec.Failures {
		if f.FailureSig == "id=par:prefix_spec_custom" {
			foundPrefixSpecID = true
		}
	}
	if resParPrefixSpec.Passed || !foundPrefixSpecID {
		t.Fatalf("expected id=par:prefix_spec_custom in failures, got passed=%v sig=%q failures=%+v",
			resParPrefixSpec.Passed, resParPrefixSpec.FailureSig, resParPrefixSpec.Failures)
	}

	// Parallel: prefix CheckInvariant with custom FailureID.
	resParPrefixInv := homun.Run("fid_par_prefix_inv", stateful.ParallelProperty(stateful.ParallelConfig[struct{}, int]{
		Config: stateful.Config[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			CheckInvariant: func(_ struct{}, m int) error {
				if m >= 1 {
					return homun.WithFailureID("par:prefix_inv_custom", errors.New("bad prefix inv"))
				}
				return nil
			},
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.NoArgRule("Inc", 1, func(struct{}) int { return 1 }, func(m *int, _ int) error { *m++; return nil }),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 1,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(30), homun.WithSeed(12), homun.WithMaxFailures(2))
	foundPrefixInvID := false
	for _, f := range resParPrefixInv.Failures {
		if f.FailureSig == "id=par:prefix_inv_custom" {
			foundPrefixInvID = true
		}
	}
	if resParPrefixInv.Passed || !foundPrefixInvID {
		t.Fatalf("expected id=par:prefix_inv_custom in failures, got passed=%v sig=%q failures=%+v",
			resParPrefixInv.Passed, resParPrefixInv.FailureSig, resParPrefixInv.Failures)
	}

	// Parallel: FinalSnapshot FinalErr with custom FailureID.
	resParFinalInv := homun.Run("fid_par_final_inv", stateful.ParallelProperty(stateful.ParallelConfig[struct{}, int]{
		Config: stateful.Config[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.NoArgRule("Inc", 1, func(struct{}) int { return 1 }, func(m *int, _ int) error { *m++; return nil }),
			},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		FinalSnapshot: func(struct{}) func(int) error {
			return func(int) error {
				return homun.WithFailureID("par:final_snapshot_custom", errors.New("quiescent mismatch"))
			}
		},
		CloneModel: func(m int) int { return m },
	}), homun.WithChecks(10), homun.WithSeed(13))
	if resParFinalInv.Passed || resParFinalInv.FailureSig != "id=par:final_snapshot_custom" {
		t.Fatalf("expected id=par:final_snapshot_custom, got passed=%v sig=%q\n%s", resParFinalInv.Passed, resParFinalInv.FailureSig, resParFinalInv.FailureReport)
	}
}

// =============================================================================
// 3. Cloner[T] Auto-Detection
// =============================================================================

type valClonerArg struct {
	Payload []byte
}

func (a valClonerArg) Clone() valClonerArg {
	return valClonerArg{Payload: slices.Clone(a.Payload)}
}

type ptrClonerArg struct {
	Payload []byte
}

func (a *ptrClonerArg) Clone() *ptrClonerArg {
	// Deliberately dereference receiver without nil guard to prove autoCloneFn guards nil pointers!
	return &ptrClonerArg{Payload: slices.Clone(a.Payload)}
}

type panickingClonerArg struct {
	failOnSecond bool
	clonedOnce   bool
}

func (a panickingClonerArg) Clone() panickingClonerArg {
	if a.clonedOnce && a.failOnSecond {
		panic("auto clone boom")
	}
	a.clonedOnce = true
	return a
}

func TestClonerAutoDetectionValueAndPointerReceivers(t *testing.T) {
	// 1. Value-receiver Cloner[T] auto-clones across Rule, StaticRule, BundleRule, StaticRuleErr, VoidRule.
	type store struct {
		saved [][]byte
		keys  []string
	}
	type model struct {
		saved [][]byte
		keys  stateful.Bundle[string]
	}

	valArgGen := gen.Bytes(0, 8).Map(func(b []byte) valClonerArg {
		return valClonerArg{Payload: b}
	})

	stateful.Run(t, stateful.Config[*store, model]{
		MaxSteps: 25,
		NewSUT:   func() *store { return &store{} },
		NewModel: func() model { return model{} },
		Actions: []stateful.ActionSpec[*store, model]{
			stateful.StaticRule(
				"PutStatic", 2,
				valArgGen,
				func(s *store, a valClonerArg) []byte {
					cp := slices.Clone(a.Payload)
					// Mutate input in-place! Without auto-cloning, model's a.Payload would be corrupted.
					for i := range a.Payload {
						a.Payload[i] ^= 0xff
					}
					s.saved = append(s.saved, cp)
					return cp
				},
				func(m *model, a valClonerArg, res []byte) error {
					if !bytes.Equal(res, a.Payload) {
						return fmt.Errorf("auto-clone failed in StaticRule: got %x, want %x", res, a.Payload)
					}
					m.saved = append(m.saved, slices.Clone(a.Payload))
					m.keys.Add(fmt.Sprintf("k%d", len(m.saved)))
					return nil
				},
			),
			stateful.StaticRuleErr(
				"PutStaticErr", 2,
				valArgGen,
				func(s *store, a valClonerArg) ([]byte, error) {
					cp := slices.Clone(a.Payload)
					for i := range a.Payload {
						a.Payload[i] ^= 0xaa
					}
					return cp, nil
				},
				func(m *model, a valClonerArg, res []byte, err error) error {
					if err != nil {
						return err
					}
					if !bytes.Equal(res, a.Payload) {
						return fmt.Errorf("auto-clone failed in StaticRuleErr: got %x, want %x", res, a.Payload)
					}
					return nil
				},
			),
			stateful.StaticBundleRule(
				"UpdateBundle", 2,
				func(m model) stateful.Bundle[string] { return m.keys },
				valArgGen,
				func(s *store, _ string, a valClonerArg) []byte {
					cp := slices.Clone(a.Payload)
					for i := range a.Payload {
						a.Payload[i] ^= 0x55
					}
					return cp
				},
				func(m *model, _ string, a valClonerArg, res []byte) error {
					if !bytes.Equal(res, a.Payload) {
						return fmt.Errorf("auto-clone failed in StaticBundleRule: got %x, want %x", res, a.Payload)
					}
					return nil
				},
			),
		},
	}, homun.WithPropID("cloner_val"), homun.WithChecks(40), homun.WithSeed(77), homun.WithNoCache())

	// 2. Pointer-receiver Cloner[*ptrClonerArg] including nil pointer safety!
	sawNil := false
	sawNonNil := false
	ptrArgGen := gen.PtrOrNil(0.5, gen.Bytes(1, 6).Map(func(b []byte) ptrClonerArg {
		return ptrClonerArg{Payload: b}
	}))
	stateful.Run(t, stateful.Config[struct{}, struct{}]{
		MaxSteps: 20,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[struct{}, struct{}]{
			stateful.StaticRule(
				"MutPtr", 1,
				ptrArgGen,
				func(_ struct{}, p *ptrClonerArg) []byte {
					if p == nil {
						return nil
					}
					cp := slices.Clone(p.Payload)
					for i := range p.Payload {
						p.Payload[i] ^= 0xff
					}
					return cp
				},
				func(_ *struct{}, p *ptrClonerArg, res []byte) error {
					if p == nil {
						sawNil = true
						if res != nil {
							return fmt.Errorf("expected nil res for nil arg")
						}
						return nil
					}
					sawNonNil = true
					if !bytes.Equal(res, p.Payload) {
						return fmt.Errorf("pointer Cloner failed: got %x, want %x", res, p.Payload)
					}
					return nil
				},
			),
		},
	}, homun.WithPropID("cloner_ptr"), homun.WithChecks(30), homun.WithSeed(78), homun.WithNoCache())
	if !sawNil || !sawNonNil {
		t.Fatalf("expected both nil and non-nil *ptrClonerArg cases exercised (sawNil=%v, sawNonNil=%v)", sawNil, sawNonNil)
	}

	// 3. Explicit WithCloneArgs overrides auto-detected Cloner[T].
	explicitCalled := false
	stateful.Run(t, stateful.Config[struct{}, struct{}]{
		MaxSteps: 5,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[struct{}, struct{}]{
			stateful.VoidRule(
				"Override", 1,
				valArgGen,
				func(struct{}, valClonerArg) {},
				func(*struct{}, valClonerArg) error { return nil },
				stateful.WithCloneArgs[struct{}](func(a valClonerArg) valClonerArg {
					explicitCalled = true
					return a.Clone()
				}),
			),
		},
	}, homun.WithPropID("cloner_override"), homun.WithChecks(5), homun.WithSeed(79), homun.WithNoCache())
	if !explicitCalled {
		t.Fatalf("expected explicit WithCloneArgs to override Cloner[T]")
	}

	// 4. Panic inside auto-detected Clone() at Invoke time is attributed to stateful:model_panic.
	panicRes := homun.Run("auto_clone_panic", stateful.Property(stateful.Config[struct{}, struct{}]{
		MaxSteps: 3,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[struct{}, struct{}]{
			stateful.StaticRule(
				"BadClone", 1,
				gen.Const(panickingClonerArg{failOnSecond: true}),
				func(struct{}, panickingClonerArg) int { return 0 },
				func(*struct{}, panickingClonerArg, int) error { return nil },
			),
		},
	}), homun.WithChecks(10), homun.WithSeed(80))
	if panicRes.Passed || panicRes.FailureSig != "id=stateful:model_panic:BadClone:CloneArgs" {
		t.Fatalf("expected id=stateful:model_panic:BadClone:CloneArgs, got passed=%v sig=%q\n%s",
			panicRes.Passed, panicRes.FailureSig, panicRes.FailureReport)
	}
}

// =============================================================================
// 4. Ergonomic Rule Constructors & Functional Options
// =============================================================================

type errKVStore struct {
	mu   sync.Mutex
	data map[string]int
}

func (k *errKVStore) put(key string, val int) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.data[key] = val
	return nil
}

func (k *errKVStore) get(key string) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.data[key]
	if !ok {
		return 0, errors.New("not found")
	}
	return v, nil
}

func (k *errKVStore) count() (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.data), nil
}

func (k *errKVStore) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.data)
}

type kvErrModel struct {
	data map[string]int
	keys stateful.Bundle[string]
}

func TestErgonomicRuleConstructorsAndOptions(t *testing.T) {
	keyGen := gen.OneOf("a", "b", "c", "d")
	type kvPair struct {
		K string
		V int
	}
	pairGen := homun.Custom(func(s *homun.Source) kvPair {
		return kvPair{K: s.Draw(keyGen), V: s.Draw(gen.IntRange(1, 50))}
	})

	var (
		sawMixedHit  atomic.Bool
		sawMixedMiss atomic.Bool
		sawFormat    atomic.Bool
		sawNoArgPre  atomic.Bool
	)

	cfg := stateful.Config[*errKVStore, kvErrModel]{
		MaxSteps: 30,
		Init: func(_ *homun.T) (*errKVStore, kvErrModel) {
			return &errKVStore{data: make(map[string]int)}, kvErrModel{data: make(map[string]int)}
		},
		Actions: []stateful.ActionSpec[*errKVStore, kvErrModel]{
			stateful.StaticRuleErr(
				"Put", 3,
				pairGen,
				func(s *errKVStore, p kvPair) (struct{}, error) {
					return struct{}{}, s.put(p.K, p.V)
				},
				func(m *kvErrModel, p kvPair, _ struct{}, err error) error {
					if err != nil {
						return err
					}
					m.data[p.K] = p.V
					m.keys.Add(p.K)
					return nil
				},
				stateful.WithPre(func(_ kvErrModel, p kvPair) bool { return p.V > 0 }),
				stateful.WithFormat[kvErrModel](func(p kvPair) string {
					sawFormat.Store(true)
					return fmt.Sprintf("Put(%s=%d)", p.K, p.V)
				}),
			),
			stateful.RuleErr(
				"GetExisting", 2,
				func(m kvErrModel) homun.Gen[string] { return m.keys.Gen() },
				func(s *errKVStore, k string) (int, error) { return s.get(k) },
				func(m *kvErrModel, k string, res int, err error) error {
					if err != nil {
						return fmt.Errorf("expected key %q to exist: %w", k, err)
					}
					if res != m.data[k] {
						return fmt.Errorf("get(%q)=%d, want %d", k, res, m.data[k])
					}
					return nil
				},
				stateful.WithPre(func(m kvErrModel, k string) bool { return m.keys.Contains(k) }),
			),
			stateful.NoArgRule(
				"Size", 1,
				func(s *errKVStore) int {
					n, _ := s.count()
					return n
				},
				func(m *kvErrModel, got int) error {
					if got != len(m.data) {
						return fmt.Errorf("size=%d, want %d", got, len(m.data))
					}
					return nil
				},
				stateful.WithNoArgPre(func(m kvErrModel) bool {
					sawNoArgPre.Store(true)
					return true
				}),
				stateful.WithNoArgFormat[kvErrModel](func() string { return "Size()" }),
			),
			stateful.NoArgRuleErr(
				"CountErr", 1,
				func(s *errKVStore) (int, error) { return s.count() },
				func(m *kvErrModel, got int, err error) error {
					if err != nil {
						return err
					}
					if got != len(m.data) {
						return fmt.Errorf("count=%d, want %d", got, len(m.data))
					}
					return nil
				},
			),
			stateful.VoidRule(
				"Clear", 1,
				gen.Const(struct{}{}),
				func(s *errKVStore, _ struct{}) { s.clear() },
				func(m *kvErrModel, _ struct{}) error {
					clear(m.data)
					for _, k := range m.keys.Items() {
						m.keys.Remove(k)
					}
					return nil
				},
			),
			stateful.StaticBundleRule(
				"Overwrite", 2,
				func(m kvErrModel) stateful.Bundle[string] { return m.keys },
				gen.IntRange(100, 200),
				func(s *errKVStore, k string, v int) error { return s.put(k, v) },
				func(m *kvErrModel, k string, v int, err error) error {
					if err != nil {
						return err
					}
					m.data[k] = v
					return nil
				},
				stateful.WithBundlePre(func(_ kvErrModel, _ string, v int) bool { return v >= 100 }),
				stateful.WithBundleFormat[kvErrModel](func(k string, v int) string { return fmt.Sprintf("Overwrite(%s=%d)", k, v) }),
			),
			stateful.MixedBundleRule(
				"LookupMixed", 3,
				func(m kvErrModel) stateful.Bundle[string] { return m.keys },
				0.5,
				gen.OneOf("missing_x", "missing_y"),
				nil, // 0 extra arg choices!
				func(s *errKVStore, k string, _ struct{}) int {
					v, err := s.get(k)
					if err != nil {
						return -1
					}
					return v
				},
				func(m *kvErrModel, k string, _ struct{}, res int) error {
					want, ok := m.data[k]
					if !ok {
						sawMixedMiss.Store(true)
						if res != -1 {
							return fmt.Errorf("lookup missing %q = %d, want -1", k, res)
						}
						return nil
					}
					sawMixedHit.Store(true)
					if res != want {
						return fmt.Errorf("lookup live %q = %d, want %d", k, res, want)
					}
					return nil
				},
			),
		},
	}

	stateful.Run(t, cfg, homun.WithChecks(60), homun.WithSeed(202), homun.WithNoCache())
	if !sawMixedHit.Load() || !sawMixedMiss.Load() {
		t.Fatalf("expected MixedBundleRule to exercise both live & synthetic handles (hit=%v, miss=%v)",
			sawMixedHit.Load(), sawMixedMiss.Load())
	}
	if !sawFormat.Load() || !sawNoArgPre.Load() {
		t.Fatalf("expected functional options to run (format=%v, noArgPre=%v)", sawFormat.Load(), sawNoArgPre.Load())
	}

	// Verify zero-tape termination across all ergonomic constructors.
	ev := testhook.EvalShrinkTape(stateful.Property(cfg), make([]uint64, 128))
	if ev.Outcome != tape.OutcomePass {
		t.Fatalf("all-zero tape must pass cleanly across all ergonomic constructors, got %s", ev.Outcome)
	}
}

func TestNoArgRuleDrawsZeroArgumentChoices(t *testing.T) {
	// With a single NoArgRule / NoArgRuleErr action, each Repeat step draws ONLY:
	//   1 continue bit + 1 action-kind index (Max=0) + 0 argument choices!
	// Verify exact choice count on a 1-step failing run.
	failOnFirst := func(spec stateful.ActionSpec[struct{}, int]) int {
		res := homun.Run("noarg_choices", stateful.Property(stateful.Config[struct{}, int]{
			MaxSteps: 3,
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions:  []stateful.ActionSpec[struct{}, int]{spec},
		}), homun.WithChecks(10), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("expected failure")
		}
		return res.MinChoices
	}

	c1 := failOnFirst(stateful.NoArgRule("Boom", 1, func(struct{}) int { return 1 }, func(*int, int) error {
		return errors.New("boom")
	}))
	c2 := failOnFirst(stateful.NoArgRuleErr("BoomErr", 1, func(struct{}) (int, error) { return 0, errors.New("err") }, func(*int, int, error) error {
		return errors.New("boom")
	}))
	// Minimum failing trace: [continue=1, actionIdx=0] => exactly 2 choices (0 arg choices!).
	if c1 != 2 || c2 != 2 {
		t.Fatalf("expected 2 choices (continue + actionIdx, 0 arg choices), got NoArgRule=%d NoArgRuleErr=%d", c1, c2)
	}
}

func TestSeqRuleAndStaticSeqRule(t *testing.T) {
	// 1. Works cleanly in sequential stateful.Run and catches spec bug with FailureID propagation.
	seqCfg := func(bug bool) stateful.Config[*boundedCounterSUT, int] {
		return stateful.Config[*boundedCounterSUT, int]{
			MaxSteps: 10,
			Init:     func(_ *homun.T) (*boundedCounterSUT, int) { return &boundedCounterSUT{capacity: 100}, 0 },
			Actions: []stateful.ActionSpec[*boundedCounterSUT, int]{
				stateful.StaticSeqRule(
					"AddStatic", 2,
					gen.IntRange(1, 5),
					func(s *boundedCounterSUT, m *int, d int) error {
						got := s.add(d)
						*m += d
						if bug && *m >= 6 {
							return homun.WithFailureID("seq:overflow", errors.New("simulated bug"))
						}
						if got != *m {
							return fmt.Errorf("got %d, want %d", got, *m)
						}
						return nil
					},
					stateful.WithPre(func(_ int, d int) bool { return d > 0 }),
				),
				stateful.SeqRule(
					"AddDynamic", 1,
					func(m int) homun.Gen[int] { return gen.IntRange(1, max(1, 10-m)) },
					func(s *boundedCounterSUT, m *int, d int) error {
						got := s.add(d)
						*m += d
						if got != *m {
							return fmt.Errorf("got %d, want %d", got, *m)
						}
						return nil
					},
				),
			},
		}
	}

	stateful.Run(t, seqCfg(false), homun.WithChecks(30), homun.WithSeed(301), homun.WithNoCache())
	failRes := homun.Run("seq_rule_bug", stateful.Property(seqCfg(true)), homun.WithChecks(50), homun.WithSeed(302))
	if failRes.Passed || failRes.FailureSig != "id=seq:overflow" {
		t.Fatalf("expected id=seq:overflow, got passed=%v sig=%q", failRes.Passed, failRes.FailureSig)
	}

	// 2. Passing SeqRule or StaticSeqRule to ParallelProperty panics eagerly!
	assertPanicsWith(t, "sequential-only", func() {
		stateful.ParallelProperty(stateful.ParallelConfig[*boundedCounterSUT, int]{
			Config:     seqCfg(false),
			CloneModel: func(m int) int { return m },
		})
	})
}

func TestErgonomicRuleValidationPanics(t *testing.T) {
	var zeroGen homun.Gen[int]
	assertPanicsWith(t, "zero-value Gen", func() {
		stateful.StaticRuleErr("x", 1, zeroGen, func(struct{}, int) (int, error) { return 0, nil }, func(*struct{}, int, int, error) error { return nil })
	})
	assertPanicsWith(t, "genArgs function must not be nil", func() {
		stateful.RuleErr[struct{}, struct{}, int, int]("x", 1, nil, func(struct{}, int) (int, error) { return 0, nil }, func(*struct{}, int, int, error) error { return nil })
	})
	assertPanicsWith(t, "call function must not be nil", func() {
		stateful.NoArgRule[struct{}, struct{}, int]("x", 1, nil, func(*struct{}, int) error { return nil })
	})
	assertPanicsWith(t, "step function must not be nil", func() {
		stateful.NoArgRuleErr[struct{}, struct{}, int]("x", 1, func(struct{}) (int, error) { return 0, nil }, nil)
	})
	assertPanicsWith(t, "zero-value Gen", func() {
		stateful.VoidRule("x", 1, zeroGen, func(struct{}, int) {}, func(*struct{}, int) error { return nil })
	})
	assertPanicsWith(t, "extract function must not be nil", func() {
		stateful.StaticBundleRule[struct{}, struct{}, string, int, int]("x", 1, nil, gen.Int(), func(struct{}, string, int) int { return 0 }, func(*struct{}, string, int, int) error { return nil })
	})
	assertPanicsWith(t, "liveProb", func() {
		stateful.MixedBundleRule("x", 1, func(struct{}) stateful.Bundle[string] { return stateful.Bundle[string]{} }, 1.5, gen.Const("a"), nil, func(struct{}, string, struct{}) int { return 0 }, func(*struct{}, string, struct{}, int) error { return nil })
	})
	assertPanicsWith(t, "liveProb", func() {
		stateful.MixedBundleRule("x", 1, func(struct{}) stateful.Bundle[string] { return stateful.Bundle[string]{} }, math.NaN(), gen.Const("a"), nil, func(struct{}, string, struct{}) int { return 0 }, func(*struct{}, string, struct{}, int) error { return nil })
	})
	assertPanicsWith(t, "fallbackGen", func() {
		var zeroStr homun.Gen[string]
		stateful.MixedBundleRule("x", 1, func(struct{}) stateful.Bundle[string] { return stateful.Bundle[string]{} }, 0.5, zeroStr, nil, func(struct{}, string, struct{}) int { return 0 }, func(*struct{}, string, struct{}, int) error { return nil })
	})
	assertPanicsWith(t, "exec function must not be nil", func() {
		stateful.StaticSeqRule[struct{}, struct{}, int]("x", 1, gen.Int(), nil)
	})
	assertPanicsWith(t, "genArgs function must not be nil", func() {
		stateful.SeqRule[struct{}, struct{}, int]("x", 1, nil, func(struct{}, *struct{}, int) error { return nil })
	})
}

// =============================================================================
// 5. ModelHasher & Bundle.Hash
// =============================================================================

func TestModelHasherDeterminismAndEdgeCases(t *testing.T) {
	// 1. String and byte slice boundary collision resistance.
	h1 := stateful.NewModelHasher()
	h1.WriteString("ab")
	h1.WriteString("c")

	h2 := stateful.NewModelHasher()
	h2.WriteString("a")
	h2.WriteString("bc")
	if h1.Sum64() == h2.Sum64() {
		t.Fatalf("expected length-prefixed WriteString to separate (\"ab\",\"c\") from (\"a\",\"bc\")")
	}

	hb1 := stateful.NewModelHasher()
	hb1.WriteBytes([]byte("ab"))
	hb1.WriteBytes([]byte("c"))
	hb2 := stateful.NewModelHasher()
	hb2.WriteBytes([]byte("a"))
	hb2.WriteBytes([]byte("bc"))
	if hb1.Sum64() == hb2.Sum64() {
		t.Fatalf("expected length-prefixed WriteBytes to separate boundaries")
	}

	// 2. Float64 normalization: -0.0 == +0.0 and distinct NaN payloads match.
	negZero := math.Copysign(0, -1)
	hfPosZero := stateful.NewModelHasher()
	hfPosZero.WriteFloat64(0.0)
	hfNegZero := stateful.NewModelHasher()
	hfNegZero.WriteFloat64(negZero)
	if hfPosZero.Sum64() != hfNegZero.Sum64() {
		t.Fatalf("expected +0.0 and -0.0 to hash identically: %x != %x", hfPosZero.Sum64(), hfNegZero.Sum64())
	}

	nanA := math.Float64frombits(0x7ff8000000000001)
	nanB := math.Float64frombits(0x7ff8000000000002)
	hfNaNA := stateful.NewModelHasher()
	hfNaNA.WriteFloat64(nanA)
	hfNaNB := stateful.NewModelHasher()
	hfNaNB.WriteFloat64(nanB)
	hfNaNC := stateful.NewModelHasher()
	hfNaNC.WriteFloat64(math.NaN())
	if hfNaNA.Sum64() != hfNaNB.Sum64() || hfNaNA.Sum64() != hfNaNC.Sum64() {
		t.Fatalf("expected all NaN bit patterns to hash identically: %x, %x, %x",
			hfNaNA.Sum64(), hfNaNB.Sum64(), hfNaNC.Sum64())
	}

	// 3. Primitives distinguish distinct values.
	ht := stateful.NewModelHasher()
	ht.WriteBool(true)
	hf := stateful.NewModelHasher()
	hf.WriteBool(false)
	if ht.Sum64() == hf.Sum64() {
		t.Fatalf("expected true and false to hash differently")
	}

	// 4. HashSlice preserves order and length boundaries.
	hs1 := stateful.NewModelHasher()
	stateful.HashSlice(hs1, []int{1, 2}, (*stateful.ModelHasher).WriteInt)
	hs2 := stateful.NewModelHasher()
	stateful.HashSlice(hs2, []int{2, 1}, (*stateful.ModelHasher).WriteInt)
	if hs1.Sum64() == hs2.Sum64() {
		t.Fatalf("expected HashSlice to be order-sensitive")
	}

	// 5. PBT: HashMap is completely independent of map insertion order.
	homun.Check(t, func(ht *homun.T) {
		entries := ht.Draw("entries", gen.SliceOf(homun.Custom(func(s *homun.Source) struct {
			K string
			V int64
		} {
			return struct {
				K string
				V int64
			}{
				K: s.Draw(gen.StringAlphaNum(0, 6)),
				V: int64(s.Draw(gen.IntRange(-100, 100))),
			}
		}), 0, 12))

		mFwd := make(map[string]int64, len(entries))
		for _, e := range entries {
			mFwd[e.K] = e.V
		}
		// Build a second map inserting keys in reverse order with exact same final values.
		mRev := make(map[string]int64, len(mFwd))
		keys := slices.Collect(maps.Keys(mFwd))
		slices.Reverse(keys)
		for _, k := range keys {
			mRev[k] = mFwd[k]
		}

		ha := stateful.NewModelHasher()
		stateful.HashMap(ha, mFwd, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt64)
		hb := stateful.NewModelHasher()
		stateful.HashMap(hb, mRev, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt64)
		if ha.Sum64() != hb.Sum64() {
			ht.Fatalf("HashMap depended on insertion order: %x != %x", ha.Sum64(), hb.Sum64())
		}
	}, homun.WithPropID("hasher_map_order"), homun.WithChecks(80), homun.WithSeed(501), homun.WithNoCache())

	// 6. PBT: Bundle.Hash agrees with Bundle.Equal and distinguishes order.
	homun.Check(t, func(ht *homun.T) {
		ops := ht.Draw("ops", gen.SliceOf(gen.OneOf("a", "b", "c", "d"), 0, 8))
		var b1, b2 stateful.Bundle[string]
		for _, item := range ops {
			b1.Add(item)
			b2.Add(item)
		}
		if !b1.Equal(b2) {
			ht.Fatalf("identical bundles not equal")
		}
		h1 := stateful.NewModelHasher()
		b1.Hash(h1, (*stateful.ModelHasher).WriteString)
		h2 := stateful.NewModelHasher()
		b2.Hash(h2, (*stateful.ModelHasher).WriteString)
		if h1.Sum64() != h2.Sum64() {
			ht.Fatalf("equal bundles produced different hashes: %x != %x", h1.Sum64(), h2.Sum64())
		}
	}, homun.WithPropID("hasher_bundle_eq"), homun.WithChecks(60), homun.WithSeed(502), homun.WithNoCache())

	var ba, bb stateful.Bundle[string]
	ba.Add("x")
	ba.Add("y")
	bb.Add("y")
	bb.Add("x")
	if ba.Equal(bb) {
		t.Fatalf("expected different-order bundles to be unequal")
	}
	hba := stateful.NewModelHasher()
	ba.Hash(hba, (*stateful.ModelHasher).WriteString)
	hbb := stateful.NewModelHasher()
	bb.Hash(hbb, (*stateful.ModelHasher).WriteString)
	if hba.Sum64() == hbb.Sum64() {
		t.Fatalf("expected different-order bundles to produce different hashes")
	}

	// 7. Nil panics on helpers.
	assertPanicsWith(t, "hasher must not be nil", func() {
		stateful.HashSlice(nil, []int{1}, (*stateful.ModelHasher).WriteInt)
	})
	assertPanicsWith(t, "hasher must not be nil", func() {
		stateful.HashMap(nil, map[string]int{"a": 1}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
	})
	assertPanicsWith(t, "hasher must not be nil", func() {
		ba.Hash(nil, (*stateful.ModelHasher).WriteString)
	})
}

func TestModelHasherAndBundleHashInRunParallel(t *testing.T) {
	// End-to-end RunParallel test using ModelHasher + HashMap + Bundle.Hash for memoization!
	type kvModel struct {
		vals map[string]int
		keys stateful.Bundle[string]
	}

	hashModel := func(m kvModel) uint64 {
		h := stateful.NewModelHasher()
		stateful.HashMap(h, m.vals, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		m.keys.Hash(h, (*stateful.ModelHasher).WriteString)
		return h.Sum64()
	}
	equalModel := func(a, b kvModel) bool {
		return maps.Equal(a.vals, b.vals) && a.keys.Equal(b.keys)
	}
	cloneModel := func(m kvModel) kvModel {
		return kvModel{
			vals: maps.Clone(m.vals),
			keys: m.keys.Clone(),
		}
	}

	cfg := stateful.ParallelConfig[*errKVStore, kvModel]{
		Config: stateful.Config[*errKVStore, kvModel]{
			Init: func(ht *homun.T) (*errKVStore, kvModel) {
				initKey := ht.Draw("initKey", gen.OneOf("k0", "k1"))
				s := &errKVStore{data: map[string]int{initKey: 1}}
				m := kvModel{vals: map[string]int{initKey: 1}}
				m.keys.Add(initKey)
				return s, m
			},
			Actions: []stateful.ActionSpec[*errKVStore, kvModel]{
				stateful.StaticRuleErr(
					"Put", 2,
					gen.OneOf("k0", "k1", "k2"),
					func(s *errKVStore, k string) (struct{}, error) {
						return struct{}{}, s.put(k, len(k)+7)
					},
					func(m *kvModel, k string, _ struct{}, err error) error {
						if err != nil {
							return err
						}
						m.vals[k] = len(k) + 7
						m.keys.Add(k)
						return nil
					},
				),
				stateful.MixedBundleRule(
					"Get", 2,
					func(m kvModel) stateful.Bundle[string] { return m.keys },
					0.7,
					gen.OneOf("k2", "k3"),
					nil,
					func(s *errKVStore, k string, _ struct{}) int {
						v, err := s.get(k)
						if err != nil {
							return -1
						}
						return v
					},
					func(m *kvModel, k string, _ struct{}, got int) error {
						want, ok := m.vals[k]
						if !ok {
							if got != -1 {
								return fmt.Errorf("got %d for missing %q", got, k)
							}
							return nil
						}
						if got != want {
							return fmt.Errorf("got %d for %q, want %d", got, k, want)
						}
						return nil
					},
				),
				stateful.NoArgRuleErr(
					"Count", 1,
					func(s *errKVStore) (int, error) { return s.count() },
					func(m *kvModel, got int, err error) error {
						if err != nil {
							return err
						}
						if got != len(m.vals) {
							return fmt.Errorf("count=%d, want %d", got, len(m.vals))
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 4,
		ParallelRetries:  4,
		CloneModel:       cloneModel,
		EqualModel:       equalModel,
		HashModel:        hashModel,
	}

	stateful.RunParallel(t, cfg, homun.WithChecks(25), homun.WithSeed(601))
}

// =============================================================================
// 6. Review Regressions (Scoped Init Context/Cleanup, Wrapped Indeterminate,
//    SeqRule SUT Panic Attribution, CloseSUTErr FailureSig, Retry Init Details)
// =============================================================================

func TestParallelConfigInitScopedContextAndCleanupSyncTest(t *testing.T) {
	// 1. Under UseSyncTest: true, Attempt 0's t.Context() and t.Cleanup() must be scoped
	//    to Attempt 0's synctest bubble so background goroutines watching <-t.Context().Done()
	//    stop BEFORE synctest.Test checks quiescence and cleanups run before retry 1 starts
	//    without leaking outside the bubble.
	var (
		inits           atomic.Int64
		cleanups        atomic.Int64
		leakedOnRetry   atomic.Bool
		ctxNotCanceled  atomic.Bool
		attempt0CtxDone atomic.Bool
		ctxNotDoneLater atomic.Bool
	)

	cfg := stateful.ParallelConfig[*boundedCounterSUT, boundedCounterModel]{
		Config: stateful.Config[*boundedCounterSUT, boundedCounterModel]{
			Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
				idx := inits.Add(1)
				if idx > 1 {
					// Previous attempt's cleanup must already have finished before this retry starts!
					if cleanups.Load() != idx-1 {
						leakedOnRetry.Store(true)
					}
					if !attempt0CtxDone.Load() {
						ctxNotDoneLater.Store(true)
					}
				}
				_ = ht.Draw("cap", gen.IntRange(5, 20))
				ctx := ht.Context()
				done := make(chan struct{})
				go func() {
					defer close(done)
					<-ctx.Done()
				}()
				ht.Cleanup(func() {
					if ctx.Err() == nil {
						ctxNotCanceled.Store(true)
					}
					<-done
					if idx == 1 {
						attempt0CtxDone.Store(true)
					}
					cleanups.Add(1)
				})
				return &boundedCounterSUT{capacity: 100}, boundedCounterModel{capacity: 100}
			},
			Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
				stateful.StaticRule(
					"Add", 1,
					gen.IntRange(1, 3),
					func(s *boundedCounterSUT, d int) int { return s.add(d) },
					func(m *boundedCounterModel, d int, got int) error {
						m.val += d
						if got != m.val {
							return fmt.Errorf("got %d, want %d", got, m.val)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		ParallelRetries:  3,
		UseSyncTest:      true,
		CloneModel:       func(m boundedCounterModel) boundedCounterModel { return m },
		EqualModel:       func(a, b boundedCounterModel) bool { return a == b },
	}

	// Evaluate a concrete tape with 2 active workers (attempt 0 + 2 retries = 3 Init calls).
	res := homun.Run("par_init_synctest_scope", stateful.ParallelPropertyWithT(t, cfg),
		homun.WithChecks(5), homun.WithSeed(701))
	if !res.Passed {
		t.Fatalf("expected UseSyncTest Init context/cleanup scoping to pass, got:\n%s", res.FailureReport)
	}
	if inits.Load() < 5 {
		t.Fatalf("expected multiple Init executions across attempts, got %d", inits.Load())
	}
	if cleanups.Load() != inits.Load() {
		t.Fatalf("expected cleanups (%d) == inits (%d)", cleanups.Load(), inits.Load())
	}
	if leakedOnRetry.Load() {
		t.Fatalf("attempt cleanup leaked past attempt boundary into subsequent retry")
	}
	if ctxNotCanceled.Load() {
		t.Fatalf("attempt t.Context() was not canceled before t.Cleanup ran")
	}
	if ctxNotDoneLater.Load() {
		t.Fatalf("attempt 0 t.Context() was still live when retry 1 started")
	}

	// 2. Non-synctest mode also scopes Attempt 0's t.Context() and t.Cleanup() before retry 1.
	var nonSyncInits, nonSyncCleanups atomic.Int64
	var nonSyncLeaked atomic.Bool
	nonSyncCfg := cfg
	nonSyncCfg.UseSyncTest = false
	nonSyncCfg.Config.Init = func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
		idx := nonSyncInits.Add(1)
		if idx > 1 && nonSyncCleanups.Load() != idx-1 {
			nonSyncLeaked.Store(true)
		}
		ctx := ht.Context()
		ht.Cleanup(func() {
			if ctx.Err() == nil {
				nonSyncLeaked.Store(true)
			}
			nonSyncCleanups.Add(1)
		})
		return &boundedCounterSUT{capacity: 100}, boundedCounterModel{capacity: 100}
	}
	resNonSync := homun.Run("par_init_nonsync_scope", stateful.ParallelProperty(nonSyncCfg),
		homun.WithChecks(5), homun.WithSeed(702))
	if !resNonSync.Passed {
		t.Fatalf("expected non-synctest Init scoping to pass, got:\n%s", resNonSync.FailureReport)
	}
	if nonSyncCleanups.Load() != nonSyncInits.Load() || nonSyncLeaked.Load() {
		t.Fatalf("non-synctest attempt scoping failed: inits=%d cleanups=%d leaked=%v",
			nonSyncInits.Load(), nonSyncCleanups.Load(), nonSyncLeaked.Load())
	}

	// 3. Panic inside Attempt 0's t.Cleanup is captured and reported (never silently dropped).
	panicCleanupCfg := cfg
	panicCleanupCfg.ParallelRetries = 1
	panicCleanupCfg.ShrinkRetries = 1
	panicCleanupCfg.Config.Init = func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
		ht.Cleanup(func() { panic("attempt0 cleanup boom") })
		return &boundedCounterSUT{capacity: 100}, boundedCounterModel{capacity: 100}
	}
	resPanicCleanup := homun.Run("par_init_cleanup_panic", stateful.ParallelPropertyWithT(t, panicCleanupCfg),
		homun.WithChecks(3), homun.WithSeed(703), homun.WithMaxShrinks(5))
	if resPanicCleanup.Passed || resPanicCleanup.FailureSig != "id=stateful:parallel:cleanup_panic" {
		t.Fatalf("expected id=stateful:parallel:cleanup_panic, got passed=%v sig=%q\n%s",
			resPanicCleanup.Passed, resPanicCleanup.FailureSig, resPanicCleanup.FailureReport)
	}
	if !strings.Contains(resPanicCleanup.FailureReport, "attempt0 cleanup boom") {
		t.Fatalf("expected cleanup panic detail in report:\n%s", resPanicCleanup.FailureReport)
	}
}

type wrappedIndetErr struct {
	indet bool
}

func (e wrappedIndetErr) Error() string         { return "rpc timeout" }
func (e wrappedIndetErr) IsIndeterminate() bool { return e.indet }

type ptrIndetErr struct {
	indet bool
}

func (e *ptrIndetErr) Error() string         { return "ptr rpc timeout" }
func (e *ptrIndetErr) IsIndeterminate() bool { return e.indet }

func TestWrappedIndeterminateErrorDetection(t *testing.T) {
	wrappedErr := fmt.Errorf("rpc wrap: %w", wrappedIndetErr{indet: true})
	wrappedPtrErr := fmt.Errorf("rpc ptr wrap: %w", &ptrIndetErr{indet: true})

	cases := []struct {
		name string
		spec stateful.ActionSpec[struct{}, struct{}]
	}{
		{
			name: "StaticRuleErr_value",
			spec: stateful.StaticRuleErr(
				"CallStatic", 1, gen.Const(1),
				func(struct{}, int) (int, error) { return 0, wrappedErr },
				func(*struct{}, int, int, error) error { return errors.New("should not run step") },
			),
		},
		{
			name: "RuleErr_ptr",
			spec: stateful.RuleErr(
				"CallDyn", 1, func(struct{}) homun.Gen[int] { return gen.Const(1) },
				func(struct{}, int) (int, error) { return 0, wrappedPtrErr },
				func(*struct{}, int, int, error) error { return errors.New("should not run step") },
			),
		},
		{
			name: "NoArgRuleErr_wrapped",
			spec: stateful.NoArgRuleErr(
				"CallNoArg", 1,
				func(struct{}) (int, error) { return 0, wrappedErr },
				func(*struct{}, int, error) error { return errors.New("should not run step") },
			),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prop := stateful.Property(stateful.Config[struct{}, struct{}]{
				MaxSteps: 1,
				NewSUT:   func() struct{} { return struct{}{} },
				NewModel: func() struct{} { return struct{}{} },
				Actions:  []stateful.ActionSpec[struct{}, struct{}]{tc.spec},
			})
			// Tape [1, 0, 0]: continue=1, actionIdx=0, arg=0 -> executes 1 step and must discard via ObserveIndeterminate!
			ev := testhook.EvalShrinkTape(prop, []uint64{1, 0, 0})
			if ev.Outcome != tape.OutcomeDiscard {
				t.Fatalf("expected OutcomeDiscard for wrapped IndeterminateResult error, got %s (sig=%s)", ev.Outcome, ev.Sig)
			}
		})
	}

	// Typed-nil pointer wrapped with %w must NOT panic in isErrorIndeterminate and must NOT be treated as indeterminate.
	var typedNil *ptrIndetErr
	wrappedNilErr := fmt.Errorf("wrapped typed nil: %w", typedNil)
	stepRan := false
	propNil := stateful.Property(stateful.Config[struct{}, struct{}]{
		MaxSteps: 1,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[struct{}, struct{}]{
			stateful.NoArgRuleErr(
				"NilIndet", 1,
				func(struct{}) (int, error) { return 0, wrappedNilErr },
				func(*struct{}, int, error) error {
					stepRan = true
					return nil
				},
			),
		},
	})
	evNil := testhook.EvalShrinkTape(propNil, []uint64{1, 0, 0, 0})
	if evNil.Outcome != tape.OutcomePass || !stepRan {
		t.Fatalf("expected wrapped typed-nil error to pass safely without panic, got outcome=%s stepRan=%v", evNil.Outcome, stepRan)
	}
}

func TestSeqRuleSUTPanicAttribution(t *testing.T) {
	// 1. StaticSeqRule panic in exec must be reported as a genuine SUT panic (NOT stateful:model_panic).
	staticRes := homun.Run("static_seq_sut_panic", stateful.Property(stateful.Config[struct{}, int]{
		MaxSteps: 3,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.StaticSeqRule(
				"ExplodeStatic", 1,
				gen.IntRange(1, 5),
				func(struct{}, *int, int) error {
					panic("sut boom static")
				},
			),
		},
	}), homun.WithChecks(10), homun.WithSeed(1))
	if staticRes.Passed {
		t.Fatalf("expected StaticSeqRule SUT panic to fail")
	}
	if strings.Contains(staticRes.FailureSig, "stateful:model_panic") {
		t.Fatalf("StaticSeqRule SUT panic must NOT be attributed to stateful:model_panic, got %q", staticRes.FailureSig)
	}
	if !strings.HasPrefix(staticRes.FailureSig, "panic(string@") {
		t.Fatalf("expected genuine SUT panic signature panic(string@...), got %q", staticRes.FailureSig)
	}
	if !strings.Contains(staticRes.FailureReport, "[PANIC]") {
		t.Fatalf("expected [PANIC] log in report:\n%s", staticRes.FailureReport)
	}

	// 2. SeqRule panic in exec must also be reported as a genuine SUT panic (NOT stateful:model_panic).
	dynRes := homun.Run("dyn_seq_sut_panic", stateful.Property(stateful.Config[struct{}, int]{
		MaxSteps: 3,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.SeqRule(
				"ExplodeDyn", 1,
				func(int) homun.Gen[int] { return gen.IntRange(1, 5) },
				func(struct{}, *int, int) error {
					panic("sut boom dyn")
				},
			),
		},
	}), homun.WithChecks(10), homun.WithSeed(2))
	if dynRes.Passed {
		t.Fatalf("expected SeqRule SUT panic to fail")
	}
	if strings.Contains(dynRes.FailureSig, "stateful:model_panic") {
		t.Fatalf("SeqRule SUT panic must NOT be attributed to stateful:model_panic, got %q", dynRes.FailureSig)
	}
	if !strings.HasPrefix(dynRes.FailureSig, "panic(string@") {
		t.Fatalf("expected genuine SUT panic signature panic(string@...), got %q", dynRes.FailureSig)
	}

	// 3. CloneArgs panic inside StaticSeqRule must STILL be attributed to stateful:model_panic.
	clonePanicRes := homun.Run("seq_clone_panic", stateful.Property(stateful.Config[struct{}, struct{}]{
		MaxSteps: 3,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[struct{}, struct{}]{
			stateful.StaticSeqRule(
				"BadCloneSeq", 1,
				gen.Const(panickingClonerArg{failOnSecond: true}),
				func(struct{}, *struct{}, panickingClonerArg) error { return nil },
			),
		},
	}), homun.WithChecks(10), homun.WithSeed(3))
	if clonePanicRes.Passed || clonePanicRes.FailureSig != "id=stateful:model_panic:BadCloneSeq:CloneArgs" {
		t.Fatalf("expected id=stateful:model_panic:BadCloneSeq:CloneArgs, got passed=%v sig=%q",
			clonePanicRes.Passed, clonePanicRes.FailureSig)
	}
}

func TestSequentialCloseSUTErrPreservesPrimaryFailureSig(t *testing.T) {
	// 1. Sequential UseSyncTest: true + CloseSUTErr + SUT panic must preserve the SUT panic's
	//    FailureSig (ID == "", Kind == FailurePanic), NOT overwrite it with "stateful:close_sut".
	propPanic := stateful.Property(stateful.Config[*int, int]{
		MaxSteps:    1,
		UseSyncTest: true,
		Init:        func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
		CloseSUTErr: func(*int) error { return errors.New("dirty close after panic") },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.NoArgRule(
				"PanicOp", 1,
				func(*int) int { panic("sut boom in synctest") },
				func(*int, int) error { return nil },
			),
		},
	})
	ev := testhook.EvalShrinkTapeWithT(t, propPanic, []uint64{1, 0})
	if ev.Outcome != tape.OutcomeFail {
		t.Fatalf("expected OutcomeFail, got %s", ev.Outcome)
	}
	if ev.Sig.Kind != tape.FailurePanic {
		t.Fatalf("expected FailurePanic, got %s", ev.Sig)
	}
	if ev.Sig.ID != "" {
		t.Fatalf("CloseSUTErr clobbered SUT panic FailureSig.ID: got %q, want empty", ev.Sig.ID)
	}
	if ev.PanicVal != "sut boom in synctest" {
		t.Fatalf("expected panic value %q, got %v", "sut boom in synctest", ev.PanicVal)
	}
	joinedMsgs := strings.Join(ev.FailMsgs, "\n")
	if !strings.Contains(joinedMsgs, "dirty close after panic") {
		t.Fatalf("expected CloseSUTErr message to remain attached in FailMsgs, got %q", joinedMsgs)
	}

	// 2. Un-ID'd body failure (t.Errorf in Config.Init) + CloseSUTErr must NOT clobber FailureSig.ID either.
	propBodyErr := stateful.Property(stateful.Config[*int, int]{
		MaxSteps:    1,
		UseSyncTest: true,
		Init: func(ht *homun.T) (*int, int) {
			ht.Errorf("primary init error without ID")
			v := 0
			return &v, 0
		},
		CloseSUTErr: func(*int) error { return errors.New("secondary close err") },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.NoArgRule("Noop", 1, func(*int) int { return 0 }, func(*int, int) error { return nil }),
		},
	})
	ev2 := testhook.EvalShrinkTapeWithT(t, propBodyErr, []uint64{0})
	if ev2.Outcome != tape.OutcomeFail || ev2.Sig.Kind != tape.FailureAssert || ev2.Sig.ID != "" {
		t.Fatalf("expected un-ID'd FailureAssert preserved, got outcome=%s sig=%s", ev2.Outcome, ev2.Sig)
	}
}

type panickingError struct{}

func (panickingError) Error() string { panic("error method exploded") }

func TestParallelRetryConfigInitFailureDetailsAndCustomID(t *testing.T) {
	// 1. When Config.Init passes on Attempt 0 and fails on retry (Attempt >= 1) with a custom
	//    FailureID and message, both the custom FailureID and exact message must surface.
	var calls atomic.Int64
	cfg := stateful.ParallelConfig[*boundedCounterSUT, boundedCounterModel]{
		Config: stateful.Config[*boundedCounterSUT, boundedCounterModel]{
			Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
				capVal := ht.Draw("cap", gen.IntRange(5, 10))
				if calls.Add(1) == 2 {
					ht.FailureID("init:retry_broken")
					ht.Fatalf("retry init detail: capacity=%d rejected", capVal)
				}
				return &boundedCounterSUT{capacity: capVal}, boundedCounterModel{capacity: capVal}
			},
			Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
				stateful.StaticRule(
					"Add", 1,
					gen.IntRange(1, 2),
					func(s *boundedCounterSUT, d int) int { return s.add(d) },
					func(m *boundedCounterModel, d int, got int) error {
						if m.val+d <= m.capacity {
							m.val += d
						}
						if got != m.val {
							return fmt.Errorf("got %d, want %d", got, m.val)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		ParallelRetries:  3,
		ShrinkRetries:    2,
		CloneModel:       func(m boundedCounterModel) boundedCounterModel { return m },
	}
	res := homun.Run("par_retry_init_fail", stateful.ParallelProperty(cfg),
		homun.WithChecks(20), homun.WithSeed(801), homun.WithMaxShrinks(5))
	if res.Passed {
		t.Fatalf("expected retry Config.Init failure to fail")
	}
	if res.FailureSig != "id=init:retry_broken" {
		t.Fatalf("expected id=init:retry_broken, got %q\n%s", res.FailureSig, res.FailureReport)
	}
	if !strings.Contains(res.FailureReport, "retry init detail:") {
		t.Fatalf("expected real Config.Init failure message in report:\n%s", res.FailureReport)
	}

	// 2. CloseSUTErr returning an error whose Error() method panics must be formatted safely.
	panicErrRes := homun.Run("par_panicking_close_err", stateful.ParallelProperty(stateful.ParallelConfig[*int, int]{
		Config: stateful.Config[*int, int]{
			Init:        func(_ *homun.T) (*int, int) { v := 0; return &v, 0 },
			CloseSUTErr: func(*int) error { return panickingError{} },
			Actions: []stateful.ActionSpec[*int, int]{
				stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
			},
		},
		Workers:          2,
		MaxParallelSteps: 2,
		ParallelRetries:  1,
		ShrinkRetries:    1,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(5), homun.WithSeed(802), homun.WithMaxShrinks(5))
	if panicErrRes.Passed || panicErrRes.FailureSig != "id=stateful:parallel:close_sut" {
		t.Fatalf("expected safe CloseSUTErr failure, got passed=%v sig=%q\n%s",
			panicErrRes.Passed, panicErrRes.FailureSig, panicErrRes.FailureReport)
	}
	if !strings.Contains(panicErrRes.FailureReport, "panic in") {
		t.Fatalf("expected safeErrString panic marker in report:\n%s", panicErrRes.FailureReport)
	}
}
