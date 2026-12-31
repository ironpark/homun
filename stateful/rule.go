package stateful

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"strings"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/valfmt"
)

type ruleModelPanic struct {
	suffix string
	where  string
	val    any
	stack  string
}

func callRuleClone[A any](displayName string, cloneFn func(A) A, args A) (out A) {
	defer func() {
		if r := recover(); r != nil {
			if tape.IsControlSignal(r) {
				panic(r)
			}
			panic(ruleModelPanic{
				suffix: "CloneArgs",
				where:  fmt.Sprintf("Rule(%s).CloneArgs", displayName),
				val:    r,
				stack:  tape.TrimPanicStack(string(debug.Stack())),
			})
		}
	}()
	return cloneFn(args)
}

// Cloner may be implemented by an action argument type T so Rule, StaticRule, BundleRule,
// and ergonomic rule constructors automatically isolate arguments before Invoke(sut) without
// requiring an explicit CloneArgs / WithCloneArgs hook.
//
// Pointer receivers are handled safely: a nil pointer argument is returned as-is without
// calling Clone() on a nil receiver.
type Cloner[T any] interface {
	Clone() T
}

func autoCloneFn[A any](explicit func(A) A) func(A) A {
	if explicit != nil {
		return explicit
	}
	at := reflect.TypeFor[A]()
	if at == nil {
		return nil
	}
	clonerType := reflect.TypeFor[Cloner[A]]()
	if !at.Implements(clonerType) {
		return nil
	}
	switch at.Kind() {
	case reflect.Pointer:
		return func(a A) A {
			if reflect.ValueOf(a).IsNil() {
				return a
			}
			return any(a).(Cloner[A]).Clone()
		}
	case reflect.Interface:
		return func(a A) A {
			c, ok := any(a).(Cloner[A])
			if !ok || c == nil {
				return a
			}
			rv := reflect.ValueOf(a)
			if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
				return a
			}
			return c.Clone()
		}
	default:
		return func(a A) A {
			return any(a).(Cloner[A]).Clone()
		}
	}
}

// IndeterminateResult may be implemented by a Rule, StaticRule, or BundleRule call return
// type R to dynamically mark ambiguous outcomes (such as RPC timeouts or dropped responses)
// as ObserveIndeterminate during parallel linearizability verification.
//
// When res.IsIndeterminate() returns true, RunParallel's linearizer explores BOTH applying
// step(&m, ..., res) after invocation and skipping the operation as if it never took effect
// (in sequential Run and RunParallel's sequential prefix, indeterminate results discard the
// iteration via Assume(false)).
type IndeterminateResult interface {
	IsIndeterminate() bool
}

var indeterminateResultType = reflect.TypeFor[IndeterminateResult]()

type indeterminateMode uint8

const (
	indetNever indeterminateMode = iota
	indetValue
	indetPtrOrIface
)

func typeIndeterminateMode[R any]() indeterminateMode {
	rt := reflect.TypeFor[R]()
	if rt == nil {
		return indetNever
	}
	if rt.Kind() == reflect.Interface {
		return indetPtrOrIface
	}
	if !rt.Implements(indeterminateResultType) {
		return indetNever
	}
	if rt.Kind() == reflect.Pointer {
		return indetPtrOrIface
	}
	return indetValue
}

func isResultIndeterminate[R any](mode indeterminateMode, res R) bool {
	if mode == indetNever {
		return false
	}
	ir, ok := any(res).(IndeterminateResult)
	if !ok || ir == nil {
		return false
	}
	if mode == indetPtrOrIface {
		rv := reflect.ValueOf(res)
		if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
			return false
		}
	}
	return ir.IsIndeterminate()
}

// RuleOpts configures optional precondition, string formatting, and argument isolation hooks
// for Rule and StaticRule.
type RuleOpts[M any, A any] struct {
	Pre       func(m M, args A) bool
	Format    func(args A) string
	CloneArgs func(args A) A
}

// BundleRuleOpts configures optional precondition, string formatting, and argument isolation
// hooks for BundleRule.
type BundleRuleOpts[M any, T comparable, A any] struct {
	Pre       func(m M, handle T, args A) bool
	Format    func(handle T, args A) string
	CloneArgs func(args A) A
}

func ruleDisplayName(name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return "action"
}

type ruleAction[S any, M any, A any, R any] struct {
	displayName string
	isEmptyArgs bool
	isEmptyRes  bool
	indetMode   indeterminateMode
	args        A
	call        func(sut S, args A) R
	step        func(m *M, args A, res R) error
	pre         func(m M, args A) bool
	format      func(args A) string
	cloneArgs   func(args A) A
}

