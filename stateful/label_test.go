package stateful_test

import (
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
		Config: stateful.Config[*atomic.Int64, int64]{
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
		Config: stateful.Config[*atomic.Int64, int64]{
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
