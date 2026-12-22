// Package stateful provides sequential model-based testing (Run) and concurrent
// linearizability verification (RunParallel) built on top of homun's unified Choice-Tape engine.
//
// Write Call/Step rules once with Rule, StaticRule, or BundleRule (using Bundle[T] for dynamic
// handle lifecycles and optional IndeterminateResult / ObserveIndeterminate for ambiguous RPC
// timeouts), and run them both sequentially and concurrently with Go 1.27 testing/synctest
// virtual time, unified shortlex shrinking, strict Replay, HTML timelines, and native Go Fuzzing.
package stateful

import (
	"fmt"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

const defaultMaxSteps = 50

// Observation holds an immutable snapshot of a single SUT call result together with
// its reference-model transition and post-condition check.
//
// Contract:
//   - Observation must be immutable; slices, maps, or pointers returned by the SUT must
//     be copied at Invoke time.
//   - Step must mutate ONLY the provided *M and must never touch the SUT.
//   - Domain errors returned by the SUT belong inside the Observation value; Step returns
//     a non-nil error ONLY when the observed result violates the reference specification.
//   - If Step returns an error, the caller discards the modified model copy.
type Observation[M any] interface {
	fmt.Stringer
	Step(m *M) error
}

type indeterminateChecker interface {
	isIndeterminate() bool
}

type errorObserver interface {
	observedError() error
}

type funcObservation[M any] struct {
	desc          string
	step          func(m *M) error
	indeterminate bool
	callErr       error
}

func (o funcObservation[M]) String() string        { return o.desc }
func (o funcObservation[M]) isIndeterminate() bool { return o.indeterminate }
func (o funcObservation[M]) observedError() error  { return o.callErr }

func (o funcObservation[M]) Step(m *M) error {
	if o.step == nil {
		return nil
	}
	return o.step(m)
}

// Observe creates a lightweight Observation[M] from a description and model transition function,
// keeping hand-written stateful tests to a single type per action.
func Observe[M any](desc string, step func(m *M) error) Observation[M] {
	return funcObservation[M]{desc: desc, step: step}
}

// ObserveErr creates an Observation[M] that also records callErr returned by the SUT call
// (which may be nil). When callErr != nil and Config.CheckOnError is set, stateful.Run
// invokes Config.CheckOnError immediately after step succeeds to verify error-atomicity
// / rollback guarantees.
func ObserveErr[M any](desc string, callErr error, step func(m *M) error) Observation[M] {
	return funcObservation[M]{desc: desc, step: step, callErr: callErr}
}

func observedCallError[M any](obs Observation[M]) error {
	if eo, ok := obs.(errorObserver); ok {
		return eo.observedError()
	}
	return nil
}

// ObserveIndeterminate creates an Observation[M] for an operation whose outcome is ambiguous
// (e.g., an RPC timeout or dropped response): during parallel linearizability verification
// (RunParallel), the operation may EITHER take effect via step at some point after its
// invocation OR not take effect at all.
//
// step must be non-nil (panics otherwise). In sequential stateful.Run and RunParallel's
// sequential prefix, encountering an indeterminate observation discards the iteration via
// Assume(false) rather than producing a false spec violation.
func ObserveIndeterminate[M any](desc string, step func(m *M) error) Observation[M] {
	if step == nil {
		panic("stateful.ObserveIndeterminate: step function must not be nil")
	}
	return funcObservation[M]{desc: desc, step: step, indeterminate: true}
}

// AlwaysPre can be embedded in an Action struct to provide a default `Pre(M) bool { return true }`.
type AlwaysPre[M any] struct{}

// Pre always returns true.
func (AlwaysPre[M]) Pre(M) bool { return true }

// Action represents a single command executed against a System Under Test (SUT).
//
// Separating Invoke(sut) from Observation.Step(&model) allows the same Action specification
// to drive both sequential stateful.Run and concurrent stateful.RunParallel linearizability verification.
type Action[S any, M any] interface {
	fmt.Stringer
	Pre(m M) bool
	Invoke(sut S) Observation[M]
}

// ActionSpec registers a fixed action kind in Config.Actions.
//
// Selecting action kinds from a fixed slice keeps action-kind choice indices stable
// across deletions during Choice-Tape shrinking (when argument generators have compatible
// choice layouts). Weight defaults to 1 if 0; negative weights panic.
type ActionSpec[S any, M any] struct {
	Name    string
	Weight  int
	Gen     func(m M) homun.Gen[Action[S, M]]
	seqOnly bool
}

// Spec constructs an ActionSpec for a concrete action type A implementing Action[S, M],
// eliminating Go's generic invariance boilerplate when wrapping Gen[A] as Gen[Action[S, M]].
func Spec[S any, M any, A Action[S, M]](name string, weight int, fn func(m M) homun.Gen[A]) ActionSpec[S, M] {
	if fn == nil {
		panic(fmt.Sprintf("stateful.Spec(%q): generator function must not be nil", name))
	}
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen: func(m M) homun.Gen[Action[S, M]] {
			return fn(m).Map(func(a A) Action[S, M] {
				return a
			})
		},
	}
}

