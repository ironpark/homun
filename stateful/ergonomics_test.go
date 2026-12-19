package stateful_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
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
		mu              sync.Mutex
		seenPairsPerRun = make(map[[2]int]bool)
		retryInitCalls  atomic.Int64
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
						seenPairsPerRun[[2]int{capVal, start}] = true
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

	// 1. Single-check run verifies all retries inside one plan see the exact same Init (capacity, start) pair.
	// Use a deterministic 2-worker tape via EvalShrinkTape so all ParallelRetries (4) are guaranteed to run.
	ev1 := testhook.EvalShrinkTape(stateful.ParallelProperty(makeCfg(false, true)), []uint64{
		6, 2, // Init: capacity=10, start=2
		0,          // Prefix: stop (0 steps)
		1, 0, 1, 0, // W0: continue=1, act=Add(0), d=2, stop=0
		1, 0, 1, 0, // W1: continue=1, act=Add(0), d=2, stop=0
	})
	if ev1.Outcome != tape.OutcomePass {
		t.Fatalf("expected linearizable parallel run with Init to pass, got outcome=%s sig=%s msgs=%v",
			ev1.Outcome, ev1.Sig, ev1.FailMsgs)
	}
	if got := retryInitCalls.Load(); got != 4 {
		t.Fatalf("expected exact ParallelRetries=4 Init calls across attempt 0 + 3 retries, got %d", got)
	}
	if len(seenPairsPerRun) != 1 {
		t.Fatalf("expected all retries within one check to replay identical (capacity, start) pair, saw %d distinct pairs: %v",
			len(seenPairsPerRun), seenPairsPerRun)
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

	// Verify zero-tape termination across EVERY ergonomic constructor directly on both empty
	// and non-empty models/bundles (not just via Repeat(0, maxSteps) which stops at 0 steps).
	emptyM := kvErrModel{data: make(map[string]int)}
	nonEmptyM := kvErrModel{data: map[string]int{"live_a": 42, "live_b": 99}}
	nonEmptyM.keys.Add("live_a")
	nonEmptyM.keys.Add("live_b")

	for _, mCase := range []struct {
		label string
		m     kvErrModel
	}{
		{"empty_model", emptyM},
		{"non_empty_model", nonEmptyM},
	} {
		for _, spec := range cfg.Actions {
			var drawn stateful.Action[*errKVStore, kvErrModel]
			ev := testhook.EvalShrinkTape(func(ht *homun.T) {
				drawn = ht.Draw("act", spec.Gen(mCase.m))
				_ = drawn.String()
				_ = drawn.Pre(mCase.m)
			}, make([]uint64, 32))
			if ev.Outcome != tape.OutcomePass {
				t.Fatalf("all-zero tape for %s (%s) must pass without discarding/panicking, got %s (sig=%s)",
					spec.Name, mCase.label, ev.Outcome, ev.Sig)
			}
			if drawn == nil {
				t.Fatalf("all-zero tape for %s (%s) returned nil Action", spec.Name, mCase.label)
			}
			// MixedBundleRule on all-zero tape with a non-empty Bundle must select fallbackGen
			// ("missing_x", not a live bundle handle) without discarding or panicking.
			if spec.Name == "LookupMixed" && mCase.label == "non_empty_model" {
				if !drawn.Pre(mCase.m) {
					t.Fatalf("expected MixedBundleRule Pre to be true on all-zero tape with non-empty bundle")
				}
				desc := drawn.String()
				if !strings.Contains(desc, "missing_x") {
					t.Fatalf("expected MixedBundleRule on all-zero tape with non-empty bundle to select fallbackGen (\"missing_x\"), got %q", desc)
				}
			}
		}
	}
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
	if inits.Load() <= 5 {
		t.Fatalf("expected retry Init executions (> 5 for 5 checks with ParallelRetries=3), got %d", inits.Load())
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
	if nonSyncInits.Load() <= 5 {
		t.Fatalf("expected non-synctest retry Init executions (> 5 for 5 checks with ParallelRetries=3), got %d", nonSyncInits.Load())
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

// =============================================================================
// 7. Expanded Regression & Edge-Case Coverage
// =============================================================================

func TestParallelAttempt0InitErrorfPreservesFailureIDWithCloseAndCleanupFailures(t *testing.T) {
	// Regression test for Bug #1: in RunParallel Attempt 0, if Config.Init calls t.Errorf(...)
	// (with or without a custom t.FailureID) and returns (sut, model), secondary failures from
	// CloseSUTErr / CloseSUT panic / t.Cleanup panic must NOT clobber the primary Init FailureID;
	// instead the secondary teardown detail is logged as context.
	for _, useSync := range []bool{false, true} {
		mode := "nonsync"
		if useSync {
			mode = "synctest"
		}
		t.Run(mode+"/custom_id_with_close_err", func(t *testing.T) {
			cfg := stateful.ParallelConfig[*int, int]{
				Config: stateful.Config[*int, int]{
					Init: func(ht *homun.T) (*int, int) {
						ht.FailureID("init:primary_err")
						ht.Errorf("primary init failure")
						v := 1
						return &v, 0
					},
					CloseSUTErr: func(*int) error {
						return homun.WithFailureID("close:secondary_err", errors.New("secondary close boom"))
					},
					Actions: []stateful.ActionSpec[*int, int]{
						stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
					},
				},
				Workers:          2,
				MaxParallelSteps: 1,
				ParallelRetries:  2,
				ShrinkRetries:    2,
				UseSyncTest:      useSync,
				CloneModel:       func(m int) int { return m },
			}
			var ev testhook.TapeEvalResult
			if useSync {
				ev = testhook.EvalShrinkTapeWithT(t, stateful.ParallelPropertyWithT(t, cfg), []uint64{0, 0})
			} else {
				ev = testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{0, 0})
			}
			if ev.Outcome != tape.OutcomeFail {
				t.Fatalf("expected OutcomeFail, got %s", ev.Outcome)
			}
			if ev.Sig.String() != "id=init:primary_err" {
				t.Fatalf("primary Init FailureID was clobbered: got %q, want id=init:primary_err (msgs=%v logs=%v)",
					ev.Sig.String(), ev.FailMsgs, ev.Logs)
			}
			if !strings.Contains(strings.Join(ev.Logs, "\n"), "secondary close boom") {
				t.Fatalf("expected secondary CloseSUTErr detail logged as context, got logs=%v", ev.Logs)
			}
		})

		t.Run(mode+"/un_id_init_err_with_close_err", func(t *testing.T) {
			cfg := stateful.ParallelConfig[*int, int]{
				Config: stateful.Config[*int, int]{
					Init: func(ht *homun.T) (*int, int) {
						ht.Errorf("un-id primary init failure")
						v := 1
						return &v, 0
					},
					CloseSUTErr: func(*int) error {
						return errors.New("secondary close err no id")
					},
					Actions: []stateful.ActionSpec[*int, int]{
						stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
					},
				},
				Workers:          2,
				MaxParallelSteps: 1,
				ParallelRetries:  2,
				ShrinkRetries:    2,
				UseSyncTest:      useSync,
				CloneModel:       func(m int) int { return m },
			}
			var ev testhook.TapeEvalResult
			if useSync {
				ev = testhook.EvalShrinkTapeWithT(t, stateful.ParallelPropertyWithT(t, cfg), []uint64{0, 0})
			} else {
				ev = testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{0, 0})
			}
			if ev.Outcome != tape.OutcomeFail || ev.Sig.Kind != tape.FailureAssert || ev.Sig.ID != "" {
				t.Fatalf("expected un-ID'd FailureAssert preserved, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
			}
			if !strings.Contains(strings.Join(ev.Logs, "\n"), "secondary close err no id") {
				t.Fatalf("expected secondary close error logged, got logs=%v", ev.Logs)
			}
		})

		t.Run(mode+"/custom_id_with_close_panic_and_cleanup_panic", func(t *testing.T) {
			cfg := stateful.ParallelConfig[*int, int]{
				Config: stateful.Config[*int, int]{
					Init: func(ht *homun.T) (*int, int) {
						ht.Cleanup(func() { panic("secondary cleanup boom") })
						ht.FailureID("init:primary_teardown_panics")
						ht.Errorf("primary init err before teardown panics")
						v := 1
						return &v, 0
					},
					CloseSUT: func(*int) {
						panic("secondary close panic boom")
					},
					Actions: []stateful.ActionSpec[*int, int]{
						stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
					},
				},
				Workers:          2,
				MaxParallelSteps: 1,
				ParallelRetries:  1,
				ShrinkRetries:    1,
				UseSyncTest:      useSync,
				CloneModel:       func(m int) int { return m },
			}
			var ev testhook.TapeEvalResult
			if useSync {
				ev = testhook.EvalShrinkTapeWithT(t, stateful.ParallelPropertyWithT(t, cfg), []uint64{0, 0})
			} else {
				ev = testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{0, 0})
			}
			if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=init:primary_teardown_panics" {
				t.Fatalf("expected id=init:primary_teardown_panics preserved, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
			}
			logs := strings.Join(ev.Logs, "\n")
			if !strings.Contains(logs, "secondary close panic boom") || !strings.Contains(logs, "secondary cleanup boom") {
				t.Fatalf("expected both secondary teardown panics logged, got:\n%s", logs)
			}
		})
	}

	// Sequential UseSyncTest: false with custom t.FailureID in Init + different WithFailureID in CloseSUTErr.
	t.Run("sequential_nonsync_custom_id_preserved_over_close_sut_err_id", func(t *testing.T) {
		prop := stateful.Property(stateful.Config[*int, int]{
			MaxSteps:    2,
			UseSyncTest: false,
			Init: func(ht *homun.T) (*int, int) {
				ht.FailureID("seq:init_primary")
				ht.Errorf("sequential init failed")
				v := 1
				return &v, 0
			},
			CloseSUTErr: func(*int) error {
				return homun.WithFailureID("seq:close_secondary", errors.New("sequential secondary close error"))
			},
			Actions: []stateful.ActionSpec[*int, int]{
				stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
			},
		})
		ev := testhook.EvalShrinkTape(prop, []uint64{0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=seq:init_primary" {
			t.Fatalf("expected id=seq:init_primary preserved in sequential non-synctest mode, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
		}
		if !strings.Contains(strings.Join(ev.FailMsgs, "\n"), "sequential secondary close error") {
			t.Fatalf("expected CloseSUTErr detail preserved in FailMsgs, got %v", ev.FailMsgs)
		}
	})
}

func TestRunParallelAndSequentialWithWorkers4InitTempDirContextCleanupCloseOrder(t *testing.T) {
	type dirSUT struct {
		mu  sync.Mutex
		dir string
		val int
	}

	for _, useSync := range []bool{false, true} {
		name := "parallel_workers4_nonsync"
		if useSync {
			name = "parallel_workers4_synctest"
		}
		t.Run(name, func(t *testing.T) {
			var opened, closed, cleanups, tempDirMissingAtClose atomic.Int64
			cfg := stateful.ParallelConfig[*dirSUT, int]{
				Config: stateful.Config[*dirSUT, int]{
					Init: func(ht *homun.T) (*dirSUT, int) {
						initVal := ht.Draw("initVal", gen.IntRange(0, 5))
						dir := ht.TempDir()
						ctx := ht.Context()
						done := make(chan struct{})
						go func() {
							defer close(done)
							<-ctx.Done()
						}()
						opened.Add(1)
						ht.Cleanup(func() {
							<-done
							cleanups.Add(1)
						})
						return &dirSUT{dir: dir, val: initVal}, initVal
					},
					CloseSUTErr: func(s *dirSUT) error {
						// CloseSUTErr must run BEFORE t.Cleanup removes TempDir!
						if _, err := os.Stat(s.dir); err != nil {
							tempDirMissingAtClose.Add(1)
							return fmt.Errorf("TempDir %q already deleted before CloseSUTErr: %w", s.dir, err)
						}
						closed.Add(1)
						return nil
					},
					Actions: []stateful.ActionSpec[*dirSUT, int]{
						stateful.StaticRule("Add", 2, gen.IntRange(1, 3),
							func(s *dirSUT, d int) int {
								s.mu.Lock()
								s.val += d
								v := s.val
								s.mu.Unlock()
								return v
							},
							func(m *int, d int, got int) error {
								*m += d
								if got != *m {
									return fmt.Errorf("got %d want %d", got, *m)
								}
								return nil
							},
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   1,
				MaxParallelSteps: 2,
				ParallelRetries:  3,
				UseSyncTest:      useSync,
				CloneModel:       func(m int) int { return m },
				EqualModel:       func(a, b int) bool { return a == b },
			}
			stateful.RunParallel(t, cfg, homun.WithPropID(name), homun.WithChecks(16), homun.WithSeed(901), homun.WithWorkers(4))
			o, c, cl := opened.Load(), closed.Load(), cleanups.Load()
			if o <= 16 {
				t.Fatalf("expected retries to execute (opened=%d <= checks=16)", o)
			}
			if o != c || c != cl {
				t.Fatalf("resource accounting mismatch: opened=%d closed=%d cleanups=%d", o, c, cl)
			}
			if tempDirMissingAtClose.Load() != 0 {
				t.Fatalf("TempDir was removed before CloseSUTErr %d time(s)", tempDirMissingAtClose.Load())
			}
		})
	}

	// Sequential stateful.Run + WithWorkers(4) + Config.Init failing + shrinking.
	t.Run("sequential_workers4_init_fail_and_shrink", func(t *testing.T) {
		makeCfg := func(buggy bool) stateful.Config[*boundedCounterSUT, boundedCounterModel] {
			return stateful.Config[*boundedCounterSUT, boundedCounterModel]{
				MaxSteps: 12,
				Init: func(ht *homun.T) (*boundedCounterSUT, boundedCounterModel) {
					capVal := ht.Draw("cap", gen.IntRange(3, 12))
					_ = ht.TempDir()
					return &boundedCounterSUT{capacity: capVal}, boundedCounterModel{capacity: capVal}
				},
				Actions: []stateful.ActionSpec[*boundedCounterSUT, boundedCounterModel]{
					stateful.StaticRule("Add", 1, gen.IntRange(1, 4),
						func(s *boundedCounterSUT, d int) int {
							v := s.add(d)
							if buggy && v >= s.capacity {
								return v + 100
							}
							return v
						},
						func(m *boundedCounterModel, d int, got int) error {
							if m.val+d <= m.capacity {
								m.val += d
							}
							if got != m.val {
								return fmt.Errorf("got %d want %d", got, m.val)
							}
							return nil
						},
					),
				},
			}
		}
		res := homun.Run("seq_workers4_init_shrink", stateful.Property(makeCfg(true)),
			homun.WithChecks(60), homun.WithSeed(902), homun.WithWorkers(4), homun.WithMaxShrinks(200))
		if res.Passed || res.FailureSig != "id=stateful:spec:Add" {
			t.Fatalf("expected id=stateful:spec:Add failure, got passed=%v sig=%q\n%s",
				res.Passed, res.FailureSig, res.FailureReport)
		}
		if res.MinChoices > res.OrigChoices {
			t.Fatalf("expected MinChoices <= OrigChoices (%d > %d)", res.MinChoices, res.OrigChoices)
		}
		evBug, err := testhook.EvalStrictReplay("seq_workers4_init_shrink", stateful.Property(makeCfg(true)), res.Replay)
		if err != nil || evBug.Outcome != tape.OutcomeFail || evBug.SchemaStatus != tape.OutcomePass {
			t.Fatalf("strict replay on buggy failed: err=%v outcome=%s schema=%s", err, evBug.Outcome, evBug.SchemaStatus)
		}
		homun.Replay(t, res.Replay, stateful.Property(makeCfg(false)), homun.WithIgnorePropHash())
	})
}

func TestWrappedIndeterminateInRunParallelAndFormat(t *testing.T) {
	// 1. Worker phase in RunParallel with %w and errors.Join wrapped IndeterminateResult:
	//    linearizes BOTH applied & dropped, and catches a genuine non-linearizable bug.
	type wReg struct {
		mu        sync.Mutex
		val       int
		apply     bool
		bogusRead bool
	}
	for _, wrapKind := range []string{"fmt_wrap", "errors_join"} {
		wrapIndet := func(indet bool) error {
			base := wrappedIndetErr{indet: indet}
			if wrapKind == "errors_join" {
				return errors.Join(errors.New("transport ctx"), base)
			}
			return fmt.Errorf("rpc call: %w", base)
		}

		for _, apply := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/apply_%v", wrapKind, apply), func(t *testing.T) {
				cfg := stateful.ParallelConfig[*wReg, int]{
					Config: stateful.Config[*wReg, int]{
						NewSUT:   func() *wReg { return &wReg{apply: apply} },
						NewModel: func() int { return 0 },
						Actions: []stateful.ActionSpec[*wReg, int]{
							stateful.StaticRuleErr("Write", 2, gen.IntRange(1, 3),
								func(s *wReg, v int) (struct{}, error) {
									s.mu.Lock()
									if s.apply {
										s.val = v
									}
									s.mu.Unlock()
									return struct{}{}, wrapIndet(true)
								},
								func(m *int, v int, _ struct{}, _ error) error {
									*m = v
									return nil
								},
							),
							stateful.NoArgRuleErr("Read", 2,
								func(s *wReg) (int, error) {
									s.mu.Lock()
									v := s.val
									s.mu.Unlock()
									return v, nil
								},
								func(m *int, got int, err error) error {
									if err != nil {
										return err
									}
									if got != *m {
										return fmt.Errorf("read=%d model=%d", got, *m)
									}
									return nil
								},
							),
						},
					},
					Workers:          2,
					MaxPrefixSteps:   0,
					MaxParallelSteps: 3,
					ParallelRetries:  3,
					CloneModel:       func(m int) int { return m },
					EqualModel:       func(a, b int) bool { return a == b },
					FinalSnapshot: func(s *wReg) func(int) error {
						s.mu.Lock()
						finalV := s.val
						s.mu.Unlock()
						return func(m int) error {
							if m != finalV {
								return fmt.Errorf("final sut=%d model=%d", finalV, m)
							}
							return nil
						}
					},
				}
				res := homun.Run("wrapped_indet_"+wrapKind, stateful.ParallelProperty(cfg),
					homun.WithChecks(20), homun.WithSeed(910))
				if !res.Passed {
					t.Fatalf("expected wrapped IndeterminateResult (%s, apply=%v) to linearize:\n%s",
						wrapKind, apply, res.FailureReport)
				}
			})
		}

		// Catch real non-linearizable bug (Read returns impossible value 999) despite indeterminate writes.
		t.Run(wrapKind+"/catches_non_linearizable_bug", func(t *testing.T) {
			cfg := stateful.ParallelConfig[*wReg, int]{
				Config: stateful.Config[*wReg, int]{
					NewSUT:   func() *wReg { return &wReg{apply: true, bogusRead: true} },
					NewModel: func() int { return 0 },
					Actions: []stateful.ActionSpec[*wReg, int]{
						stateful.StaticRuleErr("Write", 1, gen.IntRange(1, 2),
							func(s *wReg, v int) (struct{}, error) {
								s.mu.Lock()
								s.val = v
								s.mu.Unlock()
								return struct{}{}, wrapIndet(true)
							},
							func(m *int, v int, _ struct{}, _ error) error { *m = v; return nil },
						),
						stateful.NoArgRuleErr("Read", 1,
							func(s *wReg) (int, error) { return 999, nil },
							func(m *int, got int, _ error) error {
								if got != *m {
									return fmt.Errorf("impossible read %d != %d", got, *m)
								}
								return nil
							},
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   0,
				MaxParallelSteps: 2,
				ParallelRetries:  2,
				ShrinkRetries:    2,
				CloneModel:       func(m int) int { return m },
			}
			res := homun.Run("wrapped_indet_bug_"+wrapKind, stateful.ParallelProperty(cfg),
				homun.WithChecks(25), homun.WithSeed(911))
			if res.Passed || res.FailureSig != "id=stateful:parallel:non_linearizable" {
				t.Fatalf("expected id=stateful:parallel:non_linearizable, got passed=%v sig=%q\n%s",
					res.Passed, res.FailureSig, res.FailureReport)
			}
		})

		// IsIndeterminate() == false wrapped error must NOT be treated as indeterminate!
		t.Run(wrapKind+"/indeterminate_false_not_treated_as_indeterminate", func(t *testing.T) {
			// In sequential Run: must NOT discard (executes Step synchronously).
			stepRan := false
			seqProp := stateful.Property(stateful.Config[*wReg, int]{
				MaxSteps: 1,
				NewSUT:   func() *wReg { return &wReg{} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*wReg, int]{
					stateful.NoArgRuleErr("WriteNotIndet", 1,
						func(s *wReg) (int, error) { return 7, wrapIndet(false) },
						func(m *int, got int, err error) error {
							stepRan = true
							if got != 7 || err == nil {
								return fmt.Errorf("unexpected (%d, %v)", got, err)
							}
							*m = got
							return nil
						},
					),
				},
			})
			ev := testhook.EvalShrinkTape(seqProp, []uint64{1, 0, 0})
			if ev.Outcome != tape.OutcomePass || !stepRan {
				t.Fatalf("expected IsIndeterminate()==false wrapped error to pass without discarding, got outcome=%s stepRan=%v",
					ev.Outcome, stepRan)
			}

			// In RunParallel: server drops write (val stays 0), Step sets *m=1 -> MUST fail NonLinearizable
			// (if falsely treated as indeterminate, skipped branch would wrongly approve val==0!).
			parCfg := stateful.ParallelConfig[*wReg, int]{
				Config: stateful.Config[*wReg, int]{
					NewSUT:   func() *wReg { return &wReg{apply: false} },
					NewModel: func() int { return 0 },
					Actions: []stateful.ActionSpec[*wReg, int]{
						stateful.NoArgRuleErr("WriteNotIndet", 1,
							func(s *wReg) (struct{}, error) { return struct{}{}, wrapIndet(false) },
							func(m *int, _ struct{}, _ error) error { *m = 1; return nil },
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   0,
				MaxParallelSteps: 1,
				ParallelRetries:  1,
				ShrinkRetries:    1,
				CloneModel:       func(m int) int { return m },
				FinalSnapshot: func(s *wReg) func(int) error {
					snap := s.val
					return func(m int) error {
						if m != snap {
							return fmt.Errorf("sut=%d != model=%d", snap, m)
						}
						return nil
					}
				},
			}
			evPar := testhook.EvalShrinkTape(stateful.ParallelProperty(parCfg), []uint64{1, 0, 0, 0})
			if evPar.Outcome != tape.OutcomeFail || evPar.Sig.String() != "id=stateful:parallel:non_linearizable" {
				t.Fatalf("expected NonLinearizable when IsIndeterminate()==false, got outcome=%s sig=%s",
					evPar.Outcome, evPar.Sig)
			}
		})
	}

	// 2. Prefix phase in RunParallel with wrapped IndeterminateResult:
	//    sets prefixIndeterminate=true -> discards AND CloseSUTErr STILL runs (and reports errors!).
	t.Run("prefix_indeterminate_discards_and_runs_close_sut_err", func(t *testing.T) {
		var closeCalls atomic.Int64
		var closeFail atomic.Bool
		cfg := stateful.ParallelConfig[*wReg, int]{
			Config: stateful.Config[*wReg, int]{
				NewSUT:   func() *wReg { return &wReg{} },
				NewModel: func() int { return 0 },
				CloseSUTErr: func(*wReg) error {
					closeCalls.Add(1)
					if closeFail.Load() {
						return errors.New("close failed after indeterminate prefix")
					}
					return nil
				},
				Actions: []stateful.ActionSpec[*wReg, int]{
					stateful.NoArgRuleErr("AmbigPrefix", 1,
						func(*wReg) (struct{}, error) {
							return struct{}{}, errors.Join(errors.New("prefix ctx"), wrappedIndetErr{indet: true})
						},
						func(*int, struct{}, error) error { return nil },
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   1,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
		}
		// 1 prefix step: [continue=1, actIdx=0, stop=0] -> prefixIndeterminate -> OutcomeDiscard + CloseSUTErr ran!
		evDiscard := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{1, 0, 0, 0, 0})
		if evDiscard.Outcome != tape.OutcomeDiscard {
			t.Fatalf("expected OutcomeDiscard on indeterminate prefix, got %s (sig=%s)", evDiscard.Outcome, evDiscard.Sig)
		}
		if closeCalls.Load() != 1 {
			t.Fatalf("expected CloseSUTErr to run on indeterminate prefix, got %d calls", closeCalls.Load())
		}
		// When CloseSUTErr fails after indeterminate prefix, failure must be reported (never swallowed as discard!).
		closeFail.Store(true)
		evCloseFail := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{1, 0, 0, 0, 0})
		if evCloseFail.Outcome != tape.OutcomeFail || evCloseFail.Sig.String() != "id=stateful:parallel:close_sut" {
			t.Fatalf("expected id=stateful:parallel:close_sut when CloseSUTErr fails after indeterminate prefix, got outcome=%s sig=%s",
				evCloseFail.Outcome, evCloseFail.Sig)
		}
	})

	// 3. buildRuleErrObservation formatting across all 4 (isEmptyRes x err!=nil) combinations.
	t.Run("buildRuleErrObservation_string_formats", func(t *testing.T) {
		sampleErr := errors.New("boom")
		checkFmt := func(spec stateful.ActionSpec[struct{}, struct{}], want string) {
			t.Helper()
			act := spec.Gen(struct{}{}).Example(1)
			obs := act.Invoke(struct{}{})
			if got := obs.String(); got != want {
				t.Fatalf("observation String() = %q, want %q", got, want)
			}
		}
		checkFmt(stateful.NoArgRuleErr("A", 1, func(struct{}) (struct{}, error) { return struct{}{}, nil }, func(*struct{}, struct{}, error) error { return nil }), "ok")
		checkFmt(stateful.NoArgRuleErr("B", 1, func(struct{}) (struct{}, error) { return struct{}{}, sampleErr }, func(*struct{}, struct{}, error) error { return nil }), "err(boom)")
		checkFmt(stateful.NoArgRuleErr("C", 1, func(struct{}) (int, error) { return 42, nil }, func(*struct{}, int, error) error { return nil }), "42")
		checkFmt(stateful.NoArgRuleErr("D", 1, func(struct{}) (int, error) { return 42, sampleErr }, func(*struct{}, int, error) error { return nil }), "(42, err(boom))")
	})
}

type clonerIface interface {
	stateful.Cloner[clonerIface]
	Mutate()
	Val() int
}

type mutIfaceVal struct {
	data []byte
}

func (p *mutIfaceVal) Clone() clonerIface {
	return &mutIfaceVal{data: slices.Clone(p.data)}
}
func (p *mutIfaceVal) Mutate() {
	if p != nil && len(p.data) > 0 {
		p.data[0] ^= 0xff
	}
}
func (p *mutIfaceVal) Val() int {
	if p == nil || len(p.data) == 0 {
		return -1
	}
	return int(p.data[0])
}

func TestClonerInterfaceBranchParallelAutoCloneAndPrefixPanic(t *testing.T) {
	// 1. Cloner[T] reflect.Interface branch: nil interface, typed-nil pointer inside interface,
	//    and non-nil concrete pointer inside interface.
	t.Run("interface_nil_typed_nil_and_concrete", func(t *testing.T) {
		var sawNil, sawTypedNil, sawConcrete atomic.Bool
		ifaceGen := gen.IntRange(0, 2).Map(func(kind int) clonerIface {
			switch kind {
			case 0:
				return nil
			case 1:
				var typedNil *mutIfaceVal
				return typedNil
			default:
				return &mutIfaceVal{data: []byte{7}}
			}
		})
		stateful.Run(t, stateful.Config[struct{}, struct{}]{
			MaxSteps: 15,
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() struct{} { return struct{}{} },
			Actions: []stateful.ActionSpec[struct{}, struct{}]{
				stateful.StaticRule("IfaceOp", 1, ifaceGen,
					func(_ struct{}, arg clonerIface) int {
						if arg == nil {
							return -2
						}
						if p, ok := arg.(*mutIfaceVal); ok && p == nil {
							return -3
						}
						orig := arg.Val()
						arg.Mutate() // must NOT corrupt model's arg copy!
						return orig
					},
					func(_ *struct{}, arg clonerIface, res int) error {
						if arg == nil {
							sawNil.Store(true)
							if res != -2 {
								return fmt.Errorf("nil iface res=%d", res)
							}
							return nil
						}
						if p, ok := arg.(*mutIfaceVal); ok && p == nil {
							sawTypedNil.Store(true)
							if res != -3 {
								return fmt.Errorf("typed-nil iface res=%d", res)
							}
							return nil
						}
						sawConcrete.Store(true)
						if arg.Val() != 7 || res != 7 {
							return fmt.Errorf("interface Cloner failed to isolate mutation: arg.Val()=%d res=%d", arg.Val(), res)
						}
						return nil
					},
				),
			},
		}, homun.WithPropID("cloner_iface_branch"), homun.WithChecks(40), homun.WithSeed(920), homun.WithNoCache())
		if !sawNil.Load() || !sawTypedNil.Load() || !sawConcrete.Load() {
			t.Fatalf("expected all 3 interface cases exercised (nil=%v typedNil=%v concrete=%v)",
				sawNil.Load(), sawTypedNil.Load(), sawConcrete.Load())
		}
	})

	// 2. Auto-detected Cloner[T] under RunParallel (ParallelRetries: 4, -race):
	//    clean mutating-input SUT passes; buggy SUT fails, shrinks, and passes strict Replay!
	t.Run("parallel_auto_cloner_pass_fail_shrink_and_replay", func(t *testing.T) {
		type parBlobSUT struct {
			mu      sync.Mutex
			last    []byte
			corrupt bool
		}
		type parBlobModel struct {
			last []byte
		}
		makeParCfg := func(corrupt bool) stateful.ParallelConfig[*parBlobSUT, parBlobModel] {
			argGen := gen.Bytes(1, 6).Map(func(b []byte) valClonerArg {
				return valClonerArg{Payload: b}
			})
			return stateful.ParallelConfig[*parBlobSUT, parBlobModel]{
				Config: stateful.Config[*parBlobSUT, parBlobModel]{
					NewSUT:   func() *parBlobSUT { return &parBlobSUT{corrupt: corrupt} },
					NewModel: func() parBlobModel { return parBlobModel{} },
					Actions: []stateful.ActionSpec[*parBlobSUT, parBlobModel]{
						stateful.StaticRule("Store", 2, argGen,
							func(s *parBlobSUT, a valClonerArg) []byte {
								saved := slices.Clone(a.Payload)
								// Mutate input slice in-place! Auto-Cloner must protect model's copy.
								for i := range a.Payload {
									a.Payload[i] ^= 0xff
								}
								if s.corrupt {
									saved[0] ^= 0x01 // actual SUT corruption bug!
								}
								s.mu.Lock()
								s.last = saved
								s.mu.Unlock()
								return slices.Clone(saved)
							},
							func(m *parBlobModel, a valClonerArg, res []byte) error {
								if !bytes.Equal(res, a.Payload) {
									return fmt.Errorf("stored %x != expected %x", res, a.Payload)
								}
								m.last = slices.Clone(a.Payload)
								return nil
							},
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   0,
				MaxParallelSteps: 3,
				ParallelRetries:  4,
				ShrinkRetries:    4,
				CloneModel:       func(m parBlobModel) parBlobModel { return parBlobModel{last: slices.Clone(m.last)} },
				EqualModel:       func(a, b parBlobModel) bool { return bytes.Equal(a.last, b.last) },
			}
		}

		// Clean SUT passes under -race with ParallelRetries: 4.
		stateful.RunParallel(t, makeParCfg(false), homun.WithPropID("par_auto_cloner_clean"), homun.WithChecks(20), homun.WithSeed(921))

		// Corrupting SUT fails, shrinks, and passes strict Replay when fixed!
		failRes := homun.Run("par_auto_cloner_bug", stateful.ParallelProperty(makeParCfg(true)),
			homun.WithChecks(40), homun.WithSeed(922), homun.WithMaxShrinks(100))
		if failRes.Passed {
			t.Fatal("expected auto-detected Cloner[T] to catch corrupting SUT in RunParallel")
		}
		if failRes.FailureSig != "id=stateful:parallel:non_linearizable" {
			t.Fatalf("expected id=stateful:parallel:non_linearizable, got %q\n%s", failRes.FailureSig, failRes.FailureReport)
		}
		evBug, err := testhook.EvalStrictReplay("par_auto_cloner_bug", stateful.ParallelProperty(makeParCfg(true)), failRes.Replay)
		if err != nil || evBug.Outcome != tape.OutcomeFail || evBug.SchemaStatus != tape.OutcomePass {
			t.Fatalf("strict replay on buggy failed: err=%v outcome=%s schema=%s", err, evBug.Outcome, evBug.SchemaStatus)
		}
		homun.Replay(t, failRes.Replay, stateful.ParallelProperty(makeParCfg(false)), homun.WithIgnorePropHash())
	})

	// 3. CloneArgs / Cloner.Clone panic during parallel PREFIX -> id=stateful:parallel:model_panic.
	t.Run("parallel_prefix_clone_panic_is_model_panic", func(t *testing.T) {
		cfg := stateful.ParallelConfig[struct{}, struct{}]{
			Config: stateful.Config[struct{}, struct{}]{
				NewSUT:   func() struct{} { return struct{}{} },
				NewModel: func() struct{} { return struct{}{} },
				Actions: []stateful.ActionSpec[struct{}, struct{}]{
					stateful.StaticRule("PrefixBadClone", 1,
						gen.Const(panickingClonerArg{failOnSecond: true}),
						func(struct{}, panickingClonerArg) struct{} { return struct{}{} },
						func(*struct{}, panickingClonerArg, struct{}) error { return nil },
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   2,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m struct{}) struct{} { return m },
		}
		// 1 prefix step: [continue=1, act=0, stop=0] -> triggers Invoke during prefix -> Clone panic!
		ev := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{1, 0, 0, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:parallel:model_panic" {
			t.Fatalf("expected id=stateful:parallel:model_panic on prefix Clone panic, got outcome=%s sig=%s msgs=%v",
				ev.Outcome, ev.Sig, ev.FailMsgs)
		}
	})
}

func TestParallelConfigInitNestedSpansRetryEdgeCasesAndSyncTestDeadlock(t *testing.T) {
	// 1. Config.Init with nested spans (gen.SliceOf + gen.MapOf) in RunParallel retries + strict replay.
	t.Run("nested_spans_in_init_retries_and_strict_replay", func(t *testing.T) {
		type nestedModel struct {
			nums []int
			kv   map[string]int
		}
		type nestedSUT struct {
			mu   sync.Mutex
			nums []int
			kv   map[string]int
		}
		var (
			mu          sync.Mutex
			initCalls   atomic.Int64
			seenConfigs []string
		)
		makeCfg := func(buggy bool, record bool) stateful.ParallelConfig[*nestedSUT, nestedModel] {
			return stateful.ParallelConfig[*nestedSUT, nestedModel]{
				Config: stateful.Config[*nestedSUT, nestedModel]{
					Init: func(ht *homun.T) (*nestedSUT, nestedModel) {
						nums := ht.Draw("nums", gen.SliceOf(gen.IntRange(1, 5), 1, 4))
						kv := ht.Draw("kv", gen.MapOf(gen.OneOf("a", "b", "c"), gen.IntRange(1, 10), 1, 3))
						if record {
							initCalls.Add(1)
							keys := slices.Sorted(maps.Keys(kv))
							var sb strings.Builder
							fmt.Fprintf(&sb, "%v|", nums)
							for _, k := range keys {
								fmt.Fprintf(&sb, "%s=%d,", k, kv[k])
							}
							mu.Lock()
							seenConfigs = append(seenConfigs, sb.String())
							mu.Unlock()
						}
						return &nestedSUT{nums: slices.Clone(nums), kv: maps.Clone(kv)},
							nestedModel{nums: slices.Clone(nums), kv: maps.Clone(kv)}
					},
					Actions: []stateful.ActionSpec[*nestedSUT, nestedModel]{
						stateful.StaticRule("Append", 1, gen.IntRange(1, 3),
							func(s *nestedSUT, v int) int {
								s.mu.Lock()
								s.nums = append(s.nums, v)
								n := len(s.nums)
								s.mu.Unlock()
								if buggy && n >= 4 {
									return n + 50
								}
								return n
							},
							func(m *nestedModel, v int, gotLen int) error {
								m.nums = append(m.nums, v)
								if gotLen != len(m.nums) {
									return fmt.Errorf("len=%d want=%d", gotLen, len(m.nums))
								}
								return nil
							},
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   1,
				MaxParallelSteps: 2,
				ParallelRetries:  4,
				ShrinkRetries:    4,
				CloneModel: func(m nestedModel) nestedModel {
					return nestedModel{nums: slices.Clone(m.nums), kv: maps.Clone(m.kv)}
				},
				EqualModel: func(a, b nestedModel) bool {
					return slices.Equal(a.nums, b.nums) && maps.Equal(a.kv, b.kv)
				},
			}
		}

		// Multi-check pass verifies nested spans replay identically within each check.
		resPass := homun.Run("nested_init_pass", stateful.ParallelProperty(makeCfg(false, false)),
			homun.WithChecks(15), homun.WithSeed(930))
		if !resPass.Passed {
			t.Fatalf("expected nested-span Init parallel run to pass:\n%s", resPass.FailureReport)
		}

		// Single check capturing all 4 retry configs via a failing probe -> fixed strict Replay.
		failRes := homun.Run("nested_init_bug", stateful.ParallelProperty(makeCfg(true, false)),
			homun.WithChecks(40), homun.WithSeed(931), homun.WithMaxShrinks(80))
		if failRes.Passed {
			t.Fatal("expected buggy nested-span Init parallel run to fail")
		}
		evBug, err := testhook.EvalStrictReplay("nested_init_bug", stateful.ParallelProperty(makeCfg(true, false)), failRes.Replay)
		if err != nil || evBug.Outcome != tape.OutcomeFail || evBug.SchemaStatus != tape.OutcomePass {
			t.Fatalf("strict replay on buggy nested Init failed: err=%v outcome=%s schema=%s", err, evBug.Outcome, evBug.SchemaStatus)
		}
		// Replay on fixed cfg with recording enabled: verify every Init retry saw identical slice & map!
		homun.Replay(t, failRes.Replay, stateful.ParallelProperty(makeCfg(false, true)), homun.WithIgnorePropHash())
		if len(seenConfigs) == 0 {
			t.Fatal("expected recorded Init configs on Replay")
		}
		for i := 1; i < len(seenConfigs); i++ {
			if seenConfigs[i] != seenConfigs[0] {
				t.Fatalf("retry %d replayed different nested Init config: %q != %q", i, seenConfigs[i], seenConfigs[0])
			}
		}
	})

	// 2. Deterministic retry-only Init panic -> id=stateful:parallel:sut_panic with Config.Init detail.
	t.Run("retry_only_init_panic", func(t *testing.T) {
		var calls atomic.Int64
		cfg := stateful.ParallelConfig[*int, int]{
			Config: stateful.Config[*int, int]{
				Init: func(ht *homun.T) (*int, int) {
					if calls.Add(1) == 2 {
						panic("retry init panic boom")
					}
					v := 0
					return &v, 0
				},
				Actions: []stateful.ActionSpec[*int, int]{
					stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
				},
			},
			Workers:          2,
			MaxParallelSteps: 1,
			ParallelRetries:  2,
			ShrinkRetries:    2,
			CloneModel:       func(m int) int { return m },
		}
		// 2 active workers -> attempt 0 passes, retry 1 panics in Config.Init!
		ev := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{1, 0, 0, 1, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:parallel:sut_panic" {
			t.Fatalf("expected id=stateful:parallel:sut_panic on retry Init panic, got outcome=%s sig=%s msgs=%v",
				ev.Outcome, ev.Sig, ev.FailMsgs)
		}
		joined := strings.Join(ev.FailMsgs, "\n")
		if !strings.Contains(joined, "Config.Init") || !strings.Contains(joined, "retry init panic boom") {
			t.Fatalf("expected Config.Init panic detail in FailMsgs, got:\n%s", joined)
		}
	})

	// 3. Deterministic retry-only Init discard (Assume(false)) -> rebindFailed -> parallel:rebind_mismatch.
	t.Run("retry_only_init_discard", func(t *testing.T) {
		var attempt atomic.Int64
		cfg := stateful.ParallelConfig[*int, int]{
			Config: stateful.Config[*int, int]{
				Init: func(ht *homun.T) (*int, int) {
					if attempt.Add(1) == 2 {
						ht.Assume(false)
					}
					v := 0
					return &v, 0
				},
				Actions: []stateful.ActionSpec[*int, int]{
					stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
				},
			},
			Workers:          2,
			MaxParallelSteps: 1,
			ParallelRetries:  3,
			ShrinkRetries:    3,
			CloneModel:       func(m int) int { return m },
		}
		prop := stateful.ParallelProperty(cfg)
		res := homun.Run("retry_init_discard", func(ht *homun.T) {
			attempt.Store(0)
			prop(ht)
		}, homun.WithChecks(10), homun.WithSeed(932))
		if !res.Passed {
			t.Fatalf("expected retry-only Init discard to be treated as inconclusive rebind_mismatch (not failure):\n%s", res.FailureReport)
		}
		if res.LabelCounts["parallel:rebind_mismatch"] == 0 {
			t.Fatalf("expected parallel:rebind_mismatch > 0 for retry-only Init discard, got labels=%v", res.LabelCounts)
		}
	})

	// 4. Deterministic retry initT.Cleanup panic -> id=stateful:parallel:init_fail with panic detail.
	t.Run("retry_init_cleanup_panic", func(t *testing.T) {
		var calls atomic.Int64
		cfg := stateful.ParallelConfig[*int, int]{
			Config: stateful.Config[*int, int]{
				Init: func(ht *homun.T) (*int, int) {
					if calls.Add(1) == 2 {
						ht.Cleanup(func() { panic("retry cleanup boom") })
					}
					v := 0
					return &v, 0
				},
				Actions: []stateful.ActionSpec[*int, int]{
					stateful.NoArgRule("Noop", 1, func(s *int) int { return *s }, func(*int, int) error { return nil }),
				},
			},
			Workers:          2,
			MaxParallelSteps: 1,
			ParallelRetries:  2,
			ShrinkRetries:    2,
			CloneModel:       func(m int) int { return m },
		}
		ev := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{1, 0, 0, 1, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:parallel:init_fail" {
			t.Fatalf("expected id=stateful:parallel:init_fail on retry cleanup panic, got outcome=%s sig=%s msgs=%v",
				ev.Outcome, ev.Sig, ev.FailMsgs)
		}
		if !strings.Contains(strings.Join(ev.FailMsgs, "\n"), "retry cleanup boom") {
			t.Fatalf("expected retry cleanup panic message, got %v", ev.FailMsgs)
		}
	})

	// 5. Config.Init ht.Cleanup + UseSyncTest: true + worker deadlock -> abortScope0 drops bubble
	//    cleanup without running it outside the bubble, and reports id=stateful:parallel:deadlock.
	t.Run("init_cleanup_synctest_deadlock_abort_scope", func(t *testing.T) {
		var cleanupRan atomic.Bool
		cfg := stateful.ParallelConfig[chan struct{}, int]{
			Config: stateful.Config[chan struct{}, int]{
				Init: func(ht *homun.T) (chan struct{}, int) {
					ch := make(chan struct{})
					ht.Cleanup(func() {
						cleanupRan.Store(true)
					})
					return ch, 0
				},
				Actions: []stateful.ActionSpec[chan struct{}, int]{
					stateful.NoArgRule("Block", 1,
						func(ch chan struct{}) struct{} { <-ch; return struct{}{} },
						func(*int, struct{}) error { return nil },
					),
				},
			},
			Workers:          2,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			UseSyncTest:      true,
			CloneModel:       func(m int) int { return m },
		}
		ev := testhook.EvalShrinkTapeWithT(t, stateful.ParallelPropertyWithT(t, cfg), []uint64{1, 0, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:parallel:deadlock" {
			t.Fatalf("expected id=stateful:parallel:deadlock, got outcome=%s sig=%s msgs=%v",
				ev.Outcome, ev.Sig, ev.FailMsgs)
		}
		if cleanupRan.Load() {
			t.Fatalf("expected abortScope0 to drop bubble-scoped cleanup on synctest deadlock instead of running it outside bubble")
		}
	})

	// 6. Sequential CloseSUTErr returning an error after ObserveIndeterminate -> OutcomeDiscard.
	t.Run("sequential_close_sut_err_after_observe_indeterminate_discards", func(t *testing.T) {
		var closed atomic.Bool
		prop := stateful.Property(stateful.Config[*int, int]{
			MaxSteps: 1,
			NewSUT:   func() *int { v := 0; return &v },
			NewModel: func() int { return 0 },
			CloseSUTErr: func(*int) error {
				closed.Store(true)
				return errors.New("teardown err after discard")
			},
			Actions: []stateful.ActionSpec[*int, int]{
				stateful.NoArgRuleErr("Indet", 1,
					func(*int) (struct{}, error) { return struct{}{}, wrappedIndetErr{indet: true} },
					func(*int, struct{}, error) error { return nil },
				),
			},
		})
		ev := testhook.EvalShrinkTape(prop, []uint64{1, 0, 0})
		if ev.Outcome != tape.OutcomeDiscard {
			t.Fatalf("expected OutcomeDiscard for sequential CloseSUTErr after ObserveIndeterminate, got %s (sig=%s)",
				ev.Outcome, ev.Sig)
		}
		if !closed.Load() {
			t.Fatalf("expected CloseSUTErr to still execute during teardown")
		}
	})
}

func TestMixedBundleRuleSeqRuleNoArgRuleErrFailureIDIsolationAndModelHasherEdgeCases(t *testing.T) {
	// 1. MixedBundleRule: WithBundlePre, WithBundleFormat, WithBundleCloneArgs, liveProb=0 & liveProb=1,
	//    non-nil genArgs in RunParallel, and IndeterminateResult.
	t.Run("mixed_bundle_rule_options_probs_parallel_and_indet", func(t *testing.T) {
		type mModel struct {
			handles stateful.Bundle[string]
		}
		var nonEmpty mModel
		nonEmpty.handles.Add("live1")
		nonEmpty.handles.Add("live2")
		var empty mModel

		// liveProb=0 always draws fallback even when bundle is non-empty.
		specProb0 := stateful.MixedBundleRule("Prob0", 1,
			func(m mModel) stateful.Bundle[string] { return m.handles },
			0.0, gen.Const("synth"),
			nil,
			func(_ struct{}, h string, _ struct{}) string { return h },
			func(_ *mModel, _ string, _ struct{}, _ string) error { return nil },
			stateful.WithBundleFormat[mModel](func(h string, _ struct{}) string { return "FMT:" + h }),
			stateful.WithBundlePre(func(_ mModel, h string, _ struct{}) bool { return h == "synth" }),
		)
		for seed := uint64(1); seed <= 20; seed++ {
			act := specProb0.Gen(nonEmpty).Example(seed)
			if act.String() != "FMT:synth" || !act.Pre(nonEmpty) {
				t.Fatalf("liveProb=0 drew %q (pre=%v), want FMT:synth (pre=true)", act.String(), act.Pre(nonEmpty))
			}
		}

		// liveProb=1 always draws from live bundle when non-empty, and fallback when empty!
		specProb1 := stateful.MixedBundleRule("Prob1", 1,
			func(m mModel) stateful.Bundle[string] { return m.handles },
			1.0, gen.Const("synth"),
			func(_ string, _ mModel) homun.Gen[[]byte] { return gen.Bytes(2, 2) },
			func(_ struct{}, h string, b []byte) string {
				b[0] ^= 0xff // mutate input; WithBundleCloneArgs must isolate!
				return h
			},
			func(_ *mModel, h string, b []byte, res string) error {
				if res != h {
					return fmt.Errorf("handle mismatch")
				}
				return nil
			},
			stateful.WithBundleCloneArgs[mModel, string](func(b []byte) []byte { return slices.Clone(b) }),
		)
		for seed := uint64(1); seed <= 20; seed++ {
			actLive := specProb1.Gen(nonEmpty).Example(seed)
			if !strings.Contains(actLive.String(), "live1") && !strings.Contains(actLive.String(), "live2") {
				t.Fatalf("liveProb=1 on non-empty bundle drew %q, want live handle", actLive.String())
			}
			actEmpty := specProb1.Gen(empty).Example(seed)
			if !strings.Contains(actEmpty.String(), "synth") {
				t.Fatalf("liveProb=1 on empty bundle drew %q, want synth fallback", actEmpty.String())
			}
		}

		// MixedBundleRule with non-nil genArgs + IndeterminateResult in RunParallel.
		type mSUT struct {
			mu   sync.Mutex
			vals map[string]int
		}
		type pmModel struct {
			keys stateful.Bundle[string]
			vals map[string]int
		}
		parCfg := stateful.ParallelConfig[*mSUT, pmModel]{
			Config: stateful.Config[*mSUT, pmModel]{
				NewSUT: func() *mSUT { return &mSUT{vals: map[string]int{"k1": 0}} },
				NewModel: func() pmModel {
					var b stateful.Bundle[string]
					b.Add("k1")
					return pmModel{keys: b, vals: map[string]int{"k1": 0}}
				},
				Actions: []stateful.ActionSpec[*mSUT, pmModel]{
					stateful.MixedBundleRule("MaybeInc", 2,
						func(m pmModel) stateful.Bundle[string] { return m.keys },
						0.7, gen.Const("missing"),
						func(_ string, _ pmModel) homun.Gen[int] { return gen.IntRange(1, 3) },
						func(s *mSUT, h string, d int) indeterminateRPCRes {
							s.mu.Lock()
							defer s.mu.Unlock()
							if _, ok := s.vals[h]; ok {
								s.vals[h] += d
								return indeterminateRPCRes{timedOut: true}
							}
							return indeterminateRPCRes{val: -1}
						},
						func(m *pmModel, h string, d int, res indeterminateRPCRes) error {
							if _, ok := m.vals[h]; ok {
								m.vals[h] += d
								return nil
							}
							if res.val != -1 {
								return fmt.Errorf("missing key %q got %d", h, res.val)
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
			CloneModel: func(m pmModel) pmModel {
				return pmModel{keys: m.keys.Clone(), vals: maps.Clone(m.vals)}
			},
			EqualModel: func(a, b pmModel) bool {
				return a.keys.Equal(b.keys) && maps.Equal(a.vals, b.vals)
			},
			FinalSnapshot: func(s *mSUT) func(pmModel) error {
				s.mu.Lock()
				snap := maps.Clone(s.vals)
				s.mu.Unlock()
				return func(m pmModel) error {
					if !maps.Equal(snap, m.vals) {
						return fmt.Errorf("final %v != %v", snap, m.vals)
					}
					return nil
				}
			},
		}
		stateful.RunParallel(t, parCfg, homun.WithPropID("mixed_bundle_par_indet"), homun.WithChecks(20), homun.WithSeed(940))
	})

	// 2. SeqRule standalone rejected by BOTH ParallelProperty and ParallelPropertyWithT.
	t.Run("seq_rule_standalone_rejected_in_parallel", func(t *testing.T) {
		seqOnlyCfg := stateful.ParallelConfig[struct{}, int]{
			Config: stateful.Config[struct{}, int]{
				NewSUT:   func() struct{} { return struct{}{} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[struct{}, int]{
					stateful.SeqRule("DynSeqOnly", 1,
						func(int) homun.Gen[int] { return gen.Const(1) },
						func(struct{}, *int, int) error { return nil },
					),
				},
			},
			CloneModel: func(m int) int { return m },
		}
		assertPanicsWith(t, "sequential-only", func() {
			stateful.ParallelProperty(seqOnlyCfg)
		})
		assertPanicsWith(t, "sequential-only", func() {
			stateful.ParallelPropertyWithT(t, seqOnlyCfg)
		})
	})

	// 3. NoArgRuleErr options: WithNoArgPre, WithNoArgFormat, and nil opt ignored safely.
	t.Run("no_arg_rule_err_options", func(t *testing.T) {
		spec := stateful.NoArgRuleErr("Ping", 1,
			func(struct{}) (int, error) { return 1, nil },
			func(*int, int, error) error { return nil },
			nil,
			stateful.WithNoArgPre(func(m int) bool { return m > 0 }),
			stateful.WithNoArgFormat[int](func() string { return "CUSTOM_PING()" }),
		)
		act := spec.Gen(0).Example(1)
		if act.String() != "CUSTOM_PING()" {
			t.Fatalf("expected CUSTOM_PING(), got %q", act.String())
		}
		if act.Pre(0) {
			t.Fatalf("expected Pre(0) == false")
		}
		if !act.Pre(1) {
			t.Fatalf("expected Pre(1) == true")
		}
	})

	// 4. WithFailureID SameFailure shrinking isolation: shrinking a deeper bug (id=bug:deep)
	//    must NEVER swap to a shorter/smaller bug (id=bug:shallow).
	t.Run("with_failure_id_same_failure_shrinking_isolation", func(t *testing.T) {
		var shallowHits atomic.Int64
		cfg := stateful.Config[*int, int]{
			MaxSteps: 8,
			NewSUT:   func() *int { v := 0; return &v },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*int, int]{
				// Action 0: triggers bug:shallow immediately if invoked with arg == 0!
				stateful.StaticRule("ShallowOrStep", 1, gen.IntRange(0, 10),
					func(s *int, v int) int { *s += v; return v },
					func(m *int, v int, _ int) error {
						if v == 0 {
							shallowHits.Add(1)
							return homun.WithFailureID("bug:shallow", errors.New("shallow bug on 0"))
						}
						*m += v
						if *m >= 12 {
							return homun.WithFailureID("bug:deep", errors.New("deep bug at sum>=12"))
						}
						return nil
					},
				),
			},
		}
		// Pick a seed that hits bug:deep first (not bug:shallow on step 1); during shrinking,
		// zeroing any arg tries v=0 (bug:shallow), which SameFailure MUST reject, preserving id=bug:deep!
		var res homun.Result
		foundDeep := false
		for seed := uint64(1); seed <= 50; seed++ {
			shallowHits.Store(0)
			cand := homun.Run("same_failure_isolation", stateful.Property(cfg),
				homun.WithChecks(40), homun.WithSeed(seed), homun.WithMaxShrinks(200))
			if !cand.Passed && cand.FailureSig == "id=bug:deep" {
				res = cand
				foundDeep = true
				break
			}
		}
		if !foundDeep {
			t.Fatal("failed to find seed triggering id=bug:deep without swapping to id=bug:shallow")
		}
		if shallowHits.Load() == 0 {
			t.Fatal("expected shrinker to probe bug:shallow (v=0) and reject it via SameFailure")
		}
		if res.FailureSig != "id=bug:deep" {
			t.Fatalf("SameFailure shrinking swapped FailureID: got %q, want id=bug:deep\n%s",
				res.FailureSig, res.FailureReport)
		}
		if res.MinChoices > res.OrigChoices {
			t.Fatalf("expected MinChoices <= OrigChoices (%d > %d)", res.MinChoices, res.OrigChoices)
		}
		// Verify strict replay reproduces id=bug:deep.
		evDeep, err := testhook.EvalStrictReplay("same_failure_isolation", stateful.Property(cfg), res.Replay)
		if err != nil || evDeep.Outcome != tape.OutcomeFail || evDeep.Sig.String() != "id=bug:deep" {
			t.Fatalf("expected strict replay id=bug:deep, got err=%v outcome=%s sig=%s", err, evDeep.Outcome, evDeep.Sig)
		}
	})

	// 5. ModelHasher comprehensive edge cases.
	t.Run("model_hasher_edge_cases", func(t *testing.T) {
		hashFloat := func(f float64) uint64 {
			h := stateful.NewModelHasher()
			h.WriteFloat64(f)
			return h.Sum64()
		}
		// Signaling NaN, negative quiet NaN, and math.NaN() all hash identically.
		sNaN := math.Float64frombits(0x7ff0000000000001)
		negQNaN := math.Float64frombits(0xfff8000000000001)
		if !math.IsNaN(sNaN) || !math.IsNaN(negQNaN) {
			t.Fatal("expected NaN test bit patterns")
		}
		if hashFloat(sNaN) != hashFloat(math.NaN()) || hashFloat(negQNaN) != hashFloat(math.NaN()) {
			t.Fatalf("signaling/negative NaN did not canonicalize to math.NaN(): sNaN=%x negQNaN=%x std=%x",
				hashFloat(sNaN), hashFloat(negQNaN), hashFloat(math.NaN()))
		}
		// +Inf vs -Inf are distinct.
		if hashFloat(math.Inf(1)) == hashFloat(math.Inf(-1)) {
			t.Fatal("+Inf and -Inf must hash differently")
		}
		// Extreme integer boundaries are distinct and deterministic.
		hMin := stateful.NewModelHasher()
		hMin.WriteInt64(math.MinInt64)
		hMax := stateful.NewModelHasher()
		hMax.WriteInt64(math.MaxInt64)
		hMaxU := stateful.NewModelHasher()
		hMaxU.WriteUint64(math.MaxUint64)
		if hMin.Sum64() == hMax.Sum64() || hMax.Sum64() == hMaxU.Sum64() || hMin.Sum64() == hMaxU.Sum64() {
			t.Fatalf("extreme integer boundaries collided: min=%x max=%x maxU=%x",
				hMin.Sum64(), hMax.Sum64(), hMaxU.Sum64())
		}

		// nil vs empty equivalence for WriteBytes, HashSlice, HashMap, and Bundle.Hash.
		hbNil, hbEmpty := stateful.NewModelHasher(), stateful.NewModelHasher()
		hbNil.WriteBytes(nil)
		hbEmpty.WriteBytes([]byte{})
		if hbNil.Sum64() != hbEmpty.Sum64() {
			t.Fatal("nil vs empty []byte should hash identically")
		}

		hsNil, hsEmpty := stateful.NewModelHasher(), stateful.NewModelHasher()
		stateful.HashSlice(hsNil, []int(nil), (*stateful.ModelHasher).WriteInt)
		stateful.HashSlice(hsEmpty, []int{}, (*stateful.ModelHasher).WriteInt)
		if hsNil.Sum64() != hsEmpty.Sum64() {
			t.Fatal("nil vs empty slice should hash identically")
		}

		hmNil, hmEmpty := stateful.NewModelHasher(), stateful.NewModelHasher()
		stateful.HashMap(hmNil, map[string]int(nil), (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		stateful.HashMap(hmEmpty, map[string]int{}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		if hmNil.Sum64() != hmEmpty.Sum64() {
			t.Fatal("nil vs empty map should hash identically")
		}

		var bZero, bEmptied stateful.Bundle[string]
		bEmptied.Add("x")
		bEmptied.Remove("x")
		hBZero, hBEmptied := stateful.NewModelHasher(), stateful.NewModelHasher()
		bZero.Hash(hBZero, (*stateful.ModelHasher).WriteString)
		bEmptied.Hash(hBEmptied, (*stateful.ModelHasher).WriteString)
		if hBZero.Sum64() != hBEmptied.Sum64() {
			t.Fatal("zero vs emptied Bundle should hash identically")
		}

		// Consecutive slice/map/Bundle boundary-collision resistance.
		sA, sB := stateful.NewModelHasher(), stateful.NewModelHasher()
		stateful.HashSlice(sA, []int{1, 2}, (*stateful.ModelHasher).WriteInt)
		stateful.HashSlice(sA, []int{3}, (*stateful.ModelHasher).WriteInt)
		stateful.HashSlice(sB, []int{1}, (*stateful.ModelHasher).WriteInt)
		stateful.HashSlice(sB, []int{2, 3}, (*stateful.ModelHasher).WriteInt)
		if sA.Sum64() == sB.Sum64() {
			t.Fatal("consecutive HashSlice boundary collision")
		}

		mA, mB := stateful.NewModelHasher(), stateful.NewModelHasher()
		stateful.HashMap(mA, map[string]int{"a": 1, "b": 2}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		stateful.HashMap(mA, map[string]int{"c": 3}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		stateful.HashMap(mB, map[string]int{"a": 1}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		stateful.HashMap(mB, map[string]int{"b": 2, "c": 3}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		if mA.Sum64() == mB.Sum64() {
			t.Fatal("consecutive HashMap boundary collision")
		}

		var b1, b2, b3, b4 stateful.Bundle[string]
		b1.Add("a")
		b1.Add("b")
		b2.Add("c")
		b3.Add("a")
		b4.Add("b")
		b4.Add("c")
		hbA, hbB := stateful.NewModelHasher(), stateful.NewModelHasher()
		b1.Hash(hbA, (*stateful.ModelHasher).WriteString)
		b2.Hash(hbA, (*stateful.ModelHasher).WriteString)
		b3.Hash(hbB, (*stateful.ModelHasher).WriteString)
		b4.Hash(hbB, (*stateful.ModelHasher).WriteString)
		if hbA.Sum64() == hbB.Sum64() {
			t.Fatal("consecutive Bundle.Hash boundary collision")
		}

		// Nil-hasher and nil-callback panics.
		h := stateful.NewModelHasher()
		assertPanicsWith(t, "hasher must not be nil", func() {
			stateful.HashSlice(nil, []int{1}, (*stateful.ModelHasher).WriteInt)
		})
		assertPanicsWith(t, "writeElem must not be nil", func() {
			stateful.HashSlice[int](h, []int{1}, nil)
		})
		assertPanicsWith(t, "hasher must not be nil", func() {
			stateful.HashMap(nil, map[string]int{"a": 1}, (*stateful.ModelHasher).WriteString, (*stateful.ModelHasher).WriteInt)
		})
		assertPanicsWith(t, "writeKey must not be nil", func() {
			stateful.HashMap[string, int](h, map[string]int{"a": 1}, nil, (*stateful.ModelHasher).WriteInt)
		})
		assertPanicsWith(t, "writeVal must not be nil", func() {
			stateful.HashMap[string, int](h, map[string]int{"a": 1}, (*stateful.ModelHasher).WriteString, nil)
		})
		assertPanicsWith(t, "hasher must not be nil", func() {
			b1.Hash(nil, (*stateful.ModelHasher).WriteString)
		})
		assertPanicsWith(t, "writeItem must not be nil", func() {
			b1.Hash(h, nil)
		})

		// Sum64 idempotence across repeated reads & interleaved writes.
		hi := stateful.NewModelHasher()
		hi.WriteString("hello")
		v1 := hi.Sum64()
		v2 := hi.Sum64()
		if v1 != v2 {
			t.Fatalf("Sum64 not idempotent: %x != %x", v1, v2)
		}
		hi.WriteInt(42)
		v3 := hi.Sum64()
		v4 := hi.Sum64()
		if v3 != v4 || v3 == v1 {
			t.Fatalf("Sum64 after write not idempotent or unchanged: v1=%x v3=%x v4=%x", v1, v3, v4)
		}
	})
}
