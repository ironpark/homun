package ui

import (
	"fmt"
	"math"
	"strings"
	"time"
)

func (b *svgBuilder) renderHeader(doc *Document, opts SVGOptions, sections []string) {
	x := float64(svgPadX)
	w := b.innerWidth()
	y0 := b.y

	title := resolveDocTitle(doc, opts)
	badge, tone, failure, replay := resolveDocMeta(doc, opts)

	maxCols := max(48, int((w-48)/7.0))
	failLines := svgWrap(failure, maxCols, 3)

	h := 56.0
	if len(failLines) > 0 {
		h += 18.0 + float64(len(failLines))*16.0
	}
	if replay != "" {
		h += 30.0
	}

	b.rect(x, y0, w, h, 8, "card")

	// Status badge + title + right-aligned section badges.
	badgeW := b.pill(x+16, y0+26, badge, tone, true, "")
	secTotalW := 0.0
	for _, s := range sections {
		secTotalW += max(34.0, float64(len(s))*6.5+16) + 6
	}
	titleX := x + 16 + badgeW + 12
	availTitleW := max(120.0, w-16-badgeW-12-secTotalW-24)
	titleChars := max(16, int(availTitleW/8.5))
	b.text(titleX, y0+31, svgTruncate(title, titleChars), "sans bold", 15, "start", title)

	sx := x + w - 16
	for i := len(sections) - 1; i >= 0; i-- {
		s := sections[i]
		pw := max(34.0, float64(len(s))*6.5+16)
		sx -= pw
		b.pill(sx, y0+26, s, "slate", true, "")
		sx -= 6
	}

	cy := y0 + 50
	if len(failLines) > 0 {
		boxH := 12.0 + float64(len(failLines))*16.0
		b.rectWithTitle(x+16, cy, w-32, boxH, 5, "callout-red", "", failure)
		for i, line := range failLines {
			b.text(x+26, cy+16+float64(i)*16, line, "mono c-red", 11.5, "start", "")
		}
		cy += boxH + 8
	}
	if replay != "" {
		full := "HOMUN_REPLAY=" + replay
		shown := svgTruncate(full, max(36, int((w-52)/6.6)))
		b.rectWithTitle(x+16, cy, w-32, 22, 4, "card-alt", "", full)
		b.text(x+24, cy+14.5, shown, "mono muted", 10.5, "start", full)
	}
	b.y = y0 + h
}

const (
	maxSVGDSTNodes   = 32
	maxSVGLinOps     = 200
	maxSVGSchedLanes = 24
	maxSVGDisks      = 16
)

