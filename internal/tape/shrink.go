package tape

import (
	"fmt"
	"slices"
	"time"
)

type ShrinkStatus uint8

const (
	// ShrinkConverged indicates all Stage 1 passes reached a local minimum (with optional
	// bounded Stage 2 polishing within its run quota) and the final counterexample reproduced
	// on verification.
	ShrinkConverged ShrinkStatus = iota
	// ShrinkBudgetExhausted indicates MaxRuns, MaxCandidates, or Timeout stopped shrinking early.
	ShrinkBudgetExhausted
	// ShrinkFlaky indicates the initial or final counterexample failed to reproduce on replay.
	ShrinkFlaky
)

func (s ShrinkStatus) String() string {
	switch s {
	case ShrinkConverged:
		return "converged"
	case ShrinkBudgetExhausted:
		return "budget_exhausted"
	case ShrinkFlaky:
		return "flaky"
	default:
		return "unknown"
	}
}

// EvalResult is returned by the caller's evaluator for each candidate tape.
type EvalResult struct {
	Outcome     Outcome
	Choices     []Choice
	Canonical   []uint64
	Spans       []Span
	ShrinkHints []ShrinkHint
	Sig         FailureSig
	Payload     any
}

// ShrinkConfig controls budgets, parallelism, and failure-matching behavior.
type ShrinkConfig struct {
	MaxRuns         int
	MaxCandidates   int
	MaxCacheEntries int
	MaxCacheBytes   int
	Timeout         time.Duration
	AnyFailure      bool
	// Workers enables deterministic speculative batch-parallel candidate evaluation when > 1
	// and EvalBatch is non-nil. Candidates in each wave are committed strictly in index order
	// (stopping at the first matching shortlex improvement) so shrinking trajectories remain
	// deterministic and shortlex-monotone.
	Workers   int
	EvalBatch func(candidates [][]uint64) []EvalResult
	// Aborted optionally reports whether the parallel worker pool aborted (e.g., due to a
	// worker runtime.Goexit). When true, shrinking stops immediately as ShrinkBudgetExhausted
	// without running final verification against dead workers.
	Aborted func() bool
}

const defaultMaxCacheBytes = 8 * 1024 * 1024 // 8 MiB

func (c ShrinkConfig) normalized() ShrinkConfig {
	if c.MaxRuns <= 0 {
		c.MaxRuns = 1000
	}
	if c.MaxCandidates <= 0 {
		c.MaxCandidates = c.MaxRuns * 4
	}
	if c.MaxCacheEntries <= 0 {
		c.MaxCacheEntries = 4096
	}
	if c.MaxCacheBytes <= 0 {
		c.MaxCacheBytes = defaultMaxCacheBytes
	}
	if c.Workers < 1 {
		c.Workers = 1
	}
	return c
}

// AlsoFoundResult records the smallest failure of a different signature seen during shrinking.
type AlsoFoundResult struct {
	Tape    []uint64
	Choices []Choice
	Spans   []Span
	Sig     FailureSig
	Payload any
}

// ShrinkResult contains the minimized counterexample and diagnostics.
type ShrinkResult struct {
	Status      ShrinkStatus
	FlakyDetail string
	Best        []uint64
	BestChoices []Choice
	BestSpans   []Span
	BestSig     FailureSig
	BestPayload any
	AlsoFound   *AlsoFoundResult
	Runs        int
	Candidates  int
}

// ShortlexLess returns true if a is strictly smaller than b in shortlex order:
// shorter length first, then lexicographically smaller element-by-element.
func ShortlexLess(a, b []uint64) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// sharedBudget tracks exact evaluation/candidate budgets and absolute deadline across
// primary shrinking and optional secondary "also found" shrinking.
type sharedBudget struct {
	runs            int
	physicalRuns    int
	maxPhysicalRuns int
	candidates      int
	maxRuns         int
	maxCandidates   int
	deadline        time.Time // zero if no timeout
}

func (b *sharedBudget) timedOut() bool {
	return !b.deadline.IsZero() && time.Now().After(b.deadline)
}

func (b *sharedBudget) canRun() bool {
	if b.maxPhysicalRuns > 0 && b.physicalRuns >= b.maxPhysicalRuns {
		return false
	}
	return b.runs < b.maxRuns && !b.timedOut()
}

func (b *sharedBudget) canEnumerate() bool {
	return b.candidates < b.maxCandidates && !b.timedOut()
}

