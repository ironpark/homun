package sched_test

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

var replayTokenRe = regexp.MustCompile(`v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*`)

// runExpectFail executes prop inside a real `homun.Check` in a fast self-re-exec subprocess
// (using the already-compiled test binary os.Args[0]) so real *testing.T / synctest.Test
// semantics and strict homun.Replay are tested end-to-end.
func runExpectFail(t *testing.T, prop func(t *homun.T), opts ...homun.Option) (report, token string) {
	t.Helper()
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		if tok := os.Getenv("HOMUN_SCHED_REPLAY"); tok != "" {
			homun.Replay(t, tok, prop, homun.WithPropID(t.Name()))
			return "", ""
		}
		allOpts := append([]homun.Option{homun.WithPropID(t.Name()), homun.WithNoCache()}, opts...)
		homun.Check(t, prop, allOpts...)
		return "", ""
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = append(os.Environ(), "HOMUN_SCHED_SUBPROC=1")
	out, err := cmd.CombinedOutput()
	report = string(out)
	if err == nil {
		t.Fatalf("expected property to fail, but it passed:\n%s", report)
	}
	token = replayTokenRe.FindString(report)
	if token == "" {
		t.Fatalf("expected v1: replay token in failure report:\n%s", report)
	}
	return report, token
}

func assertReplayFailsWith(t *testing.T, token string, wantSub string, times int) {
	t.Helper()
	for i := range times {
		cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMUN_SCHED_SUBPROC=1", "HOMUN_SCHED_REPLAY="+token)
		out, err := cmd.CombinedOutput()
		rep := string(out)
		if err == nil {
			t.Fatalf("replay #%d unexpectedly passed:\n%s", i+1, rep)
		}
		if !strings.Contains(rep, wantSub) {
			t.Fatalf("replay #%d missing %q:\n%s", i+1, wantSub, rep)
		}
	}
}

// TestSchedFindsShrinksAndReplaysTOCTOURace verifies that sched.Run deterministically
// discovers a tight check-then-act TOCTOU race, shrinks the Choice-Tape PCT schedule,
// and reproduces the exact failure 3x strictly via homun.Replay.
func TestSchedFindsShrinksAndReplaysTOCTOURace(t *testing.T) {
	prop := func(t *homun.T) {
		var (
			mu      sched.Mutex
			balance = 100
			paid    atomic.Int32
		)

		withdraw := func(amount int) {
			mu.Lock()
			cur := balance
			mu.Unlock() // Bug: releases lock between check and act (TOCTOU)!

			sched.Point()

			if cur >= amount {
				mu.Lock()
				balance -= amount
				mu.Unlock()
				paid.Add(1)
			}
		}

		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Go(func() { withdraw(80) })
			wg.Go(func() { withdraw(80) })
			wg.Wait()
		})

		if balance < 0 || paid.Load() > 1 {
			t.FailureID("app:double_spend")
			t.Fatalf("TOCTOU double-spend: balance=%d paid=%d", balance, paid.Load())
		}
	}

	report, token := runExpectFail(t, prop, homun.WithSeed(42), homun.WithChecks(64))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "TOCTOU double-spend") {
		t.Fatalf("expected TOCTOU double-spend in report:\n%s", report)
	}
	assertReplayFailsWith(t, token, "TOCTOU double-spend", 3)
}

// TestSchedDetectsABBADeadlockImmediately verifies instant wait-for-graph deadlock
// detection on classic AB-BA mutex lock-order inversion with clean abortable teardown.
func TestSchedDetectsABBADeadlockImmediately(t *testing.T) {
	prop := func(t *homun.T) {
		var muA, muB sched.Mutex
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Go(func() {
				muA.Lock()
				defer muA.Unlock()
				muB.Lock()
				defer muB.Unlock()
			})
			wg.Go(func() {
				muB.Lock()
				defer muB.Unlock()
				muA.Lock()
				defer muA.Unlock()
			})
			wg.Wait()
		})
	}

	report, token := runExpectFail(t, prop, homun.WithSeed(7), homun.WithChecks(64))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "lock wait-for cycle") {
		t.Fatalf("expected wait-for cycle in report:\n%s", report)
	}
	if !strings.Contains(report, "sched_test.go:") {
		t.Fatalf("expected user callsite sched_test.go in deadlock dump:\n%s", report)
	}
	assertReplayFailsWith(t, token, "lock wait-for cycle", 2)
}

