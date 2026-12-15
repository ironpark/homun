package difftest_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
	"github.com/ironpark/homun/internal/linearize"
)

type kvInput struct {
	op  uint8 // 0=Put, 1=Get, 2=Delete
	key string
	val int
}

type kvOutput struct {
	val int
	ok  bool
}

type kvState map[string]int

func cloneKV(m kvState) kvState {
	out := make(kvState, len(m))
	maps.Copy(out, m)
	return out
}

func equalKV(a, b kvState) bool {
	return maps.Equal(a, b)
}

// TestDifferentialAgainstPorcupine generates 500 random concurrent KV histories
// (mix of linearizable and non-linearizable) and asserts 100% verdict agreement
// between homun/internal/linearize and github.com/anishathalye/porcupine.
func TestDifferentialAgainstPorcupine(t *testing.T) {
	porcModel := porcupine.Model{
		Init: func() any {
			return kvState{}
		},
		Step: func(state any, input any, output any) (bool, any) {
			st := cloneKV(state.(kvState))
			in := input.(kvInput)
			out := output.(kvOutput)
			switch in.op {
			case 0: // Put
				st[in.key] = in.val
				return true, st
			case 1: // Get
				v, ok := st[in.key]
				return ok == out.ok && (!ok || v == out.val), st
			case 2: // Delete
				_, existed := st[in.key]
				delete(st, in.key)
				return existed == out.ok, st
			default:
				return false, st
			}
		},
		Equal: func(a, b any) bool {
			return equalKV(a.(kvState), b.(kvState))
		},
	}

	keys := []string{"a", "b"}
	rng := rand.New(rand.NewPCG(2026, 1215))

	linCount := 0
	nonLinCount := 0
	unknownCount := 0

	for trial := range 500 {
		nOps := 3 + rng.N(10) // 3..12 concurrent ops across 2..4 workers
		nWorkers := 2 + rng.N(3)

		var (
			homunOps []linearize.Op[kvState]
			porcOps  []porcupine.Operation
		)

		// Track per-worker last return time so each worker's ops are sequential.
		workerTime := make([]int64, nWorkers)
		for i := range nOps {
			w := rng.N(nWorkers)
			call := workerTime[w] + int64(rng.N(4))
			ret := call + 1 + int64(rng.N(5))
			workerTime[w] = ret + 1

			in := kvInput{
				op:  uint8(rng.N(3)),
				key: keys[rng.N(len(keys))],
				val: rng.N(3),
			}
			out := kvOutput{
				val: rng.N(3),
				ok:  rng.N(2) == 1,
			}
			if in.op == 0 {
				out = kvOutput{}
			} else if in.op == 2 {
				out.val = 0
			}

			porcOps = append(porcOps, porcupine.Operation{
				ClientId: w,
				Input:    in,
				Output:   out,
				Call:     call,
				Return:   ret,
			})

			inCopy, outCopy := in, out
			homunOps = append(homunOps, linearize.Op[kvState]{
				ID:        i,
				Worker:    w,
				CallSeq:   call,
				ReturnSeq: ret,
				Desc:      fmt.Sprintf("op%d(%s,%d)->(%d,%v)", inCopy.op, inCopy.key, inCopy.val, outCopy.val, outCopy.ok),
				Step: func(m *kvState) error {
					switch inCopy.op {
					case 0:
						(*m)[inCopy.key] = inCopy.val
						return nil
					case 1:
						v, ok := (*m)[inCopy.key]
						if ok != outCopy.ok || (ok && v != outCopy.val) {
							return errors.New("get mismatch")
						}
						return nil
					case 2:
						_, existed := (*m)[inCopy.key]
						delete(*m, inCopy.key)
						if existed != outCopy.ok {
							return errors.New("del mismatch")
						}
						return nil
					default:
						return errors.New("bad op")
					}
				},
			})
		}

		hRes := linearize.Check(homunOps, linearize.Config[kvState]{
			InitModel:  make(kvState),
			CloneModel: cloneKV,
			EqualModel: equalKV,
			MaxNodes:   200_000,
			Timeout:    2 * time.Second,
		})
		if hRes.ModelPanic != nil {
			t.Fatalf("trial %d: unexpected model panic: %v", trial, hRes.ModelPanic)
		}
		if hRes.Verdict == linearize.Unknown {
			unknownCount++
			continue
		}

		pRes, _ := porcupine.CheckOperationsVerbose(porcModel, porcOps, 2*time.Second)
		if pRes == porcupine.Unknown {
			unknownCount++
			continue
		}

		hLin := hRes.Verdict == linearize.Linearizable
		pLin := pRes == porcupine.Ok
		if hLin {
			linCount++
		} else {
			nonLinCount++
		}
		if hLin != pLin {
			t.Fatalf("DISAGREEMENT on trial %d: homun=%s, porcupine=%v\n%s",
				trial, hRes.Verdict, pRes, linearize.FormatTimeline(homunOps))
		}
	}

	t.Logf("Porcupine differential test: linearizable=%d non-linearizable=%d unknown=%d (0 disagreements)",
		linCount, nonLinCount, unknownCount)
	if unknownCount != 0 {
		t.Fatalf("expected 0 Unknown results on small differential set, got %d", unknownCount)
	}
	if linCount == 0 || nonLinCount == 0 {
		t.Fatalf("expected both linearizable and non-linearizable trials, got lin=%d nonLin=%d", linCount, nonLinCount)
	}
}

