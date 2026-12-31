package stateful

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
)

const parallelInitPropName = "stateful:parallel:init"

type capturedInitTape struct {
	replayToken string
	maxDraws    int
}

func captureInitTape(ts *tape.Source, startChoice, startSpan int) capturedInitTape {
	allChoices := ts.Choices()
	allSpans := ts.Spans()
	if startChoice < 0 {
		startChoice = 0
	}
	if startChoice > len(allChoices) {
		startChoice = len(allChoices)
	}
	if startSpan < 0 {
		startSpan = 0
	}
	if startSpan > len(allSpans) {
		startSpan = len(allSpans)
	}
	subChoices := slices.Clone(allChoices[startChoice:])
	var subSpans []tape.Span
	if startSpan < len(allSpans) {
		subSpans = make([]tape.Span, 0, len(allSpans)-startSpan)
		for _, sp := range allSpans[startSpan:] {
			if sp.Start < startChoice {
				continue
			}
			relParent := -1
			if sp.Parent >= startSpan {
				relParent = sp.Parent - startSpan
			}
			end := max(sp.End-startChoice, 0)
			subSpans = append(subSpans, tape.Span{
				Start:  sp.Start - startChoice,
				End:    end,
				Kind:   sp.Kind,
				Label:  sp.Label,
				Parent: relParent,
			})
		}
	}
	maxDraws := 0
	if lim := ts.Limits().MaxDraws; lim > 0 {
		maxDraws = lim
	}
	return capturedInitTape{
		replayToken: tape.EncodeReplay(parallelInitPropName, subChoices, subSpans),
		maxDraws:    maxDraws,
	}
}

func hasPrimaryAttemptFailure[M any](res *parallelAttempt[M]) bool {
	return res.bubbleDeadlock != "" ||
		res.workerTimeout != "" ||
		res.modelPanic != nil ||
		res.workerGoexit ||
		res.sutPanic != nil ||
		res.initFailMsg != "" ||
		res.initFailPanic != nil ||
		res.initInvErr != nil ||
		res.prefixSpecErr != nil ||
		res.prefixInvErr != nil
}

func hasAttemptFailure[M any](res *parallelAttempt[M]) bool {
	return hasPrimaryAttemptFailure(res) ||
		res.closePanic != nil ||
		res.closeGoexit ||
		res.closeBlocked ||
		res.closeErr != nil ||
		res.cleanupPanic != nil
}

// runInSyncTestBubble runs fn inside a Go 1.27 testing/synctest bubble while recovering
// bubble deadlock panics (which synctest raises on the CALLING goroutine outside fn) and
// snapshotting active worker state so deadlock reports include the full in-flight timeline.
func runInSyncTestBubble[M any](
	outerT *testing.T,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
	fn func(bubbleCtx context.Context),
) {
	var (
		bubbleID         uint64
		innerTeardownRan bool
	)
	defer func() {
		if r := recover(); r != nil {
			if !innerTeardownRan && bubbleID != 0 {
				injectrt.DiscardBubbleTeardowns(bubbleID)
			}
			if isBubbleDeadlock(r) {
				res.bubbleDeadlock = fmt.Sprint(r)
				if activeState != nil && *activeState != nil {
					copyWorkerSnapshot(*activeState, res)
				}
				return
			}
			res.sutPanic = r
			res.sutPanicDesc = "synctest.Test"
			res.sutPanicStack = trimStack(string(debug.Stack()))
		}
	}()
	if testhook.WarmupSyncTestWindows != nil {
		testhook.WarmupSyncTestWindows(outerT)
	}
	synctest.Test(outerT, func(st *testing.T) {
		bubbleID = injectrt.CurrentBubbleID()
		injectrt.BeginSyncTestBubble(bubbleID)
		defer func() {
			defer func() {
				innerTeardownRan = true
				if r := recover(); r != nil {
					res.cleanupErrs = append(res.cleanupErrs, r)
					if res.cleanupPanic == nil {
						res.cleanupPanic = r
						res.cleanupPanicStack = trimStack(string(debug.Stack()))
					}
				}
			}()
			injectrt.RunBubbleTeardowns(bubbleID)
		}()
		fn(st.Context())
	})
}

