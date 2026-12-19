package sim_test

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	dyadicRateNums := [...]int64{1, 2, 4, 8, 16} // 0.25x, 0.5x, 1.0x, 2.0x, 4.0x
	const (
		timerDeadline = 100 * time.Millisecond
		tickerPeriod  = 120 * time.Millisecond
		afDeadline    = 150 * time.Millisecond
	)

	type clockSUT struct {
		cluster *sim.Clock
		node    *sim.NodeClock
		timer   *sim.Timer
		ticker  *sim.Ticker
		af      *sim.Timer
		afFired atomic.Bool
	}
	type clockModel struct {
		rateNum      int64 // rate = rateNum / 4.0
		mono         time.Duration
		wallOffset   time.Duration
		timerFired   bool
		tickerNext   time.Duration
		afShouldFire bool
	}
	type stepObs struct {
		beforeMono time.Duration
		afterMono  time.Duration
		beforeNow  time.Time
		afterNow   time.Time
		timerGot   bool
		tickGot    bool
		tickBurst  bool
		afFired    bool
	}

	probeTimers := func(sut *clockSUT) (timerGot, tickGot, tickBurst, afFired bool) {
		synctest.Wait()
		select {
		case <-sut.timer.C():
			timerGot = true
		default:
		}
		select {
		case <-sut.ticker.C():
			tickGot = true
			synctest.Wait()
			select {
			case <-sut.ticker.C():
				tickBurst = true
			default:
			}
		default:
		}
		afFired = sut.afFired.Load()
		return
	}

	checkAndUpdateTimers := func(m *clockModel, obs stepObs) error {
		if obs.tickBurst {
			return fmt.Errorf("ticker delivered burst tick at mono=%v", m.mono)
		}
		if !m.timerFired {
			wantTimer := m.mono >= timerDeadline
			if obs.timerGot != wantTimer {
				return fmt.Errorf("timer fired=%v, want %v at mono=%v (deadline=%v)", obs.timerGot, wantTimer, m.mono, timerDeadline)
			}
			if obs.timerGot {
				m.timerFired = true
			}
		} else if obs.timerGot {
			return fmt.Errorf("one-shot timer fired a second time at mono=%v", m.mono)
		}

		wantTick := m.mono >= m.tickerNext
		if obs.tickGot != wantTick {
			return fmt.Errorf("ticker fired=%v, want %v at mono=%v (next=%v)", obs.tickGot, wantTick, m.mono, m.tickerNext)
		}
		if obs.tickGot {
			steps := (m.mono - m.tickerNext) / tickerPeriod
			m.tickerNext += (steps + 1) * tickerPeriod
		}

		m.afShouldFire = m.mono >= afDeadline
		if obs.afFired != m.afShouldFire {
			return fmt.Errorf("AfterFunc fired=%v, want %v at mono=%v (deadline=%v)", obs.afFired, m.afShouldFire, m.mono, afDeadline)
		}
		return nil
	}

	prop := stateful.Property(stateful.Config[*clockSUT, clockModel]{
		NewSUT: func() *clockSUT {
			c := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n1"},
				BaseTime: baseWall,
			})
			n := c.Node("n1")
			s := &clockSUT{
				cluster: c,
				node:    n,
				timer:   n.NewTimer(timerDeadline),
				ticker:  n.NewTicker(tickerPeriod),
			}
			s.af = n.AfterFunc(afDeadline, func() {
				s.afFired.Store(true)
			})
			return s
		},
		CloseSUT: func(s *clockSUT) {
			s.timer.Stop()
			s.ticker.Stop()
			s.af.Stop()
			s.cluster.Close()
		},
		NewModel: func() clockModel {
			return clockModel{
				rateNum:    4, // 1.0x
				tickerNext: tickerPeriod,
			}
		},
		MaxSteps: 25,
		Actions: []stateful.ActionSpec[*clockSUT, clockModel]{
			stateful.StaticRule("Advance", 3, gen.IntRange(1, 40),
				func(sut *clockSUT, steps4ms int) stepObs {
					beforeMono := sut.node.Mono()
					beforeNow := sut.node.Now()
					homun.Advance(time.Duration(steps4ms) * 4 * time.Millisecond)
					timerGot, tickGot, tickBurst, afFired := probeTimers(sut)
					return stepObs{
						beforeMono: beforeMono,
						afterMono:  sut.node.Mono(),
						beforeNow:  beforeNow,
						afterNow:   sut.node.Now(),
						timerGot:   timerGot,
						tickGot:    tickGot,
						tickBurst:  tickBurst,
						afFired:    afFired,
					}
				},
				func(m *clockModel, steps4ms int, obs stepObs) error {
					deltaLocal := time.Duration(steps4ms) * time.Duration(m.rateNum) * time.Millisecond
					m.mono += deltaLocal
					wantNow := baseWall.Add(m.mono + m.wallOffset)
					if obs.afterMono != m.mono {
						return fmt.Errorf("Advance(%dms) at %d/4x: Mono=%v, want %v", steps4ms*4, m.rateNum, obs.afterMono, m.mono)
					}
					if !obs.afterNow.Equal(wantNow) {
						return fmt.Errorf("Advance(%dms) at %d/4x: Now=%v, want %v", steps4ms*4, m.rateNum, obs.afterNow, wantNow)
					}
					return checkAndUpdateTimers(m, obs)
				},
			),
			stateful.StaticRule("JumpWall", 2, gen.IntRange(-5000, 5000),
				func(sut *clockSUT, ms int) stepObs {
					beforeMono := sut.node.Mono()
					beforeNow := sut.node.Now()
					sut.cluster.JumpWall("n1", time.Duration(ms)*time.Millisecond)
					return stepObs{
						beforeMono: beforeMono,
						afterMono:  sut.node.Mono(),
						beforeNow:  beforeNow,
						afterNow:   sut.node.Now(),
						afFired:    sut.afFired.Load(),
					}
				},
				func(m *clockModel, ms int, obs stepObs) error {
					m.wallOffset += time.Duration(ms) * time.Millisecond
					wantNow := baseWall.Add(m.mono + m.wallOffset)
					if obs.beforeMono != m.mono || obs.afterMono != m.mono {
						return fmt.Errorf("JumpWall altered Mono(): before=%v after=%v want=%v", obs.beforeMono, obs.afterMono, m.mono)
					}
					if !obs.afterNow.Equal(wantNow) {
						return fmt.Errorf("JumpWall(%dms): Now=%v, want %v", ms, obs.afterNow, wantNow)
					}
					if obs.afFired != m.afShouldFire {
						return fmt.Errorf("JumpWall changed AfterFunc state: got=%v want=%v", obs.afFired, m.afShouldFire)
					}
					return nil
				},
			),
			stateful.StaticRule("SetRate", 2, gen.IntRange(0, len(dyadicRateNums)-1),
				func(sut *clockSUT, rateIdx int) stepObs {
					beforeMono := sut.node.Mono()
					beforeNow := sut.node.Now()
					sut.cluster.SetRate("n1", float64(dyadicRateNums[rateIdx])/4.0)
					return stepObs{
						beforeMono: beforeMono,
						afterMono:  sut.node.Mono(),
						beforeNow:  beforeNow,
						afterNow:   sut.node.Now(),
						afFired:    sut.afFired.Load(),
					}
				},
				func(m *clockModel, rateIdx int, obs stepObs) error {
					m.rateNum = dyadicRateNums[rateIdx]
					wantNow := baseWall.Add(m.mono + m.wallOffset)
					if obs.beforeMono != m.mono || obs.afterMono != m.mono {
						return fmt.Errorf("SetRate altered Mono(): before=%v after=%v want=%v", obs.beforeMono, obs.afterMono, m.mono)
					}
					if !obs.afterNow.Equal(wantNow) {
						return fmt.Errorf("SetRate altered Now(): got=%v want=%v", obs.afterNow, wantNow)
					}
					if obs.afFired != m.afShouldFire {
						return fmt.Errorf("SetRate changed AfterFunc state: got=%v want=%v", obs.afFired, m.afShouldFire)
					}
					return nil
				},
			),
			stateful.StaticRule("JumpMono", 2, gen.IntRange(0, 500),
				func(sut *clockSUT, ms int) stepObs {
					beforeMono := sut.node.Mono()
					beforeNow := sut.node.Now()
					sut.cluster.JumpMono("n1", time.Duration(ms)*time.Millisecond)
					timerGot, tickGot, tickBurst, afFired := probeTimers(sut)
					return stepObs{
						beforeMono: beforeMono,
						afterMono:  sut.node.Mono(),
						beforeNow:  beforeNow,
						afterNow:   sut.node.Now(),
						timerGot:   timerGot,
						tickGot:    tickGot,
						tickBurst:  tickBurst,
						afFired:    afFired,
					}
				},
				func(m *clockModel, ms int, obs stepObs) error {
					delta := time.Duration(ms) * time.Millisecond
					m.mono += delta
					wantNow := baseWall.Add(m.mono + m.wallOffset)
					if obs.afterMono-obs.beforeMono != delta || obs.afterMono != m.mono {
						return fmt.Errorf("JumpMono(%dms): before=%v after=%v want=%v", ms, obs.beforeMono, obs.afterMono, m.mono)
					}
					if obs.afterNow.Sub(obs.beforeNow) != delta || !obs.afterNow.Equal(wantNow) {
						return fmt.Errorf("JumpMono(%dms): Now before=%v after=%v want=%v", ms, obs.beforeNow, obs.afterNow, wantNow)
					}
					return checkAndUpdateTimers(m, obs)
				},
			),
		},
		CheckInvariant: func(sut *clockSUT, m clockModel) error {
			if got := sut.node.Mono(); got != m.mono {
				return fmt.Errorf("invariant Mono()=%v, want %v", got, m.mono)
			}
			wantNow := baseWall.Add(m.mono + m.wallOffset)
			if got := sut.node.Now(); !got.Equal(wantNow) {
				return fmt.Errorf("invariant Now()=%v, want %v", got, wantNow)
			}
			if got := sut.afFired.Load(); got != m.afShouldFire {
				return fmt.Errorf("invariant AfterFunc fired=%v, want %v", got, m.afShouldFire)
			}
			if !m.timerFired {
				select {
				case <-sut.timer.C():
					return fmt.Errorf("invariant: timer fired prematurely at mono=%v", m.mono)
				default:
				}
			}
			select {
			case <-sut.ticker.C():
				return fmt.Errorf("invariant: ticker fired prematurely at mono=%v (next=%v)", m.mono, m.tickerNext)
			default:
			}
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
