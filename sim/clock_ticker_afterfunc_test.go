package sim_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func TestNodeClockTicker_PhaseAlignmentUnbufferedStopResetAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1"},
			BaseTime: base,
		})
		defer clk.Close()
		nc := clk.Node("n1")

		// Zero/negative period panics matching stdlib time.NewTicker.
		assertPanics(t, "NewTicker(0)", func() { nc.NewTicker(0) })
		assertPanics(t, "NewTicker(-1s)", func() { nc.NewTicker(-time.Second) })
		var zeroTk sim.Ticker
		zeroTk.Stop() // no-op
		assertPanics(t, "zero Ticker.Reset", func() { zeroTk.Reset(time.Second) })

		tk := nc.NewTicker(10 * time.Second)
		defer tk.Stop()
		if cap(tk.C()) != 0 || len(tk.C()) != 0 {
			t.Fatalf("expected unbuffered Ticker.C(), got cap=%d len=%d", cap(tk.C()), len(tk.C()))
		}
		assertPanics(t, "Ticker.Reset(0)", func() { tk.Reset(0) })

		// Stall past 3.5 periods (35s): first tick stamped +10s, next aligned tick stamped +40s!
		time.Sleep(35 * time.Second)
		synctest.Wait()

		first := <-tk.C()
		if want := base.Add(10 * time.Second); !first.Equal(want) {
			t.Fatalf("first stalled tick = %v, want %v", first, want)
		}
		second := <-tk.C()
		if want := base.Add(40 * time.Second); !second.Equal(want) {
			t.Fatalf("second phase-aligned tick = %v, want %v", second, want)
		}

		// Reset cancels any pending tick immediately without requiring an extra synctest.Wait().
		time.Sleep(15 * time.Second) // now 55s; +50s tick is pending on unbuffered C()
		synctest.Wait()
		tk.Reset(5 * time.Second)
		select {
		case v, ok := <-tk.C():
			t.Fatalf("expected no stale tick after Reset, got (%v, ok=%v)", v, ok)
		default:
		}
		third := <-tk.C()
		if want := base.Add(60 * time.Second); !third.Equal(want) {
			t.Fatalf("tick after Reset = %v, want %v", third, want)
		}

		// Stop cancels any pending tick immediately without closing C().
		time.Sleep(10 * time.Second) // now 70s; +65s tick is pending
		synctest.Wait()
		tk.Stop()
		select {
		case v, ok := <-tk.C():
			t.Fatalf("expected no tick after Stop, got (%v, ok=%v)", v, ok)
		default:
		}
	})
}

func TestNodeClock_MaxDurationHalfRateDoesNotSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:        []sim.NodeID{"n1"},
			InitialRates: map[sim.NodeID]float64{"n1": 0.5},
		})
		defer clk.Close()
		nc := clk.Node("n1")
		tm := nc.NewTimer(time.Duration(1 << 62))
		defer tm.Stop()
		// Must not overflow bubble.now + trueDelay into an infinite re-arm spin.
		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case v := <-tm.C():
			t.Fatalf("saturated 0.5x timer fired unexpectedly: %v", v)
		default:
		}
	})
}

func TestNodeClockTicker_UnreadTickerPreservesSynctestDeadlockDetection(t *testing.T) {
	var panicked atomic.Bool
	func() {
		defer func() {
			if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "deadlock") {
				panicked.Store(true)
			} else if r != nil {
				panic(r)
			}
		}()
		synctest.Test(t, func(t *testing.T) {
			clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n1"}})
			// Deliberately create an unread ticker and block forever: synctest MUST detect deadlock
			// immediately instead of spinning billions of self-rearming AfterFunc callbacks!
			tk := clk.Node("n1").NewTicker(time.Second)
			ch := make(chan struct{})
			<-ch
			tk.Stop()
			clk.Close()
		})
	}()
	if !panicked.Load() {
		t.Fatalf("expected unread sim.Ticker + blocked root to trigger immediate synctest deadlock panic")
	}
}

