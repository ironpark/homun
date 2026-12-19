package ui

import (
	"fmt"
	"go/scanner"
	"go/token"
	"image/color"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

type codePart struct {
	text string
	ink  color.Color
}

// Scan the whole excerpt so multiline literals and comments retain their
// color across lines. Slice the input itself to preserve whitespace, invalid
// fragments, and punctuation without printing inserted semicolons.
func goParts(src string, t *theme.Theme) []codePart {
	green, blue, amber, _, violet, slate := palette(t)
	f := token.NewFileSet().AddFile("", -1, len(src))
	var scan scanner.Scanner
	scan.Init(f, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	var parts []codePart
	last := 0
	for {
		pos, kind, lit := scan.Scan()
		if kind == token.EOF {
			break
		}
		if kind == token.SEMICOLON && lit == "\n" {
			continue
		}
		start := f.Offset(pos)
		if lit == "" {
			lit = kind.String()
		}
		end := min(len(src), start+len(lit))
		var ink color.Color
		switch {
		case kind.IsKeyword():
			ink = violet
		case kind == token.COMMENT:
			ink = slate
		case kind == token.CHAR || kind == token.STRING:
			ink = green
		case kind.IsLiteral() && kind != token.IDENT:
			ink = amber
		case kind == token.IDENT:
			switch lit {
			case "true", "false", "nil", "iota":
				ink = amber
			case "int", "uint", "uint64", "int64", "byte", "string", "bool", "float64", "error", "any":
				ink = violet
			default:
				if strings.HasPrefix(strings.TrimLeft(src[end:], " \t"), "(") {
					ink = blue
				}
			}
		case kind == token.DEFINE || kind == token.ARROW || kind == token.ASSIGN:
			ink = violet
		}
		if ink == nil {
			continue
		}
		if start > last {
			parts = append(parts, codePart{src[last:start], t.Fg})
		}
		parts = append(parts, codePart{src[start:end], ink})
		last = end
	}
	if last < len(src) {
		parts = append(parts, codePart{src[last:], t.Fg})
	}
	return parts
}

// Only the fixed command templates emitted by this inspector are styled.
func commandParts(src string, t *theme.Theme) []codePart {
	green, blue, _, _, violet, _ := palette(t)
	const prefix = "HOMUN_REPLAY="
	const suffix = " go test ./..."
	if value, ok := strings.CutPrefix(src, prefix); ok && strings.HasSuffix(value, suffix) {
		return []codePart{{prefix, violet}, {strings.TrimSuffix(value, suffix), green}, {" go test", blue}, {" ./...", t.Fg}}
	}
	if value, ok := strings.CutPrefix(src, "homun replay "); ok {
		return []codePart{{"homun replay ", blue}, {value, green}}
	}
	return []codePart{{src, blue}}
}

type listing struct {
	title, lang, code string
	first, active     int
}

func (m *model) command(title string, src ggui.Source[string]) ggui.Widget {
	return ggui.View(src, func(cmd string) ggui.Widget { return m.codePanel(listing{title: title, lang: "sh", code: cmd}) })
}

// Dedent only for display. The clipboard retains the original file indentation.
func dedent(code string) string {
	lines := strings.Split(code, "\n")
	indent := ""
	seen := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !seen {
			indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			seen = true
		}
		for !strings.HasPrefix(line, indent) {
			indent = indent[:len(indent)-1]
		}
		if indent == "" {
			return code
		}
	}
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, indent)
	}
	return strings.Join(lines, "\n")
}

func (m *model) codePanel(c listing) ggui.Widget {
	// Keep very large replay payloads on the plain text path.
	if len(c.code) > 16384 {
		return ui.CodeBlock(c.code).Header(c.title).Language(c.lang).Small().Wrap(true).CopyButton(true).Height(140)
	}
	return ggui.View(m.Theme, func(t *theme.Theme) ggui.Widget {
		display := strings.ReplaceAll(c.code, "\r\n", "\n")
		var parts []codePart
		if c.lang == "go" {
			parts = goParts(dedent(display), t)
		} else {
			parts = commandParts(display, t)
		}
		lines := [][]widget.TextSpan{nil}
		for _, part := range parts {
			for i, line := range strings.Split(part.text, "\n") {
				if i > 0 {
					lines = append(lines, nil)
				}
				if line != "" {
					j := len(lines) - 1
					lines[j] = append(lines[j], widget.Span(strings.ReplaceAll(line, "\t", "    ")).Color(part.ink))
				}
			}
		}
		rows := make([]ggui.Widget, 0, len(lines))
		for i, spans := range lines {
			if len(spans) == 0 {
				spans = []widget.TextSpan{widget.Span(" ")}
			}
			text := widget.RichText(spans...).Style(t.Mono).Size(12).LineHeight(1.5).Selectable()
			var row ggui.Widget = text
			if c.first > 0 {
				n := c.first + i
				ink := t.MutedFg
				if n == c.active {
					ink = t.Primary
				}
				row = widget.Row(ui.Mono(fmt.Sprintf("%3d", n)).Size(12).Color(ink), widget.Expanded(text)).Gap(12)
			}
			box := widget.Box(row).Pad(1, 10)
			if c.active > 0 && c.first+i == c.active {
				box.Fill(withAlpha(t.Primary, 36))
			}
			rows = append(rows, box)
		}
		copied := ggui.State(false)
		copyButton := ggui.View(copied, func(done bool) ggui.Widget {
			icon := icons.Copy
			if done {
				icon = icons.Check
			}
			return ui.Button("", func(u ggui.UI) {
				ggui.CurrentClipboard().Write(c.code)
				u.Set(copied, true)
			}).Icon(icons.RoleSpec(icon).Size(14)).Ghost().Size(ui.ButtonIconExtraSmall).Name(m.tr("Copy ") + c.title)
		})
		head := widget.Row(ui.Mono(c.lang).Color(t.Primary).Size(12), widget.Expanded(ui.Caption(c.title).MaxLines(1).Ellipsis()), copyButton).Align(widget.AlignCenter).Gap(8)
		body := widget.Scroll(widget.Column(rows...).Stretch())
		return widget.Box(widget.Column(widget.Box(head).Pad(4, 10).Fill(t.Muted), widget.Box(body).Pad(7, 0).MaxHeight(210)).Stretch()).Border(1, t.Border).Fill(t.Card)
	})
}
