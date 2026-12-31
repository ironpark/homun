package homun

import (
	"context"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
)

func init() {
	testhook.EvalShrinkTapeWithT = func(outer testing.TB, propAny any, values []uint64) testhook.TapeEvalResult {
		prop := propAny.(func(*T))
		src := tape.NewShrinkSource(values, tape.Limits{})
		out := runSingle(outer, "testhook", src, prop, nil)
		return buildHookResult(out, tape.OutcomePass)
	}
	testhook.EvalShrinkTape = func(propAny any, values []uint64) testhook.TapeEvalResult {
		return testhook.EvalShrinkTapeWithT(nil, propAny, values)
	}
	testhook.EvalStrictReplayWithLimits = func(propName string, propAny any, encoded string, maxDraws int, baseCtx context.Context) (testhook.TapeEvalResult, error) {
		prop := propAny.(func(*T))
		rd, err := tape.DecodeReplay(encoded, maxDraws)
		if err != nil {
			return testhook.TapeEvalResult{}, err
		}
		src := tape.NewReplaySource(rd.Values, tape.Limits{MaxDraws: maxDraws})
		wrapped := prop
		if baseCtx != nil {
			wrapped = func(h *T) {
				h.mu.Lock()
				h.baseCtx = baseCtx
				h.mu.Unlock()
				prop(h)
			}
		}
		out := runSingle(nil, propName, src, wrapped, nil)
		schema := src.ValidateReplay(rd.Count, rd.SchemaHash)
		return buildHookResult(out, schema), nil
	}
	testhook.EvalStrictReplay = func(propName string, propAny any, encoded string) (testhook.TapeEvalResult, error) {
		return testhook.EvalStrictReplayWithLimits(propName, propAny, encoded, 0, nil)
	}
	testhook.WarmupSyncTestWindows = func(outer *testing.T) {
		if runtime.GOOS == "windows" {
			syncTestWindowsInitOnce.Do(func() {
				synctest.Test(outer, func(*testing.T) {})
			})
		}
	}
	testhook.CancelContext = func(tAny any) {
		h, ok := tAny.(*T)
		if !ok || h == nil {
			return
		}
		h.mu.Lock()
		cancel := h.cancelCtx
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	testhook.EnterAttemptScope = func(tAny any, baseCtx context.Context) (
		finish func() (cleanupErrs []any, panicked bool, panicVal any, panicLoc string, panicStack string),
		abort func(),
	) {
		h := tAny.(*T)
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		h.mu.Lock()
		prevBaseCtx := h.baseCtx
		prevCtx := h.ctx
		prevCancel := h.cancelCtx
		prevCleanupsStarted := h.cleanupsStarted
		cleanupBase := len(h.cleanups)
		h.baseCtx = baseCtx
		h.ctx = nil
		h.cancelCtx = nil
		h.cleanupsStarted = false
		h.mu.Unlock()

		restored := false
		finish = func() (cleanupErrs []any, panicked bool, panicVal any, panicLoc string, panicStack string) {
			h.mu.Lock()
			if restored {
				h.mu.Unlock()
				return nil, false, nil, "", ""
			}
			h.cleanupsStarted = true
			cancel := h.cancelCtx
			h.mu.Unlock()

			defer func() {
				dropped := 0
				h.mu.Lock()
				if !restored {
					restored = true
					if len(h.cleanups) > cleanupBase {
						dropped = len(h.cleanups) - cleanupBase
						h.cleanups = h.cleanups[:cleanupBase]
					}
					h.baseCtx = prevBaseCtx
					h.ctx = prevCtx
					h.cancelCtx = prevCancel
					h.cleanupsStarted = prevCleanupsStarted
				}
				h.mu.Unlock()
				if dropped > 0 {
					h.Logf("homun: skipped %d late attempt-scoped Cleanup function(s) registered during teardown", dropped)
				}
			}()

			if cancel != nil {
				cancel()
			}
			cOut := h.runCleanupsSince(cleanupBase)
			return cOut.errors, cOut.panicked, cOut.panicVal, cOut.panicLoc, cOut.panicStack
		}
		abort = func() {
			dropped := 0
			h.mu.Lock()
			if restored {
				h.mu.Unlock()
				return
			}
			restored = true
			if len(h.cleanups) > cleanupBase {
				dropped = len(h.cleanups) - cleanupBase
				h.cleanups = h.cleanups[:cleanupBase]
			}
			h.baseCtx = prevBaseCtx
			h.ctx = prevCtx
			h.cancelCtx = prevCancel
			h.cleanupsStarted = prevCleanupsStarted
			h.mu.Unlock()
			if dropped > 0 {
				h.Logf("homun: skipped %d attempt-scoped Cleanup function(s) after synctest bubble deadlock", dropped)
			}
		}
		return finish, abort
	}
}

func buildHookResult(out runOutcome, schema tape.Outcome) testhook.TapeEvalResult {
	var spans [][2]int
	for _, sp := range out.spans {
		if sp.Kind == tape.SpanElement && sp.Parent == -1 && sp.Start < sp.End {
			spans = append(spans, [2]int{sp.Start, sp.End})
		}
	}
	return testhook.TapeEvalResult{
		Outcome:      out.outcome,
		SchemaStatus: schema,
		Sig:          out.sig,
		Canonical:    out.canonical,
		ElementSpans: spans,
		Logs:         out.payload.logs,
		FailMsgs:     out.payload.failMsgs,
		PanicVal:     out.payload.panicVal,
		PanicStack:   out.payload.panicStack,
	}
}
