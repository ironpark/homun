package linearize_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/linearize"
)

// bruteForceLinearizable is a completely independent plain-Go exhaustive permutation oracle
// for small histories (n <= 7, up to 7! = 5040 permutations).
func bruteForceLinearizable[M any](ops []linearize.Op[M], init M, clone func(M) M) bool {
	n := len(ops)
	used := make([]bool, n)
	var perm []int

	var search func(state M) bool
	search = func(state M) bool {
		if len(perm) == n {
			return true
		}
		for j := range n {
			if used[j] {
				continue
			}
			// Check real-time precedence: every op i with ReturnSeq(i) < CallSeq(j) must be used.
			blocked := false
			for i := range n {
				if !used[i] && ops[i].ReturnSeq < ops[j].CallSeq {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			next := clone(state)
			if err := ops[j].Step(&next); err != nil {
				continue
			}
			used[j] = true
			perm = append(perm, j)
			if search(next) {
				return true
			}
			perm = perm[:len(perm)-1]
			used[j] = false
		}
		return false
	}
	return search(clone(init))
}

type regModel int

func cloneReg(m regModel) regModel   { return m }
func equalReg(a, b regModel) bool    { return a == b }
func hashReg(m regModel) uint64      { return uint64(m) }
func constHashReg(_ regModel) uint64 { return 0 }

func writeOp(id, worker int, call, ret int64, val int) linearize.Op[regModel] {
	return linearize.Op[regModel]{
		ID: id, Worker: worker, CallSeq: call, ReturnSeq: ret,
		Desc: fmt.Sprintf("Write(%d)", val),
		Step: func(m *regModel) error { *m = regModel(val); return nil },
	}
}

func readOp(id, worker int, call, ret int64, got int) linearize.Op[regModel] {
	return linearize.Op[regModel]{
		ID: id, Worker: worker, CallSeq: call, ReturnSeq: ret,
		Desc: fmt.Sprintf("Read()->%d", got),
		Step: func(m *regModel) error {
			if int(*m) != got {
				return errors.New("mismatch")
			}
			return nil
		},
	}
}

// TestExhaustivePermutationOracle compares linearize.Check against an independent brute-force
// permutation oracle over 200 random small histories (n <= 7), testing normal cache, constant hash,
// and disabled cache (EqualModel == nil).
func TestExhaustivePermutationOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))

	linCount := 0
	nonLinCount := 0

	for trial := range 200 {
		n := 2 + rng.N(6) // 2..7 ops
		ops := make([]linearize.Op[regModel], n)
		for i := range n {
			c := int64(rng.N(10))
			r := c + int64(rng.N(6))
			w := i % 3
			if rng.N(2) == 0 {
				ops[i] = writeOp(i, w, c, r, rng.N(3))
			} else {
				ops[i] = readOp(i, w, c, r, rng.N(3))
			}
		}

		want := bruteForceLinearizable(ops, regModel(0), cloneReg)
		if want {
			linCount++
		} else {
			nonLinCount++
		}

		configs := []struct {
			name string
			cfg  linearize.Config[regModel]
		}{
			{"hash_cache", linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg}},
			{"const_hash", linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: constHashReg}},
			{"no_cache", linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg}},
		}
		for _, cc := range configs {
			res := linearize.Check(ops, cc.cfg)
			if res.Verdict == linearize.Unknown {
				t.Fatalf("trial %d (%s): unexpected Unknown (%s)", trial, cc.name, res.Reason)
			}
			got := res.Verdict == linearize.Linearizable
			if got != want {
				t.Fatalf("trial %d (%s): got %s, brute-force oracle says linearizable=%v\n%s",
					trial, cc.name, res.Verdict, want, linearize.FormatTimeline(ops))
			}
		}
	}

	if linCount == 0 || nonLinCount == 0 {
		t.Fatalf("poor distribution: lin=%d nonLin=%d", linCount, nonLinCount)
	}
}

