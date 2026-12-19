package injectrt

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHookRegistrationsAndRestore(t *testing.T) {
	t.Run("disk_hooks", func(t *testing.T) {
		orig := GetDiskHooks()
		defer RegisterDiskHooks(orig)

		RegisterDiskHooks(nil)
		if got := GetDiskHooks(); got != nil {
			t.Fatalf("GetDiskHooks() after nil reset = %v, want nil", got)
		}

		h1 := &DiskHooks{
			ResolvePath: func(p string) (any, string, string, error) { return "d1", p, "", nil },
		}
		RegisterDiskHooks(h1)
		if got := GetDiskHooks(); got != h1 {
			t.Fatalf("GetDiskHooks() = %p, want %p", got, h1)
		}

		h2 := &DiskHooks{
			ResolveRename: func(o, n string) (any, string, string, error) { return "d2", o, n, nil },
		}
		RegisterDiskHooks(h2)
		if got := GetDiskHooks(); got != h2 {
			t.Fatalf("GetDiskHooks() after overwrite = %p, want %p", got, h2)
		}

		RegisterDiskHooks(nil)
		if got := GetDiskHooks(); got != nil {
			t.Fatalf("GetDiskHooks() after second nil reset = %v, want nil", got)
		}
	})

	t.Run("clock_hooks", func(t *testing.T) {
		orig := GetClockHooks()
		defer RegisterClockHooks(orig)

		RegisterClockHooks(nil)
		if got := GetClockHooks(); got != nil {
			t.Fatalf("GetClockHooks() = %v, want nil", got)
		}
		h1 := &ClockHooks{CurrentClock: func() any { return "c1" }}
		h2 := &ClockHooks{CurrentClock: func() any { return "c2" }}
		RegisterClockHooks(h1)
		if GetClockHooks() != h1 {
			t.Fatal("GetClockHooks() did not return h1")
		}
		RegisterClockHooks(h2)
		if GetClockHooks() != h2 {
			t.Fatal("GetClockHooks() did not return h2")
		}
		RegisterClockHooks(nil)
		if GetClockHooks() != nil {
			t.Fatal("GetClockHooks() not reset to nil")
		}
	})

	t.Run("rand_hooks", func(t *testing.T) {
		orig := GetRandHooks()
		defer RegisterRandHooks(orig)

		RegisterRandHooks(nil)
		if got := GetRandHooks(); got != nil {
			t.Fatalf("GetRandHooks() = %v, want nil", got)
		}
		h1 := &RandHooks{CurrentRand: func() any { return "r1" }}
		h2 := &RandHooks{CurrentRand: func() any { return "r2" }}
		RegisterRandHooks(h1)
		if GetRandHooks() != h1 {
			t.Fatal("GetRandHooks() did not return h1")
		}
		RegisterRandHooks(h2)
		if GetRandHooks() != h2 {
			t.Fatal("GetRandHooks() did not return h2")
		}
		RegisterRandHooks(nil)
		if GetRandHooks() != nil {
			t.Fatal("GetRandHooks() not reset to nil")
		}
	})

	t.Run("net_hooks", func(t *testing.T) {
		orig := GetNetHooks()
		defer RegisterNetHooks(orig)

		RegisterNetHooks(nil)
		if got := GetNetHooks(); got != nil {
			t.Fatalf("GetNetHooks() = %v, want nil", got)
		}
		h1 := &NetHooks{CurrentNet: func() any { return "n1" }}
		h2 := &NetHooks{CurrentNet: func() any { return "n2" }}
		RegisterNetHooks(h1)
		if GetNetHooks() != h1 {
			t.Fatal("GetNetHooks() did not return h1")
		}
		RegisterNetHooks(h2)
		if GetNetHooks() != h2 {
			t.Fatal("GetNetHooks() did not return h2")
		}
		RegisterNetHooks(nil)
		if GetNetHooks() != nil {
			t.Fatal("GetNetHooks() not reset to nil")
		}
	})

	t.Run("bubble_id_func", func(t *testing.T) {
		orig := bubbleIDFn.Load()
		defer bubbleIDFn.Store(orig)

		RegisterBubbleIDFunc(nil)
		if got := CurrentBubbleID(); got != 0 {
			t.Fatalf("CurrentBubbleID() with nil func = %d, want 0", got)
		}

		RegisterBubbleIDFunc(func() uint64 { return 42 })
		if got := CurrentBubbleID(); got != 42 {
			t.Fatalf("CurrentBubbleID() = %d, want 42", got)
		}

		RegisterBubbleIDFunc(func() uint64 { return 99 })
		if got := CurrentBubbleID(); got != 99 {
			t.Fatalf("CurrentBubbleID() after overwrite = %d, want 99", got)
		}

		RegisterBubbleIDFunc(nil)
		if got := CurrentBubbleID(); got != 0 {
			t.Fatalf("CurrentBubbleID() after nil reset = %d, want 0", got)
		}
	})
}