func TestNodeClockAfterFunc_AllFireSitesAndCancelSafety(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1"},
			BaseTime: base,
		})
		defer clk.Close()
		nc := clk.Node("n1")

		// 1. C() is nil and callback runs unlocked (can call Reset/Now safely).
		var fires atomic.Int32
		var tmPtr atomic.Pointer[sim.Timer]
		tm := nc.AfterFunc(5*time.Second, func() {
			n := fires.Add(1)
			_ = nc.Now()
			if n == 1 {
				// Reset(<=0) must fire asynchronously without blocking on nil C().
				tmPtr.Load().Reset(0)
			}
		})
		tmPtr.Store(tm)
		if tm.C() != nil {
			t.Fatalf("expected AfterFunc timer C() == nil")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if got := fires.Load(); got != 2 {
			t.Fatalf("expected 2 fires (normal + Reset(0)), got %d", got)
		}

		// 2. JumpMono must fire due AfterFunc callbacks (never silently drop them).
		var jumpFired atomic.Bool
		nc.AfterFunc(30*time.Second, func() {
			jumpFired.Store(true)
		})
		clk.JumpMono("n1", 30*time.Second)
		if !jumpFired.Load() {
			t.Fatalf("expected JumpMono to fire due AfterFunc callback")
		}

		// 3. Nil callback can be created and safely stopped before expiry.
		nilTm := nc.AfterFunc(time.Minute, nil)
		if !nilTm.Stop() {
			t.Fatalf("expected Stop() on armed nil-callback AfterFunc to return true")
		}

		// 4. Immediate AfterFunc(0, f) fires asynchronously without holding lock.
		var immFired atomic.Bool
		nc.AfterFunc(0, func() {
			_ = nc.Now()
			immFired.Store(true)
		})
		synctest.Wait()
		if !immFired.Load() {
			t.Fatalf("expected immediate AfterFunc(0) to fire")
		}
	})
}

func TestNewClockInsideSchedRunWithRateAndOffset(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			// Must NOT panic with "wait already in progress" (verifyInBubble uses BubbleID).
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:          []sim.NodeID{"n1"},
				BaseTime:       base,
				InitialOffsets: map[sim.NodeID]time.Duration{"n1": time.Hour},
				InitialRates:   map[sim.NodeID]float64{"n1": 2.0},
			})
			defer clk.Close()
			nc := clk.Node("n1")
			if got := nc.Now(); !got.Equal(base.Add(time.Hour)) {
				ht.Fatalf("expected offset +1h, got %v", got)
			}
			// At 2x rate, 10s of virtual sleep advances local Mono by 20s!
			var done atomic.Bool
			tk := nc.NewTicker(10 * time.Second)
			defer tk.Stop()
			sched.Go(func() {
				tick := <-tk.C()
				if !tick.Equal(base.Add(time.Hour + 10*time.Second)) {
					ht.Fatalf("expected 2x-rate ticker at +1h10s, got %v", tick)
				}
				done.Store(true)
			})
			sched.Sleep(5 * time.Second) // 5s true * 2.0 rate = 10s local
			for !done.Load() {
				sched.Sleep(time.Second)
			}
		})
	}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())
}

