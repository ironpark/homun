package linearize

import (
	"fmt"
	"slices"
	"strings"
)

// FormatTimeline renders a human-readable ASCII Gantt timeline of concurrent operations
// grouped by worker, showing exact logical [callSeq..returnSeq] intervals.
func FormatTimeline[M any](ops []Op[M]) string {
	if len(ops) == 0 {
		return "(empty history)"
	}

	minSeq := ops[0].CallSeq
	maxSeq := ops[0].ReturnSeq
	workerSet := make(map[int]struct{})
	for _, op := range ops {
		if op.CallSeq < minSeq {
			minSeq = op.CallSeq
		}
		end := op.ReturnSeq
		if op.Incomplete || end < op.CallSeq {
			end = op.CallSeq
		}
		if end > maxSeq {
			maxSeq = end
		}
		workerSet[op.Worker] = struct{}{}
	}

	workers := make([]int, 0, len(workerSet))
	for w := range workerSet {
		workers = append(workers, w)
	}
	slices.Sort(workers)

	const width = 48
	span := maxSeq - minSeq
	if span <= 0 {
		span = 1
	}
	col := func(seq int64) int {
		pos := int(((seq - minSeq) * (width - 1)) / span)
		if pos < 0 {
			return 0
		}
		if pos >= width {
			return width - 1
		}
		return pos
	}

	var b strings.Builder
	for _, w := range workers {
		var wOps []Op[M]
		for _, op := range ops {
			if op.Worker == w {
				wOps = append(wOps, op)
			}
		}
		slices.SortFunc(wOps, func(a, b Op[M]) int {
			if a.CallSeq < b.CallSeq {
				return -1
			}
			if a.CallSeq > b.CallSeq {
				return 1
			}
			return a.ID - b.ID
		})

		for _, op := range wOps {
			bar := make([]byte, width)
			for i := range bar {
				bar[i] = '.'
			}
			c0 := col(op.CallSeq)
			if op.Incomplete {
				bar[c0] = '['
				for i := c0 + 1; i < width; i++ {
					bar[i] = '~'
				}
				fmt.Fprintf(&b, "  W%d |%s| [%d..?] %s [INCOMPLETE]\n",
					w, string(bar), op.CallSeq, op.Desc)
			} else {
				c1 := col(op.ReturnSeq)
				if c1 <= c0 {
					bar[c0] = '*'
				} else {
					bar[c0] = '['
					for i := c0 + 1; i < c1; i++ {
						bar[i] = '='
					}
					bar[c1] = ']'
				}
				fmt.Fprintf(&b, "  W%d |%s| [%d..%d] %s\n",
					w, string(bar), op.CallSeq, op.ReturnSeq, op.Desc)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
