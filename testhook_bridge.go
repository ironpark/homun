package homun

import (
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
)

func init() {
	testhook.EvalShrinkTape = func(propAny any, values []uint64) testhook.TapeEvalResult {
		prop := propAny.(func(*T))
		src := tape.NewShrinkSource(values, tape.Limits{})
		out := runSingle(nil, "testhook", src, prop, nil)
		return buildHookResult(out, tape.OutcomePass)
	}
	testhook.EvalStrictReplay = func(propName string, propAny any, encoded string) (testhook.TapeEvalResult, error) {
		prop := propAny.(func(*T))
		rd, err := tape.DecodeReplay(encoded, tape.DefaultMaxDraws)
		if err != nil {
			return testhook.TapeEvalResult{}, err
		}
		src := tape.NewReplaySource(rd.Values, tape.Limits{})
		out := runSingle(nil, propName, src, prop, nil)
		schema := src.ValidateReplay(rd.Count, rd.SchemaHash)
		return buildHookResult(out, schema), nil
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
	}
}
