package ui

import (
	"fmt"
	"image/color"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

const (
	linSummaryH = 88.0
	linLegendH  = 32.0
	linHeaderH  = 40.0
	linTopH     = linLegendH + linHeaderH
	linLabelW   = 80.0
	linPadRight = 16.0
)

type barHit struct {
	opIdx int
	rect  ggui.Rect
}

// linCanvas renders a GPU-accelerated worker interval timeline for stateful.RunParallel histories.
type linCanvas struct {
	ggui.Interactive
	clock        *linearClock
	model        *model
	lin          *LinearizeTrace
	selectedOp   *ggui.StateValue[int]
	prefixStep   *ggui.StateValue[int]
	hoveredOp    int
	env          ggui.Env
	theme        theme.Theme
	rect         ggui.Rect
	hits         []barHit
	headerBottom float64
	prefixPos    map[int]int
	blockedSet   map[int]bool
}

func newLinCanvas(model *model, clock *linearClock) ggui.Widget {
	lin, selectedOp, prefixStep := model.doc.Linearize, model.SelectedOp, model.PrefixStep
	return ggui.Custom(func(m *ggui.Mount) *linCanvas {
		prefixPos := make(map[int]int, len(lin.BestPrefix))
		for step, opIdx := range lin.BestPrefix {
			prefixPos[opIdx] = step
		}
		blockedSet := make(map[int]bool, len(lin.Blocked))
		for _, b := range lin.Blocked {
			blockedSet[b.OpIdx] = true
		}
		l := &linCanvas{clock: clock, model: model,
			lin:        lin,
			selectedOp: selectedOp,
			prefixStep: prefixStep,
			hoveredOp:  -1,
			prefixPos:  prefixPos,
			blockedSet: blockedSet,
		}
		l.SetName(model.tr("Linearizability Timeline"))
		m.Handle(ggui.Handlers{
			Pointer:  l.pointer,
			Key:      l.key,
			Describe: l.Describe,
			Focus:    func(focused bool) { l.Focused, l.FocusVisible = focused, focused },
		})
		return l
	})
}

func (l *linCanvas) Layout(lc *ggui.Layout, c ggui.Constraints) ggui.Size {
	lc.Present()
	l.Sync()
	l.env = lc.Env()
	l.theme = theme.Of(l.env)
	h := linTopH + l.clock.workerY(l.clock.workers(), linTrackH) + linSummaryH
	if vp, ok := widget.ScrollViewportOf(l.env); ok && !vp.Horizontal {
		h = max(h, vp.Extent)
	}
	w := c.MaxW
	if math.IsInf(w, 0) || w <= 0 {
		w = 760
	}
	return c.Constrain(ggui.Sz(w, max(h, 260)))
}

func (l *linCanvas) hitAt(p ggui.Point) int {
	if p.Y < l.headerBottom {
		return -1
	}
	for _, v := range slices.Backward(l.hits) {
		if v.rect.Contains(p) {
			return v.opIdx
		}
	}
	return -1
}

func (l *linCanvas) pointer(u ggui.UI, ev ggui.PointerEvent) bool {
	handled := l.Pointer(ev, nil)
	op := l.hitAt(ev.Pos)
	if ev.Kind == ggui.PointerExit {
		op = -1
	}
	if op != l.hoveredOp {
		l.hoveredOp = op
		ggui.Invalidate(l.env)
	}
	if ev.Kind == ggui.PointerDown && op >= 0 {
		l.clock.pauseAt(u.Peek(l.clock.head))
		u.Set(l.selectedOp, op)
		return true
	}
	return handled
}

func (l *linCanvas) key(u ggui.UI, ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	switch ev.Key {
	case ggui.KeyHome:
		l.clock.seek(u, 0)
	case ggui.KeyEnd:
		l.clock.seek(u, 1)
	case ggui.KeyArrowLeft:
		l.clock.step(u, -1)
	case ggui.KeyArrowRight:
		l.clock.step(u, 1)
	default:
		return false
	}
	return true
}

func (l *linCanvas) Describe() ggui.SemanticsNode {
	return ggui.SemanticsNode{
		Role:    ggui.RoleList,
		Name:    l.SemanticName(),
		Actions: ggui.ActionFocus,
	}
}

func (l *linCanvas) Paint(pc *ggui.Paint) {
	dst, r := pc.Canvas(), pc.Rect()
	l.rect = r
	t := &l.theme
	selOp := pc.Get(l.selectedOp)
	stepLimit := pc.Get(l.prefixStep)
	head := pc.Get(l.clock.head)
	playing := pc.Get(l.clock.head.RunningSource())
	visible := func(op LinearizeOp) bool { return l.clock.fraction(op.Call) <= head }

	colEmerald, _, colAmber, colCrimson, colViolet, colSlate := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)

	// Keep the time axis visible when overlapping calls require scrolling.
	origin := r.Origin
	if bounds, ok := clipped.ClipBounds(); ok {
		origin.Y = max(origin.Y, bounds.Origin.Y)
	}
	l.headerBottom = origin.Y + linTopH
	// 1. Color legend strip.
	clipped.FillRect(ggui.Rct(origin, ggui.Sz(r.Size.W, linLegendH)), withAlpha(t.Muted, 175))
	clipped.StrokeLine(
		ggui.Pt(origin.X, origin.Y+linLegendH),
		ggui.Pt(origin.X+r.Size.W, origin.Y+linLegendH),
		1, withAlpha(t.Border, 160),
	)
	legend := []struct {
		label string
		col   color.Color
	}{
		{l.model.tr("BEST PREFIX [ok]"), colEmerald},
		{l.model.tr("BLOCKED [!]"), colCrimson},
		{l.model.tr("INCOMPLETE [?]"), colAmber},
		{l.model.tr("UNEXECUTED"), colSlate},
	}
	lx := origin.X + 16
	for _, it := range legend {
		clipped.FillRect(ggui.Rct(ggui.Pt(lx, origin.Y+10), ggui.Sz(10, 10)), it.col)
		clipped.DrawText(it.label, t.Mono.Font, 11, ggui.Pt(lx+15, origin.Y+10), t.MutedFg)
		lx += clipped.TextWidth(it.label, t.Mono.Font, 11) + 28
	}

	maxT := l.clock.end
	// Reserve a fixed right edge for the current time, clear of the legend.
	if r.Size.W-(lx-origin.X) >= 130 {
		at := time.Duration(head * float64(maxT))
		if maxT >= time.Millisecond {
			at = at.Round(time.Microsecond)
		}
		label := "+" + at.String()
		w := clipped.TextWidth(label, t.Mono.Font, 12)
		if x := origin.X + r.Size.W - w - 16; x >= lx {
			clipped.DrawText(label, t.Mono.Font, 12, ggui.Pt(x, origin.Y+9), colEmerald)
		}
	}
	plotX := origin.X + linLabelW
	plotW := max(r.Size.W-linLabelW-linPadRight, linMinPlotW)
	timeToX := func(d time.Duration) float64 {
		return plotX + l.clock.fraction(d)*plotW
	}

	// 2. Time axis header + vertical grid ticks.
	headY := origin.Y + linLegendH
	clipped.FillRect(ggui.Rct(ggui.Pt(origin.X, headY), ggui.Sz(r.Size.W, linHeaderH)), withAlpha(t.Muted, 95))
	clipped.StrokeLine(ggui.Pt(origin.X, origin.Y+linTopH), ggui.Pt(origin.X+r.Size.W, origin.Y+linTopH), 1, t.Border)
	clipped.DrawText(l.model.tr("WORKER"), t.Mono.Font, 11, ggui.Pt(origin.X+16, headY+14), t.MutedFg)

	ticks := max(2, min(5, int(plotW/118)))
	for i := 0; i <= ticks; i++ {
		frac := float64(i) / float64(ticks)
		tx := plotX + frac*plotW
		clipped.StrokeLine(ggui.Pt(tx, origin.Y+linTopH), ggui.Pt(tx, r.Origin.Y+r.Size.H-linSummaryH), 1, withAlpha(t.MutedFg, 48))
		td := time.Duration(frac * float64(maxT))
		lbl := fit(clipped, t, 11, "+"+td.String(), plotW/float64(ticks)*0.65)
		tw := clipped.TextWidth(lbl, t.Mono.Font, 11)
		lxTick := tx - tw/2
		if i == 0 {
			lxTick = tx + 2
		} else if i == ticks {
			lxTick = tx - tw
		}
		clipped.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(lxTick, headY+14), t.MutedFg)
	}

	clipped = clipped.Clip(ggui.Rct(ggui.Pt(r.Origin.X, l.headerBottom), ggui.Sz(r.Size.W, max(0, r.Origin.Y+r.Size.H-l.headerBottom))))
	focus := selOp
	if l.hoveredOp >= 0 && !playing {
		focus = l.hoveredOp
	}
	var (
		active    LinearizeOp
		hasActive bool
	)
	for _, o := range l.lin.Operations {
		if o.Idx == focus && visible(o) {
			active = o
			hasActive = true
			if !playing {
				clipped.FillRect(ggui.Rct(ggui.Pt(timeToX(o.Call), r.Origin.Y+linTopH), ggui.Sz(max(1, timeToX(o.Return)-timeToX(o.Call)), r.Size.H-linTopH-linSummaryH)), withAlpha(colViolet, 24))
			}
			break
		}
	}
	// 3. Worker lanes.
	workers := l.clock.workers()
	pitch := l.clock.pitch(r.Size.H - linTopH - linSummaryH)
	barH := min(40, pitch-6)
	for w := range workers {
		ly := r.Origin.Y + linTopH + l.clock.workerY(w, pitch)
		laneH := l.clock.workerY(w+1, pitch) - l.clock.workerY(w, pitch)
		if w%2 == 1 {
			clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X+1, ly), ggui.Sz(r.Size.W-2, laneH)), withAlpha(t.Muted, 48))
		}
		clipped.StrokeLine(ggui.Pt(r.Origin.X+1, ly+laneH), ggui.Pt(r.Origin.X+r.Size.W-1, ly+laneH), 1, withAlpha(t.MutedFg, 48))
		pillR := ggui.Rct(ggui.Pt(r.Origin.X+16, ly+laneH/2-12), ggui.Sz(42, 24))
		clipped.FillRect(pillR, t.Muted)
		clipped.StrokeRoundRect(pillR, 0, 1, t.Border)
		wLbl := fmt.Sprintf("W%d", w)
		tw := clipped.TextWidth(wLbl, t.Mono.Font, 11)
		clipped.DrawText(wLbl, t.Mono.Font, 11, ggui.Pt(pillR.Origin.X+(pillR.Size.W-tw)/2, pillR.Origin.Y+6), t.Fg)
	}

	prefixPos := l.prefixPos
	blockedSet := l.blockedSet

	// 4. Operation interval bars.
	l.hits = l.hits[:0]
	bounds, bounded := clipped.ClipBounds()
	for _, op := range l.lin.Operations {
		if !visible(op) || op.Worker < 0 || op.Worker >= workers {
			continue
		}
		x1 := timeToX(op.Call)
		x2 := max(x1+linMinBarW, timeToX(op.Return))
		cy := r.Origin.Y + linTopH + l.clock.center(op, pitch)
		barR := ggui.Rct(ggui.Pt(x1, cy-barH/2), ggui.Sz(x2-x1, barH))
		if bounded && (cy+barH/2 < bounds.Origin.Y || cy-barH/2-20 > bounds.Origin.Y+bounds.Size.H) {
			continue
		}
		l.hits = append(l.hits, barHit{opIdx: op.Idx, rect: barR})

		var fill, stroke, pillFill, textCol color.Color
		badge := ""
		if step, inPrefix := prefixPos[op.Idx]; inPrefix {
			badge = fmt.Sprintf("#%d", step)
			if step < stepLimit || head < 1 {
				fill = withAlpha(colEmerald, 46)
				stroke = colEmerald
				pillFill = colEmerald
				textCol = t.Fg
			} else {
				fill = withAlpha(colEmerald, 14)
				stroke = withAlpha(colEmerald, 95)
				pillFill = withAlpha(colEmerald, 90)
				textCol = t.MutedFg
			}
		} else if blockedSet[op.Idx] {
			badge = "!"
			fill = withAlpha(colCrimson, 52)
			stroke = colCrimson
			pillFill = colCrimson
			textCol = t.Fg
		} else if op.Incomplete {
			badge = "?"
			fill = withAlpha(colAmber, 44)
			stroke = colAmber
			pillFill = colAmber
			textCol = t.Fg
		} else {
			fill = withAlpha(colSlate, 30)
			stroke = withAlpha(colSlate, 160)
			textCol = t.MutedFg
		}

		clipped.FillRect(barR, fill)
		borderW := 1.4
		if playing {
			if head <= l.clock.fraction(op.Return) {
				borderW = 2.5
			}
		} else if hasActive && op.Idx == focus {
			borderW = 2.5
		} else if hasActive && overlaps(active, op) {
			borderW = 2
		}
		clipped.StrokeRoundRect(barR, 0, borderW, stroke)

		textStartX := barR.Origin.X + 8
		if badge != "" {
			tw := clipped.TextWidth(badge, t.Mono.Font, 11)
			bw := max(20, tw+10)
			if bw+16 <= barR.Size.W {
				bR := ggui.Rct(ggui.Pt(x1+8, cy-8), ggui.Sz(bw, 16))
				clipped.FillRect(bR, pillFill)
				clipped.DrawText(badge, t.Mono.Font, 11, ggui.Pt(bR.Origin.X+(bw-tw)/2, cy-5.5), t.Bg)
				textStartX = bR.Origin.X + bw + 8
			} else if tw+4 <= barR.Size.W {
				clipped.DrawText(badge, t.Mono.Font, 11, ggui.Pt(x1+(barR.Size.W-tw)/2, cy-5.5), stroke)
				textStartX = x2
			}
		}

		availW := max(barR.Origin.X+barR.Size.W-textStartX-8, 0)
		label := op.Label
		if clipped.TextWidth(label, t.Mono.Font, 11) > availW {
			label, _, _ = strings.Cut(label, " -> ")
			if clipped.TextWidth(label, t.Mono.Font, 11) > availW {
				if name, _, ok := strings.Cut(label, "("); ok {
					label = name + "…"
				}
			}
		}
		label = fit(clipped, t, 11, label, availW)
		clipped.DrawText(label, t.Mono.Font, 11, ggui.Pt(textStartX, cy-5.5), textCol)
		if !playing && hasActive && op.Idx != focus && !overlaps(active, op) {
			clipped.FillRect(barR, withAlpha(t.Card, 36))
		}
		if pitch >= 82 && !playing && hasActive && (op.Idx == focus || overlaps(active, op)) {
			desc := fmt.Sprintf("#%d  ·  %s", op.Idx, op.Return-op.Call)
			if op.Idx == focus {
				desc = "▶ " + desc
			}
			clipped.DrawText(fit(clipped, t, 11, desc, barR.Size.W), t.Mono.Font, 11, ggui.Pt(x1, barR.Origin.Y-20), colViolet)
		}
	}
	// Paint above all lanes so the playhead remains visible through overlaps.
	px := plotX + head*plotW
	top := l.headerBottom
	clipped.StrokeLine(ggui.Pt(px, top), ggui.Pt(px, r.Origin.Y+r.Size.H-linSummaryH), 1.8, withAlpha(colEmerald, 200))
	clipped.FillCircle(ggui.Pt(px, top), 3.5, colEmerald)
	if hasActive {
		y := r.Origin.Y + r.Size.H - linSummaryH
		clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, y), ggui.Sz(r.Size.W, linSummaryH)), withAlpha(t.Muted, 118))
		desc := fmt.Sprintf("W%d   /   OP #%d    ·    %s — %s", active.Worker, active.Idx, active.Call, active.Return)
		var peers strings.Builder
		for _, op := range l.lin.Operations {
			if visible(op) && op.Idx != focus && overlaps(active, op) {
				peers.WriteString(fmt.Sprintf("  #%d", op.Idx))
			}
		}
		if peers.String() != "" {
			desc += l.model.tr("       OVERLAPS") + peers.String()
		}
		clipped.DrawText(fit(clipped, t, 12, desc, r.Size.W-32), t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, y+22), colViolet)
		clipped.DrawText(fit(clipped, t, 14, active.Label, r.Size.W-32), t.Mono.Font, 14, ggui.Pt(r.Origin.X+16, y+50), t.Fg)
	}
	l.FocusRing(dst, r, 0, t.Ring)
}

func overlaps(a, b LinearizeOp) bool { return a.Call < b.Return && b.Call < a.Return }
