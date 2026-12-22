package stateful

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/valfmt"
)

var zeroChoiceStructGen = homun.Custom(func(*homun.Source) struct{} {
	return struct{}{}
})

// RuleOpt configures optional precondition, string formatting, or argument-cloning hooks
// for ergonomic rule constructors (StaticRuleErr, RuleErr, VoidRule, StaticSeqRule, SeqRule).
type RuleOpt[M any, A any] func(*RuleOpts[M, A])

// WithPre sets the precondition predicate for a rule.
func WithPre[M any, A any](fn func(m M, args A) bool) RuleOpt[M, A] {
	return func(o *RuleOpts[M, A]) { o.Pre = fn }
}

// WithFormat sets a custom action formatter for counterexample logs and timelines.
func WithFormat[M any, A any](fn func(args A) string) RuleOpt[M, A] {
	return func(o *RuleOpts[M, A]) { o.Format = fn }
}

// WithCloneArgs sets an explicit argument cloner to isolate SUT mutations from the model.
func WithCloneArgs[M any, A any](fn func(args A) A) RuleOpt[M, A] {
	return func(o *RuleOpts[M, A]) { o.CloneArgs = fn }
}

func applyRuleOpts[M any, A any](opts []RuleOpt[M, A]) RuleOpts[M, A] {
	var cfg RuleOpts[M, A]
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

type noArgRuleCfg[M any] struct {
	pre    func(m M) bool
	format func() string
}

// NoArgRuleOpt configures optional precondition or formatting hooks for NoArgRule and NoArgRuleErr.
type NoArgRuleOpt[M any] func(*noArgRuleCfg[M])

// WithNoArgPre sets the precondition predicate for a no-argument rule.
func WithNoArgPre[M any](fn func(m M) bool) NoArgRuleOpt[M] {
	return func(c *noArgRuleCfg[M]) { c.pre = fn }
}

// WithNoArgFormat sets a custom action formatter for a no-argument rule.
func WithNoArgFormat[M any](fn func() string) NoArgRuleOpt[M] {
	return func(c *noArgRuleCfg[M]) { c.format = fn }
}

func applyNoArgRuleOpts[M any](opts []NoArgRuleOpt[M]) RuleOpts[M, struct{}] {
	var cfg noArgRuleCfg[M]
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	var out RuleOpts[M, struct{}]
	if cfg.pre != nil {
		preFn := cfg.pre
		out.Pre = func(m M, _ struct{}) bool { return preFn(m) }
	}
	if cfg.format != nil {
		fmtFn := cfg.format
		out.Format = func(struct{}) string { return fmtFn() }
	}
	return out
}

// BundleRuleOpt configures optional precondition, string formatting, or argument-cloning hooks
// for StaticBundleRule and MixedBundleRule.
type BundleRuleOpt[M any, T comparable, A any] func(*BundleRuleOpts[M, T, A])

// WithBundlePre sets the precondition predicate for a bundle rule.
func WithBundlePre[M any, T comparable, A any](fn func(m M, handle T, args A) bool) BundleRuleOpt[M, T, A] {
	return func(o *BundleRuleOpts[M, T, A]) { o.Pre = fn }
}

// WithBundleFormat sets a custom action formatter for a bundle rule.
func WithBundleFormat[M any, T comparable, A any](fn func(handle T, args A) string) BundleRuleOpt[M, T, A] {
	return func(o *BundleRuleOpts[M, T, A]) { o.Format = fn }
}

// WithBundleCloneArgs sets an explicit argument cloner for a bundle rule.
func WithBundleCloneArgs[M any, T comparable, A any](fn func(args A) A) BundleRuleOpt[M, T, A] {
	return func(o *BundleRuleOpts[M, T, A]) { o.CloneArgs = fn }
}

func applyBundleRuleOpts[M any, T comparable, A any](opts []BundleRuleOpt[M, T, A]) BundleRuleOpts[M, T, A] {
	var cfg BundleRuleOpts[M, T, A]
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

type indeterminateError interface {
	error
	IndeterminateResult
}

func isErrorIndeterminate(err error) bool {
	if err == nil {
		return false
	}
	ir, ok := errors.AsType[indeterminateError](err)
	if !ok || ir == nil {
		return false
	}
	rv := reflect.ValueOf(ir)
	if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
		return false
	}
	return ir.IsIndeterminate()
}

func buildRuleErrObservation[M any, R any](
	isEmptyRes bool,
	indetMode indeterminateMode,
	res R,
	err error,
	stepClosure func(*M) error,
) Observation[M] {
	var obsDesc string
	if err != nil {
		if isEmptyRes {
			obsDesc = fmt.Sprintf("err(%v)", err)
		} else {
			obsDesc = fmt.Sprintf("(%s, err(%v))", valfmt.Format(res), err)
		}
	} else if isEmptyRes {
		obsDesc = "ok"
	} else {
		obsDesc = valfmt.Format(res)
	}
	if isResultIndeterminate(indetMode, res) || isErrorIndeterminate(err) {
		return ObserveIndeterminate(obsDesc, stepClosure)
	}
	return ObserveErr(obsDesc, err, stepClosure)
}

type ruleErrAction[S any, M any, A any, R any] struct {
	displayName string
	isEmptyArgs bool
	isEmptyRes  bool
	indetMode   indeterminateMode
	args        A
	call        func(sut S, args A) (R, error)
	step        func(m *M, args A, res R, err error) error
	pre         func(m M, args A) bool
	format      func(args A) string
	cloneArgs   func(args A) A
}

func (a ruleErrAction[S, M, A, R]) String() string {
	if a.format != nil {
		return a.format(a.args)
	}
	if a.isEmptyArgs {
		return a.displayName + "()"
	}
	return fmt.Sprintf("%s(%s)", a.displayName, valfmt.Format(a.args))
}

func (a ruleErrAction[S, M, A, R]) Pre(m M) bool {
	if a.pre == nil {
		return true
	}
	return a.pre(m, a.args)
}

func (a ruleErrAction[S, M, A, R]) Invoke(sut S) Observation[M] {
	callArgs := a.args
	if a.cloneArgs != nil {
		callArgs = callRuleClone(a.displayName, a.cloneArgs, a.args)
	}
	res, err := a.call(sut, callArgs)
	planArgs := a.args
	stepFn := a.step
	return buildRuleErrObservation(a.isEmptyRes, a.indetMode, res, err, func(m *M) error {
		return stepFn(m, planArgs, res, err)
	})
}

// StaticRuleErr constructs an ActionSpec for SUT methods returning (R, error) whose
// argument generator does not depend on model state M.
func StaticRuleErr[S, M, A, R any](
	name string,
	weight int,
	genArgs homun.Gen[A],
	call func(sut S, args A) (R, error),
	step func(m *M, args A, res R, err error) error,
	opts ...RuleOpt[M, A],
) ActionSpec[S, M] {
	if genArgs.IsZero() {
		panic(fmt.Sprintf("stateful.StaticRuleErr(%q): genArgs must not be zero-value Gen", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.StaticRuleErr(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.StaticRuleErr(%q): step function must not be nil", name))
	}
	opt := applyRuleOpts(opts)
	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	isEmptyRes := reflect.TypeFor[R]() == reflect.TypeFor[struct{}]()
	indetMode := typeIndeterminateMode[R]()
	cloneArgs := autoCloneFn(opt.CloneArgs)

	wrapped := genArgs.Map(func(rawArgs A) Action[S, M] {
		planArgs := rawArgs
		if cloneArgs != nil {
			planArgs = cloneArgs(rawArgs)
		}
		return ruleErrAction[S, M, A, R]{
			displayName: displayName,
			isEmptyArgs: isEmptyArgs,
			isEmptyRes:  isEmptyRes,
			indetMode:   indetMode,
			args:        planArgs,
			call:        call,
			step:        step,
			pre:         opt.Pre,
			format:      opt.Format,
			cloneArgs:   cloneArgs,
		}
	})
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen:    func(M) homun.Gen[Action[S, M]] { return wrapped },
	}
}

// RuleErr constructs an ActionSpec for SUT methods returning (R, error) whose
// argument generator depends on model state M.
func RuleErr[S, M, A, R any](
	name string,
	weight int,
	genArgs func(m M) homun.Gen[A],
	call func(sut S, args A) (R, error),
	step func(m *M, args A, res R, err error) error,
	opts ...RuleOpt[M, A],
) ActionSpec[S, M] {
	if genArgs == nil {
		panic(fmt.Sprintf("stateful.RuleErr(%q): genArgs function must not be nil", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.RuleErr(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.RuleErr(%q): step function must not be nil", name))
	}
	opt := applyRuleOpts(opts)
	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	isEmptyRes := reflect.TypeFor[R]() == reflect.TypeFor[struct{}]()
	indetMode := typeIndeterminateMode[R]()
	cloneArgs := autoCloneFn(opt.CloneArgs)

	buildAction := func(rawArgs A) Action[S, M] {
		planArgs := rawArgs
		if cloneArgs != nil {
			planArgs = cloneArgs(rawArgs)
		}
		return ruleErrAction[S, M, A, R]{
			displayName: displayName,
			isEmptyArgs: isEmptyArgs,
			isEmptyRes:  isEmptyRes,
			indetMode:   indetMode,
			args:        planArgs,
			call:        call,
			step:        step,
			pre:         opt.Pre,
			format:      opt.Format,
			cloneArgs:   cloneArgs,
		}
	}
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen: func(m M) homun.Gen[Action[S, M]] {
			return genArgs(m).Map(buildAction)
		},
	}
}

// NoArgRule constructs a zero-argument ActionSpec that consumes 0 argument choices on the Choice-Tape.
func NoArgRule[S, M, R any](
	name string,
	weight int,
	call func(sut S) R,
	step func(m *M, res R) error,
	opts ...NoArgRuleOpt[M],
) ActionSpec[S, M] {
	if call == nil {
		panic(fmt.Sprintf("stateful.NoArgRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.NoArgRule(%q): step function must not be nil", name))
	}
	opt := applyNoArgRuleOpts(opts)
	return StaticRule(
		name,
		weight,
		zeroChoiceStructGen,
		func(sut S, _ struct{}) R { return call(sut) },
		func(m *M, _ struct{}, res R) error { return step(m, res) },
		opt,
	)
}

// NoArgRuleErr constructs a zero-argument ActionSpec for SUT methods returning (R, error)
// that consumes 0 argument choices on the Choice-Tape.
func NoArgRuleErr[S, M, R any](
	name string,
	weight int,
	call func(sut S) (R, error),
	step func(m *M, res R, err error) error,
	opts ...NoArgRuleOpt[M],
) ActionSpec[S, M] {
	if call == nil {
		panic(fmt.Sprintf("stateful.NoArgRuleErr(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.NoArgRuleErr(%q): step function must not be nil", name))
	}
	opt := applyNoArgRuleOpts(opts)
	var ruleOpts []RuleOpt[M, struct{}]
	if opt.Pre != nil {
		ruleOpts = append(ruleOpts, WithPre(opt.Pre))
	}
	if opt.Format != nil {
		ruleOpts = append(ruleOpts, WithFormat[M](opt.Format))
	}
	return StaticRuleErr(
		name,
		weight,
		zeroChoiceStructGen,
		func(sut S, _ struct{}) (R, error) { return call(sut) },
		func(m *M, _ struct{}, res R, err error) error { return step(m, res, err) },
		ruleOpts...,
	)
}

// VoidRule constructs an ActionSpec for void-returning SUT methods whose argument
// generator does not depend on model state M.
func VoidRule[S, M, A any](
	name string,
	weight int,
	genArgs homun.Gen[A],
	call func(sut S, args A),
	step func(m *M, args A) error,
	opts ...RuleOpt[M, A],
) ActionSpec[S, M] {
	if genArgs.IsZero() {
		panic(fmt.Sprintf("stateful.VoidRule(%q): genArgs must not be zero-value Gen", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.VoidRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.VoidRule(%q): step function must not be nil", name))
	}
	opt := applyRuleOpts(opts)
	return StaticRule(
		name,
		weight,
		genArgs,
		func(sut S, args A) struct{} {
			call(sut, args)
			return struct{}{}
		},
		func(m *M, args A, _ struct{}) error {
			return step(m, args)
		},
		opt,
	)
}

// StaticBundleRule constructs a BundleRule whose per-handle argument generator does not
// depend on handle or model state M.
func StaticBundleRule[S, M any, T comparable, A, R any](
	name string,
	weight int,
	extract func(m M) Bundle[T],
	genArgs homun.Gen[A],
	call func(sut S, handle T, args A) R,
	step func(m *M, handle T, args A, res R) error,
	opts ...BundleRuleOpt[M, T, A],
) ActionSpec[S, M] {
	if extract == nil {
		panic(fmt.Sprintf("stateful.StaticBundleRule(%q): extract function must not be nil", name))
	}
	if genArgs.IsZero() {
		panic(fmt.Sprintf("stateful.StaticBundleRule(%q): genArgs must not be zero-value Gen", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.StaticBundleRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.StaticBundleRule(%q): step function must not be nil", name))
	}
	opt := applyBundleRuleOpts(opts)
	return BundleRule(
		name,
		weight,
		extract,
		func(T, M) homun.Gen[A] { return genArgs },
		call,
		step,
		opt,
	)
}

type mixedBundleRuleAction[S any, M any, T comparable, A any, R any] struct {
	displayName string
	isEmptyArgs bool
	isEmptyRes  bool
	indetMode   indeterminateMode
	noGenArgs   bool
	handle      T
	args        A
	call        func(sut S, handle T, args A) R
	step        func(m *M, handle T, args A, res R) error
	pre         func(m M, handle T, args A) bool
	format      func(handle T, args A) string
	cloneArgs   func(args A) A
}

func (a mixedBundleRuleAction[S, M, T, A, R]) String() string {
	if a.format != nil {
		return a.format(a.handle, a.args)
	}
	if a.noGenArgs || a.isEmptyArgs {
		return fmt.Sprintf("%s(%s)", a.displayName, valfmt.Format(a.handle))
	}
	return fmt.Sprintf("%s(%s, %s)", a.displayName, valfmt.Format(a.handle), valfmt.Format(a.args))
}

func (a mixedBundleRuleAction[S, M, T, A, R]) Pre(m M) bool {
	if a.pre == nil {
		return true
	}
	return a.pre(m, a.handle, a.args)
}

func (a mixedBundleRuleAction[S, M, T, A, R]) Invoke(sut S) Observation[M] {
	callArgs := a.args
	if a.cloneArgs != nil {
		callArgs = callRuleClone(a.displayName, a.cloneArgs, a.args)
	}
	res := a.call(sut, a.handle, callArgs)
	handle := a.handle
	planArgs := a.args
	stepFn := a.step
	return buildRuleObservation(a.isEmptyRes, a.indetMode, res, func(m *M) error {
		return stepFn(m, handle, planArgs, res)
	})
}

// MixedBundleRule constructs an ActionSpec that draws a live handle from extract(m) with
// probability liveProb (when non-empty) and otherwise draws a synthetic handle from
// fallbackGen via Bundle.GenOr.
//
// Unlike BundleRule, Pre does NOT reject handles absent from the bundle (only invoking an
// explicit WithBundlePre predicate if provided), making MixedBundleRule ideal for exercising
// both hit and miss/not-found paths (e.g. Get, Delete, Renew). genArgs may be nil to draw
// zero A with 0 extra choices. On an all-zero tape, Bundle.GenOr always selects fallbackGen.
func MixedBundleRule[S, M any, T comparable, A, R any](
	name string,
	weight int,
	extract func(m M) Bundle[T],
	liveProb float64,
	fallbackGen homun.Gen[T],
	genArgs func(handle T, m M) homun.Gen[A],
	call func(sut S, handle T, args A) R,
	step func(m *M, handle T, args A, res R) error,
	opts ...BundleRuleOpt[M, T, A],
) ActionSpec[S, M] {
	if extract == nil {
		panic(fmt.Sprintf("stateful.MixedBundleRule(%q): extract function must not be nil", name))
	}
	if math.IsNaN(liveProb) || liveProb < 0 || liveProb > 1 {
		panic(fmt.Sprintf("stateful.MixedBundleRule(%q): liveProb (%g) must be in [0, 1]", name, liveProb))
	}
	if fallbackGen.IsZero() {
		panic(fmt.Sprintf("stateful.MixedBundleRule(%q): fallbackGen must not be zero-value Gen", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.MixedBundleRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.MixedBundleRule(%q): step function must not be nil", name))
	}
	opt := applyBundleRuleOpts(opts)
	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	isEmptyRes := reflect.TypeFor[R]() == reflect.TypeFor[struct{}]()
	indetMode := typeIndeterminateMode[R]()
	noGenArgs := genArgs == nil
	cloneArgs := autoCloneFn(opt.CloneArgs)

	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen: func(m M) homun.Gen[Action[S, M]] {
			handleGen := extract(m).GenOr(liveProb, fallbackGen)
			return homun.Custom(func(s *homun.Source) Action[S, M] {
				handle := s.Draw(handleGen)
				var rawArgs A
				if genArgs != nil {
					rawArgs = s.Draw(genArgs(handle, m))
				}
				planArgs := rawArgs
				if cloneArgs != nil {
					planArgs = cloneArgs(rawArgs)
				}
				return mixedBundleRuleAction[S, M, T, A, R]{
					displayName: displayName,
					isEmptyArgs: isEmptyArgs,
					isEmptyRes:  isEmptyRes,
					indetMode:   indetMode,
					noGenArgs:   noGenArgs,
					handle:      handle,
					args:        planArgs,
					call:        call,
					step:        step,
					pre:         opt.Pre,
					format:      opt.Format,
					cloneArgs:   cloneArgs,
				}
			})
		},
	}
}

type seqDirectAction[S any, M any] interface {
	execDirect(sut S, m *M) error
}

type seqRuleAction[S any, M any, A any] struct {
	displayName string
	isEmptyArgs bool
	args        A
	exec        func(sut S, m *M, args A) error
	pre         func(m M, args A) bool
	format      func(args A) string
	cloneArgs   func(args A) A
}

func (a seqRuleAction[S, M, A]) String() string {
	if a.format != nil {
		return a.format(a.args)
	}
	if a.isEmptyArgs {
		return a.displayName + "()"
	}
	return fmt.Sprintf("%s(%s)", a.displayName, valfmt.Format(a.args))
}

func (a seqRuleAction[S, M, A]) Pre(m M) bool {
	if a.pre == nil {
		return true
	}
	return a.pre(m, a.args)
}

func (a seqRuleAction[S, M, A]) execDirect(sut S, m *M) error {
	callArgs := a.args
	if a.cloneArgs != nil {
		callArgs = callRuleClone(a.displayName, a.cloneArgs, a.args)
	}
	return a.exec(sut, m, callArgs)
}

func (a seqRuleAction[S, M, A]) Invoke(sut S) Observation[M] {
	callArgs := a.args
	if a.cloneArgs != nil {
		callArgs = callRuleClone(a.displayName, a.cloneArgs, a.args)
	}
	execFn := a.exec
	return Observe("ok", func(m *M) error {
		return execFn(sut, m, callArgs)
	})
}

// StaticSeqRule constructs a lightweight sequential-only ActionSpec that combines SUT
// invocation and model transition into a single exec(sut, &m, args) callback.
//
// Sequential-only: passing a StaticSeqRule to RunParallel / ParallelProperty panics during
// config validation; use StaticRule or StaticRuleErr for parallel linearizability tests.
func StaticSeqRule[S, M, A any](
	name string,
	weight int,
	genArgs homun.Gen[A],
	exec func(sut S, m *M, args A) error,
	opts ...RuleOpt[M, A],
) ActionSpec[S, M] {
	if genArgs.IsZero() {
		panic(fmt.Sprintf("stateful.StaticSeqRule(%q): genArgs must not be zero-value Gen", name))
	}
	if exec == nil {
		panic(fmt.Sprintf("stateful.StaticSeqRule(%q): exec function must not be nil", name))
	}
	opt := applyRuleOpts(opts)
	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	cloneArgs := autoCloneFn(opt.CloneArgs)

	wrapped := genArgs.Map(func(rawArgs A) Action[S, M] {
		planArgs := rawArgs
		if cloneArgs != nil {
			planArgs = cloneArgs(rawArgs)
		}
		return seqRuleAction[S, M, A]{
			displayName: displayName,
			isEmptyArgs: isEmptyArgs,
			args:        planArgs,
			exec:        exec,
			pre:         opt.Pre,
			format:      opt.Format,
			cloneArgs:   cloneArgs,
		}
	})
	return ActionSpec[S, M]{
		Name:    name,
		Weight:  weight,
		Gen:     func(M) homun.Gen[Action[S, M]] { return wrapped },
		seqOnly: true,
	}
}

// SeqRule constructs a lightweight sequential-only ActionSpec whose argument generator
// depends on model state M and combines SUT invocation and model transition into a single
// exec(sut, &m, args) callback.
//
// Sequential-only: passing a SeqRule to RunParallel / ParallelProperty panics during
// config validation; use Rule or RuleErr for parallel linearizability tests.
func SeqRule[S, M, A any](
	name string,
	weight int,
	genArgs func(m M) homun.Gen[A],
	exec func(sut S, m *M, args A) error,
	opts ...RuleOpt[M, A],
) ActionSpec[S, M] {
	if genArgs == nil {
		panic(fmt.Sprintf("stateful.SeqRule(%q): genArgs function must not be nil", name))
	}
	if exec == nil {
		panic(fmt.Sprintf("stateful.SeqRule(%q): exec function must not be nil", name))
	}
	opt := applyRuleOpts(opts)
	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	cloneArgs := autoCloneFn(opt.CloneArgs)

	buildAction := func(rawArgs A) Action[S, M] {
		planArgs := rawArgs
		if cloneArgs != nil {
			planArgs = cloneArgs(rawArgs)
		}
		return seqRuleAction[S, M, A]{
			displayName: displayName,
			isEmptyArgs: isEmptyArgs,
			args:        planArgs,
			exec:        exec,
			pre:         opt.Pre,
			format:      opt.Format,
			cloneArgs:   cloneArgs,
		}
	}
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen: func(m M) homun.Gen[Action[S, M]] {
			return genArgs(m).Map(buildAction)
		},
		seqOnly: true,
	}
}