// batchTryFunc evaluates a slice of independent candidate tapes (in parallel when Workers > 1
// and EvalBatch != nil), committing results strictly in index order and returning true on the
// first accepted shortlex-smaller failure.
type batchTryFunc func(cands [][]uint64) bool

// Shrink minimizes an initial failing tape using a two-stage fixpoint shortlex shrinker:
//
// Stage 1 (core fast passes, executed first on each iteration):
//   - Pass 1: Sibling SpanElement chunk deletion (full-group delete + ddmin down to single elements)
//   - Pass 2: Adjacent sibling SpanElement pair deletion (k=2)
//   - Pass 2.5: Recursive SpanNode subtree unwrap
//   - Pass 2.75: Generator-supplied shrink hints (e.g. FloatRange IEEE-log -> decimal snap)
//   - Pass 3: Choice value reduction (0, exponential probes, binary search, zigzag stride-2, v-1)
//   - Pass 4: Simultaneous equal-(Value, Max) choice reduction with binary search
//
// Stage 2 (bounded relational & structural polishing, runs when MaxRuns >= 100 and capped
// to at most 25% of MaxRuns total runs while reserving >= 20% for Stage 1 & final verify):
//   - Pass 5A: Nested sibling SpanElement merge/flatten
//   - Pass 5B: Length-prefixed suffix deletion (halving/endpoint + interior-zero probes)
//   - Pass 5C: SpanElement deletion with index re-indexing
//   - Pass 5D: Correlated pair delta decrease (-d, -d), swap, and redistribution (-d, +d)
//   - Pass 5E: Sibling SpanElement concatenation-lex order normalization
//
// Only candidates that strictly decrease in shortlex order are accepted, guaranteeing
// acyclicity and termination.
func Shrink(
	initial EvalResult,
	cfg ShrinkConfig,
	eval func(candidate []uint64) EvalResult,
) ShrinkResult {
	cfg = cfg.normalized()
	budget := &sharedBudget{
		maxRuns:         cfg.MaxRuns,
		maxPhysicalRuns: cfg.MaxRuns * max(cfg.Workers, 1),
		maxCandidates:   cfg.MaxCandidates,
	}
	if cfg.Timeout > 0 {
		budget.deadline = time.Now().Add(cfg.Timeout)
	}
	return shrinkWithBudget(initial, cfg, budget, false, eval)
}

