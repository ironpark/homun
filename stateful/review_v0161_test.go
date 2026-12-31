package stateful

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/injectrt"
)

type wrappedIndetErr struct{ msg string }

func (e wrappedIndetErr) Error() string         { return e.msg }
func (e wrappedIndetErr) IsIndeterminate() bool { return true }

func TestRuleUnwrapsWrappedIndeterminateError(t *testing.T) {
	spec := StaticRule(
		"Call", 1, gen.Const(struct{}{}),
		func(_ struct{}, _ struct{}) error {
			return fmt.Errorf("rpc timeout: %w", wrappedIndetErr{msg: "ambiguous"})
		},
		func(_ *int, _ struct{}, _ error) error { return nil },
	)
	act := spec.Gen(0).Example(1)
	obs := act.Invoke(struct{}{})
	if ic, ok := obs.(indeterminateChecker); !ok || !ic.isIndeterminate() {
		t.Fatalf("expected wrapped IndeterminateResult error to be marked Indeterminate in StaticRule")
	}
}

func TestSeqRuleCopiedActionSpecPanicsInRunParallel(t *testing.T) {
	seqSpec := StaticSeqRule("Mut", 1, gen.Const(struct{}{}), func(_ struct{}, _ *int, _ struct{}) error {
		return nil
	})
	copied := ActionSpec[struct{}, int]{
		Name:   seqSpec.Name,
		Weight: seqSpec.Weight,
		Gen:    seqSpec.Gen,
	}
	act := copied.Gen(0).Example(1)
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic when invoking SeqRule action inside RunParallel")
		}
	}()
	_ = act.Invoke(struct{}{})
}

func TestRunParallel_SyncTestTeardownAndCancelBeforeClose(t *testing.T) {
	injectrt.RegisterBubbleIDFunc(func() uint64 { return 9002 })
	defer injectrt.RegisterBubbleIDFunc(nil)

	var ctxCanceledBeforeClose atomic.Bool
	var closeCalled atomic.Bool
	var teardownRan atomic.Bool
	type sut struct {
		ctx context.Context
	}
	RunParallel(t, ParallelConfig[*sut, int]{
		Config: Config[*sut, int]{
			Init: func(ht *homun.T) (*sut, int) {
				bid := injectrt.CurrentBubbleID()
				injectrt.RegisterBubbleTeardown(bid, func() {
					teardownRan.Store(true)
				})
				return &sut{ctx: ht.Context()}, 0
			},
			CloseSUT: func(s *sut) {
				closeCalled.Store(true)
				if s.ctx.Err() != nil {
					ctxCanceledBeforeClose.Store(true)
				}
			},
			Actions: []ActionSpec[*sut, int]{
				StaticRule("Noop", 1, gen.Const(struct{}{}),
					func(*sut, struct{}) struct{} { return struct{}{} },
					func(*int, struct{}, struct{}) error { return nil },
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   1,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		UseSyncTest:      true,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	if !teardownRan.Load() {
		t.Fatal("expected injectrt bubble teardown to run in RunParallel UseSyncTest")
	}
	if !closeCalled.Load() || !ctxCanceledBeforeClose.Load() {
		t.Fatalf("expected t.Context() canceled before CloseSUT (closeCalled=%v canceledBeforeClose=%v)",
			closeCalled.Load(), ctxCanceledBeforeClose.Load())
	}
}

func TestRunParallel_SyncTestDetectsCloseGoexit(t *testing.T) {
	// Capture failure via a fake *testing.T? Use execute via internal Check/ParallelProperty.
	// Note RunParallel requires a real *testing.T for synctest.Test, so assert via t.Run wrapper?
	// Check closeSUTSafe directly with inSyncTest=true for deterministic unit verification.
	var res parallelAttempt[int]
	closeSUTSafe(func(struct{}) { runtime.Goexit() }, nil, struct{}{}, true, false, 0, &res)
	if !res.closeGoexit {
		t.Fatalf("expected closeGoexit=true under inSyncTest=true, got %+v", res)
	}
}

func TestHistory_StepPanicWithErrorErrorText(t *testing.T) {
	h := NewHistory(HistoryConfig[int]{
		InitModel:  0,
		CloneModel: func(m int) int { return m },
	})
	h.Record(0, Observe("p", func(*int) error { panic("bad error.Error formatting") }))
	v := h.Verify(nil)
	if v.Verdict != VerdictUnknown || v.ModelPanic == nil {
		t.Fatalf("expected Unknown+ModelPanic, got %+v", v)
	}
	if !strings.Contains(v.Reason, ") Step: bad error.Error formatting") {
		t.Fatalf("expected Step (not Step error.Error) in reason, got %q", v.Reason)
	}
}
