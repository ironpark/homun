package stateful_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// Self-Hosting Meta-Property Tests for Unified Stateful Choice-Tape Shrinking
//
// Synthetic bug oracle simulates:
//   - Order dependency (Acquire(k) -> Use(k, p >= threshold))
//   - Precondition dependency (Use/Release require active[k])
//   - Canceling pairs (Acquire(k) + Release(k))
//   - Boundary payload threshold (Payload >= threshold)
//
// Verifies:
//   1. Convergence lower bound (prevents vacuous pass under small budgets)
//   2. Strict failure preservation + schema match + expected FailureSig
//   3. Tape-level 1-minimality, 2-adjacent minimality (SameFailure-scoped), and v-1 value minimality
//   4. Semantic exact-2-step & exact-value minimality lower bounds
// ============================================================================

type synthKind uint8

const (
	opAcquire synthKind = iota
	opUse
	opRelease
	opNoise
)

type synthOracle struct {
	coreKey   int
	threshold int
}

type synthModel struct {
	active   map[int]bool
	acquired bool
}

type synthAct struct {
	kind    synthKind
	key     int
	payload int
	oracle  synthOracle
}

func (a synthAct) String() string {
	names := [...]string{"Acquire", "Use", "Release", "Noise"}
	return fmt.Sprintf("%s(k=%d, p=%d)", names[a.kind], a.key, a.payload)
}

func (a synthAct) Pre(m synthModel) bool {
	switch a.kind {
	case opUse, opRelease:
		return m.active[a.key]
	default:
		return true
	}
}

func (a synthAct) Invoke(struct{}) stateful.Observation[synthModel] {
	return stateful.Observe("ok", func(m *synthModel) error {
		switch a.kind {
		case opAcquire:
			m.active[a.key] = true
			if a.key == a.oracle.coreKey {
				m.acquired = true
			}
		case opRelease:
			delete(m.active, a.key)
			if a.key == a.oracle.coreKey {
				m.acquired = false
			}
		case opUse:
			if m.acquired && a.key == a.oracle.coreKey && a.payload >= a.oracle.threshold {
				return errors.New("synthetic stateful bug triggered")
			}
		}
		return nil
	})
}

func buildSynthConfig(oracle synthOracle, stateAware bool) stateful.Config[struct{}, synthModel] {
	keyGen := func(m synthModel) homun.Gen[int] {
		if !stateAware || len(m.active) == 0 {
			return gen.IntRange(0, 3)
		}
		activeKeys := slices.Collect(maps.Keys(m.active))
		slices.Sort(activeKeys)
		return gen.Weighted(
			gen.Weight(7, gen.OneOf(activeKeys...)),
			gen.Weight(3, gen.IntRange(0, 3)),
		)
	}
	payloadGen := gen.IntRange(0, 200)

	makeSpec := func(name string, weight int, kind synthKind) stateful.ActionSpec[struct{}, synthModel] {
		return stateful.Spec(name, weight, func(m synthModel) homun.Gen[synthAct] {
			kg := keyGen(m)
			return homun.Custom(func(s *homun.Source) synthAct {
				return synthAct{
					kind:    kind,
					key:     s.Draw(kg),
					payload: s.Draw(payloadGen),
					oracle:  oracle,
				}
			})
		})
	}

	return stateful.Config[struct{}, synthModel]{
		MaxSteps: 40,
		NewSUT:   func() struct{} { return struct{}{} },
		NewModel: func() synthModel { return synthModel{active: make(map[int]bool)} },
		Actions: []stateful.ActionSpec[struct{}, synthModel]{
			makeSpec("Acquire", 4, opAcquire),
			makeSpec("Use", 4, opUse),
			makeSpec("Release", 2, opRelease),
			makeSpec("Noise", 2, opNoise),
		},
	}
}

