package ui

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/wdfx"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"
)

var activeTab = ui.NewVariant("active-tab", func(t *theme.Theme) ui.ButtonStyle {
	return ui.ButtonStyle{Fill: t.Muted, Hover: t.Muted, Border: t.Border, Label: t.Fg, HoverLabel: t.Fg}
})

func buildView(m *model) ggui.Widget {
	header := []ggui.Widget{ui.Title("homun").Size(20)}
	for i, name := range []string{"DST Sequence", "Linearize Timeline", "Corpus Explorer", "Disk Trace", "Concurrency"} {
		variant := ggui.Map(m.Tab, func(tab int) *ui.ButtonVariant {
			if tab == i {
				return activeTab
			}
			return ui.ButtonGhost
		})
		header = append(header, ui.Button(name, func(u ggui.UI) { u.Set(m.Tab, i) }).BindVariant(variant).Shortcut(fmt.Sprintf("ctrl+%d", i+1)))
	}
	header = append(header, widget.Spacer(), ggui.View(m.Dark, func(dark bool) ggui.Widget {
		role, hint := icons.Moon, "Switch to dark mode"
		if dark {
			role, hint = icons.Sun, "Switch to light mode"
		}
		button := ui.Button("", func(u ggui.UI) { u.Set(m.Dark, !dark) }).Icon(icons.RoleSpec(role).Size(16)).Size(ui.ButtonIcon).Outline().Name(hint)
		return ui.Tooltip(button, hint)
	}))
	content := ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 0 }), func() ggui.Widget { return buildDSTTab(m) }).Else(func() ggui.Widget {
		return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 1 }), func() ggui.Widget { return buildLinearizeTab(m) }).Else(func() ggui.Widget {
			return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 2 }), func() ggui.Widget { return buildCorpusTab(m) }).Else(func() ggui.Widget {
				return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 3 }), func() ggui.Widget { return buildDiskTab(m) }).Else(func() ggui.Widget {
					return buildSchedTab(m)
				})
			})
		})
	})
	hint := func(key, action string) ggui.Widget {
		return widget.Row(ui.Kbd(key), ui.Caption(action)).Gap(6).Align(widget.AlignCenter)
	}
	footer := widget.Row(ui.Caption(m.doc.Source), widget.Spacer(), hint("Ctrl 1..5", "Switch view"), hint("↑ ↓", "Events"), hint("← →", "Prefix"), hint("Home / End", "First / last")).Gap(16).Align(widget.AlignCenter)
	return widget.Column(widget.Padding(widget.Row(header...).Gap(8).Align(widget.AlignCenter), 8, 16), ui.Divider(), widget.Expanded(content), ui.Divider(), widget.Padding(footer, 8, 16)).Stretch()
}

func workspace(m *model, toolbar, canvas, inspector ggui.Widget) ggui.Widget {
	split := ui.Resizable(m.Split, canvas, widget.Scroll(widget.Padding(inspector, 16))).WithHandle().MinSizes(450, 350).Responsive(820).Name("Inspector width")
	return widget.Column(widget.Padding(toolbar, 12, 16), ui.Divider(), widget.Expanded(split)).Stretch()
}

func endpoints(view ggui.Widget, first, last ggui.Action) ggui.Widget {
	return widget.Shortcut(view, ggui.MustChord("home"), func() { ggui.RunAction(first) }).Add(ggui.MustChord("end"), func() { ggui.RunAction(last) })
}

func kvRow(label string, value ggui.Readable[string]) ggui.Widget {
	return widget.Row(
		widget.Box(ui.Caption(label)).Width(88),
		widget.Expanded(ui.MonoOf(value)),
	).Gap(8).Align(widget.AlignCenter)
}

// Run launches the interactive GPU-accelerated homun visual inspector window.
func Run(doc *Document) error {
	return ggui.Run(ggui.Config{
		Title:     "homun ui — Visual Trace Inspector",
		Width:     1280,
		Height:    880,
		Resizable: true,
		Inspector: "f1",
	}, ggui.WithHost(func(h ggui.Host) ggui.Widget {
		m := newModel(doc)
		return theme.Provide(appTheme(m), buildView(m))
	}))
}

// RenderPNG renders each tab of doc offscreen into dir as PNG files (useful for visual review & CI).
func RenderPNG(doc *Document, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	renderFrame := func() error {
		var m *model
		var activeTheme ggui.Source[*theme.Theme]
		p := ggui.ProbeBuilder(func() ggui.Widget {
			m = newModel(doc)
			activeTheme = appTheme(m)
			return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(activeTheme, buildView(m)))
		}, ggui.Sz(1280, 900))
		defer p.Close()

		p.Frame()
		img := ggfx.NewImage(1280, 900)
		defer img.Deallocate()

		shots := []struct {
			tab  int
			dark bool
			name string
		}{
			{0, true, "dst-sequence.png"},
			{0, false, "dst-sequence-light.png"},
			{1, true, "linearize-timeline.png"},
			{1, false, "linearize-timeline-light.png"},
			{2, false, "corpus-explorer-light.png"},
			{2, true, "corpus-explorer.png"},
			{3, true, "disk-trace.png"},
			{3, false, "disk-trace-light.png"},
			{4, true, "sched-trace.png"},
			{4, false, "sched-trace-light.png"},
		}
		for _, shot := range shots {
			p.Set(m.Dark, shot.dark)
			p.Set(m.Tab, shot.tab)
			p.Frame()
			img.Fill(p.Read(activeTheme).Bg)
			p.Draw(img)
			f, err := os.Create(filepath.Join(dir, shot.name))
			if err != nil {
				return err
			}
			encErr := png.Encode(f, img)
			closeErr := f.Close()
			if encErr != nil {
				return encErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		return nil
	}

	return wdfx.Run(ggwd.HandlerFunc(func(ev ggwd.Event) error {
		switch ev.(type) {
		case ggwd.StartEvent:
			_, err := ggwd.NewWindow(&ggwd.WindowOptions{Title: "homun ui render", Width: 64, Height: 64, Hidden: true})
			return err
		case ggwd.FrameEvent:
			if err := renderFrame(); err != nil {
				return err
			}
			return ggwd.Termination
		}
		return nil
	}), nil, nil)
}
