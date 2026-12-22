package homun

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/homun/internal/valfmt"
)

// Cloner is implemented by input types that can deep-copy themselves.
// When DiffSpec.Clone is nil, DiffProperty automatically detects inputs implementing
// Cloner[In] and clones both Reference and Candidate inputs via Clone().
type Cloner[T any] interface {
	Clone() T
}

type infraError interface {
	error
	IsInfraError() bool
}

func isInfraError(err error) bool {
	if err == nil {
		return false
	}
	ie, ok := errors.AsType[infraError](err)
	return ok && ie != nil && ie.IsInfraError()
}

// DiffSpec configures differential testing between a Reference oracle and a Candidate
// implementation under test.
type DiffSpec[In any, Out any] struct {
	// Gen generates test inputs (required; panics if zero).
	Gen Gen[In]

	// Clone optionally deep-copies In before invoking implementations.
	// When non-nil, Clone is called TWICE before invoking either Reference or Candidate
	// so neither implementation can mutate the other's input or corrupt the drawn value
	// printed in failure reports. When nil, DiffProperty automatically clones inputs
	// whose type implements Cloner[In] (safely skipping nil pointers/interfaces); for
	// other types, both implementations must treat In as read-only.
	Clone func(In) In

	// Reference is the oracle implementation (required; panics if nil).
	Reference func(In) (Out, error)

	// Candidate is the implementation under test (required; panics if nil).
	Candidate func(In) (Out, error)

	// Equal compares non-error outputs (required; panics if nil).
	Equal func(ref, cand Out) bool

	// EqualErr optionally compares errors when both Reference and Candidate return
	// non-nil errors. When nil, any non-nil domain error matches any non-nil domain error
	// (parity only). Infrastructure errors (such as oracle subprocess timeouts/crashes)
	// always fail immediately instead of matching as parity errors.
	EqualErr func(refErr, candErr error) bool

	// FormatDiff optionally formats a domain-specific diff when Equal(ref, cand) returns false.
	// When non-nil and returning a non-empty string, its output replaces valfmt.Diff.
	// Panics inside FormatDiff are recovered safely (falling back to valfmt.Diff).
	FormatDiff func(ref, cand Out) string
}

// DiffFixtureSpec configures differential testing where Reference and/or Candidate
// share a per-worker fixture F (such as an external oracle.Process, pre-built state,
// or database connection) managed by CheckDiffWithFixture or RunDiffWithFixture.
type DiffFixtureSpec[F any, In any, Out any] struct {
	// Gen generates test inputs (required; panics if zero).
	Gen Gen[In]

	// Clone optionally deep-copies In before invoking implementations.
	// Auto-detects Cloner[In] when nil.
	Clone func(In) In

	// Reference is the oracle implementation receiving the worker's fixture F (required).
	Reference func(fixture F, in In) (Out, error)

	// Candidate is the implementation under test receiving the worker's fixture F (required).
	Candidate func(fixture F, in In) (Out, error)

	// Equal compares non-error outputs (required).
	Equal func(ref, cand Out) bool

	// EqualErr optionally compares domain errors when both sides return non-nil errors.
	EqualErr func(refErr, candErr error) bool

	// FormatDiff optionally formats a domain-specific diff when Equal(ref, cand) returns false.
	FormatDiff func(ref, cand Out) string
}

func resolveDiffCloneFn[In any](explicit func(In) In) func(In) In {
	if explicit != nil {
		return explicit
	}
	inType := reflect.TypeFor[In]()
	clonerType := reflect.TypeFor[Cloner[In]]()
	if inType != nil && inType.Implements(clonerType) {
		isPointerOrInterface := inType.Kind() == reflect.Pointer || inType.Kind() == reflect.Interface
		return func(v In) In {
			if isPointerOrInterface {
				rv := reflect.ValueOf(v)
				if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
					return v
				}
			}
			return any(v).(Cloner[In]).Clone()
		}
	}
	return nil
}

