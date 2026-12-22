package stateful_test

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestStatefulPropertyActionLabels(t *testing.T) {
	// 1. Mixed runnable actions + never-runnable action: verify action:<name>, empty_plan, and no skipped action labels.
	cfg := stateful.Config[*atomic.Int64, int64]{
		MaxSteps: 6,
		NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
		NewModel: func() int64 { return 0 },
		Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
			stateful.StaticRule("Inc", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) int64 { return sut.Add(1) },
				func(m *int64, _ struct{}, res int64) error { *m++; return nil },
			),
			stateful.StaticRule("Read", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) int64 { return sut.Load() },
				func(m *int64, _ struct{}, res int64) error { return nil },
			),
			stateful.StaticRule("Blocked", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) struct{} { return struct{}{} },
				func(m *int64, _ struct{}, _ struct{}) error { return nil },
				stateful.RuleOpts[int64, struct{}]{
					Pre: func(int64, struct{}) bool { return false },
				},
			),
		},
	}

	res := homun.Run("seq_action_labels", stateful.Property(cfg),
		homun.WithChecks(80), homun.WithSeed(7), homun.WithStats())
	if !res.Passed {
		t.Fatalf("unexpected failure:\n%s", res.FailureReport)
	}
	if res.LabelCounts["action:Inc"] == 0 {
		t.Fatalf("expected action:Inc > 0, got labels=%v", res.LabelCounts)
	}
	if res.LabelCounts["action:Read"] == 0 {
		t.Fatalf("expected action:Read > 0, got labels=%v", res.LabelCounts)
	}
	if got := res.LabelCounts["action:Blocked"]; got != 0 {
		t.Fatalf("expected action:Blocked == 0 (Pre always false), got %d (labels=%v)", got, res.LabelCounts)
	}

	// 2. All-blocked config: every iteration is either empty_plan (0 drawn steps) or all_pre_skipped (>=1 drawn steps).
	blockedCfg := stateful.Config[*atomic.Int64, int64]{
		MaxSteps: 4,
		NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
		NewModel: func() int64 { return 0 },
		Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
			stateful.StaticRule("Never", 1, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) struct{} { return struct{}{} },
				func(m *int64, _ struct{}, _ struct{}) error { return nil },
				stateful.RuleOpts[int64, struct{}]{
					Pre: func(int64, struct{}) bool { return false },
				},
			),
		},
	}

	blockedRes := homun.Run("seq_blocked_labels", stateful.Property(blockedCfg),
		homun.WithChecks(80), homun.WithSeed(11))
	if !blockedRes.Passed {
		t.Fatalf("unexpected failure:\n%s", blockedRes.FailureReport)
	}
	emptyCount := blockedRes.LabelCounts["stateful:empty_plan"]
	skippedCount := blockedRes.LabelCounts["stateful:all_pre_skipped"]
	if emptyCount == 0 {
		t.Fatalf("expected stateful:empty_plan > 0 across 80 runs, got labels=%v", blockedRes.LabelCounts)
	}
	if skippedCount == 0 {
		t.Fatalf("expected stateful:all_pre_skipped > 0 across 80 runs, got labels=%v", blockedRes.LabelCounts)
	}
	if emptyCount+skippedCount != blockedRes.Checks {
		t.Fatalf("expected empty_plan (%d) + all_pre_skipped (%d) == Checks (%d), labels=%v",
			emptyCount, skippedCount, blockedRes.Checks, blockedRes.LabelCounts)
	}
	if got := blockedRes.LabelCounts["action:Never"]; got != 0 {
		t.Fatalf("expected action:Never == 0, got %d", got)
	}
}

