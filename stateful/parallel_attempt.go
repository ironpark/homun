package stateful

import (
	"fmt"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

// runInSyncTestBubble runs fn inside a Go 1.27 testing/synctest bubble while recovering
// bubble deadlock panics (which synctest raises on the CALLING goroutine outside fn) and
// snapshotting active worker state so deadlock reports include the full in-flight timeline.
func runInSyncTestBubble[M any](
	outerT *testing.T,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
	fn func(),
) {
	defer func() {
		if r := recover(); r != nil {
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
	synctest.Test(outerT, func(_ *testing.T) {
		fn()
	})
}

type hookRunOutcome struct {
	panicVal any
	goexit   bool
}

func runHookAsync(fn func()) <-chan hookRunOutcome {
	done := make(chan hookRunOutcome, 1)
	go func() {
		completed := false
		defer func() {
			if !completed {
				done <- hookRunOutcome{goexit: true}
			}
		}()
		if pval, _, ok := guardRecover(fn); ok {
			completed = true
			done <- hookRunOutcome{panicVal: pval}
			return
		}
		completed = true
		done <- hookRunOutcome{}
	}()
	return done
}

// closeSUTSafe closes sut. In non-synctest mode with AttemptTimeout > 0, CloseSUT is always
// bounded on a separate goroutine so a lock-contending CloseSUT (whether workers timed out or
// leaked a mutex before returning) cannot hang `go test`. Goexit inside CloseSUT is also
// detected immediately instead of blocking until AttemptTimeout.
func closeSUTSafe[S any, M any](closeFn func(S), sut S, inSyncTest, timedOut bool, attemptTimeout time.Duration, res *parallelAttempt[M]) {
	if closeFn == nil || res.skipClose {
		return
	}
	if inSyncTest || attemptTimeout <= 0 {
		if pval, _, ok := guardRecover(func() { closeFn(sut) }); ok {
			res.closePanic = pval
		}
		return
	}

	grace := attemptTimeout
	if timedOut && grace > maxCloseGraceTimeout {
		grace = maxCloseGraceTimeout
	}
	done := runHookAsync(func() { closeFn(sut) })
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case out := <-done:
		if out.goexit {
			res.closeGoexit = true
		} else if out.panicVal != nil {
			res.closePanic = out.panicVal
		}
	case <-timer.C:
		res.closeBlocked = true
	}
}

func runParallelReplayAttempt[S any, M any](
	cfg ParallelConfig[S, M],
	vc validatedConfig[S, M],
	attemptTimeout time.Duration,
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
			closeSUTSafe(cfg.CloseSUT, sut, inSyncTest, res.workerTimeout != "", attemptTimeout, res)
		}
	}()
	defer func() {
		if r := recover(); r != nil {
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

	if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
		res.sutPanic = pval
		res.sutPanicDesc = "Config.NewSUT"
		res.sutPanicStack = stack
		return
	}
	sutReady = true

	var model M
	if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = "Config.NewModel"
		res.modelPanicStack = stack
		return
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