func TestNodeClock_SlowRateOverflowRearmAndConcurrentTickerStopReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:        []sim.NodeID{"n1"},
			BaseTime:     base,
			InitialRates: map[sim.NodeID]float64{"n1": 0.1},
		})
		defer clk.Close()
		nc := clk.Node("n1")

		// 200y overflows int64 true duration at 0.1x rate, but fits (20y) once sped up to 10x.
		const longDur = 200 * 365 * 24 * time.Hour
		var timerFired atomic.Bool
		nc.AfterFunc(longDur, func() {
			timerFired.Store(true)
		})
		tk := nc.NewTicker(longDur)
		defer tk.Stop()

		clk.SetRate("n1", 10.0)
		time.Sleep(longDur/10 + time.Second)
		synctest.Wait()

		if !timerFired.Load() {
			t.Fatalf("AfterFunc armed during slow-rate overflow did not fire after SetRate(10.0)")
		}
		select {
		case <-tk.C():
		default:
			t.Fatalf("Ticker armed during slow-rate overflow did not deliver after SetRate(10.0)")
		}
	})

	// Concurrent Stop/Reset cycles while ticks deliver must remain race-free and deadlock-free.
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1"},
			BaseTime: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		})
		defer clk.Close()
		nc := clk.Node("n1")
		tk := nc.NewTicker(10 * time.Millisecond)

		var wg sync.WaitGroup
		wg.Go(func() {
			for range 20 {
				time.Sleep(10 * time.Millisecond)
				tk.Reset(10 * time.Millisecond)
			}
		})
		wg.Go(func() {
			for range 20 {
				time.Sleep(15 * time.Millisecond)
				tk.Reset(5 * time.Millisecond)
			}
		})
		wg.Go(func() {
			for range 10 {
				select {
				case <-tk.C():
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
		wg.Wait()
		tk.Stop()
	})
}

func TestClock_SyncTestBubbleExitAutoTeardown(t *testing.T) {
	// 1. Unstopped NodeClock.NewTicker (including parked unread tick) exits homun.SyncTest cleanly
	//    without calling tk.Stop() or clk.Close().
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n1"},
				BaseTime: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			})
			nc := clk.Node("n1")
			tk1 := nc.NewTicker(10 * time.Millisecond)
			_ = nc.NewTicker(time.Hour) // unfired ticker

			// Let tk1 fire and park a tick on its unbuffered channel, and deliberately do NOT
			// read it, stop it, or call clk.Close().
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()
			_ = tk1
		})
	}, homun.WithPropID("unstopped_ticker"), homun.WithChecks(5), homun.WithNoCache())

	// 2. Unstopped inject/time.Tick bound to sim.NodeClock exits homun.SyncTest cleanly
	//    without calling clk.Close().
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n1"},
				BaseTime: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			})
			unbind := sim.BindClock(clk.Node("n1"))
			defer unbind()

			ch := injecttime.Tick(10 * time.Millisecond)
			// Read one tick, then let a second tick fire and park unread before returning cleanly.
			<-ch
			time.Sleep(15 * time.Millisecond)
			synctest.Wait()
		})
	}, homun.WithPropID("unstopped_inject_tick"), homun.WithChecks(5), homun.WithNoCache())

	// 3. Explicit clk.Close() unregisters the teardown cleanly and is idempotent.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n1"}})
			_ = clk.Node("n1").NewTicker(5 * time.Millisecond)
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()
			clk.Close()
			clk.Close()
		})
	}, homun.WithPropID("explicit_close"), homun.WithChecks(3), homun.WithNoCache())

	// 4. Unstopped inject/time.Tick + deadlocked goroutine STILL preserves synctest deadlock detection.
	var panicked atomic.Bool
	func() {
		defer func() {
			if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "deadlock") {
				panicked.Store(true)
			} else if r != nil {
				panic(r)
			}
		}()
		synctest.Test(t, func(t *testing.T) {
			clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n1"}})
			unbind := sim.BindClock(clk.Node("n1"))
			defer unbind()
			_ = injecttime.Tick(time.Second)
			ch := make(chan struct{})
			<-ch
		})
	}()
	if !panicked.Load() {
		t.Fatalf("expected unstopped inject/time.Tick + blocked root to trigger synctest deadlock")
	}
}

func TestClock_ConcurrentCloseSynchronizesAllCallers(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n1", "n2"},
				BaseTime: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			})
			var tickers []*sim.Ticker
			for _, id := range []sim.NodeID{"n1", "n2"} {
				nc := clk.Node(id)
				for range 4 {
					tickers = append(tickers, nc.NewTicker(5*time.Millisecond))
				}
			}
			// Let all 8 tickers fire and park their deliverAndRearm goroutines on unbuffered C().
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()

			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					<-start
					clk.Close()
				})
			}
			close(start)
			// Root goroutine races Close() with the 4 worker callers; every caller must wait
			// until all deliverAndRearm goroutines have exited before returning.
			clk.Close()
			for _, tk := range tickers {
				select {
				case v := <-tk.C():
					t.Fatalf("received tick %v after Close() returned", v)
				default:
				}
			}
			wg.Wait()
		})
	}
}

