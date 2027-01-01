package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ironpark/homun/cmd/homun/internal/explore"
)

func runExplore(args []string, stdout, stderr io.Writer) error {
	return runExploreInDir(args, ".", stdout, stderr)
}

func runExploreInDir(args []string, dir string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("homun explore", flag.ContinueOnError)
	fs.SetOutput(stderr)

	durationFlag := fs.Duration("duration", 0, "total wall-clock exploration budget (e.g. 10m, 1h; default 0)")
	roundsFlag := fs.Int("rounds", 0, "maximum exploration rounds (default 10 when -duration=0; 0 = unlimited with -duration)")
	checksFlag := fs.Int("checks", 0, "per-property HOMUN_CHECKS override (0 = preserve test default)")
	workersFlag := fs.Int("workers", 0, "per-property HOMUN_WORKERS override for non-coverage rounds (0 = unset)")
	parallelFlag := fs.Int("p", 1, "number of packages executed concurrently per round (default 1)")
	maxFailuresFlag := fs.Int("max-failures", 5, "HOMUN_MAX_FAILURES per property per round")
	maxFindingsFlag := fs.Int("max-findings", 100, "maximum unique deduplicated findings retained")
	modeFlag := fs.String("mode", string(explore.ModeMixed), "exploration mode schedule: mixed, adaptive, default, swarm, coverage")
	seedFlag := fs.Uint64("seed", 0, "master PRNG seed (0 = random non-zero seed)")
	runFlag := fs.String("run", "", "test regex forwarded as -test.run")
	skipFlag := fs.String("skip", "", "test regex forwarded as -test.skip")
	roundTimeoutFlag := fs.Duration("round-timeout", 2*time.Minute, "per-package per-round timeout (-test.timeout; never clamped to -duration)")
	failFastFlag := fs.Bool("fail-fast", false, "stop after the first round that discovers a new finding")
	failOnFlag := fs.String("fail-on", string(explore.FailOnAny), "exit-1 trigger policy: any or new")
	baselineFlag := fs.String("baseline", "", "previous homun.explore.v1 report.json for baseline regression diff")
	outFlag := fs.String("out", "", "artifact output directory for report.json, report.md, and findings/*")
	sarifFlag := fs.String("sarif", "", "write SARIF 2.1.0 report to path (works with or without -out)")
	frontierDirFlag := fs.String("frontier-dir", "", "persistent coverage-guided frontier corpus directory (sets HOMUN_FRONTIER_DIR; leaves testdata/homun read-only)")
	summaryFlag := fs.String("summary", "", "Markdown report sink: \"github\" ($GITHUB_STEP_SUMMARY) or a file path")
	saveCorpusFlag := fs.Bool("save-corpus", false, "promote verified primary non-flaky v1: tokens into testdata/homun/")
	tagsFlag := fs.String("tags", "", "comma-separated build tags")
	raceFlag := fs.Bool("race", false, "build test binaries with -race")
	coverFlag := fs.Bool("cover", false, "enable coverage guidance (uses Go -cover normally, or overlay inject/cov when -inject is set; auto-enabled for mixed/adaptive/coverage)")
	coverPkgFlag := fs.String("coverpkg", "", "comma-separated packages for -coverpkg (requires -cover; disallowed with -inject)")
	injectFlag := fs.String("inject", "", "optional stdlib injection targets: os,time,sched,net,rand,all")
	injectPkgFlag := fs.String("inject-pkg", "", "comma-separated package patterns to instrument when -inject is set")
	injectDepsFlag := fs.Bool("inject-deps", false, "also instrument same-module transitive dependencies when -inject is set")
	injectGranFlag := fs.String("inject-granularity", "", "scheduling granularity when -inject=sched: sync or atomic")
	verboseFlag := fs.Bool("v", false, "stream per-round progress to stderr")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return &exitCodeError{code: 2, msg: fmt.Sprintf("homun explore: %v", err)}
	}

	coverSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cover" {
			coverSet = true
		}
	})

	opts := explore.Options{
		Dir:               dir,
		Packages:          fs.Args(),
		Duration:          *durationFlag,
		Rounds:            *roundsFlag,
		Checks:            *checksFlag,
		Workers:           *workersFlag,
		Parallel:          *parallelFlag,
		MaxFailures:       *maxFailuresFlag,
		MaxFindings:       *maxFindingsFlag,
		Mode:              explore.Mode(strings.TrimSpace(*modeFlag)),
		Seed:              *seedFlag,
		RunPattern:        *runFlag,
		SkipPattern:       *skipFlag,
		RoundTimeout:      *roundTimeoutFlag,
		FailFast:          *failFastFlag,
		FailOn:            explore.FailOn(strings.TrimSpace(*failOnFlag)),
		BaselinePath:      strings.TrimSpace(*baselineFlag),
		OutDir:            strings.TrimSpace(*outFlag),
		SARIFPath:         strings.TrimSpace(*sarifFlag),
		FrontierDir:       strings.TrimSpace(*frontierDirFlag),
		Summary:           strings.TrimSpace(*summaryFlag),
		SaveCorpus:        *saveCorpusFlag,
		Tags:              strings.TrimSpace(*tagsFlag),
		Race:              *raceFlag,
		Cover:             *coverFlag,
		CoverSet:          coverSet,
		CoverPkg:          strings.TrimSpace(*coverPkgFlag),
		Inject:            strings.TrimSpace(*injectFlag),
		InjectPkgs:        splitCSV(*injectPkgFlag),
		InjectDeps:        *injectDepsFlag,
		InjectGranularity: strings.TrimSpace(*injectGranFlag),
		Verbose:           *verboseFlag,
		Version:           resolvedVersion(),
		Stdout:            stdout,
		Stderr:            stderr,
	}

	_, err := explore.Run(context.Background(), opts)
	if err != nil {
		if ee, ok := errors.AsType[*explore.ExitError](err); ok {
			return &exitCodeError{code: ee.Code, msg: ee.Msg}
		}
		return err
	}
	return nil
}
