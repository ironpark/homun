package ui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
	"math"
	"slices"
	"strings"
)

type topology struct {
	ggui.Interactive
	model  *model
	points []ggui.Point
	hover  int
	env    ggui.Env
	theme  theme.Theme
}

func newTopology(model *model) ggui.Widget {
	return ggui.Custom(func(m *ggui.Mount) *topology {
		g := &topology{model: model, hover: -1}
		g.SetName("Network topology map")
		m.Handle(ggui.Handlers{Pointer: g.pointer, Describe: func() ggui.SemanticsNode { return ggui.SemanticsNode{Role: ggui.RoleList, Name: g.SemanticName()} }})
		return g
	})
}

func (g *topology) Layout(l *ggui.Layout, c ggui.Constraints) ggui.Size {
	l.Present()
	g.Sync()
	g.env = l.Env()
	g.theme = theme.Of(g.env)
	return c.Constrain(ggui.Sz(c.MaxW, 168))
}

func (g *topology) pointer(u ggui.UI, e ggui.PointerEvent) bool {
	handled := g.Pointer(e, nil)
	hit := -1
	for i, p := range g.points {
		if math.Hypot(p.X-e.Pos.X, p.Y-e.Pos.Y) < 22 && e.Kind != ggui.PointerExit {
			hit = i
			break
		}
	}
	if hit != g.hover {
		g.hover = hit
		ggui.Invalidate(g.env)
	}
	if hit >= 0 && e.Kind == ggui.PointerDown {
		d := g.model.doc.DST
		node := d.Nodes[hit]
		for i := min(len(d.Events)-1, u.Peek(g.model.SelectedEvent)); i >= 0; i-- {
			ev := d.Events[i]
			if ev.From == node || ev.To == node {
				u.Set(g.model.DSTFilter, "All")
				u.Set(g.model.SelectedEvent, i)
				u.Set(g.model.EventOffset, max(0, float64(i-5)*dstRowH))
				return true
			}
		}
	}
	return handled
}

func (g *topology) Paint(pc *ggui.Paint) {
	r := pc.Rect()
	c := pc.Canvas().Clip(r)
	t := &g.theme
	green, blue, amber, red, violet, slate := palette(t)
	d := g.model.doc.DST
	idx := pc.Get(g.model.SelectedEvent)
	state := TopologyAt(d, idx)
	c.FillRoundRect(r, 8, t.Card)
	for x := r.Origin.X + 8; x < r.Origin.X+r.Size.W; x += 14 {
		for y := r.Origin.Y + 8; y < r.Origin.Y+r.Size.H; y += 14 {
			c.FillCircle(ggui.Pt(x, y), 0.8, withAlpha(slate, 50))
		}
	}
	g.points = g.points[:0]
	for i := range d.Nodes {
		angle := 2*math.Pi*float64(i)/float64(len(d.Nodes)) - math.Pi/2
		if len(d.Nodes) == 2 {
			angle += math.Pi / 2
		}
		g.points = append(g.points, ggui.Pt(r.Origin.X+r.Size.W/2+(r.Size.W/2-48)*math.Cos(angle), r.Origin.Y+92+56*math.Sin(angle)))
	}
	for i, a := range g.points {
		for j, b := range g.points {
			if i == j {
				continue
			}
			link := d.Nodes[i] + "->" + d.Nodes[j]
			col := withAlpha(slate, 130)
			width := 1.2
			if idx >= 0 && idx < len(d.Events) && d.Events[idx].From == d.Nodes[i] && d.Events[idx].To == d.Nodes[j] {
				col = withAlpha(blue, 255)
				width = 2
			}
			for _, delay := range state.Delays {
				if strings.HasPrefix(delay, link+" (") {
					col = withAlpha(amber, 255)
					width = 2
				}
			}
			if slices.Contains(state.Cuts, link) {
				col = withAlpha(red, 255)
				width = 2
			}
			if g.hover >= 0 && g.hover != i && g.hover != j {
				col.A = 45
			}
			dist := math.Hypot(b.X-a.X, b.Y-a.Y)
			if dist < 58 {
				continue
			}
			dx, dy := (b.X-a.X)/dist, (b.Y-a.Y)/dist
			pt := func(x, y float64) ggui.Point { return ggui.Pt(a.X+x*dx-y*dy, a.Y+x*dy+y*dx) }
			c.StrokeLine(pt(24, 6), pt(dist-24, 6), width, col)
			for _, y := range []float64{2, 10} {
				c.StrokeLine(pt(dist-24, 6), pt(dist-32, y), width, col)
			}
		}
	}
	for i, p := range g.points {
		name := d.Nodes[i]
		col := green
		if slices.Contains(state.Crashed, name) {
			col = red
		}
		if g.hover == i {
			c.FillCircle(p, 25, withAlpha(violet, 80))
		}
		c.FillCircle(p, 20, t.Card)
		c.FillCircle(p, 20, withAlpha(col, 35))
		label := fit(c, t, 12, name, 36)
		c.DrawText(label, t.Mono.Font, 12, ggui.Pt(p.X-c.TextWidth(label, t.Mono.Font, 12)/2, p.Y-6), col)
		c.FillCircle(ggui.Pt(p.X+15, p.Y-14), 4, col)
	}
}
