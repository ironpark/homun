package homun

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/internal/tape"
)

var syncTestWindowsInitOnce sync.Once

const (
	syncTestDeadlockFailureID  = "homun:synctest:deadlock"
	maxSyncTestDeadlockShrinks = 32
)

// syncTestBubbledPanic preserves the original panic value, logical user location,
// and trimmed stack captured inside a SyncTest bubble before re-panicking outside.
type syncTestBubbledPanic struct {
	val       any
	panicType string
	location  string
	stack     string
}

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

func wrapBubblePanic(t *T, r any) any {
	switch r.(type) {
	case tape.FailNowSignal, tape.SkipNowSignal, tape.DiscardSignal, tape.OverrunSignal, tape.CapturedPanicSignal, syncTestBubbledPanic:
		return r
	default:
		return syncTestBubbledPanic{
			val:       r,
			panicType: fmt.Sprintf("%T", r),
			location:  t.captureUserLocation(),
			stack:     tape.TrimPanicStack(string(debug.Stack())),
		}
	}
}

// SyncTest runs fn inside a Go 1.27 testing/synctest virtual-time bubble while preserving
// homun shrinking, Assume discards, and panic reporting.
//
// Inside fn:
//   - time.Sleep, timers, and tickers advance on the bubble's virtual clock as soon as all
//     bubble goroutines are durably blocked.
//   - t.Context() derives from the bubble's *testing.T.Context() (so its Done channel is
//     associated with the bubble) and t.Cleanup(...) hooks are scoped to the bubble: the
//     bubble context is canceled and bubble-registered cleanups run in LIFO order before
//     synctest.Test verifies bubble quiescence, allowing background goroutines to stop cleanly.
//   - Bubble deadlocks (blocked goroutines remaining after fn exits, or fn itself blocking)
//     are captured with FailureID "homun:synctest:deadlock". Because Go's testing/synctest
//     retains blocked goroutines from deadlocked bubbles for the remainder of the test process,
//     shrinking of deadlock failures is bounded to at most 32 evaluations; if fn itself
//     deadlocks before returning, bubble-registered Cleanup hooks cannot run inside the dead
//     bubble and are skipped safely (logged via t.Logf).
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
	prevBaseCtx := t.baseCtx
	prevCtx := t.ctx
	prevCancel := t.cancelCtx
	prevCleanupsStarted := t.cleanupsStarted
	cleanupBase := len(t.cleanups)
	t.baseCtx = nil
	t.ctx = nil
	t.cancelCtx = nil
	t.cleanupsStarted = false
	t.mu.Unlock()

	var (
		hasPanic                bool
		capturedPanic           any
		bodyFailedBeforeCleanup bool
		cleanupOut              cleanupOutcome
		bubbleDeadlock          string
		bubbleID                uint64
		innerTeardownRan        bool
		restored                bool
	)

	restoreScope := func() {
		if restored {
			return
		}
		restored = true
		if !innerTeardownRan && bubbleID != 0 {
			injectrt.DiscardBubbleTeardowns(bubbleID)
		}
		dropped := 0
		t.mu.Lock()
		// Never run bubble-scoped cleanups outside the bubble (whether because fn deadlocked
		// before inner teardown ran, or because a winding-down bubble goroutine registered a
		// late cleanup after runCleanupsSince finished): touching a bubbled channel outside
		// a bubble triggers an unrecoverable runtime fatal.
		if len(t.cleanups) > cleanupBase {
			dropped = len(t.cleanups) - cleanupBase
			t.cleanups = t.cleanups[:cleanupBase]
		}
		t.baseCtx = prevBaseCtx
		t.ctx = prevCtx
		t.cancelCtx = prevCancel
		t.cleanupsStarted = prevCleanupsStarted
		t.mu.Unlock()
		if dropped > 0 {
			if !innerTeardownRan {
				t.Logf("homun: skipped %d bubble-scoped Cleanup function(s) after synctest bubble deadlock", dropped)
			} else {
				t.Logf("homun: skipped %d late bubble-scoped Cleanup function(s) registered during teardown", dropped)
			}
		}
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

		// Work around an upstream Go 1.27 Windows stdlib race in testing/testing_windows.go
		// where queryPerformanceFrequency is lazily initialized without atomics on the first
		// tRunner exit. Running a single empty synctest.Test inside sync.Once establishes a
		// happens-before edge before concurrent WithWorkers(n > 1) bubbles execute.
		if runtime.GOOS == "windows" {
			syncTestWindowsInitOnce.Do(func() {
				synctest.Test(realT, func(*testing.T) {})
			})
		}

		synctest.Test(realT, func(st *testing.T) {
			bubbleID = injectrt.CurrentBubbleID()
			injectrt.BeginSyncTestBubble(bubbleID)
			t.mu.Lock()
			t.baseCtx = st.Context()
			t.mu.Unlock()

			defer func() {
				// Cancel bubble-scoped context and run bubble-scoped cleanups BEFORE
				// synctest.Test checks bubble quiescence so background goroutines can exit.
				// Keep t.cleanupsStarted=true and the canceled bubble context in place until
				// synctest.Test returns so winding-down goroutines never observe the outer
				// non-bubble context or leak cleanups into the outer scope.
				t.mu.Lock()
				bodyFailedBeforeCleanup = t.failed
				t.cleanupsStarted = true
				cancel := t.cancelCtx
				t.mu.Unlock()
				if cancel != nil {
					cancel()
				}
				cleanupOut = t.runCleanupsSince(cleanupBase)
				// Deterministically run bubble-scoped resource teardowns (e.g., closing
				// sim.Clock instances whose unread Tickers would otherwise remain parked)
				// after user cleanups and before synctest.Test verifies quiescence.
				func() {
					defer func() {
						innerTeardownRan = true
						if r := recover(); r != nil {
							cleanupOut.errors = append(cleanupOut.errors, r)
							if !cleanupOut.panicked {
								cleanupOut.panicked = true
								cleanupOut.panicVal = r
								cleanupOut.panicType = fmt.Sprintf("%T", r)
								cleanupOut.panicLoc = t.captureUserLocation()
								cleanupOut.panicStack = tape.TrimPanicStack(string(debug.Stack()))
							}
						}
					}()
					injectrt.RunBubbleTeardowns(bubbleID)
				}()
			}()

			func() {
				defer func() {
					if r := recover(); r != nil {
						hasPanic = true
						capturedPanic = wrapBubblePanic(t, r)
					}
				}()
				fn(t)
			}()
		})
	}()

	restoreScope()
	t.appendBubbleCleanupErrs(cleanupOut.errors)

	isNonFailSignal := false
	if hasPanic {
		switch capturedPanic.(type) {
		case tape.DiscardSignal, tape.SkipNowSignal, tape.OverrunSignal:
			isNonFailSignal = true
		}
	}
	if isNonFailSignal && !bodyFailedBeforeCleanup && !cleanupOut.panicked {
		// Match runSingle's contract: non-panic cleanup assertions (e.g. t.Error) must not
		// promote a Discard/Skip/Overrun iteration to OutcomeFail.
		t.mu.Lock()
		t.failed = false
		t.failLoc = ""
		t.mu.Unlock()
	}

	if bubbleDeadlock != "" {
		t.mu.Lock()
		t.synctestDeadlocked = true
		t.mu.Unlock()
		if hasPanic {
			// Preserve an already-captured failure/discard signal while logging the deadlock.
			t.Logf("homun: synctest bubble deadlock during teardown: %s", bubbleDeadlock)
			panic(capturedPanic)
		}
		t.FailureID(syncTestDeadlockFailureID)
		t.Fatalf("homun: synctest deadlock: %s", bubbleDeadlock)
	}
	if isNonFailSignal && !bodyFailedBeforeCleanup && cleanupOut.panicked {
		// Match runSingle's contract: cleanup panics ALWAYS promote Discard/Overrun to OutcomeFail.
		panic(syncTestBubbledPanic{
			val:       cleanupOut.panicVal,
			panicType: cleanupOut.panicType,
			location:  cleanupOut.panicLoc,
			stack:     cleanupOut.panicStack,
		})
	}
	if hasPanic {
		panic(capturedPanic)
	}
	if cleanupOut.panicked && !bodyFailedBeforeCleanup {
		panic(syncTestBubbledPanic{
			val:       cleanupOut.panicVal,
			panicType: cleanupOut.panicType,
			location:  cleanupOut.panicLoc,
			stack:     cleanupOut.panicStack,
		})
	}
}

