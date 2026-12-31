package ui

import (
	"fmt"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

const (
	schedTopH      = 48.0
	schedRowH      = 32.0
	schedStepW     = 108.0
	schedPadX      = 20.0
	schedMinLaneW  = 146.0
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

func lockRequest(kind string) bool {
	switch kind {
	case "lock_pre", "rwlock_pre", "rlock_pre", "trylock_pre", "rwtrylock_pre", "rtrylock_pre", "tryrlock_pre":
		return true
	}
	return false
}

func applySchedBlockEvent(blocked map[string]string, ev SchedEvent, cloned *bool) map[string]string {
	k := strings.ToLower(ev.Kind)
	worker := ev.Worker
	if worker == "" {
		return blocked
	}
	target := blocked[worker]
	switch {
	case lockRequest(k) || isSchedBlockKind(k):
		target = ev.LockID
		if target == "" {
			target = ev.Kind
		}
	case k == "switch" || strings.HasPrefix(k, "deadlock"):
	default:
		target = ""
	}
	if target != blocked[worker] {
		if cloned != nil && !*cloned {
			blocked = maps.Clone(blocked)
			*cloned = true
		}
		if target == "" {
			delete(blocked, worker)
		} else {
			blocked[worker] = target
		}
	}
	return blocked
}

func computeSchedBlockedCheckpoints(events []SchedEvent) []map[string]string {
	if len(events) == 0 {
		return nil
	}
	ckpts := make([]map[string]string, 0, (len(events)-1)/stateCheckpointInterval+1)
	blocked := map[string]string{}
	for i, ev := range events {
		if i%stateCheckpointInterval == 0 {
			ckpts = append(ckpts, maps.Clone(blocked))
		}
		blocked = applySchedBlockEvent(blocked, ev, nil)
	}
	return ckpts
}

func (s *schedCanvas) blockedStateAt(origIdx int) map[string]string {
	if origIdx < 0 || s.sched == nil || origIdx >= len(s.sched.Events) {
		return nil
	}
	if origIdx < len(s.blockedAt) {
		return s.blockedAt[origIdx]
	}
	ckptIdx := origIdx / stateCheckpointInterval
	if ckptIdx >= len(s.blockedCheckpoints) {
		return nil
	}
	base := ckptIdx * stateCheckpointInterval
	state := s.blockedCheckpoints[ckptIdx]
	cloned := false
	for i := base; i <= origIdx; i++ {
		state = applySchedBlockEvent(state, s.sched.Events[i], &cloned)
	}
	return state
}

// Track requests before filtering. A switch back to a waiting worker does
// not imply acquisition. Keep its marker through the switch until the result.
func computeSchedBlockedAt(events []SchedEvent) []map[string]string {
	out := make([]map[string]string, len(events))
	blocked := map[string]string{}
	for i, ev := range events {
		cloned := false
		blocked = applySchedBlockEvent(blocked, ev, &cloned)
		out[i] = blocked
	}
	return out
}

type lockSpan struct {
	worker     string
	start, end int // original event indices, end excluded
}

// TryLock emits a result event only on success. Unlock can run on another
// worker. Match RUnlock as sched does, preferring this worker, then the
// smallest spawn path among the remaining readers.
func heldLocks(events []SchedEvent) []lockSpan {
	var spans []lockSpan
	owners := make(map[string][]int)
	for i, ev := range events {
		if ev.LockID == "" || ev.Worker == "" {
			continue
		}
		active := owners[ev.LockID]
		switch strings.ToLower(ev.Kind) {
		case "lock", "rwlock", "rlock", "trylock", "rwtrylock", "rtrylock", "tryrlock":
			owners[ev.LockID] = append(active, len(spans))
			spans = append(spans, lockSpan{ev.Worker, i, len(events)})
		case "unlock", "rwunlock", "runlock":
			if len(active) == 0 {
				continue // the acquisition may precede the retained history
			}
			pos := 0
			for j, idx := range active {
				w := spans[idx].worker
				if w == ev.Worker {
					pos = j
					break
				}
				if compareSpawnPath(w, spans[active[pos]].worker) < 0 {
					pos = j
				}
			}
			spans[active[pos]].end = i
			owners[ev.LockID] = slices.Delete(active, pos, pos+1)
		}
	}
	return spans
}

func waitSpinner(c *ggui.Canvas, x, y, phase float64, ink color.Color) {
	for i := range 10 {
		angle := 2 * math.Pi * (phase + float64(i)/10)
		dy, dx := math.Sincos(angle)
		c.StrokeLine(ggui.Pt(x+4*dx, y+4*dy), ggui.Pt(x+7*dx, y+7*dy), 2, withAlpha(ink, uint8(35+22*i)))
	}
}

// schedCanvas renders a GPU-accelerated concurrency schedule swimlane diagram for sched.Run traces.
type schedCanvas struct {
	ggui.Interactive
	anim *reveal

	headerBottom       float64
	model              *model
	sched              *SchedTrace
	indices            ggui.Source[[]int]
	selected           *ggui.StateValue[int]
	hovered            int
	env                ggui.Env
	theme              theme.Theme
	rect               ggui.Rect
	rows               []int
	lanes              []schedLane
	laneIdxMap         map[string]int
	blockedAt          []map[string]string
	blockedCheckpoints []map[string]string
	held               []lockSpan
	changeSteps        map[int]bool
}

func newSchedCanvas(model *model, anim *reveal) ggui.Widget {
	tr, visibleIndices, selected := model.doc.Sched, anim.rows(model.VisibleSchedIndices), model.SelectedSchedEvent
	ckpts := computeSchedBlockedCheckpoints(tr.Events)
	return ggui.Custom(func(m *ggui.Mount) *schedCanvas {
		lanes, laneIdxMap := deriveSchedLanes(tr)
		changeSteps := make(map[int]bool, len(tr.ChangeSteps))
		for _, cs := range tr.ChangeSteps {
			changeSteps[cs] = true
		}
		sc := &schedCanvas{anim: anim,
			model:              model,
			sched:              tr,
			indices:            visibleIndices,
			selected:           selected,
			hovered:            -1,
			lanes:              lanes,
			laneIdxMap:         laneIdxMap,
			blockedCheckpoints: ckpts,
			held:               heldLocks(tr.Events),

			changeSteps: changeSteps,
		}
		sc.SetName(model.tr("Concurrency Schedule Diagram"))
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
	if s.sched.Deadlock && lc.Get(s.anim.cursor) < 0 {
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
	if rel < 0 || y < s.headerBottom {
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
	case lockRequest(kind):
		return colAmber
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
		c.FillRect(pr, t.Bg)
		c.FillRect(pr, withAlpha(accent, 26))
		c.StrokeRoundRect(pr, 0, 1, withAlpha(accent, 110))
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
	c.FillRect(pr, t.Bg)
	c.FillRect(pr, withAlpha(accent, 22))
	c.StrokeRoundRect(pr, 0, 1, withAlpha(accent, 115))

	tx := pr.Origin.X + 6
	if lbl != "" {
		c.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(tx, cy-5.5), accent)
		tx += kindW
	}
	badgeW := max(18.0, min(lockW, pr.Origin.X+pr.Size.W-tx-4))
	br := ggui.Rct(ggui.Pt(tx, cy-8), ggui.Sz(badgeW, 16))
	c.FillRect(br, accent)
	lockFit := fit(c, t, 10, ev.LockID, badgeW-4)
	ltw := c.TextWidth(lockFit, t.Mono.Font, 10)
	c.DrawText(lockFit, t.Mono.Font, 10, ggui.Pt(br.Origin.X+(badgeW-ltw)/2, cy-5), t.Bg)
}

func schedEntrance(bounds ggui.Rect, center ggui.Point, phase float64) ggui.LayerOptions {
	// Settle during the first half of the step, leaving time to read the label.
	p := ggui.EaseInOut(min(1, phase*2))
	return ggui.LayerOptions{Bounds: bounds, About: center, Fade: 1 - p, Scale: .8 + .2*p}
}

func (s *schedCanvas) Paint(pc *ggui.Paint) {
	dst, r := pc.Canvas(), pc.Rect()
	s.rect = r
	t := &s.theme
	rows := pc.Get(s.indices)
	selectedOrig := pc.Get(s.selected)
	cursor := pc.Get(s.anim.cursor)
	drawing := cursor >= 0

	colGreen, colSky, colAmber, colCrimson, colViolet, _ := palette(t)
	dst.FillRect(r, t.Card)
	clipped := dst.Clip(r)

	// Pin the worker header inside the vertical scroll clip. The selected
	// event, not the final worker snapshot, determines which lanes are waiting.
	headY := r.Origin.Y
	if bounds, ok := clipped.ClipBounds(); ok {
		headY = max(headY, bounds.Origin.Y)
	}
	s.headerBottom = headY + schedTopH
	spacing := s.laneSpacing(r)
	rowsBottomY := r.Origin.Y + schedTopH + float64(max(len(rows), 1))*schedRowH
	clipped.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, headY), ggui.Sz(r.Size.W, schedTopH)), t.Muted)
	clipped.DrawText(s.model.tr("Step / ID"), t.Text.Font, 12, ggui.Pt(r.Origin.X+14, headY+18), t.MutedFg)
	var waiting map[string]string
	var current SchedEvent
	if selectedOrig >= 0 && selectedOrig < len(s.sched.Events) {
		waiting = s.blockedStateAt(selectedOrig)
		current = s.sched.Events[selectedOrig]
	}
	// A real scheduler snapshot can end at block_lock, with the cycle
	// recorded only in the trace header.
	deadlocked := strings.HasPrefix(strings.ToLower(current.Kind), "deadlock") ||
		(s.sched.Deadlock && selectedOrig >= 0 && selectedOrig == len(s.sched.Events)-1)
	phase := 0.0
	if len(waiting) > 0 && !deadlocked && !s.env.ReducedMotion() {
		if drawing {
			// Follow the playback clock so Pause also freezes the wait indicator.
			phase = pc.Get(s.anim.phase)
		} else {
			phase = float64(ggui.Paced(time.Second/30).UnixMilli()%1000) / 1000
		}
	}
	for i, lane := range s.lanes {
		x := s.laneX(r, i)
		laneR := ggui.Rct(ggui.Pt(x-spacing/2, headY), ggui.Sz(spacing, schedTopH))
		if i%2 == 0 {
			clipped.FillRect(ggui.Rct(laneR.Origin, ggui.Sz(spacing, rowsBottomY-headY)), withAlpha(t.MutedFg, 8))
		}
		ink := t.MutedFg
		label := s.model.tr("Worker") + " " + lane.Path
		target := waiting[lane.Path]
		if lane.Path == current.Worker {
			ink = colViolet
		}
		if target != "" {
			label += "  ·  " + target
			ink = colAmber
		}
		if deadlocked && lane.InCycle {
			ink = colCrimson
		}
		if target != "" || lane.Path == current.Worker || (deadlocked && lane.InCycle) {
			clipped.FillRect(laneR, withAlpha(ink, 20))
			clipped.FillRect(ggui.Rct(ggui.Pt(laneR.Origin.X, s.headerBottom-2), ggui.Sz(spacing, 2)), ink)
		}
		label = fit(clipped, t, 12, label, spacing-40)
		left := x - clipped.TextWidth(label, t.Mono.Font, 12)/2
		if target != "" && !deadlocked {
			left += 9
			waitSpinner(clipped, left-15, headY+24, phase, ink)
		}
		clipped.DrawText(label, t.Mono.Font, 12, ggui.Pt(left, headY+18), ink)
		clipped.StrokeLine(ggui.Pt(x, s.headerBottom), ggui.Pt(x, rowsBottomY), 1.3, withAlpha(t.MutedFg, 74))
	}
	clipped = clipped.Clip(ggui.Rct(ggui.Pt(r.Origin.X, s.headerBottom), ggui.Sz(r.Size.W, max(0, r.Origin.Y+r.Size.H-s.headerBottom))))
	// Project the original intervals onto the filtered, revealed rows.
	// A worker can hold one lock while waiting for another.
	edge := func(idx int) float64 {
		pos, found := slices.BinarySearch(rows, idx)
		y := r.Origin.Y + schedTopH + float64(pos)*schedRowH
		if found {
			y += schedRowH / 2
		}
		return y
	}
	for _, span := range s.held {
		y1, y2 := edge(span.start), edge(span.end)
		if y2 > y1 {
			x := s.laneX(r, s.laneIndex(span.worker)) - 10
			clipped.StrokeLine(ggui.Pt(x, y1), ggui.Pt(x, y2), 4, withAlpha(colGreen, 175))
		}
	}

	if len(rows) == 0 {
		clipped.DrawText(s.model.tr("No schedule events match this filter."), t.Text.Font, 13, ggui.Pt(r.Origin.X+20, r.Origin.Y+schedTopH+12), t.MutedFg)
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
			if blocked := s.blockedStateAt(origIdx); len(blocked) > 0 {
				for li, lane := range s.lanes {
					if blocked[lane.Path] != "" {
						lx := s.laneX(r, li)
						shadeCol := colAmber
						if deadlocked && lane.InCycle {
							shadeCol = colCrimson
						}
						clipped.FillRect(ggui.Rct(ggui.Pt(lx-5, y0), ggui.Sz(10, schedRowH)), withAlpha(shadeCol, 45))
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
			paint := func(glyph *ggui.Canvas) {
				switch {
				case strings.EqualFold(ev.Kind, "switch"):
					var switchCol color.Color = withAlpha(t.MutedFg, 185)
					strokeW := 1.5
					lbl := s.model.tr("switch")
					if ev.Preempted {
						switchCol = colAmber
						strokeW = 2.1
						lbl = s.model.tr("PREEMPT")
					}
					if prevIdx >= 0 && curIdx >= 0 && prevIdx != curIdx {
						x1, x2 := s.laneX(r, prevIdx), s.laneX(r, curIdx)
						drawLink(glyph, x1, x2, cy, strokeW, 1, switchCol, false)
						midLbl := fit(glyph, t, 11, lbl, math.Abs(x2-x1)-26)
						if midLbl != "" {
							eventPill(glyph, t, (x1+x2)/2, cy, midLbl, switchCol)
						}
					} else if prevIdx >= 0 && curIdx >= 0 && prevIdx == curIdx {
						// Clean self-loop switch badge (avoid zero-length arrow).
						cx := s.laneX(r, curIdx)
						selfLbl := lbl + s.model.tr(" (self)")
						glyph.StrokeRoundRect(ggui.Rct(ggui.Pt(cx-12, cy-11), ggui.Sz(24, 22)), 0, 1.4, switchCol)
						eventPill(glyph, t, cx, cy, fit(glyph, t, 11, selfLbl, spacing-10), switchCol)
					} else if curIdx >= 0 {
						cx := s.laneX(r, curIdx)
						dispLbl := s.model.tr("dispatch")
						if ev.Preempted {
							dispLbl = s.model.tr("PREEMPT")
						}
						eventPill(glyph, t, cx, cy, fit(glyph, t, 11, dispLbl, spacing-10), switchCol)
					} else {
						glyph.DrawText(lbl, t.Mono.Font, 11, ggui.Pt(r.Origin.X+schedStepW+12, cy-5.5), switchCol)
					}

				case strings.EqualFold(ev.Kind, "deadlock") && curIdx < 0:
					glyph.StrokeLine(ggui.Pt(r.Origin.X+schedStepW, cy), ggui.Pt(r.Origin.X+schedStepW+r.Size.W-schedStepW-14, cy), 1.4, withAlpha(colCrimson, 160))
					lbl := s.model.tr("DEADLOCK")
					if ev.Detail != "" {
						lbl += "  " + ev.Detail
					}
					lbl = fit(glyph, t, 11, lbl, r.Size.W-schedStepW-44)
					eventPill(glyph, t, r.Origin.X+schedStepW+(r.Size.W-schedStepW)/2, cy, lbl, colCrimson)

				case curIdx >= 0:
					cx := s.laneX(r, curIdx)
					markerW := spacing - 12
					if origIdx == selectedOrig && waiting[ev.Worker] != "" && !deadlocked {
						waitSpinner(glyph, cx+min(74, spacing/2-10), cy, phase, colAmber)
						markerW = min(120, spacing-40)
					}
					drawSchedMarker(glyph, t, cx, cy, markerW, ev, accent)

				default:
					lbl := ev.Kind
					if ev.LockID != "" {
						lbl += " " + ev.LockID
					}
					if ev.Detail != "" {
						lbl += "  " + ev.Detail
					}
					glyph.DrawText(fit(glyph, t, 11, lbl, r.Size.W-schedStepW-24), t.Mono.Font, 11, ggui.Pt(r.Origin.X+schedStepW+12, cy-5.5), colSky)
				}
			}
			if rowIdx != cursor || s.env.ReducedMotion() {
				paint(clipped)
				continue
			}
			// Composite each event once. Arrow, label and arrowhead share a
			// midpoint, while a single marker stays centered on its worker.
			center := r.Origin.X + (r.Size.W+schedStepW)/2
			if curIdx >= 0 {
				center = s.laneX(r, curIdx)
				if strings.EqualFold(ev.Kind, "switch") && prevIdx >= 0 {
					center = (center + s.laneX(r, prevIdx)) / 2
				}
			}
			opts := schedEntrance(rowR, ggui.Pt(center, cy), pc.Get(s.anim.phase))
			if opts.Fade == 0 {
				paint(clipped)
			} else {
				clipped.Layer(opts, paint)
			}
		}
	}

	// 4. Deadlock wait-for cycle visualization row at bottom.
	if s.sched.Deadlock && !drawing {
		dy := rowsBottomY + 4
		bounds, bounded := clipped.ClipBounds()
		if !bounded || (dy+schedDeadlockH >= bounds.Origin.Y && dy <= bounds.Origin.Y+bounds.Size.H) {
			panelR := ggui.Rct(ggui.Pt(r.Origin.X+1, dy), ggui.Sz(r.Size.W-2, schedDeadlockH-4))
			clipped.FillRect(panelR, withAlpha(colCrimson, 24))
			clipped.StrokeLine(ggui.Pt(r.Origin.X, dy), ggui.Pt(r.Origin.X+r.Size.W, dy), 1.5, colCrimson)

			if len(s.sched.DeadlockCycle) >= 2 {
				title := s.model.tr("DEADLOCK WAIT-FOR CYCLE:  ") + strings.Join(s.sched.DeadlockCycle, " → ")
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
						clipped.StrokeRoundRect(ggui.Rct(ggui.Pt(x1-14, ey-10), ggui.Sz(28, 20)), 0, 2, colCrimson)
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
							clipped.FillRect(lr, t.Bg)
							clipped.StrokeRoundRect(lr, 0, 1, colCrimson)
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
				clipped.DrawText(s.model.tr("DEADLOCK DETECTED  ·  No lock wait-for cycle captured"), t.Mono.Font, 12, ggui.Pt(r.Origin.X+16, dy+14), colCrimson)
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
				sub := s.model.tr("All goroutines blocked / asleep")
				if len(blockedSummary) > 0 {
					sub = s.model.tr("Blocked workers: ") + strings.Join(blockedSummary, ", ")
				}
				clipped.DrawText(fit(clipped, t, 11, sub, r.Size.W-32), t.Mono.Font, 11, ggui.Pt(r.Origin.X+16, dy+40), t.Fg)
			}
		}
	}

	s.FocusRing(dst, r, 0, t.Ring)
}
