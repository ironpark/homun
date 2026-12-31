package homun

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

func TestShrinkWorkerPoolHandlesFactoryGoexit(t *testing.T) {
	pool, ok := startShrinkWorkerPool(
		2,
		t,
		"shrink_pool_goexit",
		tape.Limits{},
		func(ht *T) {},
		func() (func(*T), func()) {
			runtime.Goexit()
			return nil, nil
		},
	)
	if ok || pool != nil {
		if pool != nil {
			pool.close()
		}
		t.Fatalf("expected startShrinkWorkerPool to return (nil, false) on factory Goexit")
	}
}

func TestEntryPointsPanicOnNilProp(t *testing.T) {
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Errorf("%s: expected panic on nil prop", name)
			}
		}()
		fn()
	}
	assertPanics("Run", func() { _ = Run("nil", nil) })
	assertPanics("Check", func() { Check(t, nil) })
	assertPanics("Replay", func() { Replay(t, "", nil) })
}

func TestRunGaveUpSetsFailureSig(t *testing.T) {
	res := Run("gave_up_sig", func(ht *T) {
		ht.Assume(false)
	}, WithChecks(5), WithMaxDiscards(10), WithSeed(1))
	if res.Passed {
		t.Fatal("expected failure")
	}
	if res.FailureSig != "gave_up" {
		t.Fatalf("FailureSig = %q, want %q", res.FailureSig, "gave_up")
	}
}

func TestFormatFailureReportSeedZeroAndCyclicPanic(t *testing.T) {
	type self []self
	cyc := make(self, 1)
	cyc[0] = cyc
	orig := runOutcome{
		outcome: tape.OutcomeFail,
		sig:     tape.FailureSig{Kind: tape.FailurePanic},
		payload: runPayload{
			panicVal:    cyc,
			cleanupErrs: []any{cyc},
		},
	}
	rep := formatFailureReport("seed0_prop", t.Name(), 0, true, 1, orig, nil)
	if !strings.Contains(rep, "HOMUN_SEED=0") {
		t.Fatalf("expected HOMUN_SEED=0 in report, got:\n%s", rep)
	}
	if !strings.Contains(rep, "<cycle>") {
		t.Fatalf("expected cycle-safe formatting for cyclic panic/cleanup, got:\n%s", rep)
	}
	fuzzRep := formatFailureReport("fuzz_prop", t.Name(), 0, false, 1, orig, nil)
	if strings.Contains(fuzzRep, "HOMUN_SEED=") {
		t.Fatalf("expected fuzz report (hasSeed=false) to omit HOMUN_SEED, got:\n%s", fuzzRep)
	}
}