func (b *svgBuilder) renderDSTSection(dst *DSTTrace) {
	x := float64(svgPadX)
	w := b.innerWidth()
	y0 := b.y

	allNodes := collectDSTNodes(dst)
	omittedNodes := 0
	nodes := allNodes
	if len(nodes) > maxSVGDSTNodes {
		omittedNodes = len(nodes) - maxSVGDSTNodes
		nodes = nodes[:maxSVGDSTNodes]
	}
	totalEv := len(dst.Events)
	startIdx := 0
	if totalEv > b.maxEvents {
		startIdx = totalEv - b.maxEvents
	}
	visible := dst.Events[startIdx:]
	omittedBefore := startIdx + dst.OmittedEvents

	const (
		headerH   = 44.0
		omitH     = 24.0
		nodeHdrH  = 34.0
		rowH      = 28.0
		gutterW   = 92.0
		bottomPad = 18.0
	)

	cardH := headerH + nodeHdrH + bottomPad
	if omittedBefore > 0 || omittedNodes > 0 {
		cardH += omitH
	}
	if len(nodes) == 0 || len(visible) == 0 {
		cardH += 44
	} else {
		cardH += float64(len(visible))*rowH + 8
		if len(visible) > 12 {
			cardH += nodeHdrH
		}
	}

	b.rect(x, y0, w, cardH, 8, "card")

	// Section header + stats pills.
	b.text(x+16, y0+27, "DST Network Sequence", "sans bold", 13.5, "start", "")
	dropped := dst.Stats.Dropped + dst.Stats.DroppedCut + dst.Stats.DroppedCrashed + dst.Stats.DroppedFull
	statPills := []struct {
		label string
		tone  string
	}{
		{fmt.Sprintf("events %d", totalEv), "slate"},
		{fmt.Sprintf("sent %d", dst.Stats.Sent), "blue"},
		{fmt.Sprintf("delivered %d", dst.Stats.Delivered), "green"},
	}
	if dropped > 0 {
		statPills = append(statPills, struct{ label, tone string }{fmt.Sprintf("dropped %d", dropped), "red"})
	}
	if dst.Stats.Cuts > 0 {
		statPills = append(statPills, struct{ label, tone string }{fmt.Sprintf("cuts %d", dst.Stats.Cuts), "amber"})
	}
	if dst.Stats.Crashes > 0 {
		statPills = append(statPills, struct{ label, tone string }{fmt.Sprintf("crashes %d", dst.Stats.Crashes), "red"})
	}
	if dst.Stats.Duplicated > 0 {
		statPills = append(statPills, struct{ label, tone string }{fmt.Sprintf("dups %d", dst.Stats.Duplicated), "violet"})
	}
	px := x + w - 16
	for i := len(statPills) - 1; i >= 0; i-- {
		p := statPills[i]
		pw := max(34.0, float64(len(p.label))*6.5+16)
		if px-pw < x+210 {
			break
		}
		px -= pw
		b.pill(px, y0+22, p.label, p.tone, true, "")
		px -= 6
	}
	b.line(x, y0+headerH, x+w, y0+headerH, "grid", 1, "", "")

	cy := y0 + headerH
	if omittedBefore > 0 || omittedNodes > 0 {
		b.rect(x+12, cy+3, w-24, omitH-6, 4, "callout-amber")
		var parts []string
		if omittedBefore > 0 {
			parts = append(parts, fmt.Sprintf("%d earlier events omitted (showing last %d of %d retained)", omittedBefore, len(visible), totalEv))
		}
		if omittedNodes > 0 {
			parts = append(parts, fmt.Sprintf("%d nodes omitted (showing first %d of %d)", omittedNodes, len(nodes), len(allNodes)))
		}
		b.text(x+w/2, cy+15.5, "… "+strings.Join(parts, " · "), "mono c-amber", 10.5, "middle", "")
		cy += omitH
	}

	if len(nodes) == 0 || len(visible) == 0 {
		b.text(x+w/2, cy+38, "No DST events recorded.", "sans muted", 12, "middle", "")
		b.y = y0 + cardH
		return
	}

	plotX := x + gutterW
	plotW := w - gutterW - 24
	nodeX := make(map[string]float64, len(nodes))
	colW := plotW / float64(len(nodes))
	for i, n := range nodes {
		nodeX[n] = plotX + (float64(i)+0.5)*colW
	}

	drawNodeHeaders := func(hy float64) {
		for _, n := range nodes {
			b.centeredPill(nodeX[n], hy+nodeHdrH/2, min(110.0, colW-8), n, "slate", true, "node "+n)
		}
	}
	drawNodeHeaders(cy)

	eventsTop := cy + nodeHdrH
	eventsBottom := eventsTop + float64(len(visible))*rowH

	// Draw zebra row stripes before lifelines so lifelines stay continuous.
	for i := range visible {
		if i%2 == 1 {
			b.rect(x+2, eventsTop+float64(i)*rowH, w-4, rowH, 0, "card-alt")
		}
	}

	// Track crashed state per node across the visible window to style lifelines.
	crashed := make(map[string]bool)
	if startIdx > 0 {
		for _, n := range TopologyAt(dst, startIdx-1).Crashed {
			crashed[n] = true
		}
	}
	// Pre-compute crashed segments per node for clean vertical lifelines.
	segStart := make(map[string]float64, len(nodes))
	for _, n := range nodes {
		segStart[n] = eventsTop
	}
	for i, ev := range visible {
		ry := eventsTop + (float64(i)+0.5)*rowH
		if ev.Kind == "CRASH" && !crashed[ev.From] {
			if nx, ok := nodeX[ev.From]; ok {
				b.line(nx, segStart[ev.From], nx, ry, "lifeline", 1.5, "", "")
				segStart[ev.From] = ry
			}
			crashed[ev.From] = true
		} else if ev.Kind == "RESTART" && crashed[ev.From] {
			if nx, ok := nodeX[ev.From]; ok {
				b.line(nx, segStart[ev.From], nx, ry, "lifeline-down", 1.5, "", "")
				segStart[ev.From] = ry
			}
			crashed[ev.From] = false
		}
	}
	for _, n := range nodes {
		cls := "lifeline"
		if crashed[n] {
			cls = "lifeline-down"
		}
		b.line(nodeX[n], segStart[n], nodeX[n], eventsBottom, cls, 1.5, "", "")
	}

	// Draw events row-by-row.
	for i, ev := range visible {
		ry := eventsTop + (float64(i)+0.5)*rowH
		b.text(x+gutterW-10, ry+3.5, svgFormatDur(ev.At), "mono dim", 10, "end", fmt.Sprintf("event #%d at %s", startIdx+i+1, svgFormatDur(ev.At)))

		tip := formatDSTTooltip(startIdx+i+1, ev)
		xFrom, hasFrom := nodeX[ev.From]
		xTo, hasTo := nodeX[ev.To]

		switch {
		case ev.Kind == "ADVANCE":
			b.line(plotX, ry, plotX+plotW, ry, "grid", 1, "4 3", "")
			lbl := "ADVANCE " + ev.Detail
			b.centeredPill(plotX+plotW/2, ry, 180, lbl, "slate", true, tip)

		case ev.Kind == "CRASH" && hasFrom:
			b.centeredPill(xFrom, ry, min(110.0, colW-4), "✕ CRASH", "red", true, tip)

		case ev.Kind == "RESTART" && hasFrom:
			b.centeredPill(xFrom, ry, min(116.0, colW-4), "↻ RESTART", "green", true, tip)

		case (ev.Kind == "CUT" || ev.Kind == "HEAL" || ev.Kind == "DELAY") && hasFrom && hasTo:
			tone := "amber"
			if ev.Kind == "CUT" {
				tone = "red"
			} else if ev.Kind == "HEAL" {
				tone = "green"
			}
			b.line(xFrom, ry, xTo, ry, "s-"+tone, 1.4, "5 3", "")
			lbl := ev.Kind
			if ev.Detail != "" {
				lbl += " " + ev.Detail
			}
			b.centeredPill((xFrom+xTo)/2, ry, max(76.0, math.Abs(xTo-xFrom)-10), lbl, tone, true, tip)

		case strings.HasPrefix(ev.Kind, "DROP") && hasFrom && hasTo:
			midX := xFrom + (xTo-xFrom)*0.72
			b.line(xFrom, ry, midX, ry, "s-red", 1.5, "4 3", "")
			// Red cross mark at drop point.
			b.line(midX-4, ry-4, midX+4, ry+4, "s-red", 1.8, "", "")
			b.line(midX-4, ry+4, midX+4, ry-4, "s-red", 1.8, "", "")
			lbl := dstEventLabel(ev)
			maxC := max(12, int(math.Abs(xTo-xFrom)/6.5))
			b.text((xFrom+midX)/2, ry-5, svgTruncate(lbl, maxC), "mono c-red", 9.5, "middle", tip)

		case (ev.Kind == "SEND" || ev.Kind == "DELIVER" || ev.Kind == "DUP") && hasFrom && hasTo:
			tone := "blue"
			if ev.Kind == "DELIVER" {
				tone = "green"
			} else if ev.Kind == "DUP" {
				tone = "violet"
			}
			if ev.From == ev.To {
				d := fmt.Sprintf("M %.1f %.1f C %.1f %.1f %.1f %.1f %.1f %.1f", xFrom, ry-5, xFrom+34, ry-10, xFrom+34, ry+10, xFrom+3, ry+5)
				b.path(d, "s-"+tone, 1.6, "", "arrow-"+tone)
				b.text(xFrom+38, ry+3, svgTruncate(dstEventLabel(ev), 24), "mono c-"+tone, 9.5, "start", tip)
			} else {
				xEnd := xTo
				if xTo > xFrom {
					xEnd -= 4
				} else {
					xEnd += 4
				}
				b.line(xFrom, ry, xEnd, ry, "s-"+tone, 1.6, "", "arrow-"+tone)
				lbl := dstEventLabel(ev)
				maxC := max(14, int(math.Abs(xTo-xFrom)/6.2))
				b.text((xFrom+xTo)/2, ry-5, svgTruncate(lbl, maxC), "mono c-"+tone, 9.5, "middle", tip)
			}

		default:
			cx := plotX + plotW/2
			if hasFrom {
				cx = xFrom
			}
			b.centeredPill(cx, ry, 180, dstEventLabel(ev), "slate", true, tip)
		}
	}

	if len(visible) > 12 {
		drawNodeHeaders(eventsBottom + 4)
	}
	b.y = y0 + cardH
}

