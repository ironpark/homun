package ui

import (
	"fmt"
	"image/color"
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

// Higher groups take precedence when multiple events share one pixel.
const (
	diskOther = iota
	diskChange
	diskSync
	diskReboot
	diskFault
	diskLoss
	diskGroupCount
)

func diskGroup(kind string) int {
	switch {
	case kind == "POWERLOSS":
		return diskLoss
	case matchesDiskFilter(kind, "Faults"):
		return diskFault
	case kind == "REBOOT":
		return diskReboot
	case matchesDiskFilter(kind, "Syncs"):
		return diskSync
	case matchesDiskFilter(kind, "Writes"):
		return diskChange
	default:
		return diskOther
	}
}

func diskColors(t *theme.Theme) [diskGroupCount]color.Color {
	green, blue, amber, red, violet, slate := palette(t)
	return [diskGroupCount]color.Color{slate, blue, green, amber, violet, red}
}

func diskColor(kind string, t *theme.Theme) color.Color {
	return diskColors(t)[diskGroup(kind)]
}

// The strip uses event order, including events with equal timestamps or no clock.
type diskStrip struct {
	ggui.Interactive
	m      *model
	anim   *reveal
	source ggui.Source[[]diskRow]
	rows   []diskRow
	track  ggui.Rect
	env    ggui.Env
	hover  int
	bins   []int
}

func newDiskStrip(m *model, anim *reveal, src ggui.Source[[]diskRow]) ggui.Widget {
	return ggui.Custom(func(mount *ggui.Mount) *diskStrip {
		d := &diskStrip{m: m, anim: anim, source: src, hover: -1}
		d.SetName(m.tr("Disk activity"))
		mount.Handle(ggui.Handlers{Pointer: d.pointer, Describe: func() ggui.SemanticsNode { return ggui.SemanticsNode{Role: ggui.RoleList, Name: d.SemanticName()} }})
		return d
	})
}

func (d *diskStrip) Layout(l *ggui.Layout, c ggui.Constraints) ggui.Size {
	l.Present()
	d.Sync()
	d.env = l.Env()
	rows := l.Get(d.source)
	if len(rows) != len(d.rows) || (len(rows) > 0 && &rows[0] != &d.rows[0]) {
		d.hover = -1
		d.bins = nil
	}
	d.rows = rows
	return c.Constrain(ggui.Sz(c.MaxW, 92))
}

func (d *diskStrip) pointer(u ggui.UI, ev ggui.PointerEvent) bool {
	handled := d.Pointer(ev, nil)
	pos := -1
	if ev.Kind != ggui.PointerExit && d.track.Contains(ev.Pos) && d.track.Size.W > 0 {
		i := int((ev.Pos.X - d.track.Origin.X) / d.track.Size.W * float64(len(d.bins)))
		if i >= 0 && i < len(d.bins) && d.bins[i] < len(revealed(d.rows, u.Peek(d.anim.cursor))) {
			pos = d.bins[i]
		}
	}
	if pos != d.hover {
		d.hover = pos
		ggui.Invalidate(d.env)
	}
	if pos >= 0 && ev.Kind == ggui.PointerDown {
		u.Set(d.m.SelectedDiskEvent, d.rows[pos].Idx)
		u.Set(d.m.DiskOffset, max(0, float64(pos-5)*diskRowH))
		return true
	}
	return handled
}

func (d *diskStrip) summarize(shown []diskRow, width, selected int) (int, [diskGroupCount]int) {
	n := min(len(d.rows), max(1, width))
	if len(d.bins) != n {
		d.bins = make([]int, n)
	}
	for i := range d.bins {
		d.bins[i] = -1
	}
	var counts [diskGroupCount]int
	active := -1
	for i, row := range shown {
		if row.Idx == selected {
			active = i
		}
		group := diskGroup(row.Event.Kind)
		counts[group]++
		b := int(int64(i) * int64(n) / int64(len(d.rows)))
		if prev := d.bins[b]; prev < 0 || group > diskGroup(shown[prev].Event.Kind) {
			d.bins[b] = i
		}
	}
	return active, counts
}

func (d *diskStrip) Paint(pc *ggui.Paint) {
	r := pc.Rect()
	c := pc.Canvas().Clip(r)
	t := theme.Of(d.env)
	c.FillRect(r, t.Card)
	if len(d.rows) == 0 {
		return
	}
	shown := revealed(d.rows, pc.Get(d.anim.cursor))
	selected := pc.Get(d.m.SelectedDiskEvent)
	tr := d.m.tr
	x, y, w := r.Origin.X+16, r.Origin.Y, max(1, r.Size.W-32)
	d.track = ggui.Rct(ggui.Pt(x, y+36), ggui.Sz(w, 24))
	c.FillRect(d.track, t.Muted)
	active, counts := d.summarize(shown, int(w), selected)
	colors := diskColors(&t)
	stride := w / float64(len(d.bins))
	gap := min(3, math.Max(0, stride-2))
	progress := d.anim.stroke(pc, len(shown)-1)
	for b, i := range d.bins {
		if i < 0 {
			break
		}
		col := colors[diskGroup(shown[i].Event.Kind)]
		width := stride - gap
		if i == len(shown)-1 && stride >= 4 {
			width *= progress
		}
		cell := ggui.Rct(ggui.Pt(x+float64(b)*stride+gap/2, y+36), ggui.Sz(width, 24))
		c.FillRect(cell, t.Card)
		c.FillRect(cell, withAlpha(col, 115))
		c.FillRect(ggui.Rct(cell.Origin, ggui.Sz(cell.Size.W, 4)), col)
	}
	title := tr("Disk activity")
	c.DrawText(title, t.Text.Font, 13, ggui.Pt(x, y+11), t.Fg)
	lx := x + c.TextWidth(title, t.Text.Font, 13) + 24
	for j, label := range [diskGroupCount]string{"Other", "Changes", "Syncs", "Reboots", "Faults", "PowerLoss"} {
		if counts[j] == 0 {
			continue
		}
		col := colors[j]
		text := fmt.Sprintf("%s %d", tr(label), counts[j])
		c.FillRect(ggui.Rct(ggui.Pt(lx, y+14), ggui.Sz(8, 8)), col)
		c.DrawText(text, t.Text.Font, 12, ggui.Pt(lx+13, y+12), t.MutedFg)
		lx += c.TextWidth(text, t.Text.Font, 12) + 32
	}
	focus := active
	if d.hover >= 0 && d.hover < len(shown) {
		focus = d.hover
	}
	for j, i := range []int{active, focus} {
		if i < 0 || (j == 1 && active == focus) {
			continue
		}
		left := x + float64(int64(i)*int64(len(d.bins))/int64(len(d.rows)))*stride
		col := t.Fg
		if i == active {
			col = diskColor(shown[i].Event.Kind, &t)
		}
		c.StrokeRoundRect(ggui.Rct(ggui.Pt(left+gap/2, y+33), ggui.Sz(max(2, stride-gap), 30)), 0, 2, col)
	}
	if focus >= 0 {
		row := shown[focus]
		label := fmt.Sprintf("#%04d   %s   %s", row.Event.Seq, row.Event.Kind, row.Event.Path)
		if row.HasClock {
			label += "   +" + row.Event.At.String()
		}
		count := fmt.Sprintf("%d / %d", focus+1, len(d.rows))
		cw := c.TextWidth(count, t.Mono.Font, 12)
		c.DrawText(fit(c, &t, 12, label, w-cw-16), t.Mono.Font, 12, ggui.Pt(x, y+70), diskColor(row.Event.Kind, &t))
		c.DrawText(count, t.Mono.Font, 12, ggui.Pt(x+w-cw, y+70), t.MutedFg)
	}
}
