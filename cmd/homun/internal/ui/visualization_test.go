package ui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestScheduleLockIntervals(t *testing.T) {
	events := []SchedEvent{
		{Worker: "0", Kind: "lock_pre", LockID: "M"},
		{Worker: "1", Kind: "switch"},
		{Worker: "0", Kind: "switch"},
		{Worker: "0", Kind: "block_lock", LockID: "M"},
		{Worker: "0", Kind: "lock", LockID: "M"},
		{Worker: "1", Kind: "rlock", LockID: "R"},
		{Worker: "0", Kind: "rtrylock", LockID: "R"},
		{Worker: "1", Kind: "runlock", LockID: "R"},
		{Worker: "1", Kind: "unlock", LockID: "M"},
		{Worker: "0", Kind: "rwlock_pre", LockID: "X"},
		{Worker: "0", Kind: "deadlock", LockID: "X"},
	}
	waits := computeSchedBlockedAt(events)
	for i, want := range []string{"M", "M", "M", "M", "", "", "", "", "", "X", "X"} {
		if got := waits[i]["0"]; got != want {
			t.Fatalf("wait at %d: got %q, want %q", i, got, want)
		}
	}
	want := []lockSpan{{"0", 4, 8}, {"1", 5, 7}, {"0", 6, len(events)}}
	if got := heldLocks(events); !slices.Equal(got, want) {
		t.Fatalf("held locks: got %v, want %v", got, want)
	}
}

func TestDiskStripDenseBuckets(t *testing.T) {
	d := &diskStrip{}
	for i, k := range []string{"WRITE", "POWERLOSS", "WRITE", "SYNC", "FAULT", "CREATE", "WRITE"} {
		d.rows = append(d.rows, diskRow{Idx: 2 * i, Event: DiskEvent{Kind: k}})
	}
	active, counts := d.summarize(d.rows, 2, 12)
	if active != 6 || counts[diskChange] != 4 || !slices.Equal(d.bins, []int{1, 4}) {
		t.Fatalf("selection %d counts %v bins %v", active, counts, d.bins)
	}
	d.summarize(d.rows[:1], 2, 0)
	if !slices.Equal(d.bins, []int{0, -1}) {
		t.Fatalf("unrevealed events in overview: %v", d.bins)
	}
}

func TestUILanguageAndDiskNavigation(t *testing.T) {
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		return theme.Provide(appTheme(m), buildView(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()
	p.Tap("한국어")
	p.Tap("디스크 추적")
	strip, ok := p.Find("디스크 활동")
	if !ok {
		t.Fatal("missing disk activity strip")
	}
	p.Click(ggui.Pt(strip.Rect.Origin.X+16+(strip.Rect.Size.W-32)*5.5/6, strip.Rect.Origin.Y+48))
	if got := p.Read(m.SelectedDiskEvent); got != 5 {
		t.Fatalf("strip selected %d", got)
	}
	p.Tap("동기화")
	p.Tap("다음")
	p.Tap("English")
	if p.Read(m.DiskFilter) != "Syncs" || p.Read(m.SelectedDiskEvent) != 3 || p.Read(m.Tab) != 3 {
		t.Fatalf("language switch lost state: %s %d %d", p.Read(m.DiskFilter), p.Read(m.SelectedDiskEvent), p.Read(m.Tab))
	}
	p.Key("ctrl+5")
	p.Set(m.SelectedSchedEvent, 5)
	p.Advance(150 * time.Millisecond)
	p.Frame()
	p.Tap("한국어")
	p.Tap("교착 지점으로")
	if p.Read(m.SelectedSchedEvent) != 15 {
		t.Fatal("deadlock jump")
	}
}

func TestScheduleWaitSpinnerDoesNotRequireContinuousRepaint(t *testing.T) {
	for _, reduced := range []bool{false, true} {
		doc := &Document{Sched: &SchedTrace{Events: []SchedEvent{
			{Worker: "0", Kind: "lock_pre", LockID: "M1"},
			{Worker: "1", Kind: "switch", PrevWorker: "0"},
			{Worker: "0", Kind: "lock", LockID: "M1"},
		}}}
		var m *model
		p := ggui.ProbeBuilder(func() ggui.Widget {
			m = newModel(doc)
			return ggui.Provide(ggui.ReducedMotionKey, reduced, theme.Provide(appTheme(m), buildView(m)))
		}, ggui.Sz(1100, 800))
		defer p.Close()
		p.Frame()
		for i := range doc.Sched.Events {
			p.Set(m.SelectedSchedEvent, i)
			// Paced spinners wake at 30 Hz. A continuously running timeline
			// would keep rendering at display refresh even in the overview.
			if !p.Settle(350 * time.Millisecond) {
				t.Fatalf("continuous animation with reduced motion=%v at event %d", reduced, i)
			}
		}
	}
}
