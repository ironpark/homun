package stateful_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
	"github.com/ironpark/homun/stateful"
)

type livenessSUT struct {
	pending      bool
	resolved     bool
	stuck        bool
	steps        int
	allowSkipped bool
}

type livenessModel struct {
	pending  bool
	resolved bool
	steps    int
}

func makeLivenessActions(stuckOnTrigger bool) []stateful.ActionSpec[*livenessSUT, livenessModel] {
	return []stateful.ActionSpec[*livenessSUT, livenessModel]{
		stateful.StaticRule("Trigger", 1, gen.Const(struct{}{}),
			func(s *livenessSUT, _ struct{}) bool {
				s.pending = true
				s.resolved = false
				if stuckOnTrigger {
					s.stuck = true
				}
				s.steps++
				return true
			},
			func(m *livenessModel, _ struct{}, _ bool) error {
				m.pending = true
				m.resolved = false
				m.steps++
				return nil
			},
		),
		stateful.StaticRule("Noop", 2, gen.Const(struct{}{}),
			func(s *livenessSUT, _ struct{}) bool {
				s.steps++
				return true
			},
			func(m *livenessModel, _ struct{}, _ bool) error {
				m.steps++
				return nil
			},
		),
		stateful.StaticRule("Cancel", 1, gen.Const(struct{}{}),
			func(s *livenessSUT, _ struct{}) bool {
				s.pending = false
				s.steps++
				return true
			},
			func(m *livenessModel, _ struct{}, _ bool) error {
				m.pending = false
				m.steps++
				return nil
			},
		),
		stateful.StaticRule("Resolve", 1, gen.Const(struct{}{}),
			func(s *livenessSUT, _ struct{}) bool {
				if !s.stuck {
					s.pending = false
					s.resolved = true
				}
				s.steps++
				return s.resolved
			},
			func(m *livenessModel, _ struct{}, ok bool) error {
				if ok {
					m.pending = false
					m.resolved = true
				}
				m.steps++
				return nil
			},
		),
	}
}

func TestLiveness_WithinStepsDetectionAndAntiTruncationShrinking(t *testing.T) {
	// Once Trigger runs, pending=true and Resolve cannot clear it (stuck=true).
	// WithinSteps=3 requires at least 3 executed steps AFTER the Trigger step (total >= 4 executed steps).
	// Shrinking must NOT truncate the trace to <4 executed steps!
	cfg := stateful.Config[*livenessSUT, livenessModel]{
		MaxSteps: 20,
		NewSUT:   func() *livenessSUT { return &livenessSUT{} },
		NewModel: func() livenessModel { return livenessModel{} },
		Actions:  makeLivenessActions(true)[:2], // only Trigger and Noop
		Liveness: []stateful.LivenessSpec[*livenessSUT, livenessModel]{
			{
				Name:        "must_resolve",
				WithinSteps: 3,
				When:        func(_ *livenessSUT, m livenessModel) bool { return m.pending },
				Hold:        func(s *livenessSUT, _ livenessModel) bool { return !s.pending },
			},
		},
	}

	res := homun.Run("liveness_within_steps", stateful.Property(cfg), homun.WithChecks(100), homun.WithSeed(42))
	if res.Passed {
		t.Fatalf("expected liveness_within_steps to fail")
	}
	if res.FailureSig != "id=stateful:liveness:must_resolve" {
		t.Fatalf("expected FailureSig id=stateful:liveness:must_resolve, got %q\n%s", res.FailureSig, res.FailureReport)
	}
	// Trigger at step 1, then 3 executed steps -> failure at step 4 (armed at step 1).
	// Because the shrinker deletes irrelevant prefix/suffix steps, the shrunk trace must have
	// exactly 4 executed steps (1 Trigger + 3 subsequent steps), proving no vacuous truncation.
	if len(res.Logs) != 4 {
		t.Fatalf("expected shrunk trace to preserve full 1+WithinSteps=4 executed steps, got %d:\n%v\nreport:\n%s",
			len(res.Logs), res.Logs, res.FailureReport)
	}
	if !strings.Contains(res.FailureReport, "at step 4") || !strings.Contains(res.FailureReport, "armed at step 1") {
		t.Fatalf("expected failure at step 4 (armed at step 1), got:\n%s", res.FailureReport)
	}
	// Verify strict Replay reproduces the exact failure on the buggy cfg.
	evBug, err := testhook.EvalStrictReplay("liveness_within_steps", stateful.Property(cfg), res.Replay)
	if err != nil {
		t.Fatalf("EvalStrictReplay(buggy) failed: %v", err)
	}
	if evBug.Outcome != tape.OutcomeFail || evBug.SchemaStatus != tape.OutcomePass {
		t.Fatalf("expected strict replay on buggy cfg to fail with SchemaPass, got outcome=%s schema=%s sig=%s",
			evBug.Outcome, evBug.SchemaStatus, evBug.Sig)
	}
	if evBug.Sig.String() != "id=stateful:liveness:must_resolve" {
		t.Fatalf("expected strict replay sig id=stateful:liveness:must_resolve, got %q", evBug.Sig.String())
	}
	// Swap Hold to always true to verify Replay runs cleanly without panics when fixed.
	homun.Replay(t, res.Replay, func(ht *homun.T) {
		fixedCfg := cfg
		fixedCfg.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{
			{
				Name:        "must_resolve",
				WithinSteps: 3,
				When:        func(_ *livenessSUT, m livenessModel) bool { return m.pending },
				Hold:        func(_ *livenessSUT, _ livenessModel) bool { return true },
			},
		}
		stateful.Property(fixedCfg)(ht)
	}, homun.WithIgnorePropHash())
}

