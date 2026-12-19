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
	linLaneH    = 126.0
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
	model      *model
	lin        *LinearizeTrace
	selectedOp *ggui.StateValue[int]
	prefixStep *ggui.StateValue[int]
	hoveredOp  int
	env        ggui.Env
	theme      theme.Theme
	rect       ggui.Rect
	hits       []barHit
	prefixPos  map[int]int
	blockedSet map[int]bool
}

func newLinCanvas(model *model) ggui.Widget {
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
		l := &linCanvas{model: model,
			lin:        lin,
			selectedOp: selectedOp,
			prefixStep: prefixStep,
			hoveredOp:  -1,
			prefixPos:  prefixPos,
			blockedSet: blockedSet,
		}
		l.SetName("Linearizability Timeline")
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
	workers := max(l.lin.Workers, 1)
	h := linTopH + float64(workers)*linLaneH + linSummaryH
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
		u.Set(l.selectedOp, op)
		return true
	}
	return handled
}

func (l *linCanvas) key(u ggui.UI, ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	step := u.Peek(l.prefixStep)
	maxStep := len(l.lin.BestPrefix)
	switch ev.Key {
	case ggui.KeyHome:
		l.model.setPrefixStep(u, 0)
		return true
	case ggui.KeyEnd:
		l.model.setPrefixStep(u, maxStep)
		return true
	case ggui.KeyArrowLeft:
		if step > 0 {
			l.model.setPrefixStep(u, step-1)
		}
		return true
	case ggui.KeyArrowRight:
		if step < maxStep {
			l.model.setPrefixStep(u, step+1)
		}
		return true
	}
	return false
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

	colEmerald, _, colAmber, colCrimson, colViolet, colSlate := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)

	// 1. Color legend strip.
	clipped.FillRect(ggui.Rct(r.Origin, ggui.Sz(r.Size.W, linLegendH)), withAlpha(t.Muted, 175))
	clipped.StrokeLine(
		ggui.Pt(r.Origin.X, r.Origin.Y+linLegendH),
		ggui.Pt(r.Origin.X+r.Size.W, r.Origin.Y+linLegendH),
		1, withAlpha(t.Border, 160),
	)
	legend := []struct {
		label string
		col   color.Color
	}{
		{"BEST PREFIX [ok]", colEmerald},
		{"BLOCKED [!]", colCrimson},
		{"INCOMPLETE [?]", colAmber},
		{"UNEXECUTED", colSlate},
	}
	lx := r.Origin.X + 16
	for _, it := range legend {
		clipped.FillRoundRect(ggui.Rct(ggui.Pt(lx, r.Origin.Y+10), ggui.Sz(10, 10)), 3, it.col)
		clipped.DrawText(it.label, t.Mono.Font, 11, ggui.Pt(lx+15, r.Origin.Y+10), t.MutedFg)
		lx += clipped.TextWidth(it.label, t.Mono.Font, 11) + 28
	}

	// Time range calculation.
	var maxT time.Duration
	for _, op := range l.lin.Operations {
		if op.Return > maxT {
			maxT = op.Return
		}
		if op.Call > maxT {
			maxT = op.Call
		}
	}
	if maxT <= 0 {
		maxT = time.Millisecond
	}

	plotX := r.Origin.X + linLabelW
	plotW := max(r.Size.W-linLabelW-linPadRight, 100)
	timeToX := func(d time.Duration) float64 {
		return plotX + (float64(d)/float64(maxT))*plotW
	}

	// 2. Time axis header + vertical grid ticks.
	headY := r.Origin.Y + linLegendH
	clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, headY), ggui.Sz(r.Size.W, linHeaderH)), withAlpha(t.Muted, 95))
	clipped.StrokeLine(ggui.Pt(r.Origin.X, r.Origin.Y+linTopH), ggui.Pt(r.Origin.X+r.Size.W, r.Origin.Y+linTopH), 1, t.Border)
	clipped.DrawText("WORKER", t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, headY+14), t.MutedFg)

	ticks := max(2, min(5, int(plotW/118)))
	for i := 0; i <= ticks; i++ {
		frac := float64(i) / float64(ticks)
		tx := plotX + frac*plotW
		clipped.StrokeLine(ggui.Pt(tx, r.Origin.Y+linTopH), ggui.Pt(tx, r.Origin.Y+r.Size.H-linSummaryH), 1, withAlpha(t.MutedFg, 48))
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

	focus := selOp
	if l.hoveredOp >= 0 {
		focus = l.hoveredOp
	}
	var (
		active    LinearizeOp
		hasActive bool
	)
	for _, o := range l.lin.Operations {
		if o.Idx == focus {
			active = o
			hasActive = true
			clipped.FillRect(ggui.Rct(ggui.Pt(timeToX(o.Call), r.Origin.Y+linTopH), ggui.Sz(max(1, timeToX(o.Return)-timeToX(o.Call)), r.Size.H-linTopH-linSummaryH)), withAlpha(colViolet, 24))
			break
		}
	}
	// 3. Worker lanes.
	workers := max(l.lin.Workers, 1)
	laneH := (r.Size.H - linTopH - linSummaryH) / float64(workers)
	for w := range workers {
		ly := r.Origin.Y + linTopH + float64(w)*laneH
		if w%2 == 1 {
			clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X+1, ly), ggui.Sz(r.Size.W-2, laneH)), withAlpha(t.Muted, 48))
		}
		clipped.StrokeLine(ggui.Pt(r.Origin.X+1, ly+laneH), ggui.Pt(r.Origin.X+r.Size.W-1, ly+laneH), 1, withAlpha(t.MutedFg, 48))
		pillR := ggui.Rct(ggui.Pt(r.Origin.X+16, ly+laneH/2-12), ggui.Sz(42, 24))
		clipped.FillRoundRect(pillR, 6, t.Muted)
		clipped.StrokeRoundRect(pillR, 6, 1, t.Border)
		wLbl := fmt.Sprintf("W%d", w)
		tw := clipped.TextWidth(wLbl, t.Mono.Font, 11)
		clipped.DrawText(wLbl, t.Mono.Font, 11, ggui.Pt(pillR.Origin.X+(pillR.Size.W-tw)/2, pillR.Origin.Y+6), t.Fg)
	}

	prefixPos := l.prefixPos
	blockedSet := l.blockedSet

	// Draw vertical playback sweep line at the current BestPrefix step's return time.
	if stepLimit > 0 && stepLimit <= len(l.lin.BestPrefix) {
		activeOpIdx := l.lin.BestPrefix[stepLimit-1]
		for _, op := range l.lin.Operations {
			if op.Idx == activeOpIdx {
				px := timeToX(op.Return)
				clipped.StrokeLine(
					ggui.Pt(px, r.Origin.Y+linTopH),
					ggui.Pt(px, r.Origin.Y+r.Size.H-linSummaryH),
					1.8, withAlpha(colEmerald, 190),
				)
				clipped.FillCircle(ggui.Pt(px, r.Origin.Y+linTopH), 3.5, colEmerald)
				break
			}
		}
	}

	// 4. Operation interval bars.
	l.hits = l.hits[:0]
	for _, op := range l.lin.Operations {
		if op.Worker < 0 || op.Worker >= workers {
			continue
		}
		x1 := timeToX(op.Call)
		x2 := timeToX(op.Return)
		if x2-x1 < 4 {
			x2 = x1 + 4
		}
		ly := r.Origin.Y + linTopH + float64(op.Worker)*laneH
		barR := ggui.Rct(ggui.Pt(x1, ly+laneH/2-20), ggui.Sz(x2-x1, 40))
		l.hits = append(l.hits, barHit{opIdx: op.Idx, rect: barR})

		var fill, stroke, pillFill, textCol color.Color
		badge := ""
		if step, inPrefix := prefixPos[op.Idx]; inPrefix {
			badge = fmt.Sprintf("#%d", step)
			if step < stepLimit {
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

		clipped.FillRoundRect(barR, 8, fill)
		borderW := 1.4
		if hasActive && op.Idx == focus {
			borderW = 2.5
		} else if hasActive && overlaps(active, op) {
			borderW = 2
		}
		clipped.StrokeRoundRect(barR, 8, borderW, stroke)

		textStartX := barR.Origin.X + 8
		if badge != "" && barR.Size.W >= max(40, clipped.TextWidth(badge, t.Mono.Font, 11)+22) {
			bw := max(20.0, clipped.TextWidth(badge, t.Mono.Font, 11)+10)
			bR := ggui.Rct(ggui.Pt(barR.Origin.X+8, barR.Origin.Y+10), ggui.Sz(bw, 20))
			clipped.FillRoundRect(bR, 5, pillFill)
			pillFg := t.Bg
			btw := clipped.TextWidth(badge, t.Mono.Font, 11)
			clipped.DrawText(badge, t.Mono.Font, 11, ggui.Pt(bR.Origin.X+(bw-btw)/2, bR.Origin.Y+5), pillFg)
			textStartX = bR.Origin.X + bw + 8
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
		clipped.DrawText(label, t.Mono.Font, 11, ggui.Pt(textStartX, barR.Origin.Y+13), textCol)
		if hasActive && op.Idx != focus && !overlaps(active, op) {
			clipped.FillRoundRect(barR, 8, withAlpha(t.Card, 36))
		}
		if hasActive && (op.Idx == focus || overlaps(active, op)) {
			desc := fmt.Sprintf("#%d  ·  %s", op.Idx, op.Return-op.Call)
			if op.Idx == focus {
				desc = "▶ " + desc
			}
			clipped.DrawText(fit(clipped, t, 11, desc, barR.Size.W), t.Mono.Font, 11, ggui.Pt(x1, barR.Origin.Y-20), colViolet)
		}
	}
	if hasActive {
		y := r.Origin.Y + r.Size.H - linSummaryH
		clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, y), ggui.Sz(r.Size.W, linSummaryH)), withAlpha(t.Muted, 118))
		desc := fmt.Sprintf("W%d   /   OP #%d    ·    %s — %s", active.Worker, active.Idx, active.Call, active.Return)
		var peers strings.Builder
		for _, op := range l.lin.Operations {
			if op.Idx != focus && overlaps(active, op) {
				peers.WriteString(fmt.Sprintf("  #%d", op.Idx))
			}
		}
		if peers.String() != "" {
			desc += "       OVERLAPS" + peers.String()
		}
		clipped.DrawText(fit(clipped, t, 12, desc, r.Size.W-32), t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, y+22), colViolet)
		clipped.DrawText(fit(clipped, t, 14, active.Label, r.Size.W-32), t.Mono.Font, 14, ggui.Pt(r.Origin.X+16, y+50), t.Fg)
	}
	l.FocusRing(dst, r, 0, t.Ring)
}

func overlaps(a, b LinearizeOp) bool { return a.Call < b.Return && b.Call < a.Return }
