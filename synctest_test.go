package homun

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTContextAndOutput(t *testing.T) {
	var ctxBeforeCleanupDone []bool
	var ctxDuringCleanupDone []bool

	res := Run("t_context_and_output", func(ht *T) {
		ctx := ht.Context()
		ctxBeforeCleanupDone = append(ctxBeforeCleanupDone, ctx.Err() != nil)
		ht.Cleanup(func() {
			ctxDuringCleanupDone = append(ctxDuringCleanupDone, ctx.Err() != nil)
		})
		fmt.Fprintln(ht.Output(), "hello from Output writer")
	}, WithChecks(5), WithSeed(1))

	if !res.Passed {
		t.Fatalf("expected pass, got failure:\n%s", res.FailureReport)
	}
	if len(ctxBeforeCleanupDone) != 5 || len(ctxDuringCleanupDone) != 5 {
		t.Fatalf("expected 5 iterations, got %d/%d", len(ctxBeforeCleanupDone), len(ctxDuringCleanupDone))
	}
	for i := range 5 {
		if ctxBeforeCleanupDone[i] {
			t.Fatalf("iteration %d: Context() was already canceled before Cleanup", i)
		}
		if !ctxDuringCleanupDone[i] {
			t.Fatalf("iteration %d: Context() was not canceled before Cleanup ran", i)
		}
	}

	// Verify Output() writes appear in failure logs.
	failRes := Run("t_output_logged", func(ht *T) {
		fmt.Fprintln(ht.Output(), "marker-output-line")
		ht.Fatal("boom")
	}, WithChecks(1), WithSeed(1), WithMaxShrinks(1))
	if failRes.Passed {
		t.Fatal("expected failure")
	}
	if !strings.Contains(failRes.FailureReport, "marker-output-line") {
		t.Fatalf("expected Output() line in failure report:\n%s", failRes.FailureReport)
	}
}

func TestSyncTestVirtualTimeAndScopedCleanup(t *testing.T) {
	start := time.Now()
	Check(t, func(ht *T) {
		secs := ht.Draw("secs", Custom(func(s *Source) int {
			return int(s.DrawUint64(3600)) + 1
		}))
		SyncTest(ht, func(ht *T) {
			done := make(chan struct{})
			ctx := ht.Context()
			go func() {
				<-ctx.Done()
				close(done)
			}()
			ht.Cleanup(func() {
				<-done
			})
			before := time.Now()
			time.Sleep(time.Duration(secs) * time.Second)
			if time.Since(before) != time.Duration(secs)*time.Second {
				ht.Fatalf("virtual clock mismatch: elapsed=%v want=%v", time.Since(before), time.Duration(secs)*time.Second)
			}
		})
	}, WithChecks(50), WithSeed(7), WithNoCache())

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("SyncTest virtual time took too long (%v)", elapsed)
	}
}

func TestSyncTestShrinksFailureAndDeadlock(t *testing.T) {
	// 1. Failing virtual-time property shrinks cleanly via executeCheck (without failing outer t).
	cfg := resolveConfig([]Option{WithChecks(30), WithSeed(3), WithMaxShrinks(200), WithNoCache()}, false)
	execRes := executeCheck(t, "synctest_shrink_fail", t.Name(), cfg, func(ht *T) {
		secs := ht.Draw("secs", Custom(func(s *Source) int {
			return int(s.DrawUint64(500))
		}))
		SyncTest(ht, func(ht *T) {
			time.Sleep(time.Duration(secs) * time.Second)
			if secs >= 10 {
				ht.Fatalf("timeout exceeded: %ds", secs)
			}
		})
	})
	if execRes.passed {
		t.Fatal("expected SyncTest failure to be caught")
	}
	if !strings.Contains(formatFailureReport("synctest_shrink_fail", t.Name(), execRes.seed, len(execRes.origOut.canonical), execRes.origOut, &execRes.shrinkRes), "timeout exceeded: 10s") {
		t.Fatalf("expected SyncTest failure to shrink to 10s, got:\n%s",
			formatFailureReport("synctest_shrink_fail", t.Name(), execRes.seed, len(execRes.origOut.canonical), execRes.origOut, &execRes.shrinkRes))
	}

	// 2. Bubble deadlock (leaked blocked goroutine) is captured and shrunk cleanly.
	dlCfg := resolveConfig([]Option{WithChecks(20), WithSeed(5), WithMaxShrinks(100), WithNoCache()}, false)
	dlRes := executeCheck(t, "synctest_deadlock_shrink", t.Name(), dlCfg, func(ht *T) {
		n := ht.Draw("n", Custom(func(s *Source) int {
			return int(s.DrawUint64(50))
		}))
		SyncTest(ht, func(ht *T) {
			if n >= 5 {
				ch := make(chan struct{})
				go func() { <-ch }() // leaks blocked goroutine on exit -> bubble deadlock
			}
		})
	})
	if dlRes.passed {
		t.Fatal("expected SyncTest deadlock to be caught")
	}
	if !strings.Contains(dlRes.shrinkRes.BestSig.String(), "homun:synctest:deadlock") {
		t.Fatalf("expected homun:synctest:deadlock failure signature, got %q", dlRes.shrinkRes.BestSig.String())
	}
	if len(dlRes.shrinkRes.Best) != 1 || dlRes.shrinkRes.Best[0] != 5 {
		t.Fatalf("expected deadlock counterexample to shrink to [5], got %v", dlRes.shrinkRes.Best)
	}

	// 3. Assume(false) inside SyncTest discards cleanly without failing.
	assCfg := resolveConfig([]Option{WithChecks(10), WithSeed(1), WithNoCache()}, false)
	assRes := executeCheck(t, "synctest_assume", t.Name(), assCfg, func(ht *T) {
		n := ht.Draw("n", Custom(func(s *Source) int {
			return int(s.DrawUint64(10))
		}))
		SyncTest(ht, func(ht *T) {
			ht.Assume(n%2 == 0)
			time.Sleep(time.Minute)
		})
	})
	if !assRes.passed {
		t.Fatalf("expected Assume inside SyncTest to discard cleanly and pass")
	}
}

