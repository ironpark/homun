package sim_test

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sim"
)

func TestHealAndConverge_PartitionCrashAndQuorum(t *testing.T) {
	t.Run("heal_partition_and_restart_crashed_converges", func(t *testing.T) {
		synctest.Test(t, func(st *testing.T) {
			state := map[sim.NodeID]int{"n1": 5, "n2": 0, "n3": 0}
			restarted := make(map[sim.NodeID]bool)
			var net *sim.Network[int]
			net = sim.New(sim.Config[int]{
				Nodes: []sim.NodeID{"n1", "n2", "n3"},
				OnRestart: func(id sim.NodeID) {
					restarted[id] = true
				},
				Deliver: func(env sim.Envelope[int]) {
					if env.Payload > state[env.To] {
						state[env.To] = env.Payload
					}
				},
			})

			net.Isolate("n1")
			net.SetDelay("n1", "n2", 5*time.Second)
			net.Crash("n3")

			// Sends during partition/crash are dropped.
			net.Send("n1", "n2", 5)
			net.Send("n1", "n3", 5)

			err := sim.HealAndConverge(net, sim.ConvergeConfig{
				Step:           20 * time.Millisecond,
				MaxSteps:       10,
				RestartCrashed: true,
				Tick: func(step int) {
					if step == 1 {
						net.Send("n1", "n2", state["n1"])
						net.Send("n1", "n3", state["n1"])
					}
				},
				Check: func() error {
					for _, id := range []sim.NodeID{"n1", "n2", "n3"} {
						if state[id] != 5 {
							return fmt.Errorf("node %s has %d, want 5", id, state[id])
						}
					}
					return nil
				},
			})
			if err != nil {
				st.Fatalf("expected convergence, got: %v", err)
			}
			if !restarted["n3"] {
				st.Fatal("expected crashed node n3 to be restarted")
			}
			if net.IsCut("n1", "n2") || net.Delay("n1", "n2") != 0 {
				st.Fatal("expected partitions and delays to be cleared")
			}
		})
	})

	t.Run("keep_partitions_and_selective_restart", func(t *testing.T) {
		synctest.Test(t, func(st *testing.T) {
			state := map[sim.NodeID]int{"n1": 7, "n2": 0, "n3": 0}
			var net *sim.Network[int]
			net = sim.New(sim.Config[int]{
				Nodes: []sim.NodeID{"n1", "n2", "n3"},
				Deliver: func(env sim.Envelope[int]) {
					state[env.To] = env.Payload
				},
			})
			net.Isolate("n3")
			net.Crash("n2")
			net.Crash("n3")

			err := sim.HealAndConverge(net, sim.ConvergeConfig{
				Step:           10 * time.Millisecond,
				MaxSteps:       5,
				KeepPartitions: true,
				RestartNodes:   []sim.NodeID{"n2"},
				Tick: func(_ int) {
					net.Send("n1", "n2", state["n1"])
				},
				Check: func() error {
					if state["n1"] == 7 && state["n2"] == 7 {
						return nil
					}
					return errors.New("quorum not converged")
				},
			})
			if err != nil {
				st.Fatalf("expected majority quorum convergence, got: %v", err)
			}
			if !net.IsCrashed("n3") || !net.IsCut("n1", "n3") {
				st.Fatal("expected minority node n3 to stay crashed and partitioned")
			}
		})
	})

	t.Run("timeout_wraps_check_error_and_failure_id", func(t *testing.T) {
		synctest.Test(t, func(st *testing.T) {
			net := sim.New(sim.Config[int]{
				Nodes:   []sim.NodeID{"n1", "n2"},
				Deliver: func(sim.Envelope[int]) {},
			})
			sentinel := homun.WithFailureID("dst:no_leader", errors.New("no leader elected"))
			err := sim.HealAndConverge(net, sim.ConvergeConfig{
				Step:     15 * time.Millisecond,
				MaxSteps: 4,
				Check:    func() error { return sentinel },
			})
			if err == nil {
				st.Fatal("expected convergence error")
			}
			if !errors.Is(err, sentinel) {
				st.Fatalf("expected returned error to wrap sentinel, got: %v", err)
			}
			if id, ok := homun.FailureIDOf(err); !ok || id != "dst:no_leader" {
				st.Fatalf("expected FailureIDOf=%q, got (%q, %v)", "dst:no_leader", id, ok)
			}
			if net.Elapsed() != 60*time.Millisecond {
				st.Fatalf("expected virtual elapsed=60ms (4*15ms), got %s", net.Elapsed())
			}
		})
	})

	t.Run("validation_panics", func(t *testing.T) {
		synctest.Test(t, func(st *testing.T) {
			net := sim.New(sim.Config[int]{
				Nodes:   []sim.NodeID{"n1"},
				Deliver: func(sim.Envelope[int]) {},
			})
			mustPanic := func(name string, fn func()) {
				defer func() {
					if recover() == nil {
						st.Fatalf("%s: expected panic", name)
					}
				}()
				fn()
			}
			mustPanic("nil net", func() { _ = sim.HealAndConverge[int](nil, sim.ConvergeConfig{Check: func() error { return nil }}) })
			mustPanic("nil Check", func() { _ = sim.HealAndConverge(net, sim.ConvergeConfig{}) })
			mustPanic("neg Step", func() { _ = sim.HealAndConverge(net, sim.ConvergeConfig{Step: -1, Check: func() error { return nil }}) })
			mustPanic("neg MaxSteps", func() {
				_ = sim.HealAndConverge(net, sim.ConvergeConfig{MaxSteps: -1, Check: func() error { return nil }})
			})
			mustPanic("neg DeliverLimit", func() {
				_ = sim.HealAndConverge(net, sim.ConvergeConfig{DeliverLimit: -1, Check: func() error { return nil }})
			})
		})
	})
}