func TestSyncTestBubbleRefcounting(t *testing.T) {
	// bubbleID == 0 must be a complete no-op.
	BeginSyncTestBubble(0)
	EndSyncTestBubble(0)
	bubbleTeardownMu.Lock()
	if _, ok := managedBubbles[0]; ok {
		bubbleTeardownMu.Unlock()
		t.Fatal("bubbleID 0 must never be stored in managedBubbles")
	}
	bubbleTeardownMu.Unlock()

	const bid uint64 = 1001
	defer func() {
		bubbleTeardownMu.Lock()
		delete(managedBubbles, bid)
		delete(bubbleTeardowns, bid)
		bubbleTeardownMu.Unlock()
	}()

	// Nested Begin increments refcount; End decrements cleanly without underflow.
	BeginSyncTestBubble(bid)
	BeginSyncTestBubble(bid)
	BeginSyncTestBubble(bid)

	bubbleTeardownMu.Lock()
	if got := managedBubbles[bid]; got != 3 {
		bubbleTeardownMu.Unlock()
		t.Fatalf("managedBubbles[%d] = %d, want 3", bid, got)
	}
	bubbleTeardownMu.Unlock()

	EndSyncTestBubble(bid)
	bubbleTeardownMu.Lock()
	if got := managedBubbles[bid]; got != 2 {
		bubbleTeardownMu.Unlock()
		t.Fatalf("managedBubbles[%d] after 1st End = %d, want 2", bid, got)
	}
	bubbleTeardownMu.Unlock()

	EndSyncTestBubble(bid)
	EndSyncTestBubble(bid)
	bubbleTeardownMu.Lock()
	if _, ok := managedBubbles[bid]; ok {
		bubbleTeardownMu.Unlock()
		t.Fatalf("managedBubbles[%d] should be deleted after matching Ends", bid)
	}
	bubbleTeardownMu.Unlock()

	// Extra End calls must not underflow or recreate entry.
	EndSyncTestBubble(bid)
	EndSyncTestBubble(bid)
	bubbleTeardownMu.Lock()
	if n, ok := managedBubbles[bid]; ok || n != 0 {
		bubbleTeardownMu.Unlock()
		t.Fatalf("extra End created/underflowed entry: ok=%v n=%d", ok, n)
	}
	bubbleTeardownMu.Unlock()
}

func TestRegisterAndRunBubbleTeardowns(t *testing.T) {
	// No-ops for bubbleID==0, fn==nil, unmanaged bubble, and Run/Discard(0).
	unregZero := RegisterBubbleTeardown(0, func() { t.Error("should never run") })
	unregZero()

	const unmanaged uint64 = 2001
	unregUnmanaged := RegisterBubbleTeardown(unmanaged, func() { t.Error("should never run") })
	unregUnmanaged()

	RunBubbleTeardowns(0)
	DiscardBubbleTeardowns(0)

	const bid uint64 = 2002
	BeginSyncTestBubble(bid)
	unregNil := RegisterBubbleTeardown(bid, nil)
	unregNil()

	var order []string
	RegisterBubbleTeardown(bid, func() { order = append(order, "first") })
	unregSecond := RegisterBubbleTeardown(bid, func() { order = append(order, "second-removed") })
	RegisterBubbleTeardown(bid, func() {
		order = append(order, "third")
		// Dynamic registration during RunBubbleTeardowns must also run in LIFO order.
		RegisterBubbleTeardown(bid, func() { order = append(order, "dyn-1") })
		RegisterBubbleTeardown(bid, func() { order = append(order, "dyn-2") })
	})
	RegisterBubbleTeardown(bid, func() { order = append(order, "fourth") })

	// Unregister is idempotent and removes only the targeted hook.
	unregSecond()
	unregSecond()

	RunBubbleTeardowns(bid)

	want := []string{"fourth", "third", "first", "dyn-2", "dyn-1"}
	if !slices.Equal(order, want) {
		t.Fatalf("teardown order = %v, want %v", order, want)
	}

	// Refcount and teardown map must be fully released after RunBubbleTeardowns.
	bubbleTeardownMu.Lock()
	_, hasManaged := managedBubbles[bid]
	_, hasTeardowns := bubbleTeardowns[bid]
	bubbleTeardownMu.Unlock()
	if hasManaged || hasTeardowns {
		t.Fatalf("expected clean state after RunBubbleTeardowns: managed=%v teardowns=%v", hasManaged, hasTeardowns)
	}

	// Unregistering the sole hook deletes the map entry completely.
	BeginSyncTestBubble(bid)
	unregSole := RegisterBubbleTeardown(bid, func() { t.Error("sole hook should not run") })
	unregSole()
	bubbleTeardownMu.Lock()
	_, hasAfterUnreg := bubbleTeardowns[bid]
	bubbleTeardownMu.Unlock()
	if hasAfterUnreg {
		t.Fatal("expected bubbleTeardowns entry deleted after unregistering sole hook")
	}
	EndSyncTestBubble(bid)
}