func TestLiveness_InconclusiveShortRunDoesNotFail(t *testing.T) {
	// MaxSteps=3, WithinSteps=3: step 0 has pending=false; earliest trigger is step 1,
	// so max elapsed at step 3 is 3-1 = 2 < 3 -> must NOT fail and must emit inconclusive label!
	cfg := stateful.Config[*livenessSUT, livenessModel]{
		MaxSteps: 3,
		NewSUT:   func() *livenessSUT { return &livenessSUT{} },
		NewModel: func() livenessModel { return livenessModel{} },
		Actions:  makeLivenessActions(true)[:2],
		Liveness: []stateful.LivenessSpec[*livenessSUT, livenessModel]{
			{
				Name:        "short_window",
				WithinSteps: 3,
				When:        func(_ *livenessSUT, m livenessModel) bool { return m.pending },
				Hold:        func(s *livenessSUT, _ livenessModel) bool { return !s.pending },
			},
		},
	}

	res := homun.Run("liveness_inconclusive", stateful.Property(cfg), homun.WithChecks(60), homun.WithSeed(7))
	if !res.Passed {
		t.Fatalf("expected short run with elapsed < WithinSteps to be inconclusive (pass), got:\n%s", res.FailureReport)
	}
	if res.LabelCounts["liveness:inconclusive:short_window"] == 0 {
		t.Fatalf("expected liveness:inconclusive:short_window label > 0, got %v", res.LabelCounts)
	}
}