func TestNodeClockTicker_JumpMonoSetRateJumpWallAndResetNode(t *testing.T) {
	// 1. Ticker + JumpMono: 1 period, 5 periods phase-aligned no burst, and while delivering==true.
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1"},
			BaseTime: base,
		})
		defer clk.Close()
		nc := clk.Node("n1")
		tk := nc.NewTicker(10 * time.Second)
		defer tk.Stop()

		// 1 period JumpMono: fires tick stamped at +10s, no burst, next at +20s.
		clk.JumpMono("n1", 10*time.Second)
		t1 := <-tk.C()
		if !t1.Equal(base.Add(10 * time.Second)) {
			t.Fatalf("1-period JumpMono tick = %v, want +10s", t1)
		}
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("unexpected burst after 1-period JumpMono: %v", v)
		default:
		}

		// 5 periods + 5s JumpMono (mono: 10s -> 65s): fires single tick at +20s, no burst,
		// next phase-aligned tick arrives after 5s at +70s!
		clk.JumpMono("n1", 55*time.Second)
		t2 := <-tk.C()
		if !t2.Equal(base.Add(20 * time.Second)) {
			t.Fatalf("5-period JumpMono tick = %v, want +20s", t2)
		}
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("unexpected burst after 5-period JumpMono: %v", v)
		default:
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("ticker fired before phase-aligned +70s: %v", v)
		default:
		}
		time.Sleep(1 * time.Second)
		synctest.Wait()
		t3 := <-tk.C()
		if !t3.Equal(base.Add(70 * time.Second)) {
			t.Fatalf("phase-aligned tick after 5-period jump = %v, want +70s", t3)
		}
		synctest.Wait()

		// While delivering == true (tick parked unread on C()), another JumpMono must NOT spawn
		// a duplicate delivery goroutine or burst.
		clk.JumpMono("n1", 10*time.Second) // mono=80s -> +80s tick parked (delivering==true)
		clk.JumpMono("n1", 25*time.Second) // mono=105s -> still only the single +80s tick parked
		t4 := <-tk.C()
		if !t4.Equal(base.Add(80 * time.Second)) {
			t.Fatalf("parked delivering tick = %v, want +80s", t4)
		}
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("duplicate delivery goroutine burst after JumpMono during delivering: %v", v)
		default:
		}
		// Next phase-aligned tick is at +110s (5s remaining).
		time.Sleep(5 * time.Second)
		synctest.Wait()
		t5 := <-tk.C()
		if !t5.Equal(base.Add(110 * time.Second)) {
			t.Fatalf("next tick after delivering JumpMono = %v, want +110s", t5)
		}
	})

	// 2. Ticker + dynamic SetRate mid-period + JumpWall + ResetNode/ResetAll.
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1", "n2"},
			BaseTime: base,
		})
		defer clk.Close()
		n1 := clk.Node("n1")
		n2 := clk.Node("n2")

		// 100ms ticker at 1.0x; after 40ms true time, slow to 0.5x -> remaining 60ms local needs 120ms true.
		tk := n1.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		time.Sleep(40 * time.Millisecond)
		clk.SetRate("n1", 0.5)

		// JumpWall forward by +1h must NOT trigger the monotonic ticker early.
		clk.JumpWall("n1", time.Hour)
		time.Sleep(119 * time.Millisecond)
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("ticker fired early at 159ms true time / after JumpWall: %v", v)
		default:
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		tick := <-tk.C()
		// Tick wall time reflects the +1h JumpWall and +100ms local elapsed.
		if want := base.Add(time.Hour + 100*time.Millisecond); !tick.Equal(want) {
			t.Fatalf("mid-period SetRate+JumpWall tick = %v, want %v", tick, want)
		}
		synctest.Wait()

		// Configure n2 skew/rate too, then ResetNode("n1") must reset ONLY n1 and re-arm its ticker at 1.0x!
		clk.SetRate("n2", 2.0)
		clk.JumpWall("n2", -5*time.Minute)
		clk.ResetNode("n1")
		if clk.Rate("n1") != 1.0 || clk.WallSkew("n1") != 0 {
			t.Fatalf("ResetNode(n1) left rate=%.3f skew=%v", clk.Rate("n1"), clk.WallSkew("n1"))
		}
		if clk.Rate("n2") != 2.0 || clk.WallSkew("n2") == 0 {
			t.Fatalf("ResetNode(n1) unexpectedly altered n2: rate=%.3f skew=%v", clk.Rate("n2"), clk.WallSkew("n2"))
		}
		// Next tick on n1 should now arrive after 100ms true time (since rate was reset to 1.0x).
		time.Sleep(99 * time.Millisecond)
		synctest.Wait()
		select {
		case v := <-tk.C():
			t.Fatalf("n1 ticker fired early after ResetNode: %v", v)
		default:
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		select {
		case <-tk.C():
		default:
			t.Fatalf("n1 ticker did not fire at 100ms after ResetNode restored 1.0x rate")
		}
		_ = n2

		// ResetAll resets remaining node n2 as well.
		clk.ResetAll()
		if clk.Rate("n2") != 1.0 || clk.WallSkew("n2") != 0 {
			t.Fatalf("ResetAll left n2 rate=%.3f skew=%v", clk.Rate("n2"), clk.WallSkew("n2"))
		}
	})
}

