package sim_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

func TestClock_PerNodeSkewDriftAndNTPJumpIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    []sim.NodeID{"fast", "normal", "slow"},
			BaseTime: base,
			InitialOffsets: map[sim.NodeID]time.Duration{
				"fast": +200 * time.Millisecond,
				"slow": -300 * time.Millisecond,
			},
			InitialRates: map[sim.NodeID]float64{
				"fast": 2.0,
				"slow": 0.5,
			},
		})
		defer clk.Close()

		fast := clk.Node("fast")
		normal := clk.Node("normal")
		slow := clk.Node("slow")

		if got := fast.Now().Sub(base); got != 200*time.Millisecond {
			t.Fatalf("fast initial offset=%s, want 200ms", got)
		}
		if got := slow.Now().Sub(base); got != -300*time.Millisecond {
			t.Fatalf("slow initial offset=%s, want -300ms", got)
		}

		// Advance bubble true time by 100ms:
		//   normal: +100ms mono, +100ms wall
		//   fast (2.0x): +200ms mono, +200ms wall (total offset +300ms)
		//   slow (0.5x): +50ms mono, +50ms wall (total offset -350ms)
		time.Sleep(100 * time.Millisecond)

		if got := normal.Mono(); got != 100*time.Millisecond {
			t.Fatalf("normal.Mono=%s, want 100ms", got)
		}
		if got := fast.Mono(); got != 200*time.Millisecond {
			t.Fatalf("fast.Mono=%s, want 200ms", got)
		}
		if got := slow.Mono(); got != 50*time.Millisecond {
			t.Fatalf("slow.Mono=%s, want 50ms", got)
		}
		if got := clk.WallSkew("fast"); got != 300*time.Millisecond {
			t.Fatalf("fast WallSkew=%s, want 300ms", got)
		}
		if got := clk.WallSkew("slow"); got != -350*time.Millisecond {
			t.Fatalf("slow WallSkew=%s, want -350ms", got)
		}

		// Backward NTP JumpWall on "normal" moves Now() backward by 500ms WITHOUT affecting Mono()!
		beforeWall := normal.Now()
		beforeMono := normal.Mono()
		clk.JumpWall("normal", -500*time.Millisecond)
		if got := normal.Now().Sub(beforeWall); got != -500*time.Millisecond {
			t.Fatalf("normal wall jump delta=%s, want -500ms", got)
		}
		if got := normal.Mono(); got != beforeMono {
			t.Fatalf("JumpWall mutated Mono: got %s, want %s", got, beforeMono)
		}

		// ResetAll restores rates to 1.0x and wall skew to 0.
		clk.ResetAll()
		for _, id := range clk.Nodes() {
			if clk.Rate(id) != 1.0 || clk.WallSkew(id) != 0 {
				t.Fatalf("node %s not reset: rate=%.3f skew=%s", id, clk.Rate(id), clk.WallSkew(id))
			}
		}
		if trace := clk.FormatTrace(); !strings.Contains(trace, "JUMP_WALL") || !strings.Contains(trace, "RESET_ALL") {
			t.Fatalf("unexpected clock trace:\n%s", trace)
		}
	})
}