// Advance advances the current testing/synctest bubble's virtual clock by d and waits
// until all other goroutines in the bubble are durably blocked (wrapping Go 1.27's
// synctest.Sleep). Passing d == 0 settles the bubble without advancing virtual time.
//
// Using Advance inside homun.SyncTest makes virtual-time advancement explicit and avoids
// real-time time.Sleep lint false positives. Advance panics immediately if d < 0 or if
// called outside a homun.SyncTest / testing/synctest.Test bubble.
//
// Concurrency contract: because Go's synctest.Wait forbids concurrent calls inside the same
// bubble ("wait already in progress"), do not invoke Advance concurrently from multiple
// goroutines in the same bubble. In concurrent RunParallel workers with UseSyncTest: true,
// use time.Sleep(d) directly or serialize Advance calls with a 1-buffered channel semaphore.
func Advance(d time.Duration) {
	if d < 0 {
		panic(fmt.Sprintf("homun.Advance: duration (%v) must be >= 0", d))
	}
	defer func() {
		if r := recover(); r != nil {
			if strings.Contains(fmt.Sprint(r), "not in a bubble") {
				panic("homun.Advance: must be called inside homun.SyncTest or testing/synctest.Test")
			}
			panic(r)
		}
	}()
	// Always verify bubble membership immediately via Wait before sleeping so calling Advance
	// outside a bubble panics in O(1) without ever sleeping in real time.
	synctest.Wait()
	if d > 0 {
		synctest.Sleep(d)
	}
}

// Settle waits until all other goroutines in the current testing/synctest bubble are durably
// blocked without advancing virtual time (self-documenting alias for Advance(0)).
// Panics if called outside a homun.SyncTest or testing/synctest.Test bubble.
// See Advance for the single-caller concurrency contract inside a bubble.
func Settle() {
	defer func() {
		if r := recover(); r != nil {
			if strings.Contains(fmt.Sprint(r), "not in a bubble") {
				panic("homun.Settle: must be called inside homun.SyncTest or testing/synctest.Test")
			}
			panic(r)
		}
	}()
	synctest.Wait()
}

// AdvanceUntil advances the current testing/synctest bubble's virtual clock until target
// (sleeping target.Sub(time.Now()) if target is in the future, otherwise settling without
// advancing time). Panics if called outside a homun.SyncTest or testing/synctest.Test bubble.
// See Advance for the single-caller concurrency contract inside a bubble.
func AdvanceUntil(target time.Time) {
	defer func() {
		if r := recover(); r != nil {
			if strings.Contains(fmt.Sprint(r), "not in a bubble") {
				panic("homun.AdvanceUntil: must be called inside homun.SyncTest or testing/synctest.Test")
			}
			panic(r)
		}
	}()
	synctest.Wait()
	if d := target.Sub(time.Now()); d > 0 {
		synctest.Sleep(d)
	}
}
