package sim_test

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	injectrand "github.com/ironpark/homun/inject/math/rand"
	injectrandv2 "github.com/ironpark/homun/inject/math/rand/v2"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

func TestNodeEnv_PBT_LIFOScopingPanicRecoveryAndParallelIsolation(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		ids := ht.Draw("ids", gen.SliceOf(gen.StringAlphaNum(1, 6), 1, 6))
		panicAt := ht.Draw("panicAt", gen.IntRange(-1, len(ids)-1))

		ht.Always("initial_node_nil", sim.CurrentNode() == nil)

		var runLevel func(idx int)
		runLevel = func(idx int) {
			if idx >= len(ids) {
				return
			}
			prev := sim.CurrentNode()
			env := &sim.NodeEnv{ID: sim.NodeID(ids[idx])}
			defer func() {
				if r := recover(); r != nil {
					ht.Always("panic_restored_prev", sim.CurrentNode() == prev)
					if idx > 0 {
						panic(r)
					}
				}
			}()
			sim.WithNode(env, func() {
				ht.Always("active_node_matches", sim.CurrentNode() == env)

				var wg sync.WaitGroup
				var childSaw *sim.NodeEnv
				wg.Add(1)
				sim.Go(func() {
					defer wg.Done()
					childSaw = sim.CurrentNode()
				})
				wg.Wait()
				ht.Always("child_inherits_env", childSaw == env)

				if idx == panicAt {
					panic("boom")
				}
				runLevel(idx + 1)
				ht.Always("post_child_restored_self", sim.CurrentNode() == env)
			})
			ht.Always("post_withnode_restored_prev", sim.CurrentNode() == prev)
		}

		runLevel(0)
		ht.Always("final_node_nil", sim.CurrentNode() == nil)
	}, homun.WithChecks(80), homun.WithWorkers(4))
}

func TestSimRandAndInjectRand_PBT_BitExactDeterminism(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		seed := ht.Draw("seed", gen.Uint64())
		ops := ht.Draw("ops", gen.SliceOf(gen.IntRange(0, 4), 1, 32))

		ref := sim.NewRand(seed)
		env := &sim.NodeEnv{ID: "n1", Rand: sim.NewRand(seed)}

		sim.WithNode(env, func() {
			for _, op := range ops {
				switch op {
				case 0:
					ht.Always("u64_match", injectrandv2.Uint64() == ref.Uint64())
				case 1:
					ht.Always("intn_match", injectrandv2.IntN(1000) == ref.IntN(1000))
				case 2:
					ht.Always("int64n_match", injectrandv2.Int64N(1<<40) == ref.Int64N(1<<40))
				case 3:
					ht.Always("f64_match", injectrandv2.Float64() == ref.Float64())
				case 4:
					ht.Always("perm_match", slices.Equal(injectrandv2.Perm(7), ref.Perm(7)))
				}
			}
		})

		var seqA, seqB []int64
		sim.WithNode(&sim.NodeEnv{ID: "n2", Rand: sim.NewRand(seed)}, func() {
			for range 8 {
				seqA = append(seqA, injectrand.Int63n(100000))
			}
		})
		sim.WithNode(&sim.NodeEnv{ID: "n2", Rand: sim.NewRand(seed)}, func() {
			for range 8 {
				seqB = append(seqB, injectrand.Int63n(100000))
			}
		})
		ht.Always("v1_deterministic", slices.Equal(seqA, seqB))
	}, homun.WithChecks(80), homun.WithWorkers(4))
}

func TestClock_Stateful_MonotonicAndWallModel(t *testing.T) {
	baseWall := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	type clockSUT struct {
		cluster *sim.Clock
		node    *sim.NodeClock
	}
	type clockModel struct {
		lastMono time.Duration
	}

	prop := stateful.Property(stateful.Config[*clockSUT, clockModel]{
		NewSUT: func() *clockSUT {
			c := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n1"},
				BaseTime: baseWall,
			})
			return &clockSUT{cluster: c, node: c.Node("n1")}
		},
		CloseSUT: func(s *clockSUT) {
			s.cluster.Close()
		},
		NewModel: func() clockModel { return clockModel{} },
		MaxSteps: 25,
		Actions: []stateful.ActionSpec[*clockSUT, clockModel]{
			stateful.StaticRule("Advance", 3, gen.IntRange(1, 500),
				func(sut *clockSUT, ms int) time.Duration {
					homun.Advance(time.Duration(ms) * time.Millisecond)
					return sut.node.Mono()
				},
				func(m *clockModel, _ int, got time.Duration) error {
					if got < m.lastMono {
						return fmt.Errorf("monotonic clock regressed: prev=%v got=%v", m.lastMono, got)
					}
					m.lastMono = got
					return nil
				},
			),
			stateful.StaticRule("JumpWall", 2, gen.IntRange(-5000, 5000),
				func(sut *clockSUT, ms int) [2]time.Duration {
					before := sut.node.Mono()
					sut.cluster.JumpWall("n1", time.Duration(ms)*time.Millisecond)
					return [2]time.Duration{before, sut.node.Mono()}
				},
				func(m *clockModel, _ int, res [2]time.Duration) error {
					if res[0] != res[1] {
						return fmt.Errorf("JumpWall altered Mono(): before=%v after=%v", res[0], res[1])
					}
					return nil
				},
			),
			stateful.StaticRule("SetRate", 2, gen.IntRange(2, 20),
				func(sut *clockSUT, tenths int) time.Duration {
					sut.cluster.SetRate("n1", float64(tenths)/10.0)
					return sut.node.Mono()
				},
				func(m *clockModel, _ int, got time.Duration) error {
					if got < m.lastMono {
						return fmt.Errorf("SetRate regressed Mono(): prev=%v got=%v", m.lastMono, got)
					}
					m.lastMono = got
					return nil
				},
			),
			stateful.StaticRule("JumpMono", 1, gen.IntRange(0, 1000),
				func(sut *clockSUT, ms int) time.Duration {
					sut.cluster.JumpMono("n1", time.Duration(ms)*time.Millisecond)
					return sut.node.Mono()
				},
				func(m *clockModel, ms int, got time.Duration) error {
					wantMin := m.lastMono + time.Duration(ms)*time.Millisecond
					if got < wantMin {
						return fmt.Errorf("JumpMono advanced less than requested: prev=%v jump=%dms got=%v", m.lastMono, ms, got)
					}
					m.lastMono = got
					return nil
				},
			),
		},
		CheckInvariant: func(sut *clockSUT, _ clockModel) error {
			tm := sut.node.NewTimer(0)
			if !tm.Stop() {
				return fmt.Errorf("expected NewTimer(0).Stop() to return true when draining unread tick")
			}
			select {
			case <-tm.C():
				return fmt.Errorf("expected timer channel to be drained after Stop()")
			default:
				return nil
			}
		},
	})

	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, prop)
	}, homun.WithChecks(40), homun.WithWorkers(1))
}
