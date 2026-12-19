package ui

import (
	"fmt"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

const (
	schedLegendH   = 32.0
	schedHeaderH   = 42.0
	schedTopH      = schedLegendH + schedHeaderH
	schedRowH      = 36.0
	schedStepW     = 108.0
	schedPadX      = 20.0
	schedMinLaneW  = 104.0
	schedDeadlockH = 74.0
)

type schedLane struct {
	Path    string
	Info    SchedWorkerInfo
	HasInfo bool
	InCycle bool
}

// compareSpawnPath orders spawn paths naturally ("0" < "0.0" < "0.1" < "0.2" < "0.10").
func compareSpawnPath(a, b string) int {
	if a == b {
		return 0
	}
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, erra := strconv.Atoi(pa[i])
		nb, errb := strconv.Atoi(pb[i])
		if erra == nil && errb == nil && na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
		return 1
	}
	if len(pa) < len(pb) {
		return -1
	}
	return 1
}

// deriveSchedLanes builds a deterministic lane list from Workers plus any worker paths
// referenced in Events or DeadlockCycle (handling missing Workers gracefully).
func deriveSchedLanes(tr *SchedTrace) ([]schedLane, map[string]int) {
	if tr == nil {
		return nil, nil
	}
	cycleSet := make(map[string]bool, len(tr.DeadlockCycle))
	for _, p := range tr.DeadlockCycle {
		if p != "" {
			cycleSet[p] = true
		}
	}

	lanes := make([]schedLane, 0, len(tr.Workers))
	idxMap := make(map[string]int, len(tr.Workers))
	for _, w := range tr.Workers {
		if w.Path == "" {
			continue
		}
		if _, exists := idxMap[w.Path]; exists {
			continue
		}
		idxMap[w.Path] = len(lanes)
		lanes = append(lanes, schedLane{
			Path:    w.Path,
			Info:    w,
			HasInfo: true,
			InCycle: cycleSet[w.Path],
		})
	}

	var extra []string
	extraSeen := make(map[string]bool)
	addExtra := func(p string) {
		if p == "" {
			return
		}
		if _, exists := idxMap[p]; exists || extraSeen[p] {
			return
		}
		extraSeen[p] = true
		extra = append(extra, p)
	}
	for _, ev := range tr.Events {
		addExtra(ev.Worker)
		addExtra(ev.PrevWorker)
	}
	for _, p := range tr.DeadlockCycle {
		addExtra(p)
	}
	slices.SortFunc(extra, compareSpawnPath)
	for _, p := range extra {
		idxMap[p] = len(lanes)
		lanes = append(lanes, schedLane{
			Path:    p,
			Info:    SchedWorkerInfo{Path: p},
			HasInfo: false,
			InCycle: cycleSet[p],
		})
	}
	return lanes, idxMap
}

func isSchedBlockKind(kind string) bool {
	k := strings.ToLower(kind)
	return strings.HasPrefix(k, "block_") || k == "wait" || k == "blocked"
}

// computeSchedBlockedAt derives per-event blocked worker maps BEFORE filtering so
// filtered views still preserve accurate wait-interval context.
func computeSchedBlockedAt(events []SchedEvent) []map[string]string {
	out := make([]map[string]string, len(events))
	blocked := map[string]string{}
	for i, ev := range events {
		kind := strings.ToLower(ev.Kind)
		if ev.Worker != "" {
			if isSchedBlockKind(kind) {
				blocked = maps.Clone(blocked)
				waitTarget := ev.LockID
				if waitTarget == "" {
					waitTarget = ev.Kind
				}
				blocked[ev.Worker] = waitTarget
			} else if kind != "deadlock" {
				if _, wasBlocked := blocked[ev.Worker]; wasBlocked {
					blocked = maps.Clone(blocked)
					delete(blocked, ev.Worker)
				}
			}
		}
		out[i] = blocked
	}
	return out
}

