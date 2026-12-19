package sim_test

import (
	"context"
	"fmt"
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