func collectDSTNodes(dst *DSTTrace) []string {
	seen := make(map[string]bool, len(dst.Nodes))
	out := make([]string, 0, len(dst.Nodes))
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range dst.Nodes {
		add(n)
	}
	for _, ev := range dst.Events {
		add(ev.From)
		add(ev.To)
	}
	return out
}

func dstEventLabel(ev TraceEvent) string {
	var prefix string
	if ev.ID > 0 {
		prefix = fmt.Sprintf("#%d ", ev.ID)
	}
	if ev.Detail != "" {
		return prefix + ev.Detail
	}
	return strings.TrimSpace(prefix + ev.Kind)
}

func formatDSTTooltip(seq int, ev TraceEvent) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "#%d %s %s", seq, svgFormatDur(ev.At), ev.Kind)
	if ev.From != "" || ev.To != "" {
		fmt.Fprintf(&sb, " %s->%s", ev.From, ev.To)
	}
	if ev.ID > 0 {
		fmt.Fprintf(&sb, " id=%d", ev.ID)
	}
	if ev.Detail != "" {
		sb.WriteString(" · " + ev.Detail)
	}
	if ev.Location != "" {
		sb.WriteString(" @ " + ev.Location)
	}
	return sb.String()
}

func (b *svgBuilder) renderLinearizeSection(lin *LinearizeTrace) {
	x := float64(svgPadX)
	w := b.innerWidth()
	y0 := b.y

	omittedOps := 0
	if len(lin.Operations) > maxSVGLinOps {
		omittedOps = len(lin.Operations) - maxSVGLinOps
		copied := *lin
		copied.Operations = lin.Operations[:maxSVGLinOps]
		lin = &copied
	}

	layout := layoutLinear(lin)
	prefixStep := make(map[int]int, len(lin.BestPrefix))
	for i, opIdx := range lin.BestPrefix {
		prefixStep[opIdx] = i + 1
	}
	blockedErr := make(map[int]string, len(lin.Blocked))
	for _, bl := range lin.Blocked {
		blockedErr[bl.OpIdx] = bl.Err
	}

	const (
		headerH   = 44.0
		axisH     = 26.0
		gutterW   = 68.0
		trackH    = 28.0
		workerPad = 6.0
		bottomPad = 16.0
	)
	workers := layout.workers()
	totalTracks := layout.first[workers]
	plotH := float64(totalTracks)*trackH + float64(workers)*2*workerPad

	// Prepare diagnostic callout lines below the timeline.
	var diagLines []string
	if omittedOps > 0 {
		diagLines = append(diagLines, fmt.Sprintf("… %d operations omitted (showing first %d of %d)", omittedOps, len(lin.Operations), len(lin.Operations)+omittedOps))
	}
	if lin.Reason != "" {
		diagLines = append(diagLines, lin.Reason)
	}
	maxBlockedShown := min(len(lin.Blocked), 6)
	for i := 0; i < maxBlockedShown; i++ {
		bl := lin.Blocked[i]
		diagLines = append(diagLines, fmt.Sprintf("Blocked Op #%d: %s", bl.OpIdx, bl.Err))
	}
	if len(lin.Blocked) > maxBlockedShown {
		diagLines = append(diagLines, fmt.Sprintf("… +%d more blocked operations", len(lin.Blocked)-maxBlockedShown))
	}
	diagH := 0.0
	if len(diagLines) > 0 {
		diagH = 22.0 + float64(len(diagLines))*16.0 + 10.0
	}

	cardH := headerH + axisH + plotH + diagH + bottomPad
	b.rect(x, y0, w, cardH, 8, "card")

	// Section header.
	b.text(x+16, y0+27, "Linearizability Timeline", "sans bold", 13.5, "start", "")
	verdictTone := "slate"
	switch lin.Verdict {
	case "non-linearizable":
		verdictTone = "red"
	case "linearizable":
		verdictTone = "green"
	case "unknown":
		verdictTone = "amber"
	}
	pills := []struct {
		label string
		tone  string
	}{
		{lin.Verdict, verdictTone},
		{fmt.Sprintf("workers %d", lin.Workers), "slate"},
		{fmt.Sprintf("ops %d", len(lin.Operations)), "blue"},
		{fmt.Sprintf("prefix %d", len(lin.BestPrefix)), "green"},
	}
	if len(lin.Blocked) > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("blocked %d", len(lin.Blocked)), "red"})
	}
	if lin.Clock != "" {
		pills = append(pills, struct{ label, tone string }{lin.Clock + " clock", "violet"})
	}
	px := x + w - 16
	for i := len(pills) - 1; i >= 0; i-- {
		p := pills[i]
		if p.label == "" {
			continue
		}
		pw := max(34.0, float64(len(p.label))*6.5+16)
		if px-pw < x+210 {
			break
		}
		px -= pw
		b.pill(px, y0+22, p.label, p.tone, true, "")
		px -= 6
	}
	b.line(x, y0+headerH, x+w, y0+headerH, "grid", 1, "", "")

	plotX := x + gutterW
	plotW := w - gutterW - 20
	axisY := y0 + headerH + axisH
	plotTop := axisY

	// Time axis ticks.
	const ticks = 4
	for i := 0; i <= ticks; i++ {
		frac := float64(i) / float64(ticks)
		tx := plotX + frac*plotW
		tVal := (layout.end/time.Duration(ticks))*time.Duration(i) + (layout.end%time.Duration(ticks))*time.Duration(i)/time.Duration(ticks)
		anchor := "middle"
		if i == 0 {
			anchor = "start"
		} else if i == ticks {
			anchor = "end"
		}
		b.text(tx, y0+headerH+17, svgFormatDur(tVal), "mono dim", 9.5, anchor, "")
		b.line(tx, plotTop, tx, plotTop+plotH, "grid", 1, "2 3", "")
	}
	b.line(plotX, plotTop, plotX+plotW, plotTop, "axis", 1, "", "")

	// Worker lanes.
	for wi := range workers {
		ly := plotTop + layout.workerY(wi, trackH)
		lh := float64(layout.first[wi+1]-layout.first[wi])*trackH + 2*workerPad
		if wi%2 == 1 {
			b.rect(x+2, ly, w-4, lh, 0, "card-alt")
		}
		b.line(x, ly+lh, x+w, ly+lh, "grid", 1, "", "")
		b.text(x+16, ly+lh/2+4, fmt.Sprintf("W%d", wi), "mono bold muted", 11, "start", "")
	}

	// Operation bars.
	for _, op := range lin.Operations {
		if op.Worker < 0 || op.Worker >= workers {
			continue
		}
		left := plotX + layout.fraction(op.Call)*plotW
		right := max(left+10.0, plotX+layout.fraction(op.Return)*plotW)
		if right > plotX+plotW {
			right = plotX + plotW
		}
		bw := max(8.0, right-left)
		cy := plotTop + layout.center(op, trackH)
		bh := 20.0

		tone := "blue"
		dash := ""
		tag := ""
		if step, ok := prefixStep[op.Idx]; ok {
			tone = "green"
			tag = fmt.Sprintf("#%d ", step)
		} else if _, isBlocked := blockedErr[op.Idx]; isBlocked {
			tone = "red"
			tag = "! "
		} else if op.Incomplete {
			tone = "amber"
			dash = "4 3"
			tag = "? "
		}

		tip := fmt.Sprintf("Op #%d (W%d) [%s .. %s] %s", op.Idx, op.Worker, svgFormatDur(op.Call), svgFormatDur(op.Return), op.Label)
		if step, ok := prefixStep[op.Idx]; ok {
			tip += fmt.Sprintf(" · BestPrefix step #%d", step)
		}
		if errMsg, ok := blockedErr[op.Idx]; ok {
			tip += " · BLOCKED: " + errMsg
		}
		if op.Incomplete {
			tip += " · INCOMPLETE"
		}
		if op.Location != "" {
			tip += " @ " + op.Location
		}

		b.rectWithTitle(left, cy-bh/2, bw, bh, 4, "pill-"+tone, dash, tip)

		label := tag + op.Label
		innerCols := int((bw - 10) / 6.3)
		if innerCols >= 6 {
			b.text(left+6, cy+3.5, svgTruncate(label, innerCols), "mono c-"+tone, 10, "start", tip)
		} else {
			// Place label outside right if space permits, else inside short tag.
			rightSpace := int((plotX + plotW - right - 6) / 6.3)
			if rightSpace >= 8 {
				b.text(right+5, cy+3.5, svgTruncate(label, rightSpace), "mono c-"+tone, 9.5, "start", tip)
			} else if tag != "" {
				b.text(left+bw/2, cy+3.5, strings.TrimSpace(tag), "mono bold c-"+tone, 9.5, "middle", tip)
			}
		}
	}

	if len(diagLines) > 0 {
		dy := plotTop + plotH + 10
		boxH := 14.0 + float64(len(diagLines))*16.0
		cls := "callout-red"
		txtCls := "mono c-red"
		if lin.Verdict == "unknown" {
			cls = "callout-amber"
			txtCls = "mono c-amber"
		}
		b.rect(x+14, dy, w-28, boxH, 5, cls)
		maxDiagCols := max(48, int((w-52)/6.6))
		for i, line := range diagLines {
			b.text(x+24, dy+17+float64(i)*16, svgTruncate(line, maxDiagCols), txtCls, 10.5, "start", line)
		}
	}

	b.y = y0 + cardH
}