// TestClassicLinearizableAndNonLinearizableHistories tests canonical textbook histories
// including equal timestamps and >64 ops dynamic bitset.
func TestClassicLinearizableAndNonLinearizableHistories(t *testing.T) {
	// 1. Overlapping Write(1) and Read()->1 followed by Read()->0 (NON-linearizable!).
	//    Read()->1 observed 1 before Read()->0 started, so Read()->0 cannot go back to 0!
	nonLin := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 6, 1),
		readOp(1, 1, 2, 3, 1),
		readOp(2, 2, 4, 5, 0),
	}
	res := linearize.Check(nonLin, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg,
	})
	if res.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s", res.Verdict)
	}

	// 2. Overlapping Write(1), Read()->1, Read()->0 all concurrent (LINEARIZABLE: Read()->0, Write(1), Read()->1).
	lin := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 6, 1),
		readOp(1, 1, 2, 5, 1),
		readOp(2, 2, 2, 5, 0),
	}
	res2 := linearize.Check(lin, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg,
	})
	if res2.Verdict != linearize.Linearizable {
		t.Fatalf("expected Linearizable, got %s", res2.Verdict)
	}

	// 3. > 64 operations (70 sequential + overlapping ops) verifying multi-word bitset.
	bigOps := make([]linearize.Op[regModel], 70)
	for i := range 70 {
		seq := int64(i * 2)
		if i%2 == 0 {
			bigOps[i] = writeOp(i, 0, seq, seq+1, i)
		} else {
			bigOps[i] = readOp(i, 1, seq, seq+1, i-1)
		}
	}
	resBig := linearize.Check(bigOps, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg,
	})
	if resBig.Verdict != linearize.Linearizable || len(resBig.Order) != 70 {
		t.Fatalf("70-op bitset test failed: verdict=%s len=%d", resBig.Verdict, len(resBig.Order))
	}
	// Flip the 70th op (index 69, bit in word 1!) to read wrong value -> NonLinearizable!
	bigOps[69] = readOp(69, 1, 138, 139, 999)
	resBigFail := linearize.Check(bigOps, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg,
	})
	if resBigFail.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable for bad 70th op, got %s", resBigFail.Verdict)
	}
}

func TestUnknownIncompleteBudgetAndModelPanic(t *testing.T) {
	// 1. Opaque incomplete op (Step == nil, e.g. panicked/deadlocked worker) -> Unknown.
	inc := []linearize.Op[regModel]{
		{ID: 0, Worker: 0, CallSeq: 1, Incomplete: true, Desc: "Put(1)", Step: nil},
	}
	r1 := linearize.Check(inc, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg})
	if r1.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown for opaque incomplete op, got %s", r1.Verdict)
	}

	// 2. Budget exhaustion -> Unknown (NOT NonLinearizable!).
	// Build 10 fully concurrent impossible reads so search hits MaxNodes=5 quickly.
	many := make([]linearize.Op[regModel], 10)
	for i := range 10 {
		if i < 9 {
			many[i] = writeOp(i, i, 1, 10, i+1)
		} else {
			many[i] = readOp(i, i, 1, 10, 999) // impossible
		}
	}
	r2 := linearize.Check(many, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, MaxNodes: 5,
	})
	if r2.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown on MaxNodes=5 exhaustion, got %s", r2.Verdict)
	}

	// 3. Timeout -> Unknown.
	r3 := linearize.Check(many, linearize.Config[regModel]{
		InitModel: 0, CloneModel: cloneReg, Timeout: time.Nanosecond,
	})
	if r3.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown on Timeout=1ns, got %s", r3.Verdict)
	}

	// 4. Model panic in Step -> Unknown with ModelPanic != nil (separated from SUT bug!).
	panicking := []linearize.Op[regModel]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "Boom", Step: func(*regModel) error { panic("nil map write") }},
	}
	r4 := linearize.Check(panicking, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg})
	if r4.Verdict != linearize.Unknown || r4.ModelPanic == nil || r4.ModelPanicOp != 0 {
		t.Fatalf("expected Unknown + ModelPanic at op 0, got %+v", r4)
	}
}