func TestRunBubbleTeardownsMultiPanicResilience(t *testing.T) {
	const bid uint64 = 3001
	BeginSyncTestBubble(bid)

	var ran []string
	RegisterBubbleTeardown(bid, func() {
		ran = append(ran, "hook1-runs-after-panics")
	})
	RegisterBubbleTeardown(bid, func() {
		ran = append(ran, "hook2-second-panic")
		panic("second-panic")
	})
	RegisterBubbleTeardown(bid, func() {
		ran = append(ran, "hook3-runs-between-panics")
	})
	RegisterBubbleTeardown(bid, func() {
		ran = append(ran, "hook4-first-panic")
		panic("first-panic")
	})

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		RunBubbleTeardowns(bid)
	}()

	if recovered != "first-panic" {
		t.Fatalf("recovered panic = %#v, want %q", recovered, "first-panic")
	}
	want := []string{
		"hook4-first-panic",
		"hook3-runs-between-panics",
		"hook2-second-panic",
		"hook1-runs-after-panics",
	}
	if !slices.Equal(ran, want) {
		t.Fatalf("hooks executed = %v, want %v", ran, want)
	}

	// Refcount must still be decremented even when hooks panicked.
	bubbleTeardownMu.Lock()
	_, hasManaged := managedBubbles[bid]
	_, hasTeardowns := bubbleTeardowns[bid]
	bubbleTeardownMu.Unlock()
	if hasManaged || hasTeardowns {
		t.Fatalf("expected clean state after panicking RunBubbleTeardowns: managed=%v teardowns=%v", hasManaged, hasTeardowns)
	}
}

func TestDiscardBubbleTeardowns(t *testing.T) {
	const bid uint64 = 4001
	BeginSyncTestBubble(bid)
	BeginSyncTestBubble(bid) // nested refcount == 2

	called := false
	RegisterBubbleTeardown(bid, func() { called = true })

	DiscardBubbleTeardowns(bid)
	if called {
		t.Fatal("DiscardBubbleTeardowns must not invoke registered hooks")
	}

	// Nested refcount > 1 must be decremented to 1 (preserved), while hooks are dropped.
	bubbleTeardownMu.Lock()
	rc := managedBubbles[bid]
	_, hasTeardowns := bubbleTeardowns[bid]
	bubbleTeardownMu.Unlock()
	if rc != 1 {
		t.Fatalf("managedBubbles[%d] after first Discard = %d, want 1", bid, rc)
	}
	if hasTeardowns {
		t.Fatal("expected bubbleTeardowns dropped on DiscardBubbleTeardowns")
	}

	// Bubble is still managed (refcount == 1), so another hook can be registered and discarded cleanly.
	RegisterBubbleTeardown(bid, func() { called = true })
	DiscardBubbleTeardowns(bid)
	if called {
		t.Fatal("second DiscardBubbleTeardowns must not invoke hook")
	}

	bubbleTeardownMu.Lock()
	_, stillManaged := managedBubbles[bid]
	_, stillHasTeardowns := bubbleTeardowns[bid]
	bubbleTeardownMu.Unlock()
	if stillManaged || stillHasTeardowns {
		t.Fatalf("expected clean state after final Discard: managed=%v teardowns=%v", stillManaged, stillHasTeardowns)
	}
}

func TestBubbleTeardownsConcurrentStress(t *testing.T) {
	const workers = 16
	const iters = 100

	var executed atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			base := uint64(100000 + workerID*1000)
			for i := range iters {
				bid := base + uint64(i)
				BeginSyncTestBubble(bid)
				u1 := RegisterBubbleTeardown(bid, func() { executed.Add(1) })
				RegisterBubbleTeardown(bid, func() { executed.Add(1) })
				if i%3 == 0 {
					u1()
					DiscardBubbleTeardowns(bid)
				} else {
					if i%2 == 0 {
						u1()
					}
					RunBubbleTeardowns(bid)
				}
			}
		}(w)
	}
	wg.Wait()

	if executed.Load() == 0 {
		t.Fatal("expected concurrent teardowns to execute")
	}

	bubbleTeardownMu.Lock()
	for w := range workers {
		base := uint64(100000 + w*1000)
		for i := range iters {
			bid := base + uint64(i)
			if _, ok := managedBubbles[bid]; ok {
				bubbleTeardownMu.Unlock()
				t.Fatalf("leaked managedBubbles entry for %d", bid)
			}
			if _, ok := bubbleTeardowns[bid]; ok {
				bubbleTeardownMu.Unlock()
				t.Fatalf("leaked bubbleTeardowns entry for %d", bid)
			}
		}
	}
	bubbleTeardownMu.Unlock()
}