// TestSchedDetectsRecursiveRLockWriterPendingDeadlock verifies that RWMutex models Go's
// writer-pending fairness and catches recursive RLock deadlock across a pending writer.
func TestSchedDetectsRecursiveRLockWriterPendingDeadlock(t *testing.T) {
	prop := func(t *homun.T) {
		var rw sched.RWMutex
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Go(func() {
				rw.RLock()
				defer rw.RUnlock()
				sched.Point()
				rw.RLock() // Deadlocks when writer is pending!
				defer rw.RUnlock()
			})
			wg.Go(func() {
				rw.Lock()
				defer rw.Unlock()
			})
			wg.Wait()
		})
	}

	report, token := runExpectFail(t, prop, homun.WithSeed(11), homun.WithChecks(64))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "lock wait-for cycle") {
		t.Fatalf("expected wait-for cycle in report:\n%s", report)
	}
	if !strings.Contains(report, "sched_test.go:") {
		t.Fatalf("expected user callsite sched_test.go in deadlock dump:\n%s", report)
	}
	assertReplayFailsWith(t, token, "lock wait-for cycle", 2)
}

// TestSchedDetectsOnceSelfDeadlock verifies recursive Once.Do deadlock detection.
func TestSchedDetectsOnceSelfDeadlock(t *testing.T) {
	prop := func(t *homun.T) {
		var once sched.Once
		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			once.Do(func() {
				once.Do(func() {})
			})
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "lock wait-for cycle") {
		t.Fatalf("expected wait-for cycle on recursive Once.Do:\n%s", report)
	}
}

// TestSchedDetectsGoroutineLeak verifies leaked background goroutines fail with sched:leak.
func TestSchedDetectsGoroutineLeak(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Add(1) // Never Done -> background worker stays blocked after root returns!
			sched.Go(func() {
				wg.Wait()
			})
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "leaked goroutine(s)") {
		t.Fatalf("expected leaked goroutine diagnostic:\n%s", report)
	}
}

// TestSchedDetectsUntrackedGoroutineInBubble verifies raw `go` inside controlled bubble fails loudly
// EVEN when contending on a sched.Mutex already held by a tracked worker (must not hang synctest.Wait).
func TestSchedDetectsUntrackedGoroutineInBubble(t *testing.T) {
	prop := func(t *homun.T) {
		var mu sched.Mutex
		sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			mu.Lock()
			defer mu.Unlock()
			done := make(chan struct{})
			go func() { // Raw untracked goroutine contending on HELD mu!
				defer close(done)
				mu.Lock()
				mu.Unlock()
			}()
			sched.Point()
			sched.Recv(done)
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "untracked goroutine inside controlled bubble") {
		t.Fatalf("expected untracked goroutine diagnostic:\n%s", report)
	}
	if !strings.Contains(report, "sched_test.go:") {
		t.Fatalf("expected user callsite sched_test.go in untracked report:\n%s", report)
	}
}

// TestSchedVirtualSleepAndCooperativeChannelsPass verifies virtual timer sleeps advance in
// zero real time without false deadlock, and cooperative Recv/Send/Yield/OnceFunc pass cleanly.
func TestSchedVirtualSleepAndCooperativeChannelsPass(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		getVal := sched.OnceValue(func() int { return 42 })
		var got int

		rep := sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			ch := make(chan int)
			var wg sched.WaitGroup
			wg.Go(func() {
				sched.Sleep(5 * time.Minute)
				sched.Send(ch, getVal())
			})
			wg.Go(func() {
				sched.Yield()
				got = sched.Recv(ch)
			})
			wg.Wait()
		})
		if got != 42 {
			t.Fatalf("got = %d, want 42", got)
		}
		if rep.Steps == 0 || rep.Goroutines < 3 {
			t.Fatalf("unexpected report: %+v", rep)
		}
	}, homun.WithChecks(16), homun.WithSeed(99), homun.WithNoCache())
}

// TestSchedMaxStepsDetectsLivelock verifies spin loops hit FailureMaxSteps (never silently discarded).
func TestSchedMaxStepsDetectsLivelock(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1, MaxSteps: 20}, func(ctx context.Context) {
			for {
				sched.Yield()
			}
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "exceeded MaxSteps") {
		t.Fatalf("expected MaxSteps diagnostic:\n%s", report)
	}
}

