package stateful

import (
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
)

const (
	defaultWorkers          = 2
	defaultMaxParallelSteps = 6
	defaultParallelRetries  = 5
)

// ParallelConfig configures concurrent linearizability testing via RunParallel.
// It embeds Config[S, M] so the exact same Action/Observation specification drives
// both sequential Run and concurrent RunParallel.
//
// Parallel contracts:
//   - MaxSteps from embedded Config is ignored; use MaxPrefixSteps and MaxParallelSteps instead.
//   - Prefix actions run sequentially first and advance the reference model. Worker action
//     generators and Pre checks are evaluated against the post-prefix model snapshot (as a
//     generation hint), and steps with Pre == false are skipped before worker execution.
//   - Concurrent actions must be total operations (domain errors/empty results encoded inside
//     Observation rather than panicking when another worker races ahead).
//   - Action values are reused across ParallelRetries and must be immutable; Observation.Step
//     is invoked repeatedly across backtracking branches and must not mutate captured state.
//   - CheckInvariant (if set) runs after each prefix step and as a quiescent final-state check
//     on candidate linearizations; it must be pure/side-effect-free on the quiescent SUT.
//   - When UseSyncTest is true, CloseSUT must stop and join any background goroutines created
//     by the SUT before returning so the synctest.Test bubble exits cleanly.
type ParallelConfig[S any, M any] struct {
	Config[S, M]

	Workers           int               // Concurrent goroutines in parallel phase (default 2, min 2).
	MaxPrefixSteps    int               // Sequential prefix steps before parallel phase (0 = no prefix).
	MaxParallelSteps  int               // Max steps per worker in parallel phase (default 6).
	ParallelRetries   int               // Fresh-SUT executions per plan during exploration (default 5).
	ShrinkRetries     int               // Fresh-SUT executions per plan during shrink/replay (default max(ParallelRetries*4, 25)).
	CloneModel        func(M) M         // Required: deep-copies model state per search branch.
	EqualModel        func(a, b M) bool // Optional: enables linearizability failed-state cache.
	HashModel         func(M) uint64    // Optional: bucket hash paired with EqualModel.
	MaxLinearizeNodes int               // Optional: linearizability node cap (default 200_000).
	LinearizeTimeout  time.Duration     // Optional: wall-clock search timeout (default 5s).
	UseSyncTest       bool              // Run each attempt in a fresh Go 1.27 testing/synctest bubble.
}

type validatedParallelConfig[S any, M any] struct {
	vc               validatedConfig[S, M]
	workers          int
	maxPrefixSteps   int
	maxParallelSteps int
	retries          int
	shrinkRetries    int
}

func validateParallelConfig[S any, M any](cfg ParallelConfig[S, M]) validatedParallelConfig[S, M] {
	vc := validateConfig(cfg.Config)
	if cfg.CloneModel == nil {
		panic("stateful: ParallelConfig.CloneModel must not be nil")
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = defaultWorkers
	}
	if workers < 2 {
		panic(fmt.Sprintf("stateful: ParallelConfig.Workers (%d) must be >= 2", workers))
	}
	maxPrefix := cfg.MaxPrefixSteps
	if maxPrefix < 0 {
		panic(fmt.Sprintf("stateful: ParallelConfig.MaxPrefixSteps (%d) must be >= 0", maxPrefix))
	}
	maxPar := cfg.MaxParallelSteps
	if maxPar <= 0 {
		maxPar = defaultMaxParallelSteps
	}
	retries := cfg.ParallelRetries
	if retries <= 0 {
		retries = defaultParallelRetries
	}
	shrinkRetries := cfg.ShrinkRetries
	if shrinkRetries <= 0 {
		shrinkRetries = max(retries*4, 25)
	}
	return validatedParallelConfig[S, M]{
		vc:               vc,
		workers:          workers,
		maxPrefixSteps:   maxPrefix,
		maxParallelSteps: maxPar,
		retries:          retries,
		shrinkRetries:    shrinkRetries,
	}
}

