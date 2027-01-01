// Package explore implements the continuous simulation and exploration runner (`homun explore`).
package explore

import (
	"fmt"
	"io"
	"time"
)

// Mode selects how homun explore configures per-round exploration strategies.
type Mode string

const (
	ModeMixed    Mode = "mixed"
	ModeAdaptive Mode = "adaptive"
	ModeDefault  Mode = "default"
	ModeSwarm    Mode = "swarm"
	ModeCoverage Mode = "coverage"
)

// FailOn selects which findings trigger a non-zero exit code (1).
type FailOn string

const (
	FailOnAny FailOn = "any"
	FailOnNew FailOn = "new"
)

// ExitError carries an explicit CLI exit code (1, 2, 130, 143).
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

// Options configures an exploration run.
type Options struct {
	Dir               string
	Packages          []string
	Duration          time.Duration
	Rounds            int
	Checks            int
	Workers           int
	Parallel          int
	MaxFailures       int
	MaxFindings       int
	Mode              Mode
	Seed              uint64
	RunPattern        string
	SkipPattern       string
	RoundTimeout      time.Duration
	FailFast          bool
	FailOn            FailOn
	BaselinePath      string
	OutDir            string
	SARIFPath         string
	FrontierDir       string
	Summary           string
	SaveCorpus        bool
	Tags              string
	Race              bool
	Cover             bool
	CoverSet          bool // true when -cover was explicitly passed on the CLI
	CoverPkg          string
	Inject            string
	InjectPkgs        []string
	InjectDeps        bool
	InjectGranularity string
	Verbose           bool
	Version           string

	Stdout io.Writer
	Stderr io.Writer
}

// BaselineFindingRef summarizes a finding from the baseline report that was not reproduced.
type BaselineFindingRef struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Package    string `json:"package"`
	PropID     string `json:"prop_id"`
	TestName   string `json:"test_name"`
	FailureSig string `json:"failure_sig"`
	Summary    string `json:"summary,omitempty"`
}

// BaselineSummary records comparison results against a previous homun.explore.v1 report.
type BaselineSummary struct {
	Path             string               `json:"path"`
	TotalFindings    int                  `json:"total_findings"`
	NewFindings      int                  `json:"new_findings"`
	ExistingFindings int                  `json:"existing_findings"`
	ResolvedFindings int                  `json:"resolved_findings"`
	Resolved         []BaselineFindingRef `json:"resolved,omitempty"`
}

// FrontierSummary records persistent coverage-guided frontier corpus counts.
type FrontierSummary struct {
	Dir          string `json:"dir"`
	InitialSeeds int    `json:"initial_seeds"`
	FinalSeeds   int    `json:"final_seeds"`
	AddedSeeds   int    `json:"added_seeds"`
}

// InjectSummary records active -inject settings in report.json.
type InjectSummary struct {
	Targets      []string `json:"targets"`
	Packages     []string `json:"packages"`
	Deps         bool     `json:"deps,omitempty"`
	OverlayCover bool     `json:"overlay_cover,omitempty"`
	Granularity  string   `json:"granularity,omitempty"`
}

// StrategyArmStats summarizes per-strategy selections and rewards under -mode=adaptive.
type StrategyArmStats struct {
	Mode        string  `json:"mode"`
	Rounds      int     `json:"rounds"`
	Findings    int     `json:"findings"`
	CovHits     int64   `json:"cov_hits,omitempty"`
	CovEdges    int64   `json:"cov_edges,omitempty"`
	CovBuckets  int64   `json:"cov_buckets,omitempty"`
	NoveltyHits int64   `json:"novelty_hits,omitempty"`
	CmpProgress int64   `json:"cmp_progress,omitempty"`
	TotalReward float64 `json:"total_reward"`
}

// ExploreCoverageSummary aggregates runtime coverage, novelty, and CmpLog telemetry across rounds.
type ExploreCoverageSummary struct {
	CovHits        int64              `json:"cov_hits"`
	CovEdges       int64              `json:"cov_edges,omitempty"`
	CovBuckets     int64              `json:"cov_buckets,omitempty"`
	NoveltyHits    int64              `json:"novelty_hits,omitempty"`
	CmpProgress    int64              `json:"cmp_progress,omitempty"`
	PeakCorpusSize int                `json:"peak_corpus_size,omitempty"`
	StrategyStats  []StrategyArmStats `json:"strategy_stats,omitempty"`
}