// TestSchedUnboundFallbackAndParallelWorkers verifies primitives work cleanly outside sched.Run
// and multiple independent sched.Run bubbles isolate safely under homun.WithWorkers(2).
func TestSchedUnboundFallbackAndParallelWorkers(t *testing.T) {
	// Unbound fallback outside any sched.Run.
	var mu sched.Mutex
	mu.Lock()
	if mu.TryLock() {
		t.Fatalf("expected TryLock == false while held")
	}
	mu.Unlock()

	var rw sched.RWMutex
	rw.RLock()
	rw.RUnlock()

	var wg sched.WaitGroup
	var ran atomic.Bool
	wg.Go(func() {
		sched.Point()
		sched.Yield()
		ran.Store(true)
	})
	wg.Wait()
	if !ran.Load() {
		t.Fatalf("unbound wg.Go did not run")
	}

	// Multiple concurrent bubbles via homun.WithWorkers(2) must not collide.
	homun.Check(t, func(t *homun.T) {
		var m sched.Mutex
		n := 0
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var wg2 sched.WaitGroup
			for range 2 {
				wg2.Go(func() {
					m.Lock()
					n++
					m.Unlock()
				})
			}
			wg2.Wait()
		})
		if n != 2 {
			t.Fatalf("n = %d, want 2", n)
		}
	}, homun.WithChecks(16), homun.WithWorkers(2), homun.WithSeed(123), homun.WithNoCache())
}

// TestSchedGracefulCtxCancelDrainAndTracked verifies background workers observing ctx.Done()
// drain cleanly when root returns, and sched.Tracked tracks closures invoked via external spawners.
func TestSchedGracefulCtxCancelDrainAndTracked(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var exited atomic.Bool
		var trackedRan atomic.Bool
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			// Background worker exits when root returns and runCtx is canceled.
			sched.Go(func() {
				sched.Recv(ctx.Done())
				exited.Store(true)
			})
			// External spawner wrapped via sched.Tracked.
			var wg sched.WaitGroup
			wg.Add(1)
			fn := sched.Tracked(func() {
				defer wg.Done()
				sched.Point()
				trackedRan.Store(true)
			})
			go fn()
			wg.Wait()
		})
		if !exited.Load() {
			t.Fatalf("expected background worker to drain cleanly on ctx.Done()")
		}
		if !trackedRan.Load() {
			t.Fatalf("expected sched.Tracked closure to run")
		}
	}, homun.WithChecks(8), homun.WithSeed(55), homun.WithNoCache())
}

// TestSchedMaxVirtualTimeDetectsInfiniteSleepLoop verifies periodic sleepers exceed MaxVirtualTime.
func TestSchedMaxVirtualTimeDetectsInfiniteSleepLoop(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1, MaxVirtualTime: 5 * time.Second}, func(ctx context.Context) {
			for {
				sched.Sleep(2 * time.Second)
			}
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "exceeded MaxVirtualTime") {
		t.Fatalf("expected MaxVirtualTime diagnostic:\n%s", report)
	}
}

// TestSchedOnceFuncAndOnceValuesPanicPropagation verifies OnceFunc/OnceValues mirror stdlib semantics.
func TestSchedOnceFuncAndOnceValuesPanicPropagation(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			var calls int
			getPair := sched.OnceValues(func() (int, string) {
				calls++
				return 7, "ok"
			})
			var wg sched.WaitGroup
			for range 2 {
				wg.Go(func() {
					a, b := getPair()
					if a != 7 || b != "ok" {
						t.Errorf("OnceValues = (%d, %q), want (7, ok)", a, b)
					}
				})
			}
			wg.Wait()
			if calls != 1 {
				t.Fatalf("OnceValues ran %d times, want 1", calls)
			}

			boom := sched.OnceFunc(func() { panic("once-boom") })
			for range 2 {
				var got any
				func() {
					defer func() { got = recover() }()
					boom()
				}()
				if got != "once-boom" {
					t.Fatalf("OnceFunc panic = %v, want once-boom", got)
				}
			}
		})
	}, homun.WithChecks(8), homun.WithSeed(77), homun.WithNoCache())
}

