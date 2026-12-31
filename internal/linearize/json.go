package linearize

import (
	"encoding/json"
	"math"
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
	spanU := uint64(maxSeq) - uint64(minSeq)
	if spanU == 0 {
		spanU = 1
	}
	saturateDuration := func(ticks uint64) time.Duration {
		const maxTicks = uint64(math.MaxInt64 / int64(time.Millisecond))
		if ticks >= maxTicks {
			return time.Duration(maxTicks) * time.Millisecond
		}
		return time.Duration(ticks) * time.Millisecond
	}

	jOps := make([]jsonOp, len(ops))
	for i, op := range ops {
		var callTick uint64
		if op.CallSeq > minSeq {
			callTick = uint64(op.CallSeq) - uint64(minSeq)
		}
		var retTick uint64
		if op.ReturnSeq > minSeq {
			retTick = uint64(op.ReturnSeq) - uint64(minSeq)
		}
		if op.Incomplete {
			retTick = spanU + 1
			if retTick < spanU {
				retTick = ^uint64(0)
			}
		} else if retTick <= callTick {
			retTick = callTick + 1
			if retTick < callTick {
				retTick = ^uint64(0)
			}
		}
		jo := jsonOp{
			Location:   op.Location,
			Idx:        i,
			Worker:     op.Worker,
			Call:       saturateDuration(callTick),
			Return:     saturateDuration(retTick),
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
		Workers:       max(maxWorker+1, 0),
		Operations:    jOps,
		BestPrefix:    bestPrefix,
		Blocked:       blocked,
	}
	return json.MarshalIndent(out, "", "  ")
}