// StaticSpec constructs an ActionSpec whose argument generator does not depend on model state.
func StaticSpec[S any, M any, A Action[S, M]](name string, weight int, g homun.Gen[A]) ActionSpec[S, M] {
	if g.IsZero() {
		panic(fmt.Sprintf("stateful.StaticSpec(%q): generator must not be zero-value Gen", name))
	}
	wrapped := g.Map(func(a A) Action[S, M] {
		return a
	})
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen:    func(M) homun.Gen[Action[S, M]] { return wrapped },
	}
}

// LivenessSpec specifies an eventual-progress / liveness property verified during
// sequential stateful execution (stateful.Run / stateful.Property).
//
// Anti-shrinking-cheat semantics:
//   - When WithinSteps > 0, once When(sut, m) becomes true (or immediately if When == nil)
//     while Hold(sut, m) is false, a pending obligation is armed at the current executed step
//     count. Skipped steps (Pre == false) do not advance the step counter. The obligation
//     fails with FailureID("stateful:liveness:" + Name) only when
//     execCount - startExecCount >= WithinSteps while Hold remains false. If the run ends
//     before WithinSteps executed steps elapse, t.Label("liveness:inconclusive:" + Name) is
//     emitted instead of failing, preventing shrinking from truncating traces into vacuous
//     liveness failures.
//   - When WithinSteps == 0, Config.Final must be non-nil; the obligation is checked strictly
//     after Config.Final completes. If still armed and Hold(sut, m) is false, it fails with
//     FailureID("stateful:liveness:" + Name).
//   - Not supported in ParallelConfig (panics).
type LivenessSpec[S any, M any] struct {
	Name          string
	WithinSteps   int                   // >0: executed steps after trigger; 0: must hold after Config.Final
	ResetOnCancel bool                  // if true, clear pending obligation when When turns false
	When          func(sut S, m M) bool // nil = always armed
	Hold          func(sut S, m M) bool // required goal predicate
}

