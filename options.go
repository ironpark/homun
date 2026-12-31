package homun

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/homun/internal/tape"
)

type pruneMode uint8

const (
	pruneOff pruneMode = iota
	pruneApply
	pruneDryRun
)

type config struct {
	checks            int
	checksSet         bool
	seed              uint64
	hasSeed           bool
	maxShrinks        int
	maxCandidates     int
	shrinkTimeout     time.Duration
	shrinkAny         bool
	maxDiscards       int
	maxDraws          int
	propID            string
	replayOverride    string
	ignorePropHash    bool
	noCache           bool
	cacheDir          string
	corpusDir         string
	frontierDir       string
	saveCorpus        bool
	strictCorpus      bool
	pruneMode         pruneMode
	pruneReportPath   string
	pruneEventsPath   string
	exploreEventsPath string
	stats             bool
	noTarget          bool
	workers           int
	workersSet        bool
	maxFailures       int
	swarm             bool
	coverageGuided    bool
	expectReached     []string
	strictCoverage    bool
}

func resolveConfig(opts []Option, applyEnv bool) config {
	cfg := config{
		checks:        100,
		maxShrinks:    1000,
		shrinkTimeout: 10 * time.Second,
		maxDraws:      tape.DefaultMaxDraws,
		maxFailures:   1,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if !applyEnv {
		return cfg
	}
	// Environment variable precedence in Check/Fuzz/Replay (Run ignores all HOMUN_* env vars
	// and is strictly option-driven):
	//   - HOMUN_CHECKS, HOMUN_SEED, HOMUN_MAX_SHRINKS, HOMUN_SHRINK_TIMEOUT, HOMUN_MAX_DRAWS,
	//     HOMUN_MAX_FAILURES, HOMUN_SHRINK=any, and HOMUN_REPLAY override programmatic Options.
	//   - HOMUN_NO_CACHE, HOMUN_SAVE_CORPUS, HOMUN_CORPUS_STRICT, HOMUN_STATS, HOMUN_NO_TARGET,
	//     HOMUN_SWARM, and HOMUN_COVERAGE_GUIDED accept 1/true or 0/false (so =0 can disable
	//     programmatic Options such as WithSwarm or WithCoverageGuided).
	//   - HOMUN_WORKERS applies only when WithWorkers(...) was not explicitly passed.
	//   - WithCoverageGuided() / HOMUN_COVERAGE_GUIDED=1 forces sequential execution (overriding
	//     WithWorkers and HOMUN_WORKERS).
	//   - Local failure cache writes, HOMUN_SAVE_CORPUS, and HOMUN_CORPUS_PRUNE=1 automatically
	//     disable when CI is set (HOMUN_CORPUS_PRUNE=dry-run remains active).
	if n, ok := parseEnvPositiveInt("HOMUN_CHECKS"); ok {
		cfg.checks = n
		cfg.checksSet = true
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_SEED")); v != "" {
		if s, err := strconv.ParseUint(v, 0, 64); err == nil {
			cfg.seed = s
			cfg.hasSeed = true
		}
	}
	if n, ok := parseEnvPositiveInt("HOMUN_MAX_SHRINKS"); ok {
		cfg.maxShrinks = n
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_SHRINK_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			cfg.shrinkTimeout = d
		}
	}
	if n, ok := parseEnvPositiveInt("HOMUN_MAX_DRAWS"); ok {
		cfg.maxDraws = n
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("HOMUN_SHRINK")), "any") {
		cfg.shrinkAny = true
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_REPLAY")); v != "" {
		cfg.replayOverride = v
	}
	applyEnvBoolOverride("HOMUN_NO_CACHE", &cfg.noCache)
	applyEnvBoolOverride("HOMUN_SAVE_CORPUS", &cfg.saveCorpus)
	applyEnvBoolOverride("HOMUN_CORPUS_STRICT", &cfg.strictCorpus)
	applyEnvBoolOverride("HOMUN_STATS", &cfg.stats)
	applyEnvBoolOverride("HOMUN_NO_TARGET", &cfg.noTarget)
	applyEnvBoolOverride("HOMUN_SWARM", &cfg.swarm)
	applyEnvBoolOverride("HOMUN_COVERAGE_GUIDED", &cfg.coverageGuided)
	if cfg.frontierDir == "" {
		if fd := strings.TrimSpace(os.Getenv("HOMUN_FRONTIER_DIR")); fd != "" && fd != "0" && !strings.EqualFold(fd, "false") {
			cfg.frontierDir = fd
		}
	}
	if !cfg.workersSet {
		if n, ok := parseEnvPositiveInt("HOMUN_WORKERS"); ok {
			cfg.workers = n
		}
	}
	if n, ok := parseEnvPositiveInt("HOMUN_MAX_FAILURES"); ok {
		cfg.maxFailures = n
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE")); v != "" {
		switch {
		case strings.EqualFold(v, "dry-run"):
			cfg.pruneMode = pruneDryRun
			cfg.saveCorpus = false
			cfg.noCache = true
		case isEnvTrue(v) && !isCIEnv():
			cfg.pruneMode = pruneApply
		}
		cfg.pruneReportPath = strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE_REPORT"))
		cfg.pruneEventsPath = strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE_EVENTS"))
	}
	cfg.exploreEventsPath = strings.TrimSpace(os.Getenv("HOMUN_EXPLORE_EVENTS"))
	return cfg
}

