package sched

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
)

func TestSendClosedChannelPanicKeepsSingleToken(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		Run(ht, Config{PCTDepth: 1}, func(ctx context.Context) {
			ch := make(chan int)
			var concurrent atomic.Int32
			var maxConc atomic.Int32
			enter := func() {
				cur := concurrent.Add(1)
				for {
					prev := maxConc.Load()
					if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
						break
					}
				}
			}
			leave := func() { concurrent.Add(-1) }

			Go(func() {
				defer func() {
					if recover() != nil {
						enter()
						Point()
						leave()
					}
				}()
				Send(ch, 1)
			})
			close(ch)
			Point()
			if maxConc.Load() > 1 {
				ht.Fatalf("single-token invariant violated during closed-channel send panic recovery: maxConc=%d", maxConc.Load())
			}
		})
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithNoCache())
}

func TestTimeAfterFuncAndTrackedSkipsAfterAbort(t *testing.T) {
	var fired atomic.Int32
	homun.Check(t, func(ht *homun.T) {
		Run(ht, Config{PCTDepth: 1}, func(ctx context.Context) {
			done := make(chan struct{})
			tm := TimeAfterFunc(time.Millisecond, func() {
				fired.Add(1)
				close(done)
			})
			defer tm.Stop()
			Recv(done)
		})
	}, homun.WithChecks(3), homun.WithSeed(1), homun.WithNoCache())
	if fired.Load() == 0 {
		t.Fatal("expected sched.TimeAfterFunc callback to run")
	}

	var wrapped func()
	var invoked atomic.Bool
	res := testhook.EvalShrinkTapeWithT(t, func(ht *homun.T) {
		Run(ht, Config{PCTDepth: 0}, func(ctx context.Context) {
			wrapped = Tracked(func() {
				invoked.Store(true)
			})
			panic("force-abort")
		})
	}, make([]uint64, 64))
	if res.Outcome != tape.OutcomeFail {
		t.Fatalf("expected failure outcome to trigger abort, got %v", res.Outcome)
	}
	if wrapped == nil {
		t.Fatal("expected Tracked wrapper to be captured")
	}
	wrapped()
	if invoked.Load() {
		t.Fatal("expected Tracked wrapper from aborted Run not to execute callback")
	}
}

func TestWatchdogJoinsCleanlyOnReturn(t *testing.T) {
	var watchdogFired atomic.Bool
	homun.Check(t, func(ht *homun.T) {
		Run(ht, Config{
			WatchdogTimeout: 100 * time.Millisecond,
			onWatchdog: func(string) {
				watchdogFired.Store(true)
			},
		}, func(ctx context.Context) {
			Point()
		})
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	time.Sleep(150 * time.Millisecond)
	if watchdogFired.Load() {
		t.Fatal("watchdog fired after sched.Run returned")
	}
}

func TestLockDepDepthAndEdgeCaps(t *testing.T) {
	s := &Scheduler{
		cfg: Config{DetectLockOrder: true},
	}
	w := &worker{pathStr: "0"}
	for i := range maxLockDepHeldDepth + 20 {
		w.addHeldLock(i, "M"+string(rune('A'+i%26))+"_"+string(rune('0'+i/26)), true, uintptr(i+1))
	}
	for target := range maxLockDepEdges + 50 {
		s.recordLockOrderAttemptLocked(w, 10000+target, "T"+string(rune('A'+target%26))+string(rune('0'+(target/26)%10))+string(rune('0'+target/260)), true, uintptr(target+100))
	}
	if len(s.lockEdges) > maxLockDepEdges {
		t.Fatalf("lockEdges = %d exceeds cap %d", len(s.lockEdges), maxLockDepEdges)
	}
}

func TestOutsideCondDiagnosticDoesNotClaimInsideBubble(t *testing.T) {
	s := &Scheduler{}
	s.recordOutsideUntracked(0, "Cond.Signal")
	if strings.Contains(s.untrackedMsg, "inside controlled bubble") {
		t.Fatalf("unexpected diagnostic claiming inside controlled bubble: %q", s.untrackedMsg)
	}
	if !strings.Contains(s.untrackedMsg, "outside controlled bubble") {
		t.Fatalf("expected outside controlled bubble diagnostic, got %q", s.untrackedMsg)
	}
}

func TestMapCrossBubbleSharedLockDetection(t *testing.T) {
	var shared Map
	s1 := &Scheduler{
		bubbleID:  101,
		mapModels: make(map[*Map]struct{}),
	}
	s2 := &Scheduler{
		bubbleID:  102,
		mapModels: make(map[*Map]struct{}),
	}
	// Claim ownership in bubble 101 directly under the lock protocol.
	s1.mu.Lock()
	globalLockMu.Lock()
	trackGlobalLockAcquireLocked(&shared, s1.bubbleID)
	globalLockMu.Unlock()
	s1.mapModels[&shared] = struct{}{}
	s1.mu.Unlock()

	defer func() {
		s1.mu.Lock()
		s1.sweepResidualLocksLocked()
		s1.mu.Unlock()
	}()

	// Attempt claim from bubble 102 and confirm ownedByOtherBubbleLocked flags conflict.
	s2.mu.Lock()
	globalLockMu.Lock()
	conflict := ownedByOtherBubbleLocked(&shared, s2.bubbleID)
	globalLockMu.Unlock()
	s2.mu.Unlock()
	if !conflict {
		t.Fatal("expected cross-bubble shared sched.Map conflict detection")
	}
}
