package explore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUCBScheduler_WarmupExploitationAndExploration(t *testing.T) {
	s := newUCBScheduler()

	// Warmup pulls each arm once in deterministic order: default -> swarm -> coverage.
	wantWarmup := []Mode{ModeDefault, ModeSwarm, ModeCoverage}
	for i, want := range wantWarmup {
		got := s.Select()
		if got != want {
			t.Fatalf("warmup round %d: got %s, want %s", i, got, want)
		}
		obs := roundTelemetry{}
		if got == ModeCoverage {
			obs = roundTelemetry{CovHits: 12, CovEdges: 8, CmpProgress: 4}
		}
		s.Observe(got, obs)
	}

	// Over 20 post-warmup rounds where coverage continues finding signals and other arms stay quiet,
	// UCB1 must allocate the majority of rounds to coverage while still occasionally exploring others.
	counts := map[Mode]int{ModeDefault: 1, ModeSwarm: 1, ModeCoverage: 1}
	for range 20 {
		m := s.Select()
		counts[m]++
		obs := roundTelemetry{}
		if m == ModeCoverage {
			obs = roundTelemetry{CovHits: 6, CovEdges: 4, CmpProgress: 2}
		}
		s.Observe(m, obs)
	}

	if counts[ModeCoverage] <= counts[ModeDefault] || counts[ModeCoverage] <= counts[ModeSwarm] {
		t.Fatalf("expected coverage arm to dominate selections, got counts=%v", counts)
	}
	if counts[ModeDefault] < 2 || counts[ModeSwarm] < 2 {
		t.Fatalf("expected UCB1 to still explore lower-reward arms logarithmically, got counts=%v", counts)
	}

	stats := s.Summary()
	if len(stats) != 3 {
		t.Fatalf("expected 3 arm stats, got %d", len(stats))
	}
	if stats[0].Mode != string(ModeDefault) || stats[1].Mode != string(ModeSwarm) || stats[2].Mode != string(ModeCoverage) {
		t.Fatalf("unexpected arm summary order: %+v", stats)
	}
	if stats[2].CovHits == 0 || stats[2].CovEdges == 0 || stats[2].CmpProgress == 0 || stats[2].TotalReward <= 0 {
		t.Fatalf("expected populated telemetry in coverage arm summary: %+v", stats[2])
	}

	// Verify scale normalization prevents permanent starvation even after a large (+10) finding spike.
	s2 := newUCBScheduler()
	s2.Observe(s2.Select(), roundTelemetry{NewFindings: 1}) // default finds a bug (+10)
	s2.Observe(s2.Select(), roundTelemetry{})               // swarm = 0
	s2.Observe(s2.Select(), roundTelemetry{})               // coverage = 0
	seen := map[Mode]int{}
	for range 12 {
		m := s2.Select()
		seen[m]++
		s2.Observe(m, roundTelemetry{})
	}
	if seen[ModeSwarm] == 0 || seen[ModeCoverage] == 0 {
		t.Fatalf("scale-normalized UCB1 starved other arms after finding spike: %v", seen)
	}
}

func TestComputeRoundReward(t *testing.T) {
	zero := computeRoundReward(roundTelemetry{})
	if zero != 0 {
		t.Fatalf("expected 0 reward for empty telemetry, got %v", zero)
	}
	covOnly := computeRoundReward(roundTelemetry{CovHits: 5, CovEdges: 3, CovBuckets: 4, NoveltyHits: 2, CmpProgress: 1, FrontierDelta: 2})
	withFinding := computeRoundReward(roundTelemetry{NewFindings: 1})
	if covOnly <= 0 {
		t.Fatalf("expected positive reward for coverage telemetry, got %v", covOnly)
	}
	if withFinding <= covOnly {
		t.Fatalf("expected new finding reward (%v) to exceed routine coverage progress (%v)", withFinding, covOnly)
	}
}

