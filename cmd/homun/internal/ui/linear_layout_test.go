package ui

import (
	"maps"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestLinearLayoutPartitionsCompleteHistory(t *testing.T) {
	// Non-contiguous IDs, unsorted calls, a nested interval, a same-time
	// pair and two very short calls that would share display pixels.
	lin := &LinearizeTrace{Workers: 3, Operations: []LinearizeOp{
		{Idx: 41, Worker: 0, Call: 200, Return: 300},
		{Idx: 32, Worker: 0, Call: 100, Return: 150},
		{Idx: 12, Worker: 0, Call: 0, Return: 500},
		{Idx: 45, Worker: 0, Call: 100, Return: 100, Incomplete: true},
		{Idx: 23, Worker: 2, Call: 1, Return: 2},
		{Idx: 24, Worker: 2, Call: 3, Return: 4},
	}}
	l := layoutLinear(lin)
	if !slices.Equal(l.first, []int{0, 3, 4, 6}) {
		t.Fatalf("worker tracks %v", l.first)
	}
	for _, a := range lin.Operations {
		for _, b := range lin.Operations {
			if a.Idx == b.Idx || a.Worker != b.Worker || l.track[a.Idx] != l.track[b.Idx] || a.Call > b.Call {
				continue
			}
			if max(l.fraction(a.Call)*linMinPlotW+linMinBarW, l.fraction(a.Return)*linMinPlotW)+linGap > l.fraction(b.Call)*linMinPlotW {
				t.Fatalf("overlapping operations %d and %d share track", a.Idx, b.Idx)
			}
		}
	}
	slices.Reverse(lin.Operations)
	if rev := layoutLinear(lin); !maps.Equal(rev.track, l.track) {
		t.Fatalf("input order changed layout: %v vs %v", rev.track, l.track)
	}
}

func TestLinearLayoutOverlappingHitTargets(t *testing.T) {
	lin := &LinearizeTrace{Workers: 2, Operations: []LinearizeOp{
		{Idx: 15, Worker: 0, Call: 1, Return: 5},
		{Idx: 9, Worker: 0, Call: 0, Return: 8},
		{Idx: 8, Worker: 0, Call: 1, Return: 4},
		{Idx: 5, Worker: 1, Call: 0, Return: 6},
	}}
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(&Document{Linearize: lin})
		return theme.Provide(appTheme(m), buildView(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()
	node, ok := p.Find("Linearizability Timeline")
	if !ok {
		t.Fatal("missing timeline")
	}
	// Click at the same time coordinate on each of the four stacked rows.
	pitch := m.linear.pitch(node.Rect.Size.H - linTopH - linSummaryH)
	x := node.Rect.Origin.X + linLabelW + (node.Rect.Size.W-linLabelW-linPadRight)/3
	for row, id := range []int{9, 8, 15, 5} {
		y := node.Rect.Origin.Y + linTopH + linWorkerPad + (float64(row)+.5)*pitch
		if row == 3 {
			y += 2 * linWorkerPad
		}
		p.Click(ggui.Pt(x, y))
		if got := p.Read(m.SelectedOp); got != id {
			t.Fatalf("row %d selected %d, want %d", row, got, id)
		}
	}
}

func TestLinearLayoutScrollToBlockedOp(t *testing.T) {
	lin := &LinearizeTrace{Workers: 2, Blocked: []BlockedOp{{OpIdx: 40}}}
	for i := 0; i <= 40; i++ {
		lin.Operations = append(lin.Operations, LinearizeOp{Idx: i, Worker: i / 40, Call: 0, Return: 10})
	}
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(&Document{Linearize: lin})
		return theme.Provide(appTheme(m), buildView(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()
	p.Tap("Blocked #40")
	p.Frame()
	if p.Read(m.OpOffset) < 700 || p.Read(m.SelectedOp) != 40 {
		t.Fatalf("blocked jump selected %d at %f", p.Read(m.SelectedOp), p.Read(m.OpOffset))
	}
}
