package tape

// ShrinkHint suggests an optional strictly shortlex-smaller replacement sub-tape for
// choices[Start:End] during shrinking. ShrinkHints are recorded only in ModeShrink and
// never participate in SchemaHash or Replay.
type ShrinkHint struct {
	Start int
	End   int
	Cand  []uint64
}

// StatefulRunMeta carries per-iteration stateful execution metadata for HOMUN_STATS=1
// blind-spot diagnostics (never-executed actions and action transition coverage).
type StatefulRunMeta struct {
	Actions        []string
	Executed       []bool
	Transitions    []uint64 // packed (uint64(prevIdx)<<32 | uint64(curIdx))
	HasTransitions bool
}

// ReplayStep records a single executed stateful step during `homun replay -emit-go`
// trace capture (HOMUN_REPLAY_TRACE).
type ReplayStep struct {
	Step   int    `json:"step"`
	Action string `json:"action"`
	Desc   string `json:"desc"`
	Obs    string `json:"obs,omitempty"`
}

// Internal runtime bridge callbacks registered by package homun's init() so sibling
// packages in this module (gen, stateful, sim) can coordinate shrink hints, strict
// sub-tape replay, and trace metadata without expanding homun's public API.
var (
	// UnwrapSource returns the underlying *tape.Source wrapped by a *homun.Source (or nil).
	UnwrapSource func(src any) *Source

	// ReplayChoices invokes fn with a strict ModeReplay *homun.Source (AtReplayBoundary disabled)
	// backed by choices. Returns ok=true iff fn returns normally without Overrun/Discard/Skip,
	// consumes all choices exactly, and produces the exact expectedSchema hash; unexpected user
	// panics propagate untouched.
	ReplayChoices func(choices []uint64, expectedSchema uint64, limits Limits, fn func(src any)) (ok bool)

	// AttachHTMLTimelineWithMeta registers a lazy HTML timeline renderer on a *homun.T that
	// receives the property title, final replay token, and failure summary.
	AttachHTMLTimelineWithMeta func(t any, render func(title, replayToken, failure string) string)

	// AttachHTMLTimelineWithPriority registers a lazy HTML timeline renderer on a *homun.T
	// only if priority >= any previously registered renderer's priority (e.g. dst=10,
	// linearize=20, explicit user AttachHTMLTimeline=100).
	AttachHTMLTimelineWithPriority func(t any, priority int, render func(title, replayToken, failure string) string)

	// AttachTraceSection registers a keyed lazy JSON trace section ("dst", "linearize", or
	// "disk:<node>") on a *homun.T. When a single "dst" or "linearize" section is registered,
	// homun emits its flat homun.trace.v1 JSON directly; when multiple sections or any "disk:*"
	// section are registered, homun composes a homun.trace.v1 kind="bundle" document automatically.
	AttachTraceSection func(t any, key string, render func(title, replayToken, failure string) ([]byte, error))

	// RecordStatefulMeta records per-iteration stateful action/transition coverage on *homun.T
	// for HOMUN_STATS=1 blind-spot diagnostics.
	RecordStatefulMeta func(t any, meta StatefulRunMeta)

	// RecordReplayStep appends a structured executed stateful step on *homun.T when
	// HOMUN_REPLAY_TRACE capture is active (no-op otherwise).
	RecordReplayStep func(t any, step ReplayStep)
)
