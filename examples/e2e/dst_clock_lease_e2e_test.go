package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

// leaseMode selects which distributed lease implementation is under test:
//   - leaseBugWallClock: checks expiry via wall-clock Now() (broken under backward NTP JumpWall)
//   - leaseBugNoDriftMargin: uses monotonic Mono() but assumes 1.0x identical clock speed (broken under SetRate drift)
//   - leaseFixedDriftSafe: uses monotonic Mono() with conservative drift safety factor (sound under bounded drift + NTP jumps)
type leaseMode uint8

const (
	leaseFixedDriftSafe leaseMode = iota
	leaseBugWallClock
	leaseBugNoDriftMargin
)

const (
	e2eLeaseDuration = 200 * time.Millisecond
	e2eMaxClockRate  = 2.0 // max drift ratio between coordinator and holder in ClockFaultConfig
	e2eMinClockRate  = 0.5
	e2eMaxDriftRatio = e2eMaxClockRate / e2eMinClockRate // 4.0x worst-case ratio
)

type leaseNode struct {
	id        sim.NodeID
	clk       *sim.NodeClock
	hasLease  bool
	leaseTerm int
	expWall   time.Time
	expMono   time.Duration
}

func (n *leaseNode) thinksLeader(mode leaseMode) bool {
	if !n.hasLease {
		return false
	}
	if mode == leaseBugWallClock {
		return n.clk.Now().Before(n.expWall)
	}
	return n.clk.Mono() < n.expMono
}

type leaseCluster struct {
	mode      leaseMode
	clk       *sim.Clock
	coordClk  *sim.NodeClock
	nodes     map[sim.NodeID]*leaseNode
	order     []sim.NodeID
	holder    sim.NodeID
	term      int
	coordExpM time.Duration // coordinator monotonic lease expiry
	grants    int
}

func newLeaseCluster(mode leaseMode) *leaseCluster {
	allNodes := []sim.NodeID{"coord", "n0", "n1"}
	clk := sim.NewClock(sim.ClockConfig{
		Nodes: allNodes,
	})
	c := &leaseCluster{
		mode:     mode,
		clk:      clk,
		coordClk: clk.Node("coord"),
		nodes:    make(map[sim.NodeID]*leaseNode, 2),
		order:    []sim.NodeID{"n0", "n1"},
	}
	for _, id := range c.order {
		c.nodes[id] = &leaseNode{id: id, clk: clk.Node(id)}
	}
	return c
}

func (c *leaseCluster) acquire(id sim.NodeID) string {
	nowCoordMono := c.coordClk.Mono()
	if c.holder != "" && nowCoordMono < c.coordExpM {
		return fmt.Sprintf("busy(%s)", c.holder)
	}
	// Coordinator grants a fresh lease for e2eLeaseDuration on coordinator's monotonic clock.
	c.term++
	c.holder = id
	c.coordExpM = nowCoordMono + e2eLeaseDuration
	c.grants++

	nd := c.nodes[id]
	nd.hasLease = true
	nd.leaseTerm = c.term
	switch c.mode {
	case leaseBugWallClock:
		nd.expWall = nd.clk.Now().Add(e2eLeaseDuration)
	case leaseBugNoDriftMargin:
		nd.expMono = nd.clk.Mono() + e2eLeaseDuration
	case leaseFixedDriftSafe:
		// Holder uses conservative monotonic bound: lease / maxDriftRatio so even if
		// coordinator runs at 2.0x and holder runs at 0.5x, holder expires before coordinator.
		safeLocal := time.Duration(float64(e2eLeaseDuration) / e2eMaxDriftRatio)
		nd.expMono = nd.clk.Mono() + safeLocal
	}
	return fmt.Sprintf("granted %s term=%d", id, c.term)
}

func (c *leaseCluster) checkNoSplitBrain() error {
	var leaders []sim.NodeID
	for _, id := range c.order {
		if c.nodes[id].thinksLeader(c.mode) {
			leaders = append(leaders, id)
		}
	}
	if len(leaders) > 1 {
		return fmt.Errorf("SPLIT-BRAIN: multiple nodes believe they hold valid lease simultaneously: %v\n%s",
			leaders, c.clk.FormatTrace())
	}
	return nil
}

