package homun

import (
	"slices"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

func TestTargetEngineOversizedTapeAtomicity(t *testing.T) {
	// Regression (Astra #2): an oversized (>16384 choices) passing run must update global
	// bestScores for reporting, but NEVER desync frontier score from frontier tape or erase
	// a previously stored valid tape.
	te := newTargetEngine(42, 100, tape.DefaultMaxDraws)

	smallChoices := []tape.Choice{{Value: 1, Max: 100}}
	smallRaw := []uint64{1}
	smallOut := runOutcome{
		outcome:   tape.OutcomePass,
		choices:   smallChoices,
		canonical: smallRaw,
		payload:   runPayload{targets: map[string]float64{"": 1.0}},
	}
	te.observeRandom(smallOut)

	// Give the frontier a gradient so it's eligible.
	smallOut2 := runOutcome{
		outcome:   tape.OutcomePass,
		choices:   []tape.Choice{{Value: 2, Max: 100}},
		canonical: []uint64{2},
		payload:   runPayload{targets: map[string]float64{"": 2.0}},
	}
	te.observeRandom(smallOut2)

	oversizedChoices := make([]tape.Choice, targetMaxFrontierLen+1)
	oversizedRaw := make([]uint64, targetMaxFrontierLen+1)
	oversizedOut := runOutcome{
		outcome:   tape.OutcomePass,
		choices:   oversizedChoices,
		canonical: oversizedRaw,
		payload:   runPayload{targets: map[string]float64{"": 999.0}},
	}

	// Random observation with oversized tape must preserve frontier score=2 & tape=[2].
	te.observeRandom(oversizedOut)
	f := te.frontiers[""]
	if f == nil || !f.hasBestTape || !f.hasCurTape {
		t.Fatalf("oversized observeRandom erased valid frontier tape: %+v", f)
	}
	if f.bestScore != 2.0 || f.curScore != 2.0 || !slices.Equal(f.bestTape.Raw, []uint64{2}) {
		t.Fatalf("oversized observeRandom desynced frontier: best=%g cur=%g raw=%v", f.bestScore, f.curScore, f.bestTape.Raw)
	}
	if te.bestScores[""] != 999.0 {
		t.Fatalf("global bestScores[\"\"] = %g, want 999", te.bestScores[""])
	}

	// Mutation observation with oversized tape must ALSO keep frontier score=2 & tape=[2] intact.
	oversizedOut.payload.targets[""] = 1000.0
	te.observeMutationPass("", tape.ChoiceMove{Valid: true, Idx: 0, Dir: 1, Step: 1}, oversizedOut, 50)
	if f.bestScore != 2.0 || f.curScore != 2.0 || !slices.Equal(f.curTape.Raw, []uint64{2}) {
		t.Fatalf("oversized observeMutationPass desynced frontier: best=%g cur=%g raw=%v", f.bestScore, f.curScore, f.curTape.Raw)
	}
	if f.ls.active {
		t.Fatal("oversized non-storable candidate must not activate line search")
	}
	if te.bestScores[""] != 1000.0 {
		t.Fatalf("global bestScores[\"\"] = %g, want 1000", te.bestScores[""])
	}
	if te.skippedOversized != 2 {
		t.Fatalf("skippedOversized = %d, want 2", te.skippedOversized)
	}
}

func TestTargetEngineFlatScoreGuard(t *testing.T) {
	// Regression (Fable M1): when all observed scores for a label are identical (bestScore == minScore),
	// shouldMutate must stay false so flat targets never degrade diversity below pure ModeCheck.
	te := newTargetEngine(7, 100, tape.DefaultMaxDraws)
	for i := range 20 {
		te.observeRandom(runOutcome{
			outcome:   tape.OutcomePass,
			choices:   []tape.Choice{{Value: uint64(i), Max: 100}},
			canonical: []uint64{uint64(i)},
			payload:   runPayload{targets: map[string]float64{"": 0.0}},
		})
	}
	for p := 20; p < 100; p++ {
		if te.shouldMutate(p, 100-p, false, 0) {
			t.Fatalf("shouldMutate returned true at pass %d for flat score (best==min==0)", p)
		}
	}
	// Once a different score arrives, gradient exists and mutation becomes eligible.
	te.observeRandom(runOutcome{
		outcome:   tape.OutcomePass,
		choices:   []tape.Choice{{Value: 50, Max: 100}},
		canonical: []uint64{50},
		payload:   runPayload{targets: map[string]float64{"": 1.0}},
	})
	sawMutate := false
	for p := 20; p < 60; p++ {
		if te.shouldMutate(p, 100-p, false, 0) {
			sawMutate = true
			break
		}
	}
	if !sawMutate {
		t.Fatal("expected shouldMutate to activate once bestScore > minScore")
	}
}
