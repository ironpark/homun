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
	// ShrinkConverged indicates a full pass over all defined neighborhoods produced no improvement
	// and the final counterexample reproduced on verification.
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

// Shrink minimizes an initial failing tape using a unified fixpoint shortlex shrinker:
//   - Pass 1: Sibling SpanElement chunk deletion (ddmin, including single-element deletion)
//   - Pass 2: Adjacent sibling SpanElement pair deletion (k=2)
//   - Pass 3: Choice value reduction (0, binary search, and explicit v-1 neighbor check)
//   - Pass 4: Simultaneous equal-(Value, Max) choice reduction with binary search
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

	// Outer Fixpoint Loop: run Passes 1..4 until a full pass makes zero progress.
	for !budgetHit {
		changed := false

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

		// Binary search in (lo=0, hi=res.Best[i]).
		lo := uint64(0)
		hi := res.Best[i]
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