func TestClock_TimersRespectDynamicSetRateJumpMonoStopAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes: []sim.NodeID{"n0", "n1"},
		})
		defer clk.Close()
		n0 := clk.Node("n0")
		n1 := clk.Node("n1")

		// 1. Timer created at 1.0x for 200ms local time; at t=50ms we slow n0 to 0.5x!
		// Remaining local time = 150ms -> requires 300ms of true time -> fires at true t=350ms!
		firedAt := make(chan time.Duration, 1)
		startTrue := time.Now()
		go func() {
			n0.Sleep(200 * time.Millisecond)
			firedAt <- time.Since(startTrue)
		}()
		synctest.Wait()

		time.Sleep(50 * time.Millisecond)
		clk.SetRate("n0", 0.5)

		time.Sleep(299 * time.Millisecond) // true t=349ms (local=199.5ms) -> must NOT fire yet!
		synctest.Wait()
		select {
		case d := <-firedAt:
			t.Fatalf("n0 timer fired early at true %s (want 350ms)", d)
		default:
		}

		time.Sleep(1 * time.Millisecond) // true t=350ms (local=200ms) -> fires now!
		synctest.Wait()
		if got := <-firedAt; got != 350*time.Millisecond {
			t.Fatalf("n0 timer fired at true %s, want 350ms", got)
		}

		// 2. JumpMono fires timers whose local deadline is crossed immediately.
		tm := n1.NewTimer(500 * time.Millisecond)
		clk.JumpMono("n1", 500*time.Millisecond)
		select {
		case <-tm.C():
		default:
			t.Fatalf("expected JumpMono(+500ms) to fire 500ms timer immediately")
		}

		// 3. Stop prevents firing; Reset re-arms cleanly; JumpWall does NOT trigger monotonic timer.
		tm2 := n1.NewTimer(100 * time.Millisecond)
		clk.JumpWall("n1", +10*time.Second)
		synctest.Wait()
		select {
		case <-tm2.C():
			t.Fatalf("JumpWall must NOT trigger monotonic Timer")
		default:
		}
		if !tm2.Stop() {
			t.Fatalf("expected Stop()=true on active timer")
		}
		if tm2.Stop() {
			t.Fatalf("expected second Stop()=false")
		}
		tm2.Reset(30 * time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		synctest.Wait()
		select {
		case <-tm2.C():
		default:
			t.Fatalf("expected Reset(30ms) timer to fire after 30ms")
		}

		// 4. SleepContext honors context cancellation cleanly.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			errCh <- n1.SleepContext(ctx, 5*time.Second)
		}()
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if err := <-errCh; err != context.DeadlineExceeded {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}

		st := clk.Stats()
		if st.RateChanges == 0 || st.WallJumps == 0 || st.MonoJumps == 0 || st.TimersCreated == 0 || st.TimersFired == 0 {
			t.Fatalf("expected populated ClockStats, got %+v", st)
		}
	})
}

func TestClock_PanicsOutsideBubbleAndInvalidInputs(t *testing.T) {
	assertPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}

	assertPanic("outside bubble", func() {
		sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0"}})
	})

	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0"}})
			defer clk.Close()
			assertPanic("rate too low", func() { clk.SetRate("n0", 0.05) })
			assertPanic("rate boundary below 0.1", func() { clk.SetRate("n0", 0.0999999) })
			assertPanic("rate too high", func() { clk.SetRate("n0", 20.0) })
			assertPanic("rate boundary above 10.0", func() { clk.SetRate("n0", 10.0000004) })
			assertPanic("negative JumpMono", func() { clk.JumpMono("n0", -time.Millisecond) })
			assertPanic("unknown node", func() { clk.SetRate("ghost", 1.0) })
		})
	}, homun.WithChecks(1), homun.WithNoCache())
}

