package sched

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
)

func TestHashSpawnPathMixesZeroChildren(t *testing.T) {
	s0 := hashSpawnPath([]int{0})
	s00 := hashSpawnPath([]int{0, 0})
	s000 := hashSpawnPath([]int{0, 0, 0})
	if s0 == s00 && s00 == s000 {
		t.Fatalf("hashSpawnPath failed to mix zero children: [0]=%d [0,0]=%d [0,0,0]=%d", s0, s00, s000)
	}
}

func TestWatchdogHookFiresOnStalledBubble(t *testing.T) {
	var fired atomic.Bool
	var capturedMsg atomic.Value
	unblock := make(chan struct{})
	var rawMu sync.Mutex

	// Hold a real non-durable sync.Mutex outside the bubble so synctest.Wait() stalls,
	// verify the progress-based watchdog fires and invokes onWatchdog, then release rawMu
	// so the test exits cleanly.
	rawMu.Lock()
	homun.Check(t, func(ht *homun.T) {
		Run(ht, Config{
			PCTDepth:        -1,
			WatchdogTimeout: 40 * time.Millisecond,
			onWatchdog: func(msg string) {
				if fired.CompareAndSwap(false, true) {
					capturedMsg.Store(msg)
					rawMu.Unlock()
					close(unblock)
				}
			},
		}, func(ctx context.Context) {
			rawMu.Lock()
			rawMu.Unlock()
			<-unblock
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	if !fired.Load() {
		t.Fatalf("expected watchdog hook to fire on stalled bubble")
	}
	msg, _ := capturedMsg.Load().(string)
	if !strings.Contains(msg, FailureStuck) {
		t.Fatalf("watchdog message missing %q:\n%s", FailureStuck, msg)
	}
}

// TestWatchdogDoesNotFireOnHealthyProgressingRun verifies that a healthy run whose total
// real wall time exceeds WatchdogTimeout does NOT trip the watchdog as long as coordinator
// steps keep advancing (regression for mixing synctest virtual time with real wall time).
func TestWatchdogDoesNotFireOnHealthyProgressingRun(t *testing.T) {
	var fired atomic.Bool
	realStart := time.Now()
	const wdTimeout = 200 * time.Millisecond
	var stopBurn atomic.Bool
	stopTimer := time.AfterFunc(wdTimeout+150*time.Millisecond, func() {
		stopBurn.Store(true)
	})
	defer stopTimer.Stop()

	homun.Check(t, func(ht *homun.T) {
		Run(ht, Config{
			PCTDepth:        -1,
			MaxSteps:        500_000,
			WatchdogTimeout: wdTimeout,
			onWatchdog: func(msg string) {
				fired.Store(true)
			},
		}, func(ctx context.Context) {
			// Spin in small (<1ms) CPU chunks until real wall-clock exceeds wdTimeout while
			// yielding after every chunk so progressSeq advances continuously even on loaded CI VMs.
			for step := 0; step < 250_000 && !stopBurn.Load(); step++ {
				x := uint64(1)
				for i := range uint64(100_000) {
					x = x*6364136223846793005 + i
				}
				if x == 0 {
					t.Log("unreachable")
				}
				Point()
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	if elapsed := time.Since(realStart); elapsed < wdTimeout {
		t.Fatalf("expected progressing run to exceed WatchdogTimeout (%v), finished in %v", wdTimeout, elapsed)
	}
	if fired.Load() {
		t.Fatalf("watchdog falsely fired on a healthy progressing run!")
	}
}
