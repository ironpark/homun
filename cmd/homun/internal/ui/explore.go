package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ExploreBaselineRef mirrors explore.BaselineFindingRef in homun.explore.v1 reports.
type ExploreBaselineRef struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Package    string `json:"package"`
	PropID     string `json:"prop_id"`
	TestName   string `json:"test_name"`
	FailureSig string `json:"failure_sig"`
	Summary    string `json:"summary,omitempty"`
}

// ExploreBaselineSummary mirrors explore.BaselineSummary in homun.explore.v1 reports.
type ExploreBaselineSummary struct {
	Path             string               `json:"path"`
	TotalFindings    int                  `json:"total_findings"`
	NewFindings      int                  `json:"new_findings"`
	ExistingFindings int                  `json:"existing_findings"`
	ResolvedFindings int                  `json:"resolved_findings"`
	Resolved         []ExploreBaselineRef `json:"resolved,omitempty"`
}

// ExploreFrontierSummary mirrors explore.FrontierSummary in homun.explore.v1 reports.
type ExploreFrontierSummary struct {
	Dir          string `json:"dir"`
	InitialSeeds int    `json:"initial_seeds"`
	FinalSeeds   int    `json:"final_seeds"`
	AddedSeeds   int    `json:"added_seeds"`
}

// ExploreInjectSummary mirrors explore.InjectSummary in homun.explore.v1 reports.
type ExploreInjectSummary struct {
	Targets      []string `json:"targets"`
	Packages     []string `json:"packages"`
	Deps         bool     `json:"deps,omitempty"`
	OverlayCover bool     `json:"overlay_cover,omitempty"`
	Granularity  string   `json:"granularity,omitempty"`
}

// ExploreStrategyArm mirrors explore.StrategyArmStats in homun.explore.v1 reports.
type ExploreStrategyArm struct {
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

// ExploreCoverageSummary mirrors explore.ExploreCoverageSummary in homun.explore.v1 reports.
type ExploreCoverageSummary struct {
	CovHits        int64                `json:"cov_hits"`
	CovEdges       int64                `json:"cov_edges,omitempty"`
	CovBuckets     int64                `json:"cov_buckets,omitempty"`
	NoveltyHits    int64                `json:"novelty_hits,omitempty"`
	CmpProgress    int64                `json:"cmp_progress,omitempty"`
	PeakCorpusSize int                  `json:"peak_corpus_size,omitempty"`
	StrategyStats  []ExploreStrategyArm `json:"strategy_stats,omitempty"`
}

// ExploreFinding mirrors explore.Finding in homun.explore.v1 reports.
type ExploreFinding struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Package         string `json:"package"`
	PropID          string `json:"prop_id"`
	TestName        string `json:"test_name"`
	FailureSig      string `json:"failure_sig"`
	Summary         string `json:"summary,omitempty"`
	Known           bool   `json:"known,omitempty"`
	BaselineStatus  string `json:"baseline_status,omitempty"`
	AlsoFound       bool   `json:"also_found,omitempty"`
	Verified        bool   `json:"verified,omitempty"`
	Flaky           bool   `json:"flaky,omitempty"`
	ShrinkStatus    string `json:"shrink_status,omitempty"`
	OrigChoices     int    `json:"orig_choices,omitempty"`
	MinChoices      int    `json:"min_choices,omitempty"`
	Occurrences     int    `json:"occurrences"`
	FirstRound      int    `json:"first_round"`
	BestRound       int    `json:"best_round"`
	BestMode        string `json:"best_mode"`
	BestSeed        uint64 `json:"best_seed"`
	BestSeedHex     string `json:"best_seed_hex"`
	ReplayToken     string `json:"replay_token,omitempty"`
	ReplayFile      string `json:"replay_file,omitempty"`
	TraceJSONFile   string `json:"trace_json_file,omitempty"`
	CorpusSavedFile string `json:"corpus_saved_file,omitempty"`
	ReproduceCmd    string `json:"reproduce_cmd"`
	InspectCmd      string `json:"inspect_cmd,omitempty"`

	// DemoTab optionally maps a built-in demo finding directly to a trace tab index (>= 0).
	DemoTab int `json:"-"`
}