// schedCanvas renders a GPU-accelerated concurrency schedule swimlane diagram for sched.Run traces.
type schedCanvas struct {
	ggui.Interactive
	model       *model
	sched       *SchedTrace
	indices     ggui.Source[[]int]
	selected    *ggui.StateValue[int]
	hovered     int
	env         ggui.Env
	theme       theme.Theme
	rect        ggui.Rect
	rows        []int
	lanes       []schedLane
	laneIdxMap  map[string]int
	blockedAt   []map[string]string
	changeSteps map[int]bool
}

func newSchedCanvas(model *model) ggui.Widget {
	tr, visibleIndices, selected := model.doc.Sched, model.VisibleSchedIndices, model.SelectedSchedEvent
	return ggui.Custom(func(m *ggui.Mount) *schedCanvas {
		lanes, laneIdxMap := deriveSchedLanes(tr)
		changeSteps := make(map[int]bool, len(tr.ChangeSteps))
		for _, cs := range tr.ChangeSteps {
			changeSteps[cs] = true
		}
		sc := &schedCanvas{
			model:       model,
			sched:       tr,
			indices:     visibleIndices,
			selected:    selected,
			hovered:     -1,
			lanes:       lanes,
			laneIdxMap:  laneIdxMap,
			blockedAt:   computeSchedBlockedAt(tr.Events),
			changeSteps: changeSteps,
		}
		sc.SetName("Concurrency Schedule Diagram")
		m.Handle(ggui.Handlers{
			Pointer:  sc.pointer,
			Key:      sc.key,
			Describe: sc.Describe,
			Focus:    func(focused bool) { sc.Focused, sc.FocusVisible = focused, focused },
		})
		return sc
	})
}

func (s *schedCanvas) Layout(lc *ggui.Layout, c ggui.Constraints) ggui.Size {
	lc.Present()
	s.Sync()
	s.env = lc.Env()
	s.theme = theme.Of(s.env)
	s.rows = lc.Get(s.indices)

	laneCount := max(len(s.lanes), 1)
	minW := schedStepW + schedPadX*2 + float64(laneCount)*schedMinLaneW
	w := minW
	if vp, ok := widget.ScrollViewportOf(s.env); ok && vp.Horizontal && vp.Extent > 0 && !math.IsInf(vp.Extent, 0) {
		w = max(w, vp.Extent)
	} else if !math.IsInf(c.MaxW, 0) && c.MaxW > 0 {
		w = max(w, c.MaxW)
	} else {
		w = max(w, 760)
	}

	deadlockH := 0.0
	if s.sched.Deadlock {
		deadlockH = schedDeadlockH
	}
	h := schedTopH + float64(max(len(s.rows), 1))*schedRowH + deadlockH + 12
	return c.Constrain(ggui.Sz(w, max(h, 280)))
}

func (s *schedCanvas) laneSpacing(r ggui.Rect) float64 {
	n := max(len(s.lanes), 1)
	usable := max(r.Size.W-schedStepW-schedPadX*2, float64(n)*schedMinLaneW)
	return usable / float64(n)
}

func (s *schedCanvas) laneX(r ggui.Rect, idx int) float64 {
	spacing := s.laneSpacing(r)
	return r.Origin.X + schedStepW + schedPadX + spacing*(float64(idx)+0.5)
}

func (s *schedCanvas) laneIndex(path string) int {
	if path == "" {
		return -1
	}
	if idx, ok := s.laneIdxMap[path]; ok {
		return idx
	}
	return -1
}

func (s *schedCanvas) rowAtY(y float64) int {
	rel := y - (s.rect.Origin.Y + schedTopH)
	if rel < 0 {
		return -1
	}
	idx := int(rel / schedRowH)
	if idx < 0 || idx >= len(s.rows) {
		return -1
	}
	return idx
}

func (s *schedCanvas) pointer(u ggui.UI, ev ggui.PointerEvent) bool {
	handled := s.Pointer(ev, nil)
	row := s.rowAtY(ev.Pos.Y)
	if ev.Kind == ggui.PointerExit {
		row = -1
	}
	if row != s.hovered {
		s.hovered = row
		ggui.Invalidate(s.env)
	}
	if ev.Kind == ggui.PointerDown && row >= 0 && row < len(s.rows) {
		u.Set(s.selected, s.rows[row])
		return true
	}
	return handled
}