func TestQuiescentFinalCheckAndTimeline(t *testing.T) {
	// Two concurrent writes Write(1) and Write(2): both final states 1 and 2 are linearizable.
	ops := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 4, 1),
		writeOp(1, 1, 2, 5, 2),
	}
	// FinalCheck requiring final model == 2 succeeds (picks [Write(1), Write(2)]).
	rOK := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		FinalCheck: func(m regModel) error {
			if m != 2 {
				return errors.New("not 2")
			}
			return nil
		},
	})
	if rOK.Verdict != linearize.Linearizable || rOK.FinalModel != 2 {
		t.Fatalf("expected Linearizable with FinalModel=2, got %+v", rOK)
	}

	// FinalCheck requiring final model == 99 fails (NonLinearizable) AND preserves FinalErr!
	rFail := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		FinalCheck: func(m regModel) error {
			if m != 99 {
				return errors.New("not 99")
			}
			return nil
		},
	})
	if rFail.Verdict != linearize.NonLinearizable || rFail.FinalErr == nil || !strings.Contains(rFail.Reason, "not 99") {
		t.Fatalf("expected NonLinearizable preserving FinalErr, got %+v", rFail)
	}

	// Tie boundary tests: Return == Call is overlapping (legal), Return < Call is strictly ordered (illegal).
	tieLegal := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 2, 1),
		readOp(1, 1, 2, 3, 0), // Call == prev Return -> overlapping -> [Read->0, Write(1)] is legal!
	}
	if r := linearize.Check(tieLegal, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg}); r.Verdict != linearize.Linearizable {
		t.Fatalf("expected tie Return==Call to be Linearizable, got %s", r.Verdict)
	}
	tieIllegal := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 2, 1),
		readOp(1, 1, 3, 4, 0), // Return(2) < Call(3) -> strictly after Write(1) -> illegal!
	}
	if r := linearize.Check(tieIllegal, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg}); r.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected strict Return<Call to be NonLinearizable, got %s", r.Verdict)
	}

	// 66-op backtracking across word 0/1 boundary (indices 63 & 64 overlap and require reverse order!).
	btOps := make([]linearize.Op[regModel], 66)
	for i := range 63 {
		seq := int64(i * 2)
		btOps[i] = writeOp(i, 0, seq, seq+1, i+1)
	}
	// Ops 63 & 64 overlap: op 63 returns earlier (Read->99), op 64 writes 99!
	// Sorted order tries op 63 first (fails because state is 63), must backtrack and try op 64 (bit 0 of word 1) first!
	btOps[63] = readOp(63, 0, 200, 202, 99)
	btOps[64] = writeOp(64, 1, 200, 205, 99)
	btOps[65] = readOp(65, 2, 210, 211, 99)
	if r := linearize.Check(btOps, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg, HashModel: hashReg}); r.Verdict != linearize.Linearizable {
		t.Fatalf("expected 66-op word-boundary backtracking to be Linearizable, got %+v", r)
	}

	// CloneModel / EqualModel / HashModel panic must be cleanly caught as Unknown + ModelPanic!
	if r := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: func(regModel) regModel { panic("clone boom") },
	}); r.Verdict != linearize.Unknown || r.ModelPanic == nil {
		t.Fatalf("expected Unknown+ModelPanic on CloneModel panic, got %+v", r)
	}
	// Construct two overlapping ops that both succeed at depth 1 (same completed bitmask {0,1}
	// reached in order 0,1 and 1,0) so the second arrival hits a non-empty cache bucket and
	// invokes EqualModel (which panics).
	noop := func(m *regModel) error { return nil }
	cacheCollide := []linearize.Op[regModel]{
		{Worker: 0, CallSeq: 1, ReturnSeq: 4, Desc: "a", Step: noop},
		{Worker: 1, CallSeq: 1, ReturnSeq: 4, Desc: "b", Step: noop},
		{Worker: 2, CallSeq: 5, ReturnSeq: 6, Desc: "fail", Step: func(*regModel) error { return errors.New("boom") }},
	}
	if r := linearize.Check(cacheCollide, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: func(a, b regModel) bool { panic("equal boom") },
		HashModel:  constHashReg,
	}); r.Verdict != linearize.Unknown || r.ModelPanic == nil {
		t.Fatalf("expected Unknown+ModelPanic on EqualModel panic, got %+v", r)
	}
	if r := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		HashModel:  func(regModel) uint64 { panic("hash boom") },
	}); r.Verdict != linearize.Unknown || r.ModelPanic == nil {
		t.Fatalf("expected Unknown+ModelPanic on HashModel panic, got %+v", r)
	}

	tl := linearize.FormatTimeline(ops)
	if !strings.Contains(tl, "W0 |") || !strings.Contains(tl, "W1 |") || !strings.Contains(tl, "Write(1)") {
		t.Fatalf("unexpected timeline format:\n%s", tl)
	}

	// Map model sanity check (ensure deep clone works with reference types).
	type kv map[string]int
	kvOps := []linearize.Op[kv]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "Put(a,1)", Step: func(m *kv) error { (*m)["a"] = 1; return nil }},
		{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Desc: "Get(a)->1", Step: func(m *kv) error {
			if (*m)["a"] != 1 {
				return errors.New("mismatch")
			}
			return nil
		}},
	}
	rKV := linearize.Check(kvOps, linearize.Config[kv]{
		InitModel:  make(kv),
		CloneModel: func(m kv) kv { return maps.Clone(m) },
		EqualModel: func(a, b kv) bool { return maps.Equal(a, b) },
	})
	if rKV.Verdict != linearize.Linearizable {
		t.Fatalf("expected Linearizable for kv ops, got %s", rKV.Verdict)
	}
}

