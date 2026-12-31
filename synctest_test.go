package homun

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/internal/tape"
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
	if !strings.Contains(formatFailureReport("synctest_shrink_fail", t.Name(), execRes.seed, true, len(execRes.origOut.canonical), execRes.origOut, &execRes.shrinkRes), "timeout exceeded: 10s") {
		t.Fatalf("expected SyncTest failure to shrink to 10s, got:\n%s",
			formatFailureReport("synctest_shrink_fail", t.Name(), execRes.seed, true, len(execRes.origOut.canonical), execRes.origOut, &execRes.shrinkRes))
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
	report := formatFailureReport("synctest_panic_location", t.Name(), res.seed, true, len(res.origOut.canonical), res.origOut, &res.shrinkRes)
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
			formatFailureReport("t_context_parent", t.Name(), res.seed, true, len(res.origOut.canonical), res.origOut, &res.shrinkRes))
	}
}

func TestSyncTestCleanupContractAndTeardownIsolation(t *testing.T) {
	t.Run("discard_ignores_non_panic_cleanup_error", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))
		src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
		out := runSingle(t, "synctest_discard_cleanup_err", src, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				ht.Cleanup(func() {
					ht.Error("non-panic cleanup error after discard")
				})
				ht.Assume(false)
			})
		}, nil)
		if out.outcome != tape.OutcomeDiscard {
			t.Fatalf("expected OutcomeDiscard, got %s (failMsgs=%v)", out.outcome, out.payload.failMsgs)
		}
	})

	t.Run("discard_promotes_cleanup_panic", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))
		src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
		out := runSingle(t, "synctest_discard_cleanup_panic", src, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				ht.Cleanup(func() {
					panic("cleanup boom")
				})
				ht.Assume(false)
			})
		}, nil)
		if out.outcome != tape.OutcomeFail {
			t.Fatalf("expected OutcomeFail when bubble cleanup panics after Assume(false), got %s", out.outcome)
		}
		if out.payload.panicVal != "cleanup boom" {
			t.Fatalf("expected cleanup panic value, got %v", out.payload.panicVal)
		}
	})

	t.Run("body_panic_preserves_bubble_cleanup_errors", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))
		src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
		out := runSingle(t, "synctest_body_and_cleanup_panic", src, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				ht.Cleanup(func() {
					panic("secondary cleanup boom")
				})
				panic("primary body boom")
			})
		}, nil)
		if out.outcome != tape.OutcomeFail {
			t.Fatalf("expected OutcomeFail, got %s", out.outcome)
		}
		if out.payload.panicVal != "primary body boom" {
			t.Fatalf("expected primary body panic, got %v", out.payload.panicVal)
		}
		if len(out.payload.cleanupErrs) != 1 || out.payload.cleanupErrs[0] != "secondary cleanup boom" {
			t.Fatalf("expected bubble cleanup error preserved, got %v", out.payload.cleanupErrs)
		}
	})

	t.Run("body_non_fatal_error_preserves_primary_error_over_cleanup_panic", func(t *testing.T) {
		cfg := resolveConfig([]Option{WithChecks(1), WithSeed(1), WithMaxShrinks(1), WithNoCache()}, false)
		res := executeCheck(t, "synctest_nonfatal_and_cleanup_panic", t.Name(), cfg, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				ht.Cleanup(func() {
					panic("secondary cleanup boom")
				})
				ht.Error("primary bug")
			})
		})
		if res.passed {
			t.Fatal("expected failure")
		}
		if res.shrinkRes.BestSig.Kind == tape.FailurePanic {
			t.Fatalf("expected primary assertion failure kind, got FailurePanic (sig=%s)", res.shrinkRes.BestSig)
		}
		report := formatFailureReport("synctest_nonfatal_and_cleanup_panic", t.Name(), res.seed, true, len(res.origOut.canonical), res.origOut, &res.shrinkRes)
		if !strings.Contains(report, "primary bug") {
			t.Fatalf("expected primary error in report:\n%s", report)
		}
		if !strings.Contains(report, "secondary cleanup boom") {
			t.Fatalf("expected cleanup panic text attached in report:\n%s", report)
		}
	})

	t.Run("winding_down_goroutine_sees_canceled_bubble_ctx_and_does_not_leak_cleanup", func(t *testing.T) {
		outerCleanupRan := false
		leakedLateCleanupRan := false
		sawUncanceledOuterCtx := false

		rng := rand.New(rand.NewPCG(1, 2))
		src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
		out := runSingle(t, "synctest_late_teardown_isolation", src, func(ht *T) {
			ht.Cleanup(func() { outerCleanupRan = true })
			SyncTest(ht, func(ht *T) {
				ctx := ht.Context()
				go func() {
					<-ctx.Done()
					// After bubble teardown starts and cleanups finish, ht.Context() must still
					// be the canceled bubble context (never the live outer context), and any
					// late ht.Cleanup registered while winding down must not leak outside.
					if ht.Context().Err() == nil {
						sawUncanceledOuterCtx = true
					}
					ht.Cleanup(func() {
						leakedLateCleanupRan = true
					})
				}()
			})
		}, nil)
		if out.outcome != tape.OutcomePass {
			t.Fatalf("expected OutcomePass, got %s (failMsgs=%v)", out.outcome, out.payload.failMsgs)
		}
		if !outerCleanupRan {
			t.Fatal("expected outer cleanup to run")
		}
		if sawUncanceledOuterCtx {
			t.Fatal("winding-down bubble goroutine observed uncanceled outer context")
		}
		if leakedLateCleanupRan {
			t.Fatal("late bubble cleanup leaked and executed outside the synctest bubble")
		}
	})
}

