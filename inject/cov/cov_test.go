package cov

import (
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun/internal/injectrt"
)

func TestOverlayCovEnableHitAndSnapshot(t *testing.T) {
	hooks := injectrt.GetOverlayCovHooks()
	if hooks == nil || hooks.Active == nil || hooks.Snapshot == nil ||
		hooks.SnapshotEdges == nil || hooks.BeginIter == nil || hooks.DrainCmpLog == nil {
		t.Fatal("expected inject/cov init to register full OverlayCovHooks")
	}
	if !Enable() {
		t.Fatal("expected Enable to return true")
	}
	if !hooks.Active() {
		t.Fatal("expected hooks.Active() to be true after Enable()")
	}

	const (
		siteA = uint32(17)
		siteB = uint32(4099)
	)
	var beforeA, beforeB uint32
	hooks.Snapshot(func(id, cnt uint32) {
		if id == siteA {
			beforeA = cnt
		}
		if id == siteB {
			beforeB = cnt
		}
	})

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 25 {
				Hit(siteA)
			}
		})
	}
	Hit(siteB)
	Hit(siteB + NumSlots) // wraps onto siteB slot
	wg.Wait()

	var afterA, afterB uint32
	hooks.Snapshot(func(id, cnt uint32) {
		if id == siteA {
			afterA = cnt
		}
		if id == siteB {
			afterB = cnt
		}
	})
	if afterA-beforeA != 100 {
		t.Fatalf("siteA delta=%d, want 100", afterA-beforeA)
	}
	if afterB-beforeB != 2 {
		t.Fatalf("siteB delta=%d, want 2", afterB-beforeB)
	}
}

func TestOverlayCovDirectedEdges(t *testing.T) {
	hooks := injectrt.GetOverlayCovHooks()
	const (
		site0 = uint32(0)
		site1 = uint32(101)
		site2 = uint32(202)
	)
	edgeID := func(prev, cur uint32) uint32 {
		return (((prev >> 1) ^ cur) ^ 0x9e37) & (NumSlots - 1)
	}
	e01 := edgeID(site0, site1)
	e12 := edgeID(site1, site2)
	e21 := edgeID(site2, site1)
	if e12 == e21 {
		t.Fatalf("directed edges 1->2 and 2->1 unexpectedly collided: %d", e12)
	}

	readEdge := func(id uint32) uint32 {
		var val uint32
		hooks.SnapshotEdges(func(eid, cnt uint32) {
			if eid == id {
				val = cnt
			}
		})
		return val
	}

	b01, b12, b21 := readEdge(e01), readEdge(e12), readEdge(e21)

	// Iteration 1: 0 -> 1 -> 2 (verifies siteID 0 records outgoing edge and BeginIter resets lastSite)
	hooks.BeginIter()
	Hit(site0)
	Hit(site1)
	Hit(site2)
	_ = hooks.DrainCmpLog()

	// Iteration 2: 2 -> 1 (BeginIter resets lastSite so 2->2 is NOT spuriously recorded across iterations)
	hooks.BeginIter()
	Hit(site2)
	Hit(site1)
	_ = hooks.DrainCmpLog()

	if d := readEdge(e01) - b01; d != 1 {
		t.Fatalf("edge 0->1 delta=%d, want 1", d)
	}
	if d := readEdge(e12) - b12; d != 1 {
		t.Fatalf("edge 1->2 delta=%d, want 1", d)
	}
	if d := readEdge(e21) - b21; d != 1 {
		t.Fatalf("edge 2->1 delta=%d, want 1", d)
	}
}

func TestOverlayCovCmpLogCaptureBoundsAndTypes(t *testing.T) {
	hooks := injectrt.GetOverlayCovHooks()

	// Outside an active iteration, comparisons still evaluate accurately and record nothing.
	_ = hooks.DrainCmpLog()
	if !CmpEq(1, 5, 5) || CmpEq(1, 5, 6) {
		t.Fatal("CmpEq returned wrong boolean")
	}
	if len(hooks.DrainCmpLog()) != 0 {
		t.Fatal("expected no entries captured while inactive")
	}

	type mySigned int16
	type myUnsigned uint32
	type myStr string

	hooks.BeginIter()
	if CmpEq(10, mySigned(-42), mySigned(7)) {
		t.Fatal("expected -42 == 7 to be false")
	}
	if !CmpNe(11, myUnsigned(1), myUnsigned(0xdeadbeef)) {
		t.Fatal("expected 1 != 0xdeadbeef to be true")
	}
	if !CmpLt(12, int8(-5), int8(3)) || !CmpLe(13, uint16(3), uint16(3)) || !CmpGt(14, 9, 2) || !CmpGe(15, 2, 2) {
		t.Fatal("ordered integer comparisons returned wrong boolean")
	}
	longStr := strings.Repeat("A", 120)
	if CmpStrEq(16, myStr(longStr), myStr("HOMUN_MAGIC")) {
		t.Fatal("expected string equality to be false")
	}
	if !CmpStrNe(17, "foo", "bar") {
		t.Fatal("expected string inequality to be true")
	}

	// Simulate a tight loop hitting the same site 500 times; per-site cap must protect downstream sites.
	for i := range 500 {
		_ = CmpLt(20, i, 500)
	}
	_ = CmpEq(21, uint32(123), uint32(0x51a7beef))

	entries := hooks.DrainCmpLog()
	if len(entries) > maxCmpLogEntries {
		t.Fatalf("captured %d entries > cap %d", len(entries), maxCmpLogEntries)
	}

	foundSigned := false
	foundUnsigned := false
	foundLongStr := false
	foundAfterLoop := false
	loopHits := 0
	for _, e := range entries {
		switch e.SiteID {
		case 10:
			foundSigned = e.Kind == injectrt.CmpSigned && e.Op == injectrt.CmpOpEq && int64(e.A) == -42 && int64(e.B) == 7
		case 11:
			foundUnsigned = e.Kind == injectrt.CmpUnsigned && e.Op == injectrt.CmpOpNe && e.A == 1 && e.B == 0xdeadbeef
		case 16:
			foundLongStr = e.Kind == injectrt.CmpString && len(e.StrA) == maxCmpStrBytes && e.StrB == "HOMUN_MAGIC"
		case 20:
			loopHits++
		case 21:
			foundAfterLoop = e.Kind == injectrt.CmpUnsigned && e.A == 123 && e.B == 0x51a7beef
		}
	}
	if !foundSigned || !foundUnsigned || !foundLongStr {
		t.Fatalf("missing expected typed CmpLog entries: signed=%v unsigned=%v str=%v", foundSigned, foundUnsigned, foundLongStr)
	}
	if loopHits != maxCmpPerSite {
		t.Fatalf("expected loop site to be capped at %d hits, got %d", maxCmpPerSite, loopHits)
	}
	if !foundAfterLoop {
		t.Fatal("downstream comparison after tight loop was starved out of CmpLog buffer")
	}

	// Concurrent safety under -race.
	hooks.BeginIter()
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 50 {
				_ = CmpEq(uint32(100+g*50+i), i, 42)
				_ = CmpStrEq(uint32(300+g), "a", "b")
			}
		})
	}
	wg.Wait()
	_ = hooks.DrainCmpLog()
}