func TestLiveness_ResetOnCancelAndNoStartOverwrite(t *testing.T) {
	// Scenario A: ResetOnCancel=true clears pending obligation when Cancel sets When=false.
	// Use a deterministic alternating sequence: step 1 Trigger -> step 2 Cancel -> step 3 Noop -> step 4 Noop -> step 5 Noop.
	type stepModel struct {
		step    int
		pending bool
	}
	actions := []stateful.ActionSpec[*stepModel, stepModel]{
		stateful.StaticRule("Advance", 1, gen.Const(struct{}{}),
			func(s *stepModel, _ struct{}) bool {
				s.step++
				if s.step == 1 {
					s.pending = true
				} else if s.step == 2 {
					s.pending = false
				}
				return s.pending
			},
			func(m *stepModel, _ struct{}, p bool) error {
				m.step++
				m.pending = p
				return nil
			},
		),
	}

	// With ResetOnCancel=true, Cancel at step 2 clears the obligation armed at step 1 -> PASSES!
	cancelRes := homun.Run("liveness_reset_on_cancel_true", stateful.Property(stateful.Config[*stepModel, stepModel]{
		MaxSteps: 8,
		NewSUT:   func() *stepModel { return &stepModel{} },
		NewModel: func() stepModel { return stepModel{} },
		Actions:  actions,
		Liveness: []stateful.LivenessSpec[*stepModel, stepModel]{
			{
				Name:          "cancelable",
				WithinSteps:   2,
				ResetOnCancel: true,
				When:          func(_ *stepModel, m stepModel) bool { return m.pending },
				Hold:          func(_ *stepModel, _ stepModel) bool { return false },
			},
		},
	}), homun.WithChecks(40), homun.WithSeed(5))
	if !cancelRes.Passed {
		t.Fatalf("expected ResetOnCancel=true to clear obligation on cancel, got:\n%s", cancelRes.FailureReport)
	}

	// With ResetOnCancel=false, When turning false at step 2 does NOT clear obligation -> FAILS at step 3!
	noCancelRes := homun.Run("liveness_reset_on_cancel_false", stateful.Property(stateful.Config[*stepModel, stepModel]{
		MaxSteps: 8,
		NewSUT:   func() *stepModel { return &stepModel{} },
		NewModel: func() stepModel { return stepModel{} },
		Actions:  actions,
		Liveness: []stateful.LivenessSpec[*stepModel, stepModel]{
			{
				Name:          "non_cancelable",
				WithinSteps:   2,
				ResetOnCancel: false,
				When:          func(_ *stepModel, m stepModel) bool { return m.pending },
				Hold:          func(_ *stepModel, _ stepModel) bool { return false },
			},
		},
	}), homun.WithChecks(40), homun.WithSeed(5))
	if noCancelRes.Passed || noCancelRes.FailureSig != "id=stateful:liveness:non_cancelable" {
		t.Fatalf("expected ResetOnCancel=false to fail with id=stateful:liveness:non_cancelable, got passed=%v sig=%q",
			noCancelRes.Passed, noCancelRes.FailureSig)
	}

	// Verify startExecCount is NOT overwritten when When remains true on every step.
	alwaysTrueRes := homun.Run("liveness_no_overwrite", stateful.Property(stateful.Config[*livenessSUT, livenessModel]{
		MaxSteps: 10,
		NewSUT:   func() *livenessSUT { return &livenessSUT{pending: true} },
		NewModel: func() livenessModel { return livenessModel{pending: true} },
		Actions:  makeLivenessActions(true)[:2],
		Liveness: []stateful.LivenessSpec[*livenessSUT, livenessModel]{
			{
				Name:        "armed_at_zero",
				WithinSteps: 3,
				When:        func(_ *livenessSUT, m livenessModel) bool { return m.pending },
				Hold:        func(_ *livenessSUT, _ livenessModel) bool { return false },
			},
		},
	}), homun.WithChecks(40), homun.WithSeed(3))
	if alwaysTrueRes.Passed || alwaysTrueRes.FailureSig != "id=stateful:liveness:armed_at_zero" {
		t.Fatalf("expected armed_at_zero to fail, got passed=%v sig=%q", alwaysTrueRes.Passed, alwaysTrueRes.FailureSig)
	}
	if len(alwaysTrueRes.Logs) != 3 || !strings.Contains(alwaysTrueRes.FailureReport, "armed at step 0") {
		t.Fatalf("expected step-0 armed failure at step 3 (3 executed steps), got len=%d report:\n%s",
			len(alwaysTrueRes.Logs), alwaysTrueRes.FailureReport)
	}
}

func TestLiveness_SkippedStepsDoNotCount(t *testing.T) {
	// Only 1 executable action ("Once", Pre: m.execs < 1) and 1 always-skipped action ("Skipped", Pre: false).
	// Even if MaxSteps=20 draws many skipped steps, execCount never exceeds 1, so WithinSteps=2
	// armed at step 0 MUST NOT fail (elapsed max is 1 < 2)!
	type skipModel struct {
		execs int
	}
	actions := []stateful.ActionSpec[*skipModel, skipModel]{
		stateful.StaticRule("Once", 1, gen.Const(struct{}{}),
			func(s *skipModel, _ struct{}) int {
				s.execs++
				return s.execs
			},
			func(m *skipModel, _ struct{}, _ int) error {
				m.execs++
				return nil
			},
			stateful.RuleOpts[skipModel, struct{}]{
				Pre: func(m skipModel, _ struct{}) bool { return m.execs < 1 },
			},
		),
		stateful.StaticRule("AlwaysSkipped", 5, gen.Const(struct{}{}),
			func(_ *skipModel, _ struct{}) int { return 0 },
			func(_ *skipModel, _ struct{}, _ int) error { return nil },
			stateful.RuleOpts[skipModel, struct{}]{
				Pre: func(_ skipModel, _ struct{}) bool { return false },
			},
		),
	}

	res := homun.Run("liveness_skip_exclusion", stateful.Property(stateful.Config[*skipModel, skipModel]{
		MaxSteps: 20,
		NewSUT:   func() *skipModel { return &skipModel{} },
		NewModel: func() skipModel { return skipModel{} },
		Actions:  actions,
		Liveness: []stateful.LivenessSpec[*skipModel, skipModel]{
			{
				Name:        "need_two_execs",
				WithinSteps: 2,
				When:        nil, // armed at step 0
				Hold:        func(_ *skipModel, _ skipModel) bool { return false },
			},
		},
	}), homun.WithChecks(60), homun.WithSeed(13))
	if !res.Passed {
		t.Fatalf("skipped steps must NOT advance liveness counter, got:\n%s", res.FailureReport)
	}
	if res.LabelCounts["liveness:inconclusive:need_two_execs"] != 60 {
		t.Fatalf("expected all 60 runs inconclusive, got %v", res.LabelCounts)
	}
}