type hookRunOutcome struct {
	panicVal any
	goexit   bool
	err      error
}

func runHookAsync(fn func()) <-chan hookRunOutcome {
	return runHookErrAsync(func() error {
		fn()
		return nil
	})
}

func runHookErrAsync(fn func() error) <-chan hookRunOutcome {
	done := make(chan hookRunOutcome, 1)
	go func() {
		completed := false
		defer func() {
			if !completed {
				done <- hookRunOutcome{goexit: true}
			}
		}()
		var err error
		if pval, _, ok := guardRecover(func() { err = fn() }); ok {
			completed = true
			done <- hookRunOutcome{panicVal: pval}
			return
		}
		completed = true
		done <- hookRunOutcome{err: err}
	}()
	return done
}

// closeSUTSafe closes sut via CloseSUT or CloseSUTErr. In non-synctest mode with
// AttemptTimeout > 0, teardown is always bounded on a separate goroutine so a lock-contending
// close hook (whether workers timed out or leaked a mutex before returning) cannot hang
// `go test`. Goexit inside CloseSUT/CloseSUTErr is also detected immediately instead of
// blocking until AttemptTimeout.
func closeSUTSafe[S any, M any](
	closeFn func(S),
	closeErrFn func(S) error,
	sut S,
	inSyncTest, timedOut bool,
	attemptTimeout time.Duration,
	res *parallelAttempt[M],
) {
	if (closeFn == nil && closeErrFn == nil) || res.skipClose {
		return
	}
	runClose := func() error {
		if closeErrFn != nil {
			return closeErrFn(sut)
		}
		closeFn(sut)
		return nil
	}
	if inSyncTest {
		out := <-runHookErrAsync(runClose)
		if out.goexit {
			res.closeGoexit = true
		} else if out.panicVal != nil {
			res.closePanic = out.panicVal
		} else if out.err != nil {
			res.closeErr = out.err
		}
		return
	}
	if attemptTimeout <= 0 {
		var err error
		if pval, _, ok := guardRecover(func() { err = runClose() }); ok {
			res.closePanic = pval
		} else if err != nil {
			res.closeErr = err
		}
		return
	}

	grace := attemptTimeout
	if timedOut && grace > maxCloseGraceTimeout {
		grace = maxCloseGraceTimeout
	}
	done := runHookErrAsync(runClose)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case out := <-done:
		if out.goexit {
			res.closeGoexit = true
		} else if out.panicVal != nil {
			res.closePanic = out.panicVal
		} else if out.err != nil {
			res.closeErr = out.err
		}
	case <-timer.C:
		res.closeBlocked = true
	}
}

func runParallelReplayAttempt[S any, M any](
	cfg ParallelConfig[S, M],
	vc validatedConfig[S, M],
	attemptTimeout time.Duration,
	initTape capturedInitTape,
	prefixPlan []drawnStep[S, M],
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
	bubbleCtx context.Context,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
) {
	if cfg.Init != nil {
		evalRes, err := testhook.EvalStrictReplayWithLimits(parallelInitPropName, func(initT *homun.T) {
			runParallelReplayAttemptBody(cfg, vc, attemptTimeout, initT, prefixPlan, workerPlans, inSyncTest, activeState, res)
		}, initTape.replayToken, initTape.maxDraws, bubbleCtx)
		if err != nil {
			res.rebindFailed = true
			return
		}
		if hasPrimaryAttemptFailure(res) || res.prefixIndeterminate || res.rebindFailed {
			return
		}
		if evalRes.Outcome == tape.OutcomeFail {
			res.initFailID = evalRes.Sig.ID
			if evalRes.PanicVal != nil {
				res.initFailPanic = evalRes.PanicVal
				res.initFailStack = evalRes.PanicStack
			}
			if len(evalRes.FailMsgs) > 0 {
				res.initFailMsg = strings.Join(evalRes.FailMsgs, "\n")
			} else if evalRes.PanicVal == nil {
				res.initFailMsg = fmt.Sprintf("Config.Init failed during parallel retry (%s)", evalRes.Sig)
			}
			return
		}
		if hasAttemptFailure(res) {
			return
		}
		if evalRes.Outcome == tape.OutcomeOverrun || evalRes.Outcome == tape.OutcomeDiscard || evalRes.SchemaStatus != tape.OutcomePass {
			res.rebindFailed = true
			return
		}
		return
	}
	runParallelReplayAttemptBody(cfg, vc, attemptTimeout, nil, prefixPlan, workerPlans, inSyncTest, activeState, res)
}