func buildClockLeaseConfig(mode leaseMode, allowDrift, allowWallJump bool) stateful.Config[*leaseCluster, struct{}] {
	allNodes := []sim.NodeID{"coord", "n0", "n1"}
	clockCfg := sim.ClockFaultConfig{
		Nodes:           allNodes,
		ResetAllWeight:  1,
		ResetNodeWeight: 1,
		JumpStep:        100 * time.Millisecond,
		MaxJumpTicks:    4,
		Rates:           []float64{1.0, 0.75, 1.25, 0.50, 2.00},
	}
	if allowDrift {
		clockCfg.SetRateWeight = 3
	}
	if allowWallJump {
		clockCfg.JumpWallWeight = 3
	}

	// JumpMonoWeight stays 0: bounded-drift lease protocols tolerate bounded rate drift and
	// NTP wall jumps, not unbounded forward monotonic jumps on the coordinator.
	actions := []stateful.ActionSpec[*leaseCluster, struct{}]{
		stateful.StaticRule("lease:Advance", 5, gen.IntRange(1, 4),
			func(_ *leaseCluster, ticks int) time.Duration {
				d := time.Duration(ticks) * 60 * time.Millisecond
				homun.Advance(d)
				return d
			},
			func(_ *struct{}, _ int, _ time.Duration) error { return nil },
		),
		stateful.StaticRule("lease:Acquire", 5, gen.IntRange(0, 1),
			func(c *leaseCluster, nodeIdx int) string {
				return c.acquire(c.order[nodeIdx])
			},
			func(_ *struct{}, _ int, _ string) error { return nil },
		),
	}
	actions = append(actions, sim.ClockActions[*leaseCluster, struct{}](
		func(c *leaseCluster) *sim.Clock { return c.clk },
		clockCfg,
	)...)

	return stateful.Config[*leaseCluster, struct{}]{
		MaxSteps:       40,
		UseSyncTest:    true,
		NewSUT:         func() *leaseCluster { return newLeaseCluster(mode) },
		CloseSUT:       func(c *leaseCluster) { c.clk.Close() },
		NewModel:       func() struct{} { return struct{}{} },
		Actions:        actions,
		CheckInvariant: func(c *leaseCluster, _ struct{}) error { return c.checkNoSplitBrain() },
		Final: func(t *homun.T, c *leaseCluster, _ struct{}) {
			st := c.clk.Stats()
			t.Cover("lease_granted", 60, c.grants >= 2)
			if allowDrift {
				t.Cover("clock_drifted", 30, st.RateChanges > 0)
			}
			if allowWallJump {
				t.Cover("clock_wall_jumped", 30, st.WallJumps > 0)
			}
		},
	}
}

func TestE2EClockLease_DriftSafeMonotonicLeasePasses(t *testing.T) {
	stateful.Run(t, buildClockLeaseConfig(leaseFixedDriftSafe, true, true),
		homun.WithSeed(20261218),
		homun.WithChecks(60),
		homun.WithNoCache(),
	)
}

func TestE2EClockLease_CatchesWallClockJumpAndDriftSplitBrainAndReplays(t *testing.T) {
	cases := []struct {
		name          string
		envRun        string
		envReplay     string
		propID        string
		mode          leaseMode
		allowDrift    bool
		allowWallJump bool
	}{
		{
			name:          "wall_clock_ntp_jump",
			envRun:        "HOMUN_E2E_CLK_WALL_BUG",
			envReplay:     "HOMUN_E2E_CLK_WALL_REPLAY",
			propID:        "e2e_clock_wall_bug",
			mode:          leaseBugWallClock,
			allowDrift:    false,
			allowWallJump: true,
		},
		{
			name:          "monotonic_drift_overlap",
			envRun:        "HOMUN_E2E_CLK_DRIFT_BUG",
			envReplay:     "HOMUN_E2E_CLK_DRIFT_REPLAY",
			propID:        "e2e_clock_drift_bug",
			mode:          leaseBugNoDriftMargin,
			allowDrift:    true,
			allowWallJump: false,
		},
	}

	for _, tc := range cases {
		if tok := os.Getenv(tc.envReplay); tok != "" {
			homun.Replay(t, tok, stateful.Property(buildClockLeaseConfig(tc.mode, tc.allowDrift, tc.allowWallJump)),
				homun.WithPropID(tc.propID),
			)
			return
		}
		if os.Getenv(tc.envRun) == "1" {
			stateful.Run(t, buildClockLeaseConfig(tc.mode, tc.allowDrift, tc.allowWallJump),
				homun.WithPropID(tc.propID),
				homun.WithSeed(20261218),
				homun.WithChecks(100),
				homun.WithMaxShrinks(250),
				homun.WithNoCache(),
			)
			return
		}
	}

	tokRe := regexp.MustCompile(`v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EClockLease_CatchesWallClockJumpAndDriftSplitBrainAndReplays$")
			cmd.Env = sanitizedDSTSubprocessEnv(tc.envRun+"=1", "CI=true")
			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			if err == nil {
				t.Fatalf("%s: expected SPLIT-BRAIN failure, but passed:\n%s", tc.name, out)
			}
			tok := tokRe.FindString(out)
			if tok == "" {
				t.Fatalf("%s: missing v1: replay token in output:\n%s", tc.name, out)
			}

			// 3x strict Replay stability on buggy mode.
			for run := 1; run <= 3; run++ {
				repCmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EClockLease_CatchesWallClockJumpAndDriftSplitBrainAndReplays$")
				repCmd.Env = sanitizedDSTSubprocessEnv(tc.envReplay+"="+tok, "CI=true")
				if repOut, repErr := repCmd.CombinedOutput(); repErr == nil {
					t.Fatalf("%s replay #%d: did not reproduce SPLIT-BRAIN:\n%s", tc.name, run, string(repOut))
				}
			}

			// Exact same token MUST PASS against the drift-safe monotonic lease implementation!
			homun.Replay(t, tok, stateful.Property(buildClockLeaseConfig(leaseFixedDriftSafe, tc.allowDrift, tc.allowWallJump)),
				homun.WithPropID(tc.propID),
			)
		})
	}
}
