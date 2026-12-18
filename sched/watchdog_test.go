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
