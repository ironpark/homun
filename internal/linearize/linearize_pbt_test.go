package linearize_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/linearize"
)

// kvModel is a compact 2-key integer KV store supporting Read, Write, and CAS.
type kvModel [2]int

func cloneKV(m kvModel) kvModel    { return m }
func equalKV(a, b kvModel) bool    { return a == b }
func constHashKV(_ kvModel) uint64 { return 0 }

func hashKV(m kvModel) uint64 {
	const offset64 uint64 = 14695981039346656037
	const prime64 uint64 = 1099511628211
	h := offset64
	h ^= uint64(m[0])
	h *= prime64
	h ^= uint64(m[1])
	h *= prime64
	return h
}

type kvOpKind uint8

const (
	kvRead kvOpKind = iota
	kvWrite
	kvCAS
)

type kvOpSpec struct {
	worker     int
	callSeq    int64
	returnSeq  int64
	callAt     time.Duration
	returnAt   time.Duration
	incomplete bool
	kind       kvOpKind
	key        int
	val        int
	newVal     int
	gotVal     int
	gotOK      bool
	descSuffix string
}

func (sp kvOpSpec) buildOp(id int) linearize.Op[kvModel] {
	switch sp.kind {
	case kvRead:
		k, want := sp.key, sp.gotVal
		return linearize.Op[kvModel]{
			ID:         id,
			Worker:     sp.worker,
			CallSeq:    sp.callSeq,
			ReturnSeq:  sp.returnSeq,
			CallAt:     sp.callAt,
			ReturnAt:   sp.returnAt,
			Incomplete: sp.incomplete,
			Desc:       fmt.Sprintf("Read(k%d)->%d%s", k, want, sp.descSuffix),
			Step: func(m *kvModel) error {
				if m[k] != want {
					return fmt.Errorf("read k%d: model=%d observed=%d", k, m[k], want)
				}
				return nil
			},
		}
	case kvWrite:
		k, v := sp.key, sp.val
		return linearize.Op[kvModel]{
			ID:         id,
			Worker:     sp.worker,
			CallSeq:    sp.callSeq,
			ReturnSeq:  sp.returnSeq,
			CallAt:     sp.callAt,
			ReturnAt:   sp.returnAt,
			Incomplete: sp.incomplete,
			Desc:       fmt.Sprintf("Write(k%d,%d)%s", k, v, sp.descSuffix),
			Step: func(m *kvModel) error {
				m[k] = v
				return nil
			},
		}
	default: // kvCAS
		k, oldV, newV, wantOK := sp.key, sp.val, sp.newVal, sp.gotOK
		return linearize.Op[kvModel]{
			ID:         id,
			Worker:     sp.worker,
			CallSeq:    sp.callSeq,
			ReturnSeq:  sp.returnSeq,
			CallAt:     sp.callAt,
			ReturnAt:   sp.returnAt,
			Incomplete: sp.incomplete,
			Desc:       fmt.Sprintf("CAS(k%d,%d->%d)->%t%s", k, oldV, newV, wantOK, sp.descSuffix),
			Step: func(m *kvModel) error {
				actualOK := m[k] == oldV
				if actualOK != wantOK {
					return fmt.Errorf("cas k%d (%d->%d): model=%d ok=%t observed=%t", k, oldV, newV, m[k], actualOK, wantOK)
				}
				if actualOK {
					m[k] = newV
				}
				return nil
			},
		}
	}
}