func runParallelReplayAttemptBody[S any, M any](
	cfg ParallelConfig[S, M],
	vc validatedConfig[S, M],
	attemptTimeout time.Duration,
	initT *homun.T,
	prefixPlan []drawnStep[S, M],
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
) {
	var (
		sut      S
		sutReady bool
	)
	defer func() {
		if sutReady {
			if initT != nil && testhook.CancelContext != nil {
				testhook.CancelContext(initT)
			}
			closeSUTSafe(cfg.CloseSUT, cfg.CloseSUTErr, sut, inSyncTest, res.workerTimeout != "", attemptTimeout, res)
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			if tape.IsControlSignal(r) {
				panic(r)
			}
			if isBubbleDeadlock(r) {
				res.bubbleDeadlock = fmt.Sprint(r)
				return
			}
			res.sutPanic = r
			if inSyncTest {
				res.sutPanicDesc = "synctest.Test"
			} else {
				res.sutPanicDesc = "parallel harness"
			}
			res.sutPanicStack = trimStack(string(debug.Stack()))
		}
	}()

	var model M
	if cfg.Init != nil {
		if pval, stack, ok := guardRecover(func() { sut, model = cfg.Init(initT) }); ok {
			if tape.IsControlSignal(pval) {
				panic(pval)
			}
			res.sutPanic = pval
			res.sutPanicDesc = "Config.Init"
			res.sutPanicStack = stack
			return
		}
		sutReady = true
		if initT.Failed() {
			return
		}
	} else {
		if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
			res.sutPanic = pval
			res.sutPanicDesc = "Config.NewSUT"
			res.sutPanicStack = stack
			return
		}
		sutReady = true

		if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "Config.NewModel"
			res.modelPanicStack = stack
			return
		}
	}

	if cfg.CheckInvariant != nil {
		var invErr error
		if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "CheckInvariant(init)"
			res.modelPanicStack = stack
			return
		}
		if invErr != nil {
			res.initInvErr = invErr
			return
		}
	}

	for _, ds := range prefixPlan {
		stepDS, status := rebindStep(cfg.Config, vc, ds, model, res)
		switch status {
		case rebindModelPanic:
			return
		case rebindMismatch:
			res.rebindFailed = true
			return
		case rebindPreFalse:
			res.rebindPreSkipped++
			continue
		}
		if stop := execPrefixStep(cfg, sut, &model, stepDS, res); stop {
			return
		}
	}

	res.prefixModel = model

	// Re-bind every worker step against this retry's post-prefix model so runtime-allocated
	// handles (e.g. stateful.Bundle[T]) resolve to this retry's live SUT.
	reboundWorkers := make([][]drawnStep[S, M], len(workerPlans))
	reboundActiveWorkers := 0
	for w, wp := range workerPlans {
		for _, ds := range wp {
			stepDS, status := rebindStep(cfg.Config, vc, ds, model, res)
			switch status {
			case rebindModelPanic:
				return
			case rebindMismatch:
				res.rebindFailed = true
				return
			case rebindPreFalse:
				res.rebindPreSkipped++
				continue
			}
			reboundWorkers[w] = append(reboundWorkers[w], stepDS)
		}
		if len(reboundWorkers[w]) > 0 {
			reboundActiveWorkers++
		}
	}
	if reboundActiveWorkers < 2 {
		// Retry diverged so fewer than 2 workers remain executable; treat as inconclusive
		// rather than approving an empty/sequential history as Linearizable.
		res.rebindFailed = true
		return
	}
	runWorkersAndCheck(cfg, attemptTimeout, sut, model, reboundWorkers, inSyncTest, activeState, res)
}