func shrinkWithBudget(
	initial EvalResult,
	cfg ShrinkConfig,
	budget *sharedBudget,
	disableAlsoFound bool,
	eval func(candidate []uint64) EvalResult,
) ShrinkResult {
	res := ShrinkResult{
		Status:      ShrinkConverged,
		Best:        slices.Clone(initial.Canonical),
		BestChoices: slices.Clone(initial.Choices),
		BestSpans:   slices.Clone(initial.Spans),
		BestSig:     initial.Sig,
		BestPayload: initial.Payload,
	}

	syncCounts := func() {
		res.Runs = budget.runs
		res.Candidates = budget.candidates
	}

	// Step 0: Always verify initial counterexample reproduces deterministically (including empty tapes).
	if !budget.canRun() {
		res.Status = ShrinkBudgetExhausted
		syncCounts()
		return res
	}
	budget.runs++
	budget.physicalRuns++
	initCheck := eval(res.Best)
	if initCheck.Outcome != OutcomeFail {
		res.Status = ShrinkFlaky
		res.FlakyDetail = fmt.Sprintf(
			"initial counterexample did not reproduce on immediate replay (got %s); check package-level caches, Go map iteration order, shared mutable fixtures, or wall-clock/goroutine timing",
			initCheck.Outcome,
		)
		syncCounts()
		return res
	}
	if !cfg.AnyFailure && !res.BestSig.Matches(initCheck.Sig) {
		res.Status = ShrinkFlaky
		res.FlakyDetail = fmt.Sprintf(
			"initial counterexample reproduced a different failure signature on immediate replay (initial %s vs replay %s); check non-deterministic error ordering or pass homun.WithShrinkAnyFailure()",
			res.BestSig, initCheck.Sig,
		)
		syncCounts()
		return res
	}
	mutatedBest := false
	if ShortlexLess(initCheck.Canonical, res.Best) {
		res.Best = slices.Clone(initCheck.Canonical)
		res.BestChoices = slices.Clone(initCheck.Choices)
		res.BestSpans = slices.Clone(initCheck.Spans)
		res.BestPayload = initCheck.Payload
		mutatedBest = true
	} else if !slices.Equal(initCheck.Canonical, res.Best) ||
		SchemaHash(initCheck.Choices, initCheck.Spans) != SchemaHash(res.BestChoices, res.BestSpans) {
		// Same tape produced a different choice sequence or schema (different Max/spans): flaky.
		res.Status = ShrinkFlaky
		res.FlakyDetail = "identical Choice-Tape consumed a different choice sequence or schema on immediate replay; check generator determinism or data-dependent non-deterministic branches"
		syncCounts()
		return res
	}

	curHints := slices.Clone(initCheck.ShrinkHints)

	if len(res.Best) == 0 && !mutatedBest {
		res.Status = ShrinkConverged
		syncCounts()
		return res
	}

	seen := newTapeCache(cfg.MaxCacheEntries, cfg.MaxCacheBytes)
	seen.add(res.Best)

	budgetHit := false

	adoptOutcome := func(cand []uint64, out EvalResult) bool {
		if out.Outcome != OutcomeFail {
			return false
		}
		if !slices.Equal(out.Canonical, cand) {
			seen.add(out.Canonical)
		}
		if !cfg.AnyFailure && !res.BestSig.Matches(out.Sig) {
			if !disableAlsoFound {
				if res.AlsoFound == nil || ShortlexLess(out.Canonical, res.AlsoFound.Tape) {
					res.AlsoFound = &AlsoFoundResult{
						Tape:    slices.Clone(out.Canonical),
						Choices: slices.Clone(out.Choices),
						Spans:   slices.Clone(out.Spans),
						Sig:     out.Sig,
						Payload: out.Payload,
					}
				}
			}
			return false
		}
		if !ShortlexLess(out.Canonical, res.Best) {
			return false
		}
		res.Best = slices.Clone(out.Canonical)
		res.BestChoices = slices.Clone(out.Choices)
		res.BestSpans = slices.Clone(out.Spans)
		res.BestPayload = out.Payload
		curHints = slices.Clone(out.ShrinkHints)
		if cfg.AnyFailure {
			res.BestSig = out.Sig
		}
		mutatedBest = true
		return true
	}

	// tryCandidate enumerates candidate once, checks dedup cache, and evaluates if unseen.
	// Candidate budget is checked & incremented ONCE before checking run budget so the
	// final MaxCandidates-th candidate can actually execute.
	tryCandidate := func(cand []uint64) bool {
		if !budget.canEnumerate() {
			budgetHit = true
			return false
		}
		budget.candidates++

		if !ShortlexLess(cand, res.Best) {
			return false
		}
		if seen.SeenOrAdd(cand) {
			return false
		}

		if !budget.canRun() {
			budgetHit = true
			return false
		}
		budget.runs++
		budget.physicalRuns++
		out := eval(cand)
		return adoptOutcome(cand, out)
	}

	// tryBatch evaluates independent candidate tapes in speculative waves of cfg.Workers
	// when Workers > 1 && EvalBatch != nil, committing results strictly in index order so
	// shrinking trajectories remain identical across worker counts.
	tryBatch := func(cands [][]uint64) bool {
		if len(cands) == 0 {
			return false
		}
		if cfg.Workers <= 1 || cfg.EvalBatch == nil || len(cands) == 1 {
			for _, cand := range cands {
				if tryCandidate(cand) {
					return true
				}
				if budgetHit {
					return false
				}
			}
			return false
		}

		pos := 0
		for pos < len(cands) && !budgetHit {
			type waveItem struct {
				cand        []uint64
				dispatchIdx int // -1 if skipped (not shortlex-less or already seen)
			}
			var items []waveItem
			var dispatch [][]uint64
			waveSeen := newTapeCache(cfg.Workers*2, cfg.MaxCacheBytes)

			remRuns := budget.maxRuns - budget.runs
			remPhys := budget.maxPhysicalRuns - budget.physicalRuns
			maxWave := min(cfg.Workers, remRuns, remPhys)
			if maxWave <= 0 || budget.timedOut() {
				// Still consume one candidate enumeration if needed to match sequential budgetHit behavior.
				if !budget.canEnumerate() {
					budgetHit = true
					return false
				}
				// Advance through any already-seen/non-shortlex candidates before hitting run budget.
				for pos < len(cands) {
					if !budget.canEnumerate() {
						budgetHit = true
						return false
					}
					budget.candidates++
					c := cands[pos]
					pos++
					if !ShortlexLess(c, res.Best) {
						continue
					}
					if seen.SeenOrAdd(c) {
						continue
					}
					budgetHit = true
					return false
				}
				return false
			}

			simCands := budget.candidates
			for pos < len(cands) && len(dispatch) < maxWave {
				if simCands >= budget.maxCandidates {
					break
				}
				c := cands[pos]
				pos++
				simCands++
				if !ShortlexLess(c, res.Best) {
					items = append(items, waveItem{cand: c, dispatchIdx: -1})
					continue
				}
				if seen.has(c) || waveSeen.SeenOrAdd(c) {
					items = append(items, waveItem{cand: c, dispatchIdx: -1})
					continue
				}
				dIdx := len(dispatch)
				dispatch = append(dispatch, c)
				items = append(items, waveItem{cand: c, dispatchIdx: dIdx})
			}

			if len(dispatch) == 0 {
				budget.candidates = simCands
				if simCands >= budget.maxCandidates && pos < len(cands) {
					budgetHit = true
					return false
				}
				continue
			}

			budget.physicalRuns += len(dispatch)
			results := cfg.EvalBatch(dispatch)
			if cfg.Aborted != nil && cfg.Aborted() {
				budgetHit = true
				return false
			}

			for _, it := range items {
				if budget.candidates >= budget.maxCandidates {
					budgetHit = true
					return false
				}
				budget.candidates++
				if it.dispatchIdx < 0 {
					continue
				}
				if !ShortlexLess(it.cand, res.Best) {
					continue
				}
				if seen.SeenOrAdd(it.cand) {
					continue
				}
				if budget.runs >= budget.maxRuns {
					budgetHit = true
					return false
				}
				budget.runs++
				if it.dispatchIdx < len(results) && adoptOutcome(it.cand, results[it.dispatchIdx]) {
					return true
				}
			}
			if budget.timedOut() {
				budgetHit = true
				return false
			}
		}
		return false
	}

	// Stage 2 total run cap: skipped entirely for tiny budgets (MaxRuns < 100), otherwise
	// capped at 25% of MaxRuns (counting both successful and failed Stage 2 evaluations)
	// while always reserving at least max(4, MaxRuns/5) runs for Stage 1 cleanup and final
	// re-verification. This preserves fast convergence on low-budget stateful/PBT tests.
	stage2RunCap := 0
	stage2Reserve := max(4, cfg.MaxRuns/5)
	if cfg.MaxRuns >= 100 {
		stage2RunCap = cfg.MaxRuns / 4
	}
	stage2Runs := 0
	stage2CanProbe := func() bool {
		return stage2RunCap > 0 &&
			!budgetHit &&
			!budget.timedOut() &&
			stage2Runs < stage2RunCap &&
			budget.maxRuns-budget.runs > stage2Reserve
	}
	stage2Try := func(cand []uint64) bool {
		if !stage2CanProbe() {
			return false
		}
		runsBefore := budget.runs
		ok := tryCandidate(cand)
		stage2Runs += budget.runs - runsBefore
		return ok
	}

	// Outer Fixpoint Loop:
	//   1. Run Stage 1 core passes first on every iteration (Pass 1, 2, 2.5, 2.75, 4 restart
	//      immediately on progress; Pass 3 zeroes/reduces scalars once per iteration).
	//   2. Run bounded Stage 2 relational/structural polishing passes when Stage 2 budget
	//      permits; any Stage 2 improvement restarts at Pass 1.
	for !budgetHit {
		changed := false

		// --- Stage 1: Core Fast Fixpoint ---
		// Pass 1: Sibling SpanElement chunk deletion (full group + ddmin down to single elements).
		if runSpanDDMin(&res, tryBatch, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2: Adjacent sibling SpanElement pair deletion (k=2).
		if runSpanPairwise(&res, tryBatch, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2.5: Recursive SpanNode unwrap (replace outer SpanNode with descendant SpanNode).
		if runSpanUnwrap(&res, tryBatch, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2.75: Generator-supplied shrink hints (e.g. FloatRange IEEE-log -> decimal tier snap).
		if runShrinkHints(&res, curHints, tryBatch, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 3: Individual choice value reduction (0, exponential probes, binary search, explicit v-1).
		if runValueShrink(&res, tryCandidate, tryBatch, &budgetHit) {
			changed = true
		}
		if budgetHit {
			break
		}

		// Pass 4: Simultaneous equal-(Value, Max) choice reduction (binary search, restart on adopt).
		if runEqualValueShrink(&res, tryCandidate, tryBatch, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// --- Stage 2: Bounded Relational & Structural Polishing ---
		// Runs AFTER Pass 1..4 have already deleted dead spans and zeroed irrelevant scalars
		// in this iteration, while still allowing Pass 5D to break tiny (-1/-2) value crawls
		// on correlated high-magnitude pairs like (MaxInt-1, MaxInt).
		if stage2CanProbe() {
			if runSpanMerge(&res, stage2Try, stage2CanProbe) {
				continue
			}
			if stage2CanProbe() && runLengthElemShrink(&res, stage2Try, stage2CanProbe) {
				continue
			}
			if stage2CanProbe() && runSpanDeleteReindex(&res, stage2Try, stage2CanProbe) {
				continue
			}
			if stage2CanProbe() && runPairDeltaAndRedistribute(&res, stage2Try, stage2CanProbe) {
				continue
			}
			if stage2CanProbe() && runSpanOrderNormalize(&res, stage2Try, stage2CanProbe) {
				continue
			}
		}
		if budget.timedOut() || (cfg.Aborted != nil && cfg.Aborted()) {
			budgetHit = true
			break
		}
		if !changed {
			break
		}
	}

	if budgetHit {
		res.Status = ShrinkBudgetExhausted
	} else {
		res.Status = ShrinkConverged
	}

	// Re-verify newly adopted final best (bypassing cache) to detect flaky shrunk candidates.
	// If no run budget remains to verify the mutated best, report ShrinkBudgetExhausted rather
	// than falsely claiming verified convergence.
	if mutatedBest && res.Status == ShrinkConverged {
		if !budget.canRun() {
			res.Status = ShrinkBudgetExhausted
		} else {
			budget.runs++
			budget.physicalRuns++
			verify := eval(res.Best)
			wantHash := SchemaHash(res.BestChoices, res.BestSpans)
			gotHash := SchemaHash(verify.Choices, verify.Spans)
			switch {
			case verify.Outcome != OutcomeFail:
				res.Status = ShrinkFlaky
				res.FlakyDetail = fmt.Sprintf(
					"shrunk counterexample failed final verification replay (got %s); property is non-deterministic",
					verify.Outcome,
				)
			case !cfg.AnyFailure && !res.BestSig.Matches(verify.Sig):
				res.Status = ShrinkFlaky
				res.FlakyDetail = fmt.Sprintf(
					"shrunk counterexample reproduced a different failure signature on final verification (expected %s, got %s); property is non-deterministic",
					res.BestSig, verify.Sig,
				)
			case !slices.Equal(verify.Canonical, res.Best) || gotHash != wantHash:
				res.Status = ShrinkFlaky
				res.FlakyDetail = "shrunk counterexample consumed a different choice sequence or schema on final verification; check generator or branch determinism"
			}
		}
	}

	// Optionally shrink AlsoFound using a bounded slice of the remaining shared budget
	// (no 2nd-level AlsoFound recursion, sharing exact run/candidate counters & deadline).
	if !disableAlsoFound && res.AlsoFound != nil && res.Status == ShrinkConverged {
		remRuns := budget.maxRuns - budget.runs
		remCands := budget.maxCandidates - budget.candidates
		if remRuns >= 8 && remCands >= 8 && !budget.timedOut() {
			subRunCap := min(remRuns/4, 100)
			if subRunCap < 8 {
				subRunCap = min(remRuns, 8)
			}
			subCandCap := min(remCands, subRunCap*4)
			subBudget := &sharedBudget{
				maxRuns:         subRunCap,
				maxPhysicalRuns: subRunCap * max(cfg.Workers, 1),
				maxCandidates:   subCandCap,
				deadline:        budget.deadline,
			}
			subCfg := cfg
			subCfg.AnyFailure = false
			subInit := EvalResult{
				Outcome:   OutcomeFail,
				Canonical: res.AlsoFound.Tape,
				Choices:   res.AlsoFound.Choices,
				Spans:     res.AlsoFound.Spans,
				Sig:       res.AlsoFound.Sig,
				Payload:   res.AlsoFound.Payload,
			}
			subRes := shrinkWithBudget(subInit, subCfg, subBudget, true, eval)
			budget.runs += subBudget.runs
			budget.physicalRuns += subBudget.physicalRuns
			budget.candidates += subBudget.candidates
			if subRes.Status != ShrinkFlaky && ShortlexLess(subRes.Best, res.AlsoFound.Tape) {
				res.AlsoFound.Tape = subRes.Best
				res.AlsoFound.Choices = subRes.BestChoices
				res.AlsoFound.Spans = subRes.BestSpans
				res.AlsoFound.Payload = subRes.BestPayload
			}
		}
	}

	syncCounts()
	return res
}