func TestClock_ReviewRegressions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes: []sim.NodeID{"n0", "n1"},
			InitialRates: map[sim.NodeID]float64{
				"n0": 0.5,
			},
		})
		n0 := clk.Node("n0")
		n1 := clk.Node("n1")

		// 1. Sub-nanosecond precision: JumpWall & repeated SetRate at odd nanoseconds must not
		//    lose fractional time or delay timers.
		tm := n0.NewTimer(10 * time.Nanosecond) // at 0.5x, true deadline is exactly 20ns
		time.Sleep(1 * time.Nanosecond)
		clk.JumpWall("n0", -100*time.Millisecond) // must not touch Mono or fracPPM
		for range 5 {
			time.Sleep(1 * time.Nanosecond)
			clk.SetRate("n0", 0.5)
			clk.JumpWall("n0", +1*time.Nanosecond)
		}
		// Total elapsed true time = 6ns; sleep remaining 14ns -> true t=20ns -> local Mono=10ns!
		time.Sleep(14 * time.Nanosecond)
		synctest.Wait()
		if got := n0.Mono(); got != 10*time.Nanosecond {
			t.Fatalf("sub-ns truncation drift: n0.Mono=%s, want 10ns", got)
		}
		select {
		case <-tm.C():
		default:
			t.Fatalf("expected 10ns timer to fire at exact 20ns true time after odd-ns JumpWall")
		}

		// 2. Timer.Stop() must drain unread ticks and return true (Go 1.23+/1.27 time.Timer semantics),
		// returning false only after the tick was already received or the timer was already stopped.
		tmUnread := n1.NewTimer(5 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
		synctest.Wait()
		if !tmUnread.Stop() {
			t.Fatalf("expected Stop()=true when draining an unread fired timer (Go 1.27 semantics)")
		}
		if tmUnread.Stop() {
			t.Fatalf("expected second Stop()=false after timer already stopped")
		}
		select {
		case <-tmUnread.C():
			t.Fatalf("Stop() failed to drain stale unread tick from Timer.C()")
		default:
		}
		tmRead := n1.NewTimer(5 * time.Millisecond)
		<-tmRead.C()
		if tmRead.Stop() {
			t.Fatalf("expected Stop()=false after tick was already received from Timer.C()")
		}

		// 3. JumpMono must settle woken goroutines before returning (no race with driver reads).
		var woke atomic.Bool
		go func() {
			n1.Sleep(100 * time.Millisecond)
			woke.Store(true)
		}()
		synctest.Wait()
		clk.JumpMono("n1", 100*time.Millisecond)
		if !woke.Load() {
			t.Fatalf("expected JumpMono to settle woken Sleep goroutine before returning")
		}

		// 4. Overflow saturation: NewTimer(math.MaxInt64) & large JumpMono must never wrap negative.
		tmMax := n1.NewTimer(time.Duration(math.MaxInt64))
		clk.JumpMono("n1", time.Duration(math.MaxInt64))
		if n1.Mono() < 0 {
			t.Fatalf("JumpMono wrapped Mono() negative: %s", n1.Mono())
		}
		select {
		case <-tmMax.C():
			t.Fatalf("MaxInt64 sentinel timer must not fire prematurely")
		default:
		}
		tmMax.Stop()

		// 5. Trace() returns recorded events, and Close() unblocks SleepContext with ErrClockClosed
		//    (and post-close Sleep panics instead of deadlocking synctest).
		if len(clk.Trace()) == 0 {
			t.Fatalf("expected non-empty Clock.Trace()")
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- n0.SleepContext(context.Background(), time.Hour)
		}()
		synctest.Wait()
		clk.Close()
		if err := <-errCh; !errors.Is(err, sim.ErrClockClosed) {
			t.Fatalf("expected ErrClockClosed on Close(), got %v", err)
		}
		if err := n0.SleepContext(context.Background(), time.Second); !errors.Is(err, sim.ErrClockClosed) {
			t.Fatalf("expected ErrClockClosed on post-close SleepContext, got %v", err)
		}
		postClosePanicked := false
		func() {
			defer func() {
				if recover() != nil {
					postClosePanicked = true
				}
			}()
			n0.Sleep(time.Second)
		}()
		if !postClosePanicked {
			t.Fatalf("expected post-close NodeClock.Sleep to panic instead of deadlocking")
		}
	})
}

func TestClock_CurrentFracPPMExactTimerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{
			Nodes: []sim.NodeID{"slow"},
			InitialRates: map[sim.NodeID]float64{
				"slow": 0.1,
			},
		})
		defer clk.Close()
		slow := clk.Node("slow")

		// After 9ns true time at 0.1x, Mono()==0ns and actual curFrac==900_000 (0.9ns).
		// NewTimer(1ns) must fire in exactly 1ns true time (t=10ns), NOT 10ns (t=19ns)!
		time.Sleep(9 * time.Nanosecond)
		tm := slow.NewTimer(1 * time.Nanosecond)
		time.Sleep(1 * time.Nanosecond)
		synctest.Wait()
		if got := slow.Mono(); got != 1*time.Nanosecond {
			t.Fatalf("slow.Mono()=%s, want 1ns", got)
		}
		select {
		case <-tm.C():
		default:
			t.Fatalf("NewTimer(1ns) after 9ns at 0.1x did not fire at exact t=10ns (used stale anchor fracPPM)")
		}
	})
}