// ExploreReport mirrors explore.Report (schema "homun.explore.v1") for `homun ui -explore`.
type ExploreReport struct {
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
	TotalChecks       int64                   `json:"total_checks"`
	TotalDiscards     int64                   `json:"total_discards"`
	TotalRuns         int                     `json:"total_runs"`
	UniqueFindings    int                     `json:"unique_findings"`
	NewFindings       int                     `json:"new_findings"`
	KnownFindings     int                     `json:"known_findings"`
	TotalOccurrences  int                     `json:"total_occurrences"`
	FindingsTruncated bool                    `json:"findings_truncated,omitempty"`
	Baseline          *ExploreBaselineSummary `json:"baseline,omitempty"`
	Frontier          *ExploreFrontierSummary `json:"frontier,omitempty"`
	Inject            *ExploreInjectSummary   `json:"inject,omitempty"`
	Coverage          *ExploreCoverageSummary `json:"coverage,omitempty"`
	Warnings          []string                `json:"warnings,omitempty"`
	Findings          []ExploreFinding        `json:"findings"`

	ReportDir  string `json:"-"`
	SourcePath string `json:"-"`
}

// LoadExploreReport reads and validates a regular non-symlink homun.explore.v1 JSON report.
func LoadExploreReport(path string) (*ExploreReport, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat explore report %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("explore report %s must be a regular non-symlink file", path)
	}
	if fi.Size() > maxTraceFileBytes {
		return nil, fmt.Errorf("explore report %s exceeds %d byte limit", path, maxTraceFileBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open explore report %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxTraceFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read explore report %s: %w", path, err)
	}
	if len(data) > maxTraceFileBytes {
		return nil, fmt.Errorf("explore report %s exceeds %d byte limit", path, maxTraceFileBytes)
	}
	var rep ExploreReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, fmt.Errorf("parse explore report %s: %w", path, err)
	}
	if rep.Schema != "homun.explore.v1" {
		return nil, fmt.Errorf("explore report %s has unsupported schema %q (expected homun.explore.v1)", path, rep.Schema)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	rep.SourcePath = absPath
	rep.ReportDir = filepath.Dir(absPath)
	for i := range rep.Findings {
		rep.Findings[i].DemoTab = -1
	}
	return &rep, nil
}

// ResolveFindingTracePath safely resolves f.TraceJSONFile confined within rep.ReportDir.
// Returns ("", nil) when no trace file is attached; returns an error if the path escapes
// rep.ReportDir or points to a symlink/non-regular file.
func ResolveFindingTracePath(rep *ExploreReport, f ExploreFinding) (string, error) {
	if rep == nil || strings.TrimSpace(f.TraceJSONFile) == "" || rep.ReportDir == "" {
		return "", nil
	}
	relPath := filepath.FromSlash(strings.TrimSpace(f.TraceJSONFile))
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("refusing absolute trace path %q in explore report", f.TraceJSONFile)
	}
	baseDir, err := filepath.Abs(rep.ReportDir)
	if err != nil {
		return "", err
	}
	cand := filepath.Clean(filepath.Join(baseDir, relPath))
	rel, err := filepath.Rel(baseDir, cand)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("refusing trace path %q escaping report directory", f.TraceJSONFile)
	}
	fi, err := os.Lstat(cand)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("trace file %q must be a regular non-symlink file", f.TraceJSONFile)
	}
	return cand, nil
}

func sanitizeTestFuncSuffix(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 40; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "Case"
	}
	return out
}