func TestSettleAdvanceUntilAndBubbleTeardownHooks(t *testing.T) {
	// Outside a synctest bubble, Settle and AdvanceUntil must panic with clear messages.
	for _, tc := range []struct {
		name string
		fn   func()
		want string
	}{
		{"Settle", Settle, "homun.Settle: must be called inside"},
		{"AdvanceUntil", func() { AdvanceUntil(time.Now().Add(time.Second)) }, "homun.AdvanceUntil: must be called inside"},
	} {
		t.Run("outside_bubble_"+tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(fmt.Sprint(r), tc.want) {
					t.Fatalf("%s panic = %v, want substring %q", tc.name, r, tc.want)
				}
			}()
			tc.fn()
		})
	}

	t.Run("settle_advance_until_and_lifo_teardown", func(t *testing.T) {
		injectrt.RegisterBubbleIDFunc(func() uint64 { return 9001 })
		defer injectrt.RegisterBubbleIDFunc(nil)

		var order []string
		Check(t, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				order = nil
				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					time.Sleep(5 * time.Second)
				}()
				Settle()
				select {
				case <-done:
					ht.Fatal("goroutine finished before AdvanceUntil")
				default:
				}
				AdvanceUntil(start.Add(5 * time.Second))
				<-done
				if got := time.Since(start); got != 5*time.Second {
					ht.Fatalf("elapsed = %v, want 5s", got)
				}
				// Past target must settle without moving time backwards or sleeping.
				AdvanceUntil(start)
				if got := time.Since(start); got != 5*time.Second {
					ht.Fatalf("elapsed after past AdvanceUntil = %v, want 5s", got)
				}

				bid := injectrt.CurrentBubbleID()
				ht.Cleanup(func() { order = append(order, "user_cleanup") })
				_ = injectrt.RegisterBubbleTeardown(bid, func() { order = append(order, "teardown_1") })
				unreg2 := injectrt.RegisterBubbleTeardown(bid, func() { order = append(order, "teardown_2_canceled") })
				_ = injectrt.RegisterBubbleTeardown(bid, func() { order = append(order, "teardown_3") })
				unreg2()
			})
		}, WithChecks(1), WithNoCache())

		want := "user_cleanup,teardown_3,teardown_1"
		if got := strings.Join(order, ","); got != want {
			t.Fatalf("teardown order = %q, want %q", got, want)
		}
	})

	t.Run("unmanaged_bubble_register_is_noop", func(t *testing.T) {
		const rawBubbleID uint64 = 77777
		ran := false
		unreg := injectrt.RegisterBubbleTeardown(rawBubbleID, func() { ran = true })
		injectrt.RunBubbleTeardowns(rawBubbleID)
		unreg()
		if ran {
			t.Fatal("RegisterBubbleTeardown must be a no-op for unmanaged bubble IDs")
		}
	})

	t.Run("discard_bubble_teardowns_unmanages_bubble", func(t *testing.T) {
		const bid uint64 = 88888
		ran := false
		injectrt.BeginSyncTestBubble(bid)
		_ = injectrt.RegisterBubbleTeardown(bid, func() { ran = true })
		injectrt.DiscardBubbleTeardowns(bid)
		// Bubble is no longer managed, so a subsequent registration must be a no-op.
		_ = injectrt.RegisterBubbleTeardown(bid, func() { ran = true })
		injectrt.RunBubbleTeardowns(bid)
		if ran {
			t.Fatal("discarded bubble teardown hook must not run and bubble must be unmanaged afterward")
		}
	})

	t.Run("teardown_panic_runs_remaining_lifo_hooks_and_fails_cleanly", func(t *testing.T) {
		const bid uint64 = 9002
		injectrt.RegisterBubbleIDFunc(func() uint64 { return bid })
		defer injectrt.RegisterBubbleIDFunc(nil)

		var order []string
		rng := rand.New(rand.NewPCG(1, 2))
		src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
		out := runSingle(t, "synctest_teardown_panic", src, func(ht *T) {
			SyncTest(ht, func(ht *T) {
				id := injectrt.CurrentBubbleID()
				_ = injectrt.RegisterBubbleTeardown(id, func() { order = append(order, "t1") })
				_ = injectrt.RegisterBubbleTeardown(id, func() {
					order = append(order, "t2")
					panic("t2 boom")
				})
				_ = injectrt.RegisterBubbleTeardown(id, func() {
					order = append(order, "t3")
					panic("t3 boom")
				})
			})
		}, nil)

		wantOrder := "t3,t2,t1"
		if got := strings.Join(order, ","); got != wantOrder {
			t.Fatalf("expected all LIFO teardown hooks to run despite panics: got %q want %q", got, wantOrder)
		}
		if out.outcome != tape.OutcomeFail {
			t.Fatalf("expected OutcomeFail when bubble teardown panics, got %s", out.outcome)
		}
		if out.payload.panicVal != "t3 boom" {
			t.Fatalf("expected first LIFO teardown panic \"t3 boom\", got %v", out.payload.panicVal)
		}

		// After SyncTest returns, bid must no longer be managed.
		ranLate := false
		_ = injectrt.RegisterBubbleTeardown(bid, func() { ranLate = true })
		injectrt.RunBubbleTeardowns(bid)
		if ranLate {
			t.Fatal("bubble ID remained managed after SyncTest teardown completed")
		}
	})
}