func TestClockActions_ZeroTapeNoOpsAndFormatting(t *testing.T) {
	cfg := sim.DefaultClockFaultConfig([]sim.NodeID{"n0", "n1"}, 50*time.Millisecond)
	specs := sim.ClockActions[*sim.Clock, struct{}](func(c *sim.Clock) *sim.Clock { return c }, cfg)
	if len(specs) != 5 {
		t.Fatalf("expected 5 default ClockActions specs, got %d", len(specs))
	}

	// Verify ClockActions executes cleanly inside stateful.Run + UseSyncTest and tracks NoOps.
	var sawNoOps bool
	stateful.Run(t, stateful.Config[*sim.Clock, struct{}]{
		MaxSteps:    25,
		UseSyncTest: true,
		NewSUT:      func() *sim.Clock { return sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0", "n1"}}) },
		CloseSUT:    func(c *sim.Clock) { c.Close() },
		NewModel:    func() struct{} { return struct{}{} },
		Actions:     specs,
		Final: func(_ *homun.T, c *sim.Clock, _ struct{}) {
			if c.Stats().NoOps > 0 {
				sawNoOps = true
			}
		},
	}, homun.WithSeed(42), homun.WithChecks(20), homun.WithWorkers(1), homun.WithNoCache())
	if !sawNoOps {
		t.Fatalf("expected ClockActions to record NoOps on benign/unchanged steps")
	}
}

func TestClock_ConfigValidationAndMaxTraceEventsTruncation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertPanics(t, "empty Nodes", func() {
			sim.NewClock(sim.ClockConfig{})
		})
		assertPanics(t, "negative MaxTraceEvents", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:          []sim.NodeID{"n1"},
				MaxTraceEvents: -1,
			})
		})
		assertPanics(t, "unknown InitialOffsets node", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:          []sim.NodeID{"n1"},
				InitialOffsets: map[sim.NodeID]time.Duration{"ghost": time.Second},
			})
		})
		assertPanics(t, "unknown InitialRates node", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:        []sim.NodeID{"n1"},
				InitialRates: map[sim.NodeID]float64{"ghost": 1.0},
			})
		})
		assertPanics(t, "NaN InitialRates", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:        []sim.NodeID{"n1"},
				InitialRates: map[sim.NodeID]float64{"n1": math.NaN()},
			})
		})
		assertPanics(t, "Inf InitialRates", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:        []sim.NodeID{"n1"},
				InitialRates: map[sim.NodeID]float64{"n1": math.Inf(1)},
			})
		})
		assertPanics(t, "out-of-range InitialRates", func() {
			sim.NewClock(sim.ClockConfig{
				Nodes:        []sim.NodeID{"n1"},
				InitialRates: map[sim.NodeID]float64{"n1": 0.05},
			})
		})

		// MaxTraceEvents cap retains exact latest events and FormatTrace includes truncation header.
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:          []sim.NodeID{"n1"},
			MaxTraceEvents: 3,
		})
		defer clk.Close()

		// Empty trace format.
		if emptyTrace := clk.FormatTrace(); !strings.Contains(emptyTrace, "(no clock fault events)") {
			t.Fatalf("empty FormatTrace = %q", emptyTrace)
		}

		// Record 7 distinct events -> 4 earlier omitted, 3 latest retained.
		for i := 1; i <= 7; i++ {
			clk.JumpWall("n1", time.Duration(i)*time.Millisecond)
		}
		tr := clk.Trace()
		if len(tr) != 3 {
			t.Fatalf("len(Trace) = %d, want 3", len(tr))
		}
		if tr[0].Detail != "+5ms" || tr[1].Detail != "+6ms" || tr[2].Detail != "+7ms" {
			t.Fatalf("retained trace details = [%s, %s, %s], want [+5ms, +6ms, +7ms]",
				tr[0].Detail, tr[1].Detail, tr[2].Detail)
		}
		formatted := clk.FormatTrace()
		if !strings.Contains(formatted, "(4 earlier clock events omitted)") {
			t.Fatalf("expected truncation header in FormatTrace:\n%s", formatted)
		}
		if !strings.Contains(formatted, "+5ms") || !strings.Contains(formatted, "+7ms") {
			t.Fatalf("expected retained events in FormatTrace:\n%s", formatted)
		}
		if strings.Contains(formatted, "+1ms") {
			t.Fatalf("omitted event +1ms unexpectedly present in FormatTrace:\n%s", formatted)
		}
	})
}
