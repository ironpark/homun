package time_test

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	stdtime "time"

	injecttime "github.com/ironpark/homun/inject/time"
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
		})
	})
}