// TestPorcupineTieAndZeroDurationBoundaries verifies exact edge parity with Porcupine
// on Return==Call ties and zero-duration operations (Call==Return).
func TestPorcupineTieAndZeroDurationBoundaries(t *testing.T) {
	regModel := porcupine.Model{
		Init: func() any { return 0 },
		Step: func(state any, input any, output any) (bool, any) {
			v := state.(int)
			in := input.(int)
			if in >= 0 {
				return true, in
			}
			return v == output.(int), v
		},
		Equal: func(a, b any) bool { return a.(int) == b.(int) },
	}

	cases := []struct {
		name string
		hOps []linearize.Op[int]
		pOps []porcupine.Operation
		want bool
	}{
		{
			name: "tie_return_eq_call_legal",
			hOps: []linearize.Op[int]{
				{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Step: func(m *int) error { *m = 1; return nil }},
				{ID: 1, Worker: 1, CallSeq: 2, ReturnSeq: 3, Step: func(m *int) error {
					if *m != 0 {
						return errors.New("mismatch")
					}
					return nil
				}},
			},
			pOps: []porcupine.Operation{
				{ClientId: 0, Input: 1, Output: 0, Call: 1, Return: 2},
				{ClientId: 1, Input: -1, Output: 0, Call: 2, Return: 3},
			},
			want: true,
		},
		{
			name: "strict_return_lt_call_illegal",
			hOps: []linearize.Op[int]{
				{ID: 0, Worker: 0, CallSeq: 1, ReturnSeq: 2, Step: func(m *int) error { *m = 1; return nil }},
				{ID: 1, Worker: 1, CallSeq: 3, ReturnSeq: 4, Step: func(m *int) error {
					if *m != 0 {
						return errors.New("mismatch")
					}
					return nil
				}},
			},
			pOps: []porcupine.Operation{
				{ClientId: 0, Input: 1, Output: 0, Call: 1, Return: 2},
				{ClientId: 1, Input: -1, Output: 0, Call: 3, Return: 4},
			},
			want: false,
		},
		{
			name: "zero_duration_overlapping_legal",
			hOps: []linearize.Op[int]{
				{ID: 0, Worker: 0, CallSeq: 5, ReturnSeq: 5, Step: func(m *int) error { *m = 1; return nil }},
				{ID: 1, Worker: 1, CallSeq: 5, ReturnSeq: 5, Step: func(m *int) error {
					if *m != 1 {
						return errors.New("mismatch")
					}
					return nil
				}},
			},
			pOps: []porcupine.Operation{
				{ClientId: 0, Input: 1, Output: 0, Call: 5, Return: 5},
				{ClientId: 1, Input: -1, Output: 1, Call: 5, Return: 5},
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hRes := linearize.Check(tc.hOps, linearize.Config[int]{
				InitModel: 0, CloneModel: func(m int) int { return m }, EqualModel: func(a, b int) bool { return a == b },
			})
			pRes, _ := porcupine.CheckOperationsVerbose(regModel, tc.pOps, time.Second)
			hLin := hRes.Verdict == linearize.Linearizable
			pLin := pRes == porcupine.Ok
			if hLin != tc.want || pLin != tc.want {
				t.Fatalf("%s: homun=%v porcupine=%v want=%v", tc.name, hLin, pLin, tc.want)
			}
		})
	}
}