func runDiffIteration[In any, Out any](
	t *T,
	gen Gen[In],
	cloneFn func(In) In,
	refFn func(In) (Out, error),
	candFn func(In) (Out, error),
	equalFn func(ref, cand Out) bool,
	equalErrFn func(refErr, candErr error) bool,
	formatDiffFn func(ref, cand Out) string,
) {
	t.Helper()
	in := t.Draw("in", gen)

	refIn := in
	candIn := in
	if cloneFn != nil {
		refIn = cloneFn(in)
		candIn = cloneFn(in)
	}

	refOut, refErr := refFn(refIn)
	candOut, candErr := candFn(candIn)

	// Infrastructure faults (e.g., oracle subprocess crashes/timeouts) must NEVER be
	// silently masked as diff:both_err parity or passed into a user's EqualErr callback.
	if isInfraError(refErr) {
		if id, ok := FailureIDOf(refErr); ok {
			t.FailureID(id)
		} else {
			t.FailureID("diff:ref_infra_err")
		}
		t.Fatalf("differential reference infrastructure error: %s", formatDiffError(refErr))
	}
	if isInfraError(candErr) {
		if id, ok := FailureIDOf(candErr); ok {
			t.FailureID(id)
		} else {
			t.FailureID("diff:cand_infra_err")
		}
		t.Fatalf("differential candidate infrastructure error: %s", formatDiffError(candErr))
	}

	t.Classify("diff:ok", refErr == nil && candErr == nil)
	t.Classify("diff:both_err", refErr != nil && candErr != nil)

	switch {
	case refErr != nil && candErr == nil:
		if id, ok := FailureIDOf(refErr); ok {
			t.FailureID(id)
		} else {
			t.FailureID("diff:ref_err_only")
		}
		t.Fatalf("differential mismatch: reference returned error, candidate succeeded\n  reference error: %s\n  candidate value: %s",
			formatDiffError(refErr), formatDrawnValue(candOut))
	case refErr == nil && candErr != nil:
		if id, ok := FailureIDOf(candErr); ok {
			t.FailureID(id)
		} else {
			t.FailureID("diff:cand_err_only")
		}
		t.Fatalf("differential mismatch: reference succeeded, candidate returned error\n  reference value: %s\n  candidate error: %s",
			formatDrawnValue(refOut), formatDiffError(candErr))
	case refErr != nil && candErr != nil:
		if equalErrFn != nil && !equalErrFn(refErr, candErr) {
			t.FailureID("diff:err_mismatch")
			t.Fatalf("differential error mismatch\n  reference error: %s\n  candidate error: %s",
				formatDiffError(refErr), formatDiffError(candErr))
		}
	default:
		if !equalFn(refOut, candOut) {
			t.FailureID("diff:value_mismatch")
			diffText := ""
			if formatDiffFn != nil {
				diffText = safeFormatDiff(formatDiffFn, refOut, candOut)
			}
			if diffText == "" {
				diffText = valfmt.Diff(refOut, candOut)
			}
			if diffText != "" {
				indented := "    " + strings.ReplaceAll(diffText, "\n", "\n    ")
				t.Fatalf("differential value mismatch\n  diff:\n%s\n  reference: %s\n  candidate: %s",
					indented, formatDrawnValue(refOut), formatDrawnValue(candOut))
			}
			t.Fatalf("differential value mismatch\n  reference: %s\n  candidate: %s",
				formatDrawnValue(refOut), formatDrawnValue(candOut))
		}
	}
}

// DiffProperty builds a property callback comparing spec.Reference against spec.Candidate
// on inputs drawn from spec.Gen.
//
// It panics immediately if spec.Gen is zero or any of spec.Reference, spec.Candidate, or
// spec.Equal is nil. Panics occurring inside Reference, Candidate, Clone, Equal, or EqualErr
// during execution propagate normally without masking.
func DiffProperty[In any, Out any](spec DiffSpec[In, Out]) func(t *T) {
	if spec.Gen.IsZero() {
		panic("homun.DiffProperty: Gen must be non-zero")
	}
	if spec.Reference == nil {
		panic("homun.DiffProperty: Reference must be non-nil")
	}
	if spec.Candidate == nil {
		panic("homun.DiffProperty: Candidate must be non-nil")
	}
	if spec.Equal == nil {
		panic("homun.DiffProperty: Equal must be non-nil")
	}

	cloneFn := resolveDiffCloneFn(spec.Clone)
	return func(t *T) {
		t.Helper()
		runDiffIteration(t, spec.Gen, cloneFn, spec.Reference, spec.Candidate, spec.Equal, spec.EqualErr, spec.FormatDiff)
	}
}