func (a ruleAction[S, M, A, R]) String() string {
	if a.format != nil {
		return a.format(a.args)
	}
	if a.isEmptyArgs {
		return a.displayName + "()"
	}
	return fmt.Sprintf("%s(%s)", a.displayName, valfmt.Format(a.args))
}

func (a ruleAction[S, M, A, R]) Pre(m M) bool {
	if a.pre == nil {
		return true
	}
	return a.pre(m, a.args)
}

var errorInterfaceType = reflect.TypeFor[error]()

func buildRuleObservation[M any, R any](isEmptyRes bool, indetMode indeterminateMode, res R, stepClosure func(*M) error) Observation[M] {
	var obsDesc string
	if isEmptyRes {
		obsDesc = "ok"
	} else {
		obsDesc = valfmt.Format(res)
	}
	if isResultIndeterminate(indetMode, res) {
		return ObserveIndeterminate(obsDesc, stepClosure)
	}
	if callErr, ok := any(res).(error); ok && isErrorIndeterminate(callErr) {
		return ObserveIndeterminate(obsDesc, stepClosure)
	}
	if reflect.TypeFor[R]() == errorInterfaceType {
		callErr, _ := any(res).(error)
		return ObserveErr(obsDesc, callErr, stepClosure)
	}
	return Observe(obsDesc, stepClosure)
}

func (a ruleAction[S, M, A, R]) Invoke(sut S) Observation[M] {
	callArgs := a.args
	if a.cloneArgs != nil {
		callArgs = callRuleClone(a.displayName, a.cloneArgs, a.args)
	}
	res := a.call(sut, callArgs)
	planArgs := a.args
	stepFn := a.step
	return buildRuleObservation(a.isEmptyRes, a.indetMode, res, func(m *M) error {
		return stepFn(m, planArgs, res)
	})
}

