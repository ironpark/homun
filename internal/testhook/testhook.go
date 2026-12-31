// Package testhook provides internal-only testing hooks between homun and its
// subpackage meta-tests (e.g. stateful_meta_test) without exposing raw tape types
// in homun's public API.
package testhook

import (
	"context"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

// TapeEvalResult holds detailed ModeShrink/ModeReplay diagnostics for meta-tests.
type TapeEvalResult struct {
	Outcome      tape.Outcome
	SchemaStatus tape.Outcome
	Sig          tape.FailureSig
	Canonical    []uint64
	ElementSpans [][2]int
	Logs         []string
	FailMsgs     []string
	PanicVal     any
	PanicStack   string
}

// EvalShrinkTape is registered by package homun to evaluate a raw candidate tape in ModeShrink.
var EvalShrinkTape func(prop any, values []uint64) TapeEvalResult

// EvalShrinkTapeWithT evaluates a raw candidate tape in ModeShrink backed by outer testing.TB
// (allowing properties that use homun.SyncTest to be inspected without failing outer).
var EvalShrinkTapeWithT func(outer testing.TB, prop any, values []uint64) TapeEvalResult

// EvalStrictReplay is registered by package homun to evaluate an encoded replay string strictly.
var EvalStrictReplay func(propName string, prop any, encoded string) (TapeEvalResult, error)

// EvalStrictReplayWithLimits evaluates an encoded replay string strictly with an explicit
// maxDraws cap (<= 0 uses tape.DefaultMaxDraws) and optional baseCtx for T.Context().
var EvalStrictReplayWithLimits func(propName string, prop any, encoded string, maxDraws int, baseCtx context.Context) (TapeEvalResult, error)

// WarmupSyncTestWindows establishes the happens-before edge for Go 1.27's Windows
// testing.queryPerformanceFrequency lazy initialization before concurrent synctest.Test bubbles run.
var WarmupSyncTestWindows func(outer *testing.T)

// CancelContext cancels the current context derived from t (*homun.T).Context() without running
// cleanups yet, allowing SUT teardown (CloseSUT) to observe cancellation before t.Cleanup runs.
var CancelContext func(t any)

// EnterAttemptScope scopes T.Context() and T.Cleanup() on t (*homun.T) to a single attempt.
//
// Call finish() inside the attempt scope after SUT teardown (and before synctest.Test exits)
// to cancel the attempt context, run attempt-scoped cleanups in LIFO order, and restore outer
// T state. Call abort() outside synctest.Test if a bubble deadlock prevented finish() from
// running so outer T state is restored and unrun bubble cleanups are dropped without running
// outside the bubble.
var EnterAttemptScope func(t any, baseCtx context.Context) (
	finish func() (cleanupErrs []any, panicked bool, panicVal any, panicLoc string, panicStack string),
	abort func(),
)
