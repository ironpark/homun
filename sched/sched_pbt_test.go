package sched_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
)

func TestSched_PBT_SelectStartBoundsFairnessAndTraceJSON(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		n := ht.Draw("arms", gen.IntRange(2, 8))
		var starts []int
		rep := sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			for range n {
				s := sched.SelectStart(n)
				ht.Always("select_start_in_bounds", s >= 0 && s < n)
				starts = append(starts, s)
			}
		})
		seen := make(map[int]bool, n)
		for _, s := range starts {
			seen[s] = true
		}
		ht.Always("select_start_covers_all_arms", len(seen) == n)

		raw, err := rep.MarshalTraceJSON("select_pbt", "v1:deadbeef:0:0000000000000000:", "")
		ht.Always("trace_marshal_ok", err == nil && len(raw) > 0)
		ht.Always("trace_no_raw_ptr", !strings.Contains(string(raw), "0x"))
		var doc struct {
			SchemaVersion int    `json:"schema_version"`
			Kind          string `json:"kind"`
			Events        []struct {
				Step int `json:"step"`
			} `json:"events"`
		}
		ht.Always("trace_valid_json", json.Unmarshal(raw, &doc) == nil && doc.SchemaVersion == 1 && doc.Kind == "sched")
		for i := 1; i < len(doc.Events); i++ {
			ht.Always("trace_steps_monotonic", doc.Events[i].Step >= doc.Events[i-1].Step)
		}
	}, homun.WithChecks(40), homun.WithWorkers(1))
}

func TestSched_PBT_GoodlockOrderedAndGateProtectedNoFalsePositives(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		numLocks := ht.Draw("numLocks", gen.IntRange(2, 4))
		useGate := ht.Draw("useGate", gen.Bool())
		pairs := ht.Draw("pairs", gen.SliceOf(
			gen.IntRange(0, numLocks-1),
			2, 6,
		))

		rep := sched.Run(ht, sched.Config{
			DetectLockOrder: true,
			FailOnLockOrder: true,
			MaxSteps:        500,
		}, func(_ context.Context) {
			locks := make([]sched.Mutex, numLocks)
			var gate sched.Mutex
			var wg sched.WaitGroup

			for wIdx := range 2 {
				wg.Add(1)
				start := wIdx
				sched.Go(func() {
					defer wg.Done()
					for i := start; i+1 < len(pairs); i += 2 {
						a, b := pairs[i], pairs[i+1]
						if a == b {
							continue
						}
						if useGate {
							gate.Lock()
							locks[a].Lock()
							locks[b].Lock()
							locks[b].Unlock()
							locks[a].Unlock()
							gate.Unlock()
						} else {
							if a > b {
								a, b = b, a
							}
							locks[a].Lock()
							locks[b].Lock()
							locks[b].Unlock()
							locks[a].Unlock()
						}
					}
				})
			}
			wg.Wait()
		})
		ht.Always("goodlock_zero_false_positives", len(rep.LockOrderWarnings) == 0)
		ht.Sometimes("goodlock_tested_gate", useGate)
		ht.Sometimes("goodlock_tested_ordered", !useGate)
	}, homun.WithChecks(40), homun.WithWorkers(1), homun.WithExpectReached("goodlock_tested_gate", "goodlock_tested_ordered"))
}

func TestSched_GoodlockSharedRLockDoesNotActAsMutualExclusionGate(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		rep := sched.Run(ht, sched.Config{
			DetectLockOrder: true,
			MaxSteps:        500,
		}, func(_ context.Context) {
			var gate sched.RWMutex
			var a, b sched.Mutex
			var wg sched.WaitGroup

			// Two workers both holding gate.RLock() concurrently are NOT serialized,
			// so A->B and B->A under gate.RLock() IS a real AB/BA deadlock risk!
			wg.Add(2)
			sched.Go(func() {
				defer wg.Done()
				gate.RLock()
				a.Lock()
				b.Lock()
				b.Unlock()
				a.Unlock()
				gate.RUnlock()
			})
			sched.Go(func() {
				defer wg.Done()
				gate.RLock()
				b.Lock()
				a.Lock()
				a.Unlock()
				b.Unlock()
				gate.RUnlock()
			})
			wg.Wait()
		})
		if !rep.Deadlock && len(rep.LockOrderWarnings) == 0 {
			ht.Fatalf("expected Goodlock warning (or real deadlock) when only shared gate.RLock() is held")
		}
	}, homun.WithChecks(10), homun.WithSeed(7), homun.WithWorkers(1), homun.WithNoCache())
}
