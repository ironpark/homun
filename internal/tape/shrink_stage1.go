package tape

import (
	"slices"
)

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

// runSpanDDMin runs span-first coarse deletion (full group -> 0 elements) followed by
// ddmin chunk deletion over each sibling SpanElement group.
// Independent chunk candidates at each granularity n are evaluated via tryBatch
// (speculatively in parallel when Workers > 1, committed strictly in index order).
func runSpanDDMin(res *ShrinkResult, tryBatch batchTryFunc, budgetHit *bool) bool {
	anyReduced := false
	for !*budgetHit {
		groups := collectSiblingElementGroups(res.BestSpans, len(res.Best))
		reducedThisPass := false
		for _, grp := range groups {
			m := len(grp)
			if m == 0 {
				continue
			}
			// Span-first coarse pass: try deleting the entire group in 1 evaluation
			// before bisecting (handles both m == 1 and irrelevant multi-element slices).
			if fullCand := deleteRanges(res.Best, grp); fullCand != nil {
				if tryBatch([][]uint64{fullCand}) {
					anyReduced = true
					reducedThisPass = true
					break
				}
				if *budgetHit {
					return anyReduced
				}
			}
			if m == 1 {
				continue
			}

			n := 2
			for !*budgetHit {
				chunkSize := (m + n - 1) / n
				cands := make([][]uint64, 0, n)
				for start := 0; start < m; start += chunkSize {
					end := min(start+chunkSize, m)
					if cand := deleteRanges(res.Best, grp[start:end]); cand != nil {
						cands = append(cands, cand)
					}
				}
				if tryBatch(cands) {
					anyReduced = true
					reducedThisPass = true
					break
				}
				if *budgetHit {
					return anyReduced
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

func runSpanPairwise(res *ShrinkResult, tryBatch batchTryFunc, budgetHit *bool) bool {
	groups := collectSiblingElementGroups(res.BestSpans, len(res.Best))
	for _, grp := range groups {
		if len(grp) < 2 {
			continue
		}
		cands := make([][]uint64, 0, len(grp)-1)
		for i := 0; i+2 <= len(grp); i++ {
			if cand := deleteRanges(res.Best, grp[i:i+2]); cand != nil {
				cands = append(cands, cand)
			}
		}
		if tryBatch(cands) {
			return true
		}
		if *budgetHit {
			return false
		}
	}
	return false
}

// runSpanUnwrap replaces an outer SpanNode with a strictly nested descendant SpanNode
// sharing the same tag (e.g., collapsing [{"a": 500}] -> 500 in one step).
// Uses Span.Parent chains to avoid O(N^2) pairwise scans and enforces tight per-outer (8)
// and per-pass (64) candidate caps so large trees cannot exhaust MaxCandidates.
func runSpanUnwrap(res *ShrinkResult, tryBatch batchTryFunc, budgetHit *bool) bool {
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

	cands := make([][]uint64, 0, min(maxPerPass, len(outerOrder)*maxPerOuter))
	for _, outerIdx := range outerOrder {
		if len(cands) >= maxPerPass {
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
			if len(cands) >= maxPerPass {
				break
			}
			inner := spans[innerIdx]
			innerLen := inner.End - inner.Start
			newLen := tapeLen - (outer.End - outer.Start) + innerLen
			cand := make([]uint64, 0, newLen)
			cand = append(cand, res.Best[:outer.Start]...)
			cand = append(cand, res.Best[inner.Start:inner.End]...)
			cand = append(cand, res.Best[outer.End:]...)
			cands = append(cands, cand)
		}
	}
	return tryBatch(cands)
}

func runShrinkHints(res *ShrinkResult, hints []ShrinkHint, tryBatch batchTryFunc, budgetHit *bool) bool {
	if len(hints) == 0 {
		return false
	}
	tapeLen := len(res.Best)
	cands := make([][]uint64, 0, len(hints))
	for _, h := range hints {
		if h.Start < 0 || h.End > tapeLen || h.Start >= h.End || len(h.Cand) == 0 {
			continue
		}
		cand := make([]uint64, 0, tapeLen-(h.End-h.Start)+len(h.Cand))
		cand = append(cand, res.Best[:h.Start]...)
		cand = append(cand, h.Cand...)
		cand = append(cand, res.Best[h.End:]...)
		cands = append(cands, cand)
	}
	return tryBatch(cands)
}

func runValueShrink(res *ShrinkResult, tryCand func([]uint64) bool, tryBatch batchTryFunc, budgetHit *bool) bool {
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
		// evals instead of ~63. Batched via tryBatch when Workers > 1 so all 3 probes run
		// concurrently while committing strictly in ascending order [16, 256, 65536].
		hi := res.Best[i]
		parity := hi & 1
		var expProbes [][]uint64
		for _, baseProbe := range []uint64{16, 256, 65536} {
			p := baseProbe | parity
			if p >= hi {
				break
			}
			pc := slices.Clone(res.Best)
			pc[i] = p
			expProbes = append(expProbes, pc)
		}
		if len(expProbes) > 0 && tryBatch(expProbes) {
			improved = true
			if i >= len(res.Best) {
				break
			}
			hi = res.Best[i]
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
func runEqualValueShrink(res *ShrinkResult, tryCand func([]uint64) bool, _ batchTryFunc, budgetHit *bool) bool {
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
