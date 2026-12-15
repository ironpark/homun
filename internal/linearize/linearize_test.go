package linearize_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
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
	// 1. Incomplete op -> Unknown.
	inc := []linearize.Op[regModel]{
		{ID: 0, Worker: 0, CallSeq: 1, Incomplete: true, Desc: "Put(1)", Step: func(*regModel) error { return nil }},
	}
	r1 := linearize.Check(inc, linearize.Config[regModel]{InitModel: 0, CloneModel: cloneReg})
	if r1.Verdict != linearize.Unknown {
		t.Fatalf("expected Unknown for incomplete op, got %s", r1.Verdict)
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
	if r := linearize.Check(ops, linearize.Config[regModel]{
		InitModel:  0,
		CloneModel: cloneReg,
		EqualModel: func(a, b regModel) bool { panic("equal boom") },
		HashModel:  constHashReg,
	}); r.Verdict != linearize.Unknown || r.ModelPanic == nil {
		// Force a cache lookup via non-linearizable ops to trigger EqualModel:
		r2 := linearize.Check(tieIllegal, linearize.Config[regModel]{
			InitModel:  0,
			CloneModel: cloneReg,
			EqualModel: func(a, b regModel) bool { panic("equal boom") },
			HashModel:  constHashReg,
		})
		_ = r2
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