type parallelAttempt[M any] struct {
	prefixLogs      []string
	ops             []linearize.Op[M]
	prefixModel     M
	linRes          linearize.Result[M]
	linChecked      bool
	prefixSpecErr   error
	prefixSpecName  string
	prefixStepDesc  string
	initInvErr      error
	prefixInvErr    error
	sutPanic        any
	sutPanicStack   string
	sutPanicDesc    string
	workerGoexit    bool
	bubbleDeadlock  string
	closePanic      any
	modelPanic      any
	modelPanicWhere string
	modelPanicStack string
}

// RunParallel executes concurrent linearizability testing using the same Action/Observation
// specification as sequential Run.
//
// Because concurrent interleavings are non-deterministic, RunParallel disables the out-of-tree
// local failure cache by default (prepend WithNoCache; callers may override via opts).
func RunParallel[S any, M any](t *testing.T, cfg ParallelConfig[S, M], opts ...homun.Option) {
	t.Helper()
	var unknowns atomic.Int64
	prop := parallelProperty(t, cfg, &unknowns)
	allOpts := make([]homun.Option, 0, len(opts)+1)
	allOpts = append(allOpts, homun.WithNoCache())
	allOpts = append(allOpts, opts...)
	homun.Check(t, prop, allOpts...)
	if n := unknowns.Load(); n > 0 {
		t.Logf("homun: RunParallel encountered %d Unknown linearizability check(s) (budget/timeout/incomplete); consider setting EqualModel or increasing MaxLinearizeNodes", n)
	}
}

// ParallelProperty builds a homun property function for concurrent linearizability testing
// without testing/synctest (suitable for homun.Run, homun.Fuzz, or homun.Replay).
// When UseSyncTest is true, use ParallelPropertyWithT(t, cfg) or RunParallel(t, cfg, opts...).
func ParallelProperty[S any, M any](cfg ParallelConfig[S, M]) func(t *homun.T) {
	if cfg.UseSyncTest {
		panic("stateful.ParallelProperty: UseSyncTest requires ParallelPropertyWithT(t, cfg) or RunParallel(t, cfg, ...)")
	}
	return parallelProperty(nil, cfg, nil)
}

// ParallelPropertyWithT builds a homun property function bound to outerT so UseSyncTest
// properties can also be passed directly to homun.Replay(t, rep, stateful.ParallelPropertyWithT(t, cfg)).
func ParallelPropertyWithT[S any, M any](outerT *testing.T, cfg ParallelConfig[S, M]) func(t *homun.T) {
	return parallelProperty(outerT, cfg, nil)
}

