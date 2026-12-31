package linearize

import (
	"fmt"
	"strings"
)

// FormatTimeline renders a human-readable ASCII Gantt timeline of concurrent operations
// grouped by worker, showing exact logical [callSeq..returnSeq] intervals.
func FormatTimeline[M any](ops []Op[M]) string {
	return formatTimeline(ops, nil, nil)
}

// FormatTimelineWithResult renders the ASCII Gantt timeline annotated with the deepest
// valid linearization prefix ([ok #k]) and blocked eligible operations ([BLOCKED]) when
// res.Verdict == NonLinearizable.
func FormatTimelineWithResult[M any](ops []Op[M], res Result[M]) string {
	if res.Verdict != NonLinearizable {
		return formatTimeline(ops, nil, nil)
	}
	return formatTimeline(ops, res.BestPrefix, res.Blocked)
}

func formatTimeline[M any](ops []Op[M], bestPrefix []int, blocked []BlockedOp) string {
	if len(ops) == 0 {
		return "(empty history)"
	}

	prefixPos := make(map[int]int, len(bestPrefix))
	for i, opIdx := range bestPrefix {
		prefixPos[opIdx] = i + 1
	}
	blockedErr := make(map[int]string, len(blocked))
	for _, bo := range blocked {
		blockedErr[bo.OpIdx] = bo.Err
	}

	stats := computeHistoryStats(ops)
	minSeq, maxSeq := stats.minSeq, stats.maxSeq
	numCompleted := stats.completedCount
	workers := stats.workers

	const width = 48
	span := uint64(maxSeq) - uint64(minSeq)
	if span == 0 {
		span = 1
	}
	col := func(seq int64) int {
		delta := uint64(seq) - uint64(minSeq)
		if seq < minSeq {
			return 0
		}
		pos := int(float64(delta) * float64(width-1) / float64(span))
		if pos < 0 {
			return 0
		}
		if pos >= width {
			return width - 1
		}
		return pos
	}

	var b strings.Builder
	byWorker := groupOpsByWorker(ops, workers)
	for _, w := range workers {
		wIndices := byWorker[w]

		for _, idx := range wIndices {
			op := ops[idx]
			bar := make([]byte, width)
			for i := range bar {
				bar[i] = '.'
			}
			tag := ""
			if pos := prefixPos[idx]; pos > 0 {
				tag = fmt.Sprintf(" [ok #%d]", pos)
			} else if _, isBlocked := blockedErr[idx]; isBlocked {
				tag = " [BLOCKED]"
			}
			c0 := col(op.CallSeq)
			descOneLine := sanitizeASCIIInline(op.Desc)
			if op.Incomplete {
				bar[c0] = '['
				for i := c0 + 1; i < width; i++ {
					bar[i] = '~'
				}
				fmt.Fprintf(&b, "  W%d |%s| [%d..?] %s [INCOMPLETE]%s\n",
					w, string(bar), op.CallSeq, descOneLine, tag)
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
				fmt.Fprintf(&b, "  W%d |%s| [%d..%d] %s%s\n",
					w, string(bar), op.CallSeq, op.ReturnSeq, descOneLine, tag)
			}
		}
	}

	if len(bestPrefix) > 0 || len(blocked) > 0 {
		completedInPrefix := 0
		for _, opIdx := range bestPrefix {
			if opIdx >= 0 && opIdx < len(ops) && !ops[opIdx].Incomplete {
				completedInPrefix++
			}
		}
		fmt.Fprintf(&b, "  longest valid prefix (%d/%d completed ops):\n", completedInPrefix, numCompleted)
		if len(bestPrefix) == 0 {
			b.WriteString("    (none)\n")
		} else {
			for i, opIdx := range bestPrefix {
				if opIdx >= 0 && opIdx < len(ops) {
					fmt.Fprintf(&b, "    #%d W%d %s\n", i+1, ops[opIdx].Worker, sanitizeASCIIInline(ops[opIdx].Desc))
				}
			}
		}
		if len(blocked) > 0 {
			b.WriteString("  blocked next ops:\n")
			for _, bo := range blocked {
				if bo.OpIdx >= 0 && bo.OpIdx < len(ops) {
					fmt.Fprintf(&b, "    W%d %s -> %s\n", ops[bo.OpIdx].Worker, sanitizeASCIIInline(ops[bo.OpIdx].Desc), sanitizeASCIIInline(bo.Err))
				}
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func sanitizeASCIIInline(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r' && i+1 < len(s) && s[i+1] == '\n':
			b.WriteString(`\n`)
			i++
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
