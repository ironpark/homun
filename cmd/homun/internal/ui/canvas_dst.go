package ui

import (
	"fmt"
	"image/color"
	"maps"
	"math"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

const (
	dstLegendH = 32.0
	dstHeaderH = 40.0
	dstTopH    = dstLegendH + dstHeaderH
	dstRowH    = 35.0
	dstTimeW   = 152.0
	dstPadX    = 20.0
)

// dstCanvas renders a GPU-accelerated swimlane sequence diagram for sim.Network traces.
type dstCanvas struct {
	ggui.Interactive
	model     *model
	dst       *DSTTrace
	indices   ggui.Source[[]int]
	selected  *ggui.StateValue[int]
	hovered   int
	env       ggui.Env
	theme     theme.Theme
	rect      ggui.Rect
	rows      []int
	crashedAt []map[string]bool
}

func newDSTCanvas(model *model) ggui.Widget {
	dst, visibleIndices, selected := model.doc.DST, model.VisibleDSTIndices, model.SelectedEvent
	return ggui.Custom(func(m *ggui.Mount) *dstCanvas {
		d := &dstCanvas{model: model,
			dst:      dst,
			indices:  visibleIndices,
			selected: selected,
			hovered:  -1,
		}
		// Trace data is immutable. Share snapshots between lifecycle transitions.
		down := map[string]bool{}
		for _, ev := range dst.Events {
			if ev.Kind == "CRASH" || ev.Kind == "RESTART" {
				down = maps.Clone(down)
				if ev.Kind == "CRASH" {
					down[ev.From] = true
				} else {
					delete(down, ev.From)
				}
			}
			d.crashedAt = append(d.crashedAt, down)
		}
		d.SetName("DST Sequence Diagram")
		m.Handle(ggui.Handlers{
			Pointer:  d.pointer,
			Key:      d.key,
			Describe: d.Describe,
			Focus:    func(focused bool) { d.Focused, d.FocusVisible = focused, focused },
		})
		return d
	})
}

func (d *dstCanvas) Layout(lc *ggui.Layout, c ggui.Constraints) ggui.Size {
	lc.Present()
	d.Sync()
	d.env = lc.Env()
	d.theme = theme.Of(d.env)
	d.rows = lc.Get(d.indices)
	h := dstTopH + float64(max(len(d.rows), 1))*dstRowH + 6
	w := c.MaxW
	if math.IsInf(w, 0) || w <= 0 {
		w = 760
	}
	return c.Constrain(ggui.Sz(w, max(h, 280)))
}

func (d *dstCanvas) nodeX(r ggui.Rect, idx int) float64 {
	n := len(d.dst.Nodes)
	if n <= 1 {
		return r.Origin.X + dstTimeW + (r.Size.W-dstTimeW)/2
	}
	usable := r.Size.W - dstTimeW - dstPadX*2 - 76
	if usable < 140 {
		usable = 140
	}
	step := usable / float64(n-1)
	return r.Origin.X + dstTimeW + dstPadX + 38 + float64(idx)*step
}

func (d *dstCanvas) nodeIndex(id string) int {
	for i, n := range d.dst.Nodes {
		if n == id {
			return i
		}
	}
	return -1
}

func (d *dstCanvas) rowAtY(y float64) int {
	rel := y - (d.rect.Origin.Y + dstTopH)
	if rel < 0 {
		return -1
	}
	idx := int(rel / dstRowH)
	if idx < 0 || idx >= len(d.rows) {
		return -1
	}
	return idx
}

func (d *dstCanvas) pointer(u ggui.UI, ev ggui.PointerEvent) bool {
	handled := d.Pointer(ev, nil)
	row := d.rowAtY(ev.Pos.Y)
	if ev.Kind == ggui.PointerExit {
		row = -1
	}
	if row != d.hovered {
		d.hovered = row
		ggui.Invalidate(d.env)
	}
	if ev.Kind == ggui.PointerDown && row >= 0 && row < len(d.rows) {
		u.Set(d.selected, d.rows[row])
		return true
	}
	return handled
}

func (d *dstCanvas) key(u ggui.UI, ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress || len(d.rows) == 0 {
		return false
	}
	switch ev.Key {
	case ggui.KeyHome:
		d.model.moveEvent(u, -len(d.rows))
	case ggui.KeyEnd:
		d.model.moveEvent(u, len(d.rows))
	case ggui.KeyArrowUp:
		d.model.moveEvent(u, -1)
	case ggui.KeyArrowDown:
		d.model.moveEvent(u, 1)
	default:
		return false
	}
	return true
}
func (d *dstCanvas) Describe() ggui.SemanticsNode {
	return ggui.SemanticsNode{
		Role:    ggui.RoleList,
		Name:    d.SemanticName(),
		Actions: ggui.ActionFocus,
	}
}

func (d *dstCanvas) Paint(pc *ggui.Paint) {
	dst, r := pc.Canvas(), pc.Rect()
	d.rect = r
	t := &d.theme
	rows := pc.Get(d.indices)
	selectedOrig := pc.Get(d.selected)

	colEmerald, _, _, colCrimson, colViolet, _ := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)
	st := d.dst.Stats
	summary := fmt.Sprintf("EVENTS  %d      SENT  %d      DELIVERED  %d      DROPPED  %d      CUTS  %d      CRASHES  %d", len(rows), st.Sent, st.Delivered, st.Dropped+st.DroppedCut+st.DroppedCrashed+st.DroppedFull, st.Cuts, st.Crashes)
	clipped.FillRect(ggui.Rct(r.Origin, ggui.Sz(r.Size.W, dstLegendH)), withAlpha(t.Muted, 175))
	clipped.DrawText(summary, t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, r.Origin.Y+10), t.MutedFg)
	// 2. Node swimlane header strip.
	headY := r.Origin.Y + dstLegendH
	clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, headY), ggui.Sz(r.Size.W, dstHeaderH)), withAlpha(t.Muted, 95))
	clipped.StrokeLine(
		ggui.Pt(r.Origin.X, r.Origin.Y+dstTopH),
		ggui.Pt(r.Origin.X+r.Size.W, r.Origin.Y+dstTopH),
		1, t.Border,
	)
	clipped.DrawText("STEP / TIME", t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, headY+14), t.MutedFg)

	crashedAt := d.crashedAt
	selectedCrashed := map[string]bool{}
	if selectedOrig >= 0 && selectedOrig < len(crashedAt) {
		selectedCrashed = crashedAt[selectedOrig]
	}

	// Node pills + lifelines.
	for i, node := range d.dst.Nodes {
		x := d.nodeX(r, i)
		clipped.StrokeLine(
			ggui.Pt(x, r.Origin.Y+dstTopH),
			ggui.Pt(x, r.Origin.Y+r.Size.H-8),
			1.5, withAlpha(t.MutedFg, 90),
		)
		label := fit(clipped, t, 12, node, min(76, (r.Size.W-dstTimeW)/float64(len(d.dst.Nodes))-36))
		tw := clipped.TextWidth(label, t.Mono.Font, 12)
		pillW := max(52.0, tw+32)
		pillR := ggui.Rct(ggui.Pt(x-pillW/2, headY+7), ggui.Sz(pillW, 26))
		isDown := selectedCrashed[node]
		var pillBorder color.Color = withAlpha(t.MutedFg, 70)
		dotCol := colEmerald
		if isDown {
			pillBorder = colCrimson
			dotCol = colCrimson
		}
		clipped.FillRoundRect(pillR, 7, t.Card)
		clipped.StrokeRoundRect(pillR, 7, 1.2, pillBorder)
		clipped.FillCircle(ggui.Pt(pillR.Origin.X+11, headY+20), 3.5, dotCol)
		clipped.DrawText(label, t.Mono.Font, 12, ggui.Pt(pillR.Origin.X+20, headY+13), t.Fg)
	}

	if len(rows) == 0 {
		clipped.DrawText("No events match this filter.", t.Text.Font, 13, ggui.Pt(r.Origin.X+20, r.Origin.Y+dstTopH+24), t.MutedFg)
		return
	}

	focus := selectedOrig
	if d.hovered >= 0 && d.hovered < len(rows) {
		focus = rows[d.hovered]
	}
	family := messageFamily(d.dst.Events, focus)
	var previous float64
	bounds, bounded := clipped.ClipBounds()
	// 3. Event rows.
	for rowIdx, origIdx := range rows {
		ev := d.dst.Events[origIdx]
		y0 := r.Origin.Y + dstTopH + float64(rowIdx)*dstRowH
		cy := y0 + dstRowH/2
		rowR := ggui.Rct(ggui.Pt(r.Origin.X+1, y0), ggui.Sz(r.Size.W-2, dstRowH))

		paired := family[ev.ID]
		if origIdx == selectedOrig || paired || rowIdx == d.hovered {
			alpha := uint8(22)
			if origIdx == selectedOrig || rowIdx == d.hovered {
				alpha = 46
			}
			clipped.FillRect(rowR, withAlpha(colViolet, alpha))
			x := r.Origin.X + dstTimeW - 18
			if paired && previous != 0 {
				clipped.StrokeLine(ggui.Pt(x, previous), ggui.Pt(x, cy), 1.6, colViolet)
			}
			if paired {
				previous = cy
				clipped.FillCircle(ggui.Pt(x, cy), 4, colViolet)
			}
			if origIdx == selectedOrig {
				clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, y0), ggui.Sz(4, dstRowH)), colViolet)
			}
		}
		// Keep the causal connector across offscreen rows, but skip their text and glyphs.
		if bounded && (y0+dstRowH < bounds.Origin.Y || y0 > bounds.Origin.Y+bounds.Size.H) {
			continue
		}
		// Subtle horizontal row hairline.
		clipped.StrokeLine(
			ggui.Pt(r.Origin.X+dstTimeW, y0+dstRowH),
			ggui.Pt(r.Origin.X+r.Size.W-8, y0+dstRowH),
			1, withAlpha(t.MutedFg, 20),
		)

		// Crash shading along crashed node lifelines.
		for ni, node := range d.dst.Nodes {
			if crashedAt[origIdx][node] {
				nx := d.nodeX(r, ni)
				clipped.FillRect(ggui.Rct(ggui.Pt(nx-7, y0), ggui.Sz(14, dstRowH)), withAlpha(colCrimson, 42))
			}
		}

		// Step number + virtual timestamp.
		stepCol := t.MutedFg
		if origIdx == selectedOrig {
			stepCol = colViolet
		}
		clipped.DrawText(fmt.Sprintf("#%02d", origIdx), t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, cy-6), stepCol)
		clipped.DrawText(fit(clipped, t, 12, "+"+ev.At.String(), 60), t.Mono.Font, 12, ggui.Pt(r.Origin.X+52, cy-6), t.MutedFg)

		accent := eventAccentColor(ev.Kind, t)
		fromIdx := d.nodeIndex(ev.From)
		toIdx := d.nodeIndex(ev.To)

		switch {
		case ev.Kind == "ADVANCE" || ev.Kind == "DELAY" && fromIdx < 0:
			clipped.StrokeLine(ggui.Pt(r.Origin.X+dstTimeW, cy), ggui.Pt(r.Origin.X+r.Size.W-14, cy), 1.2, withAlpha(accent, 140))
			lbl := fit(clipped, t, 12, ev.Kind+" "+ev.Detail, r.Size.W-dstTimeW-44)
			eventPill(clipped, t, r.Origin.X+dstTimeW+(r.Size.W-dstTimeW)/2, cy, lbl, accent)

		case ev.Kind == "CRASH" || ev.Kind == "RESTART":
			if fromIdx >= 0 {
				nx := d.nodeX(r, fromIdx)
				lbl := ev.Kind + " " + ev.From
				eventPill(clipped, t, nx, cy, lbl, accent)
			}

		case ev.Kind == "CUT" || ev.Kind == "HEAL" || ev.Kind == "DELAY":
			if fromIdx >= 0 && toIdx >= 0 {
				x1, x2 := d.nodeX(r, fromIdx), d.nodeX(r, toIdx)
				clipped.FillCircle(ggui.Pt(x1, cy), 3, accent)
				drawArrowhead(clipped, x1, x2, cy, accent)
				clipped.StrokeLine(ggui.Pt(x1, cy), ggui.Pt(x2, cy), 1.6, withAlpha(accent, 175))
				mid := (x1 + x2) / 2
				lbl := ev.Kind + " " + ev.From + "→" + ev.To
				if ev.Detail != "" {
					lbl = ev.Kind + " " + ev.Detail
				}
				lbl = fit(clipped, t, 12, lbl, math.Abs(x1-x2)-46)
				eventPill(clipped, t, mid, cy, lbl, accent)
			}

		default:
			if fromIdx >= 0 && toIdx >= 0 && fromIdx != toIdx {
				x1, x2 := d.nodeX(r, fromIdx), d.nodeX(r, toIdx)
				drop := strings.HasPrefix(ev.Kind, "DROP")
				if drop {
					x2 = x1 + (x2-x1)*0.85
				}
				clipped.FillCircle(ggui.Pt(x1, cy), 3, accent)
				clipped.StrokeLine(ggui.Pt(x1, cy), ggui.Pt(x2, cy), 1.6, accent)
				if drop {
					for _, dy := range []float64{-4, 4} {
						clipped.StrokeLine(ggui.Pt(x2-4, cy-dy), ggui.Pt(x2+4, cy+dy), 2, accent)
					}
				} else {
					drawArrowhead(clipped, x1, x2, cy, accent)
				}
				label := fit(clipped, t, 12, compactEventLabel(ev), math.Abs(x1-x2)-44)
				eventPill(clipped, t, (x1+x2)/2, cy, label, accent)
			} else {
				clipped.DrawText(compactEventLabel(ev), t.Mono.Font, 12, ggui.Pt(r.Origin.X+dstTimeW, cy-6), accent)
			}
		}
		if len(family) > 0 && !paired {
			clipped.FillRect(rowR, withAlpha(t.Card, 12))
		}
	}
	d.FocusRing(dst, r, 0, t.Ring)
}