// bruteForceIncompleteLinearizable is an independent exhaustive permutation oracle
// supporting both completed and optional incomplete operations, plus optional FinalCheck.
func bruteForceIncompleteLinearizable[M any](ops []linearize.Op[M], init M, clone func(M) M, finalCheck func(M) error) bool {
	var compIdx, incIdx []int
	for i, op := range ops {
		if op.Incomplete {
			incIdx = append(incIdx, i)
		} else {
			compIdx = append(compIdx, i)
		}
	}
	// Enumerate every subset of incomplete ops to execute alongside all completed ops.
	for mask := range 1 << len(incIdx) {
		active := make([]int, 0, len(compIdx)+len(incIdx))
		active = append(active, compIdx...)
		for b, idx := range incIdx {
			if (mask & (1 << b)) != 0 {
				active = append(active, idx)
			}
		}
		used := make([]bool, len(active))
		var search func(state M, depth int) bool
		search = func(state M, depth int) bool {
			if depth == len(active) {
				return finalCheck == nil || finalCheck(state) == nil
			}
			for j, opJ := range active {
				if used[j] {
					continue
				}
				// Precedence: every completed op i with ReturnSeq < CallSeq(opJ) must already be placed.
				ok := true
				for i, opI := range active {
					if !used[i] && !ops[opI].Incomplete && ops[opI].ReturnSeq < ops[opJ].CallSeq {
						ok = false
						break
					}
				}
				if !ok {
					continue
				}
				next := clone(state)
				if ops[opJ].Step(&next) != nil {
					continue
				}
				used[j] = true
				if search(next, depth+1) {
					return true
				}
				used[j] = false
			}
			return false
		}
		if search(clone(init), 0) {
			return true
		}
	}
	return false
}