// Config configures sequential stateful testing via Run / Property.
type Config[S any, M any] struct {
	MaxSteps int // Maximum generated action steps per run (default 50).
	// Init is an optional unified initializer alternative to NewSUT + NewModel.
	// It receives the iteration's *homun.T so initial configuration, keys, or temp dirs
	// can be drawn once and shared between SUT and reference model.
	// Mutually exclusive with NewSUT and NewModel (panics if mixed or if neither is set).
	Init     func(t *homun.T) (S, M)
	NewSUT   func() S // Constructs a fresh isolated SUT per iteration (required unless Init is set).
	CloseSUT func(S)  // Optional: cleans up SUT resources in t.Cleanup (mutually exclusive with CloseSUTErr).
	// CloseSUTErr is an optional teardown hook (mutually exclusive with CloseSUT) that
	// cleans up SUT resources and may return a teardown invariant error.
	// If the returned error carries a homun.WithFailureID tag, that FailureID is propagated;
	// otherwise sequential Run uses "stateful:close_sut" and RunParallel uses
	// "stateful:parallel:close_sut".
	// Under sequential stateful.Run, non-panic teardown errors after a discarded run
	// (Assume(false) / ObserveIndeterminate) follow homun's discard contract (unlike
	// RunParallel, which reports CloseSUTErr failures even after an indeterminate prefix).
	CloseSUTErr    func(S) error
	NewModel       func() M               // Constructs a fresh initial reference model (required unless Init is set).
	Actions        []ActionSpec[S, M]     // Required: fixed list of action specifications.
	CheckInvariant func(sut S, m M) error // Optional: global invariant checked initially and after each step.
	// CheckOnError is an optional invariant hook invoked immediately after any executed step
	// whose SUT call returned a non-nil error (via RuleErr, StaticRuleErr, NoArgRuleErr,
	// single-error Rule/StaticRule/NoArgRule/BundleRule returning error, or ObserveErr) and
	// whose model Step accepted the error as valid.
	//
	// Use CheckOnError to assert error-atomicity / rollback guarantees (e.g., that a failed
	// operation or chaos-injected error left zero partial state mutations in sut relative to m).
	// Runs before CheckInvariant so rollback violations receive a distinct FailureID
	// ("stateful:error_atomicity:<action>", unless the returned error carries homun.WithFailureID).
	// Fused SeqRule/StaticSeqRule callbacks do not surface domain callErr to CheckOnError.
	// Not supported in ParallelConfig (panics).
	CheckOnError func(sut S, m M, action string, callErr error) error
	// HashModel optionally hashes the reference model state M (e.g., via stateful.ModelHasher).
	// When set and homun.WithCoverageGuided() is active, stateful.Property feeds initial and
	// per-step state hashes into t.ObserveNovelty("stateful:state", ...) to steer exploration
	// toward previously unseen reachable model states. Ignored when coverage guidance is off.
	// In ParallelConfig (which embeds Config), ParallelConfig.HashModel takes precedence if set;
	// otherwise Config.HashModel is reused automatically for linearizability state memoization.
	HashModel func(m M) uint64
	// Liveness registers bounded or post-Final liveness obligations checked initially (step 0)
	// and after each executed step (never skipped Pre == false steps).
	// Not supported in ParallelConfig (panics).
	Liveness []LivenessSpec[S, M]
	// AfterStep is an optional hook called after the initial invariant check and after each
	// executed step (skipped steps with Pre == false do not invoke AfterStep).
	// Use it for t.Target / t.TargetNamed / t.Classify / t.Cover observations.
	// In RunParallel, AfterStep runs during Attempt 0's sequential prefix only (never concurrently).
	AfterStep func(t *homun.T, sut S, m M)
	// Final is an optional hook invoked ONCE after all generated sequential steps complete
	// (including empty 0-step plans), before CloseSUT, drawing zero choices.
	// Ideal for settling a DST network and calling history.Check(t, finalCheck) or exhaustive
	// disk.CrashStates verification without paying O(steps * DFS) per step.
	// Not supported in ParallelConfig (panics; use ParallelConfig.FinalSnapshot instead).
	Final func(t *homun.T, sut S, m M)
	// UseSyncTest runs each sequential iteration inside a Go 1.27 testing/synctest virtual-time
	// bubble via homun.SyncTest. CloseSUT must stop and join all background goroutines created by
	// the SUT before returning so the bubble exits cleanly. Requires *testing.T (stateful.Run,
	// homun.Check, homun.Fuzz, or homun.Replay; fails with a panic inside homun.Run).
	UseSyncTest bool
}

type validatedConfig[S any, M any] struct {
	maxSteps int
	weights  []int
	names    []string
}

