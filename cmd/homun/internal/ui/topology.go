package ui

import (
	"math"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

const maxTopologyNodes = 64

type topology struct {
	ggui.Interactive
	model    *model
	anim     *reveal
	snapshot ggui.Source[TopologySnapshot]
	points   []ggui.Point
	nodes    []string
	hover    int
	env      ggui.Env
	theme    theme.Theme
}

func dedupTopologyNodes(raw []string) []string {
	seen := make(map[string]bool, min(len(raw), maxTopologyNodes))
	out := make([]string, 0, min(len(raw), maxTopologyNodes))
	for _, n := range raw {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		if len(out) >= maxTopologyNodes {
			break
		}
	}
	return out
}

func newTopology(model *model, anim *reveal, snapshot ggui.Source[TopologySnapshot]) ggui.Widget {
	return ggui.Custom(func(m *ggui.Mount) *topology {
		g := &topology{model: model, anim: anim, snapshot: snapshot, hover: -1}
		g.SetName(model.tr("Network topology map"))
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
		if max(math.Abs(p.X-e.Pos.X), math.Abs(p.Y-e.Pos.Y)) < 22 && e.Kind != ggui.PointerExit {
			hit = i
			break
		}
	}
	if hit != g.hover {
		g.hover = hit
		ggui.Invalidate(g.env)
	}
	if hit >= 0 && hit < len(g.nodes) && e.Kind == ggui.PointerDown {
		d := g.model.doc.DST
		node := g.nodes[hit]
		sel := u.Peek(g.model.SelectedEvent)
		if sel < 0 {
			sel = len(d.Events) - 1
		}
		for i := min(len(d.Events)-1, sel); i >= 0; i-- {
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
	state := pc.Get(g.snapshot)
	progress := 1.0
	if cursor := pc.Get(g.anim.cursor); cursor >= 0 {
		progress = g.anim.stroke(pc, cursor)
	}
	c.FillRect(r, t.Card)
	for x := r.Origin.X + 8; x < r.Origin.X+r.Size.W; x += 14 {
		for y := r.Origin.Y + 8; y < r.Origin.Y+r.Size.H; y += 14 {
			c.FillCircle(ggui.Pt(x, y), 0.8, withAlpha(slate, 50))
		}
	}
	nodes := dedupTopologyNodes(d.Nodes)
	g.nodes = nodes
	g.points = g.points[:0]
	for i := range nodes {
		angle := 2*math.Pi*float64(i)/float64(len(nodes)) - math.Pi/2
		if len(nodes) == 2 {
			angle += math.Pi / 2
		}
		g.points = append(g.points, ggui.Pt(r.Origin.X+r.Size.W/2+(r.Size.W/2-48)*math.Cos(angle), r.Origin.Y+92+56*math.Sin(angle)))
	}
	cutSet := make(map[string]bool, len(state.Cuts))
	for _, cut := range state.Cuts {
		cutSet[cut] = true
	}
	delaySet := make(map[string]bool, len(state.Delays))
	for _, delay := range state.Delays {
		if link, _, ok := strings.Cut(delay, " ("); ok {
			delaySet[link] = true
		}
	}
	crashedSet := make(map[string]bool, len(state.Crashed))
	for _, crashed := range state.Crashed {
		crashedSet[crashed] = true
	}
	for i, a := range g.points {
		for j, b := range g.points {
			if i == j {
				continue
			}
			link := nodes[i] + "->" + nodes[j]
			col := withAlpha(slate, 130)
			width := 1.2
			active := idx >= 0 && idx < len(d.Events) && d.Events[idx].From == nodes[i] && d.Events[idx].To == nodes[j]
			if active {
				col = withAlpha(blue, 255)
				width = 2
			}
			if delaySet[link] {
				col = withAlpha(amber, 255)
				width = 2
			}
			if cutSet[link] {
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
			end := dist - 24
			if active && progress < 1 {
				c.StrokeLine(pt(24, 6), pt(end, 6), 1, withAlpha(slate, 90))
				end = 24 + (end-24)*progress
				c.FillCircle(pt(end, 6), 3, col)
			}
			c.StrokeLine(pt(24, 6), pt(end, 6), width, col)
			if end < 32 {
				continue
			}
			for _, y := range []float64{2, 10} {
				c.StrokeLine(pt(end, 6), pt(end-8, y), width, col)
			}
		}
	}
	for i, p := range g.points {
		name := nodes[i]
		col := green
		if crashedSet[name] {
			col = red
		}
		if g.hover == i {
			c.FillRect(ggui.Rct(p.Add(ggui.Pt(-24, -24)), ggui.Sz(48, 48)), withAlpha(violet, 80))
		}
		c.FillRect(ggui.Rct(p.Add(ggui.Pt(-20, -20)), ggui.Sz(40, 40)), t.Card)
		c.FillRect(ggui.Rct(p.Add(ggui.Pt(-20, -20)), ggui.Sz(40, 40)), withAlpha(col, 35))
		label := fit(c, t, 12, name, 36)
		c.DrawText(label, t.Mono.Font, 12, ggui.Pt(p.X-c.TextWidth(label, t.Mono.Font, 12)/2, p.Y-6), col)
		c.FillCircle(ggui.Pt(p.X+15, p.Y-14), 4, col)
	}
}
