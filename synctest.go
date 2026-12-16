package homun

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
)

func unwrapTestingT(tb testing.TB) *testing.T {
	for tb != nil {
		if tt, ok := tb.(*testing.T); ok {
			return tt
		}
		if ad, ok := tb.(*tbAdapter); ok {
			tb = ad.TB
			continue
		}
		return nil
	}
	return nil
}

func isSyncTestBubbleDeadlock(r any) bool {
	s := fmt.Sprint(r)
	return strings.Contains(s, "deadlock:") && strings.Contains(s, "bubble")
}

// SyncTest runs fn inside a Go 1.27 testing/synctest virtual-time bubble while preserving
// homun shrinking, Assume discards, and panic reporting.
//
// Inside fn:
//   - time.Sleep, timers, and tickers advance on the bubble's virtual clock as soon as all
//     bubble goroutines are durably blocked.
//   - t.Context() and t.Cleanup(...) are scoped to the bubble: the bubble context is canceled
//     and bubble-registered cleanups run in LIFO order before synctest.Test verifies bubble
//     quiescence, allowing background goroutines to stop cleanly.
//   - Bubble deadlocks (blocked goroutines remaining after fn exits) are captured as shrinkable
//     failures with FailureID "homun:synctest:deadlock" instead of aborting shrinking.
//
// SyncTest requires t to be backed by a *testing.T (Check, Fuzz, or Replay); calling it inside
// homun.Run (which has no *testing.T) panics.
func SyncTest(t *T, fn func(t *T)) {
	if t == nil {
		panic("homun.SyncTest: t must not be nil")
	}
	if fn == nil {
		panic("homun.SyncTest: fn must not be nil")
	}
	realT := unwrapTestingT(t.outer)
	if realT == nil {
		panic("homun.SyncTest: requires *homun.T backed by *testing.T (use homun.Check, homun.Fuzz, or homun.Replay)")
	}

	t.mu.Lock()
	prevCtx := t.ctx
	prevCancel := t.cancelCtx
	prevCleanupsStarted := t.cleanupsStarted
	cleanupBase := len(t.cleanups)
	t.ctx = nil
	t.cancelCtx = nil
	t.cleanupsStarted = false
	t.mu.Unlock()

	var (
		hasPanic       bool
		capturedPanic  any
		cleanupOut     cleanupOutcome
		bubbleDeadlock string
		restored       bool
	)

	restoreScope := func() {
		if restored {
			return
		}
		restored = true
		t.mu.Lock()
		t.ctx = prevCtx
		t.cancelCtx = prevCancel
		t.cleanupsStarted = prevCleanupsStarted
		t.mu.Unlock()
	}
	defer restoreScope()

	func() {
		defer func() {
			if r := recover(); r != nil {
				if isSyncTestBubbleDeadlock(r) {
					bubbleDeadlock = fmt.Sprint(r)
					return
				}
				panic(r)
			}
		}()

		synctest.Test(realT, func(_ *testing.T) {
			defer func() {
				// Cancel bubble-scoped context and run bubble-scoped cleanups BEFORE
				// synctest.Test checks bubble quiescence so background goroutines can exit.
				t.mu.Lock()
				t.cleanupsStarted = true
				cancel := t.cancelCtx
				t.mu.Unlock()
				if cancel != nil {
					cancel()
				}
				cleanupOut = t.runCleanupsSince(cleanupBase)
				restoreScope()
			}()

			func() {
				defer func() {
					if r := recover(); r != nil {
						hasPanic = true
						capturedPanic = r
					}
				}()
				fn(t)
			}()
		})
	}()

	if bubbleDeadlock != "" {
		if hasPanic {
			// Preserve an already-captured failure/discard signal while logging the deadlock.
			t.Logf("homun: synctest bubble deadlock during teardown: %s", bubbleDeadlock)
			panic(capturedPanic)
		}
		t.FailureID("homun:synctest:deadlock")
		t.Fatalf("homun: synctest deadlock: %s", bubbleDeadlock)
	}
	if hasPanic {
		panic(capturedPanic)
	}
	if cleanupOut.panicked {
		panic(cleanupOut.panicVal)
	}
}