type rebindStatus uint8

const (
	rebindOK rebindStatus = iota
	rebindPreFalse
	rebindMismatch
	rebindModelPanic
)

func rebindStep[S any, M any](
	cfg Config[S, M],
	vc validatedConfig[S, M],
	ds drawnStep[S, M],
	model M,
	res *parallelAttempt[M],
) (drawnStep[S, M], rebindStatus) {
	spec := cfg.Actions[ds.specIdx]
	specName := vc.names[ds.specIdx]

	var actGen homun.Gen[Action[S, M]]
	if pval, stack, ok := guardRecover(func() { actGen = spec.Gen(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Gen", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var act Action[S, M]
	var replayOK bool
	if pval, stack, ok := guardRecover(func() {
		replayOK = tape.ReplayChoices(ds.genChoices, ds.genSchema, ds.limits, func(rawSrc any) {
			hs := rawSrc.(*homun.Source)
			act = hs.Draw(actGen)
		})
	}); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Draw", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}
	if !replayOK {
		return drawnStep[S, M]{}, rebindMismatch
	}
	if act == nil {
		res.modelPanic = fmt.Sprintf("ActionSpec(%s).Gen returned nil Action", specName)
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Gen", specName)
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var actDesc string
	if pval, stack, ok := guardRecover(func() { actDesc = act.String() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).String", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var preOK bool
	if pval, stack, ok := guardRecover(func() { preOK = act.Pre(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = actDesc + ".Pre"
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}
	if !preOK {
		return drawnStep[S, M]{}, rebindPreFalse
	}
	return drawnStep[S, M]{
		specIdx:    ds.specIdx,
		specName:   specName,
		genChoices: ds.genChoices,
		genSchema:  ds.genSchema,
		limits:     ds.limits,
		act:        act,
		actDesc:    actDesc,
		preOK:      true,
	}, rebindOK
}

func execPrefixStep[S any, M any](
	cfg ParallelConfig[S, M],
	sut S,
	model *M,
	ds drawnStep[S, M],
	res *parallelAttempt[M],
) (stop bool) {
	var obs Observation[M]
	if pval, stack, ok := guardRecover(func() { obs = ds.act.Invoke(sut) }); ok {
		if rmp, isRulePanic := pval.(ruleModelPanic); isRulePanic {
			res.modelPanic = rmp.val
			res.modelPanicWhere = rmp.where
			res.modelPanicStack = rmp.stack
			return true
		}
		res.sutPanic = pval
		res.sutPanicDesc = ds.actDesc
		res.sutPanicStack = stack
		return true
	}
	if obs == nil {
		res.modelPanic = "nil Observation returned from Invoke"
		res.modelPanicWhere = ds.actDesc + ".Invoke"
		return true
	}
	if ic, ok := obs.(indeterminateChecker); ok && ic.isIndeterminate() {
		res.prefixIndeterminate = true
		return true
	}
	var obsDesc string
	if pval, stack, ok := guardRecover(func() { obsDesc = obs.String() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = ds.actDesc + ".Observation.String"
		res.modelPanicStack = stack
		return true
	}
	stepDesc := formatStep(ds.actDesc, obsDesc)
	res.prefixLogs = append(res.prefixLogs, fmt.Sprintf("  %d. %s", len(res.prefixLogs)+1, stepDesc))

	var stepErr error
	if pval, stack, ok := guardRecover(func() { stepErr = obs.Step(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = stepDesc + ".Step"
		res.modelPanicStack = stack
		return true
	}
	if stepErr != nil {
		res.prefixSpecErr = stepErr
		res.prefixSpecName = ds.specName
		res.prefixStepDesc = stepDesc
		return true
	}
	if cfg.CheckInvariant != nil {
		var invErr error
		if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, *model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "CheckInvariant(prefix)"
			res.modelPanicStack = stack
			return true
		}
		if invErr != nil {
			res.prefixInvErr = invErr
			return true
		}
	}
	return false
}