func TestIncompleteOperationsAndHTMLTimeline(t *testing.T) {
	incWrite := func(id, w int, call int64, v int) linearize.Op[regModel] {
		return linearize.Op[regModel]{
			ID:         id,
			Worker:     w,
			CallSeq:    call,
			Incomplete: true,
			Desc:       fmt.Sprintf("Write(%d) [timeout]", v),
			Step:       func(m *regModel) error { *m = regModel(v); return nil },
		}
	}

	// 1. Pending write taken before completed read -> Linearizable!
	opsTaken := []linearize.Op[regModel]{
		incWrite(0, 0, 1, 7),
		readOp(1, 1, 2, 3, 7),
	}
	rTaken := linearize.Check(opsTaken, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg})
	if rTaken.Verdict != linearize.Linearizable || len(rTaken.Order) != 2 || rTaken.Order[0] != 0 || rTaken.Order[1] != 1 {
		t.Fatalf("expected Linearizable with pending write taken [0,1], got %+v", rTaken)
	}

	// 2. Pending write NOT taken -> Linearizable!
	opsOmitted := []linearize.Op[regModel]{
		incWrite(0, 0, 1, 7),
		readOp(1, 1, 2, 3, 0),
	}
	rOmit := linearize.Check(opsOmitted, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg})
	if rOmit.Verdict != linearize.Linearizable || len(rOmit.Order) != 1 || rOmit.Order[0] != 1 {
		t.Fatalf("expected Linearizable with pending write omitted [1], got %+v", rOmit)
	}

	// 3. Completed Read->7 finished strictly BEFORE incomplete Write(7) started -> NonLinearizable!
	opsRealTimeViolation := []linearize.Op[regModel]{
		readOp(0, 0, 1, 2, 7),
		incWrite(1, 1, 3, 7),
	}
	rViol := linearize.Check(opsRealTimeViolation, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg, EqualModel: equalReg})
	if rViol.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable when completed read precedes incomplete write, got %+v", rViol)
	}

	// 4. FinalCheck requires incomplete write to take effect (all-incomplete history).
	onlyInc := []linearize.Op[regModel]{
		incWrite(0, 0, 1, 5),
		incWrite(1, 1, 2, 9),
	}
	rFC := linearize.Check(onlyInc, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		FinalCheck: func(m regModel) error {
			if m != 9 {
				return fmt.Errorf("want 9, got %d", m)
			}
			return nil
		},
	})
	if rFC.Verdict != linearize.Linearizable || rFC.FinalModel != 9 {
		t.Fatalf("expected Linearizable via incomplete write satisfying FinalCheck=9, got %+v", rFC)
	}

	// 5. FinalCheck impossible under all subsets of incomplete ops -> NonLinearizable preserving FinalErr.
	rFCFail := linearize.Check(onlyInc, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		FinalCheck: func(m regModel) error {
			if m != 42 {
				return fmt.Errorf("want 42, got %d", m)
			}
			return nil
		},
	})
	if rFCFail.Verdict != linearize.NonLinearizable || rFCFail.FinalErr == nil {
		t.Fatalf("expected NonLinearizable with FinalErr, got %+v", rFCFail)
	}

	// 6. Opaque incomplete op (Step == nil) STILL returns Unknown.
	opaqueInc := []linearize.Op[regModel]{
		{ID: 0, Worker: 0, CallSeq: 1, Incomplete: true, Desc: "PanickedOp()", Step: nil},
	}
	if r := linearize.Check(opaqueInc, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg}); r.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown for opaque incomplete op (Step==nil), got %+v", r)
	}

	// 7. 65-op word-boundary test with incomplete op at index 64 required by FinalCheck.
	ops65 := make([]linearize.Op[regModel], 65)
	for i := range 64 {
		seq := int64(i * 2)
		ops65[i] = writeOp(i, 0, seq, seq+1, i+1)
	}
	ops65[64] = incWrite(64, 1, 130, 999)
	r65 := linearize.Check(ops65, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		FinalCheck: func(m regModel) error {
			if m != 999 {
				return errors.New("not 999")
			}
			return nil
		},
	})
	if r65.Verdict != linearize.Linearizable || r65.FinalModel != 999 {
		t.Fatalf("expected 65-op word-boundary incomplete op to linearize, got %+v", r65)
	}

	// 8. Exhaustive permutation oracle comparison over 200 random mixed histories (with & without FinalCheck).
	rng := rand.New(rand.NewPCG(20260202, 777))
	linCount, nonLinCount := 0, 0
	for trial := range 200 {
		nComp := 1 + rng.N(4) // 1..4 completed ops
		nInc := 1 + rng.N(3)  // 1..3 incomplete ops
		ops := make([]linearize.Op[regModel], 0, nComp+nInc)
		for range nComp {
			call := int64(rng.N(10))
			ret := call + int64(rng.N(5))
			if rng.N(2) == 0 {
				ops = append(ops, writeOp(len(ops), rng.N(3), call, ret, rng.N(4)))
			} else {
				ops = append(ops, readOp(len(ops), rng.N(3), call, ret, rng.N(4)))
			}
		}
		for range nInc {
			call := int64(rng.N(10))
			ops = append(ops, incWrite(len(ops), rng.N(3), call, rng.N(4)))
		}
		var fc func(regModel) error
		if trial%2 == 0 {
			wantFinal := regModel(rng.N(4))
			fc = func(m regModel) error {
				if m != wantFinal {
					return errors.New("final mismatch")
				}
				return nil
			}
		}
		want := bruteForceIncompleteLinearizable(ops, 0, cloneReg, fc)
		gotRes := linearize.Check(ops, linearize.Config[regModel]{
			InitModel:  0,
			CloneModel: cloneReg,
			EqualModel: equalReg,
			HashModel:  hashReg,
			FinalCheck: fc,
		})
		if gotRes.Verdict == linearize.Unknown {
			t.Fatalf("trial %d: unexpected Unknown: %s", trial, gotRes.Reason)
		}
		got := gotRes.Verdict == linearize.Linearizable
		if got != want {
			t.Fatalf("trial %d: disagreement with exhaustive oracle: got=%v want=%v (fc=%v)\n%s",
				trial, got, want, fc != nil, linearize.FormatTimeline(ops))
		}
		if got {
			linCount++
		} else {
			nonLinCount++
		}
	}
	if linCount == 0 || nonLinCount == 0 {
		t.Fatalf("expected both linearizable and non-linearizable random trials, got lin=%d nonLin=%d", linCount, nonLinCount)
	}

	// 9. Self-contained HTML timeline rendering, escaping, !checked badge, and 0600 atomic write.
	xssOps := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 3, 1),
		incWrite(1, 1, 2, 2),
	}
	xssOps[0].Desc = `Put("<script>alert(1)</script>")`

	uncheckedHTML := linearize.FormatHTMLTimeline(`<img src=x>`, []string{`1. <b>prefix</b>`}, xssOps, false, linearize.Result[regModel]{})
	if !strings.Contains(uncheckedHTML, "Not Checked") {
		t.Fatalf("expected 'Not Checked' badge when checked==false")
	}
	if strings.Contains(uncheckedHTML, ">Linearizable<") {
		t.Fatalf("unchecked timeline must NEVER display Linearizable badge")
	}
	if strings.Contains(uncheckedHTML, "<script>") || strings.Contains(uncheckedHTML, "<img src=x>") {
		t.Fatalf("HTML output failed to escape raw HTML/script tags")
	}
	if strings.Contains(uncheckedHTML, "http://") || strings.Contains(uncheckedHTML, "https://") {
		t.Fatalf("HTML timeline must be 100%% self-contained with zero external URLs")
	}

	linHTML := linearize.FormatHTMLTimeline("witness-test", nil, opsTaken, true, rTaken)
	if !strings.Contains(linHTML, ">Linearizable<") || !strings.Contains(linHTML, "op-indet-exec") || !strings.Contains(linHTML, "#1") {
		t.Fatalf("expected Linearizable badge, executed-incomplete style, and witness markers in HTML")
	}

	htmlPath := filepath.Join(t.TempDir(), "timeline.html")
	if err := linearize.WriteHTMLTimeline(htmlPath, "file-test", nil, opsViolOrNil(opsRealTimeViolation), true, rViol); err != nil {
		t.Fatalf("WriteHTMLTimeline failed: %v", err)
	}
	fi, err := os.Stat(htmlPath)
	if err != nil {
		t.Fatalf("stat HTML timeline: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on HTML timeline, got %o", fi.Mode().Perm())
	}
}