// Report is the machine-readable homun.explore.v1 JSON schema.
type Report struct {
	Schema            string                  `json:"schema"`
	MasterSeed        uint64                  `json:"master_seed"`
	MasterSeedHex     string                  `json:"master_seed_hex"`
	Mode              string                  `json:"mode"`
	CoverEnabled      bool                    `json:"cover_enabled"`
	CoverMode         string                  `json:"cover_mode,omitempty"`
	Parallel          int                     `json:"parallel,omitempty"`
	StartedAt         time.Time               `json:"started_at"`
	FinishedAt        time.Time               `json:"finished_at"`
	DurationMS        int64                   `json:"duration_ms"`
	Interrupted       bool                    `json:"interrupted"`
	StopReason        string                  `json:"stop_reason"`
	RoundsCompleted   int                     `json:"rounds_completed"`
	Packages          []string                `json:"packages"`
	SkippedPackages   []string                `json:"skipped_packages,omitempty"`
	TotalChecks       int64                   `json:"total_checks"`
	TotalDiscards     int64                   `json:"total_discards"`
	TotalRuns         int                     `json:"total_runs"`
	UniqueFindings    int                     `json:"unique_findings"`
	NewFindings       int                     `json:"new_findings"`
	KnownFindings     int                     `json:"known_findings"`
	TotalOccurrences  int                     `json:"total_occurrences"`
	FindingsTruncated bool                    `json:"findings_truncated,omitempty"`
	Baseline          *BaselineSummary        `json:"baseline,omitempty"`
	Frontier          *FrontierSummary        `json:"frontier,omitempty"`
	Inject            *InjectSummary          `json:"inject,omitempty"`
	Coverage          *ExploreCoverageSummary `json:"coverage,omitempty"`
	Warnings          []string                `json:"warnings,omitempty"`
	Findings          []*Finding              `json:"findings"`
}

// Finding represents one deduplicated counterexample or test failure.
type Finding struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Package         string   `json:"package"`
	PropID          string   `json:"prop_id"`
	TestName        string   `json:"test_name"`
	FailureSig      string   `json:"failure_sig"`
	Summary         string   `json:"summary,omitempty"`
	Known           bool     `json:"known,omitempty"`
	BaselineStatus  string   `json:"baseline_status,omitempty"`
	AlsoFound       bool     `json:"also_found,omitempty"`
	Verified        bool     `json:"verified,omitempty"`
	Flaky           bool     `json:"flaky,omitempty"`
	ShrinkStatus    string   `json:"shrink_status,omitempty"`
	OrigChoices     int      `json:"orig_choices,omitempty"`
	MinChoices      int      `json:"min_choices,omitempty"`
	Occurrences     int      `json:"occurrences"`
	FirstRound      int      `json:"first_round"`
	BestRound       int      `json:"best_round"`
	BestMode        string   `json:"best_mode"`
	BestSeed        uint64   `json:"best_seed"`
	BestSeedHex     string   `json:"best_seed_hex"`
	SeedsSeen       []uint64 `json:"seeds_seen,omitempty"`
	ReplayToken     string   `json:"replay_token,omitempty"`
	ReplayFile      string   `json:"replay_file,omitempty"`
	TraceJSONFile   string   `json:"trace_json_file,omitempty"`
	CorpusSavedFile string   `json:"corpus_saved_file,omitempty"`
	ReproduceCmd    string   `json:"reproduce_cmd"`
	InspectCmd      string   `json:"inspect_cmd,omitempty"`

	// Internal tracking fields (not serialized).
	ExplicitPropID  bool     `json:"-"`
	DuplicatePropID bool     `json:"-"`
	CorpusSubdir    string   `json:"-"`
	CustomCorpusDir bool     `json:"-"`
	StagedTracePath string   `json:"-"`
	DecodedCount    int      `json:"-"`
	DecodedValues   []uint64 `json:"-"`
	ValidToken      bool     `json:"-"`
}

type runtimeEvent struct {
	V               int    `json:"v"`
	PID             int    `json:"pid"`
	Kind            string `json:"kind"`
	PropID          string `json:"prop_id"`
	TestName        string `json:"test_name"`
	ExplicitPropID  bool   `json:"explicit_prop_id"`
	DuplicatePropID bool   `json:"duplicate_prop_id"`
	Known           bool   `json:"known"`
	AlsoFound       bool   `json:"also_found"`
	FailureSig      string `json:"failure_sig"`
	ReplayToken     string `json:"replay_token"`
	OrigChoices     int    `json:"orig_choices"`
	MinChoices      int    `json:"min_choices"`
	ShrinkStatus    string `json:"shrink_status"`
	Flaky           bool   `json:"flaky"`
	Seed            uint64 `json:"seed"`
	Checks          int    `json:"checks"`
	Discards        int    `json:"discards"`
	CovHits         int    `json:"cov_hits"`
	CovBuckets      int    `json:"cov_buckets"`
	CovEdges        int    `json:"cov_edges"`
	NoveltyHits     int    `json:"novelty_hits"`
	CmpProgress     int    `json:"cmp_progress"`
	CorpusSize      int    `json:"corpus_size"`
	Summary         string `json:"summary"`
	TraceJSONFile   string `json:"trace_json_file"`
	CorpusSubdir    string `json:"corpus_subdir"`
	CustomCorpusDir bool   `json:"custom_corpus_dir"`
}

func formatSeedHex(seed uint64) string {
	return fmt.Sprintf("0x%016x", seed)
}
