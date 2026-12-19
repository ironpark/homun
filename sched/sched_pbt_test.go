package sched_test

import (
	"context"
	"encoding/json"
	"slices"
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
			turn := make(chan struct{})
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
				close(turn)
			})
			sched.Go(func() {
				defer wg.Done()
				sched.Recv(turn)
				gate.RLock()
				b.Lock()
				a.Lock()
				a.Unlock()
				b.Unlock()
				gate.RUnlock()
			})
			wg.Wait()
		})
		if len(rep.LockOrderWarnings) != 1 {
			ht.Fatalf("expected exactly 1 Goodlock warning when only shared gate.RLock() is held, got %+v", rep.LockOrderWarnings)
		}
		w := rep.LockOrderWarnings[0]
		if w.LockA != "M1" || w.LockB != "M2" {
			ht.Fatalf("expected LockA=M1 LockB=M2, got %+v", w)
		}
	}, homun.WithChecks(10), homun.WithSeed(7), homun.WithWorkers(1), homun.WithNoCache())
}

func TestSched_SelectStartEdgeCasesActiveAndChannelHelpers(t *testing.T) {
	// 1. sched.Active() outside vs inside sched.Run (root & child) vs after.
	if sched.Active() {
		t.Fatalf("sched.Active() = true outside sched.Run, want false")
	}
	if got := sched.SelectStart(-1); got != 0 {
		t.Fatalf("SelectStart(-1) outside sched.Run = %d, want 0", got)
	}

	// 2. Multi-worker per-worker selectCount determinism & SelectStart(-1) inside sched.Run.
	runTwoWorkers := func() (w1Seq, w2Seq []int) {
		homun.Check(t, func(ht *homun.T) {
			sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 400}, func(_ context.Context) {
				if !sched.Active() {
					ht.Fatalf("sched.Active() = false on root inside sched.Run")
				}
				if got := sched.SelectStart(-1); got != 0 {
					ht.Fatalf("SelectStart(-1) inside sched.Run = %d, want 0", got)
				}
				var wg sched.WaitGroup
				wg.Go(func() {
					if !sched.Active() {
						ht.Fatalf("sched.Active() = false on child inside sched.Run")
					}
					for range 5 {
						w1Seq = append(w1Seq, sched.SelectStart(5))
						sched.Point()
					}
				})
				wg.Go(func() {
					for range 5 {
						w2Seq = append(w2Seq, sched.SelectStart(5))
						sched.Point()
					}
				})
				wg.Wait()
			})
		}, homun.WithPropID("select_start_multi"), homun.WithChecks(1), homun.WithSeed(31), homun.WithWorkers(1), homun.WithNoCache())
		return w1Seq, w2Seq
	}
	a1, a2 := runTwoWorkers()
	b1, b2 := runTwoWorkers()
	if !slices.Equal(a1, b1) || !slices.Equal(a2, b2) {
		t.Fatalf("per-worker SelectStart not deterministic across identical seeds: (%v,%v) vs (%v,%v)", a1, a2, b1, b2)
	}
	for idx, seq := range [][]int{a1, a2} {
		for k := 1; k < len(seq); k++ {
			want := (seq[0] + k) % 5
			if seq[k] != want {
				t.Fatalf("worker %d selectCount not independent round-robin: %v", idx, seq)
			}
		}
	}
	if sched.Active() {
		t.Fatalf("sched.Active() = true after sched.Run exited, want false")
	}

	// 3. Untracked SelectStart inside sched.Run -> FailureUntracked.
	t.Run("untracked_select_start", func(t *testing.T) {
		report, _ := runExpectFail(t, func(ht *homun.T) {
			sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = sched.SelectStart(3)
				}()
				<-done
			})
		}, homun.WithChecks(1), homun.WithMaxShrinks(0), homun.WithSeed(1))
		if !strings.Contains(report, sched.FailureUntracked) {
			t.Fatalf("expected %s for untracked SelectStart, got:\n%s", sched.FailureUntracked, report)
		}
	})

	// 4. AsRecv and AsSend (including distinct defined channel types).
	type myBiChan chan int
	type myRecvChan <-chan int
	type mySendChan chan<- int

	bi := make(myBiChan, 2)
	var raw chan int = bi
	var rCh myRecvChan = raw
	var sCh mySendChan = raw

	sendPlain := sched.AsSend(bi)
	recvPlain := sched.AsRecv(bi)
	sendFromDef := sched.AsSend(sCh)
	recvFromDef := sched.AsRecv(rCh)

	sendPlain <- 10
	sendFromDef <- 20
	if got1, got2 := <-recvPlain, <-recvFromDef; got1 != 10 || got2 != 20 {
		t.Fatalf("AsSend/AsRecv values = (%d, %d), want (10, 20)", got1, got2)
	}
	if sched.AsRecv(bi) != sched.AsRecv(rCh) {
		t.Fatalf("expected AsRecv(bi) == AsRecv(rCh) for aliased defined channel types")
	}
	if sched.AsSend(bi) != sched.AsSend(sCh) {
		t.Fatalf("expected AsSend(bi) == AsSend(sCh) for aliased defined channel types")
	}
}