func (b *svgBuilder) renderSchedSection(sched *SchedTrace) {
	x := float64(svgPadX)
	w := b.innerWidth()
	y0 := b.y

	allLanes, laneIdx := deriveSchedLanes(sched)
	omittedLanes := 0
	lanes := allLanes
	if len(lanes) > maxSVGSchedLanes {
		omittedLanes = len(lanes) - maxSVGSchedLanes
		lanes = lanes[:maxSVGSchedLanes]
		laneIdx = make(map[string]int, len(lanes))
		for i, lane := range lanes {
			laneIdx[lane.Path] = i
		}
	}
	totalEv := len(sched.Events)
	startIdx := 0
	if totalEv > b.maxEvents {
		startIdx = totalEv - b.maxEvents
	}
	visible := sched.Events[startIdx:]
	omittedBefore := startIdx + sched.OmittedEvents

	const (
		headerH    = 44.0
		deadlockH  = 38.0
		warnRowH   = 22.0
		omitH      = 24.0
		laneHdrH   = 32.0
		rowH       = 26.0
		gutterW    = 76.0
		workerRowH = 20.0
		bottomPad  = 16.0
	)

	maxWarns := min(len(sched.LockOrderWarnings), 4)
	maxWorkersTable := min(len(sched.Workers), 12)

	cardH := headerH + bottomPad
	if sched.Deadlock {
		cardH += deadlockH + 8
	}
	if maxWarns > 0 {
		cardH += float64(maxWarns)*warnRowH + 14
	}
	if omittedBefore > 0 || omittedLanes > 0 {
		cardH += omitH
	}
	if len(lanes) > 0 && len(visible) > 0 {
		cardH += laneHdrH + float64(len(visible))*rowH + 10
	} else if len(visible) == 0 {
		cardH += 38
	}
	if maxWorkersTable > 0 {
		cardH += 28 + float64(maxWorkersTable)*workerRowH + 8
	}

	b.rect(x, y0, w, cardH, 8, "card")

	// Section header + stats pills.
	b.text(x+16, y0+27, "Concurrency Schedule", "sans bold", 13.5, "start", "")
	pills := []struct {
		label string
		tone  string
	}{
		{fmt.Sprintf("steps %d", sched.Steps), "slate"},
		{fmt.Sprintf("preemptions %d", sched.Preemptions), "violet"},
		{fmt.Sprintf("goroutines %d", max(sched.Goroutines, len(lanes))), "blue"},
	}
	if sched.PCTDepth > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("PCT d=%d", sched.PCTDepth), "slate"})
	}
	if sched.Deadlock {
		pills = append(pills, struct{ label, tone string }{"DEADLOCK", "red"})
	}
	if len(sched.LockOrderWarnings) > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("lock-order %d", len(sched.LockOrderWarnings)), "amber"})
	}
	px := x + w - 16
	for i := len(pills) - 1; i >= 0; i-- {
		p := pills[i]
		pw := max(34.0, float64(len(p.label))*6.5+16)
		if px-pw < x+200 {
			break
		}
		px -= pw
		b.pill(px, y0+22, p.label, p.tone, true, "")
		px -= 6
	}
	b.line(x, y0+headerH, x+w, y0+headerH, "grid", 1, "", "")

	cy := y0 + headerH

	// Deadlock cycle banner.
	if sched.Deadlock {
		cy += 8
		b.rect(x+14, cy, w-28, deadlockH, 5, "callout-red")
		if len(sched.DeadlockCycle) > 0 {
			cycleStr := "DEADLOCK WAIT-FOR CYCLE:  " + strings.Join(sched.DeadlockCycle, " → ")
			b.text(x+26, cy+23, svgTruncate(cycleStr, max(44, int((w-56)/7.0))), "mono bold c-red", 11.5, "start", cycleStr)
		} else {
			b.text(x+26, cy+23, "DEADLOCK DETECTED · inspect blocked worker states below", "mono bold c-red", 11.5, "start", "")
		}
		cy += deadlockH
	}

	// Lock-order inversion warnings.
	if maxWarns > 0 {
		cy += 8
		boxH := float64(maxWarns)*warnRowH + 6
		b.rect(x+14, cy, w-28, boxH, 5, "callout-amber")
		maxCols := max(48, int((w-56)/6.6))
		for i := 0; i < maxWarns; i++ {
			lw := sched.LockOrderWarnings[i]
			msg := fmt.Sprintf("Lock-order warning: %s ↔ %s  (w[%s] %s vs w[%s] %s)", lw.LockA, lw.LockB, lw.Worker1, lw.Site1, lw.Worker2, lw.Site2)
			b.text(x+24, cy+16+float64(i)*warnRowH, svgTruncate(msg, maxCols), "mono c-amber", 10.5, "start", msg)
		}
		cy += boxH
	}

	if omittedBefore > 0 || omittedLanes > 0 {
		b.rect(x+14, cy+3, w-28, omitH-6, 4, "callout-amber")
		var parts []string
		if omittedBefore > 0 {
			parts = append(parts, fmt.Sprintf("%d earlier schedule events omitted (showing last %d of %d retained)", omittedBefore, len(visible), totalEv))
		}
		if omittedLanes > 0 {
			parts = append(parts, fmt.Sprintf("%d goroutine lanes omitted (showing first %d of %d)", omittedLanes, len(lanes), len(allLanes)))
		}
		b.text(x+w/2, cy+15.5, "… "+strings.Join(parts, " · "), "mono c-amber", 10.5, "middle", "")
		cy += omitH
	}

	if len(lanes) > 0 && len(visible) > 0 {
		plotX := x + gutterW
		plotW := w - gutterW - 20
		colW := plotW / float64(len(lanes))
		laneX := make([]float64, len(lanes))
		for i, lane := range lanes {
			lx := plotX + (float64(i)+0.5)*colW
			laneX[i] = lx
			tone := "slate"
			if lane.InCycle {
				tone = "red"
			}
			lbl := "w[" + lane.Path + "]"
			tip := fmt.Sprintf("worker %s (state=%s prio=%d)", lane.Path, lane.Info.State, lane.Info.Priority)
			b.centeredPill(lx, cy+laneHdrH/2, min(116.0, colW-6), lbl, tone, true, tip)
		}
		evTop := cy + laneHdrH
		evBot := evTop + float64(len(visible))*rowH

		// Draw zebra row stripes before lifelines so lifelines stay continuous.
		for i := range visible {
			if i%2 == 1 {
				b.rect(x+2, evTop+float64(i)*rowH, w-4, rowH, 0, "card-alt")
			}
		}

		for i, lane := range lanes {
			cls := "lifeline"
			if lane.InCycle {
				cls = "lifeline-down"
			}
			b.line(laneX[i], evTop, laneX[i], evBot, cls, 1.5, "", "")
		}

		for i, ev := range visible {
			ry := evTop + (float64(i)+0.5)*rowH
			b.text(x+gutterW-10, ry+3.5, fmt.Sprintf("step %d", ev.Step), "mono dim", 9.8, "end", "")

			tip := formatSchedTooltip(ev)
			wi, hasW := laneIdx[ev.Worker]
			tone, lbl := schedEventToneAndLabel(ev)
			pillMaxW := min(132.0, colW-4)
			pillW := min(pillMaxW, max(32.0, float64(len(svgTruncate(lbl, max(6, int((pillMaxW-14)/6.5)))))*6.5+14))
			if ev.PrevWorker != "" && ev.PrevWorker != ev.Worker {
				if pi, hasP := laneIdx[ev.PrevWorker]; hasP && hasW {
					arrowTone := "slate"
					dash := "3 3"
					if ev.Preempted {
						arrowTone = "violet"
						dash = ""
					}
					x1, x2 := laneX[pi], laneX[wi]
					if x2 > x1 {
						x2 -= pillW/2 + 3
					} else {
						x2 += pillW/2 + 3
					}
					b.line(x1, ry, x2, ry, "s-"+arrowTone, 1.6, dash, "arrow-"+arrowTone)
					if ev.Preempted {
						b.text((laneX[pi]+laneX[wi])/2, ry-4, "PREEMPT", "mono bold c-violet", 8.8, "middle", tip)
					}
				}
			}

			if hasW {
				b.centeredPill(laneX[wi], ry, pillMaxW, lbl, tone, true, tip)
			}
		}
		cy = evBot + 10
	} else if len(visible) == 0 {
		b.text(x+w/2, cy+24, "No schedule events recorded.", "sans muted", 12, "middle", "")
		cy += 38
	}

	// Final worker states table.
	if maxWorkersTable > 0 {
		b.line(x+14, cy, x+w-14, cy, "grid", 1, "", "")
		cy += 16
		b.text(x+16, cy, "Final Worker States", "sans bold muted", 11, "start", "")
		cy += 10
		for i := 0; i < maxWorkersTable; i++ {
			wk := sched.Workers[i]
			ry := cy + float64(i)*workerRowH + 14
			stateTone := "muted"
			if strings.Contains(wk.State, "block") || strings.Contains(wk.State, "deadlock") {
				stateTone = "c-red"
			} else if wk.State == "runnable" || wk.State == "running" {
				stateTone = "c-green"
			}
			b.text(x+20, ry, "w["+wk.Path+"]", "mono bold", 10.5, "start", "")
			b.text(x+110, ry, fmt.Sprintf("prio=%d", wk.Priority), "mono dim", 10, "start", "")
			b.text(x+185, ry, wk.State, "mono "+stateTone, 10.5, "start", "")
			if wk.WaitingOn != "" {
				b.text(x+320, ry, "wait="+wk.WaitingOn, "mono c-amber", 10.5, "start", "")
			}
			if wk.Location != "" {
				maxLoc := max(24, int((w-440)/6.4))
				b.text(x+430, ry, svgTruncate(wk.Location, maxLoc), "mono dim", 10, "start", wk.Location)
			}
		}
	}

	b.y = y0 + cardH
}