// TestSchedCrossGoroutineLockHandoffAndDelayedUnlock verifies:
// 1. Legal handoff: child locks mu, signals parent, exits; parent unlocks mu cleanly.
// 2. Delayed cross-goroutine unlock via sched.Sleep does not trigger a false self-cycle deadlock.
func TestSchedCrossGoroutineLockHandoffAndDelayedUnlock(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			// 1. Child acquires mu, signals, and exits normally; parent unlocks.
			var mu1 sched.Mutex
			ready := make(chan struct{})
			sched.Go(func() {
				mu1.Lock()
				close(ready)
			})
			sched.Recv(ready)
			mu1.Unlock()

			// 2. Parent locks mu2, spawns sleeping unlocker, re-locks mu2 -> must NOT false-deadlock.
			var mu2 sched.Mutex
			mu2.Lock()
			sched.Go(func() {
				sched.Sleep(time.Second)
				mu2.Unlock()
			})
			mu2.Lock()
			mu2.Unlock()
		})
	}, homun.WithChecks(8), homun.WithSeed(21), homun.WithNoCache())
}

// TestSchedForgottenUnlockAndChannelAndWGDeadlocks verifies that forgotten mutex unlock,
// WaitGroup deadlock, and channel deadlock all report FailureDeadlock (never MaxVirtualTime).
func TestSchedChannelAndWGDeadlocksReportDeadlock(t *testing.T) {
	t.Run("channel_deadlock", func(t *testing.T) {
		prop := func(t *homun.T) {
			sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				ch := make(chan int)
				_ = sched.Recv(ch)
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "sched: deadlock detected") {
			t.Fatalf("expected sched:deadlock for channel deadlock, got:\n%s", report)
		}
		if strings.Contains(report, "MaxVirtualTime") {
			t.Fatalf("channel deadlock misclassified as MaxVirtualTime:\n%s", report)
		}
	})

	t.Run("waitgroup_deadlock", func(t *testing.T) {
		prop := func(t *homun.T) {
			sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				var wg sched.WaitGroup
				wg.Add(2)
				wg.Done()
				wg.Wait()
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "sched: deadlock detected") {
			t.Fatalf("expected sched:deadlock for WaitGroup deadlock, got:\n%s", report)
		}
	})

	t.Run("forgotten_unlock_deadlock", func(t *testing.T) {
		prop := func(t *homun.T) {
			sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				var mu sched.Mutex
				done := make(chan struct{})
				sched.Go(func() {
					mu.Lock() // Forgotten unlock before exiting!
					close(done)
				})
				sched.Recv(done)
				mu.Lock() // Must deadlock!
				mu.Unlock()
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "sched: deadlock detected") {
			t.Fatalf("expected sched:deadlock for forgotten unlock, got:\n%s", report)
		}
	})
}

// TestSchedWorkerPanicPreservesUserLocation verifies panics in non-root workers preserve
// their true user source location in FailureSig rather than pointing at sched/sched.go.
func TestSchedWorkerPanicPreservesUserLocation(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Go(func() {
				panic("worker-specific-boom")
			})
			wg.Wait()
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "worker-specific-boom") {
		t.Fatalf("expected worker panic message in report:\n%s", report)
	}
	if !strings.Contains(report, "sched_test.go:") {
		t.Fatalf("expected user file sched_test.go in worker panic report:\n%s", report)
	}
	if strings.Contains(report, "@sched.go:") {
		t.Fatalf("worker panic location collapsed onto sched.go:\n%s", report)
	}
}

// TestSchedOnceValueReuseAcrossRuns verifies OnceValue completion persists across multiple
// sched.Run calls and unbound calls without re-invoking nil f.
func TestSchedOnceValueReuseAcrossRuns(t *testing.T) {
	var calls atomic.Int32
	getVal := sched.OnceValue(func() int {
		calls.Add(1)
		return 99
	})

	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			if got := getVal(); got != 99 {
				t.Fatalf("controlled getVal() = %d, want 99", got)
			}
		})
	}, homun.WithChecks(4), homun.WithSeed(3), homun.WithNoCache())

	if got := getVal(); got != 99 {
		t.Fatalf("unbound getVal() = %d, want 99", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("OnceValue initializer ran %d times across runs, want 1", calls.Load())
	}
}