func TestSyncTestPanicsWithoutTestingT(t *testing.T) {
	res := Run("synctest_no_testing_t", func(ht *T) {
		SyncTest(ht, func(ht *T) {})
	}, WithChecks(1), WithSeed(1), WithMaxShrinks(1))
	if res.Passed {
		t.Fatal("expected SyncTest inside homun.Run to panic")
	}
	if !strings.Contains(res.FailureReport, "requires *homun.T backed by *testing.T") {
		t.Fatalf("unexpected failure report:\n%s", res.FailureReport)
	}
}

func TestSyncTestFnBlockedDeadlockDoesNotLeakBubbleCleanup(t *testing.T) {
	// Regression: when fn itself blocks ("all goroutines in bubble are blocked"),
	// the inner defer cannot run. Bubble-registered Cleanup functions that touch
	// bubble channels must be skipped rather than executed outside the bubble
	// (which would trigger an unrecoverable runtime fatal error).
	cfg := resolveConfig([]Option{WithChecks(20), WithSeed(5), WithMaxShrinks(200), WithNoCache()}, false)
	res := executeCheck(t, "synctest_fn_blocked_deadlock", t.Name(), cfg, func(ht *T) {
		n := ht.Draw("n", Custom(func(s *Source) int {
			return int(s.DrawUint64(50))
		}))
		SyncTest(ht, func(ht *T) {
			done := make(chan struct{})
			ctx := ht.Context()
			go func() {
				<-ctx.Done()
				close(done)
			}()
			ht.Cleanup(func() {
				<-done
			})
			if n >= 5 {
				ch := make(chan struct{})
				<-ch // blocks fn itself -> "all goroutines in bubble are blocked"
			}
		})
	})
	if res.passed {
		t.Fatal("expected SyncTest fn-blocked deadlock to fail")
	}
	if !strings.Contains(res.shrinkRes.BestSig.String(), syncTestDeadlockFailureID) {
		t.Fatalf("expected %s signature, got %q", syncTestDeadlockFailureID, res.shrinkRes.BestSig.String())
	}
	if len(res.shrinkRes.Best) != 1 || res.shrinkRes.Best[0] != 5 {
		t.Fatalf("expected fn-blocked deadlock to shrink to [5], got %v", res.shrinkRes.Best)
	}
	if res.shrinkRes.Runs > maxSyncTestDeadlockShrinks {
		t.Fatalf("expected deadlock shrink runs <= %d, got %d", maxSyncTestDeadlockShrinks, res.shrinkRes.Runs)
	}
}

func TestSyncTestPreservesInnerPanicLocationAndStack(t *testing.T) {
	// Regression: distinct panics inside SyncTest must retain their inner file:line
	// location and stack so shrinking never collapses panic("A") into panic("B").
	cfg := resolveConfig([]Option{WithChecks(20), WithSeed(5), WithMaxShrinks(200), WithNoCache()}, false)
	res := executeCheck(t, "synctest_panic_location", t.Name(), cfg, func(ht *T) {
		x := ht.Draw("x", Custom(func(s *Source) int {
			return int(s.DrawUint64(50))
		}))
		SyncTest(ht, func(ht *T) {
			if x >= 5 {
				panic("A")
			}
			panic("B")
		})
	})
	if res.passed {
		t.Fatal("expected SyncTest panic to fail")
	}
	if len(res.shrinkRes.Best) != 1 || res.shrinkRes.Best[0] != 5 {
		t.Fatalf("expected panic(\"A\") to shrink to [5] without drifting to [0]/panic(\"B\"), got %v (sig=%s)",
			res.shrinkRes.Best, res.shrinkRes.BestSig)
	}
	report := formatFailureReport("synctest_panic_location", t.Name(), res.seed, len(res.origOut.canonical), res.origOut, &res.shrinkRes)
	if !strings.Contains(report, "panic: A") {
		t.Fatalf("expected panic: A in report, got:\n%s", report)
	}
	if !strings.Contains(report, "synctest_test.go:") {
		t.Fatalf("expected inner synctest_test.go frame in stack trace, got:\n%s", report)
	}
}

type ctxOverrideTB struct {
	testing.TB
	ctx context.Context
}

func (c *ctxOverrideTB) Context() context.Context { return c.ctx }

func TestTContextDerivesFromParentTB(t *testing.T) {
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	tb := &ctxOverrideTB{TB: t, ctx: parentCtx}

	cfg := resolveConfig([]Option{WithChecks(1), WithSeed(1), WithNoCache()}, false)
	res := executeCheck(tb, "t_context_parent", t.Name(), cfg, func(ht *T) {
		ctx := ht.Context()
		if ctx.Err() != nil {
			ht.Fatalf("expected live context before parent cancel, got %v", ctx.Err())
		}
		parentCancel()
		if ctx.Err() == nil {
			ht.Fatal("expected ht.Context() to cancel when parent TB context cancels")
		}
	})
	if !res.passed {
		t.Fatalf("expected pass, got failure:\n%s",
			formatFailureReport("t_context_parent", t.Name(), res.seed, len(res.origOut.canonical), res.origOut, &res.shrinkRes))
	}
}