func validateConfig[S any, M any](cfg Config[S, M]) validatedConfig[S, M] {
	if cfg.Init != nil {
		if cfg.NewSUT != nil || cfg.NewModel != nil {
			panic("stateful: Config.Init is mutually exclusive with Config.NewSUT and Config.NewModel")
		}
	} else {
		if cfg.NewSUT == nil {
			panic("stateful: Config.NewSUT must not be nil (or set Config.Init)")
		}
		if cfg.NewModel == nil {
			panic("stateful: Config.NewModel must not be nil (or set Config.Init)")
		}
	}
	if cfg.CloseSUT != nil && cfg.CloseSUTErr != nil {
		panic("stateful: Config.CloseSUT and Config.CloseSUTErr are mutually exclusive")
	}
	if len(cfg.Actions) == 0 {
		panic("stateful: Config.Actions must not be empty")
	}
	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}
	weights := make([]int, len(cfg.Actions))
	names := make([]string, len(cfg.Actions))
	for i, spec := range cfg.Actions {
		if spec.Gen == nil {
			panic(fmt.Sprintf("stateful: ActionSpec[%d] (%q) has nil Gen", i, spec.Name))
		}
		w := spec.Weight
		if w == 0 {
			w = 1
		}
		if w < 0 {
			panic(fmt.Sprintf("stateful: ActionSpec[%d] (%q) has negative weight %d", i, spec.Name, w))
		}
		weights[i] = w
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			name = fmt.Sprintf("action_%d", i)
		}
		names[i] = name
	}
	if len(cfg.Liveness) > 0 {
		seenLiveness := make(map[string]struct{}, len(cfg.Liveness))
		for i, ls := range cfg.Liveness {
			if strings.TrimSpace(ls.Name) == "" {
				panic(fmt.Sprintf("stateful: Config.Liveness[%d].Name must not be empty", i))
			}
			if _, dup := seenLiveness[ls.Name]; dup {
				panic(fmt.Sprintf("stateful: duplicate Config.Liveness name %q", ls.Name))
			}
			seenLiveness[ls.Name] = struct{}{}
			if ls.Hold == nil {
				panic(fmt.Sprintf("stateful: Config.Liveness[%d] (%q) has nil Hold", i, ls.Name))
			}
			if ls.WithinSteps < 0 {
				panic(fmt.Sprintf("stateful: Config.Liveness[%d] (%q) has negative WithinSteps %d", i, ls.Name, ls.WithinSteps))
			}
			if ls.WithinSteps > maxSteps {
				panic(fmt.Sprintf("stateful: Config.Liveness[%d] (%q) WithinSteps (%d) exceeds MaxSteps (%d)", i, ls.Name, ls.WithinSteps, maxSteps))
			}
			if ls.WithinSteps == 0 && cfg.Final == nil {
				panic(fmt.Sprintf("stateful: Config.Liveness[%d] (%q) with WithinSteps == 0 requires Config.Final", i, ls.Name))
			}
		}
	}
	return validatedConfig[S, M]{
		maxSteps: maxSteps,
		weights:  weights,
		names:    names,
	}
}

type drawnStep[S any, M any] struct {
	specIdx    int
	specName   string
	genChoices []uint64
	genSchema  uint64
	limits     tape.Limits
	act        Action[S, M]
	actDesc    string
	preOK      bool
}

// drawStep selects an action kind from the fixed spec slice, generates its arguments,
// snapshots its string description, and evaluates Pre(model) under the model-panic guard.
// When captureChoices is true, the raw choices consumed by spec.Gen(model) are saved so
// RunParallel retries can re-draw actions against each retry's fresh SUT/model.
func drawStep[S any, M any](
	t *homun.T,
	s *homun.Source,
	cfg Config[S, M],
	vc validatedConfig[S, M],
	model M,
	captureChoices bool,
) drawnStep[S, M] {
	idx := s.DrawWeighted(vc.weights)
	spec := cfg.Actions[idx]
	specName := vc.names[idx]

	var actGen homun.Gen[Action[S, M]]
	callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:Gen", specName), fmt.Sprintf("ActionSpec(%s).Gen", specName), func() {
		actGen = spec.Gen(model)
	})

	var ts *tape.Source
	if captureChoices && tape.UnwrapSource != nil {
		ts = tape.UnwrapSource(s)
	}
	startChoice := 0
	startSpan := 0
	if ts != nil {
		startChoice = ts.ChoiceLen()
		startSpan = ts.SpanLen()
	}

	var act Action[S, M]
	callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:Draw", specName), fmt.Sprintf("ActionSpec(%s).Draw", specName), func() {
		act = s.Draw(actGen)
	})
	if act == nil {
		t.FailureID(fmt.Sprintf("stateful:model_panic:%s:NilAction", specName))
		t.Fatalf("stateful: ActionSpec(%s).Gen returned nil Action", specName)
	}

	var genChoices []uint64
	var genSchema uint64
	var limits tape.Limits
	if ts != nil {
		genChoices = ts.RawValuesSince(startChoice)
		genSchema = ts.SubSchemaHash(startChoice, startSpan)
		limits = ts.Limits()
	}

	// Snapshot act.String() before Invoke so a panicking String() cannot mask a SUT panic.
	var actDesc string
	callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:String", specName), fmt.Sprintf("ActionSpec(%s).String", specName), func() {
		actDesc = act.String()
	})

	var preOK bool
	callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:Pre", specName), fmt.Sprintf("%s.Pre", actDesc), func() {
		preOK = act.Pre(model)
	})

	return drawnStep[S, M]{
		specIdx:    idx,
		specName:   specName,
		genChoices: genChoices,
		genSchema:  genSchema,
		limits:     limits,
		act:        act,
		actDesc:    actDesc,
		preOK:      preOK,
	}
}