func TestMetaStatefulShrinkTapeMinimalityAndSemanticMetrics(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stateAware     bool
		minExact2Ratio float64
	}{
		{"fixed_domain", false, 0.95},
		{"state_aware", true, 0.80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				totalCases    int
				converged     int
				exactTwoSteps int
				exactValues   int
			)

			// Use deterministic homun.Run for the outer meta loop too so HOMUN_* env vars
			// cannot accidentally turn this into a vacuous 0-converged pass.
			outerRes := homun.Run("meta_outer_"+tc.name, func(ht *homun.T) {
				coreKey := ht.Draw("core_key", gen.IntRange(0, 3))
				threshold := ht.Draw("threshold", gen.IntRange(0, 150))
				seed := ht.Draw("seed", gen.Uint64())

				oracle := synthOracle{coreKey: coreKey, threshold: threshold}
				prop := stateful.Property(buildSynthConfig(oracle, tc.stateAware))

				const budget = 1500
				res := homun.Run("meta_inner", prop,
					homun.WithChecks(300),
					homun.WithSeed(seed),
					homun.WithMaxShrinks(budget),
				)
				if res.Passed {
					ht.Assume(false)
				}
				totalCases++

				// Invariant 1: Budget bound & monotonicity.
				if res.ShrinkRuns > budget {
					ht.Fatalf("shrink budget exceeded: runs=%d > %d", res.ShrinkRuns, budget)
				}
				if res.MinChoices > res.OrigChoices {
					ht.Fatalf("monotonicity violated: min=%d > orig=%d", res.MinChoices, res.OrigChoices)
				}

				// Invariant 2: Strict replay preservation + exact expected FailureSig + non-empty spans.
				strictEv, err := testhook.EvalStrictReplay("meta_inner", prop, res.Replay)
				if err != nil {
					ht.Fatalf("EvalStrictReplay decode error: %v", err)
				}
				if strictEv.Outcome != tape.OutcomeFail || strictEv.SchemaStatus != tape.OutcomePass {
					ht.Fatalf("strict replay preservation violated: outcome=%s schema=%s", strictEv.Outcome, strictEv.SchemaStatus)
				}
				if strictEv.Sig.ID != "stateful:spec:Use" {
					ht.Fatalf("unexpected failure signature: got %q, want stateful:spec:Use", strictEv.Sig.ID)
				}
				if len(strictEv.ElementSpans) < 2 {
					ht.Fatalf("expected >= 2 top-level step spans, got %d", len(strictEv.ElementSpans))
				}

				if res.ShrinkStatus == "converged" {
					converged++
					if len(res.Logs) == 2 {
						exactTwoSteps++
						want0 := fmt.Sprintf("1. Acquire(k=%d, p=0) -> ok", coreKey)
						want1 := fmt.Sprintf("2. Use(k=%d, p=%d) -> ok", coreKey, threshold)
						if strings.TrimSpace(res.Logs[0]) == want0 && strings.TrimSpace(res.Logs[1]) == want1 {
							exactValues++
						}
					}

					vals := strictEv.Canonical
					stepSpans := strictEv.ElementSpans

					sameFail := func(cand []uint64) bool {
						ev := testhook.EvalShrinkTape(prop, cand)
						return ev.Outcome == tape.OutcomeFail && strictEv.Sig.Matches(ev.Sig)
					}

					// Invariant 3: Tape-level 1-minimality (SameFailure-scoped).
					for i, sp := range stepSpans {
						withoutOne := slices.Concat(vals[:sp[0]], vals[sp[1]:])
						if sameFail(withoutOne) {
							ht.Fatalf("tape 1-minimality violated: deleting step span %d [%d:%d] still fails with same sig\nsteps: %v",
								i, sp[0], sp[1], res.Logs)
						}
					}

					// Invariant 4: Tape-level 2-adjacent minimality (preserving any choices between spans).
					for i := 0; i+2 <= len(stepSpans); i++ {
						s1, s2 := stepSpans[i], stepSpans[i+1]
						withoutPair := slices.Concat(vals[:s1[0]], vals[s1[1]:s2[0]], vals[s2[1]:])
						if sameFail(withoutPair) {
							ht.Fatalf("tape pairwise minimality violated: deleting steps [%d:%d] still fails\nsteps: %v",
								i, i+2, res.Logs)
						}
					}

					// Invariant 5: Choice-level v-1 minimality (decrementing any non-zero choice by 1 must not reproduce).
					for i, v := range vals {
						if v == 0 {
							continue
						}
						dec := slices.Clone(vals)
						dec[i] = v - 1
						if sameFail(dec) {
							ht.Fatalf("choice v-1 minimality violated at idx %d (val=%d -> %d)\nsteps: %v",
								i, v, v-1, res.Logs)
						}
					}
				}
			}, homun.WithChecks(20), homun.WithSeed(123))

			if !outerRes.Passed {
				t.Fatalf("meta-property failed:\n%s", outerRes.FailureReport)
			}
			if converged < 18 {
				t.Fatalf("[%s] too few converged cases: %d/%d (want >= 18)", tc.name, converged, totalCases)
			}
			ratio := float64(exactTwoSteps) / float64(converged)
			if ratio < tc.minExact2Ratio {
				t.Fatalf("[%s] semantic exact-2-step ratio %.2f < %.2f (%d/%d)",
					tc.name, ratio, tc.minExact2Ratio, exactTwoSteps, converged)
			}
			t.Logf("[%s] cases=%d converged=%d exact-2-step=%d (%.1f%%) exact-values=%d (%.1f%%)",
				tc.name, totalCases, converged, exactTwoSteps, 100*ratio,
				exactValues, 100*float64(exactValues)/float64(converged))
		})
	}
}

// TestStatefulMetaBudgetExhausted separately verifies tight budget termination and failure preservation.
func TestStatefulMetaBudgetExhausted(t *testing.T) {
	prop := stateful.Property(buildSynthConfig(synthOracle{coreKey: 1, threshold: 20}, false))
	res := homun.Run("meta_budget", prop,
		homun.WithChecks(300),
		homun.WithSeed(7),
		homun.WithMaxShrinks(1),
	)
	if res.Passed {
		t.Fatalf("expected synthetic bug to trigger")
	}
	if res.ShrinkStatus != "budget_exhausted" {
		t.Fatalf("expected budget_exhausted with MaxShrinks=1, got %s", res.ShrinkStatus)
	}
	if res.ShrinkRuns > 1 {
		t.Fatalf("ShrinkRuns=%d exceeded budget 1", res.ShrinkRuns)
	}
	ev, err := testhook.EvalStrictReplay("meta_budget", prop, res.Replay)
	if err != nil || ev.Outcome != tape.OutcomeFail || ev.SchemaStatus != tape.OutcomePass {
		t.Fatalf("preserved tape failed strict replay: err=%v outcome=%s schema=%s", err, ev.Outcome, ev.SchemaStatus)
	}
}
