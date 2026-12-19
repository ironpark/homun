package ui

import (
	"cmp"
	"slices"
	"time"

	"github.com/ironpark/homun/cmd/homun/internal/collections"
)

// Pack the complete history once. Neither playback nor resizing the inspector
// should move an operation to a different row. Reserve space for short calls
// even at the narrowest plot width.
const (
	linMinPlotW  = 320.0
	linMinBarW   = 5.0
	linGap       = 3.0
	linTrackH    = 31.0
	linWorkerPad = 6.0
)

type linearLayout struct {
	end   time.Duration
	first []int       // first track per worker, followed by the total track count
	track map[int]int // operation ID to track within the worker
}

type trackEnd struct {
	right float64
	row   int
}

func layoutLinear(lin *LinearizeTrace) *linearLayout {
	workers := min(max(lin.Workers, 1), maxLinearizeWorkers)
	l := &linearLayout{first: make([]int, workers+1), track: make(map[int]int, len(lin.Operations))}
	order := make([]int, 0, len(lin.Operations))
	for i, op := range lin.Operations {
		l.end = max(l.end, op.Call, op.Return)
		if op.Worker >= 0 && op.Worker < workers {
			order = append(order, i)
		}
	}
	if l.end <= 0 {
		l.end = time.Millisecond
	}
	slices.SortFunc(order, func(i, j int) int {
		a, b := lin.Operations[i], lin.Operations[j]
		return cmp.Or(cmp.Compare(a.Worker, b.Worker), cmp.Compare(a.Call, b.Call), cmp.Compare(a.Idx, b.Idx))
	})
	busy := collections.NewHeap(func(a, b trackEnd) bool {
		return a.right < b.right || a.right == b.right && a.row < b.row
	})
	for w := range workers {
		busy.Reset()
		for len(order) > 0 && lin.Operations[order[0]].Worker == w {
			op := lin.Operations[order[0]]
			order = order[1:]
			left := l.fraction(op.Call) * linMinPlotW
			right := max(left+linMinBarW, l.fraction(op.Return)*linMinPlotW)
			// The earliest finishing track is free, or every track is busy.
			row := busy.Len()
			if top, ok := busy.Peek(); ok && top.right+linGap <= left {
				row = top.row
				busy.ReplaceTop(trackEnd{right: right, row: row})
			} else {
				busy.Push(trackEnd{right: right, row: row})
			}
			l.track[op.Idx] = row
		}
		l.first[w+1] = l.first[w] + max(1, busy.Len())
	}
	return l
}

func (l *linearLayout) fraction(t time.Duration) float64 {
	return float64(t) / float64(l.end)
}

func (l *linearLayout) workers() int { return len(l.first) - 1 }

func (l *linearLayout) workerY(w int, pitch float64) float64 {
	return float64(l.first[w])*pitch + float64(w)*2*linWorkerPad
}

func (l *linearLayout) pitch(height float64) float64 {
	n := l.workers()
	return max(linTrackH, (height-float64(n)*2*linWorkerPad)/float64(l.first[n]))
}

func (l *linearLayout) center(op LinearizeOp, pitch float64) float64 {
	return l.workerY(op.Worker, pitch) + linWorkerPad + (float64(l.track[op.Idx])+.5)*pitch
}

// When the tracks fill less than the viewport, the scroll view clamps to zero.
func (l *linearLayout) offset(op LinearizeOp) float64 {
	if op.Worker < 0 || op.Worker >= l.workers() {
		return 0
	}
	return max(0, l.center(op, linTrackH)-2*linTrackH)
}