func TestValidateAndNormalizeOptions_AdaptiveAndMixed(t *testing.T) {
	// Adaptive auto-enables coverage when -cover is not explicitly set.
	_, cover, norm, err := validateAndNormalizeOptions(Options{Mode: ModeAdaptive})
	if err != nil {
		t.Fatalf("unexpected error for ModeAdaptive: %v", err)
	}
	if !cover || norm.Mode != ModeAdaptive {
		t.Fatalf("expected cover=true and ModeAdaptive, got cover=%v mode=%s", cover, norm.Mode)
	}

	// Explicit -cover=false is honored for ModeAdaptive too.
	_, cover, _, err = validateAndNormalizeOptions(Options{Mode: ModeAdaptive, Cover: false, CoverSet: true})
	if err != nil || cover {
		t.Fatalf("expected explicit -cover=false to be honored for ModeAdaptive, got cover=%v err=%v", cover, err)
	}

	// ModeMixed round-robin remains strictly unchanged.
	wantMixed := []Mode{ModeDefault, ModeSwarm, ModeCoverage, ModeDefault, ModeSwarm, ModeCoverage}
	for i, want := range wantMixed {
		if got := modeForRound(ModeMixed, i); got != want {
			t.Fatalf("modeForRound(ModeMixed, %d) = %s, want %s", i, got, want)
		}
	}
}

func TestRunAdaptiveMode_EndToEndTelemetryAndReport(t *testing.T) {
	modDir := t.TempDir()
	root := repoRootDir(t)

	goMod := "module example.com/adaptivemod\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => " + root + "\n"
	prodSrc := `package adaptivemod

func Classify(x int) int {
	if x == 0 {
		return 0
	}
	if x > 50 {
		return 2
	}
	return 1
}
`
	testSrc := `package adaptivemod_test

import (
	"testing"

	"example.com/adaptivemod"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestClassifyAdaptive(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(-10, 100))
		res := adaptivemod.Classify(x)
		if res < 0 || res > 2 {
			ht.Fatalf("invalid class %d", res)
		}
	}, homun.WithChecks(40), homun.WithWorkers(1))
}
`
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "classify.go"), []byte(prodSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "classify_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"."},
		Mode:     ModeAdaptive,
		Rounds:   5,
		Seed:     42,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	if err != nil {
		t.Fatalf("explore.Run adaptive failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if rep.Mode != string(ModeAdaptive) || rep.RoundsCompleted != 5 {
		t.Fatalf("unexpected report header: mode=%s rounds=%d", rep.Mode, rep.RoundsCompleted)
	}
	if rep.Coverage == nil {
		t.Fatal("expected rep.Coverage to be populated in adaptive mode")
	}
	if len(rep.Coverage.StrategyStats) != 3 {
		t.Fatalf("expected 3 strategy stats entries, got %d", len(rep.Coverage.StrategyStats))
	}
	totalArmRounds := 0
	for _, st := range rep.Coverage.StrategyStats {
		totalArmRounds += st.Rounds
	}
	if totalArmRounds != 5 {
		t.Fatalf("expected sum of strategy rounds = 5, got %d (%+v)", totalArmRounds, rep.Coverage.StrategyStats)
	}
	if rep.Coverage.PeakCorpusSize == 0 {
		t.Fatalf("expected positive PeakCorpusSize from coverage rounds, got %+v", rep.Coverage)
	}

	console := stdout.String()
	if !strings.Contains(console, "coverage: hits=+") || !strings.Contains(console, "adaptive:") {
		t.Fatalf("expected console summary to include coverage & adaptive lines, got:\n%s", console)
	}
	md := RenderMarkdown(rep, false)
	if !strings.Contains(md, "| Coverage Telemetry |") || !strings.Contains(md, "| Adaptive Scheduler |") {
		t.Fatalf("expected markdown report to include coverage & adaptive rows, got:\n%s", md)
	}
}
