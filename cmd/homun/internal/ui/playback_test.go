package ui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestPlayback(t *testing.T) {
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()
	p.Tap("4×")
	p.Key("k")
	if p.Read(m.SelectedEvent) != 0 {
		t.Fatal("play from end should rewind")
	}
	if !p.WaitFor(func() bool { return p.Read(m.SelectedEvent) >= 2 }, 2*time.Second) {
		t.Fatalf("timer stopped at %d", p.Read(m.SelectedEvent))
	}
	p.Tap("Pause")
	slider, ok := p.Find("Event playback")
	if !ok {
		t.Fatal("missing event slider")
	}
	p.Click(slider.Center())
	if i := p.Read(m.SelectedEvent); i != 8 && i != 9 {
		t.Fatalf("midpoint selected event %d", i)
	}
	p.Tap("Play")
	p.Tap("Faults")
	if _, ok := p.Find("Play"); !ok {
		t.Fatal("filter change did not stop timer")
	}
	slider, ok = p.Find("Event playback")
	if !ok {
		t.Fatal("missing filtered slider")
	}
	p.Click(ggui.Pt(slider.Rect.Origin.X+2, slider.Center().Y))
	ids := p.Read(m.VisibleDSTIndices)
	p.Tap("Next")
	if p.Read(m.SelectedEvent) != ids[1] {
		t.Fatalf("step ignored filter: %v -> %d (%s)", ids, p.Read(m.SelectedEvent), p.Read(m.DSTFilter))
	}
	p.Tap("Play")
	p.Key("ctrl+2")
	p.Tap("Play")
	p.Tap("4×")
	if !p.WaitFor(func() bool { return p.Read(m.PrefixStep) == 4 }, 2*time.Second) || p.Read(m.SelectedOp) != 4 {
		t.Fatal("prefix did not finish")
	}
	if !p.WaitFor(func() bool { _, ok := p.Find("Play"); return ok }, time.Second) {
		t.Fatal("player did not stop after drawing the last operation")
	}
	if p.Read(m.SelectedEvent) != ids[1] {
		t.Fatal("hidden player advanced")
	}
	p.Key("ctrl+4")
	p.Tap("Play")
	p.Tap("Next")
	if p.Read(m.SelectedDiskEvent) != 1 {
		t.Fatal("disk step")
	}
	p.Key("ctrl+5")
	p.Tap("Play")
	p.Tap("Next")
	if p.Read(m.SelectedSchedEvent) != 1 {
		t.Fatal("scheduler step")
	}
}

func TestLoadSources(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "file.go"), []byte("package sample\nfunc example() {}\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	doc := &Document{Sched: &SchedTrace{Events: []SchedEvent{{Location: "a/file.go:2"}, {Location: "file.go:1"}, {Location: "../file.go:1"}, {Location: "/tmp/file.go:1"}}}}
	if err := doc.LoadSources(root); err != nil {
		t.Fatal(err)
	}
	if len(doc.sources) != 1 || len(doc.sources["a/file.go"]) != 2 || doc.sources["a/file.go"][1] != "func example() {}" {
		t.Fatal(doc.sources)
	}
}

func TestDrawInPauseAndResume(t *testing.T) {
	var a *reveal
	var m *model
	var rows ggui.Source[[]int]
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		a = newReveal(m.locale)
		rows = a.rows(m.VisibleDSTIndices)
		return ggui.Provide(ggui.ReducedMotionKey, false, theme.Provide(appTheme(m), withPlayer(newDSTCanvas(m, a), a.eventPlayer(m.VisibleDSTIndices, m.SelectedEvent, m.EventOffset, dstRowH))))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()
	p.Tap("Play")
	p.Frame()
	p.Advance(300 * time.Millisecond)
	f := p.Read(a.phase)
	if f <= 0 || f >= 1 || len(p.Read(rows)) != 1 {
		t.Fatalf("expected first stroke in progress: %.2f (%d rows)", f, len(p.Read(rows)))
	}
	p.Tap("Pause")
	paused := p.Read(a.phase)
	p.Advance(200 * time.Millisecond)
	if p.Read(a.phase) != paused || paused >= 1 || len(p.Read(rows)) != 1 {
		t.Fatal("pause did not freeze stroke")
	}
	p.Tap("Play")
	p.Frame()
	p.Advance(100 * time.Millisecond)
	if p.Read(a.phase) <= paused {
		t.Fatal("stroke did not resume")
	}
	p.Tap("Next")
	if len(p.Read(rows)) != 2 || p.Read(a.phase) != 1 {
		t.Fatal("manual step did not finish second stroke")
	}
	p.Tap("Show all")
	if len(p.Read(rows)) != len(m.doc.DST.Events) {
		t.Fatal("did not restore full trace")
	}
}