func opsViolOrNil[M any](ops []linearize.Op[M]) []linearize.Op[M] { return ops }

func TestPrecedenceMatrixMemoryCapAndTimeout(t *testing.T) {
	// Regression (Astra S3): precedence matrix construction must enforce memory cap and timeout,
	// returning Unknown cleanly instead of exhausting memory or stalling before DFS.
	ops := make([]linearize.Op[regModel], 17000)
	for i := range ops {
		ops[i] = writeOp(i, 0, int64(i*2), int64(i*2+1), 1)
	}
	res := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
	})
	if res.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown on oversized history (%d ops), got %s", len(ops), res.Verdict)
	}
	if !strings.Contains(res.Reason, "memory cap") {
		t.Fatalf("expected memory cap reason, got %q", res.Reason)
	}
}

func TestNonLinearizableBestPrefixAndBlockedDiagnostics(t *testing.T) {
	// Classic stale-read violation:
	//   op 0: Write(1)   [1..6]
	//   op 1: Read()->1  [2..3]
	//   op 2: Read()->0  [4..5]  (strictly after op 1, so after [Write(1), Read()->1] it is BLOCKED!)
	ops := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 6, 1),
		readOp(1, 1, 2, 3, 1),
		{
			ID: 2, Worker: 2, CallSeq: 4, ReturnSeq: 5,
			Desc: "Read()->0",
			Step: func(m *regModel) error {
				if int(*m) != 0 {
					return fmt.Errorf("got 0, model has <%d>", *m)
				}
				return nil
			},
		},
	}

	res := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		HashModel:  hashReg,
	})
	if res.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s", res.Verdict)
	}
	if len(res.BestPrefix) != 2 || res.BestPrefix[0] != 0 || res.BestPrefix[1] != 1 {
		t.Fatalf("expected BestPrefix=[0 1], got %v", res.BestPrefix)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].OpIdx != 2 || !strings.Contains(res.Blocked[0].Err, "model has <1>") {
		t.Fatalf("expected Blocked=[{OpIdx:2, Err:...model has <1>...}], got %+v", res.Blocked)
	}

	// ASCII timeline with result highlights prefix ops and blocked ops.
	tl := linearize.FormatTimelineWithResult(ops, res)
	for _, want := range []string{
		"[ok #1]",
		"[ok #2]",
		"[BLOCKED]",
		"longest valid prefix (2/3 completed ops)",
		"blocked next ops:",
		"Read()->0 -> got 0, model has <1>",
	} {
		if !strings.Contains(tl, want) {
			t.Fatalf("FormatTimelineWithResult missing %q:\n%s", want, tl)
		}
	}

	// HTML timeline highlights prefix ops, blocked ops, diag-box, and escapes error strings.
	htmlOut := linearize.FormatHTMLTimeline("diag-test", nil, ops, true, res)
	for _, want := range []string{
		"op-prefix-ok",
		"op-blocked",
		"diag-box",
		"Longest Valid Prefix (2/3 completed ops)",
		"Blocked Next Ops",
		"ok #1",
		"ok #2",
		"BLOCKED",
		"longest prefix (#1)",
		"model has &lt;1&gt;",
	} {
		if !strings.Contains(htmlOut, want) {
			t.Fatalf("FormatHTMLTimeline missing %q", want)
		}
	}
	if strings.Contains(htmlOut, "model has <1>") {
		t.Fatalf("FormatHTMLTimeline failed to HTML-escape blocked op error")
	}

	// FinalCheck failure records full completed prefix (2/2) with no blocked step ops.
	fcOps := []linearize.Op[regModel]{
		writeOp(0, 0, 1, 4, 1),
		writeOp(1, 1, 2, 5, 2),
	}
	rFC := linearize.Check(fcOps, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		FinalCheck: func(m regModel) error { return errors.New("final invariant broken") },
	})
	if rFC.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s", rFC.Verdict)
	}
	if len(rFC.BestPrefix) != 2 || len(rFC.Blocked) != 0 {
		t.Fatalf("expected BestPrefix len 2 and Blocked len 0 on FinalCheck failure, got prefix=%v blocked=%+v", rFC.BestPrefix, rFC.Blocked)
	}

	// Multi-word (>64 ops) NonLinearizable also reports exact BestPrefix & Blocked at op 69.
	bigOps := make([]linearize.Op[regModel], 70)
	for i := range 70 {
		seq := int64(i * 2)
		if i%2 == 0 {
			bigOps[i] = writeOp(i, 0, seq, seq+1, i)
		} else {
			bigOps[i] = readOp(i, 1, seq, seq+1, i-1)
		}
	}
	bigOps[69] = readOp(69, 1, 138, 139, 999)
	resBig := linearize.Check(bigOps, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: equalReg,
		HashModel:  hashReg,
	})
	if resBig.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable for 70-op history, got %s", resBig.Verdict)
	}
	if len(resBig.BestPrefix) != 69 {
		t.Fatalf("expected 69-op BestPrefix, got %d", len(resBig.BestPrefix))
	}
	if len(resBig.Blocked) != 1 || resBig.Blocked[0].OpIdx != 69 {
		t.Fatalf("expected Blocked=[{OpIdx:69}], got %+v", resBig.Blocked)
	}
}

