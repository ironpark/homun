package ui

import (
	"fmt"
	"image/color"
	"math"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func eventPill(c *ggui.Canvas, t *theme.Theme, x, y float64, label string, accent color.Color) {
	if label == "" {
		return
	}
	w := c.TextWidth(label, t.Mono.Font, 12)
	r := ggui.Rct(ggui.Pt(x-w/2-8, y-11), ggui.Sz(w+16, 22))
	c.FillRect(r, t.Bg)
	c.FillRect(r, withAlpha(accent, 22))
	c.StrokeRoundRect(r, 0, 1, withAlpha(accent, 84))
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

func buildDupLinks(events []TraceEvent) map[uint64][]uint64 {
	links := make(map[uint64][]uint64)
	for _, e := range events {
		if e.ID != 0 && e.DupOf != 0 {
			links[e.ID] = append(links[e.ID], e.DupOf)
			links[e.DupOf] = append(links[e.DupOf], e.ID)
		}
	}
	return links
}

func messageFamilyWithLinks(events []TraceEvent, focus int, links map[uint64][]uint64) map[uint64]bool {
	if focus < 0 || focus >= len(events) || events[focus].ID == 0 {
		return nil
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

// A duplicate can itself be duplicated. Keep the entire family highlighted.
func messageFamily(events []TraceEvent, focus int) map[uint64]bool {
	if focus < 0 || focus >= len(events) || events[focus].ID == 0 {
		return nil
	}
	return messageFamilyWithLinks(events, focus, buildDupLinks(events))
}

// Draw from the sender toward the receiver, including right-to-left links.
func drawLink(c *ggui.Canvas, x1, x2, y, width, progress float64, col color.Color, drop bool) {
	tip := x1 + (x2-x1)*progress
	c.FillCircle(ggui.Pt(x1, y), 3, col)
	c.StrokeLine(ggui.Pt(x1, y), ggui.Pt(tip, y), width, col)
	if drop && progress >= 1 {
		for _, dy := range []float64{-4, 4} {
			c.StrokeLine(ggui.Pt(tip-4, y-dy), ggui.Pt(tip+4, y+dy), 2, col)
		}
	} else if math.Abs(tip-x1) > 11 {
		drawArrowhead(c, x1, tip, y, col)
	}
}

// Reveal a badge from its center without scaling or moving the text.
func revealBadge(c *ggui.Canvas, x, y, width, progress float64) *ggui.Canvas {
	if progress >= 1 {
		return c
	}
	half := width * progress / 2
	return c.Clip(ggui.Rct(ggui.Pt(x-half, y-14), ggui.Sz(2*half, 28)))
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
