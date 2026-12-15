// Package testhook provides internal-only testing hooks between homun and its
// subpackage meta-tests (e.g. stateful_meta_test) without exposing raw tape types
// in homun's public API.
package testhook

import "github.com/ironpark/homun/internal/tape"

// TapeEvalResult holds detailed ModeShrink/ModeReplay diagnostics for meta-tests.
type TapeEvalResult struct {
	Outcome      tape.Outcome
	SchemaStatus tape.Outcome
	Sig          tape.FailureSig
	Canonical    []uint64
	ElementSpans [][2]int
	Logs         []string
}

// EvalShrinkTape is registered by package homun to evaluate a raw candidate tape in ModeShrink.
var EvalShrinkTape func(prop any, values []uint64) TapeEvalResult

// EvalStrictReplay is registered by package homun to evaluate an encoded replay string strictly.
var EvalStrictReplay func(propName string, prop any, encoded string) (TapeEvalResult, error)