func anchorTestRegex(testName string) string {
	parts := strings.Split(testName, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

// FormatEmitGoCmd formats a copy-pasteable `homun replay -emit-go=...` command for f,
// or "" if f does not carry a replay token or replay file.
func FormatEmitGoCmd(rep *ExploreReport, f ExploreFinding) string {
	hasTok := strings.HasPrefix(strings.TrimSpace(f.ReplayToken), "v1:")
	hasFile := strings.TrimSpace(f.ReplayFile) != ""
	if !hasTok && !hasFile {
		return ""
	}
	testIdent := "TestRepro_" + sanitizeTestFuncSuffix(f.PropID)
	parts := []string{"homun", "replay", "-emit-go=" + testIdent}
	if f.TestName != "" {
		parts = append(parts, "-run="+shellToken(anchorTestRegex(f.TestName)))
	}
	if f.Package != "" {
		parts = append(parts, "-pkg="+shellToken(f.Package))
	}
	if hasFile && (!hasTok || len(f.ReplayToken) > 2048) {
		replayPath := filepath.ToSlash(f.ReplayFile)
		if rep != nil && rep.ReportDir != "" && !filepath.IsAbs(f.ReplayFile) {
			replayPath = filepath.ToSlash(filepath.Join(rep.ReportDir, filepath.FromSlash(f.ReplayFile)))
		}
		parts = append(parts, shellToken(replayPath))
	} else {
		parts = append(parts, shellToken(strings.TrimSpace(f.ReplayToken)))
	}
	return strings.Join(parts, " ")
}

func findingStatusLabel(f ExploreFinding) string {
	if f.BaselineStatus != "" {
		return f.BaselineStatus
	}
	if f.Known {
		return "known"
	}
	return "new"
}

func matchesExploreFilter(f ExploreFinding, filter string) bool {
	switch filter {
	case "New":
		if f.BaselineStatus != "" {
			return f.BaselineStatus == "new"
		}
		return !f.Known
	case "Existing":
		return f.BaselineStatus == "existing"
	case "Known":
		return f.Known
	case "Verified":
		return f.Verified
	default:
		return true
	}
}

func matchesExploreQuery(f ExploreFinding, q string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return true
	}
	return strings.Contains(strings.ToLower(f.Package), q) ||
		strings.Contains(strings.ToLower(f.PropID), q) ||
		strings.Contains(strings.ToLower(f.TestName), q) ||
		strings.Contains(strings.ToLower(f.FailureSig), q) ||
		strings.Contains(strings.ToLower(f.Summary), q)
}

// DemoExploreReport returns a realistic built-in homun.explore.v1 sample linked to DemoDocument's traces.
func DemoExploreReport() *ExploreReport {
	return &ExploreReport{
		Schema:           "homun.explore.v1",
		MasterSeed:       20270102,
		MasterSeedHex:    "0x0000000001354a3e",
		Mode:             "adaptive",
		CoverEnabled:     true,
		CoverMode:        "overlay",
		Parallel:         2,
		DurationMS:       4820,
		StopReason:       "rounds_completed",
		RoundsCompleted:  12,
		Packages:         []string{"example.com/cluster/kv", "example.com/gateway/wallet", "example.com/bank/transfer"},
		TotalChecks:      4800,
		TotalDiscards:    42,
		TotalRuns:        36,
		UniqueFindings:   3,
		NewFindings:      1,
		KnownFindings:    2,
		TotalOccurrences: 11,
		Baseline: &ExploreBaselineSummary{
			Path:             "baseline/report.json",
			TotalFindings:    3,
			NewFindings:      1,
			ExistingFindings: 2,
			ResolvedFindings: 1,
			Resolved: []ExploreBaselineRef{
				{
					ID:         "resolved_wal_crc",
					Kind:       "failure",
					Package:    "example.com/storage/wal",
					PropID:     "TestWALCrashRecovery",
					TestName:   "TestWALCrashRecovery",
					FailureSig: "assert(@wal_test.go:88)",
					Summary:    "torn tail record accepted without CRC verification",
				},
			},
		},
		Frontier: &ExploreFrontierSummary{
			Dir:          ".homun-frontier",
			InitialSeeds: 24,
			FinalSeeds:   41,
			AddedSeeds:   17,
		},
		Coverage: &ExploreCoverageSummary{
			CovHits:        84,
			CovEdges:       142,
			CovBuckets:     63,
			NoveltyHits:    29,
			CmpProgress:    19,
			PeakCorpusSize: 47,
			StrategyStats: []ExploreStrategyArm{
				{Mode: "default", Rounds: 2, Findings: 0, CovHits: 12, TotalReward: 2.56},
				{Mode: "swarm", Rounds: 3, Findings: 1, CovHits: 21, TotalReward: 13.42},
				{Mode: "coverage", Rounds: 7, Findings: 2, CovHits: 51, CovEdges: 142, CmpProgress: 19, TotalReward: 29.85},
			},
		},
		Findings: []ExploreFinding{
			{
				ID:             "dst_split_brain",
				Kind:           "failure",
				Package:        "example.com/cluster/kv",
				PropID:         "TestLeaderLeaseSplitBrain",
				TestName:       "TestLeaderLeaseSplitBrain",
				FailureSig:     "id=dst:dual_active_lease",
				Summary:        "split-brain dual active read leases: n0(term=1) and n1(term=2)",
				BaselineStatus: "new",
				Verified:       true,
				OrigChoices:    64,
				MinChoices:     16,
				Occurrences:    4,
				FirstRound:     3,
				BestRound:      6,
				BestMode:       "coverage",
				BestSeed:       99812441,
				BestSeedHex:    "0x0000000005f30099",
				ReplayToken:    "v1:9ee8f7d7:16:2b51e07be041112d:01020000010102010800010001070100",
				TraceJSONFile:  "findings/dst_split_brain.trace.json",
				ReproduceCmd:   "HOMUN_REPLAY='v1:9ee8f7d7:16:2b51e07be041112d:01020000010102010800010001070100' go test -count=1 -run '^TestLeaderLeaseSplitBrain$' example.com/cluster/kv",
				DemoTab:        0,
			},
			{
				ID:             "wallet_double_spend",
				Kind:           "failure",
				Package:        "example.com/gateway/wallet",
				PropID:         "TestHTTPWalletLinearizable",
				TestName:       "TestHTTPWalletLinearizable",
				FailureSig:     "id=stateful:non_linearizable",
				Summary:        "Withdraw(s1, 80) returned 200 OK; model expected ErrInsufficientFunds",
				Known:          true,
				BaselineStatus: "existing",
				Verified:       true,
				OrigChoices:    48,
				MinChoices:     14,
				Occurrences:    5,
				FirstRound:     2,
				BestRound:      4,
				BestMode:       "swarm",
				BestSeed:       7731201,
				BestSeedHex:    "0x000000000075f801",
				ReplayToken:    "v1:4a19c0f1:14:98ab31cd004e2f11:01000201030100040100",
				TraceJSONFile:  "findings/wallet_double_spend.trace.json",
				ReproduceCmd:   "HOMUN_REPLAY='v1:4a19c0f1:14:98ab31cd004e2f11:01000201030100040100' go test -count=1 -run '^TestHTTPWalletLinearizable$' example.com/gateway/wallet",
				DemoTab:        1,
			},
			{
				ID:             "transfer_abba_deadlock",
				Kind:           "failure",
				Package:        "example.com/bank/transfer",
				PropID:         "TestAccountTransferSched",
				TestName:       "TestAccountTransferSched",
				FailureSig:     "id=sched:deadlock",
				Summary:        "lock wait-for cycle 0.0 -> 0.1 -> 0.0 (M2 / M1)",
				Known:          true,
				BaselineStatus: "existing",
				Verified:       true,
				OrigChoices:    29,
				MinChoices:     11,
				Occurrences:    2,
				FirstRound:     5,
				BestRound:      9,
				BestMode:       "coverage",
				BestSeed:       419002,
				BestSeedHex:    "0x00000000000664ba",
				ReplayToken:    "v1:7c31b208:11:5e12a9804c33df10:0102000300010201000201",
				TraceJSONFile:  "findings/transfer_abba_deadlock.trace.json",
				ReproduceCmd:   "HOMUN_REPLAY='v1:7c31b208:11:5e12a9804c33df10:0102000300010201000201' homun test -inject=sched -- -count=1 -run '^TestAccountTransferSched$' example.com/bank/transfer",
				DemoTab:        4,
			},
		},
	}
}