func TestLiveness_WithinStepsZeroWithFinal(t *testing.T) {
	// 1. Final resolves pending state -> PASSES even when mid-run pending stays true for many steps.
	passCfg := stateful.Config[*livenessSUT, livenessModel]{
		MaxSteps: 12,
		NewSUT:   func() *livenessSUT { return &livenessSUT{} },
		NewModel: func() livenessModel { return livenessModel{} },
		Actions:  makeLivenessActions(true)[:2],
		Final: func(_ *homun.T, s *livenessSUT, _ livenessModel) {
			s.pending = false
			s.resolved = true
		},
		Liveness: []stateful.LivenessSpec[*livenessSUT, livenessModel]{
			{
				Name:        "converged_after_final",
				WithinSteps: 0,
				When:        func(_ *livenessSUT, m livenessModel) bool { return m.pending },
				Hold:        func(s *livenessSUT, _ livenessModel) bool { return !s.pending },
			},
		},
	}
	passRes := homun.Run("liveness_final_pass", stateful.Property(passCfg), homun.WithChecks(50), homun.WithSeed(19))
	if !passRes.Passed {
		t.Fatalf("expected Final to satisfy WithinSteps==0 liveness, got:\n%s", passRes.FailureReport)
	}

	// 2. Final does NOT resolve pending state -> FAILS with id=stateful:liveness:converged_after_final
	//    and shrinks down to 1 single Trigger step!
	failCfg := passCfg
	failCfg.Final = func(_ *homun.T, _ *livenessSUT, _ livenessModel) {
		// Deliberately leaves s.pending == true
	}
	failRes := homun.Run("liveness_final_fail", stateful.Property(failCfg), homun.WithChecks(50), homun.WithSeed(19))
	if failRes.Passed {
		t.Fatalf("expected liveness_final_fail to fail")
	}
	if failRes.FailureSig != "id=stateful:liveness:converged_after_final" {
		t.Fatalf("expected id=stateful:liveness:converged_after_final, got %q\n%s", failRes.FailureSig, failRes.FailureReport)
	}
	if len(failRes.Logs) != 1 || !strings.Contains(failRes.FailureReport, "after Config.Final") {
		t.Fatalf("expected 1-step shrunk failure after Config.Final, got len=%d report:\n%s",
			len(failRes.Logs), failRes.FailureReport)
	}
}

func TestLiveness_ModelPanicAttribution(t *testing.T) {
	baseCfg := func() stateful.Config[*livenessSUT, livenessModel] {
		return stateful.Config[*livenessSUT, livenessModel]{
			MaxSteps: 5,
			NewSUT:   func() *livenessSUT { return &livenessSUT{} },
			NewModel: func() livenessModel { return livenessModel{} },
			Actions:  makeLivenessActions(false)[:1],
		}
	}

	whenCfg := baseCfg()
	whenCfg.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{
		{
			Name:        "boom_when",
			WithinSteps: 2,
			When:        func(_ *livenessSUT, _ livenessModel) bool { panic("when exploded") },
			Hold:        func(_ *livenessSUT, _ livenessModel) bool { return true },
		},
	}
	whenRes := homun.Run("liveness_when_panic", stateful.Property(whenCfg), homun.WithChecks(5), homun.WithSeed(1))
	if whenRes.Passed || whenRes.FailureSig != "id=stateful:model_panic:Liveness:boom_when" {
		t.Fatalf("expected id=stateful:model_panic:Liveness:boom_when, got passed=%v sig=%q\n%s",
			whenRes.Passed, whenRes.FailureSig, whenRes.FailureReport)
	}

	holdCfg := baseCfg()
	holdCfg.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{
		{
			Name:        "boom_hold",
			WithinSteps: 2,
			When:        nil,
			Hold:        func(_ *livenessSUT, _ livenessModel) bool { panic("hold exploded") },
		},
	}
	holdRes := homun.Run("liveness_hold_panic", stateful.Property(holdCfg), homun.WithChecks(5), homun.WithSeed(1))
	if holdRes.Passed || holdRes.FailureSig != "id=stateful:model_panic:Liveness:boom_hold" {
		t.Fatalf("expected id=stateful:model_panic:Liveness:boom_hold, got passed=%v sig=%q\n%s",
			holdRes.Passed, holdRes.FailureSig, holdRes.FailureReport)
	}
}

