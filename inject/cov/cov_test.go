package cov

import (
	"sync"
	"testing"

	"github.com/ironpark/homun/internal/injectrt"
)

func TestOverlayCovEnableHitAndSnapshot(t *testing.T) {
	hooks := injectrt.GetOverlayCovHooks()
	if hooks == nil || hooks.Active == nil || hooks.Snapshot == nil {
		t.Fatal("expected inject/cov init to register OverlayCovHooks")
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