// CheckDiff runs differential testing for spec via Check(t, DiffProperty(spec), opts...).
func CheckDiff[In any, Out any](t *testing.T, spec DiffSpec[In, Out], opts ...Option) {
	t.Helper()
	Check(t, DiffProperty(spec), opts...)
}

func validateDiffFixtureSpec[F any, In any, Out any](prefix string, spec DiffFixtureSpec[F, In, Out]) {
	if spec.Gen.IsZero() {
		panic(prefix + ": Gen must be non-zero")
	}
	if spec.Reference == nil {
		panic(prefix + ": Reference must be non-nil")
	}
	if spec.Candidate == nil {
		panic(prefix + ": Candidate must be non-nil")
	}
	if spec.Equal == nil {
		panic(prefix + ": Equal must be non-nil")
	}
}

// CheckDiffWithFixture runs differential testing with a per-worker fixture lifecycle via
// CheckWithFixture, supporting replay, corpus, local cache, shrinking, and WithWorkers(n).
//
// Panics immediately if t, setup, or any required field of spec (Gen, Reference, Candidate,
// Equal) is nil/zero before invoking setup.
func CheckDiffWithFixture[F any, In any, Out any](
	t *testing.T,
	setup func(t testing.TB) (F, func()),
	spec DiffFixtureSpec[F, In, Out],
	opts ...Option,
) {
	if t == nil {
		panic("homun.CheckDiffWithFixture: t must not be nil")
	}
	if setup == nil {
		panic("homun.CheckDiffWithFixture: setup must not be nil")
	}
	validateDiffFixtureSpec("homun.CheckDiffWithFixture", spec)
	t.Helper()

	cloneFn := resolveDiffCloneFn(spec.Clone)
	CheckWithFixture(t, setup, func(ht *T, fixture F) {
		ht.Helper()
		runDiffIteration(
			ht,
			spec.Gen,
			cloneFn,
			func(in In) (Out, error) { return spec.Reference(fixture, in) },
			func(in In) (Out, error) { return spec.Candidate(fixture, in) },
			spec.Equal,
			spec.EqualErr,
			spec.FormatDiff,
		)
	}, opts...)
}

// RunDiffWithFixture executes fixture-backed differential testing without a *testing.T and
// returns structured results via RunWithFixture.
//
// Panics immediately if setup or any required field of spec (Gen, Reference, Candidate,
// Equal) is nil/zero before invoking setup.
func RunDiffWithFixture[F any, In any, Out any](
	propName string,
	setup func() (F, func()),
	spec DiffFixtureSpec[F, In, Out],
	opts ...Option,
) Result {
	if setup == nil {
		panic("homun.RunDiffWithFixture: setup must not be nil")
	}
	validateDiffFixtureSpec("homun.RunDiffWithFixture", spec)

	cloneFn := resolveDiffCloneFn(spec.Clone)
	return RunWithFixture(propName, setup, func(ht *T, fixture F) {
		ht.Helper()
		runDiffIteration(
			ht,
			spec.Gen,
			cloneFn,
			func(in In) (Out, error) { return spec.Reference(fixture, in) },
			func(in In) (Out, error) { return spec.Candidate(fixture, in) },
			spec.Equal,
			spec.EqualErr,
			spec.FormatDiff,
		)
	}, opts...)
}

func safeFormatDiff[Out any](fn func(ref, cand Out) string, refOut, candOut Out) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = ""
		}
	}()
	const maxDiffBytes = 16384
	s := strings.TrimRight(fn(refOut, candOut), "\n")
	if len(s) <= maxDiffBytes {
		return s
	}
	n := maxDiffBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		n = maxDiffBytes
	}
	return s[:n] + "..."
}

func formatDiffError(err error) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = formatDrawnValue(err)
		}
	}()
	const maxErrBytes = 4096
	s := err.Error()
	if len(s) <= maxErrBytes {
		return s
	}
	return valfmt.Format(err)
}
