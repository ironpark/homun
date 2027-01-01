package ui

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"time"

	"github.com/ggstaxx/ggfx"
	"github.com/ggstaxx/ggwd"
	"github.com/ironpark/ggui"
	_ "github.com/ironpark/ggui/inspect/panel"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/wdfx"
	"github.com/ironpark/ggui/widget"
)

var activeTab = ui.NewVariant("active-tab", func(t *theme.Theme) ui.ButtonStyle {
	return ui.ButtonStyle{Fill: withAlpha(t.Primary, 28), Hover: withAlpha(t.Primary, 45), Border: withAlpha(t.Primary, 125), Label: t.Primary, HoverLabel: t.Primary}
})

func buildView(m *model) ggui.Widget {
	return ggui.View(m.Language, func(lang locale) ggui.Widget {
		// Each language view shares the document, selection, filters and split state.
		view := *m
		view.locale = lang
		root := buildLocalizedView(&view)
		if lang == "ja" {
			return ui.ProvideStrings(ui.Strings{Previous: "前へ", Next: "次へ", CopyCode: "コードをコピー", CodeCopied: "コピーしました", ResizablePanels: "パネルのサイズ変更", NoResults: "結果なし", Close: "閉じる", CodeScrollHelp: "矢印キーまたは Page Up、Page Down でスクロール"}, root)
		}
		if lang == "ko" {
			return ui.ProvideStrings(ui.Strings{Previous: "이전", Next: "다음", CopyCode: "코드 복사", CodeCopied: "복사됨", ResizablePanels: "패널 크기 조절", NoResults: "결과 없음", Close: "닫기", CodeScrollHelp: "방향키 또는 Page Up, Page Down으로 스크롤"}, root)
		}
		return root
	})
}

func buildLocalizedView(m *model) ggui.Widget {
	header := []ggui.Widget{ui.Title("homun").Size(20)}
	for i, name := range []string{"DST Sequence", "Linearize Timeline", "Corpus Explorer", "Disk Trace", "Concurrency", "Explore"} {
		variant := ggui.Map(m.Tab, func(tab int) *ui.ButtonVariant {
			if tab == i {
				return activeTab
			}
			return ui.ButtonGhost
		})
		header = append(header, ui.Button(m.tr(name), func(u ggui.UI) { u.Set(m.Tab, i) }).BindVariant(variant).Shortcut(fmt.Sprintf("ctrl+%d", i+1)))
	}
	header = append(header, widget.Spacer())
	exportBtn := ui.Button(m.tr("Export SVG"), m.exportSVG).Outline().Pad(6, 10).Shortcut("ctrl+e")
	header = append(header, ui.Tooltip(exportBtn, m.tr("Export current trace as SVG")))
	for _, lang := range []struct {
		code  locale
		label string
	}{{"en", "English"}, {"ko", "한국어"}, {"ja", "日本語"}} {
		if lang.code != m.locale {
			header = append(header, ui.Button(lang.label, func(u ggui.UI) { u.Set(m.Language, lang.code) }).Outline().Pad(6, 10))
		}
	}
	header = append(header, ggui.View(m.Dark, func(dark bool) ggui.Widget {
		role, hint := icons.Moon, "Switch to dark mode"
		if dark {
			role, hint = icons.Sun, "Switch to light mode"
		}
		button := ui.Button("", func(u ggui.UI) { u.Set(m.Dark, !dark) }).Icon(icons.RoleSpec(role).Size(16)).Size(ui.ButtonIcon).Outline().Name(m.tr(hint))
		return ui.Tooltip(button, m.tr(hint))
	}))
	content := ggui.View(m.DocVersion, func(int) ggui.Widget {
		return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 0 }), func() ggui.Widget { return buildDSTTab(m) }).Else(func() ggui.Widget {
			return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 1 }), func() ggui.Widget { return buildLinearizeTab(m) }).Else(func() ggui.Widget {
				return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 2 }), func() ggui.Widget { return buildCorpusTab(m) }).Else(func() ggui.Widget {
					return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 3 }), func() ggui.Widget { return buildDiskTab(m) }).Else(func() ggui.Widget {
						return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 4 }), func() ggui.Widget { return buildSchedTab(m) }).Else(func() ggui.Widget {
							return buildExploreTab(m)
						})
					})
				})
			})
		})
	})
	hint := func(key, action string) ggui.Widget {
		return widget.Row(ui.Kbd(key), ui.Caption(m.tr(action))).Gap(6).Align(widget.AlignCenter)
	}
	source := m.doc.Source
	if m.doc.demo {
		source = m.tr(source)
	}
	statusText := ggui.Map(m.ExportStatus, func(st string) string {
		if st != "" {
			return st
		}
		return source
	})
	footer := widget.Row(widget.Expanded(ui.CaptionOf(statusText).MaxLines(1).Ellipsis()), hint("Ctrl 1..6", "Switch view"), hint("Ctrl E", "Export SVG"), hint("K", "Play / pause"), hint("↑ ↓", "Events"), hint("← →", "Prefix"), hint("Home / End", "First / last")).Gap(16).Align(widget.AlignCenter)
	return widget.Column(widget.Padding(widget.Row(header...).Gap(8).Align(widget.AlignCenter), 8, 16), ui.Divider(), widget.Expanded(content), ui.Divider(), widget.Padding(footer, 8, 16)).Stretch()
}

func workspace(m *model, toolbar, canvas, inspector ggui.Widget) ggui.Widget {
	split := ui.Resizable(m.Split, canvas, widget.Scroll(widget.Padding(inspector, 16))).WithHandle().MinSizes(450, 350).Responsive(820).Name(m.tr("Inspector width"))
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
	if doc == nil {
		doc = DemoDocument()
	}
	return ggui.Run(ggui.Config{
		AppID:        "io.github.ironpark.homun.ui",
		Title:        locale(doc.Language).tr("homun ui — Visual Trace Inspector"),
		Width:        1280,
		Height:       880,
		Resizable:    true,
		PlacementKey: "main",
		Inspector:    "f1",
		IdleMotion: ggui.IdleMotion{
			Unfocused: true,
			After:     3 * time.Second,
		},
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
		if doc.Explore != nil {
			shots = append(shots,
				struct {
					tab  int
					dark bool
					name string
				}{5, true, "explore-report.png"},
				struct {
					tab  int
					dark bool
					name string
				}{5, false, "explore-report-light.png"},
			)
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
