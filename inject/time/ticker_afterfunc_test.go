package time_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	stdtime "time"

	"github.com/ironpark/homun"
	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func TestInjectTime_TickerTickAndAfterFunc(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := stdtime.Date(2026, 8, 1, 0, 0, 0, 0, stdtime.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:          []sim.NodeID{"n1"},
			BaseTime:       base,
			InitialOffsets: map[sim.NodeID]stdtime.Duration{"n1": 2 * stdtime.Hour},
			InitialRates:   map[sim.NodeID]float64{"n1": 2.0},
		})
		defer clk.Close()

		env := &sim.NodeEnv{ID: "n1", Clock: clk.Node("n1")}
		var firedAt atomic.Int64
		sim.WithNode(env, func() {
			if injecttime.Tick(0) != nil || injecttime.Tick(-stdtime.Second) != nil {
				t.Fatalf("expected Tick(<=0) to return nil")
			}

			tk := injecttime.NewTicker(10 * stdtime.Second)
			defer tk.Stop()
			tm := injecttime.AfterFunc(4*stdtime.Second, func() {
				// Callback must inherit NodeEnv (2h offset + 2x rate).
				firedAt.Store(injecttime.Now().Unix())
			})
			if tm.C != nil {
				t.Fatalf("expected AfterFunc Timer.C == nil")
			}
			// 2s true * 2.0 rate = 4s local!
			stdtime.Sleep(2 * stdtime.Second)
			synctest.Wait()
			if got, want := firedAt.Load(), base.Add(2*stdtime.Hour+4*stdtime.Second).Unix(); got != want {
				t.Fatalf("AfterFunc firedAt = %d, want %d", got, want)
			}

			// 3s more true (5s total) * 2.0 rate = 10s local!
			stdtime.Sleep(3 * stdtime.Second)
			synctest.Wait()
			gotTick := <-tk.C
			if want := base.Add(2*stdtime.Hour + 10*stdtime.Second); !gotTick.Equal(want) {
				t.Fatalf("Ticker tick = %v, want %v", gotTick, want)
			}

			// Bound Ticker.Reset(<=0) panics with non-positive interval.
			assertPanicsContains(t, "non-positive interval", func() { tk.Reset(0) })
			assertPanicsContains(t, "non-positive interval", func() { tk.Reset(-stdtime.Second) })
			// Bound NewTicker(<=0) panics with non-positive interval.
			assertPanicsContains(t, "non-positive interval", func() { injecttime.NewTicker(0) })
			assertPanicsContains(t, "non-positive interval", func() { injecttime.NewTicker(-stdtime.Second) })
			// Bound Ticker.Reset(>0) succeeds.
			tk.Reset(4 * stdtime.Second)
			stdtime.Sleep(2 * stdtime.Second) // 2s true * 2x = 4s local
			synctest.Wait()
			select {
			case <-tk.C:
			default:
				t.Fatalf("bound Ticker.Reset(4s) did not fire at 2s true time")
			}
		})
	})
}