func TestLiveness_ValidationPanics(t *testing.T) {
	validBase := func() stateful.Config[*livenessSUT, livenessModel] {
		return stateful.Config[*livenessSUT, livenessModel]{
			MaxSteps: 10,
			NewSUT:   func() *livenessSUT { return &livenessSUT{} },
			NewModel: func() livenessModel { return livenessModel{} },
			Actions:  makeLivenessActions(false)[:1],
		}
	}
	alwaysTrue := func(_ *livenessSUT, _ livenessModel) bool { return true }

	cases := []struct {
		name      string
		wantPanic string
		cfg       func() stateful.Config[*livenessSUT, livenessModel]
	}{
		{
			name:      "empty_name",
			wantPanic: "Name must not be empty",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "", WithinSteps: 1, Hold: alwaysTrue}}
				return c
			},
		},
		{
			name:      "duplicate_name",
			wantPanic: "duplicate Config.Liveness name",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{
					{Name: "dup", WithinSteps: 1, Hold: alwaysTrue},
					{Name: "dup", WithinSteps: 2, Hold: alwaysTrue},
				}
				return c
			},
		},
		{
			name:      "nil_hold",
			wantPanic: "nil Hold",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "nh", WithinSteps: 1, Hold: nil}}
				return c
			},
		},
		{
			name:      "negative_within_steps",
			wantPanic: "negative WithinSteps",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "neg", WithinSteps: -1, Hold: alwaysTrue}}
				return c
			},
		},
		{
			name:      "within_steps_exceeds_max",
			wantPanic: "exceeds MaxSteps",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "over", WithinSteps: 11, Hold: alwaysTrue}}
				return c
			},
		},
		{
			name:      "within_zero_without_final",
			wantPanic: "requires Config.Final",
			cfg: func() stateful.Config[*livenessSUT, livenessModel] {
				c := validBase()
				c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "nofinal", WithinSteps: 0, Hold: alwaysTrue}}
				return c
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected validateConfig to panic for %s", tc.name)
				}
				if !strings.Contains(fmt.Sprint(r), tc.wantPanic) {
					t.Fatalf("expected panic containing %q for %s, got %q", tc.wantPanic, tc.name, fmt.Sprint(r))
				}
			}()
			_ = stateful.Property(tc.cfg())
		})
	}

	t.Run("parallel_config_rejects_liveness", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("expected ParallelConfig with Liveness to panic")
			}
			if !strings.Contains(fmt.Sprint(r), "Liveness") {
				t.Fatalf("unexpected panic message: %v", r)
			}
		}()
		c := validBase()
		c.Liveness = []stateful.LivenessSpec[*livenessSUT, livenessModel]{{Name: "p", WithinSteps: 1, Hold: alwaysTrue}}
		_ = stateful.ParallelProperty(stateful.ParallelConfig[*livenessSUT, livenessModel]{
			Config:     c,
			CloneModel: func(m livenessModel) livenessModel { return m },
		})
	})
}