func eventPill(c *ggui.Canvas, t *theme.Theme, x, y float64, label string, accent color.Color) {
	if label == "" {
		return
	}
	w := c.TextWidth(label, t.Mono.Font, 12)
	r := ggui.Rct(ggui.Pt(x-w/2-8, y-11), ggui.Sz(w+16, 22))
	c.FillRoundRect(r, 6, t.Bg)
	c.FillRoundRect(r, 6, withAlpha(accent, 22))
	c.StrokeRoundRect(r, 6, 1, withAlpha(accent, 84))
	c.DrawText(label, t.Mono.Font, 12, ggui.Pt(x-w/2, y-6), accent)
}

func fit(c *ggui.Canvas, t *theme.Theme, size float64, label string, w float64) string {
	if w <= 0 {
		return ""
	}
	if c.TextWidth(label, t.Mono.Font, size) <= w {
		return label
	}
	runes := []rune(label)
	n := min(len(runes), int(w/6))
	for ; n > 0; n-- {
		v := string(runes[:n]) + "…"
		if c.TextWidth(v, t.Mono.Font, size) <= w {
			return v
		}
	}
	return ""
}

// A duplicate can itself be duplicated. Keep the entire family highlighted.
func messageFamily(events []TraceEvent, focus int) map[uint64]bool {
	if focus < 0 || focus >= len(events) || events[focus].ID == 0 {
		return nil
	}
	links := map[uint64][]uint64{}
	for _, e := range events {
		if e.ID != 0 && e.DupOf != 0 {
			links[e.ID] = append(links[e.ID], e.DupOf)
			links[e.DupOf] = append(links[e.DupOf], e.ID)
		}
	}
	ids := map[uint64]bool{}
	queue := []uint64{events[focus].ID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if !ids[id] {
			ids[id] = true
			queue = append(queue, links[id]...)
		}
	}
	return ids
}