// Property converts a stateful Config into a standard homun property function that can be
// passed to homun.Check, homun.Fuzz, or homun.Replay.
func Property[S any, M any](cfg Config[S, M]) func(t *homun.T) {
	vc := validateConfig(cfg)

	runBody := func(t *homun.T) {
		bodyCompleted := false
		bodyPanicked := false
		defer func() {
			if !bodyCompleted {
				bodyPanicked = true
			}
		}()

		var (
			sut   S
			model M
		)
		if cfg.Init != nil {
			sut, model = cfg.Init(t)
			registerCloseSUT(t, cfg, sut, &bodyPanicked)
			if t.Failed() {
				bodyCompleted = true
				return
			}
		} else {
			sut = cfg.NewSUT()
			registerCloseSUT(t, cfg, sut, &bodyPanicked)
			callModelGuard(t, "stateful:model_panic:NewModel", "Config.NewModel", func() {
				model = cfg.NewModel()
			})
		}

		type livenessState struct {
			armed          bool
			startExecCount int
		}
		var liveness []livenessState
		if len(cfg.Liveness) > 0 {
			liveness = make([]livenessState, len(cfg.Liveness))
		}
		evalLivenessWhen := func(spec LivenessSpec[S, M], where string) bool {
			if spec.When == nil {
				return true
			}
			var ok bool
			callModelGuard(t, "stateful:model_panic:Liveness:"+spec.Name, fmt.Sprintf("Liveness(%s).When(%s)", spec.Name, where), func() {
				ok = spec.When(sut, model)
			})
			return ok
		}
		evalLivenessHold := func(spec LivenessSpec[S, M], where string) bool {
			var ok bool
			callModelGuard(t, "stateful:model_panic:Liveness:"+spec.Name, fmt.Sprintf("Liveness(%s).Hold(%s)", spec.Name, where), func() {
				ok = spec.Hold(sut, model)
			})
			return ok
		}
		evalLivenessStep := func(step int, where string) {
			for i, spec := range cfg.Liveness {
				st := &liveness[i]
				if st.armed {
					if spec.ResetOnCancel && spec.When != nil && !evalLivenessWhen(spec, where) {
						st.armed = false
						continue
					}
					if evalLivenessHold(spec, where) {
						st.armed = false
						continue
					}
					if spec.WithinSteps > 0 && step-st.startExecCount >= spec.WithinSteps {
						t.FailureID("stateful:liveness:" + spec.Name)
						t.Fatalf("stateful liveness violation %q at step %d (%s): condition did not hold within %d executed steps (armed at step %d)",
							spec.Name, step, where, spec.WithinSteps, st.startExecCount)
					}
					continue
				}
				if !evalLivenessWhen(spec, where) {
					continue
				}
				if evalLivenessHold(spec, where) {
					continue
				}
				st.armed = true
				st.startExecCount = step
			}
		}

		if cfg.CheckInvariant != nil {
			checkInvariant(t, 0, "init", cfg.CheckInvariant, sut, model)
		}
		if t.CoverageGuided() && cfg.HashModel != nil {
			var initHash uint64
			callModelGuard(t, "stateful:model_panic:HashModel", "Config.HashModel(init)", func() {
				initHash = cfg.HashModel(model)
			})
			t.ObserveNovelty("stateful:state", initHash)
		}
		if len(cfg.Liveness) > 0 {
			evalLivenessStep(0, "init")
		}
		if cfg.AfterStep != nil {
			callModelGuard(t, "stateful:model_panic:AfterStep", "Config.AfterStep(init)", func() {
				cfg.AfterStep(t, sut, model)
			})
		}

		plannedSteps := 0
		execCount := 0
		prev1 := -1
		prev2 := -1
		executed := make([]bool, len(vc.names))
		var transitions []uint64
		var seenTransition map[uint64]struct{}
		t.Repeat(0, vc.maxSteps, func(s *homun.Source, _ int) bool {
			ds := drawStep(t, s, cfg, vc, model, false)
			plannedSteps++
			if !ds.preOK {
				// Skip inapplicable step instead of discarding the entire run;
				// Choice-Tape Pass 1 deletes skipped step spans cleanly.
				return true
			}

			// Execute SUT outside model-panic guard so SUT panics remain genuine SUT bugs,
			// while recording the pre-snapshotted action description if Invoke/execDirect panics
			// and attributing internal Rule CloneArgs panics to stateful:model_panic.
			var (
				stepDesc string
				obsDesc  string
				stepErr  error
				callErr  error
			)
			if direct, isDirect := ds.act.(seqDirectAction[S, M]); isDirect {
				var rulePanic *ruleModelPanic
				invoked := false
				func() {
					defer func() {
						if !invoked {
							if r := recover(); r != nil {
								if rmp, ok := r.(ruleModelPanic); ok {
									rulePanic = &rmp
									return
								}
								if !tape.IsControlSignal(r) {
									t.Logf("  %d. %s [PANIC]", execCount+1, ds.actDesc)
									if tape.RecordReplayStep != nil {
										tape.RecordReplayStep(t, tape.ReplayStep{
											Step:   execCount + 1,
											Action: ds.specName,
											Desc:   ds.actDesc,
											Obs:    "[PANIC]",
										})
									}
								}
								panic(r)
							}
							t.Logf("  %d. %s [PANIC]", execCount+1, ds.actDesc)
							if tape.RecordReplayStep != nil {
								tape.RecordReplayStep(t, tape.ReplayStep{
									Step:   execCount + 1,
									Action: ds.specName,
									Desc:   ds.actDesc,
									Obs:    "[PANIC]",
								})
							}
						}
					}()
					stepErr = direct.execDirect(sut, &model)
					invoked = true
				}()
				if rulePanic != nil {
					t.FailureID(fmt.Sprintf("stateful:model_panic:%s:%s", ds.specName, rulePanic.suffix))
					t.Fatalf("stateful model/harness panic in %s: %v\n%s", rulePanic.where, rulePanic.val, trimStack(rulePanic.stack))
				}

				execCount++
				executed[ds.specIdx] = true
				stepDesc = ds.actDesc
				t.Logf("  %d. %s", execCount, stepDesc)
			} else {
				var obs Observation[M]
				var rulePanic *ruleModelPanic
				invoked := false
				func() {
					defer func() {
						if !invoked {
							if r := recover(); r != nil {
								if rmp, ok := r.(ruleModelPanic); ok {
									rulePanic = &rmp
									return
								}
								if !tape.IsControlSignal(r) {
									t.Logf("  %d. %s [PANIC]", execCount+1, ds.actDesc)
									if tape.RecordReplayStep != nil {
										tape.RecordReplayStep(t, tape.ReplayStep{
											Step:   execCount + 1,
											Action: ds.specName,
											Desc:   ds.actDesc,
											Obs:    "[PANIC]",
										})
									}
								}
								panic(r)
							}
							t.Logf("  %d. %s [PANIC]", execCount+1, ds.actDesc)
							if tape.RecordReplayStep != nil {
								tape.RecordReplayStep(t, tape.ReplayStep{
									Step:   execCount + 1,
									Action: ds.specName,
									Desc:   ds.actDesc,
									Obs:    "[PANIC]",
								})
							}
						}
					}()
					obs = ds.act.Invoke(sut)
					invoked = true
				}()
				if rulePanic != nil {
					t.FailureID(fmt.Sprintf("stateful:model_panic:%s:%s", ds.specName, rulePanic.suffix))
					t.Fatalf("stateful model/harness panic in %s: %v\n%s", rulePanic.where, rulePanic.val, trimStack(rulePanic.stack))
				}

				if obs == nil {
					t.FailureID(fmt.Sprintf("stateful:model_panic:%s:NilObservation", ds.specName))
					t.Fatalf("stateful: %s.Invoke returned nil Observation", ds.actDesc)
				}
				if ic, ok := obs.(indeterminateChecker); ok && ic.isIndeterminate() {
					// Sequential execution cannot branch on ambiguous outcomes; discard cleanly.
					t.Assume(false)
				}
				callErr = observedCallError(obs)

				callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:ObsString", ds.specName), fmt.Sprintf("%s.Observation.String", ds.actDesc), func() {
					obsDesc = obs.String()
				})

				execCount++
				executed[ds.specIdx] = true
				stepDesc = formatStep(ds.actDesc, obsDesc)
				t.Logf("  %d. %s", execCount, stepDesc)

				callModelGuard(t, fmt.Sprintf("stateful:model_panic:%s:Step", ds.specName), fmt.Sprintf("%s.Step", stepDesc), func() {
					stepErr = obs.Step(&model)
				})
			}
			if tape.RecordReplayStep != nil {
				tape.RecordReplayStep(t, tape.ReplayStep{
					Step:   execCount,
					Action: ds.specName,
					Desc:   ds.actDesc,
					Obs:    obsDesc,
				})
			}
			if stepErr != nil {
				if id, ok := homun.FailureIDOf(stepErr); ok {
					t.FailureID(id)
				} else {
					t.FailureID(fmt.Sprintf("stateful:spec:%s", ds.specName))
				}
				t.Fatalf("stateful spec violation at step %d (%s): %v", execCount, stepDesc, stepErr)
			}

			if cfg.CheckOnError != nil && callErr != nil {
				var errAtom error
				callModelGuard(t, "stateful:model_panic:CheckOnError", fmt.Sprintf("CheckOnError(step %d: %s)", execCount, stepDesc), func() {
					errAtom = cfg.CheckOnError(sut, model, ds.specName, callErr)
				})
				if errAtom != nil {
					if id, ok := homun.FailureIDOf(errAtom); ok {
						t.FailureID(id)
					} else {
						t.FailureID("stateful:error_atomicity:" + ds.specName)
					}
					t.Fatalf("stateful error-atomicity violation at step %d (%s, callErr=%v): %v", execCount, stepDesc, callErr, errAtom)
				}
			}

			if cfg.CheckInvariant != nil {
				checkInvariant(t, execCount, stepDesc, cfg.CheckInvariant, sut, model)
			}
			if prev1 >= 0 && len(transitions) < 1024 {
				trKey := (uint64(uint32(prev1)) << 32) | uint64(uint32(ds.specIdx))
				if seenTransition == nil {
					seenTransition = make(map[uint64]struct{})
				}
				if _, exists := seenTransition[trKey]; !exists {
					seenTransition[trKey] = struct{}{}
					transitions = append(transitions, trKey)
				}
			}
			if t.CoverageGuided() {
				if prev1 >= 0 {
					t.ObserveNovelty("stateful:bigram", (uint64(uint32(prev1))<<32)|uint64(uint32(ds.specIdx)))
				}
				if prev2 >= 0 {
					t.ObserveNovelty("stateful:trigram", mixActionTriple(prev2, prev1, ds.specIdx))
				}
				if cfg.HashModel != nil {
					var h uint64
					callModelGuard(t, "stateful:model_panic:HashModel", fmt.Sprintf("Config.HashModel(step %d: %s)", execCount, stepDesc), func() {
						h = cfg.HashModel(model)
					})
					t.ObserveNovelty("stateful:state", h)
				}
			}
			prev2 = prev1
			prev1 = ds.specIdx
			if len(cfg.Liveness) > 0 {
				evalLivenessStep(execCount, fmt.Sprintf("step %d: %s", execCount, stepDesc))
			}
			if cfg.AfterStep != nil {
				callModelGuard(t, "stateful:model_panic:AfterStep", fmt.Sprintf("Config.AfterStep(step %d: %s)", execCount, stepDesc), func() {
					cfg.AfterStep(t, sut, model)
				})
			}
			return true
		})

		if cfg.Final != nil {
			callModelGuard(t, "stateful:model_panic:Final", "Config.Final", func() {
				cfg.Final(t, sut, model)
			})
		}

		if len(cfg.Liveness) > 0 {
			for i, spec := range cfg.Liveness {
				st := &liveness[i]
				if spec.WithinSteps == 0 {
					if st.armed {
						if spec.ResetOnCancel && spec.When != nil && !evalLivenessWhen(spec, "Final") {
							st.armed = false
							continue
						}
						if evalLivenessHold(spec, "Final") {
							st.armed = false
							continue
						}
						t.FailureID("stateful:liveness:" + spec.Name)
						t.Fatalf("stateful liveness violation %q after Config.Final: condition did not hold (armed at step %d)",
							spec.Name, st.startExecCount)
					} else if evalLivenessWhen(spec, "Final") && !evalLivenessHold(spec, "Final") {
						t.FailureID("stateful:liveness:" + spec.Name)
						t.Fatalf("stateful liveness violation %q after Config.Final: condition did not hold", spec.Name)
					}
				} else if st.armed {
					t.Label("liveness:inconclusive:" + spec.Name)
				}
			}
		}

		for i, ran := range executed {
			if ran {
				t.Label("action:" + vc.names[i])
			}
		}
		if tape.RecordStatefulMeta != nil {
			tape.RecordStatefulMeta(t, tape.StatefulRunMeta{
				Actions:        vc.names,
				Executed:       executed,
				Transitions:    transitions,
				HasTransitions: execCount >= 2,
			})
		}
		if plannedSteps == 0 {
			t.Label("stateful:empty_plan")
		} else if execCount == 0 {
			t.Label("stateful:all_pre_skipped")
		}
		bodyCompleted = true
	}

	if cfg.UseSyncTest {
		return func(t *homun.T) {
			homun.SyncTest(t, runBody)
		}
	}
	return runBody
}