func TestStatefulAlwaysSometimesWithWorkersAndParallelPrefix(t *testing.T) {
	// 1. AfterStep calling t.Always fails and shrinks cleanly without model_panic.
	resAfterAlways := homun.Run("afterstep_always_fail", stateful.Property(stateful.Config[*int, int]{
		MaxSteps: 10,
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.StaticRule("Add", 1, gen.IntRange(1, 3),
				func(s *int, d int) int { *s += d; return *s },
				func(m *int, d int, got int) error {
					*m += d
					if got != *m {
						return fmt.Errorf("got %d want %d", got, *m)
					}
					return nil
				},
			),
		},
		AfterStep: func(ht *homun.T, s *int, m int) {
			ht.Always("sum_under_4", *s < 4 && m < 4)
		},
	}), homun.WithChecks(40), homun.WithSeed(11))
	if resAfterAlways.Passed {
		t.Fatalf("expected AfterStep t.Always violation to fail")
	}
	if strings.Contains(resAfterAlways.FailureSig, "model_panic") {
		t.Fatalf("AfterStep t.Always must NOT be classified as model_panic: %q", resAfterAlways.FailureSig)
	}
	if resAfterAlways.FailureSig != "id=always:sum_under_4" {
		t.Fatalf("expected id=always:sum_under_4, got %q\n%s", resAfterAlways.FailureSig, resAfterAlways.FailureReport)
	}
	if resAfterAlways.MinChoices > resAfterAlways.OrigChoices {
		t.Fatalf("expected shrunk choices <= orig (%d > %d)", resAfterAlways.MinChoices, resAfterAlways.OrigChoices)
	}

	// 2. Final calling t.Always fails and shrinks cleanly without model_panic.
	resFinalAlways := homun.Run("final_always_fail", stateful.Property(stateful.Config[*int, int]{
		MaxSteps: 8,
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.StaticRule("Inc", 1, gen.Const(1),
				func(s *int, d int) int { *s += d; return *s },
				func(m *int, d int, _ int) error { *m += d; return nil },
			),
		},
		Final: func(ht *homun.T, s *int, m int) {
			ht.Always("final_lt_3", *s < 3 && m < 3)
		},
	}), homun.WithChecks(40), homun.WithSeed(12))
	if resFinalAlways.Passed {
		t.Fatalf("expected Final t.Always violation to fail")
	}
	if strings.Contains(resFinalAlways.FailureSig, "model_panic") {
		t.Fatalf("Final t.Always must NOT be classified as model_panic: %q", resFinalAlways.FailureSig)
	}
	if resFinalAlways.FailureSig != "id=always:final_lt_3" {
		t.Fatalf("expected id=always:final_lt_3, got %q\n%s", resFinalAlways.FailureSig, resFinalAlways.FailureReport)
	}

	// 3. AfterStep + Final calling t.Sometimes with WithExpectReached under WithWorkers(4).
	stateful.Run(t, stateful.Config[*int, int]{
		MaxSteps: 8,
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.StaticRule("Add", 1, gen.IntRange(1, 3),
				func(s *int, d int) int { *s += d; return *s },
				func(m *int, d int, _ int) error { *m += d; return nil },
			),
		},
		AfterStep: func(ht *homun.T, s *int, _ int) {
			ht.Sometimes("reached_ge_5_step", *s >= 5)
		},
		Final: func(ht *homun.T, s *int, _ int) {
			ht.Sometimes("reached_ge_5_final", *s >= 5)
		},
	}, homun.WithPropID("always_sometimes_seq_workers"), homun.WithChecks(40), homun.WithSeed(13), homun.WithWorkers(4),
		homun.WithExpectReached("reached_ge_5_step", "reached_ge_5_final"),
		homun.WithNoCache())

	// 4. RunParallel Attempt 0 prefix AfterStep calling t.Sometimes + WithExpectReached,
	//    and calling t.Always failing without model_panic.
	stateful.RunParallel(t, stateful.ParallelConfig[*boundedCounterSUT, int]{
		Config: stateful.Config[*boundedCounterSUT, int]{
			NewSUT:   func() *boundedCounterSUT { return &boundedCounterSUT{capacity: 100} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*boundedCounterSUT, int]{
				stateful.StaticRule("Add", 1, gen.IntRange(1, 3),
					func(s *boundedCounterSUT, d int) int { return s.add(d) },
					func(m *int, d int, got int) error {
						*m += d
						if got != *m {
							return fmt.Errorf("got %d want %d", got, *m)
						}
						return nil
					},
				),
			},
			AfterStep: func(ht *homun.T, _ *boundedCounterSUT, m int) {
				ht.Sometimes("parallel_prefix_ge_2", m >= 2)
			},
		},
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}, homun.WithPropID("always_sometimes_par_prefix"), homun.WithChecks(30), homun.WithSeed(14), homun.WithWorkers(4),
		homun.WithExpectReached("parallel_prefix_ge_2"))

	resParAlways := homun.Run("par_prefix_always_fail", stateful.ParallelProperty(stateful.ParallelConfig[*boundedCounterSUT, int]{
		Config: stateful.Config[*boundedCounterSUT, int]{
			NewSUT:   func() *boundedCounterSUT { return &boundedCounterSUT{capacity: 100} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*boundedCounterSUT, int]{
				stateful.StaticRule("Add", 1, gen.IntRange(1, 3),
					func(s *boundedCounterSUT, d int) int { return s.add(d) },
					func(m *int, d int, got int) error {
						*m += d
						if got != *m {
							return fmt.Errorf("got %d want %d", got, *m)
						}
						return nil
					},
				),
			},
			AfterStep: func(ht *homun.T, _ *boundedCounterSUT, m int) {
				ht.Always("prefix_lt_2", m < 2)
			},
		},
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
	}), homun.WithChecks(30), homun.WithSeed(15))
	if resParAlways.Passed || resParAlways.FailureSig != "id=always:prefix_lt_2" {
		t.Fatalf("expected id=always:prefix_lt_2 in parallel prefix AfterStep, got passed=%v sig=%q\n%s",
			resParAlways.Passed, resParAlways.FailureSig, resParAlways.FailureReport)
	}
}

