package tape

import (
	"fmt"
	"strings"
)

// Mode defines the execution contract of a Choice-Tape Source.
type Mode uint8

const (
	// ModeCheck generates new choices using math/rand/v2 with size ramp and edge biasing.
	ModeCheck Mode = iota
	// ModeFuzz deterministically decodes Go fuzzer []byte input with bounded 0-fill on EOF.
	ModeFuzz
	// ModeReplay strictly replays a serialized tape without clamp or 0-fill.
	ModeReplay
	// ModeShrink replays a candidate tape during shrinking, clamping out-of-range values.
	ModeShrink
	// ModeMutate replays a mutated prefix (clamping out-of-range values) and seamlessly
	// falls back to live ModeCheck distributions once the prefix is exhausted.
	ModeMutate
)

// RepeatElem records the choice range [Start, End) of a single executed element inside a Repeat frame.
type RepeatElem struct {
	Start int
	End   int
}

// RepeatMeta records exact Repeat frame metadata for structure-aware targeted mutations.
// It is NEVER included in SchemaHash or EncodeReplay.
type RepeatMeta struct {
	MinLen          int
	MaxLen          int
	Elems           []RepeatElem
	OptionalStopIdx int // Choice index of an optional trailing stop bit (Value==0, Max==1), or -1.
}

// SpanKind classifies structural spans recorded in the tape.
type SpanKind uint8

const (
	// SpanLabel marks a top-level Draw label boundary.
	SpanLabel SpanKind = iota
	// SpanElement marks a deletable sibling unit (slice element, map entry, stateful step).
	SpanElement
	// SpanNode marks a self-similar recursive node that may be unwrapped to a descendant SpanNode.
	SpanNode
)

// Choice records a single normalized primitive decision in [0, Max].
// Smaller Value means simpler domain value (0 is simplest).
type Choice struct {
	Value uint64
	Max   uint64
}

// Span marks a nested range of choices [Start, End) in the tape.
type Span struct {
	Start  int
	End    int
	Parent int
	Kind   SpanKind
	Label  string
}

// Outcome classifies a single property evaluation result.
type Outcome uint8

const (
	OutcomePass Outcome = iota
	OutcomeFail
	OutcomeDiscard
	OutcomeOverrun
	OutcomeSchemaMismatch
)

func (o Outcome) String() string {
	switch o {
	case OutcomePass:
		return "pass"
	case OutcomeFail:
		return "fail"
	case OutcomeDiscard:
		return "discard"
	case OutcomeOverrun:
		return "overrun"
	case OutcomeSchemaMismatch:
		return "schema_mismatch"
	default:
		return fmt.Sprintf("outcome(%d)", o)
	}
}

// FailureKind categorizes how a property failed.
type FailureKind uint8

const (
	FailureNone FailureKind = iota
	FailureAssert
	FailurePanic
)

func (k FailureKind) String() string {
	switch k {
	case FailureNone:
		return "none"
	case FailureAssert:
		return "assert"
	case FailurePanic:
		return "panic"
	default:
		return fmt.Sprintf("failure(%d)", k)
	}
}

// FailureSig identifies a failure class for SameFailure shrinking.
// Dynamic message text is intentionally excluded.
type FailureSig struct {
	ID        string // Explicit FailureID takes precedence if non-empty.
	Kind      FailureKind
	Location  string // User call-site file:line when available.
	PanicType string // Concrete type name for panics.
}

// Matches returns true if two failure signatures represent the same failure class.
func (s FailureSig) Matches(other FailureSig) bool {
	if s.ID != "" || other.ID != "" {
		return s.ID == other.ID
	}
	return s.Kind == other.Kind && s.Location == other.Location && s.PanicType == other.PanicType
}

func (s FailureSig) String() string {
	if s.ID != "" {
		return fmt.Sprintf("id=%s", s.ID)
	}
	if s.PanicType != "" {
		if s.Location != "" {
			return fmt.Sprintf("%s(%s@%s)", s.Kind, s.PanicType, s.Location)
		}
		return fmt.Sprintf("%s(%s)", s.Kind, s.PanicType)
	}
	if s.Location != "" {
		return fmt.Sprintf("%s(@%s)", s.Kind, s.Location)
	}
	return s.Kind.String()
}

// Limits caps per-run resource consumption to prevent runaway generation.
type Limits struct {
	MaxDraws int
}

const DefaultMaxDraws = 100_000

func (l Limits) normalized() Limits {
	if l.MaxDraws <= 0 {
		l.MaxDraws = DefaultMaxDraws
	}
	return l
}

// FailNowSignal is panicked internally by *homun.T.FailNow / Fatal*.
type FailNowSignal struct{}

// SkipNowSignal is panicked internally by *homun.T.SkipNow / Skip*.
type SkipNowSignal struct{}

// DiscardSignal is panicked internally when Assume/Filter/limits discard a run.
type DiscardSignal struct {
	Reason string
}

// OverrunSignal is panicked internally when ModeReplay/ModeShrink hits EOF or value > Max.
type OverrunSignal struct {
	Reason string
}

// CapturedPanicSignal preserves the original panic value, type, user location, and
// trimmed stack captured inside a worker goroutine (e.g. sched.Go) before re-panicking
// on the coordinator goroutine so FailureSig and failure reports retain the true crash site.
type CapturedPanicSignal struct {
	Val       any
	PanicType string
	Location  string
	Stack     string
}

// IsControlSignal reports whether a recovered panic value is an internal homun control
// flow signal that must be re-panicked untouched rather than treated as a user/model panic.
func IsControlSignal(r any) bool {
	switch r.(type) {
	case FailNowSignal, SkipNowSignal, DiscardSignal, OverrunSignal, CapturedPanicSignal:
		return true
	default:
		return false
	}
}

// TrimPanicStack skips the debug.Stack/recover/runtime.gopanic preamble so the user's
// panic site appears at the top of failure reports.
func TrimPanicStack(stack string) string {
	lines := strings.Split(stack, "\n")
	for i, ln := range lines {
		if strings.HasPrefix(ln, "panic(") || strings.Contains(ln, "runtime.gopanic(") {
			if i+2 < len(lines) {
				return strings.Join(lines[i+2:], "\n")
			}
		}
	}
	return stack
}