func TestInjectTime_UnboundAllFunctionsAndPanicParity(t *testing.T) {
	// Unbound NewTicker(<=0) panic parity + nil/zero Timer/Ticker panic parity.
	assertPanicsContains(t, "non-positive interval", func() { injecttime.NewTicker(0) })
	assertPanicsContains(t, "non-positive interval", func() { injecttime.NewTicker(-stdtime.Millisecond) })
	assertPanicsContains(t, "nil Timer", func() { (*injecttime.Timer)(nil).Stop() })
	assertPanicsContains(t, "nil Timer", func() { (*injecttime.Timer)(nil).Reset(stdtime.Second) })
	assertPanicsContains(t, "uninitialized Timer", func() { (&injecttime.Timer{}).Stop() })
	assertPanicsContains(t, "uninitialized Timer", func() { (&injecttime.Timer{}).Reset(stdtime.Second) })
	assertPanicsContains(t, "nil Ticker", func() { (*injecttime.Ticker)(nil).Stop() })
	assertPanicsContains(t, "nil Ticker", func() { (*injecttime.Ticker)(nil).Reset(stdtime.Second) })
	assertPanicsContains(t, "uninitialized Ticker", func() { (&injecttime.Ticker{}).Reset(stdtime.Second) })
	(&injecttime.Ticker{}).Stop() // zero non-nil Ticker.Stop is safe no-op

	// Exercise unbound AfterFunc, Timer.Reset, Ticker.Reset, Sleep, After, Tick inside synctest bubble.
	synctest.Test(t, func(t *testing.T) {
		start := injecttime.Now()
		injecttime.Sleep(15 * stdtime.Millisecond)
		if got := injecttime.Since(start); got != 15*stdtime.Millisecond {
			t.Fatalf("unbound Sleep/Since = %v, want 15ms", got)
		}

		<-injecttime.After(10 * stdtime.Millisecond)
		if got := injecttime.Since(start); got != 25*stdtime.Millisecond {
			t.Fatalf("unbound After = %v, want 25ms", got)
		}

		// Unbound Timer.Reset.
		tm := injecttime.NewTimer(50 * stdtime.Millisecond)
		if !tm.Reset(10 * stdtime.Millisecond) {
			t.Fatalf("unbound Timer.Reset on active timer = false, want true")
		}
		<-tm.C
		if tm.Stop() {
			t.Fatalf("unbound Timer.Stop after recv = true, want false")
		}

		// Unbound AfterFunc + Reset.
		var afCalls atomic.Int32
		af := injecttime.AfterFunc(20*stdtime.Millisecond, func() {
			afCalls.Add(1)
		})
		if af.C != nil {
			t.Fatalf("unbound AfterFunc.C != nil")
		}
		stdtime.Sleep(20 * stdtime.Millisecond)
		synctest.Wait()
		if afCalls.Load() != 1 {
			t.Fatalf("unbound AfterFunc calls = %d, want 1", afCalls.Load())
		}
		af.Reset(10 * stdtime.Millisecond)
		stdtime.Sleep(10 * stdtime.Millisecond)
		synctest.Wait()
		if afCalls.Load() != 2 {
			t.Fatalf("unbound AfterFunc after Reset calls = %d, want 2", afCalls.Load())
		}

		// Unbound NewTicker + Ticker.Reset + Stop.
		tk := injecttime.NewTicker(30 * stdtime.Millisecond)
		tk.Reset(10 * stdtime.Millisecond)
		t1 := <-tk.C
		if t1.IsZero() {
			t.Fatalf("unbound Ticker delivered zero time")
		}
		tk.Stop()

		// Unbound Tick(<=0) returns nil; Tick(>0) delivers.
		if injecttime.Tick(0) != nil {
			t.Fatalf("unbound Tick(0) != nil")
		}
	})
}

func TestInjectTime_AfterFuncInsideSchedRunPreservesNodeEnvAndTrackedWorker(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		base := stdtime.Date(2026, 9, 1, 0, 0, 0, 0, stdtime.UTC)
		sched.Run(ht, sched.Config{PCTDepth: 1, MaxSteps: 300}, func(_ context.Context) {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:          []sim.NodeID{"n1"},
				BaseTime:       base,
				InitialOffsets: map[sim.NodeID]stdtime.Duration{"n1": stdtime.Hour},
				InitialRates:   map[sim.NodeID]float64{"n1": 2.0},
			})
			defer clk.Close()

			env := &sim.NodeEnv{ID: "n1", Clock: clk.Node("n1")}
			var mu sched.Mutex
			var ran atomic.Bool
			var sawEnv atomic.Bool
			var sawActive atomic.Bool
			var sawTime atomic.Int64

			var tm *injecttime.Timer
			sim.WithNode(env, func() {
				// Schedule AfterFunc for 20ms local (10ms true at 2.0x rate).
				tm = injecttime.AfterFunc(20*stdtime.Millisecond, func() {
					// Must run as a tracked sched worker (can call sched.Point & sched.Mutex
					// without FailureUntracked) AND inherit NodeEnv!
					sawActive.Store(sched.Active())
					sawEnv.Store(sim.CurrentNode() == env)
					sched.Point()
					mu.Lock()
					sawTime.Store(injecttime.Now().UnixNano())
					ran.Store(true)
					mu.Unlock()
				})
			})
			defer tm.Stop()

			// Sleep 10ms true time (20ms local on n1 at 2.0x) and wait until tracked callback finishes.
			sched.Sleep(10 * stdtime.Millisecond)
			for !ran.Load() {
				sched.Sleep(stdtime.Millisecond)
			}

			if !sawActive.Load() {
				ht.Fatalf("AfterFunc callback did not see sched.Active() == true")
			}
			if !sawEnv.Load() {
				ht.Fatalf("AfterFunc callback did not inherit sim.NodeEnv")
			}
			want := base.Add(stdtime.Hour + 20*stdtime.Millisecond).UnixNano()
			if got := sawTime.Load(); got != want {
				ht.Fatalf("AfterFunc callback Now() = %d, want %d", got, want)
			}
		})
	}, homun.WithChecks(6), homun.WithSeed(1), homun.WithWorkers(1), homun.WithNoCache())
}
