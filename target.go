package homun

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/ironpark/homun/internal/tape"
)

const (
	targetRandomProb       = 0.10
	targetCoverRandomProb  = 0.25
	targetBoostRandomProb  = 0.50
	targetStagnationLimit  = 36
	targetExhaustedLimit   = 2
	targetMaxTrackedLabels = 32
	targetMaxFrontierLen   = 16_384
	targetMaxConsecDiscard = 8
)

type lineSearchState struct {
	active  bool
	idx     int
	dir     int
	step    uint64
	halving bool
}

type targetFrontier struct {
	label               string
	minScore            float64
	bestScore           float64
	bestTape            tape.TargetTape
	hasBestTape         bool
	curScore            float64
	curTape             tape.TargetTape
	hasCurTape          bool
	stagnation          int
	restartsWithoutBest int
	ls                  lineSearchState
}

func (f *targetFrontier) eligible() bool {
	return f.hasCurTape && f.bestScore > f.minScore
}

type targetEngine struct {
	rng            *rand.Rand
	maxDraws       int
	warmupChecks   int
	maxMutDiscards int

	bestScores map[string]float64
	frontiers  map[string]*targetFrontier
	order      []string

	activeIdx        int
	epochSteps       int
	firstPassDone    bool
	targetedRuns     int
	mutDiscards      int
	consecDiscards   int
	skippedOversized int
	forceRandom      bool
}

func newTargetEngine(seed uint64, checks, maxDraws int) *targetEngine {
	warmup := min(checks, max(8, checks/10))
	return &targetEngine{
		// Independent PRNG derived from cfg.seed so primary ModeCheck RNG is untouched.
		rng:            rand.New(rand.NewPCG(seed^0xd1b54a32d192ed03, seed^0x94d049bb133111eb)),
		maxDraws:       maxDraws,
		warmupChecks:   warmup,
		maxMutDiscards: max(checks*4, 400),
		bestScores:     make(map[string]float64),
		frontiers:      make(map[string]*targetFrontier),
	}
}

func (te *targetEngine) shouldMutate(passed, remaining int, hasCover bool, unbiasedPostWarmup int) bool {
	if passed < te.warmupChecks || len(te.order) == 0 {
		return false
	}
	if te.mutDiscards >= te.maxMutDiscards {
		return false
	}
	if te.forceRandom {
		te.forceRandom = false
		return false
	}
	// When Cover is present, never start the very first mutation on the final check (leaving
	// zero room for a post-warmup unbiased Cover check), and once the first mutation finishes,
	// force an immediate unbiased post-warmup check so Cover always gets a valid sample.
	if hasCover {
		if te.targetedRuns == 0 && remaining < 2 {
			return false
		}
		if te.targetedRuns >= 1 && unbiasedPostWarmup == 0 {
			return false
		}
	}

	hasEligible := false
	allExhausted := true
	for _, lbl := range te.order {
		f := te.frontiers[lbl]
		if !f.eligible() {
			continue
		}
		hasEligible = true
		if f.restartsWithoutBest < targetExhaustedLimit {
			allExhausted = false
		}
	}
	if !hasEligible {
		return false
	}

	pRand := targetRandomProb
	if hasCover && pRand < targetCoverRandomProb {
		pRand = targetCoverRandomProb
	}
	if allExhausted && pRand < targetBoostRandomProb {
		pRand = targetBoostRandomProb
	}
	if te.mutDiscards > 32 && te.mutDiscards > te.targetedRuns*4 && pRand < targetBoostRandomProb {
		pRand = targetBoostRandomProb
	}
	if te.rng.Float64() < pRand {
		return false
	}
	return true
}

func (te *targetEngine) propose(remaining int) (label string, seedVals []uint64, move tape.ChoiceMove, ok bool) {
	if len(te.order) == 0 {
		return "", nil, tape.ChoiceMove{}, false
	}
	// Pick next eligible frontier (must have a stored tape and observed score gradient).
	var f *targetFrontier
	for range len(te.order) {
		if te.activeIdx >= len(te.order) {
			te.activeIdx = 0
			te.firstPassDone = true
		}
		cand := te.frontiers[te.order[te.activeIdx]]
		if cand.eligible() {
			f = cand
			break
		}
		te.activeIdx++
		te.epochSteps = 0
	}
	if f == nil {
		return "", nil, tape.ChoiceMove{}, false
	}

	// Adaptive line search takes priority when active on this frontier.
	for f.ls.active {
		if vals, mv, stepped := tape.ApplyLineStep(f.curTape, f.ls.idx, f.ls.dir, f.ls.step); stepped {
			return f.label, vals, mv, true
		}
		// Hit boundary or stale index: halve step and retry; deactivate at 0.
		f.ls.halving = true
		f.ls.step /= 2
		if f.ls.step == 0 || f.ls.idx < 0 || f.ls.idx >= len(f.curTape.Choices) {
			f.ls = lineSearchState{}
			break
		}
	}

	vals, mv, mutated := tape.MutateTape(f.curTape, te.rng, te.maxDraws)
	if !mutated {
		te.advanceEpoch(remaining, true)
		return "", nil, tape.ChoiceMove{}, false
	}
	return f.label, vals, mv, true
}