func TestStatefulParallelPropertyActionLabels(t *testing.T) {
	// 1. Mixed prefix/worker actions + blocked action.
	parCfg := stateful.ParallelConfig[*atomic.Int64, int64]{
		NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
		NewModel: func() int64 { return 0 },
		Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
			stateful.StaticRule("Inc", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) int64 { return sut.Add(1) },
				func(m *int64, _ struct{}, res int64) error {
					*m++
					return nil
				},
			),
			stateful.StaticRule("Read", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) int64 { return sut.Load() },
				func(m *int64, _ struct{}, res int64) error { return nil },
			),
			stateful.StaticRule("Blocked", 2, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) struct{} { return struct{}{} },
				func(m *int64, _ struct{}, _ struct{}) error { return nil },
				stateful.RuleOpts[int64, struct{}]{
					Pre: func(int64, struct{}) bool { return false },
				},
			),
		},
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 3,
		ParallelRetries:  2,
		CloneModel:       func(m int64) int64 { return m },
		EqualModel:       func(a, b int64) bool { return a == b },
	}

	res := homun.Run("par_action_labels", stateful.ParallelProperty(parCfg),
		homun.WithChecks(60), homun.WithSeed(13), homun.WithStats())
	if !res.Passed {
		t.Fatalf("unexpected parallel failure:\n%s", res.FailureReport)
	}
	if res.LabelCounts["action:Inc"] == 0 {
		t.Fatalf("expected action:Inc > 0, got labels=%v", res.LabelCounts)
	}
	if res.LabelCounts["action:Read"] == 0 {
		t.Fatalf("expected action:Read > 0, got labels=%v", res.LabelCounts)
	}
	if got := res.LabelCounts["action:Blocked"]; got != 0 {
		t.Fatalf("expected action:Blocked == 0, got %d (labels=%v)", got, res.LabelCounts)
	}

	// 2. All-blocked parallel config: every iteration must record either empty_plan or all_pre_skipped.
	blockedParCfg := stateful.ParallelConfig[*atomic.Int64, int64]{
		NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
		NewModel: func() int64 { return 0 },
		Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
			stateful.StaticRule("Never", 1, gen.Const(struct{}{}),
				func(sut *atomic.Int64, _ struct{}) struct{} { return struct{}{} },
				func(m *int64, _ struct{}, _ struct{}) error { return nil },
				stateful.RuleOpts[int64, struct{}]{
					Pre: func(int64, struct{}) bool { return false },
				},
			),
		},
		Workers:          2,
		MaxPrefixSteps:   1,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int64) int64 { return m },
		EqualModel:       func(a, b int64) bool { return a == b },
	}

	blockedRes := homun.Run("par_blocked_labels", stateful.ParallelProperty(blockedParCfg),
		homun.WithChecks(80), homun.WithSeed(17))
	if !blockedRes.Passed {
		t.Fatalf("unexpected failure:\n%s", blockedRes.FailureReport)
	}
	emptyCount := blockedRes.LabelCounts["stateful:empty_plan"]
	skippedCount := blockedRes.LabelCounts["stateful:all_pre_skipped"]
	if emptyCount == 0 {
		t.Fatalf("expected stateful:empty_plan > 0 across 80 runs, got labels=%v", blockedRes.LabelCounts)
	}
	if skippedCount == 0 {
		t.Fatalf("expected stateful:all_pre_skipped > 0 across 80 runs, got labels=%v", blockedRes.LabelCounts)
	}
	if emptyCount+skippedCount != blockedRes.Checks {
		t.Fatalf("expected empty_plan (%d) + all_pre_skipped (%d) == Checks (%d), labels=%v",
			emptyCount, skippedCount, blockedRes.Checks, blockedRes.LabelCounts)
	}
	if got := blockedRes.LabelCounts["action:Never"]; got != 0 {
		t.Fatalf("expected action:Never == 0, got %d", got)
	}

	// 3. Prefix-only execution (actions run in prefix even when worker steps are empty).
	prefixOnlyCfg := parCfg
	prefixOnlyCfg.MaxPrefixSteps = 3
	prefixOnlyCfg.MaxParallelSteps = 1
	prefixOnlyCfg.Actions = []stateful.ActionSpec[*atomic.Int64, int64]{
		stateful.StaticRule("PrefixStep", 1, gen.Const(struct{}{}),
			func(sut *atomic.Int64, _ struct{}) int64 { return sut.Add(1) },
			func(m *int64, _ struct{}, _ int64) error { *m++; return nil },
		),
	}
	prefixRes := homun.Run("par_prefix_action_labels", stateful.ParallelProperty(prefixOnlyCfg),
		homun.WithChecks(30), homun.WithSeed(23))
	if !prefixRes.Passed {
		t.Fatalf("unexpected failure:\n%s", prefixRes.FailureReport)
	}
	if prefixRes.LabelCounts["action:PrefixStep"] == 0 {
		t.Fatalf("expected action:PrefixStep > 0, got labels=%v", prefixRes.LabelCounts)
	}
}