func parseEnvPositiveInt(key string) (int, bool) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n > 0
}

func applyEnvBoolOverride(key string, dst *bool) {
	s := strings.TrimSpace(os.Getenv(key))
	if s == "" {
		return
	}
	if s == "1" || strings.EqualFold(s, "true") {
		*dst = true
	} else if s == "0" || strings.EqualFold(s, "false") {
		*dst = false
	}
}

func isEnvTrue(v string) bool {
	s := strings.TrimSpace(v)
	return s == "1" || strings.EqualFold(s, "true")
}

// Option customizes Check, Run, Fuzz, or Replay behavior.
type Option func(*config)

// WithChecks sets the number of passing test cases required by Check/Run (default 100),
// or the maximum evaluated cases cap for Exhaust/RunExhaust (default 1024).
func WithChecks(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.checks = n
			c.checksSet = true
		}
	}
}

// WithSeed pins the PRNG seed for deterministic Check/Run execution.
func WithSeed(seed uint64) Option {
	return func(c *config) {
		c.seed = seed
		c.hasSeed = true
	}
}

// WithMaxShrinks sets the maximum number of property re-evaluations during shrinking.
func WithMaxShrinks(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxShrinks = n
		}
	}
}

// WithMaxCandidates sets the maximum number of shrink candidates enumerated.
func WithMaxCandidates(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxCandidates = n
		}
	}
}

// WithShrinkTimeout caps wall-clock time spent shrinking a counterexample.
func WithShrinkTimeout(d time.Duration) Option {
	return func(c *config) {
		c.shrinkTimeout = d
	}
}

// WithShrinkAnyFailure allows shrinking to jump to a different failure signature.
// By default, homun preserves the original failure signature and reports any distinct
// smaller failure under "also found".
func WithShrinkAnyFailure() Option {
	return func(c *config) {
		c.shrinkAny = true
	}
}

// WithMaxDiscards caps discarded inputs before giving up.
func WithMaxDiscards(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxDiscards = n
		}
	}
}

// WithMaxDraws caps primitive choices and loop steps in a single iteration.
func WithMaxDraws(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxDraws = n
		}
	}
}

// WithIgnorePropHash allows Replay to run a replay string recorded under a different test name.
func WithIgnorePropHash() Option {
	return func(c *config) {
		c.ignorePropHash = true
	}
}

// WithNoCache disables reading and writing the out-of-tree local failure cache.
func WithNoCache() Option {
	return func(c *config) {
		c.noCache = true
	}
}

// WithCacheDir overrides the out-of-tree local failure cache directory (default: os.UserCacheDir()/homun).
func WithCacheDir(dir string) Option {
	return func(c *config) {
		c.cacheDir = dir
	}
}

