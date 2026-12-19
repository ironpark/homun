package stateful_test

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func TestLivenessSpec_PBT_WithinStepsAndResetOnCancel(t *testing.T) {
	type sut struct {
		pending bool
		age     int
	}
	type model struct {
		pending bool
		age     int
	}

	homun.Check(t, func(ht *homun.T) {
		maxWait := ht.Draw("maxWait", gen.IntRange(2, 5))
		shouldViolate := ht.Draw("shouldViolate", gen.Bool())
		seed := ht.Draw("seed", gen.UintRange[uint64](1, 100000))

		res := homun.Run("liveness_pbt", stateful.Property(stateful.Config[*sut, model]{
			NewSUT:   func() *sut { return &sut{} },
			NewModel: func() model { return model{} },
			MaxSteps: 16,
			Actions: []stateful.ActionSpec[*sut, model]{
				stateful.StaticRule("Arm", 2, gen.Const(struct{}{}),
					func(s *sut, _ struct{}) struct{} {
						s.pending = true
						s.age = 0
						return struct{}{}
					},
					func(m *model, _ struct{}, _ struct{}) error {
						m.pending = true
						m.age = 0
						return nil
					},
					stateful.RuleOpts[model, struct{}]{
						Pre: func(m model, _ struct{}) bool { return !m.pending },
					},
				),
				stateful.StaticRule("Tick", 3, gen.Const(struct{}{}),
					func(s *sut, _ struct{}) struct{} {
						if s.pending {
							s.age++
							if !shouldViolate && s.age >= maxWait {
								s.pending = false
								s.age = 0
							}
						}
						return struct{}{}
					},
					func(m *model, _ struct{}, _ struct{}) error {
						if m.pending {
							m.age++
							if !shouldViolate && m.age >= maxWait {
								m.pending = false
								m.age = 0
							}
						}
						return nil
					},
				),
				stateful.StaticRule("Cancel", 1, gen.Const(struct{}{}),
					func(s *sut, _ struct{}) struct{} {
						s.pending = false
						s.age = 0
						return struct{}{}
					},
					func(m *model, _ struct{}, _ struct{}) error {
						m.pending = false
						m.age = 0
						return nil
					},
					stateful.RuleOpts[model, struct{}]{
						Pre: func(m model, _ struct{}) bool { return m.pending },
					},
				),
			},
			Liveness: []stateful.LivenessSpec[*sut, model]{
				{
					Name:          "eventually_cleared",
					When:          func(s *sut, _ model) bool { return s.pending },
					Hold:          func(s *sut, _ model) bool { return !s.pending },
					WithinSteps:   maxWait,
					ResetOnCancel: true,
				},
			},
		}), homun.WithChecks(20), homun.WithSeed(seed))

		if !shouldViolate {
			ht.Always("compliant_liveness_passes", res.Passed)
		} else {
			ht.Sometimes("violating_liveness_detected", !res.Passed)
			if !res.Passed {
				ht.Always("exact_liveness_failure_sig", res.FailureSig == "id=stateful:liveness:eventually_cleared")
			}
		}
	}, homun.WithChecks(30), homun.WithWorkers(4), homun.WithExpectReached("violating_liveness_detected"))
}

func TestAlwaysSometimes_PBT_ZeroTapeSchemaInvariance(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		seed := ht.Draw("seed", gen.UintRange[uint64](1, 1<<32))
		var valsA, valsB []int

		resA := homun.Run("schema_base", func(inner *homun.T) {
			a := inner.Draw("a", gen.IntRange(0, 100))
			b := inner.Draw("b", gen.IntRange(0, 100))
			valsA = append(valsA, a, b)
			if a+b > 150 {
				inner.FailureID("sum_gt_150")
				inner.Fatalf("sum=%d", a+b)
			}
		}, homun.WithChecks(40), homun.WithSeed(seed))

		resB := homun.Run("schema_with_assertions", func(inner *homun.T) {
			a := inner.Draw("a", gen.IntRange(0, 100))
			inner.Always("a_non_neg", a >= 0)
			inner.Sometimes("a_gt_50", a > 50)
			b := inner.Draw("b", gen.IntRange(0, 100))
			inner.AlwaysOrUnreachable("b_non_neg", b >= 0)
			valsB = append(valsB, a, b)
			if a+b > 150 {
				inner.FailureID("sum_gt_150")
				inner.Fatalf("sum=%d", a+b)
			}
		}, homun.WithChecks(40), homun.WithSeed(seed))

		ht.Always("pass_parity", resA.Passed == resB.Passed)
		ht.Always("draws_identical", len(valsA) == len(valsB))
		for i := range min(len(valsA), len(valsB)) {
			ht.Always("draw_elem_identical", valsA[i] == valsB[i])
		}
		if !resA.Passed && !resB.Passed {
			ht.Always("min_choices_identical", resA.MinChoices == resB.MinChoices)
		}
	}, homun.WithChecks(40), homun.WithWorkers(4))
}
