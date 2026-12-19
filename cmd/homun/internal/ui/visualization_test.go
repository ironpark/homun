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

func TestScheduleTruncatedRingCrossWorkerAndFilteredRendering(t *testing.T) {
	// Orphan releases at idx 0..2 (preceding acquisitions truncated from ring),
	// followed by multiple readers on RW1 and cross-worker runlocks that must close
	// the smallest natural spawn path first ("0.1" < "0.2" < "0.10").
	events := []SchedEvent{
		{Step: 1, Worker: "0.0", Kind: "unlock", LockID: "M1"},
		{Step: 2, Worker: "0.1", Kind: "rwunlock", LockID: "RW0"},
		{Step: 3, Worker: "0.2", Kind: "runlock", LockID: "RW0"},
		{Step: 4, Worker: "0.2", Kind: "rlock", LockID: "RW1"},
		{Step: 5, Worker: "0.10", Kind: "rlock", LockID: "RW1"},
		{Step: 6, Worker: "0.1", Kind: "rlock", LockID: "RW1"},
		{Step: 7, Worker: "0.9", Kind: "switch", PrevWorker: "0.1", Preempted: true},
		{Step: 8, Worker: "0.9", Kind: "runlock", LockID: "RW1"},  // idx 7: closes 0.1 (idx 5 -> 7)
		{Step: 9, Worker: "0.9", Kind: "runlock", LockID: "RW1"},  // idx 8: closes 0.2 (idx 3 -> 8)
		{Step: 10, Worker: "0.9", Kind: "runlock", LockID: "RW1"}, // idx 9: closes 0.10 (idx 4 -> 9)
		{Step: 11, Worker: "0.0", Kind: "block_wg", LockID: "WG1"},
	}
	want := []lockSpan{
		{worker: "0.2", start: 3, end: 8},
		{worker: "0.10", start: 4, end: 9},
		{worker: "0.1", start: 5, end: 7},
	}
	if got := heldLocks(events); !slices.Equal(got, want) {
		t.Fatalf("heldLocks: got %+v, want %+v", got, want)
	}

	// Render under "Preemptions" and "Blocked" filters so acquire/release rows are hidden
	// while held-lock spans cross the visible rows.
	doc := &Document{
		Source: "truncated-ring.json",
		Sched: &SchedTrace{
			Title:         "Truncated Ring & Filtered Locks",
			Steps:         11,
			OmittedEvents: 64,
			Events:        events,
		},
	}
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(doc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1240, 820))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()

	for _, filter := range []string{"Preemptions", "Blocked", "Locks", "All"} {
		p.Tap(filter)
		p.Frame()
		if got := p.Read(m.SchedFilter); got != filter {
			t.Fatalf("filter mismatch: got %q, want %q", got, filter)
		}
	}
}

func TestScheduleDeadlockCyclesAndJumpToBlockLock(t *testing.T) {
	cases := []struct {
		name  string
		cycle []string
	}{
		{"self_loop", []string{"0.0", "0.0"}},
		{"three_worker", []string{"0.0", "0.1", "0.2", "0.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := []SchedEvent{
				{Step: 1, Worker: "0.0", Kind: "lock", LockID: "M1"},
				{Step: 2, Worker: "0.1", Kind: "lock", LockID: "M2"},
				{Step: 3, Worker: "0.2", Kind: "lock", LockID: "M3"},
				// Final event is block_lock (no explicit "deadlock" event).
				{Step: 4, Worker: "0.0", Kind: "block_lock", LockID: "M2"},
			}
			doc := &Document{
				Source: tc.name + ".json",
				Sched: &SchedTrace{
					Title:         "Deadlock " + tc.name,
					Steps:         4,
					Goroutines:    3,
					Deadlock:      true,
					DeadlockCycle: tc.cycle,
					Events:        events,
				},
			}
			var m *model
			p := ggui.ProbeBuilder(func() ggui.Widget {
				m = newModel(doc)
				return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
			}, ggui.Sz(1240, 820))
			defer p.Close()
			p.StrictDiagnostics(t)
			p.Frame()

			p.Set(m.SelectedSchedEvent, 0)
			p.Frame()
			p.Tap("Jump to Deadlock")
			p.Frame()
			if got, want := p.Read(m.SelectedSchedEvent), len(events)-1; got != want {
				t.Fatalf("Jump to Deadlock with final block_lock: got %d, want %d", got, want)
			}
		})
	}
}

func TestDeriveSchedLanesDedupAndOrdering(t *testing.T) {
	if lanes, idx := deriveSchedLanes(nil); lanes != nil || idx != nil {
		t.Fatalf("deriveSchedLanes(nil) = (%v, %v), want (nil, nil)", lanes, idx)
	}
	tr := &SchedTrace{
		Workers: []SchedWorkerInfo{
			{Path: "", State: "ignored"},
			{Path: "0.1", Priority: 2, State: "running"},
			{Path: "0.1", Priority: 9, State: "duplicate"}, // duplicate ignored
			{Path: "0", Priority: 1, State: "done"},
		},
		Events: []SchedEvent{
			{Worker: "0.10", PrevWorker: "0.2", Kind: "switch"},
			{Worker: "0.2", PrevWorker: "", Kind: "point"},
		},
		DeadlockCycle: []string{"0.1", "0.3", "0.10", "0.1"},
	}
	lanes, idxMap := deriveSchedLanes(tr)
	wantPaths := []string{"0.1", "0", "0.2", "0.3", "0.10"}
	if len(lanes) != len(wantPaths) {
		t.Fatalf("lane count = %d, want %d (%+v)", len(lanes), len(wantPaths), lanes)
	}
	for i, wp := range wantPaths {
		if lanes[i].Path != wp {
			t.Fatalf("lane[%d].Path = %q, want %q", i, lanes[i].Path, wp)
		}
		if idxMap[wp] != i {
			t.Fatalf("idxMap[%q] = %d, want %d", wp, idxMap[wp], i)
		}
	}
	if !lanes[0].HasInfo || lanes[0].Info.Priority != 2 || !lanes[0].InCycle {
		t.Fatalf("lane[0] unexpected: %+v", lanes[0])
	}
	if !lanes[1].HasInfo || lanes[1].InCycle {
		t.Fatalf("lane[1] unexpected: %+v", lanes[1])
	}
	if lanes[2].HasInfo || lanes[2].InCycle {
		t.Fatalf("lane[2] unexpected: %+v", lanes[2])
	}
	if lanes[3].HasInfo || !lanes[3].InCycle || lanes[4].HasInfo || !lanes[4].InCycle {
		t.Fatalf("cycle flags on extra lanes unexpected: [3]=%+v [4]=%+v", lanes[3], lanes[4])
	}
}