func TestRepeatReplayBoundaryMaxLenAndSiblingRejection(t *testing.T) {
	// 1. Failure inside the final element (i == maxLen - 1) leaves no trailing Draw(0) marker.
	//    After the bug is fixed, strict ModeReplay MUST pass cleanly.
	failAtEnd := Run("repeat_maxlen_fix", func(ht *T) {
		var vals []uint64
		ht.src.Repeat(0, 2, func(i int) bool {
			v := ht.src.DrawUint64(5)
			vals = append(vals, v)
			if i == 1 && v >= 1 {
				ht.Fatalf("boom at last element: %v", vals)
			}
			return true
		})
	}, WithPropID("repeat_maxlen_fix"), WithChecks(200), WithSeed(3))
	if failAtEnd.Passed {
		t.Fatal("expected initial failure at maxLen-1")
	}
	rd, err := tape.DecodeReplay(failAtEnd.Replay, tape.DefaultMaxDraws)
	if err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	src := tape.NewReplaySource(rd.Values, tape.Limits{})
	out := runSingle(nil, "repeat_maxlen_fix", src, func(ht *T) {
		ht.src.Repeat(0, 2, func(i int) bool {
			_ = ht.src.DrawUint64(5)
			return true
		})
	}, nil)
	if out.outcome != tape.OutcomePass {
		t.Fatalf("expected fixed Repeat(0,2) replay to pass, got %s (%v)", out.outcome, out.payload.failMsgs)
	}

	// 2. Adding a trailing sibling Repeat(0, 2, ...) after an early-EOF Repeat MUST trigger Overrun.
	src2 := tape.NewReplaySource(rd.Values, tape.Limits{})
	out2 := runSingle(nil, "repeat_maxlen_fix", src2, func(ht *T) {
		ht.src.Repeat(0, 2, func(i int) bool {
			_ = ht.src.DrawUint64(5)
			return true
		})
		ht.src.Repeat(0, 2, func(i int) bool {
			_ = ht.src.DrawUint64(5)
			return true
		})
	}, nil)
	if out2.outcome != tape.OutcomeOverrun {
		t.Fatalf("expected trailing sibling Repeat to trigger OutcomeOverrun, got %s", out2.outcome)
	}

	// 3. Nested Repeat: abort inside inner Repeat at outer i == 0; after fix, both inner and outer
	//    Repeat unwind cleanly without Overrun.
	nestedFail := Run("repeat_nested_fix", func(ht *T) {
		ht.src.Repeat(0, 2, func(i int) bool {
			ht.src.Repeat(0, 2, func(j int) bool {
				v := ht.src.DrawUint64(5)
				if i == 0 && j == 0 && v >= 1 {
					ht.Fatalf("nested boom")
				}
				return true
			})
			return true
		})
	}, WithPropID("repeat_nested_fix"), WithChecks(200), WithSeed(7))
	if nestedFail.Passed {
		t.Fatal("expected nested failure")
	}
	nrd, err := tape.DecodeReplay(nestedFail.Replay, tape.DefaultMaxDraws)
	if err != nil {
		t.Fatalf("decode nested replay: %v", err)
	}
	nsrc := tape.NewReplaySource(nrd.Values, tape.Limits{})
	nout := runSingle(nil, "repeat_nested_fix", nsrc, func(ht *T) {
		ht.src.Repeat(0, 2, func(i int) bool {
			ht.src.Repeat(0, 2, func(j int) bool {
				_ = ht.src.DrawUint64(5)
				return true
			})
			return true
		})
	}, nil)
	if nout.outcome != tape.OutcomePass {
		t.Fatalf("expected nested Repeat replay to pass, got %s (%v)", nout.outcome, nout.payload.failMsgs)
	}
}

func TestCoverageEngineSeenMapsAreCapped(t *testing.T) {
	ce := newCoverageEngine(1, 100, 1000)
	for i := range covMaxSeenEntries + 50 {
		out := runOutcome{
			outcome: tape.OutcomePass,
			choices: []tape.Choice{{Value: uint64(i % 2), Max: 1}},
			payload: runPayload{
				labels: map[string]int{fmt.Sprintf("lbl-%d", i): 1},
			},
		}
		ce.observePass(out, false, -1)
	}
	if len(ce.seenLabels) > covMaxSeenEntries {
		t.Fatalf("seenLabels grew past cap: %d > %d", len(ce.seenLabels), covMaxSeenEntries)
	}
	if len(ce.seenLabelCombos) > covMaxSeenEntries {
		t.Fatalf("seenLabelCombos grew past cap: %d > %d", len(ce.seenLabelCombos), covMaxSeenEntries)
	}
}

func TestDecodeReplayOverflowGuard(t *testing.T) {
	// Near math.MaxInt count should not wrap maxHexLen negative in DecodeReplay.
	tok := fmt.Sprintf("v1:00000001:%d:0000000000000001:00", 1<<60)
	_, err := tape.DecodeReplay(tok, 1<<60)
	if err == nil {
		t.Fatal("expected truncated payload error")
	}
	if strings.Contains(err.Error(), "too large") {
		t.Fatalf("maxHexLen overflowed negative: %v", err)
	}
}