// TestSchedRWMutexReaderAndWriterQueuedBehindWriter verifies no false deadlock occurs when
// both a reader and a second writer queue behind a held write lock and the writer unlocks.
func TestSchedRWMutexReaderAndWriterQueuedBehindWriter(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var rw sched.RWMutex
			var wg sched.WaitGroup
			var rDone, wDone atomic.Bool

			rw.Lock()
			wg.Go(func() {
				rw.RLock()
				rDone.Store(true)
				rw.RUnlock()
			})
			wg.Go(func() {
				rw.Lock()
				wDone.Store(true)
				rw.Unlock()
			})
			// Let both child goroutines queue behind rw.Lock().
			sched.Sleep(time.Millisecond)
			sched.Sleep(time.Millisecond)
			rw.Unlock()
			wg.Wait()

			if !rDone.Load() || !wDone.Load() {
				t.Fatalf("expected both queued reader and writer to complete: r=%v w=%v", rDone.Load(), wDone.Load())
			}
		})
	}, homun.WithChecks(16), homun.WithSeed(31), homun.WithNoCache())
}

// TestSchedAfterFuncAndContextAfterFuncTracked verifies that:
// 1. time.AfterFunc(d, sched.Tracked(wg.Done)) + wg.Wait() does not falsely deadlock at t=0.
// 2. context.AfterFunc(ctx, sched.Tracked(fn)) runs and drains cleanly when root exits.
func TestSchedAfterFuncAndContextAfterFuncTracked(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var afterRan, ctxAfterRan atomic.Bool
		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Add(1)
			time.AfterFunc(2*time.Second, sched.Tracked(func() {
				afterRan.Store(true)
				wg.Done()
			}))
			wg.Wait()

			context.AfterFunc(ctx, sched.Tracked(func() {
				ctxAfterRan.Store(true)
			}))
		})
		if !afterRan.Load() {
			t.Fatalf("expected time.AfterFunc Tracked callback to run")
		}
		if !ctxAfterRan.Load() {
			t.Fatalf("expected context.AfterFunc Tracked callback to run on root exit")
		}
	}, homun.WithChecks(8), homun.WithSeed(41), homun.WithNoCache())
}

// TestSchedRawSleepExceedingMaxVirtualTimeBeforeExit verifies MaxVirtualTime is enforced
// even when the root worker calls raw time.Sleep(>MaxVirtualTime) and returns immediately.
func TestSchedRawSleepExceedingMaxVirtualTimeBeforeExit(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1, MaxVirtualTime: 5 * time.Second}, func(ctx context.Context) {
			time.Sleep(10 * time.Second)
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "exceeded MaxVirtualTime") {
		t.Fatalf("expected MaxVirtualTime failure for raw sleep before exit:\n%s", report)
	}
}

// TestSchedUnlockOfUnlockedMutexFailsCleanly verifies unlocking an unlocked sched.Mutex
// produces a shrinkable FailureUnlockUnlocked report instead of a fatal runtime crash.
func TestSchedUnlockOfUnlockedMutexFailsCleanly(t *testing.T) {
	prop := func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			var mu sched.Mutex
			mu.Unlock()
		})
	}
	report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	if !strings.Contains(report, "Mutex.Unlock of unlocked lock") {
		t.Fatalf("expected clean unlock_of_unlocked failure:\n%s", report)
	}
}

