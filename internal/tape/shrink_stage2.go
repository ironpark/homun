package tape

import (
	"slices"
)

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
