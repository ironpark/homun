package homun

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/valfmt"
)

// Cloner is implemented by input types that can deep-copy themselves.
// When DiffSpec.Clone is nil, DiffProperty automatically detects inputs implementing
// Cloner[In] and clones both Reference and Candidate inputs via Clone().
type Cloner[T any] interface {
	Clone() T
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
	// non-nil errors. When nil, any non-nil error matches any non-nil error (parity only).
	EqualErr func(refErr, candErr error) bool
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

	cloneFn := spec.Clone
	if cloneFn == nil {
		inType := reflect.TypeFor[In]()
		clonerType := reflect.TypeFor[Cloner[In]]()
		if inType != nil && inType.Implements(clonerType) {
			isPointerOrInterface := inType.Kind() == reflect.Pointer || inType.Kind() == reflect.Interface
			cloneFn = func(v In) In {
				if isPointerOrInterface {
					rv := reflect.ValueOf(v)
					if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
						return v
					}
				}
				return any(v).(Cloner[In]).Clone()
			}
		}
	}

	return func(t *T) {
		t.Helper()
		in := t.Draw("in", spec.Gen)

		refIn := in
		candIn := in
		if cloneFn != nil {
			refIn = cloneFn(in)
			candIn = cloneFn(in)
		}

		refOut, refErr := spec.Reference(refIn)
		candOut, candErr := spec.Candidate(candIn)

		t.Classify("diff:ok", refErr == nil && candErr == nil)
		t.Classify("diff:both_err", refErr != nil && candErr != nil)

		switch {
		case refErr != nil && candErr == nil:
			t.FailureID("diff:ref_err_only")
			t.Fatalf("differential mismatch: reference returned error, candidate succeeded\n  reference error: %s\n  candidate value: %s",
				formatDiffError(refErr), formatDrawnValue(candOut))
		case refErr == nil && candErr != nil:
			t.FailureID("diff:cand_err_only")
			t.Fatalf("differential mismatch: reference succeeded, candidate returned error\n  reference value: %s\n  candidate error: %s",
				formatDrawnValue(refOut), formatDiffError(candErr))
		case refErr != nil && candErr != nil:
			if spec.EqualErr != nil && !spec.EqualErr(refErr, candErr) {
				t.FailureID("diff:err_mismatch")
				t.Fatalf("differential error mismatch\n  reference error: %s\n  candidate error: %s",
					formatDiffError(refErr), formatDiffError(candErr))
			}
		default:
			if !spec.Equal(refOut, candOut) {
				t.FailureID("diff:value_mismatch")
				if structural := valfmt.Diff(refOut, candOut); structural != "" {
					indented := "    " + strings.ReplaceAll(structural, "\n", "\n    ")
					t.Fatalf("differential value mismatch\n  diff:\n%s\n  reference: %s\n  candidate: %s",
						indented, formatDrawnValue(refOut), formatDrawnValue(candOut))
				}
				t.Fatalf("differential value mismatch\n  reference: %s\n  candidate: %s",
					formatDrawnValue(refOut), formatDrawnValue(candOut))
			}
		}
	}
}

// CheckDiff runs differential testing for spec via Check(t, DiffProperty(spec), opts...).
func CheckDiff[In any, Out any](t *testing.T, spec DiffSpec[In, Out], opts ...Option) {
	t.Helper()
	Check(t, DiffProperty(spec), opts...)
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
