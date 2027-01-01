package linearize

import (
	"fmt"
	"testing"
)

func regWrite(v int) func(*int) error {
	return func(m *int) error {
		*m = v
		return nil
	}
}

func regRead(expect int) func(*int) error {
	return func(m *int) error {
		if *m != expect {
			return fmt.Errorf("read %d != model %d", expect, *m)
		}
		return nil
	}
}

func cloneInt(v int) int     { return v }
func equalInt(a, b int) bool { return a == b }
func hashInt(v int) uint64   { return uint64(v) }

func TestConsistencyModels_LinearizableVsSequentialVsCausal(t *testing.T) {
	// Stale cross-worker read after a completed write:
	//   W0: Write(1) [Call=1, Ret=2]
	//   W1: Read()->0 [Call=3, Ret=4]
	// Linearizability: INVALID (Write returned before Read started).
	// Sequential: VALID ([Read()->0, Write(1)] preserves per-worker order).
	// Causal (no explicit dep): VALID.
	// Causal (Read depends on Write): INVALID!
	baseOps := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "W(1)", Step: regWrite(1)},
		{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Desc: "R()->0", Step: regRead(0)},
	}

	lin := Check(baseOps, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencyLinearizable})
	if lin.Verdict != NonLinearizable {
		t.Fatalf("Linearizable verdict=%s, want NonLinearizable", lin.Verdict)
	}

	seq := Check(baseOps, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencySequential})
	if seq.Verdict != Linearizable {
		t.Fatalf("Sequential verdict=%s (%s), want Linearizable", seq.Verdict, seq.Reason)
	}

	causalNoDep := Check(baseOps, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencyCausal})
	if causalNoDep.Verdict != Linearizable {
		t.Fatalf("Causal (no dep) verdict=%s, want Linearizable", causalNoDep.Verdict)
	}

	causalWithDep := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "W(1)", Step: regWrite(1)},
		{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Deps: []int{0}, Desc: "R()->0", Step: regRead(0)},
	}
	resDep := Check(causalWithDep, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencyCausal})
	if resDep.Verdict != NonLinearizable {
		t.Fatalf("Causal (with dep W->R) verdict=%s, want NonLinearizable", resDep.Verdict)
	}
}

func TestConsistencySequential_PreservesPerWorkerProgramOrder(t *testing.T) {
	// Same worker W0 writes 1 then reads 0 -> invalid even under Sequential Consistency!
	ops := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "W(1)", Step: regWrite(1)},
		{ID: 1, Worker: 0, CallSeq: 3, ReturnSeq: 4, Desc: "R()->0", Step: regRead(0)},
	}
	res := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencySequential})
	if res.Verdict != NonLinearizable {
		t.Fatalf("same-worker violation should fail Sequential consistency, got %s", res.Verdict)
	}
}

func TestConsistencyCausal_TransitiveDepsAndValidation(t *testing.T) {
	// Transitive chain across 3 workers:
	//   op0 (W0): W(1)
	//   op1 (W1, deps=[0]): R()->1
	//   op2 (W2, deps=[1]): R()->0  (violates transitive causal dep op0 -> op1 -> op2!)
	ops := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "W(1)", Step: regWrite(1)},
		{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Deps: []int{0}, Desc: "R()->1", Step: regRead(1)},
		{ID: 2, Worker: 2, CallSeq: 5, ReturnSeq: 6, Deps: []int{1}, Desc: "R()->0", Step: regRead(0)},
	}
	res := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyCausal})
	if res.Verdict != NonLinearizable {
		t.Fatalf("expected transitive causal violation to be NonLinearizable, got %s", res.Verdict)
	}

	// Out-of-range dep -> Unknown.
	badRange := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Deps: []int{5}, Desc: "bad", Step: regWrite(1)},
	}
	if r := Check(badRange, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyCausal}); r.Verdict != Unknown {
		t.Fatalf("out-of-range dep: got %s, want Unknown", r.Verdict)
	}

	// Self-dep -> Unknown.
	selfDep := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Deps: []int{0}, Desc: "self", Step: regWrite(1)},
	}
	if r := Check(selfDep, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyCausal}); r.Verdict != Unknown {
		t.Fatalf("self-dep: got %s, want Unknown", r.Verdict)
	}

	// Direct 2-node causal cycle -> Unknown.
	cycleDirect := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Deps: []int{1}, Desc: "A", Step: regWrite(1)},
		{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Deps: []int{0}, Desc: "B", Step: regWrite(2)},
	}
	if r := Check(cycleDirect, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyCausal}); r.Verdict != Unknown {
		t.Fatalf("direct cycle: got %s, want Unknown", r.Verdict)
	}

	// Cycle formed by program order (op0 -> op1 on W0) + explicit dep (op1 -> op0) -> Unknown.
	cyclePO := []Op[int]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Deps: []int{1}, Desc: "A", Step: regWrite(1)},
		{ID: 1, Worker: 0, CallSeq: 3, ReturnSeq: 4, Desc: "B", Step: regWrite(2)},
	}
	if r := Check(cyclePO, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyCausal}); r.Verdict != Unknown {
		t.Fatalf("program-order cycle: got %s, want Unknown", r.Verdict)
	}

	// Unknown consistency enum -> Unknown.
	if r := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, Consistency: ConsistencyModel(99)}); r.Verdict != Unknown {
		t.Fatalf("unknown consistency enum: got %s, want Unknown", r.Verdict)
	}
}

func TestConsistencyModels_MultiWordOver64Ops(t *testing.T) {
	// Build 70 ops (> 64 to exercise the multi-word bitset path):
	//   W0 runs 68 Write(1) ops [seq 1..136]
	//   W1 runs 1 Write(2) [seq 137..138]
	//   W2 runs 1 stale Read()->0 [seq 139..140]
	ops := make([]Op[int], 0, 70)
	seq := int64(1)
	for i := range 68 {
		ops = append(ops, Op[int]{
			ID:        i,
			Worker:    0,
			CallSeq:   seq,
			ReturnSeq: seq + 1,
			Desc:      "W(1)",
			Step:      regWrite(1),
		})
		seq += 2
	}
	ops = append(ops, Op[int]{
		ID:        68,
		Worker:    1,
		CallSeq:   seq,
		ReturnSeq: seq + 1,
		Desc:      "W(2)",
		Step:      regWrite(2),
	})
	seq += 2
	ops = append(ops, Op[int]{
		ID:        69,
		Worker:    2,
		CallSeq:   seq,
		ReturnSeq: seq + 1,
		Desc:      "R()->0",
		Step:      regRead(0),
	})

	// Linearizability rejects the stale read on >64 ops.
	linRes := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencyLinearizable})
	if linRes.Verdict != NonLinearizable {
		t.Fatalf("multi-word Linearizable: got %s, want NonLinearizable", linRes.Verdict)
	}

	// Sequential accepts it by placing op 69 first (proves WGL pruning is disabled on multi-word path too!).
	seqRes := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencySequential})
	if seqRes.Verdict != Linearizable {
		t.Fatalf("multi-word Sequential: got %s (%s), want Linearizable", seqRes.Verdict, seqRes.Reason)
	}

	// Causal with dep 68 -> 69 rejects it (proves multi-word causal closure & precedence work).
	ops[69].Deps = []int{68}
	causalRes := Check(ops, Config[int]{InitModel: 0, CloneModel: cloneInt, EqualModel: equalInt, HashModel: hashInt, Consistency: ConsistencyCausal})
	if causalRes.Verdict != NonLinearizable {
		t.Fatalf("multi-word Causal with dep 68->69: got %s, want NonLinearizable", causalRes.Verdict)
	}
}