func schedEventToneAndLabel(ev SchedEvent) (tone, label string) {
	k := strings.ToLower(ev.Kind)
	switch {
	case strings.Contains(k, "deadlock") || strings.Contains(k, "panic") || strings.Contains(k, "violation"):
		tone = "red"
	case strings.HasPrefix(k, "block_") || k == "blocked" || k == "wait":
		tone = "amber"
	case ev.Preempted || strings.HasPrefix(k, "preempt"):
		tone = "violet"
	case k == "spawn" || k == "unlock" || k == "runlock" || k == "done":
		tone = "green"
	case strings.Contains(k, "lock") || strings.Contains(k, "send") || strings.Contains(k, "recv"):
		tone = "blue"
	default:
		tone = "slate"
	}
	label = ev.Kind
	if ev.LockID != "" {
		label += " " + ev.LockID
	}
	return tone, label
}

func formatSchedTooltip(ev SchedEvent) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "step %d · w[%s] · %s", ev.Step, ev.Worker, ev.Kind)
	if ev.PrevWorker != "" {
		fmt.Fprintf(&sb, " (from w[%s])", ev.PrevWorker)
	}
	if ev.Preempted {
		sb.WriteString(" [PREEMPTED]")
	}
	if ev.LockID != "" {
		sb.WriteString(" lock=" + ev.LockID)
	}
	if ev.Detail != "" {
		sb.WriteString(" · " + ev.Detail)
	}
	if ev.Location != "" {
		sb.WriteString(" @ " + ev.Location)
	}
	return sb.String()
}