func (s *schedCanvas) key(u ggui.UI, ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	switch ev.Key {
	case ggui.KeyHome:
		s.model.moveSchedEventToEdge(u, true)
	case ggui.KeyEnd:
		s.model.moveSchedEventToEdge(u, false)
	case ggui.KeyArrowUp:
		s.model.moveSchedEvent(u, -1)
	case ggui.KeyArrowDown:
		s.model.moveSchedEvent(u, 1)
	default:
		return false
	}
	return true
}

func (s *schedCanvas) Describe() ggui.SemanticsNode {
	return ggui.SemanticsNode{
		Role:    ggui.RoleList,
		Name:    s.SemanticName(),
		Actions: ggui.ActionFocus,
	}
}

func schedEventAccent(ev SchedEvent, t *theme.Theme) color.Color {
	colEmerald, colSky, colAmber, colCrimson, colViolet, colSlate := palette(t)
	kind := strings.ToLower(ev.Kind)
	switch {
	case kind == "deadlock" || strings.HasPrefix(kind, "deadlock"):
		return colCrimson
	case kind == "block_lock" || kind == "block_rwlock" || kind == "block_rlock":
		return colCrimson
	case strings.HasPrefix(kind, "block_") || kind == "wait" || kind == "blocked":
		return colAmber
	case ev.Preempted:
		return colAmber
	case kind == "switch":
		return colSlate
	case kind == "lock" || kind == "rwlock" || kind == "rlock" || kind == "trylock" || kind == "tryrlock" || kind == "rwtrylock" || kind == "rtrylock":
		return colEmerald
	case kind == "unlock" || kind == "rwunlock" || kind == "runlock":
		return colSky
	case kind == "spawn" || kind == "go_spawn":
		return colViolet
	case kind == "exit":
		return colSlate
	default:
		return t.MutedFg
	}
}

func compactSchedKind(kind string) string {
	switch strings.ToLower(kind) {
	case "block_lock":
		return "blk:lock"
	case "block_rwlock":
		return "blk:rw"
	case "block_rlock":
		return "blk:rlk"
	case "block_wg":
		return "blk:wg"
	case "block_once":
		return "blk:once"
	case "unlock_post":
		return "unlk+"
	case "rwunlock_post":
		return "rwunlk+"
	case "runlock_post":
		return "runlk+"
	default:
		return kind
	}
}

func drawSchedMarker(c *ggui.Canvas, t *theme.Theme, cx, cy, maxW float64, ev SchedEvent, accent color.Color) {
	kindLbl := compactSchedKind(ev.Kind)
	if ev.LockID == "" {
		lbl := fit(c, t, 11, kindLbl, maxW-12)
		if lbl == "" {
			c.FillCircle(ggui.Pt(cx, cy), 4, accent)
			return
		}
		tw := c.TextWidth(lbl, t.Mono.Font, 11)
		pillW := tw + 14
		pr := ggui.Rct(ggui.Pt(cx-pillW/2, cy-10), ggui.Sz(pillW, 20))
		c.FillRoundRect(pr, 5, t.Bg)
		c.FillRoundRect(pr, 5, withAlpha(accent, 26))
		c.StrokeRoundRect(pr, 5, 1, withAlpha(accent, 110))
		c.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(cx-tw/2, cy-5.5), accent)
		return
	}

	// Render compact kind + distinct LockID badge (e.g. M1, RW1, WG1, O1).
	lockW := c.TextWidth(ev.LockID, t.Mono.Font, 10) + 10
	availKind := maxW - lockW - 18
	lbl := fit(c, t, 11, kindLbl, availKind)
	kindW := 0.0
	if lbl != "" {
		kindW = c.TextWidth(lbl, t.Mono.Font, 11) + 6
	}
	pillW := min(maxW, kindW+lockW+12)
	pr := ggui.Rct(ggui.Pt(cx-pillW/2, cy-10.5), ggui.Sz(pillW, 21))
	c.FillRoundRect(pr, 5, t.Bg)
	c.FillRoundRect(pr, 5, withAlpha(accent, 22))
	c.StrokeRoundRect(pr, 5, 1, withAlpha(accent, 115))

	tx := pr.Origin.X + 6
	if lbl != "" {
		c.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(tx, cy-5.5), accent)
		tx += kindW
	}
	badgeW := max(18.0, min(lockW, pr.Origin.X+pr.Size.W-tx-4))
	br := ggui.Rct(ggui.Pt(tx, cy-8), ggui.Sz(badgeW, 16))
	c.FillRoundRect(br, 4, accent)
	lockFit := fit(c, t, 10, ev.LockID, badgeW-4)
	ltw := c.TextWidth(lockFit, t.Mono.Font, 10)
	c.DrawText(lockFit, t.Mono.Font, 10, ggui.Pt(br.Origin.X+(badgeW-ltw)/2, cy-5), t.Bg)
}