// WithCorpusDir overrides the permanent regression corpus directory (default: testdata/homun).
func WithCorpusDir(dir string) Option {
	return func(c *config) {
		c.corpusDir = dir
	}
}

// WithFrontierDir enables persistent coverage-guided frontier corpus loading and saving
// in dir (storing bounded, os.Root-confined v1: *.frontier replay tokens separate from
// testdata/homun). Can also be set for Check via HOMUN_FRONTIER_DIR.
func WithFrontierDir(dir string) Option {
	return func(c *config) {
		c.frontierDir = strings.TrimSpace(dir)
	}
}

// WithSaveCorpus opts in to saving shrunk failing counterexamples atomically under testdata/homun
// (disabled automatically when CI is set; default false so the source tree remains read-only).
func WithSaveCorpus(save bool) Option {
	return func(c *config) {
		c.saveCorpus = save
	}
}

// WithStrictCorpus causes Check to fail loudly if any entry in the executed property's
// regression corpus directory is unverifiable, corrupt, has a mismatched PropHash, or is
// schema-stale (programmatic equivalent of HOMUN_CORPUS_STRICT=1).
func WithStrictCorpus() Option {
	return func(c *config) {
		c.strictCorpus = true
	}
}

// WithPropID sets an explicit, stable property identifier used for replay tokens,
// local failure cache keys, and permanent corpus directories. Use this in tests with
// multiple homun.Check calls so inserting a new Check does not shift later IDs.
func WithPropID(id string) Option {
	return func(c *config) {
		c.propID = strings.TrimSpace(id)
	}
}

// WithStats logs a sorted label/coverage distribution table via t.Logf in Check (visible on
// failure or with `go test -v`) and populates Result.StatsReport in Run. Can also be enabled
// globally for Check via HOMUN_STATS=1.
func WithStats() Option {
	return func(c *config) {
		c.stats = true
	}
}

// WithNoTargeting disables targeted hill-climbing even when the property calls t.Target or
// t.TargetNamed. Score validation (rejecting NaN/±Inf) and passive TargetBest recording remain
// active, while generation stays pure ModeCheck. Can also be set globally via HOMUN_NO_TARGET=1.
func WithNoTargeting() Option {
	return func(c *config) {
		c.noTarget = true
	}
}

// WithWorkers runs ModeCheck iterations concurrently across n worker goroutines while
// committing results strictly in deterministic logical attempt order (0, 1, 2, ...).
//
// Determinism & targeting semantics:
//   - Each logical attempt index derives an independent deterministic PRNG from the seed, so
//     varying n (for any n > 1) with the same WithSeed always finds the same lowest-index
//     counterexample and produces identical LabelCounts/CoverCounts.
//   - If targeting is active (default) and the first committed passing iteration observes a
//     t.Target/t.TargetNamed score, dispatch stops, in-flight workers are joined (discarding
//     higher-index speculative results), and the remaining checks continue sequentially on the
//     targeted hill-climbing engine.
//   - Shrinking uses deterministic speculative batch-parallel evaluation across n workers
//     (preserving per-worker fixtures in CheckWithFixture/CheckDiffWithFixture and producing
//     identical minimal counterexamples across worker counts).
//   - The property function must be safe for concurrent execution when n > 1 (no unsynchronized
//     shared mutable state and no direct calls to outer *testing.T methods).
//   - Values n <= 1 explicitly pin the standard sequential loop (taking precedence over
//     HOMUN_WORKERS so tests with non-thread-safe properties can opt out). When WithWorkers is
//     not passed, HOMUN_WORKERS=n sets the worker count.
//   - WithCoverageGuided() / HOMUN_COVERAGE_GUIDED=1 forces sequential execution (overriding
//     WithWorkers) so per-iteration coverage deltas are attributed accurately.
//   - Speculative execution is bounded to a sliding window of at most 2*n attempts ahead of
//     the next commit index.
func WithWorkers(n int) Option {
	return func(c *config) {
		c.workersSet = true
		c.workers = max(n, 1)
	}
}