func TestNodeClock_TickerAndAfterFuncOnClosedClockAndSetRateStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"n1"},
			BaseTime: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		})
		nc := clk.Node("n1")

		// 1. AfterFunc + SetRate mid-flight & Stop()==false after fire.
		var afFired atomic.Bool
		af := nc.AfterFunc(200*time.Millisecond, func() {
			afFired.Store(true)
		})
		time.Sleep(50 * time.Millisecond)
		clk.SetRate("n1", 0.5) // 150ms remaining local -> 300ms true
		time.Sleep(299 * time.Millisecond)
		synctest.Wait()
		if afFired.Load() {
			t.Fatalf("AfterFunc fired early after SetRate(0.5)")
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if !afFired.Load() {
			t.Fatalf("AfterFunc did not fire at exact 350ms true time")
		}
		if af.Stop() {
			t.Fatalf("AfterFunc.Stop() after firing = true, want false")
		}

		// Create a live ticker and timer before closing so we can also test Reset on closed Clock.
		preTk := nc.NewTicker(10 * time.Millisecond)
		preAf := nc.AfterFunc(10*time.Millisecond, func() {
			t.Errorf("preAf callback should not fire after Close")
		})
		clk.Close()

		// 2. Ticker / AfterFunc created or Reset on closed Clock must never fire or panic.
		closedTk := nc.NewTicker(5 * time.Millisecond)
		closedTk.Reset(5 * time.Millisecond)
		preTk.Reset(5 * time.Millisecond)

		var closedAfFired atomic.Bool
		closedAf := nc.AfterFunc(5*time.Millisecond, func() {
			closedAfFired.Store(true)
		})
		if closedAf.Stop() {
			t.Fatalf("AfterFunc created on closed Clock: Stop()=true, want false")
		}
		if closedAf.Reset(5 * time.Millisecond) {
			t.Fatalf("AfterFunc.Reset on closed Clock = true, want false")
		}
		if preAf.Reset(5 * time.Millisecond) {
			t.Fatalf("preAf.Reset on closed Clock = true, want false")
		}

		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if closedAfFired.Load() {
			t.Fatalf("AfterFunc on closed Clock fired unexpectedly")
		}
		for _, tk := range []*sim.Ticker{closedTk, preTk} {
			select {
			case v := <-tk.C():
				t.Fatalf("Ticker on closed Clock delivered %v", v)
			default:
			}
			tk.Stop()
		}
	})
}

func TestClock_SubprocessSyncTestDeadlockWithUnstoppedTicker(t *testing.T) {
	if os.Getenv("HOMUN_SUBPROC_DEADLOCK_TICKER") == "1" {
		homun.Check(t, func(ht *homun.T) {
			homun.SyncTest(ht, func(ht *homun.T) {
				clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n1"}})
				_ = clk.Node("n1").NewTicker(10 * time.Millisecond)
				ch := make(chan struct{})
				go func() {
					<-ch
				}()
				<-ch
			})
		}, homun.WithChecks(1), homun.WithNoCache())
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestClock_SubprocessSyncTestDeadlockWithUnstoppedTicker$")
	cmd.Env = append(os.Environ(), "HOMUN_SUBPROC_DEADLOCK_TICKER=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected subprocess homun.SyncTest deadlock to fail, but exited 0:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(string(out)), "deadlock") {
		t.Fatalf("expected deadlock message in subprocess output, got:\n%s", out)
	}
}
