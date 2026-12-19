package linearize

import (
	"encoding/json"
	"slices"
	"time"
)

type jsonOp struct {
	Location   string         `json:"location,omitempty"`
	Idx        int            `json:"idx"`
	Worker     int            `json:"worker"`
	Call       time.Duration  `json:"call"`
	Return     time.Duration  `json:"return"`
	CallAt     *time.Duration `json:"call_at,omitempty"`
	ReturnAt   *time.Duration `json:"return_at,omitempty"`
	Label      string         `json:"label"`
	Incomplete bool           `json:"incomplete,omitempty"`
}

type jsonBlockedOp struct {
	OpIdx int    `json:"op_idx"`
	Err   string `json:"err"`
}

type jsonTrace struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
	Clock         string          `json:"clock,omitempty"`
	Title         string          `json:"title,omitempty"`
	Verdict       string          `json:"verdict"`
	Reason        string          `json:"reason,omitempty"`
	Failure       string          `json:"failure,omitempty"`
	ReplayToken   string          `json:"replay_token,omitempty"`
	Workers       int             `json:"workers"`
	Operations    []jsonOp        `json:"operations"`
	BestPrefix    []int           `json:"best_prefix,omitempty"`
	Blocked       []jsonBlockedOp `json:"blocked,omitempty"`
}

// TraceJSONOptions customizes optional metadata emitted in homun.trace.v1 linearize JSON.
type TraceJSONOptions struct {
	// Clock identifies the time base of CallAt/ReturnAt (e.g. "virtual" for sim.Network.Elapsed).
	// When empty, CallAt/ReturnAt are omitted and output is byte-identical to legacy linearize traces.
	Clock string
	// Horizon is the captured simulation virtual time used as ReturnAt for incomplete operations
	// when Clock != "".
	Horizon time.Duration
}

// MarshalTraceJSON encodes a concurrent history and its linearizability diagnostic result
// into the homun.trace.v1 JSON schema consumed by `homun ui`.
func MarshalTraceJSON[M any](title, replayToken, failure string, ops []Op[M], checked bool, res Result[M]) ([]byte, error) {
	return MarshalTraceJSONWithOptions(title, replayToken, failure, ops, checked, res, TraceJSONOptions{})
}

// MarshalTraceJSONWithOptions encodes a concurrent history with optional virtual-time alignment metadata.
func MarshalTraceJSONWithOptions[M any](title, replayToken, failure string, ops []Op[M], checked bool, res Result[M], opts TraceJSONOptions) ([]byte, error) {
	verdict := "not-checked"
	reason := failure
	if checked {
		verdict = res.Verdict.String()
		if res.Reason != "" {
			reason = res.Reason
		}
	}

	stats := computeHistoryStats(ops)
	minSeq, maxSeq := stats.minSeq, stats.maxSeq
	maxWorker := stats.maxWorker
	if maxSeq <= minSeq {
		maxSeq = minSeq + 1
	}

	jOps := make([]jsonOp, len(ops))
	for i, op := range ops {
		callTick := op.CallSeq - minSeq
		retTick := op.ReturnSeq - minSeq
		if op.Incomplete {
			retTick = maxSeq - minSeq + 1
		} else if retTick <= callTick {
			retTick = callTick + 1
		}
		jo := jsonOp{
			Location:   op.Location,
			Idx:        i,
			Worker:     op.Worker,
			Call:       time.Duration(callTick) * time.Millisecond,
			Return:     time.Duration(retTick) * time.Millisecond,
			Label:      sanitizeASCIIInline(op.Desc),
			Incomplete: op.Incomplete,
		}
		if opts.Clock != "" {
			ca := op.CallAt
			ra := op.ReturnAt
			if op.Incomplete {
				ra = max(opts.Horizon, ca)
			}
			jo.CallAt = &ca
			jo.ReturnAt = &ra
		}
		jOps[i] = jo
	}

	var blocked []jsonBlockedOp
	var bestPrefix []int
	if checked && res.Verdict == NonLinearizable {
		bestPrefix = slices.Clone(res.BestPrefix)
		if len(res.Blocked) > 0 {
			blocked = make([]jsonBlockedOp, len(res.Blocked))
			for i, b := range res.Blocked {
				blocked[i] = jsonBlockedOp{OpIdx: b.OpIdx, Err: b.Err}
			}
		}
	} else if checked && res.Verdict == Linearizable {
		bestPrefix = slices.Clone(res.Order)
	}

	out := jsonTrace{
		SchemaVersion: 1,
		Kind:          "linearize",
		Clock:         opts.Clock,
		Title:         title,
		Verdict:       verdict,
		Reason:        reason,
		Failure:       failure,
		ReplayToken:   replayToken,
		Workers:       maxWorker + 1,
		Operations:    jOps,
		BestPrefix:    bestPrefix,
		Blocked:       blocked,
	}
	return json.MarshalIndent(out, "", "  ")
}