// Rule constructs a closure-based ActionSpec whose argument generator depends on model state M.
//
// Separation of call(sut, args) and step(m, args, res) makes the exact same rule compatible
// with both sequential stateful.Run and concurrent stateful.RunParallel linearizability testing.
// When RuleOpts.CloneArgs is provided, arguments are cloned once at draw/rebind time and again
// immediately before call(sut, ...) so SUT in-place mutations cannot corrupt Pre, Format, or step.
func Rule[S any, M any, A any, R any](
	name string,
	weight int,
	genArgs func(m M) homun.Gen[A],
	call func(sut S, args A) R,
	step func(m *M, args A, res R) error,
	opts ...RuleOpts[M, A],
) ActionSpec[S, M] {
	if genArgs == nil {
		panic(fmt.Sprintf("stateful.Rule(%q): genArgs function must not be nil", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.Rule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.Rule(%q): step function must not be nil", name))
	}
	if len(opts) > 1 {
		panic(fmt.Sprintf("stateful.Rule(%q): at most one RuleOpts argument may be provided (got %d)", name, len(opts)))
	}
	var opt RuleOpts[M, A]
	if len(opts) == 1 {
		opt = opts[0]
	}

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
		return ruleAction[S, M, A, R]{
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

// StaticRule constructs a closure-based ActionSpec whose argument generator does not depend on M.
// genArgs is validated eagerly at construction time (zero-value homun.Gen[A]{} panics immediately).
func StaticRule[S any, M any, A any, R any](
	name string,
	weight int,
	genArgs homun.Gen[A],
	call func(sut S, args A) R,
	step func(m *M, args A, res R) error,
	opts ...RuleOpts[M, A],
) ActionSpec[S, M] {
	if call == nil {
		panic(fmt.Sprintf("stateful.StaticRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.StaticRule(%q): step function must not be nil", name))
	}
	if len(opts) > 1 {
		panic(fmt.Sprintf("stateful.StaticRule(%q): at most one RuleOpts argument may be provided (got %d)", name, len(opts)))
	}
	var opt RuleOpts[M, A]
	if len(opts) == 1 {
		opt = opts[0]
	}

	displayName := ruleDisplayName(name)
	isEmptyArgs := reflect.TypeFor[A]() == reflect.TypeFor[struct{}]()
	isEmptyRes := reflect.TypeFor[R]() == reflect.TypeFor[struct{}]()
	indetMode := typeIndeterminateMode[R]()
	cloneArgs := autoCloneFn(opt.CloneArgs)

	if genArgs.IsZero() {
		panic(fmt.Sprintf("stateful.StaticRule(%q): genArgs must not be zero-value Gen", name))
	}
	wrapped := genArgs.Map(func(rawArgs A) Action[S, M] {
		planArgs := rawArgs
		if cloneArgs != nil {
			planArgs = cloneArgs(rawArgs)
		}
		return ruleAction[S, M, A, R]{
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
		Gen: func(M) homun.Gen[Action[S, M]] {
			return wrapped
		},
	}
}

type bundleRuleAction[S any, M any, T comparable, A any, R any] struct {
	displayName string
	isEmptyArgs bool
	isEmptyRes  bool
	indetMode   indeterminateMode
	noGenArgs   bool
	hasItem     bool
	extract     func(m M) Bundle[T]
	handle      T
	args        A
	call        func(sut S, handle T, args A) R
	step        func(m *M, handle T, args A, res R) error
	pre         func(m M, handle T, args A) bool
	format      func(handle T, args A) string
	cloneArgs   func(args A) A
}

func (a bundleRuleAction[S, M, T, A, R]) String() string {
	if !a.hasItem {
		return "<empty bundle>"
	}
	if a.format != nil {
		return a.format(a.handle, a.args)
	}
	if a.noGenArgs || a.isEmptyArgs {
		return fmt.Sprintf("%s(%s)", a.displayName, valfmt.Format(a.handle))
	}
	return fmt.Sprintf("%s(%s, %s)", a.displayName, valfmt.Format(a.handle), valfmt.Format(a.args))
}

func (a bundleRuleAction[S, M, T, A, R]) Pre(m M) bool {
	if !a.hasItem {
		return false
	}
	if !a.extract(m).Contains(a.handle) {
		return false
	}
	if a.pre == nil {
		return true
	}
	return a.pre(m, a.handle, a.args)
}

func (a bundleRuleAction[S, M, T, A, R]) Invoke(sut S) Observation[M] {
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

// BundleRule constructs a closure-based ActionSpec that draws a live handle from extract(m),
// optionally draws per-handle arguments via genArgs (when non-nil; nil yields zero A with 0
// extra choices), and automatically gates Pre on bundle membership.
//
// When extract(m) is empty, a single zero-max choice is consumed without calling genArgs,
// CloneArgs, Format, Pre, call, or step, and the returned sentinel action reports
// String() == "<empty bundle>" and Pre(m) == false.
//
// Parallel note: under RunParallel, Pre gates step planning against the post-prefix model
// (and is re-bound against each retry's fresh post-prefix model), whereas concurrent worker
// steps are NOT re-gated by Pre inside the linearizer DFS. Actions driven by BundleRule in
// RunParallel must therefore be total operations (handling concurrent deletion gracefully via
// their returned result and step function rather than panicking).
func BundleRule[S any, M any, T comparable, A any, R any](
	name string,
	weight int,
	extract func(m M) Bundle[T],
	genArgs func(handle T, m M) homun.Gen[A],
	call func(sut S, handle T, args A) R,
	step func(m *M, handle T, args A, res R) error,
	opts ...BundleRuleOpts[M, T, A],
) ActionSpec[S, M] {
	if extract == nil {
		panic(fmt.Sprintf("stateful.BundleRule(%q): extract function must not be nil", name))
	}
	if call == nil {
		panic(fmt.Sprintf("stateful.BundleRule(%q): call function must not be nil", name))
	}
	if step == nil {
		panic(fmt.Sprintf("stateful.BundleRule(%q): step function must not be nil", name))
	}
	if len(opts) > 1 {
		panic(fmt.Sprintf("stateful.BundleRule(%q): at most one BundleRuleOpts argument may be provided (got %d)", name, len(opts)))
	}
	var opt BundleRuleOpts[M, T, A]
	if len(opts) == 1 {
		opt = opts[0]
	}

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
			items := extract(m).items
			return homun.Custom(func(s *homun.Source) Action[S, M] {
				if len(items) == 0 {
					_ = s.DrawUint64(0)
					return bundleRuleAction[S, M, T, A, R]{
						extract: extract,
						hasItem: false,
					}
				}
				idx := s.DrawUint64(uint64(len(items) - 1))
				handle := items[idx]
				var rawArgs A
				if genArgs != nil {
					rawArgs = s.Draw(genArgs(handle, m))
				}
				planArgs := rawArgs
				if cloneArgs != nil {
					planArgs = cloneArgs(rawArgs)
				}
				return bundleRuleAction[S, M, T, A, R]{
					displayName: displayName,
					isEmptyArgs: isEmptyArgs,
					isEmptyRes:  isEmptyRes,
					indetMode:   indetMode,
					noGenArgs:   noGenArgs,
					hasItem:     true,
					extract:     extract,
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