func parallelProperty[S any, M any](outerT *testing.T, cfg ParallelConfig[S, M], unknowns *atomic.Int64) func(t *homun.T) {
	vpc := validateParallelConfig(cfg)
	if cfg.UseSyncTest && outerT == nil {
		panic("stateful: ParallelConfig.UseSyncTest requires a non-nil *testing.T")
	}

	return func(t *homun.T) {
		targetRetries := vpc.retries
		if t.Replaying() {
			targetRetries = vpc.shrinkRetries
		}

		// Attempt 0: execute prefix live while drawing prefix steps from the Choice-Tape
		// so state-aware Gen(m) and worker Pre(m) observe the true post-prefix model state.
		var (
			prefixPlan  []drawnStep[S, M]
			workerPlans [][]drawnStep[S, M]
			attempt0    parallelAttempt[M]
			ctrlSignal  any
		)

		runAttempt0 := func(inSyncTest bool) {
			var (
				sut      S
				sutReady bool
			)
			defer func() {
				if sutReady && cfg.CloseSUT != nil {
					if pval, _, ok := guardRecover(func() { cfg.CloseSUT(sut) }); ok {
						attempt0.closePanic = pval
					}
				}
			}()
			defer func() {
				if r := recover(); r != nil {
					if tape.IsControlSignal(r) {
						ctrlSignal = r
						return
					}
					if isBubbleDeadlock(r) {
						attempt0.bubbleDeadlock = fmt.Sprint(r)
						return
					}
					attempt0.sutPanic = r
					attempt0.sutPanicDesc = "synctest.Test"
					attempt0.sutPanicStack = trimStack(string(debug.Stack()))
				}
			}()

			if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
				attempt0.sutPanic = pval
				attempt0.sutPanicDesc = "Config.NewSUT"
				attempt0.sutPanicStack = stack
				return
			}
			sutReady = true

			var model M
			if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
				attempt0.modelPanic = pval
				attempt0.modelPanicWhere = "Config.NewModel"
				attempt0.modelPanicStack = stack
				return
			}

			if cfg.CheckInvariant != nil {
				var invErr error
				if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, model) }); ok {
					attempt0.modelPanic = pval
					attempt0.modelPanicWhere = "CheckInvariant(init)"
					attempt0.modelPanicStack = stack
					return
				}
				if invErr != nil {
					attempt0.initInvErr = invErr
					return
				}
			}

			// Draw & execute sequential prefix live, advancing `model` step-by-step.
			if vpc.maxPrefixSteps > 0 {
				var prefixAborted bool
				t.Repeat(0, vpc.maxPrefixSteps, func(s *homun.Source, _ int) bool {
					ds := drawStep(t, s, cfg.Config, vpc.vc, model)
					if !ds.preOK {
						return true
					}
					prefixPlan = append(prefixPlan, ds)
					if stop := execPrefixStep(cfg, sut, &model, ds, &attempt0); stop {
						prefixAborted = true
						return false
					}
					return true
				})
				if prefixAborted {
					return
				}
			}

			attempt0.prefixModel = model

			// Draw worker plans using the TRUE post-prefix model snapshot, filtering Pre == false!
			workerPlans = make([][]drawnStep[S, M], vpc.workers)
			for w := range vpc.workers {
				t.Repeat(0, vpc.maxParallelSteps, func(s *homun.Source, _ int) bool {
					ds := drawStep(t, s, cfg.Config, vpc.vc, model)
					if !ds.preOK {
						return true
					}
					workerPlans[w] = append(workerPlans[w], ds)
					return true
				})
			}

			// Execute attempt 0's parallel phase directly on `sut`.
			runWorkersAndCheck(cfg, sut, model, workerPlans, inSyncTest, &attempt0)
		}

		if cfg.UseSyncTest {
			synctest.Test(outerT, func(_ *testing.T) {
				runAttempt0(true)
			})
		} else {
			runAttempt0(false)
		}
		if ctrlSignal != nil {
			panic(ctrlSignal)
		}

		allUnknown := true
		handleAttempt := func(attemptIdx int, res *parallelAttempt[M]) {
			// Finish linearize.Check outside synctest bubble (real wall-clock timeout) when deferred.
			if !res.linChecked &&
				res.bubbleDeadlock == "" &&
				res.modelPanic == nil &&
				res.sutPanic == nil &&
				!res.workerGoexit &&
				res.closePanic == nil &&
				res.initInvErr == nil &&
				res.prefixSpecErr == nil &&
				res.prefixInvErr == nil {
				res.linRes = linearize.Check(res.ops, linearize.Config[M]{
					InitModel:  res.prefixModel,
					CloneModel: cfg.CloneModel,
					EqualModel: cfg.EqualModel,
					HashModel:  cfg.HashModel,
					MaxNodes:   cfg.MaxLinearizeNodes,
					Timeout:    cfg.LinearizeTimeout,
				})
				res.linChecked = true
			}

			closeSuffix := ""
			if res.closePanic != nil {
				closeSuffix = fmt.Sprintf("\nCloseSUT panic: %v", res.closePanic)
			}

			if res.bubbleDeadlock != "" {
				t.FailureID("stateful:parallel:deadlock")
				t.Fatalf("stateful parallel deadlock in synctest bubble: %s\nprefix:\n%s\ntimeline:\n%s%s",
					res.bubbleDeadlock, formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.modelPanic != nil {
				t.FailureID("stateful:parallel:model_panic")
				t.Fatalf("stateful parallel model/harness panic in %s: %v\n%s%s",
					res.modelPanicWhere, res.modelPanic, res.modelPanicStack, closeSuffix)
			}
			if res.workerGoexit {
				t.FailureID("stateful:parallel:worker_goexit")
				t.Fatalf("stateful parallel worker exited via runtime.Goexit\nprefix:\n%s\ntimeline:\n%s%s",
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.sutPanic != nil {
				t.FailureID("stateful:parallel:sut_panic")
				t.Fatalf("stateful parallel SUT panic in %s: %v\n%s\nprefix:\n%s\ntimeline:\n%s%s",
					res.sutPanicDesc, res.sutPanic, res.sutPanicStack,
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.initInvErr != nil {
				t.FailureID("stateful:parallel:invariant:init")
				t.Fatalf("stateful parallel initial invariant violation: %v%s", res.initInvErr, closeSuffix)
			}
			if res.prefixSpecErr != nil {
				t.FailureID(fmt.Sprintf("stateful:parallel:prefix_spec:%s", res.prefixSpecName))
				t.Fatalf("stateful parallel prefix spec violation (%s): %v\nprefix:\n%s%s",
					res.prefixStepDesc, res.prefixSpecErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			if res.prefixInvErr != nil {
				t.FailureID("stateful:parallel:prefix_invariant")
				t.Fatalf("stateful parallel prefix invariant violation: %v\nprefix:\n%s%s",
					res.prefixInvErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			if res.closePanic != nil {
				t.FailureID("stateful:parallel:close_panic")
				t.Fatalf("stateful parallel CloseSUT panic: %v\nprefix:\n%s\ntimeline:\n%s",
					res.closePanic, formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops))
			}
			if res.linRes.ModelPanic != nil {
				t.FailureID("stateful:parallel:model_panic")
				t.Fatalf("stateful parallel model panic during linearizability check (op %d): %v\ntimeline:\n%s",
					res.linRes.ModelPanicOp, res.linRes.ModelPanic, linearize.FormatTimeline(res.ops))
			}

			switch res.linRes.Verdict {
			case linearize.NonLinearizable:
				allUnknown = false
				t.FailureID("stateful:parallel:non_linearizable")
				t.Fatalf("stateful parallel non-linearizable execution (attempt %d/%d, nodes=%d): %s\nprefix:\n%s\ntimeline:\n%s",
					attemptIdx+1, targetRetries, res.linRes.Nodes, res.linRes.Reason,
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops))
			case linearize.Unknown:
				if unknowns != nil {
					unknowns.Add(1)
				}
				t.Label("parallel:unknown")
			case linearize.Linearizable:
				allUnknown = false
			}
		}

		handleAttempt(0, &attempt0)

		// Check if there are any parallel operations worth retrying for alternate interleavings.
		activeWorkers := 0
		for _, wp := range workerPlans {
			if len(wp) > 0 {
				activeWorkers++
			}
		}
		if activeWorkers >= 2 {
			for attempt := 1; attempt < targetRetries; attempt++ {
				var res parallelAttempt[M]
				if cfg.UseSyncTest {
					synctest.Test(outerT, func(_ *testing.T) {
						res = runParallelReplayAttempt(cfg, prefixPlan, workerPlans, true)
					})
				} else {
					res = runParallelReplayAttempt(cfg, prefixPlan, workerPlans, false)
				}
				handleAttempt(attempt, &res)
			}
		}

		// Never count an all-Unknown plan as a passing check!
		if allUnknown {
			t.Assume(false)
		}
	}
}

func runParallelReplayAttempt[S any, M any](
	cfg ParallelConfig[S, M],
	prefixPlan []drawnStep[S, M],
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
) (res parallelAttempt[M]) {
	var (
		sut      S
		sutReady bool
	)
	defer func() {
		if sutReady && cfg.CloseSUT != nil {
			if pval, _, ok := guardRecover(func() { cfg.CloseSUT(sut) }); ok {
				res.closePanic = pval
			}
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			if isBubbleDeadlock(r) {
				res.bubbleDeadlock = fmt.Sprint(r)
				return
			}
			res.sutPanic = r
			res.sutPanicDesc = "synctest.Test"
			res.sutPanicStack = trimStack(string(debug.Stack()))
		}
	}()

	if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
		res.sutPanic = pval
		res.sutPanicDesc = "Config.NewSUT"
		res.sutPanicStack = stack
		return res
	}
	sutReady = true

	var model M
	if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = "Config.NewModel"
		res.modelPanicStack = stack
		return res
	}

	if cfg.CheckInvariant != nil {
		var invErr error
		if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "CheckInvariant(init)"
			res.modelPanicStack = stack
			return res
		}
		if invErr != nil {
			res.initInvErr = invErr
			return res
		}
	}

	for _, ds := range prefixPlan {
		var preOK bool
		if pval, stack, ok := guardRecover(func() { preOK = ds.act.Pre(model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = ds.actDesc + ".Pre"
			res.modelPanicStack = stack
			return res
		}
		if !preOK {
			continue
		}
		if stop := execPrefixStep(cfg, sut, &model, ds, &res); stop {
			return res
		}
	}

	res.prefixModel = model
	runWorkersAndCheck(cfg, sut, model, workerPlans, inSyncTest, &res)
	return res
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

// stepBarrier aligns active workers participating in step k to maximize concurrent overlap,
// while releasing immediately on cancelCh if any worker aborts early (zero deadlock risk).
type stepBarrier struct {
	rem     atomic.Int64
	release chan struct{}
}

func newStepBarrier(n int) *stepBarrier {
	b := &stepBarrier{release: make(chan struct{})}
	b.rem.Store(int64(n))
	return b
}

func (b *stepBarrier) wait(cancelCh <-chan struct{}) {
	if b.rem.Add(-1) == 0 {
		close(b.release)
		return
	}
	select {
	case <-b.release:
	case <-cancelCh:
	}
}

func runWorkersAndCheck[S any, M any](
	cfg ParallelConfig[S, M],
	sut S,
	prefixModel M,
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
	res *parallelAttempt[M],
) {
	workers := len(workerPlans)
	workerOps := make([][]linearize.Op[M], workers)

	// Build per-step barriers so fast concurrent operations align and actually overlap in time.
	maxSteps := 0
	for _, wp := range workerPlans {
		if len(wp) > maxSteps {
			maxSteps = len(wp)
		}
	}
	barriers := make([]*stepBarrier, maxSteps)
	for stepIdx := range maxSteps {
		participants := 0
		for _, wp := range workerPlans {
			if len(wp) > stepIdx {
				participants++
			}
		}
		if participants >= 2 {
			barriers[stepIdx] = newStepBarrier(participants)
		}
	}

	var (
		seq        atomic.Int64
		wg         sync.WaitGroup
		mu         sync.Mutex
		cancelOnce sync.Once
		cancelCh   = make(chan struct{})
	)
	cancelBarriers := func() {
		cancelOnce.Do(func() { close(cancelCh) })
	}

	for w := range workers {
		plan := workerPlans[w]
		if len(plan) == 0 {
			continue
		}
		wg.Add(1)
		go func(workerID int, steps []drawnStep[S, M]) {
			localOps := make([]linearize.Op[M], 0, len(steps))
			finished := false
			inFlight := false
			var (
				inFlightSeq  int64
				inFlightDesc string
			)

			// Top-level defer ALWAYS publishes completed ops, releases barriers, and catches
			// unexpected worker runtime.Goexit() so no history is silently lost.
			defer func() {
				if !finished {
					cancelBarriers()
					if inFlight {
						localOps = append(localOps, linearize.Op[M]{
							Worker:     workerID,
							CallSeq:    inFlightSeq,
							Incomplete: true,
							Desc:       inFlightDesc,
						})
					}
					mu.Lock()
					if res.sutPanic == nil && res.modelPanic == nil {
						res.workerGoexit = true
					}
					mu.Unlock()
				}
				workerOps[workerID] = localOps
				wg.Done()
			}()

			for stepIdx, ds := range steps {
				if b := barriers[stepIdx]; b != nil {
					b.wait(cancelCh)
				}

				callSeq := seq.Add(1)
				inFlight = true
				inFlightSeq = callSeq
				inFlightDesc = ds.actDesc

				var obs Observation[M]
				if pval, stack, ok := guardRecover(func() { obs = ds.act.Invoke(sut) }); ok {
					inFlight = false
					localOps = append(localOps, linearize.Op[M]{
						Worker:     workerID,
						CallSeq:    callSeq,
						Incomplete: true,
						Desc:       ds.actDesc,
					})
					cancelBarriers()
					mu.Lock()
					if res.sutPanic == nil {
						res.sutPanic = pval
						res.sutPanicDesc = ds.actDesc
						res.sutPanicStack = stack
					}
					mu.Unlock()
					finished = true
					return
				}
				retSeq := seq.Add(1)
				inFlight = false

				if obs == nil {
					cancelBarriers()
					mu.Lock()
					if res.modelPanic == nil {
						res.modelPanic = "nil Observation returned from Invoke"
						res.modelPanicWhere = ds.actDesc + ".Invoke"
					}
					mu.Unlock()
					finished = true
					return
				}

				var obsDesc string
				if pval, stack, ok := guardRecover(func() { obsDesc = obs.String() }); ok {
					cancelBarriers()
					mu.Lock()
					if res.modelPanic == nil {
						res.modelPanic = pval
						res.modelPanicWhere = ds.actDesc + ".Observation.String"
						res.modelPanicStack = stack
					}
					mu.Unlock()
					finished = true
					return
				}

				localOps = append(localOps, linearize.Op[M]{
					Worker:    workerID,
					CallSeq:   callSeq,
					ReturnSeq: retSeq,
					Desc:      formatStep(ds.actDesc, obsDesc),
					Step:      obs.Step,
				})
			}
			finished = true
		}(w, plan)
	}

	wg.Wait()

	totalOps := 0
	for _, wo := range workerOps {
		totalOps += len(wo)
	}
	allOps := make([]linearize.Op[M], 0, totalOps)
	for _, wo := range workerOps {
		for _, op := range wo {
			op.ID = len(allOps)
			allOps = append(allOps, op)
		}
	}
	res.ops = allOps

	if res.sutPanic != nil || res.modelPanic != nil || res.workerGoexit {
		return
	}

	if cfg.CheckInvariant != nil || !inSyncTest {
		linCfg := linearize.Config[M]{
			InitModel:  prefixModel,
			CloneModel: cfg.CloneModel,
			EqualModel: cfg.EqualModel,
			HashModel:  cfg.HashModel,
			MaxNodes:   cfg.MaxLinearizeNodes,
			Timeout:    cfg.LinearizeTimeout,
		}
		if inSyncTest {
			linCfg.Timeout = -1
		}
		if cfg.CheckInvariant != nil {
			linCfg.FinalCheck = func(finalM M) error {
				return cfg.CheckInvariant(sut, finalM)
			}
		}
		res.linRes = linearize.Check(res.ops, linCfg)
		res.linChecked = true
	}
}

func isBubbleDeadlock(r any) bool {
	return strings.Contains(fmt.Sprint(r), "deadlock")
}

func guardRecover(fn func()) (panicVal any, trimmedStack string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
			trimmedStack = trimStack(string(debug.Stack()))
		}
	}()
	fn()
	return nil, "", false
}

func trimStack(raw string) string {
	stack := tape.TrimPanicStack(raw)
	lines := strings.Split(stack, "\n")
	if len(lines) > 8 {
		lines = lines[:8]
	}
	return strings.Join(lines, "\n")
}

func formatPrefixLogs(logs []string) string {
	if len(logs) == 0 {
		return "  (none)"
	}
	return strings.Join(logs, "\n")
}