func TestStatefulDiagnosticsAndErrorAtomicityAndHashModelNovelty(t *testing.T) {
	t.Run("stats_reports_never_executed_actions_and_transition_coverage", func(t *testing.T) {
		cfg := stateful.Config[*atomic.Int64, int64]{
			MaxSteps: 6,
			NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
			NewModel: func() int64 { return 0 },
			Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
				stateful.StaticRule("Inc", 2, gen.Const(struct{}{}),
					func(sut *atomic.Int64, _ struct{}) int64 { return sut.Add(1) },
					func(m *int64, _ struct{}, _ int64) error { *m++; return nil },
				),
				stateful.StaticRule("Read", 2, gen.Const(struct{}{}),
					func(sut *atomic.Int64, _ struct{}) int64 { return sut.Load() },
					func(m *int64, _ struct{}, _ int64) error { return nil },
				),
				stateful.StaticRule("Dead", 1, gen.Const(struct{}{}),
					func(sut *atomic.Int64, _ struct{}) struct{} { return struct{}{} },
					func(m *int64, _ struct{}, _ struct{}) error { return nil },
					stateful.RuleOpts[int64, struct{}]{
						Pre: func(int64, struct{}) bool { return false },
					},
				),
			},
		}
		res := homun.Run("seq_diag", stateful.Property(cfg),
			homun.WithChecks(60), homun.WithSeed(7), homun.WithWorkers(2), homun.WithStats())
		if !res.Passed {
			t.Fatalf("unexpected failure:\n%s", res.FailureReport)
		}
		if !strings.Contains(res.StatsReport, "[WARN] never-executed actions (1/3): Dead") {
			t.Fatalf("expected Dead action warning in StatsReport, got:\n%s", res.StatsReport)
		}
		if !strings.Contains(res.StatsReport, "action transitions observed (active actions):") {
			t.Fatalf("expected active action transitions in StatsReport, got:\n%s", res.StatsReport)
		}
	})

	t.Run("CheckOnError_catches_partial_state_leak_for_RuleErr_and_single_error_Rule", func(t *testing.T) {
		type leakyStore struct {
			committed int
			dirty     bool
		}
		errRejected := errors.New("rejected")

		// 1. StaticRuleErr partial mutation on error caught with distinct FailureID.
		cfgErr := stateful.Config[*leakyStore, int]{
			MaxSteps: 8,
			NewSUT:   func() *leakyStore { return &leakyStore{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*leakyStore, int]{
				stateful.StaticRuleErr("Write", 1, gen.IntRange(0, 10),
					func(s *leakyStore, v int) (int, error) {
						if v >= 5 {
							s.dirty = true // BUG: leaked partial mutation before returning error!
							return 0, errRejected
						}
						s.committed += v
						return s.committed, nil
					},
					func(m *int, v int, res int, err error) error {
						if v >= 5 {
							if !errors.Is(err, errRejected) {
								return fmt.Errorf("expected errRejected, got %v", err)
							}
							return nil
						}
						if err != nil {
							return err
						}
						*m += v
						return nil
					},
				),
			},
			CheckOnError: func(s *leakyStore, m int, action string, callErr error) error {
				if s.dirty {
					return fmt.Errorf("%s leaked dirty state on error %v", action, callErr)
				}
				return nil
			},
		}
		res := homun.Run("check_on_error_rule_err", stateful.Property(cfgErr), homun.WithChecks(50), homun.WithSeed(3))
		if res.Passed {
			t.Fatal("expected CheckOnError to catch dirty state leak")
		}
		if res.FailureSig != "id=stateful:error_atomicity:Write" {
			t.Fatalf("expected FailureSig id=stateful:error_atomicity:Write, got %q\n%s", res.FailureSig, res.FailureReport)
		}

		// 2. Single-error StaticRule (R == error) also triggers CheckOnError automatically.
		cfgSingleErr := stateful.Config[*leakyStore, int]{
			MaxSteps: 8,
			NewSUT:   func() *leakyStore { return &leakyStore{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*leakyStore, int]{
				stateful.StaticRule("Apply", 1, gen.IntRange(0, 10),
					func(s *leakyStore, v int) error {
						if v >= 4 {
							s.dirty = true
							return errRejected
						}
						s.committed += v
						return nil
					},
					func(m *int, v int, err error) error {
						if v >= 4 {
							return nil
						}
						*m += v
						return nil
					},
				),
			},
			CheckOnError: func(s *leakyStore, _ int, action string, _ error) error {
				if s.dirty {
					return fmt.Errorf("%s leaked dirty state", action)
				}
				return nil
			},
		}
		resSingle := homun.Run("check_on_error_single", stateful.Property(cfgSingleErr), homun.WithChecks(50), homun.WithSeed(3))
		if resSingle.Passed || resSingle.FailureSig != "id=stateful:error_atomicity:Apply" {
			t.Fatalf("expected single-error StaticRule to trigger CheckOnError, got passed=%v sig=%q", resSingle.Passed, resSingle.FailureSig)
		}

		// 3. ParallelConfig rejects Config.CheckOnError loudly.
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = stateful.ParallelProperty(stateful.ParallelConfig[*leakyStore, int]{
				Config:     cfgErr,
				CloneModel: func(m int) int { return m },
			})
		}()
		if !panicked {
			t.Fatal("expected ParallelProperty to panic when Config.CheckOnError is set")
		}
	})

	t.Run("Config_HashModel_guides_WithCoverageGuided_and_falls_back_in_ParallelConfig", func(t *testing.T) {
		// 5-step sequential lockbox: only exact sequence A -> B -> C -> D -> E reaches stage 5.
		type box struct{ stage int }
		cfg := stateful.Config[*box, int]{
			MaxSteps: 10,
			NewSUT:   func() *box { return &box{} },
			NewModel: func() int { return 0 },
			HashModel: func(m int) uint64 {
				h := stateful.NewModelHasher()
				h.WriteInt(m)
				return h.Sum64()
			},
			Actions: []stateful.ActionSpec[*box, int]{
				stateful.NoArgRule("Step1", 1,
					func(b *box) int {
						if b.stage == 0 {
							b.stage = 1
						}
						return b.stage
					},
					func(m *int, _ int) error {
						if *m == 0 {
							*m = 1
						}
						return nil
					},
				),
				stateful.NoArgRule("Step2", 1,
					func(b *box) int {
						if b.stage == 1 {
							b.stage = 2
						}
						return b.stage
					},
					func(m *int, _ int) error {
						if *m == 1 {
							*m = 2
						}
						return nil
					},
				),
				stateful.NoArgRule("Step3", 1,
					func(b *box) int {
						if b.stage == 2 {
							b.stage = 3
						}
						return b.stage
					},
					func(m *int, _ int) error {
						if *m == 2 {
							*m = 3
						}
						return nil
					},
				),
				stateful.NoArgRule("Noise", 4,
					func(b *box) int { return b.stage },
					func(m *int, _ int) error { return nil },
				),
			},
			CheckInvariant: func(b *box, m int) error {
				if b.stage >= 3 {
					return errors.New("reached deep stage 3")
				}
				return nil
			},
		}
		res := homun.Run("stateful_hash_novelty", stateful.Property(cfg),
			homun.WithChecks(300), homun.WithSeed(42), homun.WithCoverageGuided(), homun.WithStats())
		if res.Passed {
			t.Fatalf("expected HashModel novelty guidance to reach stage 3, stats:\n%s", res.StatsReport)
		}
		if !strings.Contains(res.StatsReport, "novelty=+") {
			t.Fatalf("expected novelty=+N in StatsReport, got:\n%s", res.StatsReport)
		}

		// Verify ParallelConfig inherits Config.HashModel when ParallelConfig.HashModel is nil.
		var hashCalled atomic.Int64
		parCfg := stateful.ParallelConfig[*atomic.Int64, int64]{
			Config: stateful.Config[*atomic.Int64, int64]{
				NewSUT:   func() *atomic.Int64 { return &atomic.Int64{} },
				NewModel: func() int64 { return 0 },
				HashModel: func(m int64) uint64 {
					hashCalled.Add(1)
					h := stateful.NewModelHasher()
					h.WriteInt64(m)
					return h.Sum64()
				},
				Actions: []stateful.ActionSpec[*atomic.Int64, int64]{
					stateful.NoArgRule("Inc", 1,
						func(sut *atomic.Int64) int64 { return sut.Add(1) },
						func(m *int64, _ int64) error { *m++; return nil },
					),
				},
			},
			Workers:          2,
			MaxParallelSteps: 2,
			ParallelRetries:  2,
			CloneModel:       func(m int64) int64 { return m },
			EqualModel:       func(a, b int64) bool { return a == b },
		}
		parRes := homun.Run("par_inherited_hash", stateful.ParallelProperty(parCfg),
			homun.WithChecks(10), homun.WithSeed(1), homun.WithStats())
		if !parRes.Passed {
			t.Fatalf("unexpected parallel failure:\n%s", parRes.FailureReport)
		}
		if hashCalled.Load() == 0 {
			t.Fatal("expected ParallelConfig to inherit embedded Config.HashModel")
		}
	})
}