// TestDifferentialIncompleteOpsAgainstPorcupine verifies homun's incomplete-operation
// linearizability search across 500 random concurrent KV histories (each with 1..3
// indeterminate/in-flight operations) against an exact subset-OR Porcupine oracle.
//
// Because porcupine v1.3.1 treats unmatched CallEvents as returns rather than optional
// in-flight calls, the oracle enumerates every subset I' ⊆ I of incomplete operations,
// assigns each chosen op a synthetic Return = maxSeq + 1, and checks whether ANY subset
// is linearizable in Porcupine.
func TestDifferentialIncompleteOpsAgainstPorcupine(t *testing.T) {
	porcModel := porcupine.Model{
		Init: func() any { return kvState{} },
		Step: func(state any, input any, output any) (bool, any) {
			st := cloneKV(state.(kvState))
			in := input.(kvInput)
			out := output.(kvOutput)
			switch in.op {
			case 0: // Put
				st[in.key] = in.val
				return true, st
			case 1: // Get
				v, ok := st[in.key]
				return ok == out.ok && (!ok || v == out.val), st
			case 2: // Delete
				_, existed := st[in.key]
				delete(st, in.key)
				return existed == out.ok, st
			default:
				return false, st
			}
		},
		Equal: func(a, b any) bool { return equalKV(a.(kvState), b.(kvState)) },
	}

	keys := []string{"a", "b"}
	rng := rand.New(rand.NewPCG(20260203, 98765))

	linCount := 0
	nonLinCount := 0
	neededIncompleteCount := 0

	for trial := range 500 {
		nComp := 2 + rng.N(5) // 2..6 completed ops
		nInc := 1 + rng.N(3)  // 1..3 incomplete ops
		nWorkers := 2 + rng.N(3)

		var (
			homunOps    []linearize.Op[kvState]
			compPorcOps []porcupine.Operation
			incPorcOps  []porcupine.Operation
			maxSeq      int64
			workerTime  = make([]int64, nWorkers)
		)

		makeStep := func(in kvInput, out kvOutput) func(*kvState) error {
			return func(m *kvState) error {
				switch in.op {
				case 0:
					(*m)[in.key] = in.val
					return nil
				case 1:
					v, ok := (*m)[in.key]
					if ok != out.ok || (ok && v != out.val) {
						return errors.New("get mismatch")
					}
					return nil
				case 2:
					_, existed := (*m)[in.key]
					delete(*m, in.key)
					if existed != out.ok {
						return errors.New("del mismatch")
					}
					return nil
				default:
					return errors.New("bad op")
				}
			}
		}

		for range nComp {
			w := rng.N(nWorkers)
			call := workerTime[w] + int64(rng.N(4))
			ret := call + 1 + int64(rng.N(4))
			workerTime[w] = ret + 1
			if ret > maxSeq {
				maxSeq = ret
			}

			in := kvInput{op: uint8(rng.N(3)), key: keys[rng.N(len(keys))], val: rng.N(3)}
			out := kvOutput{val: rng.N(3), ok: rng.N(2) == 1}
			if in.op == 0 {
				out = kvOutput{}
			} else if in.op == 2 {
				out.val = 0
			}

			compPorcOps = append(compPorcOps, porcupine.Operation{
				ClientId: w, Input: in, Output: out, Call: call, Return: ret,
			})
			homunOps = append(homunOps, linearize.Op[kvState]{
				ID: len(homunOps), Worker: w, CallSeq: call, ReturnSeq: ret,
				Desc: fmt.Sprintf("op%d(%s,%d)->(%d,%v)", in.op, in.key, in.val, out.val, out.ok),
				Step: makeStep(in, out),
			})
		}

		for idx := range nInc {
			// Put each incomplete op on its own worker ID so Porcupine client ordering is clean.
			w := nWorkers + idx
			call := int64(rng.N(int(max(maxSeq, 2))))
			if call > maxSeq {
				maxSeq = call
			}
			// Incomplete ops are mostly writes/deletes so taking effect changes state observed by reads.
			in := kvInput{op: 0, key: keys[rng.N(len(keys))], val: rng.N(3)}
			out := kvOutput{}
			if rng.N(4) == 0 {
				in.op = 2
				out = kvOutput{ok: rng.N(2) == 1}
			}
			incPorcOps = append(incPorcOps, porcupine.Operation{
				ClientId: w, Input: in, Output: out, Call: call,
			})
			homunOps = append(homunOps, linearize.Op[kvState]{
				ID: len(homunOps), Worker: w, CallSeq: call, Incomplete: true,
				Desc: fmt.Sprintf("inc_op%d(%s,%d)", in.op, in.key, in.val),
				Step: makeStep(in, out),
			})
		}

		hRes := linearize.Check(homunOps, linearize.Config[kvState]{
			InitModel:  make(kvState),
			CloneModel: cloneKV,
			EqualModel: equalKV,
			MaxNodes:   200_000,
			Timeout:    2 * time.Second,
		})
		if hRes.Verdict == linearize.Unknown {
			t.Fatalf("trial %d: unexpected Unknown: %s", trial, hRes.Reason)
		}
		hLin := hRes.Verdict == linearize.Linearizable

		// Subset-OR Porcupine oracle over all 2^nInc subsets of incomplete operations.
		synthRet := maxSeq + 10
		pLin := false
		emptySubsetLin := false
		for mask := range 1 << len(incPorcOps) {
			subset := make([]porcupine.Operation, 0, len(compPorcOps)+len(incPorcOps))
			subset = append(subset, compPorcOps...)
			for b, op := range incPorcOps {
				if (mask & (1 << b)) != 0 {
					op.Return = synthRet
					subset = append(subset, op)
				}
			}
			pRes, _ := porcupine.CheckOperationsVerbose(porcModel, subset, 2*time.Second)
			if pRes == porcupine.Unknown {
				t.Fatalf("trial %d mask %d: unexpected Porcupine Unknown", trial, mask)
			}
			if pRes == porcupine.Ok {
				pLin = true
				if mask == 0 {
					emptySubsetLin = true
				}
			}
		}

		if hLin != pLin {
			t.Fatalf("DISAGREEMENT on incomplete trial %d: homun=%s porcupine_subset_or=%v\n%s",
				trial, hRes.Verdict, pLin, linearize.FormatTimeline(homunOps))
		}
		if hLin {
			linCount++
			if !emptySubsetLin {
				neededIncompleteCount++
			}
		} else {
			nonLinCount++
		}
	}

	t.Logf("Porcupine incomplete-op differential test: linearizable=%d (needed_incomplete=%d) non-linearizable=%d (0 disagreements)",
		linCount, neededIncompleteCount, nonLinCount)
	if linCount == 0 || nonLinCount == 0 || neededIncompleteCount == 0 {
		t.Fatalf("expected non-trivial coverage (lin=%d needed_incomplete=%d nonLin=%d)", linCount, neededIncompleteCount, nonLinCount)
	}
}
