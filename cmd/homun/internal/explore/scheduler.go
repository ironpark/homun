package explore

import "math"

type roundTelemetry struct {
	NewFindings    int
	CovHits        int64
	CovEdges       int64
	CovBuckets     int64
	NoveltyHits    int64
	CmpProgress    int64
	PeakCorpusSize int
	FrontierDelta  int
}

func (rt *roundTelemetry) add(other roundTelemetry) {
	rt.NewFindings += other.NewFindings
	rt.CovHits += other.CovHits
	rt.CovEdges += other.CovEdges
	rt.CovBuckets += other.CovBuckets
	rt.NoveltyHits += other.NoveltyHits
	rt.CmpProgress += other.CmpProgress
	if other.PeakCorpusSize > rt.PeakCorpusSize {
		rt.PeakCorpusSize = other.PeakCorpusSize
	}
	rt.FrontierDelta += other.FrontierDelta
}

func (rt roundTelemetry) hasAnyCoverageSignal() bool {
	return rt.CovHits > 0 || rt.CovEdges > 0 || rt.CovBuckets > 0 ||
		rt.NoveltyHits > 0 || rt.CmpProgress > 0 || rt.PeakCorpusSize > 0
}

type strategyArm struct {
	mode        Mode
	pulls       int
	findings    int
	covHits     int64
	covEdges    int64
	covBuckets  int64
	noveltyHits int64
	cmpProgress int64
	totalReward float64
}

// ucbScheduler implements a deterministic UCB1 multi-armed bandit across the three
// concrete exploration strategies (default, swarm, coverage) for `-mode=adaptive`.
type ucbScheduler struct {
	arms       []strategyArm
	totalPulls int
	maxReward  float64
	exploreC   float64
}

func newUCBScheduler() *ucbScheduler {
	return &ucbScheduler{
		arms: []strategyArm{
			{mode: ModeDefault},
			{mode: ModeSwarm},
			{mode: ModeCoverage},
		},
		exploreC: math.Sqrt2,
	}
}

// Select chooses the next round strategy deterministically.
// Each arm is tried once during warmup (default -> swarm -> coverage), after which
// UCB1 balances empirical reward with logarithmic exploration bonus.
func (s *ucbScheduler) Select() Mode {
	for i := range s.arms {
		if s.arms[i].pulls == 0 {
			return s.arms[i].mode
		}
	}
	logN := math.Log(float64(max(s.totalPulls, 1)))
	scale := max(1.0, s.maxReward)
	bestIdx := 0
	bestScore := math.Inf(-1)
	for i := range s.arms {
		a := &s.arms[i]
		mean := (a.totalReward / float64(a.pulls)) / scale
		bonus := s.exploreC * math.Sqrt(logN/float64(a.pulls))
		score := mean + bonus
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	return s.arms[bestIdx].mode
}

// computeRoundReward converts per-round discoveries and coverage/CmpLog progress into a
// bounded non-negative scalar reward for UCB1 arm updates.
func computeRoundReward(obs roundTelemetry) float64 {
	covSignal := float64(max(obs.CovHits, 0)) +
		float64(max(obs.CovEdges, 0)) +
		0.5*float64(max(obs.CovBuckets, 0)) +
		0.5*float64(max(obs.NoveltyHits, 0)) +
		float64(max(obs.CmpProgress, 0))
	return 10.0*float64(max(obs.NewFindings, 0)) +
		math.Log1p(covSignal) +
		1.5*math.Log1p(float64(max(obs.FrontierDelta, 0)))
}

// Observe records the outcome of a completed round for mode.
func (s *ucbScheduler) Observe(mode Mode, obs roundTelemetry) {
	reward := computeRoundReward(obs)
	if reward > s.maxReward {
		s.maxReward = reward
	}
	for i := range s.arms {
		if s.arms[i].mode == mode {
			a := &s.arms[i]
			a.pulls++
			a.findings += max(obs.NewFindings, 0)
			a.covHits += max(obs.CovHits, 0)
			a.covEdges += max(obs.CovEdges, 0)
			a.covBuckets += max(obs.CovBuckets, 0)
			a.noveltyHits += max(obs.NoveltyHits, 0)
			a.cmpProgress += max(obs.CmpProgress, 0)
			a.totalReward += reward
			s.totalPulls++
			return
		}
	}
}

// Summary returns deterministic per-strategy statistics in arm order.
func (s *ucbScheduler) Summary() []StrategyArmStats {
	out := make([]StrategyArmStats, len(s.arms))
	for i, a := range s.arms {
		out[i] = StrategyArmStats{
			Mode:        string(a.mode),
			Rounds:      a.pulls,
			Findings:    a.findings,
			CovHits:     a.covHits,
			CovEdges:    a.covEdges,
			CovBuckets:  a.covBuckets,
			NoveltyHits: a.noveltyHits,
			CmpProgress: a.cmpProgress,
			TotalReward: math.Round(a.totalReward*1000) / 1000,
		}
	}
	return out
}