func (b *svgBuilder) renderDiskSection(disks []DiskTrace) {
	limit := min(len(disks), maxSVGDisks)
	for i := range limit {
		if i > 0 {
			b.y += 14
		}
		b.renderSingleDisk(&disks[i])
	}
	if len(disks) > limit {
		b.y += 10
		x := float64(svgPadX)
		w := b.innerWidth()
		b.rect(x+14, b.y, w-28, 24, 4, "callout-amber")
		b.text(x+w/2, b.y+15.5, fmt.Sprintf("… %d additional disk traces omitted (showing first %d of %d)", len(disks)-limit, limit, len(disks)), "mono c-amber", 10.5, "middle", "")
		b.y += 24
	}
}

func (b *svgBuilder) renderSingleDisk(disk *DiskTrace) {
	x := float64(svgPadX)
	w := b.innerWidth()
	y0 := b.y

	totalEv := len(disk.Events)
	startIdx := 0
	if totalEv > b.maxEvents {
		startIdx = totalEv - b.maxEvents
	}
	visible := disk.Events[startIdx:]
	omittedBefore := startIdx + disk.OmittedEvents

	// Pre-count boot transitions to size the card accurately.
	type diskVisualRow struct {
		bootBanner bool
		bootNum    uint64
		ev         DiskEvent
	}
	var rows []diskVisualRow
	var prevBoot uint64
	for i, ev := range visible {
		if i > 0 && ev.Boot != prevBoot {
			rows = append(rows, diskVisualRow{bootBanner: true, bootNum: ev.Boot})
		}
		rows = append(rows, diskVisualRow{ev: ev})
		prevBoot = ev.Boot
	}

	const (
		headerH   = 44.0
		omitH     = 24.0
		rowH      = 24.0
		bottomPad = 14.0
	)
	cardH := headerH + bottomPad
	if omittedBefore > 0 {
		cardH += omitH
	}
	if len(rows) == 0 {
		cardH += 36
	} else {
		cardH += float64(len(rows))*rowH + 8
	}

	b.rect(x, y0, w, cardH, 8, "card")

	nodeName := disk.Node
	if nodeName == "" {
		nodeName = "disk"
	}
	hdr := fmt.Sprintf("Disk Trace · %s", nodeName)
	if disk.SectorSize > 0 {
		hdr += fmt.Sprintf(" (sector=%dB)", disk.SectorSize)
	}
	b.text(x+16, y0+27, hdr, "sans bold", 13.5, "start", "")

	pills := []struct {
		label string
		tone  string
	}{
		{fmt.Sprintf("writes %d (%dB)", disk.Stats.Writes, disk.Stats.BytesWritten), "blue"},
		{fmt.Sprintf("syncs %d+%d", disk.Stats.Syncs, disk.Stats.DirSyncs), "green"},
	}
	if disk.Stats.PowerLosses > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("power-loss %d", disk.Stats.PowerLosses), "red"})
	}
	if disk.Stats.DroppedDirtyOps > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("dropped-dirty %d", disk.Stats.DroppedDirtyOps), "red"})
	}
	if disk.Stats.TornWrites > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("torn %d", disk.Stats.TornWrites), "amber"})
	}
	if disk.Stats.Corruptions > 0 || disk.Stats.InjectedErrors > 0 {
		pills = append(pills, struct{ label, tone string }{fmt.Sprintf("faults %d", disk.Stats.Corruptions+disk.Stats.InjectedErrors), "violet"})
	}
	px := x + w - 16
	for i := len(pills) - 1; i >= 0; i-- {
		p := pills[i]
		pw := max(34.0, float64(len(p.label))*6.5+16)
		if px-pw < x+250 {
			break
		}
		px -= pw
		b.pill(px, y0+22, p.label, p.tone, true, "")
		px -= 6
	}
	b.line(x, y0+headerH, x+w, y0+headerH, "grid", 1, "", "")

	cy := y0 + headerH
	if omittedBefore > 0 {
		b.rect(x+14, cy+3, w-28, omitH-6, 4, "callout-amber")
		msg := fmt.Sprintf("… %d earlier disk events omitted (showing last %d of %d retained)", omittedBefore, len(visible), totalEv)
		b.text(x+w/2, cy+15.5, msg, "mono c-amber", 10.5, "middle", "")
		cy += omitH
	}

	if len(rows) == 0 {
		b.text(x+w/2, cy+22, "No disk events recorded.", "sans muted", 12, "middle", "")
		b.y = y0 + cardH
		return
	}

	cy += 4
	for i, r := range rows {
		ry := cy + float64(i)*rowH
		midY := ry + rowH/2
		if r.bootBanner {
			b.line(x+14, midY, x+w-14, midY, "s-red", 1.3, "6 4", "")
			b.centeredPill(x+w/2, midY, 220, fmt.Sprintf("⚡ POWER LOSS · BOOT #%d", r.bootNum), "red", true, "")
			continue
		}
		if i%2 == 1 {
			b.rect(x+2, ry, w-4, rowH, 0, "card-alt")
		}
		ev := r.ev
		tip := fmt.Sprintf("#%d boot=%d %s %s %s", ev.Seq, ev.Boot, ev.Kind, ev.Path, ev.Detail)
		if disk.HasClock {
			tip += " at " + svgFormatDur(ev.At)
		}
		if ev.Location != "" {
			tip += " @ " + ev.Location
		}

		b.text(x+18, midY+3.5, fmt.Sprintf("#%03d", ev.Seq), "mono dim", 10, "start", tip)
		nextX := x + 64
		if disk.HasClock {
			b.text(nextX, midY+3.5, svgFormatDur(ev.At), "mono dim", 10, "start", "")
			nextX += 72
		}

		tone := diskSVGTone(ev.Kind)
		b.centeredPill(nextX+44, midY, 88, ev.Kind, tone, true, tip)
		pathX := nextX + 98
		b.text(pathX, midY+3.5, svgTruncate(ev.Path, 26), "mono bold", 10.5, "start", ev.Path)

		detailX := pathX + 180
		detailW := x + w - 16 - detailX
		if detailW > 60 {
			detail := ev.Detail
			if ev.Location != "" {
				if detail != "" {
					detail += " · "
				}
				detail += ev.Location
			}
			b.text(detailX, midY+3.5, svgTruncate(detail, max(16, int(detailW/6.4))), "mono muted", 10, "start", tip)
		}
	}

	b.y = y0 + cardH
}

func diskSVGTone(kind string) string {
	switch diskGroup(kind) {
	case diskLoss:
		return "red"
	case diskFault:
		return "violet"
	case diskReboot:
		return "amber"
	case diskSync:
		return "green"
	case diskChange:
		return "blue"
	default:
		return "slate"
	}
}