type panickingErr struct{}

func (panickingErr) Error() string { panic("error.Error boom") }

func TestPanickingErrorAndFinalErrMatchesBestPrefix(t *testing.T) {
	// 1. Step returning an error whose Error() panics must be caught as Unknown + ModelPanic.
	stepErrOps := []linearize.Op[regModel]{
		{
			ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Desc: "BadErr",
			Step: func(*regModel) error { return panickingErr{} },
		},
	}
	rStep := linearize.Check(stepErrOps, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg})
	if rStep.Verdict != linearize.Unknown || rStep.ModelPanic == nil || rStep.ModelPanicOp != 0 {
		t.Fatalf("expected Unknown+ModelPanic on panicking Step error.Error, got %+v", rStep)
	}

	// 2. FinalCheck returning an error whose Error() panics must be caught as Unknown + ModelPanic
	//    on BOTH non-empty (n>=1) and empty (n==0) histories.
	okOps := []linearize.Op[regModel]{writeOp(0, 0, 1, 2, 1)}
	rFC := linearize.Check(okOps, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		FinalCheck: func(regModel) error { return panickingErr{} },
	})
	if rFC.Verdict != linearize.Unknown || rFC.ModelPanic == nil || rFC.ModelPanicOp != -1 {
		t.Fatalf("expected Unknown+ModelPanic on panicking FinalCheck error.Error (n=1), got %+v", rFC)
	}
	rFCEmpty := linearize.Check(nil, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		FinalCheck: func(regModel) error { return panickingErr{} },
	})
	if rFCEmpty.Verdict != linearize.Unknown || rFCEmpty.ModelPanic == nil || rFCEmpty.ModelPanicOp != -1 {
		t.Fatalf("expected Unknown+ModelPanic on panicking FinalCheck error.Error (n=0), got %+v", rFCEmpty)
	}

	// 3. FinalCheck failing on multiple branches must keep FinalErr/Reason aligned with BestPrefix.
	appendOps := []linearize.Op[regModel]{
		{
			ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 4, Desc: "Append(1)",
			Step: func(m *regModel) error { *m = *m*10 + 1; return nil },
		},
		{
			ID: 1, Worker: 1, CallSeq: 2, ReturnSeq: 5, Desc: "Append(2)",
			Step: func(m *regModel) error { *m = *m*10 + 2; return nil },
		},
	}
	rAlign := linearize.Check(appendOps, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		FinalCheck: func(m regModel) error { return fmt.Errorf("state=%d", m) },
	})
	if rAlign.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s", rAlign.Verdict)
	}
	if len(rAlign.BestPrefix) != 2 || rAlign.BestPrefix[0] != 0 || rAlign.BestPrefix[1] != 1 {
		t.Fatalf("expected BestPrefix=[0 1], got %v", rAlign.BestPrefix)
	}
	if rAlign.FinalErr == nil || rAlign.FinalErr.Error() != "state=12" || !strings.Contains(rAlign.Reason, "state=12") {
		t.Fatalf("expected FinalErr/Reason aligned with BestPrefix [0 1] (state=12), got err=%v reason=%q", rAlign.FinalErr, rAlign.Reason)
	}
}