func (te *targetEngine) observeRandom(out runOutcome) {
	if len(out.payload.targets) == 0 {
		return
	}
	te.consecDiscards = 0
	canStore := len(out.choices) <= targetMaxFrontierLen
	if !canStore {
		te.skippedOversized++
	}
	var (
		snapBuilt bool
		snap      tape.TargetTape
	)
	getSnap := func() tape.TargetTape {
		if !snapBuilt {
			snap = tape.NewTargetTape(out.choices, out.canonical, out.repeats)
			snapBuilt = true
		}
		return snap
	}

	labels := sortedTargetLabels(out.payload.targets)
	for _, lbl := range labels {
		score := out.payload.targets[lbl]
		if prev, exists := te.bestScores[lbl]; !exists || score > prev {
			te.bestScores[lbl] = score
		}
		if !canStore {
			if f := te.frontiers[lbl]; f != nil && score < f.minScore {
				f.minScore = score
			}
			continue
		}
		f := te.ensureFrontier(lbl, score, getSnap)
		if f == nil {
			continue
		}
		if score < f.minScore {
			f.minScore = score
		}
		if score > f.bestScore {
			s := getSnap()
			f.bestScore = score
			f.bestTape = s
			f.hasBestTape = true
			f.curScore = score
			f.curTape = s
			f.hasCurTape = true
			f.stagnation = 0
			f.restartsWithoutBest = 0
			f.ls = lineSearchState{}
		} else if score == f.bestScore && len(f.curTape.Repeats) == 0 && len(out.repeats) > 0 {
			s := getSnap()
			f.curTape = s
			f.hasCurTape = true
			if len(f.bestTape.Repeats) == 0 {
				f.bestTape = s
				f.hasBestTape = true
			}
		}
	}
}

func (te *targetEngine) observeMutationPass(activeLabel string, move tape.ChoiceMove, out runOutcome, remaining int) {
	te.targetedRuns++
	te.consecDiscards = 0

	canStore := len(out.choices) <= targetMaxFrontierLen
	if !canStore {
		te.skippedOversized++
	}
	var (
		snapBuilt bool
		snap      tape.TargetTape
	)
	getSnap := func() tape.TargetTape {
		if !snapBuilt {
			snap = tape.NewTargetTape(out.choices, out.canonical, out.repeats)
			snapBuilt = true
		}
		return snap
	}

	// Opportunistic cross-label updates across all labels emitted by this passing run.
	labels := sortedTargetLabels(out.payload.targets)
	for _, lbl := range labels {
		score := out.payload.targets[lbl]
		if prev, exists := te.bestScores[lbl]; !exists || score > prev {
			te.bestScores[lbl] = score
		}
		if lbl == activeLabel {
			continue
		}
		if !canStore {
			if other := te.frontiers[lbl]; other != nil && score < other.minScore {
				other.minScore = score
			}
			continue
		}
		other := te.ensureFrontier(lbl, score, getSnap)
		if other == nil {
			continue
		}
		if score < other.minScore {
			other.minScore = score
		}
		if score > other.bestScore {
			s := getSnap()
			other.bestScore = score
			other.bestTape = s
			other.hasBestTape = true
			other.restartsWithoutBest = 0
			if other.stagnation >= targetStagnationLimit/2 {
				other.curScore = score
				other.curTape = s
				other.hasCurTape = true
				other.stagnation = 0
				other.ls = lineSearchState{}
			}
		}
	}

	f := te.frontiers[activeLabel]
	if f == nil {
		te.advanceEpoch(remaining, true)
		return
	}

	score, present := out.payload.targets[activeLabel]
	if present && score < f.minScore {
		f.minScore = score
	}

	forceSwitch := false
	switch {
	case !present || !canStore:
		// Missing active label or oversized non-storable tape: never desync frontier score from tape.
		f.stagnation++
		te.decayLineSearch(f)

	case score > f.curScore:
		prevLen := len(f.curTape.Choices)
		var prevMax uint64
		if move.Valid && move.Idx >= 0 && move.Idx < prevLen {
			prevMax = f.curTape.Choices[move.Idx].Max
		}
		s := getSnap()
		f.curScore = score
		f.curTape = s
		f.hasCurTape = true
		if score > f.bestScore {
			f.bestScore = score
			f.bestTape = s
			f.hasBestTape = true
			f.stagnation = 0
			f.restartsWithoutBest = 0
		} else {
			f.stagnation++
		}
		// Only activate/continue line search if choice layout at move.Idx stayed structurally stable.
		if move.Valid && len(s.Choices) == prevLen && move.Idx >= 0 && move.Idx < len(s.Choices) && s.Choices[move.Idx].Max == prevMax {
			maxVal := s.Choices[move.Idx].Max
			if f.ls.active && f.ls.idx == move.Idx && f.ls.dir == move.Dir {
				if !f.ls.halving {
					f.ls.step = tape.DoubleStep(move.Step, maxVal)
				} else {
					f.ls.step = move.Step
				}
			} else {
				f.ls = lineSearchState{
					active:  true,
					idx:     move.Idx,
					dir:     move.Dir,
					step:    tape.DoubleStep(move.Step, maxVal),
					halving: false,
				}
			}
			if f.ls.step == 0 {
				f.ls = lineSearchState{}
			}
		} else {
			f.ls = lineSearchState{}
		}

	case score == f.curScore:
		f.stagnation++
		wasLS := f.ls.active
		te.decayLineSearch(f)
		// Neutral plateau walk (preferring shorter tapes) when not mid-line-search.
		if !wasLS {
			acceptProb := 0.15
			if len(out.canonical) <= len(f.curTape.Raw) {
				acceptProb = 0.50
			}
			if te.rng.Float64() < acceptProb {
				f.curTape = getSnap()
				f.hasCurTape = true
			}
		}

	default:
		// Strict regression: reject (no downhill SA acceptance).
		f.stagnation++
		te.decayLineSearch(f)
	}

	if f.stagnation >= targetStagnationLimit {
		// Always restart from best on stagnation.
		f.restartsWithoutBest++
		f.curScore = f.bestScore
		f.curTape = f.bestTape
		f.hasCurTape = f.hasBestTape
		f.stagnation = 0
		f.ls = lineSearchState{}
		forceSwitch = true
	}
	te.advanceEpoch(remaining, forceSwitch)
}