// Run executes a sequential stateful property test via homun.Check.
func Run[S any, M any](t *testing.T, cfg Config[S, M], opts ...homun.Option) {
	t.Helper()
	homun.Check(t, Property(cfg), opts...)
}

func registerCloseSUT[S any, M any](t *homun.T, cfg Config[S, M], sut S, bodyPanicked *bool) {
	if cfg.CloseSUT != nil {
		t.Cleanup(func() { cfg.CloseSUT(sut) })
	} else if cfg.CloseSUTErr != nil {
		t.Cleanup(func() {
			if err := cfg.CloseSUTErr(sut); err != nil {
				if !*bodyPanicked && !t.Failed() {
					if id, ok := homun.FailureIDOf(err); ok {
						t.FailureID(id)
					} else {
						t.FailureID("stateful:close_sut")
					}
				}
				t.Errorf("stateful CloseSUTErr failed: %v", err)
			}
		})
	}
}

func checkInvariant[S any, M any](t *homun.T, step int, desc string, fn func(S, M) error, sut S, m M) {
	var invErr error
	callModelGuard(t, "stateful:model_panic:CheckInvariant", fmt.Sprintf("CheckInvariant(step %d: %s)", step, desc), func() {
		invErr = fn(sut, m)
	})
	if invErr != nil {
		if id, ok := homun.FailureIDOf(invErr); ok {
			t.FailureID(id)
		} else if step == 0 {
			t.FailureID("stateful:invariant:init")
		} else {
			t.FailureID("stateful:invariant:step")
		}
		t.Fatalf("stateful invariant violation at step %d (%s): %v", step, desc, invErr)
	}
}

// callModelGuard catches unexpected panics in model/harness code while ALWAYS re-panicking
// internal homun control-flow signals (Assume, Filter discard, Overrun, FailNow, SkipNow).
func callModelGuard(t *homun.T, failureID, where string, fn func()) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if tape.IsControlSignal(r) {
			panic(r)
		}
		stack := tape.TrimPanicStack(string(debug.Stack()))
		t.FailureID(failureID)
		t.Fatalf("stateful model/harness panic in %s: %v\n%s", where, r, trimStack(stack))
	}()
	fn()
}

func formatStep(actDesc, obsDesc string) string {
	a := strings.TrimSpace(actDesc)
	o := strings.TrimSpace(obsDesc)
	if o == "" || o == a {
		return a
	}
	if strings.HasPrefix(o, a) {
		return o
	}
	return fmt.Sprintf("%s -> %s", a, o)
}

func mixActionTriple(a, b, c int) uint64 {
	var h uint64 = 14695981039346656037
	h = (h ^ uint64(uint32(a))) * 1099511628211
	h = (h ^ uint64(uint32(b))) * 1099511628211
	h = (h ^ uint64(uint32(c))) * 1099511628211
	return h
}
