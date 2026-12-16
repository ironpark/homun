package tape

// ShrinkHint suggests an optional strictly shortlex-smaller replacement sub-tape for
// choices[Start:End] during shrinking. ShrinkHints are recorded only in ModeShrink and
// never participate in SchemaHash or Replay.
type ShrinkHint struct {
	Start int
	End   int
	Cand  []uint64
}

// Internal runtime bridge callbacks registered by package homun's init() so sibling
// packages in this module (gen, stateful) can coordinate shrink hints and strict
// sub-tape replay without expanding homun's public Source API.
var (
	// IsShrinkSource reports whether a *homun.Source is currently running in ModeShrink.
	IsShrinkSource func(src any) bool

	// AddShrinkHint records a ShrinkHint for the last n choices on a *homun.Source when in ModeShrink.
	AddShrinkHint func(src any, lastN int, replacement []uint64)

	// SourceChoiceLen returns the current number of recorded choices on a *homun.Source.
	SourceChoiceLen func(src any) int

	// SourceSpanLen returns the current number of recorded spans on a *homun.Source.
	SourceSpanLen func(src any) int

	// SourceLimits returns the Limits configured on a *homun.Source.
	SourceLimits func(src any) Limits

	// SliceSourceChoices returns a fresh slice of raw choice values recorded since start on a *homun.Source.
	SliceSourceChoices func(src any, start int) []uint64

	// SourceSubSchemaHash returns the normalized SchemaHash for choices/spans recorded since (startChoice, startSpan).
	SourceSubSchemaHash func(src any, startChoice, startSpan int) uint64

	// ReplayChoices invokes fn with a strict ModeReplay *homun.Source (AtReplayBoundary disabled)
	// backed by choices. Returns ok=true iff fn returns normally without Overrun/Discard/Skip,
	// consumes all choices exactly, and produces the exact expectedSchema hash; unexpected user
	// panics propagate untouched.
	ReplayChoices func(choices []uint64, expectedSchema uint64, limits Limits, fn func(src any)) (ok bool)
)