func TestFormatTimelineIncompleteFirstOpAndControlChars(t *testing.T) {
	ops := []linearize.Op[regModel]{
		{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 9999, Incomplete: true, Desc: "Put(\x1b[31mred\x1b[0m)\t\n"},
		{ID: 1, Worker: 1, CallSeq: 2, ReturnSeq: 5, Desc: "Get() -> 1"},
	}
	out := linearize.FormatTimeline(ops)
	if strings.Contains(out, "\x1b") {
		t.Fatalf("FormatTimeline failed to escape ANSI control byte:\n%s", out)
	}
	if !strings.Contains(out, `\x1b`) || !strings.Contains(out, `\t`) {
		t.Fatalf("expected escaped control characters in FormatTimeline:\n%s", out)
	}
	// Because ops[0] is incomplete, ReturnSeq=9999 must be ignored so ops[1] [2..5] spans to the right edge (not collapsed to col 0).
	if !strings.Contains(out, "===]") {
		t.Fatalf("expected ops[1] bar to span across [1..5] scale (not collapsed by incomplete ops[0].ReturnSeq=9999):\n%s", out)
	}
}

func TestStateCacheBucketCapWithCollidingHash(t *testing.T) {
	// Six overlapping ops each append their unique digit (1..6), yielding 6! = 720 distinct
	// states sharing the exact same completed bitmask (0b111111) and colliding HashModel == 0.
	// With maxBucketLen = 64, EqualModel checks at the full-mask depth must stay bounded.
	const n = 6
	ops := make([]linearize.Op[regModel], n+1)
	for i := range n {
		digit := regModel(i + 1)
		ops[i] = linearize.Op[regModel]{
			ID: i, Worker: i, CallSeq: 1, ReturnSeq: 10,
			Desc: fmt.Sprintf("D%d", i+1),
			Step: func(m *regModel) error { *m = *m*10 + digit; return nil },
		}
	}
	ops[n] = linearize.Op[regModel]{
		ID: n, Worker: n, CallSeq: 11, ReturnSeq: 12,
		Desc: "Fail",
		Step: func(*regModel) error { return errors.New("unreachable") },
	}
	var fullDepthEqualCalls int
	r := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: func(a, b regModel) bool {
			if a >= 100000 && b >= 100000 {
				fullDepthEqualCalls++
			}
			return a == b
		},
		HashModel: func(regModel) uint64 { return 0 },
		Timeout:   -1,
	})
	if r.Verdict != linearize.NonLinearizable {
		t.Fatalf("expected NonLinearizable, got %+v", r)
	}
	// Uncapped bucket would do 720*719/2 = 258,840 comparisons at depth 6;
	// capped at 64 entries, hasSingle executes at most 64*720 = 46,080 comparisons.
	if fullDepthEqualCalls > 64*720 {
		t.Fatalf("expected bucket cap to bound depth-6 EqualModel calls <= %d, got %d", 64*720, fullDepthEqualCalls)
	}
}