func TestLiveness_RearmingMultiSpecFinalTriggeredFinalCanceledAndDelayedNilWhen(t *testing.T) {
	// 1. Liveness re-arming: arm at step 1 -> resolve at step 2 -> re-arm at step 3 -> fail at step 5 (armed at step 3).
	t.Run("rearming_uses_second_arm_step", func(t *testing.T) {
		type st struct {
			step    int
			pending bool
		}
		cfg := stateful.Config[*st, int]{
			MaxSteps: 5,
			NewSUT:   func() *st { return &st{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*st, int]{
				stateful.NoArgRule("Tick", 1,
					func(s *st) int {
						s.step++
						switch s.step {
						case 1:
							s.pending = true // first arm
						case 2:
							s.pending = false // resolved -> disarmed
						case 3:
							s.pending = true // re-armed!
						}
						return s.step
					},
					func(m *int, step int) error { *m = step; return nil },
				),
			},
			Liveness: []stateful.LivenessSpec[*st, int]{
				{
					Name:        "rearm_prop",
					WithinSteps: 2,
					When:        func(s *st, _ int) bool { return s.pending },
					Hold:        func(s *st, _ int) bool { return !s.pending },
				},
			},
		}
		// 5 steps of Tick: [1,0, 1,0, 1,0, 1,0, 1,0, 0]
		ev := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:liveness:rearm_prop" {
			t.Fatalf("expected rearm_prop failure, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
		}
		msg := strings.Join(ev.FailMsgs, "\n")
		if !strings.Contains(msg, "at step 5") || !strings.Contains(msg, "armed at step 3") {
			t.Fatalf("expected failure at step 5 (armed at step 3), got:\n%s", msg)
		}
	})

	// 2. Multi-spec Liveness: first spec passes, second spec violates -> fails with second spec's FailureID.
	t.Run("multi_spec_second_violates", func(t *testing.T) {
		type st struct{ a, b bool }
		cfg := stateful.Config[*st, int]{
			MaxSteps: 4,
			NewSUT:   func() *st { return &st{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*st, int]{
				stateful.NoArgRule("Step", 1,
					func(s *st) struct{} {
						s.a = true
						s.b = true
						return struct{}{}
					},
					func(m *int, _ struct{}) error { *m++; return nil },
				),
			},
			Liveness: []stateful.LivenessSpec[*st, int]{
				{
					Name:        "first_ok",
					WithinSteps: 2,
					When:        func(s *st, _ int) bool { return s.a },
					Hold:        func(_ *st, _ int) bool { return true },
				},
				{
					Name:        "second_fails",
					WithinSteps: 2,
					When:        func(s *st, _ int) bool { return s.b },
					Hold:        func(_ *st, _ int) bool { return false },
				},
			},
		}
		ev := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{1, 0, 1, 0, 1, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:liveness:second_fails" {
			t.Fatalf("expected second_fails FailureID, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
		}
	})

	// 3. WithinSteps == 0 triggered ONLY inside Config.Final (never armed during steps).
	t.Run("within_zero_triggered_in_final", func(t *testing.T) {
		type st struct{ dirty bool }
		cfg := stateful.Config[*st, int]{
			MaxSteps: 2,
			NewSUT:   func() *st { return &st{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*st, int]{
				stateful.NoArgRule("Noop", 1, func(*st) struct{} { return struct{}{} }, func(*int, struct{}) error { return nil }),
			},
			Final: func(_ *homun.T, s *st, _ int) {
				s.dirty = true // triggers When=true && Hold=false strictly in Final!
			},
			Liveness: []stateful.LivenessSpec[*st, int]{
				{
					Name:        "final_triggered",
					WithinSteps: 0,
					When:        func(s *st, _ int) bool { return s.dirty },
					Hold:        func(s *st, _ int) bool { return !s.dirty },
				},
			},
		}
		ev := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=stateful:liveness:final_triggered" {
			t.Fatalf("expected final_triggered failure on 0-step Final trigger, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
		}
	})

	// 4. WithinSteps == 0 armed during steps, then canceled in Config.Final with ResetOnCancel=true -> passes.
	t.Run("within_zero_canceled_in_final", func(t *testing.T) {
		type st struct {
			active bool
			done   bool
		}
		cfg := stateful.Config[*st, int]{
			MaxSteps: 2,
			NewSUT:   func() *st { return &st{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*st, int]{
				stateful.NoArgRule("Arm", 1,
					func(s *st) struct{} { s.active = true; return struct{}{} },
					func(m *int, _ struct{}) error { *m++; return nil },
				),
			},
			Final: func(_ *homun.T, s *st, _ int) {
				s.active = false // cancels obligation while done remains false
			},
			Liveness: []stateful.LivenessSpec[*st, int]{
				{
					Name:          "final_canceled",
					WithinSteps:   0,
					ResetOnCancel: true,
					When:          func(s *st, _ int) bool { return s.active },
					Hold:          func(s *st, _ int) bool { return s.done },
				},
			},
		}
		ev := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{1, 0, 0})
		if ev.Outcome != tape.OutcomePass {
			t.Fatalf("expected Final-canceled ResetOnCancel obligation to pass, got outcome=%s sig=%s msgs=%v",
				ev.Outcome, ev.Sig, ev.FailMsgs)
		}
	})

	// 5. When == nil delayed arming: Hold is true at step 0 & step 1, becomes false at step 2 ->
	//    arms at step 2 (not step 0) and fails at step 2 + WithinSteps(2) = step 4.
	t.Run("nil_when_delayed_arming", func(t *testing.T) {
		type st struct{ steps int }
		cfg := stateful.Config[*st, int]{
			MaxSteps: 5,
			NewSUT:   func() *st { return &st{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*st, int]{
				stateful.NoArgRule("Step", 1,
					func(s *st) int { s.steps++; return s.steps },
					func(m *int, v int) error { *m = v; return nil },
				),
			},
			Liveness: []stateful.LivenessSpec[*st, int]{
				{
					Name:        "delayed_nil_when",
					WithinSteps: 2,
					When:        nil, // always armed once Hold becomes false
					Hold:        func(s *st, _ int) bool { return s.steps < 2 },
				},
			},
		}
		// 3 steps: armed at step 2, elapsed=1 < 2 -> inconclusive pass!
		evShort := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{1, 0, 1, 0, 1, 0, 0})
		if evShort.Outcome != tape.OutcomePass {
			t.Fatalf("expected 3 steps (armed at 2, elapsed 1 < 2) to pass inconclusively, got %s (sig=%s msgs=%v)",
				evShort.Outcome, evShort.Sig, evShort.FailMsgs)
		}
		// 4 steps: armed at step 2, elapsed=2 >= 2 -> fail at step 4 (armed at step 2)!
		evFail := testhook.EvalShrinkTape(stateful.Property(cfg), []uint64{1, 0, 1, 0, 1, 0, 1, 0, 0})
		if evFail.Outcome != tape.OutcomeFail || evFail.Sig.String() != "id=stateful:liveness:delayed_nil_when" {
			t.Fatalf("expected delayed_nil_when failure at step 4, got outcome=%s sig=%s", evFail.Outcome, evFail.Sig)
		}
		msg := strings.Join(evFail.FailMsgs, "\n")
		if !strings.Contains(msg, "at step 4") || !strings.Contains(msg, "armed at step 2") {
			t.Fatalf("expected failure at step 4 (armed at step 2), got:\n%s", msg)
		}
	})
}
