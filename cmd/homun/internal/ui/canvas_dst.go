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
	dstLegendH              = 32.0
	dstHeaderH              = 40.0
	dstTopH                 = dstLegendH + dstHeaderH
	dstRowH                 = 35.0
	dstTimeW                = 152.0
	dstPadX                 = 20.0
	stateCheckpointInterval = 256
)

// dstCanvas renders a GPU-accelerated swimlane sequence diagram for sim.Network traces.
type dstCanvas struct {
	ggui.Interactive
	anim               *reveal
	model              *model
	dst                *DSTTrace
	indices            ggui.Source[[]int]
	selected           *ggui.StateValue[int]
	hovered            int
	env                ggui.Env
	theme              theme.Theme
	rect               ggui.Rect
	rows               []int
	crashedAt          []map[string]bool
	crashedCheckpoints []map[string]bool
	nodeIdxMap         map[string]int
	dupLinks           map[uint64][]uint64
	familyFocus        int
	familyValid        bool
	family             map[uint64]bool
}

func newDSTCanvas(model *model, anim *reveal) ggui.Widget {
	dst, visibleIndices, selected := model.doc.DST, anim.rows(model.VisibleDSTIndices), model.SelectedEvent
	return ggui.Custom(func(m *ggui.Mount) *dstCanvas {
		d := &dstCanvas{anim: anim, model: model,
			dst:        dst,
			indices:    visibleIndices,
			selected:   selected,
			hovered:    -1,
			nodeIdxMap: make(map[string]int, len(dst.Nodes)),
		}
		for i, node := range dst.Nodes {
			d.nodeIdxMap[node] = i
		}
		d.dupLinks = buildDupLinks(dst.Events)
		// Store periodic checkpoints (before event i) to avoid O(E*N) per-transition map clones.
		down := map[string]bool{}
		for i, ev := range dst.Events {
			if i%stateCheckpointInterval == 0 {
				d.crashedCheckpoints = append(d.crashedCheckpoints, maps.Clone(down))
			}
			if ev.Kind == "CRASH" {
				down[ev.From] = true
			} else if ev.Kind == "RESTART" {
				delete(down, ev.From)
			}
		}
		d.SetName(model.tr("DST Sequence Diagram"))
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

func (d *dstCanvas) crashedStateAt(origIdx int) map[string]bool {
	if origIdx < 0 || d.dst == nil || origIdx >= len(d.dst.Events) {
		return nil
	}
	if origIdx < len(d.crashedAt) {
		return d.crashedAt[origIdx]
	}
	ckptIdx := origIdx / stateCheckpointInterval
	if ckptIdx >= len(d.crashedCheckpoints) {
		return nil
	}
	base := ckptIdx * stateCheckpointInterval
	state := d.crashedCheckpoints[ckptIdx]
	cloned := false
	for i := base; i <= origIdx; i++ {
		ev := d.dst.Events[i]
		if ev.Kind != "CRASH" && ev.Kind != "RESTART" {
			continue
		}
		if !cloned {
			state = maps.Clone(state)
			cloned = true
		}
		if ev.Kind == "CRASH" {
			state[ev.From] = true
		} else {
			delete(state, ev.From)
		}
	}
	return state
}

func (d *dstCanvas) nodeIndex(id string) int {
	if idx, ok := d.nodeIdxMap[id]; ok {
		return idx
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
		d.model.moveEvent(u, -len(d.dst.Events))
	case ggui.KeyEnd:
		d.model.moveEvent(u, len(d.dst.Events))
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
	hl := pc.Get(d.model.HighlightRange)

	colEmerald, colSky, _, colCrimson, colViolet, _ := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)
	st := d.dst.Stats
	summary := fmt.Sprintf(d.model.tr("EVENTS  %d      SENT  %d      DELIVERED  %d      DROPPED  %d      CUTS  %d      CRASHES  %d"), len(rows), st.Sent, st.Delivered, st.Dropped+st.DroppedCut+st.DroppedCrashed+st.DroppedFull, st.Cuts, st.Crashes)
	if pc.Get(d.anim.cursor) >= 0 {
		summary = fmt.Sprintf(d.model.tr("EVENTS  %d / %d"), len(rows), len(pc.Get(d.model.VisibleDSTIndices)))
	}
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
	clipped.DrawText(d.model.tr("STEP / TIME"), t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, headY+14), t.MutedFg)

	selectedCrashed := d.crashedStateAt(selectedOrig)

	// Node pills + lifelines.
	for i, node := range d.dst.Nodes {
		x := d.nodeX(r, i)
		clipped.StrokeLine(
			ggui.Pt(x, r.Origin.Y+dstTopH),
			ggui.Pt(x, r.Origin.Y+dstTopH+float64(len(rows))*dstRowH),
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
		clipped.FillRect(pillR, t.Card)
		clipped.StrokeRoundRect(pillR, 0, 1.2, pillBorder)
		clipped.FillCircle(ggui.Pt(pillR.Origin.X+11, headY+20), 3.5, dotCol)
		clipped.DrawText(label, t.Mono.Font, 12, ggui.Pt(pillR.Origin.X+20, headY+13), t.Fg)
	}

	if len(rows) == 0 {
		clipped.DrawText(d.model.tr("No events match this filter."), t.Text.Font, 13, ggui.Pt(r.Origin.X+20, r.Origin.Y+dstTopH+24), t.MutedFg)
		return
	}

	focus := selectedOrig
	if d.hovered >= 0 && d.hovered < len(rows) {
		focus = rows[d.hovered]
	}
	if !d.familyValid || d.familyFocus != focus {
		if d.dupLinks != nil {
			d.family = messageFamilyWithLinks(d.dst.Events, focus, d.dupLinks)
		} else {
			d.family = messageFamily(d.dst.Events, focus)
		}
		d.familyFocus = focus
		d.familyValid = true
	}
	family := d.family
	var previous float64
	bounds, bounded := clipped.ClipBounds()
	// 3. Event rows.
	for rowIdx, origIdx := range rows {
		ev := d.dst.Events[origIdx]
		y0 := r.Origin.Y + dstTopH + float64(rowIdx)*dstRowH
		cy := y0 + dstRowH/2
		rowR := ggui.Rct(ggui.Pt(r.Origin.X+1, y0), ggui.Sz(r.Size.W-2, dstRowH))

		inWindow := hl.Active && ev.At >= hl.Start && ev.At <= hl.End
		if inWindow && origIdx != selectedOrig {
			clipped.FillRect(rowR, withAlpha(colSky, 26))
			clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, y0), ggui.Sz(3, dstRowH)), colSky)
		}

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
		rowCrashed := d.crashedStateAt(origIdx)
		for ni, node := range d.dst.Nodes {
			if rowCrashed[node] {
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

		progress := d.anim.stroke(pc, rowIdx)
		accent := eventAccentColor(ev.Kind, t)
		fromIdx := d.nodeIndex(ev.From)
		toIdx := d.nodeIndex(ev.To)

		switch {
		case ev.Kind == "ADVANCE" || ev.Kind == "DELAY" && fromIdx < 0:
			clipped.StrokeLine(ggui.Pt(r.Origin.X+dstTimeW, cy), ggui.Pt(r.Origin.X+dstTimeW+(r.Size.W-14-dstTimeW)*progress, cy), 1.2, withAlpha(accent, 140))
			if progress < 0.6 {
				continue
			}
			lbl := fit(clipped, t, 12, ev.Kind+" "+ev.Detail, r.Size.W-dstTimeW-44)
			eventPill(clipped, t, r.Origin.X+dstTimeW+(r.Size.W-dstTimeW)/2, cy, lbl, accent)

		case ev.Kind == "CRASH" || ev.Kind == "RESTART":
			if fromIdx >= 0 {
				nx := d.nodeX(r, fromIdx)
				lbl := ev.Kind + " " + ev.From
				eventPill(revealBadge(clipped, nx, cy, clipped.TextWidth(lbl, t.Mono.Font, 12)+18, progress), t, nx, cy, lbl, accent)
			}

		case ev.Kind == "CUT" || ev.Kind == "HEAL" || ev.Kind == "DELAY":
			if fromIdx >= 0 && toIdx >= 0 {
				x1, x2 := d.nodeX(r, fromIdx), d.nodeX(r, toIdx)
				drawLink(clipped, x1, x2, cy, 1.6, progress, withAlpha(accent, 175), false)
				if progress < 0.60 {
					continue
				}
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
				drawLink(clipped, x1, x2, cy, 1.6, progress, accent, drop)
				if progress < 0.60 {
					continue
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