func (te *targetEngine) observeMutationDiscard(activeLabel string, remaining int) {
	te.mutDiscards++
	te.consecDiscards++
	if f := te.frontiers[activeLabel]; f != nil {
		f.stagnation++
		te.decayLineSearch(f)
		if f.stagnation >= targetStagnationLimit {
			f.restartsWithoutBest++
			f.curScore = f.bestScore
			f.curTape = f.bestTape
			f.hasCurTape = f.hasBestTape
			f.stagnation = 0
			f.ls = lineSearchState{}
		}
	}
	if te.consecDiscards >= targetMaxConsecDiscard {
		te.consecDiscards = 0
		te.forceRandom = true
		if f := te.frontiers[activeLabel]; f != nil && f.hasBestTape {
			f.curScore = f.bestScore
			f.curTape = f.bestTape
			f.hasCurTape = true
			f.ls = lineSearchState{}
		}
		te.advanceEpoch(remaining, true)
		return
	}
	te.advanceEpoch(remaining, false)
}

func (te *targetEngine) decayLineSearch(f *targetFrontier) {
	if !f.ls.active {
		return
	}
	f.ls.halving = true
	f.ls.step /= 2
	if f.ls.step == 0 {
		f.ls = lineSearchState{}
	}
}

func (te *targetEngine) advanceEpoch(remaining int, forceSwitch bool) {
	if len(te.order) <= 1 {
		return
	}
	te.epochSteps++
	epochLimit := 1
	if te.firstPassDone {
		epochLimit = min(8, max(2, remaining/max(len(te.order), 1)))
	}
	if forceSwitch || te.epochSteps >= epochLimit {
		te.epochSteps = 0
		te.activeIdx++
		if te.activeIdx >= len(te.order) {
			te.activeIdx = 0
			te.firstPassDone = true
		}
	}
}

func (te *targetEngine) ensureFrontier(lbl string, score float64, getSnap func() tape.TargetTape) *targetFrontier {
	if f, ok := te.frontiers[lbl]; ok {
		return f
	}
	if len(te.order) >= targetMaxTrackedLabels {
		return nil
	}
	s := getSnap()
	f := &targetFrontier{
		label:       lbl,
		minScore:    score,
		bestScore:   score,
		bestTape:    s,
		hasBestTape: true,
		curScore:    score,
		curTape:     s,
		hasCurTape:  true,
	}
	te.frontiers[lbl] = f
	te.order = append(te.order, lbl)
	return f
}

func (te *targetEngine) bestSnapshot() map[string]float64 {
	if te == nil || len(te.bestScores) == 0 {
		return nil
	}
	out := make(map[string]float64, len(te.bestScores))
	maps.Copy(out, te.bestScores)
	return out
}

func sortedTargetLabels(m map[string]float64) []string {
	if len(m) == 0 {
		return nil
	}
	labels := make([]string, 0, len(m))
	for k := range m {
		labels = append(labels, k)
	}
	slices.Sort(labels)
	return labels
}

func formatTargetSummary(best map[string]float64, targetedRuns, skippedOversized int) string {
	if len(best) == 0 {
		return ""
	}
	labels := sortedTargetLabels(best)
	var sb strings.Builder
	fmt.Fprintf(&sb, "homun: targeted search (%d targeted checks):\n", targetedRuns)
	for _, lbl := range labels {
		display := lbl
		if display == "" {
			display = "(default)"
		}
		fmt.Fprintf(&sb, "  [TARGET] %-22s best = %g\n", display, best[lbl])
	}
	if skippedOversized > 0 {
		fmt.Fprintf(&sb, "  [INFO]   %-22s %d run(s) exceeded %d-choice frontier cap\n", "oversized-skipped", skippedOversized, targetMaxFrontierLen)
	}
	return strings.TrimRight(sb.String(), "\n")
}