func (s *schedCanvas) Paint(pc *ggui.Paint) {
	dst, r := pc.Canvas(), pc.Rect()
	s.rect = r
	t := &s.theme
	rows := pc.Get(s.indices)
	selectedOrig := pc.Get(s.selected)

	colEmerald, colSky, colAmber, colCrimson, colViolet, colSlate := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)

	// 1. Summary legend strip.
	summary := fmt.Sprintf("EVENTS  %d      STEPS  %d      PREEMPTIONS  %d      WORKERS  %d      PCT  d=%d",
		len(rows), s.sched.Steps, s.sched.Preemptions, len(s.lanes), s.sched.PCTDepth)
	if s.sched.OmittedEvents > 0 {
		summary += fmt.Sprintf("      OMITTED  %d", s.sched.OmittedEvents)
	}
	if s.sched.Deadlock {
		summary += "      DEADLOCK"
	}
	clipped.FillRect(ggui.Rct(r.Origin, ggui.Sz(r.Size.W, schedLegendH)), withAlpha(t.Muted, 175))
	clipped.DrawText(summary, t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, r.Origin.Y+10), t.MutedFg)

	// 2. Worker swimlane header strip.
	headY := r.Origin.Y + schedLegendH
	clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, headY), ggui.Sz(r.Size.W, schedHeaderH)), withAlpha(t.Muted, 95))
	clipped.StrokeLine(
		ggui.Pt(r.Origin.X, r.Origin.Y+schedTopH),
		ggui.Pt(r.Origin.X+r.Size.W, r.Origin.Y+schedTopH),
		1, t.Border,
	)
	clipped.DrawText("STEP / EV", t.Mono.Font, 11, ggui.Pt(r.Origin.X+14, headY+15), t.MutedFg)

	rowsBottomY := r.Origin.Y + schedTopH + float64(max(len(rows), 1))*schedRowH
	spacing := s.laneSpacing(r)

	// Worker lane pills + vertical lifelines.
	for i, lane := range s.lanes {
		x := s.laneX(r, i)
		lineCol := withAlpha(t.MutedFg, 85)
		if lane.InCycle && s.sched.Deadlock {
			lineCol = withAlpha(colCrimson, 140)
		}
		clipped.StrokeLine(
			ggui.Pt(x, r.Origin.Y+schedTopH),
			ggui.Pt(x, rowsBottomY),
			1.5, lineCol,
		)

		label := fit(clipped, t, 12, lane.Path, spacing-34)
		tw := clipped.TextWidth(label, t.Mono.Font, 12)
		pillW := max(52.0, min(spacing-10, tw+30))
		pillR := ggui.Rct(ggui.Pt(x-pillW/2, headY+8), ggui.Sz(pillW, 26))

		var pillBorder color.Color = withAlpha(t.MutedFg, 75)
		pillFill := t.Card
		dotCol := colEmerald
		stLower := strings.ToLower(lane.Info.State)
		switch {
		case lane.InCycle:
			pillBorder = colCrimson
			pillFill = withAlpha(colCrimson, 26)
			dotCol = colCrimson
		case strings.HasPrefix(stLower, "block") || stLower == "wait":
			if s.sched.Deadlock {
				pillBorder = withAlpha(colCrimson, 175)
				dotCol = colCrimson
			} else {
				pillBorder = withAlpha(colAmber, 175)
				dotCol = colAmber
			}
		case stLower == "exited" || stLower == "done":
			dotCol = colSlate
		}
		clipped.FillRoundRect(pillR, 7, t.Card)
		if lane.InCycle {
			clipped.FillRoundRect(pillR, 7, pillFill)
		}
		clipped.StrokeRoundRect(pillR, 7, 1.3, pillBorder)
		clipped.FillCircle(ggui.Pt(pillR.Origin.X+11, headY+21), 3.5, dotCol)
		clipped.DrawText(label, t.Mono.Font, 12, ggui.Pt(pillR.Origin.X+20, headY+14), t.Fg)
	}

	// 3. Event rows (with offscreen culling).
	if len(rows) == 0 {
		clipped.DrawText("No schedule events match this filter.", t.Text.Font, 13, ggui.Pt(r.Origin.X+20, r.Origin.Y+schedTopH+12), t.MutedFg)
	} else {
		bounds, bounded := clipped.ClipBounds()
		for rowIdx, origIdx := range rows {
			y0 := r.Origin.Y + schedTopH + float64(rowIdx)*schedRowH
			if bounded && (y0+schedRowH < bounds.Origin.Y || y0 > bounds.Origin.Y+bounds.Size.H) {
				continue
			}
			ev := s.sched.Events[origIdx]
			cy := y0 + schedRowH/2
			rowR := ggui.Rct(ggui.Pt(r.Origin.X+1, y0), ggui.Sz(r.Size.W-2, schedRowH))

			// Highlight selected / hovered row, or subtle crimson tint for deadlock event.
			if origIdx == selectedOrig || rowIdx == s.hovered {
				alpha := uint8(28)
				if origIdx == selectedOrig {
					alpha = 46
				}
				clipped.FillRect(rowR, withAlpha(colViolet, alpha))
				if origIdx == selectedOrig {
					clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, y0), ggui.Sz(4, schedRowH)), colViolet)
				}
			} else if strings.EqualFold(ev.Kind, "deadlock") {
				clipped.FillRect(rowR, withAlpha(colCrimson, 24))
			}

			// Row hairline.
			clipped.StrokeLine(
				ggui.Pt(r.Origin.X+schedStepW, y0+schedRowH),
				ggui.Pt(r.Origin.X+r.Size.W-8, y0+schedRowH),
				1, withAlpha(t.MutedFg, 20),
			)

			// Wait-interval shading derived BEFORE filtering.
			if origIdx >= 0 && origIdx < len(s.blockedAt) {
				blocked := s.blockedAt[origIdx]
				for li, lane := range s.lanes {
					if blocked[lane.Path] != "" {
						lx := s.laneX(r, li)
						shadeCol := colAmber
						if lane.InCycle && s.sched.Deadlock {
							shadeCol = colCrimson
						}
						clipped.FillRect(ggui.Rct(ggui.Pt(lx-6, y0), ggui.Sz(12, schedRowH)), withAlpha(shadeCol, 40))
					}
				}
			}

			// Step / original event index gutter.
			stepCol := t.MutedFg
			if origIdx == selectedOrig {
				stepCol = colViolet
			}
			clipped.DrawText(fmt.Sprintf("S%02d", ev.Step), t.Mono.Font, 11, ggui.Pt(r.Origin.X+14, cy-5.5), stepCol)
			clipped.DrawText(fmt.Sprintf("#%02d", origIdx), t.Mono.Font, 11, ggui.Pt(r.Origin.X+54, cy-5.5), t.MutedFg)
			if s.changeSteps[ev.Step] {
				clipped.FillCircle(ggui.Pt(r.Origin.X+schedStepW-12, cy), 3.2, colAmber)
			}

			curIdx := s.laneIndex(ev.Worker)
			prevIdx := s.laneIndex(ev.PrevWorker)
			accent := schedEventAccent(ev, t)

			switch {
			case strings.EqualFold(ev.Kind, "switch"):
				var switchCol color.Color = withAlpha(t.MutedFg, 185)
				strokeW := 1.5
				lbl := "switch"
				if ev.Preempted {
					switchCol = colAmber
					strokeW = 2.1
					lbl = "PREEMPT"
				}
				if prevIdx >= 0 && curIdx >= 0 && prevIdx != curIdx {
					x1, x2 := s.laneX(r, prevIdx), s.laneX(r, curIdx)
					clipped.FillCircle(ggui.Pt(x1, cy), 3.2, switchCol)
					clipped.StrokeLine(ggui.Pt(x1, cy), ggui.Pt(x2, cy), strokeW, switchCol)
					drawArrowhead(clipped, x1, x2, cy, switchCol)
					midLbl := fit(clipped, t, 11, lbl, math.Abs(x2-x1)-26)
					if midLbl != "" {
						eventPill(clipped, t, (x1+x2)/2, cy, midLbl, switchCol)
					}
				} else if prevIdx >= 0 && curIdx >= 0 && prevIdx == curIdx {
					// Clean self-loop switch badge (avoid zero-length arrow).
					cx := s.laneX(r, curIdx)
					selfLbl := lbl + " (self)"
					clipped.StrokeRoundRect(ggui.Rct(ggui.Pt(cx-12, cy-11), ggui.Sz(24, 22)), 11, 1.4, switchCol)
					eventPill(clipped, t, cx, cy, fit(clipped, t, 11, selfLbl, spacing-10), switchCol)
				} else if curIdx >= 0 {
					cx := s.laneX(r, curIdx)
					dispLbl := "dispatch"
					if ev.Preempted {
						dispLbl = "PREEMPT"
					}
					eventPill(clipped, t, cx, cy, fit(clipped, t, 11, dispLbl, spacing-10), switchCol)
				} else {
					clipped.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(r.Origin.X+schedStepW+12, cy-5.5), switchCol)
				}

			case strings.EqualFold(ev.Kind, "deadlock") && curIdx < 0:
				clipped.StrokeLine(ggui.Pt(r.Origin.X+schedStepW, cy), ggui.Pt(r.Origin.X+r.Size.W-14, cy), 1.4, withAlpha(colCrimson, 160))
				lbl := "DEADLOCK"
				if ev.Detail != "" {
					lbl += "  " + ev.Detail
				}
				lbl = fit(clipped, t, 11, lbl, r.Size.W-schedStepW-44)
				eventPill(clipped, t, r.Origin.X+schedStepW+(r.Size.W-schedStepW)/2, cy, lbl, colCrimson)

			case curIdx >= 0:
				cx := s.laneX(r, curIdx)
				drawSchedMarker(clipped, t, cx, cy, spacing-8, ev, accent)

			default:
				lbl := ev.Kind
				if ev.LockID != "" {
					lbl += " " + ev.LockID
				}
				if ev.Detail != "" {
					lbl += "  " + ev.Detail
				}
				clipped.DrawText(fit(clipped, t, 11, lbl, r.Size.W-schedStepW-24), t.Mono.Font, 11, ggui.Pt(r.Origin.X+schedStepW+12, cy-5.5), colSky)
			}
		}
	}

	// 4. Deadlock wait-for cycle visualization row at bottom.
	if s.sched.Deadlock {
		dy := rowsBottomY + 4
		bounds, bounded := clipped.ClipBounds()
		if !bounded || (dy+schedDeadlockH >= bounds.Origin.Y && dy <= bounds.Origin.Y+bounds.Size.H) {
			panelR := ggui.Rct(ggui.Pt(r.Origin.X+1, dy), ggui.Sz(r.Size.W-2, schedDeadlockH-4))
			clipped.FillRect(panelR, withAlpha(colCrimson, 24))
			clipped.StrokeLine(ggui.Pt(r.Origin.X, dy), ggui.Pt(r.Origin.X+r.Size.W, dy), 1.5, colCrimson)

			if len(s.sched.DeadlockCycle) >= 2 {
				title := "DEADLOCK WAIT-FOR CYCLE:  " + strings.Join(s.sched.DeadlockCycle, " → ")
				clipped.DrawText(fit(clipped, t, 11, title, r.Size.W-32), t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, dy+9), colCrimson)

				// Draw directed cycle edges between worker lanes.
				drawnNodes := map[int]bool{}
				for k := 0; k < len(s.sched.DeadlockCycle)-1; k++ {
					fromPath := s.sched.DeadlockCycle[k]
					toPath := s.sched.DeadlockCycle[k+1]
					i1, i2 := s.laneIndex(fromPath), s.laneIndex(toPath)
					if i1 < 0 || i2 < 0 {
						continue
					}
					x1, x2 := s.laneX(r, i1), s.laneX(r, i2)
					if i1 == i2 {
						ey := dy + 44
						clipped.StrokeRoundRect(ggui.Rct(ggui.Pt(x1-14, ey-10), ggui.Sz(28, 20)), 10, 2, colCrimson)
						drawnNodes[i1] = true
						continue
					}
					// Separate left-to-right and right-to-left edges vertically so cycle arrows stay distinct.
					ey := dy + 34
					if x2 < x1 {
						ey = dy + 54
					}
					clipped.StrokeLine(ggui.Pt(x1, ey), ggui.Pt(x2, ey), 2.2, colCrimson)
					drawArrowhead(clipped, x1, x2, ey, colCrimson)
					if waitLock := s.lanes[i1].Info.WaitingOn; waitLock != "" {
						lbl := fit(clipped, t, 10, waitLock, math.Abs(x2-x1)-26)
						if lbl != "" {
							tw := clipped.TextWidth(lbl, t.Mono.Font, 10)
							mid := (x1 + x2) / 2
							lr := ggui.Rct(ggui.Pt(mid-tw/2-5, ey-8), ggui.Sz(tw+10, 16))
							clipped.FillRoundRect(lr, 4, t.Bg)
							clipped.StrokeRoundRect(lr, 4, 1, colCrimson)
							clipped.DrawText(lbl, t.Mono.Font, 10, ggui.Pt(mid-tw/2, ey-5), colCrimson)
						}
					}
					drawnNodes[i1] = true
					drawnNodes[i2] = true
				}
				for ni := range drawnNodes {
					nx := s.laneX(r, ni)
					clipped.FillCircle(ggui.Pt(nx, dy+34), 4.5, colCrimson)
					clipped.FillCircle(ggui.Pt(nx, dy+54), 4.5, colCrimson)
				}
			} else {
				// Deadlock == true with empty/incomplete cycle -> clear blocked-workers banner.
				clipped.DrawText("DEADLOCK DETECTED  ·  No lock wait-for cycle captured", t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, dy+14), colCrimson)
				var blockedSummary []string
				for _, lane := range s.lanes {
					st := strings.ToLower(lane.Info.State)
					if strings.HasPrefix(st, "block") || st == "wait" {
						item := lane.Path
						if lane.Info.WaitingOn != "" {
							item += " (" + lane.Info.WaitingOn + ")"
						} else if lane.Info.State != "" {
							item += " (" + lane.Info.State + ")"
						}
						blockedSummary = append(blockedSummary, item)
					}
				}
				sub := "All goroutines blocked / asleep"
				if len(blockedSummary) > 0 {
					sub = "Blocked workers: " + strings.Join(blockedSummary, ", ")
				}
				clipped.DrawText(fit(clipped, t, 11, sub, r.Size.W-32), t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, dy+40), t.Fg)
			}
		}
	}

	s.FocusRing(dst, r, 0, t.Ring)
}
