package homun_test

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestSwarmTesting_FindsDeepBugBlockedByDestructiveActionsAndReplays(t *testing.T) {
	// Classic Swarm Testing scenario:
	// 1 progress action ("Inc") vs 5 destructive reset actions + 4 noise actions.
	// Uniform draws hit Reset before reaching depth 8; Swarm Testing omits subsets of
	// destructive actions per attempt and rapidly discovers the deep bug.
	type machine struct {
		depth int
	}
	actions := []stateful.ActionSpec[*machine, struct{}]{
		stateful.StaticRule("Inc", 1, gen.Const(struct{}{}),
			func(m *machine, _ struct{}) int {
				m.depth++
				return m.depth
			},
			func(_ *struct{}, _ struct{}, depth int) error {
				if depth >= 8 {
					return errSwarmDeepBug
				}
				return nil
			},
		),
	}
	for i := range 5 {
		name := "Reset" + string(rune('A'+i))
		actions = append(actions, stateful.StaticRule(name, 1, gen.Const(struct{}{}),
			func(m *machine, _ struct{}) int {
				m.depth = 0
				return 0
			},
			func(_ *struct{}, _ struct{}, _ int) error { return nil },
		))
	}
	for i := range 4 {
		name := "Noop" + string(rune('A'+i))
		actions = append(actions, stateful.StaticRule(name, 1, gen.Const(struct{}{}),
			func(m *machine, _ struct{}) int { return m.depth },
			func(_ *struct{}, _ struct{}, _ int) error { return nil },
		))
	}

	prop := stateful.Property(stateful.Config[*machine, struct{}]{
		MaxSteps: 40,
		NewSUT:   func() *machine { return &machine{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions:  actions,
	})

	// With Swarm enabled, the deep bug is reliably found, shrunk, and strictly replayable
	// (whereas uniform draws have probability ~ (1/6)^8 per streak and pass all checks).
	nonSwarmRes := homun.Run("swarm_deep_uniform", prop,
		homun.WithSeed(42),
		homun.WithChecks(150),
	)
	if !nonSwarmRes.Passed {
		t.Fatalf("sanity check: expected uniform random draws not to trivially hit depth>=8 at seed 42")
	}

	res := homun.Run("swarm_deep", prop,
		homun.WithSeed(42),
		homun.WithChecks(150),
		homun.WithMaxShrinks(400),
		homun.WithSwarm(),
	)
	if res.Passed {
		t.Fatalf("expected WithSwarm() to catch deep depth>=8 bug, but all %d checks passed", res.Checks)
	}
	if res.Replay == "" {
		t.Fatalf("expected non-empty Replay token")
	}
	// Strict replay must work WITHOUT WithSwarm() on the fixed property (proving zero Choice-Tape schema drift).
	fixedActions := make([]stateful.ActionSpec[*machine, struct{}], len(actions))
	copy(fixedActions, actions)
	fixedActions[0] = stateful.StaticRule("Inc", 1, gen.Const(struct{}{}),
		func(m *machine, _ struct{}) int {
			m.depth++
			return m.depth
		},
		func(_ *struct{}, _ struct{}, _ int) error { return nil },
	)
	fixedProp := stateful.Property(stateful.Config[*machine, struct{}]{
		MaxSteps: 40,
		NewSUT:   func() *machine { return &machine{} },
		NewModel: func() struct{} { return struct{}{} },
		Actions:  fixedActions,
	})
	homun.Replay(t, res.Replay, fixedProp, homun.WithIgnorePropHash())
}

type swarmBugErr struct{}

func (swarmBugErr) Error() string { return "deep swarm bug reached (depth >= 8)" }

var errSwarmDeepBug error = swarmBugErr{}

func TestSwarmTesting_PreservesFullFeatureBaselineAndDeterminism(t *testing.T) {
	// Verify ~25% full-feature baseline allows all 4 weighted branches to occur in a single run.
	weights := []gen.WeightedGen[int]{
		gen.Weight(1, gen.Const(0)),
		gen.Weight(1, gen.Const(1)),
		gen.Weight(1, gen.Const(2)),
		gen.Weight(1, gen.Const(3)),
	}
	branchGen := gen.SliceOf(gen.Weighted(weights...), 24, 24)

	sawAllFour := false
	res := homun.Run("swarm_baseline", func(ht *homun.T) {
		xs := ht.Draw("xs", branchGen)
		var seen [4]bool
		for _, v := range xs {
			seen[v] = true
		}
		if seen[0] && seen[1] && seen[2] && seen[3] {
			sawAllFour = true
		}
		ht.Label("run")
	}, homun.WithSeed(777), homun.WithChecks(40), homun.WithSwarm())
	if !res.Passed {
		t.Fatalf("unexpected failure: %s", res.FailureReport)
	}
	if !sawAllFour {
		t.Fatalf("expected baseline iterations to still observe all 4 branches together")
	}

	// Determinism across WithWorkers(2) vs WithWorkers(4).
	prop := func(ht *homun.T) {
		xs := ht.Draw("xs", branchGen)
		zeros := 0
		for _, v := range xs {
			if v == 0 {
				zeros++
			}
		}
		if zeros >= 18 {
			ht.Fatalf("too many zeros: %d", zeros)
		}
	}
	r2 := homun.Run("swarm_workers", prop, homun.WithSeed(12345), homun.WithChecks(100), homun.WithSwarm(), homun.WithWorkers(2))
	r4 := homun.Run("swarm_workers", prop, homun.WithSeed(12345), homun.WithChecks(100), homun.WithSwarm(), homun.WithWorkers(4))
	if r2.Passed != r4.Passed || r2.Checks != r4.Checks || r2.Replay != r4.Replay {
		t.Fatalf("WithSwarm + WithWorkers not worker-count invariant: w2=(passed=%v checks=%d tok=%s) w4=(passed=%v checks=%d tok=%s)",
			r2.Passed, r2.Checks, r2.Replay, r4.Passed, r4.Checks, r4.Replay)
	}
}

func TestSwarmTesting_EnvOverride(t *testing.T) {
	weights := []gen.WeightedGen[int]{
		gen.Weight(1, gen.Const(0)),
		gen.Weight(1, gen.Const(1)),
		gen.Weight(1, gen.Const(2)),
		gen.Weight(1, gen.Const(3)),
		gen.Weight(1, gen.Const(4)),
		gen.Weight(1, gen.Const(5)),
	}
	g := gen.SliceOf(gen.Weighted(weights...), 12, 12)

	t.Run("enable_via_env", func(t *testing.T) {
		t.Setenv("HOMUN_SWARM", "1")
		sawFocused := false
		homun.Check(t, func(ht *homun.T) {
			xs := ht.Draw("xs", g)
			present := make(map[int]bool)
			for _, v := range xs {
				present[v] = true
			}
			if len(present) <= 3 {
				sawFocused = true
			}
		}, homun.WithSeed(99), homun.WithChecks(30), homun.WithWorkers(1), homun.WithNoCache())
		if !sawFocused {
			t.Fatalf("expected HOMUN_SWARM=1 to produce sparse-subset iterations")
		}
	})

	t.Run("disable_via_env_overrides_option", func(t *testing.T) {
		t.Setenv("HOMUN_SWARM", "0")
		sawSparse := false
		homun.Check(t, func(ht *homun.T) {
			xs := ht.Draw("xs", g)
			present := make(map[int]bool)
			for _, v := range xs {
				present[v] = true
			}
			if len(present) <= 2 {
				sawSparse = true
			}
		}, homun.WithSeed(99), homun.WithChecks(20), homun.WithSwarm(), homun.WithWorkers(1), homun.WithNoCache())
		if sawSparse {
			t.Fatalf("expected HOMUN_SWARM=0 to disable Swarm even when WithSwarm() is passed")
		}
	})
}