// TestSchedPhysicalLockContentionReportsWithoutDeadlocking verifies that contending on a
// sched.Mutex or sched.RWMutex already physically held outside the bubble immediately
// reports FailureUntracked (without self-deadlocking on s.mu).
func TestSchedPhysicalLockContentionReportsWithoutDeadlocking(t *testing.T) {
	t.Run("mutex", func(t *testing.T) {
		prop := func(t *homun.T) {
			var mu sched.Mutex
			mu.Lock()
			defer mu.Unlock()
			sched.Run(t, sched.Config{PCTDepth: -1, WatchdogTimeout: 2 * time.Second}, func(ctx context.Context) {
				mu.Lock()
				mu.Unlock()
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "held by untracked goroutine") {
			t.Fatalf("expected clean untracked contention report, got:\n%s", report)
		}
	})

	t.Run("rwmutex", func(t *testing.T) {
		prop := func(t *homun.T) {
			var rw sched.RWMutex
			rw.Lock()
			defer rw.Unlock()
			sched.Run(t, sched.Config{PCTDepth: -1, WatchdogTimeout: 2 * time.Second}, func(ctx context.Context) {
				rw.RLock()
				rw.RUnlock()
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "held by untracked goroutine") {
			t.Fatalf("expected clean untracked contention report for RWMutex, got:\n%s", report)
		}
	})
}

func TestSchedSendToAndAfterFunc(t *testing.T) {
	type myErr struct{ msg string }
	// Check interface assignability via SendTo and AfterFunc (including nil callback stopped before cancel).
	homun.Check(t, func(ht *homun.T) {
		var afterRan atomic.Bool
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			errCh := make(chan error, 1)
			anyCh := make(chan any, 1)
			sched.Go(func() {
				sched.SendTo(errCh)(os.ErrNotExist)
				sched.SendTo(anyCh)(myErr{msg: "ok"})
			})
			if got := sched.Recv(errCh); got != os.ErrNotExist {
				ht.Fatalf("errCh got %v", got)
			}
			if got := sched.Recv(anyCh); got != (myErr{msg: "ok"}) {
				ht.Fatalf("anyCh got %v", got)
			}

			// AfterFunc with nil callback stopped before cancel must NOT panic eagerly.
			subCtx, cancel := context.WithCancel(ctx)
			stopNil := sched.AfterFunc(subCtx, nil)
			if !stopNil() {
				ht.Fatalf("expected stopNil() == true")
			}
			cancel()

			sched.AfterFunc(ctx, func() {
				afterRan.Store(true)
			})
		})
		if !afterRan.Load() {
			ht.Fatalf("expected sched.AfterFunc callback to run")
		}
	}, homun.WithChecks(6), homun.WithSeed(17), homun.WithNoCache())
}

// TestSchedSymbolizeUserLocationForRecvAndSendTo verifies that inlined sched.Recv and
// curried sched.SendTo report the exact user file:line in both traces and deadlock dumps
// (never internal sched/chan.go lines).
func TestSchedSymbolizeUserLocationForRecvAndSendTo(t *testing.T) {
	t.Run("trace_locations", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, MaxTraceEvents: 64}, func(ctx context.Context) {
				ch := make(chan int, 1)
				sched.SendTo(ch)(42)
				if got := sched.Recv(ch); got != 42 {
					ht.Fatalf("got %d", got)
				}
			})
			sawSend, sawRecv := false, false
			for _, ev := range rep.Trace {
				if ev.Kind == "send_pre" {
					sawSend = true
					if !strings.Contains(ev.Location, "sched_test.go:") {
						ht.Fatalf("send_pre reported %q, want sched_test.go:<line>", ev.Location)
					}
				}
				if ev.Kind == "recv_pre" {
					sawRecv = true
					if !strings.Contains(ev.Location, "sched_test.go:") {
						ht.Fatalf("recv_pre reported %q, want sched_test.go:<line>", ev.Location)
					}
				}
			}
			if !sawSend || !sawRecv {
				ht.Fatalf("expected both send_pre and recv_pre in trace: %+v", rep.Trace)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("deadlock_recv_location", func(t *testing.T) {
		prop := func(ht *homun.T) {
			sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				ch := make(chan int)
				_ = sched.Recv(ch)
			})
		}
		report, _ := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(2))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "sched_test.go:") || strings.Contains(report, "sched/chan.go:") {
			t.Fatalf("expected user sched_test.go:<line> (not sched/chan.go) in deadlock dump:\n%s", report)
		}
	})
}

func TestSchedYieldUnboundAndRecv2Like(t *testing.T) {
	type myFlag bool
	ch := make(chan int, 1)
	ch <- 7
	var ok myFlag
	v, ok := sched.Recv2Like(ch, &ok)
	if v != 7 || !bool(ok) {
		t.Fatalf("Recv2Like = (%d, %v), want (7, true)", v, ok)
	}

	// Outside sched.Run, sched.Yield() must delegate to runtime.Gosched().
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)
	ready := make(chan struct{})
	go close(ready)
	for range 1000 {
		sched.Yield()
		select {
		case <-ready:
			return
		default:
		}
	}
	t.Fatalf("unbound sched.Yield() failed to yield to runnable goroutine on GOMAXPROCS(1)")
}
