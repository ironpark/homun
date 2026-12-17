package linearize

import (
	"encoding/json"
	"slices"
	"time"
)

type jsonOp struct {
	Idx        int           `json:"idx"`
	Worker     int           `json:"worker"`
	Call       time.Duration `json:"call"`
	Return     time.Duration `json:"return"`
	Label      string        `json:"label"`
	Incomplete bool          `json:"incomplete,omitempty"`
}

type jsonBlockedOp struct {
	OpIdx int    `json:"op_idx"`
	Err   string `json:"err"`
}

type jsonTrace struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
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

// MarshalTraceJSON encodes a concurrent history and its linearizability diagnostic result
// into the homun.trace.v1 JSON schema consumed by `homun ui`.
func MarshalTraceJSON[M any](title, replayToken, failure string, ops []Op[M], checked bool, res Result[M]) ([]byte, error) {
	verdict := "not-checked"
	reason := failure
	if checked {
		verdict = res.Verdict.String()
		if res.Reason != "" {
			reason = res.Reason
		}
	}

	var minSeq, maxSeq int64
	maxWorker := -1
	for i, op := range ops {
		if i == 0 || op.CallSeq < minSeq {
			minSeq = op.CallSeq
		}
		end := op.ReturnSeq
		if op.Incomplete || end < op.CallSeq {
			end = op.CallSeq
		}
		if i == 0 || end > maxSeq {
			maxSeq = end
		}
		if op.Worker > maxWorker {
			maxWorker = op.Worker
		}
	}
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
		jOps[i] = jsonOp{
			Idx:        i,
			Worker:     op.Worker,
			Call:       time.Duration(callTick) * time.Millisecond,
			Return:     time.Duration(retTick) * time.Millisecond,
			Label:      sanitizeASCIIInline(op.Desc),
			Incomplete: op.Incomplete,
		}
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