func drawArrowhead(dst *ggui.Canvas, x1, x2, y float64, col color.Color) {
	dir := 1.0
	if x2 < x1 {
		dir = -1.0
	}
	tip := ggui.Pt(x2-dir*3, y)
	dst.StrokeLine(tip, ggui.Pt(tip.X-dir*8, y-4.5), 2.2, col)
	dst.StrokeLine(tip, ggui.Pt(tip.X-dir*8, y+4.5), 2.2, col)
	dst.StrokeLine(ggui.Pt(tip.X-dir*6, y-2.5), ggui.Pt(tip.X-dir*6, y+2.5), 2.2, col)
}

func compactEventLabel(ev TraceEvent) string {
	var b strings.Builder
	b.WriteString(ev.Kind)
	if ev.ID > 0 {
		fmt.Fprintf(&b, " #%d", ev.ID)
	}
	if ev.Detail != "" {
		d, _, _ := strings.Cut(ev.Detail, "{")
		b.WriteString("  ")
		b.WriteString(d)
	}
	return b.String()
}

func rgb(v uint32) color.Color { return color.NRGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255} }

func palette(t *theme.Theme) (green, blue, amber, red, violet, slate color.Color) {

	r, _, _, _ := t.Bg.RGBA()
	if r > 32767 {
		return rgb(0x00694f), rgb(0x075c99), rgb(0x885000), rgb(0xb21d40), rgb(0x5145bb), rgb(0x526075)
	}
	return rgb(0x62d6b0), rgb(0x78c5fa), rgb(0xf5bf71), rgb(0xff8799), rgb(0xaea6ff), rgb(0xa8b4c6)
}

func eventAccentColor(kind string, t *theme.Theme) color.Color {
	colEmerald, colSky, colAmber, colCrimson, colViolet, _ := palette(t)
	switch kind {
	case "DELIVER":
		return colEmerald
	case "SEND":
		return colSky
	case "DUP":
		return colViolet
	case "ADVANCE", "DELAY":
		return colAmber
	case "HEAL", "RESTART":
		return colEmerald
	case "CUT", "CRASH", "DROP", "DROP_CUT", "DROP_CRASH", "DROP_FULL":
		return colCrimson
	default:
		return t.Primary
	}
}

func withAlpha(c color.Color, a uint8) color.NRGBA {
	if c == nil {
		return color.NRGBA{A: a}
	}
	r, g, b, _ := c.RGBA()
	return color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: a}
}
