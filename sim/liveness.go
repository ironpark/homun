package sim

import (
	"fmt"
	"time"
)

const (
	defaultConvergeStep         = 10 * time.Millisecond
	defaultConvergeMaxSteps     = 200
	defaultConvergeDeliverLimit = 1000
)

// ConvergeConfig configures post-fault deterministic recovery and liveness convergence
// verification via HealAndConverge.
type ConvergeConfig struct {
	// Step is the virtual time increment advanced per round (default 10ms; negative panics).
	Step time.Duration
	// MaxSteps caps the maximum advance/deliver rounds before returning an error
	// (default 200; negative panics).
	MaxSteps int
	// DeliverLimit caps messages delivered per DeliverAll call (default 1000; negative panics).
	DeliverLimit int
	// KeepPartitions skips Network.HealAll when true (e.g. verifying majority-quorum liveness
	// while a minority partition remains isolated).
	KeepPartitions bool
	// KeepDelays skips Network.ClearDelays when true.
	KeepDelays bool
	// RestartCrashed restarts all currently crashed nodes in deterministic Network.Nodes()
	// order before pumping. Ignored when RestartNodes is non-empty.
	RestartCrashed bool
	// RestartNodes restarts only the specified nodes (if currently crashed) in order.
	RestartNodes []NodeID
	// Tick is an optional per-round hook invoked before advancing virtual time (e.g. to trigger
	// periodic elections, heartbeats, or anti-entropy sync). step is 0-indexed.
	Tick func(step int)
	// Check is the required convergence predicate. Returning nil signals convergence; a non-nil
	// error explains why convergence has not yet occurred and is wrapped on failure.
	Check func() error
}

// HealAndConverge heals network faults according to cfg and deterministically pumps
// virtual time and message delivery until cfg.Check returns nil or cfg.MaxSteps elapses.
//
// Must be called from the single DST driver goroutine (typically inside homun.SyncTest
// after a fault-injection phase or inside stateful.Config.Final).
func HealAndConverge[M any](net *Network[M], cfg ConvergeConfig) error {
	if net == nil {
		panic("sim.HealAndConverge: net must not be nil")
	}
	if cfg.Check == nil {
		panic("sim.HealAndConverge: ConvergeConfig.Check must not be nil")
	}
	if cfg.Step < 0 {
		panic("sim.HealAndConverge: ConvergeConfig.Step must not be negative")
	}
	if cfg.MaxSteps < 0 {
		panic("sim.HealAndConverge: ConvergeConfig.MaxSteps must not be negative")
	}
	if cfg.DeliverLimit < 0 {
		panic("sim.HealAndConverge: ConvergeConfig.DeliverLimit must not be negative")
	}

	step := cfg.Step
	if step == 0 {
		step = defaultConvergeStep
	}
	maxSteps := cfg.MaxSteps
	if maxSteps == 0 {
		maxSteps = defaultConvergeMaxSteps
	}
	deliverLimit := cfg.DeliverLimit
	if deliverLimit == 0 {
		deliverLimit = defaultConvergeDeliverLimit
	}

	if !cfg.KeepPartitions {
		net.HealAll()
	}
	if !cfg.KeepDelays {
		net.ClearDelays()
	}
	if len(cfg.RestartNodes) > 0 {
		for _, id := range cfg.RestartNodes {
			if net.IsCrashed(id) {
				net.Restart(id)
			}
		}
	} else if cfg.RestartCrashed {
		for _, id := range net.Nodes() {
			if net.IsCrashed(id) {
				net.Restart(id)
			}
		}
	}

	net.DeliverAll(deliverLimit)
	lastErr := cfg.Check()
	if lastErr == nil {
		return nil
	}

	for i := range maxSteps {
		if cfg.Tick != nil {
			cfg.Tick(i)
			net.DeliverAll(deliverLimit)
			if lastErr = cfg.Check(); lastErr == nil {
				return nil
			}
		}
		net.Advance(step)
		net.DeliverAll(deliverLimit)
		if lastErr = cfg.Check(); lastErr == nil {
			return nil
		}
	}

	return fmt.Errorf("sim.HealAndConverge: failed to converge after %d steps (elapsed=%s, pending=%d): %w",
		maxSteps, net.Elapsed(), len(net.Pending()), lastErr)
}