// WithMaxFailures collects up to n distinct FailureSig counterexamples (each independently
// shrunk) in a single Check/Run execution before failing (default 1 = fail fast).
//
// In multi-failure mode (n > 1), total non-discard iterations (passes + failures) are bounded
// by WithChecks so properties that always fail with a single signature still terminate cleanly.
// Can also be set via HOMUN_MAX_FAILURES=n.
func WithMaxFailures(n int) Option {
	return func(c *config) {
		c.maxFailures = max(n, 1)
	}
}

// WithSwarm enables deterministic per-attempt Swarm Testing (Groce et al.) during ModeCheck
// exploration. Each attempt deterministically activates a varied subset/boost of weighted
// branches (stateful actions, sim fault rules, gen.Weighted) along with varied sequence-length
// and edge-bias profiles (~25% of iterations keep all branches enabled so full-feature
// combinations are never starved).
//
// Swarm Testing consumes zero Choice-Tape entries and never alters Choice.Max or SchemaHash,
// so counterexamples shrink normally and replay identically via standard v1: replay tokens.
// Note: because Swarm intentionally omits subsets of weighted branches on ~50% of runs,
// strict multi-branch t.Cover thresholds may observe lower hit rates unless relaxed or paired
// with WithCoverageGuided()/t.Target (whose unbiased post-warmup Cover sample disables Swarm).
// Can also be enabled globally via HOMUN_SWARM=1 (or disabled with HOMUN_SWARM=0).
func WithSwarm() Option {
	return func(c *config) {
		c.swarm = true
	}
}

// WithCoverageGuided enables coverage-guided Choice-Tape exploration during Check/Run.
//
// How it works:
//   - Inside `go test -cover` (in any cover mode: `set`, `count`, or `atomic` / `-race -cover`),
//     homun reads zero-alloc `testing.Coverage()` before and after each property attempt without
//     calling ClearCounters (preserving `go test -cover` / `-coverprofile` output intact) to
//     detect inputs that reach new instrumented basic blocks.
//   - In standalone `go build -cover -covermode=atomic` binaries (outside `go test`), homun
//     reads `runtime/coverage.WriteCounters` deltas to track both new basic blocks and AFL-style
//     power-of-2 per-iteration hit-count buckets.
//   - Always (even without `-cover`), homun tracks novel t.Label/t.Classify combinations,
//     newly hit t.Cover predicates, and Choice-Tape structural SchemaHash discoveries.
//   - Interesting passing tapes are retained in a bounded energy-weighted frontier corpus and
//     evolved via MutateCoverageTape and SpliceTape crossover.
//   - Forces sequential execution (overriding WithWorkers / HOMUN_WORKERS) so per-iteration
//     coverage deltas are attributed accurately; preserves unbiased t.Cover sampling and emits
//     standard v1: replay tokens. Because `testing.Coverage()` is process-global under `-cover`,
//     exact exploration trajectories under `-cover` depend on prior test runs in the same binary
//     (strict v1: Replay remains 100% deterministic).
//
// Can also be enabled globally via HOMUN_COVERAGE_GUIDED=1 (or disabled with HOMUN_COVERAGE_GUIDED=0).
func WithCoverageGuided() Option {
	return func(c *config) {
		c.coverageGuided = true
	}
}

// WithExpectReached registers assertion names that must be reached at least once across
// passing Check/Run iterations via t.Always, t.AlwaysOrUnreachable, or hit via t.Sometimes.
// Calling WithExpectReached multiple times accumulates all registered names.
// Panics if any name is empty. Ignored during single-tape Replay and Fuzz.
func WithExpectReached(names ...string) Option {
	for _, name := range names {
		if name == "" {
			panic("homun: WithExpectReached name must not be empty")
		}
	}
	copied := slices.Clone(names)
	return func(c *config) {
		c.expectReached = append(c.expectReached, copied...)
	}
}

// WithStrictCoverage causes Check/Run to fail when vacuous Cover or Sometimes
// observations are detected (such as dynamic t.Cover labels or branch-local
// t.Cover/t.Sometimes calls that were never observed with cond=false on passing runs).
// Ignored during single-tape Replay and Fuzz.
func WithStrictCoverage() Option {
	return func(c *config) {
		c.strictCoverage = true
	}
}
