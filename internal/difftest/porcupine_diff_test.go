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
