package tape

import (
	"encoding/binary"
	"hash/fnv"
	"slices"
	"time"
)

// ShrinkStatus reports how the shrinker terminated.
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

// ShrinkConfig controls budgets and failure-matching behavior.
type ShrinkConfig struct {
	MaxRuns         int
	MaxCandidates   int
	MaxCacheEntries int
	MaxCacheBytes   int
	Timeout         time.Duration
	AnyFailure      bool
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
	runs          int
	candidates    int
	maxRuns       int
	maxCandidates int
	deadline      time.Time // zero if no timeout
}

func (b *sharedBudget) timedOut() bool {
	return !b.deadline.IsZero() && time.Now().After(b.deadline)
}

func (b *sharedBudget) canRun() bool {
	return b.runs < b.maxRuns && !b.timedOut()
}

func (b *sharedBudget) canEnumerate() bool {
	return b.candidates < b.maxCandidates && !b.timedOut()
}

// Shrink minimizes an initial failing tape using a two-stage fixpoint shortlex shrinker:
//
// Stage 1 (core fast passes, executed first on each iteration):
//   - Pass 1: Sibling SpanElement chunk deletion (ddmin, including single-element deletion)
//   - Pass 2: Adjacent sibling SpanElement pair deletion (k=2)
//   - Pass 2.5: Recursive SpanNode subtree unwrap
//   - Pass 2.75: Generator-supplied shrink hints (e.g. FloatRange IEEE-log -> decimal snap)
//   - Pass 3: Choice value reduction (0, binary search, zigzag stride-2, explicit v-1)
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
		maxRuns:       cfg.MaxRuns,
		maxCandidates: cfg.MaxCandidates,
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
	initCheck := eval(res.Best)
	if initCheck.Outcome != OutcomeFail || (!cfg.AnyFailure && !res.BestSig.Matches(initCheck.Sig)) {
		res.Status = ShrinkFlaky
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
		if seen.has(cand) {
			return false
		}
		seen.add(cand)

		if !budget.canRun() {
			budgetHit = true
			return false
		}
		budget.runs++
		out := eval(cand)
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
		// Pass 1: Sibling SpanElement chunk deletion (ddmin, down to single elements).
		if runSpanDDMin(&res, tryCandidate, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2: Adjacent sibling SpanElement pair deletion (k=2).
		if runSpanPairwise(&res, tryCandidate, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2.5: Recursive SpanNode unwrap (replace outer SpanNode with descendant SpanNode).
		if runSpanUnwrap(&res, tryCandidate, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 2.75: Generator-supplied shrink hints (e.g. FloatRange IEEE-log -> decimal tier snap).
		if runShrinkHints(&res, curHints, tryCandidate, &budgetHit) {
			changed = true
			continue
		}
		if budgetHit {
			break
		}

		// Pass 3: Individual choice value reduction (0, binary search, explicit v-1).
		if runValueShrink(&res, tryCandidate, &budgetHit) {
			changed = true
		}
		if budgetHit {
			break
		}

		// Pass 4: Simultaneous equal-(Value, Max) choice reduction (binary search, restart on adopt).
		if runEqualValueShrink(&res, tryCandidate, &budgetHit) {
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
		if budget.timedOut() {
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
			verify := eval(res.Best)
			wantHash := SchemaHash(res.BestChoices, res.BestSpans)
			gotHash := SchemaHash(verify.Choices, verify.Spans)
			if verify.Outcome != OutcomeFail ||
				(!cfg.AnyFailure && !res.BestSig.Matches(verify.Sig)) ||
				!slices.Equal(verify.Canonical, res.Best) ||
				gotHash != wantHash {
				res.Status = ShrinkFlaky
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
				maxRuns:       subRunCap,
				maxCandidates: subCandCap,
				deadline:      budget.deadline,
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

type spanRange struct {
	start int
	end   int
}

func collectSiblingElementGroups(spans []Span, tapeLen int) [][]spanRange {
	byParent := make(map[int][]spanRange)
	var parentOrder []int
	for _, sp := range spans {
		if sp.Kind != SpanElement {
			continue
		}
		start, end := sp.Start, sp.End
		if start < 0 || end > tapeLen || start >= end {
			continue
		}
		if _, exists := byParent[sp.Parent]; !exists {
			parentOrder = append(parentOrder, sp.Parent)
		}
		byParent[sp.Parent] = append(byParent[sp.Parent], spanRange{start: start, end: end})
	}
	groups := make([][]spanRange, 0, len(parentOrder))
	for _, p := range parentOrder {
		groups = append(groups, byParent[p])
	}
	return groups
}

func deleteRanges(base []uint64, ranges []spanRange) []uint64 {
	totalDel := 0
	for _, r := range ranges {
		totalDel += r.end - r.start
	}
	if totalDel == 0 || totalDel > len(base) {
		return nil
	}
	out := make([]uint64, 0, len(base)-totalDel)
	prev := 0
	for _, r := range ranges {
		if r.start < prev || r.end > len(base) {
			return nil
		}
		out = append(out, base[prev:r.start]...)
		prev = r.end
	}
	out = append(out, base[prev:]...)
	return out
}

func collectContiguousElementRuns(spans []Span, tapeLen int) [][]spanRange {
	groups := collectSiblingElementGroups(spans, tapeLen)
	var runs [][]spanRange
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		start := 0
		for i := 1; i < len(g); i++ {
			if g[i].start != g[i-1].end {
				runs = append(runs, g[start:i])
				start = i
			}
		}
		runs = append(runs, g[start:])
	}
	return runs
}

// runSpanMerge merges two sibling SpanElements within a contiguous sequence when BOTH
// elements actually contain nested child SpanElements (e.g. [][]T) and end with a stop bit (0),
// splicing the later element's inner sequence into the earlier element (2 choices shorter).
func runSpanMerge(res *ShrinkResult, tryCand func([]uint64) bool, canProbe func() bool) bool {
	childStartsByParent := make(map[spanRange][]int)
	for _, sp := range res.BestSpans {
		if sp.Kind == SpanElement && sp.Parent >= 0 && sp.Parent < len(res.BestSpans) {
			p := res.BestSpans[sp.Parent]
			if p.Kind == SpanElement {
				pr := spanRange{start: p.Start, end: p.End}
				childStartsByParent[pr] = append(childStartsByParent[pr], sp.Start)
			}
		}
	}
	if len(childStartsByParent) == 0 {
		return false
	}

	runs := collectContiguousElementRuns(res.BestSpans, len(res.Best))
	base := res.Best
	const maxPerPass = 32
	tries := 0

	tryMerge := func(a, b spanRange) bool {
		bChildren := childStartsByParent[b]
		if len(childStartsByParent[a]) == 0 || len(bChildren) == 0 {
			return false
		}
		if a.end-a.start < 3 || b.end-b.start < 3 || a.end > b.start {
			return false
		}
		if base[a.end-1] != 0 || base[b.start] != 1 || base[b.end-1] != 0 {
			return false
		}
		if !canProbe() || tries >= maxPerPass {
			return false
		}
		// Splice B's inner body into A before A's stop bit, dropping B's outer continue bit
		// and A's redundant stop bit (2 choices shorter). Normalize every moved inner child
		// SpanElement continue bit from 0 to 1 so nested minLen >= 1/2/... loops continue
		// reading all spliced elements instead of terminating on a shrunk mandatory bit.
		cand := make([]uint64, 0, len(base)-2)
		cand = append(cand, base[:a.end-1]...)
		splicePos := len(cand)
		cand = append(cand, base[b.start+1:b.end]...)
		for _, cs := range bChildren {
			rel := cs - (b.start + 1)
			if rel >= 0 && splicePos+rel < len(cand) && cand[splicePos+rel] == 0 {
				cand[splicePos+rel] = 1
			}
		}
		cand = append(cand, base[a.end:b.start]...)
		cand = append(cand, base[b.end:]...)
		tries++
		return tryCand(cand)
	}

	for _, run := range runs {
		if len(run) < 2 || !canProbe() || tries >= maxPerPass {
			continue
		}
		// Adjacent pairs first (cheapest and most common).
		for i := 0; i+1 < len(run) && canProbe() && tries < maxPerPass; i++ {
			if tryMerge(run[i], run[i+1]) {
				return true
			}
		}
		// Non-adjacent pairs for modest runs.
		if len(run) <= 16 {
			for i := 0; i < len(run) && canProbe() && tries < maxPerPass; i++ {
				for j := i + 2; j < len(run) && canProbe() && tries < maxPerPass; j++ {
					if tryMerge(run[i], run[j]) {
						return true
					}
				}
			}
		}
	}
	return false
}

// runLengthElemShrink shrinks length-prefixed fixed-size sequences (such as
// `IntRange(1, N).FlatMap(func(n int) { return SliceOf(elem, n, n) })`) by coupling
// decrementing a prefix count choice with ddmin deletion of width-w element blocks after it.
// Each (prefix, stride) is gated by at most 2 single-element probes (first & last) before
// running ddmin so non-length scalar choices pay minimal probes.
func runLengthElemShrink(res *ShrinkResult, tryCand func([]uint64) bool, canProbe func() bool) bool {
	if len(res.BestChoices) != len(res.Best) || len(res.Best) < 3 {
		return false
	}
	base := res.Best
	choices := res.BestChoices
	const maxPrefixes = 4
	const maxTries = 32
	checked := 0
	tries := 0

	for i := 0; i < len(base)-2 && canProbe() && checked < maxPrefixes && tries < maxTries; i++ {
		c := base[i]
		// Skip zero values, booleans/continue bits (Max <= 1), and unrealistically large counts.
		if c == 0 || c > 200 || choices[i].Max <= 1 {
			continue
		}
		rem := len(base) - (i + 1)
		if rem < 2 {
			continue
		}
		checked++

		// Infer candidate element strides: always try stride=1, plus exact divisors of rem
		// matching either c+1 (1-based length) or c (0-based length).
		widths := make([]int, 0, 3)
		widths = append(widths, 1)
		for _, denom := range []int{int(c) + 1, int(c)} {
			if denom >= 2 && rem%denom == 0 {
				w := rem / denom
				if w >= 2 && w <= 16 && !slices.Contains(widths, w) {
					widths = append(widths, w)
				}
			}
		}

		for _, w := range widths {
			if !canProbe() || tries >= maxTries {
				break
			}
			nElems := min(rem/w, int(c)+1)
			if nElems < 2 {
				continue
			}

			buildCand := func(dropStart, dropEnd int) []uint64 {
				dropElems := dropEnd - dropStart
				if dropElems <= 0 || uint64(dropElems) > c {
					return nil
				}
				byteStart := i + 1 + dropStart*w
				byteEnd := i + 1 + dropEnd*w
				cand := make([]uint64, 0, len(base)-(byteEnd-byteStart))
				cand = append(cand, base[:i]...)
				cand = append(cand, c-uint64(dropElems))
				cand = append(cand, base[i+1:byteStart]...)
				cand = append(cand, base[byteEnd:]...)
				return cand
			}

			// Fast O(log n) length-coupled halving probes (first half, second half, first elem,
			// last elem): non-length choices fail all <=4 probes cleanly without entering a full scan.
			half := min(nElems/2, int(c))
			if half >= 1 {
				if cand := buildCand(0, half); cand != nil {
					tries++
					if tryCand(cand) {
						return true
					}
				}
			}
			if !canProbe() || tries >= maxTries {
				break
			}
			tailDrop := min(nElems-half, int(c))
			if tailDrop >= 1 {
				if cand := buildCand(nElems-tailDrop, nElems); cand != nil {
					tries++
					if tryCand(cand) {
						return true
					}
				}
			}
			if !canProbe() || tries >= maxTries {
				break
			}
			if half != 1 {
				if cand := buildCand(0, 1); cand != nil {
					tries++
					if tryCand(cand) {
						return true
					}
				}
			}
			if !canProbe() || tries >= maxTries {
				break
			}
			if tailDrop != 1 {
				if cand := buildCand(nElems-1, nElems); cand != nil {
					tries++
					if tryCand(cand) {
						return true
					}
				}
			}
			// Interior block probe (e.g. [4, 1, 0, 0, 0, 2] -> [1, 1, 2] when both endpoints are required).
			if canProbe() && tries < maxTries && nElems >= 3 && nElems <= 32 {
				midDrop := min(nElems-2, int(c))
				if midDrop >= 1 {
					if cand := buildCand(1, 1+midDrop); cand != nil {
						tries++
						if tryCand(cand) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// runSpanDeleteReindex deletes a single sibling SpanElement k while simultaneously
// decrementing remaining element payload choices (> k) by 1, enabling index/graph
// re-indexing (e.g. shrinking `[0, 2, 1]` -> `[1, 0]` where values refer to element indices).
// Pre-scans without allocating so non-index runs incur zero heap allocations.
func runSpanDeleteReindex(res *ShrinkResult, tryCand func([]uint64) bool, canProbe func() bool) bool {
	if len(res.BestChoices) != len(res.Best) {
		return false
	}
	runs := collectContiguousElementRuns(res.BestSpans, len(res.Best))
	base := res.Best
	choices := res.BestChoices
	const maxPerPass = 24
	tries := 0

	for _, run := range runs {
		if !canProbe() || tries >= maxPerPass {
			return false
		}
		if len(run) < 2 || len(run) > 32 {
			continue
		}
		// Only consider index-domain payloads (small Max and values within index scale)
		// so boolean or arbitrary integer runs incur zero allocations and zero evals.
		indexMaxCap := uint64(len(run)*4 + 16)
		indexValCap := uint64(len(run) + 4)

		for k := 0; k < len(run) && canProbe() && tries < maxPerPass; k++ {
			// Zero-alloc pre-check: verify at least one payload choice in run \ {k} will be decremented.
			hasTarget := false
			for idx, el := range run {
				if idx == k {
					continue
				}
				for p := el.start + 1; p < el.end; p++ {
					mx := choices[p].Max
					v := base[p]
					if mx > 1 && mx <= indexMaxCap && v > uint64(k) && v <= indexValCap {
						hasTarget = true
						break
					}
				}
				if hasTarget {
					break
				}
			}
			if !hasTarget {
				continue
			}

			del := run[k]
			cand := make([]uint64, 0, len(base)-(del.end-del.start))
			cand = append(cand, base[:del.start]...)
			cand = append(cand, base[del.end:]...)

			for idx, el := range run {
				if idx == k {
					continue
				}
				shift := 0
				if el.start >= del.end {
					shift = del.end - del.start
				}
				for p := el.start + 1; p < el.end; p++ {
					mx := choices[p].Max
					v := base[p]
					if mx > 1 && mx <= indexMaxCap && v > uint64(k) && v <= indexValCap {
						cand[p-shift] = v - 1
					}
				}
			}
			tries++
			if tryCand(cand) {
				return true
			}
		}
	}
	return false
}

// runPairDeltaAndRedistribute handles correlated pairs of scalar choices sharing the same Max:
//  1. Simultaneous delta reduction (-d, -d) with stride 1 and zigzag stride 2 binary search.
//  2. Order normalization swap: if best[i] > best[j], swap (i, j) (including best[j] == 0).
//  3. Redistribution (-d, +d) from earlier choice i to later choice j (clamped at Max).
//
// Pairs are prioritized adjacent-first and strictly bounded by Stage 2's probe quota.
func runPairDeltaAndRedistribute(res *ShrinkResult, tryCand func([]uint64) bool, canProbe func() bool) bool {
	if len(res.BestChoices) != len(res.Best) {
		return false
	}
	base := res.Best
	choices := res.BestChoices
	origLen := len(base)

	// Collect scalar (Max > 1) choice indices grouped by Max. Receivers (j) may be 0 so
	// [1000, 0] can swap/redistribute to [0, 1000].
	byMax := make(map[uint64][]int)
	var maxOrder []uint64
	for i, c := range choices {
		if c.Max <= 1 {
			continue
		}
		if _, ok := byMax[c.Max]; !ok {
			maxOrder = append(maxOrder, c.Max)
		}
		if len(byMax[c.Max]) < 16 {
			byMax[c.Max] = append(byMax[c.Max], i)
		}
	}

	// Build prioritized pair list: adjacent pairs within each Max group first, then non-adjacent,
	// capped to 32 pairs per pass so large independent scalar vectors stay cheap.
	type pair struct{ i, j int }
	var pairs []pair
	const maxPairs = 32
	for _, mx := range maxOrder {
		idxs := byMax[mx]
		for a := 0; a+1 < len(idxs) && len(pairs) < maxPairs; a++ {
			if base[idxs[a]] > 0 {
				pairs = append(pairs, pair{idxs[a], idxs[a+1]})
			}
		}
	}
	for _, mx := range maxOrder {
		idxs := byMax[mx]
		for a := 0; a < len(idxs) && len(pairs) < maxPairs; a++ {
			if base[idxs[a]] == 0 {
				continue
			}
			for b := a + 2; b < len(idxs) && len(pairs) < maxPairs; b++ {
				pairs = append(pairs, pair{idxs[a], idxs[b]})
			}
		}
	}
	if len(pairs) == 0 {
		return false
	}

	tryPair := func(i, j int, vi, vj uint64) bool {
		if !canProbe() {
			return false
		}
		cand := slices.Clone(res.Best)
		if i >= len(cand) || j >= len(cand) {
			return false
		}
		cand[i] = vi
		cand[j] = vj
		return tryCand(cand)
	}
	sameShape := func(i, j int, maxV uint64) bool {
		return len(res.Best) == origLen &&
			len(res.BestChoices) == origLen &&
			res.BestChoices[i].Max == maxV &&
			res.BestChoices[j].Max == maxV
	}

	for _, pr := range pairs {
		if !canProbe() {
			return false
		}
		i, j := pr.i, pr.j
		vi, vj := base[i], base[j]
		maxV := choices[i].Max

		// 1. Simultaneous delta decrease (-d, -d) FIRST (when both > 0) so correlated
		//    high-magnitude pairs like (MaxInt-1, MaxInt) jump straight to the lower
		//    threshold in O(log v) evals instead of ping-ponging with Pass 3.
		if vj > 0 {
			// Zigzag zero-crossing boundary probe: (+1, +k) has ranks (1, 2k-1), while
			// (0, +(k-1)) has ranks (0, 2k-3) -> delta (-1, -2).
			if vi == 1 && vj >= 2 && tryPair(i, j, 0, vj-2) {
				return true
			}
			minV := min(vi, vj)
			for _, stride := range []uint64{1, 2} {
				if !canProbe() || minV < stride {
					continue
				}
				if !tryPair(i, j, vi-stride, vj-stride) {
					continue
				}
				if !sameShape(i, j, maxV) {
					return true
				}
				maxK := minV / stride
				if maxK > 1 && canProbe() {
					if tryPair(i, j, vi-maxK*stride, vj-maxK*stride) {
						return true
					}
					if !sameShape(i, j, maxV) {
						return true
					}
					loK := uint64(1)
					hiK := maxK
					for hiK-loK > 1 && canProbe() {
						midK := loK + (hiK-loK)/2
						if tryPair(i, j, vi-midK*stride, vj-midK*stride) {
							if !sameShape(i, j, maxV) {
								return true
							}
							loK = midK
						} else {
							hiK = midK
						}
					}
				}
				return true
			}
		}

		// 2. Order normalization swap: (vi, vj) -> (vj, vi) when vi > vj (including vj == 0).
		if vi > vj && tryPair(i, j, vj, vi) {
			return true
		}
		if !canProbe() {
			return false
		}

		// 3. Redistribution (-d, +d) from earlier choice i to later choice j (clamped at maxV).
		if vj < maxV && canProbe() {
			addClamped := func(v, d uint64) uint64 {
				if d >= maxV-v {
					return maxV
				}
				return v + d
			}
			// Direct saturation probes:
			//   - (0, vj+vi) and zigzag sign-flip (0, vj+vi-1) (e.g. (-3, 0) [6,0] -> (0, +3) [0,5])
			//   - (parityMin, vj+d) and (parityMin, maxV) (handles ULP rounding in FloatRange sums
			//     like {251, 750} -> {1, 1000} and int16 overflow saturation in bound5)
			parityMin := uint64(2) - (vi & 1)
			sumClamped := addClamped(vj, vi)
			if tryPair(i, j, 0, sumClamped) {
				return true
			}
			if sumClamped > 0 && canProbe() && tryPair(i, j, 0, sumClamped-1) {
				return true
			}
			if parityMin < vi && canProbe() {
				d := vi - parityMin
				if tryPair(i, j, parityMin, addClamped(vj, d)) {
					return true
				}
				if addClamped(vj, d) < maxV && canProbe() && tryPair(i, j, parityMin, maxV) {
					return true
				}
			}
			// Stride-1 and zigzag stride-2 transfer probes + binary search.
			for _, stride := range []uint64{1, 2} {
				if !canProbe() || vi < stride {
					continue
				}
				if !tryPair(i, j, vi-stride, addClamped(vj, stride)) {
					continue
				}
				if !sameShape(i, j, maxV) {
					return true
				}
				maxK := vi / stride
				if maxK > 1 && canProbe() {
					loK := uint64(1)
					hiK := maxK
					for hiK-loK > 1 && canProbe() {
						midK := loK + (hiK-loK)/2
						d := midK * stride
						if tryPair(i, j, vi-d, addClamped(vj, d)) {
							if !sameShape(i, j, maxV) {
								return true
							}
							loK = midK
						} else {
							hiK = midK
						}
					}
				}
				return true
			}
		}
	}
	return false
}

// concatCmp compares (a || b) against (b || a) lexicographically.
// This is a strict weak ordering matching global shortlex minimization when reordering
// sibling variable-width sub-tapes of the same total length.
func concatCmp(a, b []uint64) int {
	na, nb := len(a), len(b)
	total := na + nb
	for k := range total {
		var va, vb uint64
		if k < na {
			va = a[k]
		} else {
			va = b[k-na]
		}
		if k < nb {
			vb = b[k]
		} else {
			vb = a[k-nb]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

// runSpanOrderNormalize canonicalizes element ordering within contiguous sibling SpanElement
// runs using concatenation-lex order (a||b < b||a) so variable-width elements are sorted
// strictly in global shortlex order. Attempts a 1-eval full sort first, then bounded pairwise
// inversion swaps.
func runSpanOrderNormalize(res *ShrinkResult, tryCand func([]uint64) bool, canProbe func() bool) bool {
	runs := collectContiguousElementRuns(res.BestSpans, len(res.Best))
	base := res.Best

	for _, run := range runs {
		n := len(run)
		if n < 2 || n > 32 || !canProbe() {
			continue
		}
		// Check if already sorted in concatenation-lex order.
		sorted := true
		for i := 0; i+1 < n; i++ {
			if concatCmp(base[run[i+1].start:run[i+1].end], base[run[i].start:run[i].end]) < 0 {
				sorted = false
				break
			}
		}
		if sorted {
			continue
		}

		// 1. Try full sort of the run in one shot.
		order := make([]int, n)
		for i := range n {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int {
			return concatCmp(base[run[a].start:run[a].end], base[run[b].start:run[b].end])
		})
		runStart := run[0].start
		runEnd := run[n-1].end
		cand := make([]uint64, 0, len(base))
		cand = append(cand, base[:runStart]...)
		for _, idx := range order {
			cand = append(cand, base[run[idx].start:run[idx].end]...)
		}
		cand = append(cand, base[runEnd:]...)
		if ShortlexLess(cand, base) && tryCand(cand) {
			return true
		}

		// 2. Fallback: bounded pairwise inversion swaps for order-sensitive properties.
		if n <= 16 && canProbe() {
			const maxSwaps = 16
			swaps := 0
			for i := 0; i < n && canProbe() && swaps < maxSwaps; i++ {
				for j := i + 1; j < n && canProbe() && swaps < maxSwaps; j++ {
					if concatCmp(base[run[j].start:run[j].end], base[run[i].start:run[i].end]) >= 0 {
						continue
					}
					sw := make([]uint64, 0, len(base))
					sw = append(sw, base[:runStart]...)
					for k := range n {
						src := k
						if k == i {
							src = j
						} else if k == j {
							src = i
						}
						sw = append(sw, base[run[src].start:run[src].end]...)
					}
					sw = append(sw, base[runEnd:]...)
					if !ShortlexLess(sw, base) {
						continue
					}
					swaps++
					if tryCand(sw) {
						return true
					}
				}
			}
		}
	}
	return false
}

// runSpanDDMin runs ddmin chunk deletion over each sibling SpanElement group.
// When a chunk deletion succeeds, it preserves granularity n = max(n-1, 2) within the
// group before returning so long sequences compress efficiently without always restarting at n=2.
func runSpanDDMin(res *ShrinkResult, tryCand func([]uint64) bool, budgetHit *bool) bool {
	anyReduced := false
	for !*budgetHit {
		groups := collectSiblingElementGroups(res.BestSpans, len(res.Best))
		reducedThisPass := false
		for _, grp := range groups {
			m := len(grp)
			if m == 0 {
				continue
			}
			if m == 1 {
				cand := deleteRanges(res.Best, grp)
				if cand != nil && tryCand(cand) {
					anyReduced = true
					reducedThisPass = true
					break
				}
				if *budgetHit {
					return anyReduced
				}
				continue
			}

			n := 2
			for !*budgetHit {
				chunkSize := (m + n - 1) / n
				chunkDeleted := false
				for start := 0; start < m; start += chunkSize {
					end := min(start+chunkSize, m)
					cand := deleteRanges(res.Best, grp[start:end])
					if cand != nil && tryCand(cand) {
						anyReduced = true
						reducedThisPass = true
						chunkDeleted = true
						break
					}
					if *budgetHit {
						return anyReduced
					}
				}
				if chunkDeleted {
					break
				}
				if m <= n {
					break
				}
				n = min(n*2, m)
			}
			if reducedThisPass {
				break
			}
		}
		if !reducedThisPass {
			break
		}
	}
	return anyReduced
}

func runSpanPairwise(res *ShrinkResult, tryCand func([]uint64) bool, budgetHit *bool) bool {
	groups := collectSiblingElementGroups(res.BestSpans, len(res.Best))
	for _, grp := range groups {
		for i := 0; i+2 <= len(grp); i++ {
			cand := deleteRanges(res.Best, grp[i:i+2])
			if cand != nil && tryCand(cand) {
				return true
			}
			if *budgetHit {
				return false
			}
		}
	}
	return false
}

// runSpanUnwrap replaces an outer SpanNode with a strictly nested descendant SpanNode
// sharing the same tag (e.g., collapsing [{"a": 500}] -> 500 in one step).
// Uses Span.Parent chains to avoid O(N^2) pairwise scans and enforces tight per-outer (8)
// and per-pass (64) candidate caps so large trees cannot exhaust MaxCandidates.
func runSpanUnwrap(res *ShrinkResult, tryCand func([]uint64) bool, budgetHit *bool) bool {
	const (
		maxPerOuter = 8
		maxPerPass  = 64
	)
	spans := res.BestSpans
	tapeLen := len(res.Best)
	if len(spans) < 2 || tapeLen == 0 {
		return false
	}

	// Build ancestor -> descendant SpanNode adjacency by walking Span.Parent chains upward.
	descendants := make(map[int][]int)
	var outerOrder []int
	seenOuter := make(map[int]bool)

	for childIdx, child := range spans {
		if child.Kind != SpanNode || child.Start < 0 || child.End > tapeLen || child.Start >= child.End {
			continue
		}
		childLen := child.End - child.Start
		anc := child.Parent
		hops := 0
		for anc >= 0 && anc < len(spans) && hops < 128 {
			hops++
			p := spans[anc]
			if p.Kind == SpanNode &&
				p.Label == child.Label &&
				p.Start >= 0 && p.End <= tapeLen &&
				p.Start <= child.Start && child.End <= p.End &&
				childLen < p.End-p.Start {
				if !seenOuter[anc] {
					seenOuter[anc] = true
					outerOrder = append(outerOrder, anc)
				}
				descendants[anc] = append(descendants[anc], childIdx)
			}
			anc = p.Parent
		}
	}
	if len(outerOrder) == 0 {
		return false
	}

	// Try larger (outermost) SpanNodes first so unwrapping sheds the most structure at once.
	slices.SortFunc(outerOrder, func(a, b int) int {
		la := spans[a].End - spans[a].Start
		lb := spans[b].End - spans[b].Start
		if la != lb {
			return lb - la
		}
		return spans[a].Start - spans[b].Start
	})

	passTries := 0
	for _, outerIdx := range outerOrder {
		if *budgetHit || passTries >= maxPerPass {
			break
		}
		outer := spans[outerIdx]
		inners := descendants[outerIdx]
		// Order descendants smallest-first (leaves jump straight to minimum) while also mixing
		// direct/largest children if there are more than maxPerOuter descendants.
		slices.SortFunc(inners, func(a, b int) int {
			la := spans[a].End - spans[a].Start
			lb := spans[b].End - spans[b].Start
			if la != lb {
				return la - lb
			}
			return spans[a].Start - spans[b].Start
		})
		if len(inners) > maxPerOuter {
			// Mix half smallest (deepest leaves) + half largest (direct children).
			half := maxPerOuter / 2
			mixed := make([]int, 0, maxPerOuter)
			mixed = append(mixed, inners[:half]...)
			mixed = append(mixed, inners[len(inners)-(maxPerOuter-half):]...)
			inners = mixed
		}

		for _, innerIdx := range inners {
			if *budgetHit || passTries >= maxPerPass {
				break
			}
			inner := spans[innerIdx]
			innerLen := inner.End - inner.Start
			newLen := tapeLen - (outer.End - outer.Start) + innerLen
			cand := make([]uint64, 0, newLen)
			cand = append(cand, res.Best[:outer.Start]...)
			cand = append(cand, res.Best[inner.Start:inner.End]...)
			cand = append(cand, res.Best[outer.End:]...)
			passTries++
			if tryCand(cand) {
				return true
			}
		}
	}
	return false
}

func runShrinkHints(res *ShrinkResult, hints []ShrinkHint, tryCand func([]uint64) bool, budgetHit *bool) bool {
	if len(hints) == 0 {
		return false
	}
	tapeLen := len(res.Best)
	for _, h := range hints {
		if *budgetHit {
			break
		}
		if h.Start < 0 || h.End > tapeLen || h.Start >= h.End || len(h.Cand) == 0 {
			continue
		}
		cand := make([]uint64, 0, tapeLen-(h.End-h.Start)+len(h.Cand))
		cand = append(cand, res.Best[:h.Start]...)
		cand = append(cand, h.Cand...)
		cand = append(cand, res.Best[h.End:]...)
		if tryCand(cand) {
			return true
		}
	}
	return false
}

func runValueShrink(res *ShrinkResult, tryCand func([]uint64) bool, budgetHit *bool) bool {
	improved := false
	for i := 0; i < len(res.Best) && !*budgetHit; i++ {
		if res.Best[i] == 0 {
			continue
		}

		// Try 0 first.
		cand := slices.Clone(res.Best)
		cand[i] = 0
		if tryCand(cand) {
			improved = true
			if i >= len(res.Best) {
				break
			}
			continue
		}
		if *budgetHit {
			break
		}

		// Exponential upper-bound probes (parity-matched for zigzag signed ints) before
		// full binary search so huge 64-bit values with small thresholds collapse in ~6-18
		// evals instead of ~63. Failed probes never advance lo so non-monotonic sets remain safe.
		hi := res.Best[i]
		parity := hi & 1
		for _, baseProbe := range []uint64{16, 256, 65536} {
			if *budgetHit || i >= len(res.Best) {
				break
			}
			p := baseProbe | parity
			if p >= res.Best[i] {
				break
			}
			cand := slices.Clone(res.Best)
			cand[i] = p
			if tryCand(cand) {
				improved = true
				if i >= len(res.Best) {
					break
				}
				hi = res.Best[i]
				break
			}
		}
		if *budgetHit || i >= len(res.Best) {
			break
		}

		// Binary search in (lo=0, hi=res.Best[i]).
		lo := uint64(0)
		hi = res.Best[i]
		for hi-lo > 1 && !*budgetHit {
			mid := lo + (hi-lo)/2
			if i >= len(res.Best) {
				break
			}
			cand := slices.Clone(res.Best)
			cand[i] = mid
			if tryCand(cand) {
				improved = true
				if i >= len(res.Best) {
					break
				}
				hi = res.Best[i]
				if hi <= lo {
					break
				}
			} else {
				lo = mid
			}
		}

		// Parity-preserving binary search (stride 2) for zigzag-encoded signed integers where
		// opposite-sign midpoints pass and stall standard binary search. Gate with a single
		// (v - 2) probe so already-minimal monotonic values pay at most 1 evaluation instead
		// of an extra O(log v) loop.
		if !*budgetHit && i < len(res.Best) && res.Best[i] >= 2 {
			probe := slices.Clone(res.Best)
			probe[i] = res.Best[i] - 2
			if tryCand(probe) {
				improved = true
				if i < len(res.Best) && res.Best[i] >= 2 {
					parity := res.Best[i] & 1
					if parity == 1 {
						cand := slices.Clone(res.Best)
						cand[i] = 1
						if tryCand(cand) {
							improved = true
							if i >= len(res.Best) {
								break
							}
						}
					}
					if !*budgetHit && i < len(res.Best) && res.Best[i] >= 2 && (res.Best[i]&1) == parity {
						loK := uint64(0)
						hiK := (res.Best[i] - parity) / 2
						for hiK-loK > 1 && !*budgetHit {
							midK := loK + (hiK-loK)/2
							if i >= len(res.Best) {
								break
							}
							cand := slices.Clone(res.Best)
							cand[i] = parity + midK*2
							if tryCand(cand) {
								improved = true
								if i >= len(res.Best) {
									break
								}
								if (res.Best[i] & 1) != parity {
									break
								}
								hiK = (res.Best[i] - parity) / 2
								if hiK <= loK {
									break
								}
							} else {
								loK = midK
							}
						}
					}
				}
			}
		}

		// Explicit v-1 neighbor check for non-monotonic failure sets.
		if !*budgetHit && i < len(res.Best) && res.Best[i] > 0 {
			cand := slices.Clone(res.Best)
			cand[i] = res.Best[i] - 1
			if tryCand(cand) {
				improved = true
			}
		}
	}
	return improved
}

type valueMaxKey struct {
	val uint64
	max uint64
}

// runEqualValueShrink lowers correlated choices that share (Value, Max) simultaneously
// using binary search, returning immediately upon adoption so the fixpoint loop refreshes
// BestChoices before continuing.
func runEqualValueShrink(res *ShrinkResult, tryCand func([]uint64) bool, budgetHit *bool) bool {
	if len(res.BestChoices) != len(res.Best) {
		return false
	}
	positions := make(map[valueMaxKey][]int)
	var order []valueMaxKey
	for i, c := range res.BestChoices {
		if c.Value == 0 {
			continue
		}
		k := valueMaxKey{val: c.Value, max: c.Max}
		if _, exists := positions[k]; !exists {
			order = append(order, k)
		}
		positions[k] = append(positions[k], i)
	}

	trySetAll := func(idxs []int, target uint64) bool {
		cand := slices.Clone(res.Best)
		for _, idx := range idxs {
			if idx >= len(cand) {
				return false
			}
			cand[idx] = target
		}
		return tryCand(cand)
	}

	shrinkGroup := func(idxs []int, v uint64) bool {
		if *budgetHit || v == 0 {
			return false
		}
		// Try 0 first.
		if trySetAll(idxs, 0) {
			return true
		}
		if *budgetHit {
			return false
		}
		// Binary search in (lo=0, hi=v).
		improved := false
		lo := uint64(0)
		hi := v
		for hi-lo > 1 && !*budgetHit {
			mid := lo + (hi-lo)/2
			if trySetAll(idxs, mid) {
				improved = true
				hi = mid
			} else {
				lo = mid
			}
		}
		// Explicit hi-1 neighbor check.
		if !*budgetHit && hi > 0 && trySetAll(idxs, hi-1) {
			improved = true
		}
		return improved
	}

	for _, k := range order {
		idxs := positions[k]
		if len(idxs) < 2 {
			continue
		}
		if shrinkGroup(idxs, k.val) {
			return true
		}
		if len(idxs) > 2 && len(idxs) <= 8 && !*budgetHit {
			for a := 0; a < len(idxs) && !*budgetHit; a++ {
				for b := a + 1; b < len(idxs) && !*budgetHit; b++ {
					if shrinkGroup([]int{idxs[a], idxs[b]}, k.val) {
						return true
					}
				}
			}
		}
	}
	return false
}

// tapeCache is a bounded, byte-capped, collision-safe set of evaluated choice sequences.
type tapeCache struct {
	buckets  map[uint64][][]uint64
	count    int
	bytes    int
	maxSize  int
	maxBytes int
}

func newTapeCache(maxSize, maxBytes int) *tapeCache {
	return &tapeCache{
		buckets:  make(map[uint64][][]uint64),
		maxSize:  maxSize,
		maxBytes: maxBytes,
	}
}

func hashTape(vals []uint64) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(vals)))
	_, _ = h.Write(buf[:])
	for _, v := range vals {
		binary.LittleEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	return h.Sum64()
}

func (c *tapeCache) has(vals []uint64) bool {
	h := hashTape(vals)
	for _, existing := range c.buckets[h] {
		if slices.Equal(existing, vals) {
			return true
		}
	}
	return false
}

func (c *tapeCache) add(vals []uint64) {
	entryBytes := len(vals)*8 + 24
	if c.count >= c.maxSize || c.bytes+entryBytes > c.maxBytes {
		return
	}
	h := hashTape(vals)
	for _, existing := range c.buckets[h] {
		if slices.Equal(existing, vals) {
			return
		}
	}
	c.buckets[h] = append(c.buckets[h], slices.Clone(vals))
	c.count++
	c.bytes += entryBytes
}