// simulateObserved fills in Read/CAS return values along a chosen valid linearization
// point schedule respecting real-time order.
func simulateObserved(s *homun.Source, specs []kvOpSpec) {
	type linEntry struct {
		idx     int
		linPt   int64
		include bool
	}
	var maxRet int64
	for _, sp := range specs {
		if sp.returnSeq > maxRet {
			maxRet = sp.returnSeq
		}
		if sp.callSeq > maxRet {
			maxRet = sp.callSeq
		}
	}
	entries := make([]linEntry, len(specs))
	for i, sp := range specs {
		if sp.incomplete {
			inc := s.Draw(gen.Bool())
			pt := s.Draw(gen.IntRange(int(sp.callSeq), int(maxRet)+2))
			entries[i] = linEntry{idx: i, linPt: int64(pt), include: inc}
		} else {
			pt := s.Draw(gen.IntRange(int(sp.callSeq), int(sp.returnSeq)))
			entries[i] = linEntry{idx: i, linPt: int64(pt), include: true}
		}
	}
	slices.SortFunc(entries, func(a, b linEntry) int {
		if c := cmp.Compare(a.linPt, b.linPt); c != 0 {
			return c
		}
		if c := cmp.Compare(specs[a.idx].callSeq, specs[b.idx].callSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})

	var m kvModel
	for _, e := range entries {
		if !e.include {
			continue
		}
		sp := &specs[e.idx]
		switch sp.kind {
		case kvRead:
			sp.gotVal = m[sp.key]
		case kvWrite:
			m[sp.key] = sp.val
		case kvCAS:
			if m[sp.key] == sp.val {
				m[sp.key] = sp.newVal
				sp.gotOK = true
			} else {
				sp.gotOK = false
			}
		}
	}
}

// genConcurrentHistory generates a 2-3 worker, 3-10 op concurrent KV history with
// per-worker sequentiality, cross-worker overlapping intervals, and optional incomplete ops.
func genConcurrentHistory(allowIncomplete bool, biasConflicting bool) homun.Gen[[]linearize.Op[kvModel]] {
	return homun.Custom(func(s *homun.Source) []linearize.Op[kvModel] {
		numWorkers := s.Draw(gen.IntRange(2, 3))
		numOps := s.Draw(gen.IntRange(3, 10))

		// Assign each op to a worker, preserving strict per-worker real-time sequentiality
		// so uncached DFS explores at most C(10; 4,3,3) = 4,200 schedules (fast & definitive).
		workerNextSeq := make([]int64, numWorkers)
		for w := range numWorkers {
			workerNextSeq[w] = int64(s.Draw(gen.IntRange(0, 4)))
		}
		lastOpByWorker := make([]int, numWorkers)
		for w := range numWorkers {
			lastOpByWorker[w] = -1
		}

		specs := make([]kvOpSpec, numOps)
		for i := range numOps {
			w := s.Draw(gen.IntRange(0, numWorkers-1))
			gap := int64(s.Draw(gen.IntRange(0, 2)))
			call := workerNextSeq[w] + gap
			dur := int64(s.Draw(gen.IntRange(0, 6)))
			ret := call + dur
			workerNextSeq[w] = ret + 1

			kind := kvOpKind(s.Draw(gen.IntRange(0, 2)))
			key := s.Draw(gen.IntRange(0, 1))
			val := s.Draw(gen.IntRange(0, 2))
			newVal := s.Draw(gen.IntRange(0, 2))

			specs[i] = kvOpSpec{
				worker:    w,
				callSeq:   call,
				returnSeq: ret,
				callAt:    time.Duration(call) * time.Millisecond,
				returnAt:  time.Duration(ret) * time.Millisecond,
				kind:      kind,
				key:       key,
				val:       val,
				newVal:    newVal,
			}
			lastOpByWorker[w] = i
		}

		if allowIncomplete {
			for w := range numWorkers {
				if idx := lastOpByWorker[w]; idx >= 0 && s.Draw(gen.IntRange(0, 3)) == 1 {
					specs[idx].incomplete = true
					specs[idx].returnSeq = 0
				}
			}
		}

		var mode int
		if biasConflicting {
			mode = s.Draw(gen.OneOf(0, 1, 1, 2))
		} else {
			mode = s.Draw(gen.OneOf(0, 1, 2))
		}

		switch mode {
		case 0:
			// Genuinely linearizable simulated history.
			simulateObserved(s, specs)
		case 1:
			// Near-miss: simulate valid observations, then corrupt 1-2 completed ops.
			simulateObserved(s, specs)
			corruptCount := s.Draw(gen.IntRange(1, 2))
			for range corruptCount {
				target := s.Draw(gen.IntRange(0, numOps-1))
				sp := &specs[target]
				switch sp.kind {
				case kvRead:
					sp.gotVal = (sp.gotVal + 1 + s.Draw(gen.IntRange(0, 1))) % 3
				case kvCAS:
					sp.gotOK = !sp.gotOK
				case kvWrite:
					// Convert a write into a conflicting read on the same interval.
					sp.kind = kvRead
					sp.gotVal = (sp.val + 1) % 3
				}
			}
		default:
			// Unconstrained random return observations.
			for i := range specs {
				specs[i].gotVal = s.Draw(gen.IntRange(0, 2))
				specs[i].gotOK = s.Draw(gen.Bool())
			}
		}

		ops := make([]linearize.Op[kvModel], numOps)
		for i, sp := range specs {
			ops[i] = sp.buildOp(i)
		}
		return ops
	})
}

// verifyWitnessOrder independently validates that order is a legal linearization of ops.
func verifyWitnessOrder(t *homun.T, ops []linearize.Op[kvModel], res linearize.Result[kvModel]) {
	n := len(ops)
	seen := make([]bool, n)
	posOf := make([]int, n)
	for i := range posOf {
		posOf[i] = -1
	}
	var m kvModel
	for step, idx := range res.Order {
		if idx < 0 || idx >= n {
			t.Fatalf("witness Order[%d] out of range: %d (n=%d)", step, idx, n)
		}
		if seen[idx] {
			t.Fatalf("witness Order contains duplicate op index %d", idx)
		}
		seen[idx] = true
		posOf[idx] = step
		if err := ops[idx].Step(&m); err != nil {
			t.Fatalf("witness Order[%d]=op%d (%s) failed Step: %v", step, idx, ops[idx].Desc, err)
		}
	}
	for i, op := range ops {
		if !op.Incomplete && !seen[i] {
			t.Fatalf("completed op %d (%s) missing from witness Order %v", i, op.Desc, res.Order)
		}
	}
	for i := range n {
		if ops[i].Incomplete {
			continue
		}
		for j := range n {
			if posOf[j] < 0 {
				continue
			}
			if ops[i].ReturnSeq < ops[j].CallSeq && posOf[i] > posOf[j] {
				t.Fatalf("witness Order violated real-time precedence: op%d [%d..%d] at pos %d after op%d [%d..?] at pos %d",
					i, ops[i].CallSeq, ops[i].ReturnSeq, posOf[i], j, ops[j].CallSeq, posOf[j])
			}
		}
	}
	if m != res.FinalModel {
		t.Fatalf("witness FinalModel mismatch: replayed=%v res=%v", m, res.FinalModel)
	}
}

func hasOverlap(ops []linearize.Op[kvModel]) bool {
	for i := range ops {
		for j := i + 1; j < len(ops); j++ {
			a, b := ops[i], ops[j]
			if a.Incomplete || b.Incomplete {
				return true
			}
			if a.CallSeq <= b.ReturnSeq && b.CallSeq <= a.ReturnSeq {
				return true
			}
		}
	}
	return false
}

func hasIncomplete(ops []linearize.Op[kvModel]) bool {
	for _, op := range ops {
		if op.Incomplete {
			return true
		}
	}
	return false
}

func TestLinearizeMemoizationParityPBT(t *testing.T) {
	histGen := genConcurrentHistory(true, false)

	homun.Check(t, func(t *homun.T) {
		ops := t.Draw("ops", histGen)

		cfgHash := linearize.Config[kvModel]{
			InitModel:  kvModel{},
			CloneModel: cloneKV,
			EqualModel: equalKV,
			HashModel:  hashKV,
		}
		cfgConstHash := linearize.Config[kvModel]{
			InitModel:  kvModel{},
			CloneModel: cloneKV,
			EqualModel: equalKV,
			HashModel:  constHashKV,
		}
		cfgNoCache := linearize.Config[kvModel]{
			InitModel:  kvModel{},
			CloneModel: cloneKV,
		}

		resHash := linearize.Check(ops, cfgHash)
		resConst := linearize.Check(ops, cfgConstHash)
		resNoCache := linearize.Check(ops, cfgNoCache)

		if resHash.Verdict == linearize.Unknown {
			t.Fatalf("unexpected Unknown with HashModel+EqualModel: %s\n%s", resHash.Reason, linearize.FormatTimeline(ops))
		}
		if resConst.Verdict == linearize.Unknown {
			t.Fatalf("unexpected Unknown with constant HashModel: %s\n%s", resConst.Reason, linearize.FormatTimeline(ops))
		}
		if resNoCache.Verdict == linearize.Unknown {
			t.Fatalf("unexpected Unknown without memoization: %s\n%s", resNoCache.Reason, linearize.FormatTimeline(ops))
		}

		if resHash.Verdict != resNoCache.Verdict {
			t.Fatalf("memoization parity mismatch (hash=%s vs nocache=%s)\n%s",
				resHash.Verdict, resNoCache.Verdict, linearize.FormatTimeline(ops))
		}
		if resConst.Verdict != resNoCache.Verdict {
			t.Fatalf("constant-hash parity mismatch (constHash=%s vs nocache=%s)\n%s",
				resConst.Verdict, resNoCache.Verdict, linearize.FormatTimeline(ops))
		}

		if resHash.Verdict == linearize.Linearizable {
			verifyWitnessOrder(t, ops, resHash)
			verifyWitnessOrder(t, ops, resNoCache)
		}

		t.Cover("linearizable", 20, resHash.Verdict == linearize.Linearizable)
		t.Cover("non_linearizable", 20, resHash.Verdict == linearize.NonLinearizable)
		t.Cover("has_incomplete", 15, hasIncomplete(ops))
		t.Cover("has_overlap", 30, hasOverlap(ops))
	}, homun.WithChecks(200), homun.WithNoCache())
}

func TestLinearizeSequentialSoundnessAndBestPrefixPBT(t *testing.T) {
	t.Run("SequentialSoundness", func(t *testing.T) {
		seqGen := homun.Custom(func(s *homun.Source) []linearize.Op[kvModel] {
			n := s.Draw(gen.IntRange(1, 10))
			numWorkers := s.Draw(gen.IntRange(1, 3))
			specs := make([]kvOpSpec, n)

			var cursor int64
			for i := range n {
				call := cursor + int64(s.Draw(gen.IntRange(1, 3)))
				ret := call + int64(s.Draw(gen.IntRange(0, 3)))
				cursor = ret
				specs[i] = kvOpSpec{
					worker:    s.Draw(gen.IntRange(0, numWorkers-1)),
					callSeq:   call,
					returnSeq: ret,
					kind:      kvOpKind(s.Draw(gen.IntRange(0, 2))),
					key:       s.Draw(gen.IntRange(0, 1)),
					val:       s.Draw(gen.IntRange(0, 2)),
					newVal:    s.Draw(gen.IntRange(0, 2)),
				}
			}
			// Optional trailing incomplete operation (still strictly after all prior ReturnSeq).
			if s.Draw(gen.IntRange(0, 3)) == 1 {
				specs[n-1].incomplete = true
				specs[n-1].returnSeq = 0
			}

			// Mix valid sequential runs and corrupted runs.
			if s.Draw(gen.Bool()) {
				simulateObserved(s, specs)
				if s.Draw(gen.Bool()) {
					// Corrupt one operation.
					idx := s.Draw(gen.IntRange(0, n-1))
					switch specs[idx].kind {
					case kvRead:
						specs[idx].gotVal = (specs[idx].gotVal + 1) % 3
					case kvCAS:
						specs[idx].gotOK = !specs[idx].gotOK
					case kvWrite:
						specs[idx].kind = kvRead
						specs[idx].gotVal = (specs[idx].val + 1) % 3
					}
				}
			} else {
				for i := range specs {
					specs[i].gotVal = s.Draw(gen.IntRange(0, 2))
					specs[i].gotOK = s.Draw(gen.Bool())
				}
			}

			ops := make([]linearize.Op[kvModel], n)
			for i, sp := range specs {
				ops[i] = sp.buildOp(i)
			}
			return ops
		})

		homun.Check(t, func(t *homun.T) {
			ops := t.Draw("seq_ops", seqGen)

			// Direct sequential oracle: completed ops MUST execute strictly in index order.
			// An optional trailing incomplete op is strictly after all completed ops and can be omitted.
			var directModel kvModel
			directOK := true
			numCompleted := 0
			for _, op := range ops {
				if op.Incomplete {
					continue
				}
				numCompleted++
				if err := op.Step(&directModel); err != nil {
					directOK = false
					break
				}
			}

			cfg := linearize.Config[kvModel]{
				InitModel:  kvModel{},
				CloneModel: cloneKV,
				EqualModel: equalKV,
				HashModel:  hashKV,
			}
			res := linearize.Check(ops, cfg)
			if res.Verdict == linearize.Unknown {
				t.Fatalf("unexpected Unknown on sequential history: %s", res.Reason)
			}
			gotOK := res.Verdict == linearize.Linearizable
			if gotOK != directOK {
				t.Fatalf("sequential soundness mismatch: linearize.Check=%s directOK=%v\n%s",
					res.Verdict, directOK, linearize.FormatTimelineWithResult(ops, res))
			}
			if gotOK {
				verifyWitnessOrder(t, ops, res)
				// Verify completed ops appear in exact sequential order 0..numCompleted-1.
				compSeen := 0
				for _, idx := range res.Order {
					if !ops[idx].Incomplete {
						if idx != compSeen {
							t.Fatalf("sequential witness out of order: got op%d at completed pos %d (order=%v)", idx, compSeen, res.Order)
						}
						compSeen++
					}
				}
				if compSeen != numCompleted {
					t.Fatalf("completed op count mismatch: got %d want %d", compSeen, numCompleted)
				}
			}

			t.Cover("seq_linearizable", 20, directOK)
			t.Cover("seq_non_linearizable", 20, !directOK)
		}, homun.WithPropID("sequential_soundness"), homun.WithChecks(200), homun.WithNoCache())
	})

	t.Run("BestPrefixAndBlocked", func(t *testing.T) {
		histGen := genConcurrentHistory(true, true)

		homun.Check(t, func(t *homun.T) {
			ops := t.Draw("ops", histGen)
			cfg := linearize.Config[kvModel]{
				InitModel:  kvModel{},
				CloneModel: cloneKV,
				EqualModel: equalKV,
				HashModel:  hashKV,
			}
			res := linearize.Check(ops, cfg)
			if res.Verdict == linearize.Unknown {
				t.Fatalf("unexpected Unknown: %s", res.Reason)
			}

			isNonLin := res.Verdict == linearize.NonLinearizable
			t.Cover("linearizable", 15, !isNonLin)
			t.Cover("non_linearizable", 30, isNonLin)
			t.Cover("non_empty_best_prefix", 15, isNonLin && len(res.BestPrefix) > 0)
			t.Cover("has_blocked", 20, isNonLin && len(res.Blocked) > 0)
			t.Cover("has_incomplete", 15, hasIncomplete(ops))

			if !isNonLin {
				return
			}

			// 1. Re-running linearize.Check on BestPrefix alone MUST be Linearizable.
			prefixOps := make([]linearize.Op[kvModel], len(res.BestPrefix))
			for i, idx := range res.BestPrefix {
				if idx < 0 || idx >= len(ops) {
					t.Fatalf("BestPrefix[%d]=%d out of bounds (n=%d)", i, idx, len(ops))
				}
				prefixOps[i] = ops[idx]
			}
			prefixRes := linearize.Check(prefixOps, cfg)
			if prefixRes.Verdict != linearize.Linearizable {
				t.Fatalf("BestPrefix alone is not linearizable (verdict=%s, reason=%s)\nfull:\n%s",
					prefixRes.Verdict, prefixRes.Reason, linearize.FormatTimelineWithResult(ops, res))
			}

			// 2. Adding any Blocked op (or all Blocked ops) to BestPrefix MUST NOT be linearizable.
			for _, bo := range res.Blocked {
				if bo.OpIdx < 0 || bo.OpIdx >= len(ops) {
					t.Fatalf("Blocked OpIdx=%d out of bounds (n=%d)", bo.OpIdx, len(ops))
				}
				withOne := append(slices.Clone(prefixOps), ops[bo.OpIdx])
				oneRes := linearize.Check(withOne, cfg)
				if oneRes.Verdict != linearize.NonLinearizable {
					t.Fatalf("BestPrefix + Blocked op%d (%s) unexpectedly got %s (expected NonLinearizable)\nfull:\n%s",
						bo.OpIdx, ops[bo.OpIdx].Desc, oneRes.Verdict, linearize.FormatTimelineWithResult(ops, res))
				}
			}
			if len(res.Blocked) > 1 {
				withAll := slices.Clone(prefixOps)
				for _, bo := range res.Blocked {
					withAll = append(withAll, ops[bo.OpIdx])
				}
				allRes := linearize.Check(withAll, cfg)
				if allRes.Verdict != linearize.NonLinearizable {
					t.Fatalf("BestPrefix + all Blocked ops unexpectedly got %s (expected NonLinearizable)\nfull:\n%s",
						allRes.Verdict, linearize.FormatTimelineWithResult(ops, res))
				}
			}
		}, homun.WithPropID("best_prefix_and_blocked"), homun.WithChecks(200), homun.WithNoCache())
	})
}

func TestTimelineExportNoPanicAndValidJSONPBT(t *testing.T) {
	histGen := genConcurrentHistory(true, true)
	edgeStrGen := gen.OneOfGen(
		gen.Const(""),
		gen.StringAlphaNum(0, 24),
		gen.StringUTF8Edge(0, 24),
		gen.OneOf(
			`<script>alert("xss")</script>`,
			"line1\nline2\r\n\t\x00\x1f",
			`"quoted" & <tag> \backslash`,
		),
	)

	homun.Check(t, func(t *homun.T) {
		var ops []linearize.Op[kvModel]
		if t.Draw("non_empty", gen.IntRange(0, 9)) > 0 {
			ops = t.Draw("ops", histGen)
			// Inject arbitrary edge-case characters into operation descriptions.
			for i := range ops {
				if t.Draw("fuzz_desc", gen.IntRange(0, 3)) == 1 {
					ops[i].Desc += " " + t.Draw("desc_extra", edgeStrGen)
				}
			}
		}

		title := t.Draw("title", edgeStrGen)
		replayToken := t.Draw("replay_token", edgeStrGen)
		failure := t.Draw("failure", edgeStrGen)
		prefixLogs := t.Draw("prefix_logs", gen.SliceOf(edgeStrGen, 0, 3))
		checked := t.Draw("checked", gen.Bool())
		horizonMs := t.Draw("horizon_ms", gen.IntRange(0, 50))

		var res linearize.Result[kvModel]
		if checked {
			res = linearize.Check(ops, linearize.Config[kvModel]{
				InitModel:  kvModel{},
				CloneModel: cloneKV,
				EqualModel: equalKV,
				HashModel:  hashKV,
			})
		}

		// 1. ASCII timeline formatting.
		asciiPlain := linearize.FormatTimeline(ops)
		if asciiPlain == "" {
			t.Fatal("FormatTimeline returned empty string")
		}
		asciiRes := linearize.FormatTimelineWithResult(ops, res)
		if asciiRes == "" {
			t.Fatal("FormatTimelineWithResult returned empty string")
		}

		// 2. JSON trace export (default and virtual-clock options) with full structural validation.
		type decodedOp struct {
			Idx        int            `json:"idx"`
			Worker     int            `json:"worker"`
			Call       time.Duration  `json:"call"`
			Return     time.Duration  `json:"return"`
			CallAt     *time.Duration `json:"call_at"`
			ReturnAt   *time.Duration `json:"return_at"`
			Incomplete bool           `json:"incomplete"`
		}
		type decodedTrace struct {
			SchemaVersion int         `json:"schema_version"`
			Kind          string      `json:"kind"`
			Clock         *string     `json:"clock"`
			Verdict       string      `json:"verdict"`
			Operations    []decodedOp `json:"operations"`
		}

		wantVerdict := "not-checked"
		if checked {
			wantVerdict = res.Verdict.String()
		}

		rawJSON, err := linearize.MarshalTraceJSON(title, replayToken, failure, ops, checked, res)
		if err != nil {
			t.Fatalf("MarshalTraceJSON returned error: %v", err)
		}
		var plainDoc decodedTrace
		if err := json.Unmarshal(rawJSON, &plainDoc); err != nil {
			t.Fatalf("MarshalTraceJSON invalid JSON: %v\n%s", err, string(rawJSON))
		}
		if plainDoc.SchemaVersion != 1 || plainDoc.Kind != "linearize" {
			t.Fatalf("MarshalTraceJSON header mismatch: version=%d kind=%q", plainDoc.SchemaVersion, plainDoc.Kind)
		}
		if plainDoc.Verdict != wantVerdict {
			t.Fatalf("MarshalTraceJSON verdict = %q, want %q", plainDoc.Verdict, wantVerdict)
		}
		if plainDoc.Clock != nil {
			t.Fatalf("MarshalTraceJSON unexpectedly emitted clock=%q", *plainDoc.Clock)
		}
		if len(plainDoc.Operations) != len(ops) {
			t.Fatalf("MarshalTraceJSON operations len = %d, want %d", len(plainDoc.Operations), len(ops))
		}
		for i, jop := range plainDoc.Operations {
			if jop.CallAt != nil || jop.ReturnAt != nil {
				t.Fatalf("MarshalTraceJSON op[%d] unexpectedly set call_at=%v return_at=%v", i, jop.CallAt, jop.ReturnAt)
			}
		}

		horizon := time.Duration(horizonMs) * time.Millisecond
		rawVirtJSON, err := linearize.MarshalTraceJSONWithOptions(title, replayToken, failure, ops, checked, res, linearize.TraceJSONOptions{
			Clock:   "virtual",
			Horizon: horizon,
		})
		if err != nil {
			t.Fatalf("MarshalTraceJSONWithOptions returned error: %v", err)
		}
		var virtDoc decodedTrace
		if err := json.Unmarshal(rawVirtJSON, &virtDoc); err != nil {
			t.Fatalf("MarshalTraceJSONWithOptions invalid JSON: %v\n%s", err, string(rawVirtJSON))
		}
		if virtDoc.SchemaVersion != 1 || virtDoc.Kind != "linearize" || virtDoc.Verdict != wantVerdict {
			t.Fatalf("MarshalTraceJSONWithOptions header mismatch: %+v (want verdict %q)", virtDoc, wantVerdict)
		}
		if virtDoc.Clock == nil || *virtDoc.Clock != "virtual" {
			t.Fatalf("MarshalTraceJSONWithOptions clock = %v, want \"virtual\"", virtDoc.Clock)
		}
		if len(virtDoc.Operations) != len(ops) {
			t.Fatalf("MarshalTraceJSONWithOptions operations len = %d, want %d", len(virtDoc.Operations), len(ops))
		}
		for i, jop := range virtDoc.Operations {
			if jop.CallAt == nil || jop.ReturnAt == nil {
				t.Fatalf("MarshalTraceJSONWithOptions op[%d] missing call_at/return_at", i)
			}
			if *jop.CallAt != ops[i].CallAt {
				t.Fatalf("op[%d] call_at = %v, want %v", i, *jop.CallAt, ops[i].CallAt)
			}
			wantRetAt := ops[i].ReturnAt
			if ops[i].Incomplete {
				wantRetAt = max(horizon, ops[i].CallAt)
			}
			if *jop.ReturnAt != wantRetAt {
				t.Fatalf("op[%d] (incomplete=%v) return_at = %v, want %v", i, ops[i].Incomplete, *jop.ReturnAt, wantRetAt)
			}
		}

		// 3. HTML timeline export.
		htmlOut := linearize.FormatHTMLTimeline(title, prefixLogs, ops, checked, res)
		if !strings.HasPrefix(htmlOut, "<!DOCTYPE html>") || !strings.Contains(htmlOut, "</html>") {
			t.Fatalf("FormatHTMLTimeline missing HTML framing (len=%d)", len(htmlOut))
		}
		if strings.Contains(htmlOut, "<script>") {
			t.Fatalf("FormatHTMLTimeline failed to HTML-escape <script> tag")
		}

		t.Cover("empty_history", 5, len(ops) == 0)
		t.Cover("unchecked_export", 20, !checked)
		t.Cover("checked_linearizable", 10, checked && res.Verdict == linearize.Linearizable)
		t.Cover("checked_non_linearizable", 15, checked && res.Verdict == linearize.NonLinearizable)
	}, homun.WithChecks(150), homun.WithNoCache())
}
