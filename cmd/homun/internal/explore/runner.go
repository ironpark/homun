package explore

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

const (
	defaultRounds       = 10
	defaultMaxFailures  = 5
	defaultMaxFindings  = 100
	defaultRoundTimeout = 2 * time.Minute
	maxEventLineBytes   = 8 * 1024 * 1024 // 8 MiB per JSONL line
	maxEventLinesPerRun = 100_000
)

type pkgInfo struct {
	ImportPath   string
	Dir          string
	TestGoFiles  []string
	XTestGoFiles []string
}

type compiledPkg struct {
	info    pkgInfo
	binPath string
}

type parsedInject struct {
	enabled     bool
	targets     []string
	injectOS    bool
	injectTime  bool
	injectSched bool
	injectNet   bool
	injectRand  bool
	granularity string
}

// Run executes the continuous exploration workflow and returns the final Report.
// Non-zero CLI exit conditions are returned as *ExitError.
func Run(ctx context.Context, opts Options) (*Report, error) {
	startedAt := time.Now()
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Dir == "" {
		opts.Dir = "."
	}

	inj, effectiveCover, normOpts, err := validateAndNormalizeOptions(opts)
	if err != nil {
		return nil, &ExitError{Code: 2, Msg: err.Error()}
	}
	opts = normOpts
	goCover := effectiveCover && !inj.enabled
	overlayCover := effectiveCover && inj.enabled
	coverMode := ""
	if overlayCover {
		coverMode = "overlay"
	} else if goCover {
		coverMode = "go"
	}

	if err := checkNativeExecutionTarget(); err != nil {
		return nil, &ExitError{Code: 2, Msg: err.Error()}
	}

	var (
		baseRep   *Report
		baseByKey map[findingKey]*Finding
	)
	if opts.BaselinePath != "" {
		baseRep, baseByKey, err = loadBaselineReport(opts.BaselinePath)
		if err != nil {
			return nil, &ExitError{Code: 2, Msg: err.Error()}
		}
	}

	var (
		absFrontierDir string
		initialSeeds   int
	)
	if opts.FrontierDir != "" {
		absFrontierDir, err = filepath.Abs(opts.FrontierDir)
		if err != nil {
			return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: resolve -frontier-dir %s: %v", opts.FrontierDir, err)}
		}
		if fi, lErr := os.Lstat(absFrontierDir); lErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: -frontier-dir %s must be a real directory (not a symlink)", opts.FrontierDir)}
			}
		} else if os.IsNotExist(lErr) {
			if mkErr := os.MkdirAll(absFrontierDir, 0o700); mkErr != nil {
				return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: create -frontier-dir %s: %v", opts.FrontierDir, mkErr)}
			}
		} else {
			return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: stat -frontier-dir %s: %v", opts.FrontierDir, lErr)}
		}
		initialSeeds = countFrontierFiles(absFrontierDir)
	}
	opts.FrontierDir = absFrontierDir

	// Set up graceful cancellation on SIGINT/SIGTERM (second signal exits immediately).
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var interrupted atomic.Bool
	var interruptSig atomic.Value // string: "interrupt" or "terminated"
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	sigDone := make(chan struct{})
	var sigWG sync.WaitGroup
	// Register close(sigDone) and sigWG.Wait() BEFORE signal.Stop so LIFO teardown stops
	// signal delivery before signaling the watcher goroutine to exit.
	defer func() {
		close(sigDone)
		sigWG.Wait()
	}()
	defer signal.Stop(sigCh)
	sigWG.Go(func() {
		select {
		case sig := <-sigCh:
			interrupted.Store(true)
			if sig == syscall.SIGTERM {
				interruptSig.Store("terminated")
			} else {
				interruptSig.Store("interrupt")
			}
			cancelRun()
			// Second signal forces immediate termination.
			select {
			case <-sigCh:
				os.Exit(signalExitCode(interruptSig.Load().(string)))
			case <-sigDone:
			}
		case <-sigDone:
		}
	})

	// Discover packages via `go list -json`.
	runnablePkgs, skippedPkgs, err := discoverPackages(runCtx, opts)
	if err != nil {
		if interrupted.Load() {
			return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during package discovery"}
		}
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		return nil, &ExitError{Code: 2, Msg: err.Error()}
	}
	if len(runnablePkgs) == 0 {
		return nil, &ExitError{Code: 2, Msg: "homun explore: no test packages found for the requested pattern(s)"}
	}

	modRoot := discoverModuleRoot(runCtx, opts.Dir)

	tmpDir, err := os.MkdirTemp("", "homun-explore-*")
	if err != nil {
		return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: create temp dir: %v", err)}
	}
	defer os.RemoveAll(tmpDir)

	var warnings []string
	var overlayFile string
	var resolvedInjectPkgs []string
	var injectSummary *InjectSummary

	if inj.enabled {
		testImportPaths := make([]string, len(runnablePkgs))
		for i, p := range runnablePkgs {
			testImportPaths[i] = p.ImportPath
		}
		targetPkgs := opts.InjectPkgs
		if len(targetPkgs) == 0 {
			targetPkgs = testImportPaths
		}
		resolvedInjectPkgs = slices.Clone(targetPkgs)

		ovDir := filepath.Join(tmpDir, "overlay")
		if err := os.MkdirAll(ovDir, 0o700); err != nil {
			return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: create overlay dir: %v", err)}
		}
		var buildFlags []string
		if opts.Tags != "" {
			buildFlags = append(buildFlags, "-tags="+opts.Tags)
		}
		if opts.Race {
			buildFlags = append(buildFlags, "-race")
		}
		ovRes, err := overlay.Build(overlay.Options{
			Dir:         opts.Dir,
			Packages:    targetPkgs,
			TestPkgs:    testImportPaths,
			BuildFlags:  buildFlags,
			InjectOS:    inj.injectOS,
			InjectTime:  inj.injectTime,
			InjectSched: inj.injectSched,
			InjectNet:   inj.injectNet,
			InjectRand:  inj.injectRand,
			InjectCover: overlayCover,
			InjectDeps:  opts.InjectDeps,
			Granularity: inj.granularity,
			OutDir:      ovDir,
		})
		if err != nil {
			return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: build overlay: %v", err)}
		}
		overlayFile = ovRes.OverlayFile
		for _, w := range ovRes.Warnings {
			warnings = append(warnings, "overlay: "+w)
			fmt.Fprintf(opts.Stderr, "homun explore: warning: %s\n", w)
		}
		gran := inj.granularity
		if gran == "" && inj.injectSched {
			gran = "sync"
		}
		injectSummary = &InjectSummary{
			Targets:      inj.targets,
			Packages:     resolvedInjectPkgs,
			Deps:         opts.InjectDeps,
			OverlayCover: overlayCover,
			Granularity:  gran,
		}
	}

	// Resolve `go tool -n test2json` once.
	t2jBin, err := resolveTest2JSON(runCtx, opts.Dir)
	if err != nil {
		return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: resolve test2json: %v", err)}
	}

	// Pre-compile each package test binary once.
	binsDir := filepath.Join(tmpDir, "bins")
	if err := os.MkdirAll(binsDir, 0o700); err != nil {
		return nil, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: create bins dir: %v", err)}
	}
	compiled := make([]compiledPkg, 0, len(runnablePkgs))
	pkgDirs := make(map[string]string, len(runnablePkgs))
	pkgBins := make(map[string]compiledPkg, len(runnablePkgs))
	pkgInfoByPath := make(map[string]pkgInfo, len(runnablePkgs))
	for idx, p := range runnablePkgs {
		if runCtx.Err() != nil {
			break
		}
		ext := ".test"
		if runtime.GOOS == "windows" {
			ext = ".test.exe"
		}
		binPath := filepath.Join(binsDir, fmt.Sprintf("pkg_%03d%s", idx, ext))
		if err := compileTestBinary(runCtx, opts, p.ImportPath, binPath, overlayFile, goCover); err != nil {
			if interrupted.Load() {
				return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during test compilation"}
			}
			if runCtx.Err() != nil {
				return nil, runCtx.Err()
			}
			return nil, &ExitError{Code: 2, Msg: err.Error()}
		}
		cp := compiledPkg{info: p, binPath: binPath}
		compiled = append(compiled, cp)
		pkgDirs[p.ImportPath] = p.Dir
		pkgBins[p.ImportPath] = cp
		pkgInfoByPath[p.ImportPath] = p
	}
	if interrupted.Load() {
		return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during test compilation"}
	}
	if runCtx.Err() != nil {
		return nil, runCtx.Err()
	}

	masterSeed := opts.Seed
	if masterSeed == 0 {
		masterSeed = generateRandomSeed()
	}

	maxDrawsEnv := strings.TrimSpace(os.Getenv("HOMUN_MAX_DRAWS"))
	maxDrawsLimit := 100_000
	if n, err := strconv.Atoi(maxDrawsEnv); err == nil && n > 0 {
		maxDrawsLimit = n
	}

	stagingDir := filepath.Join(tmpDir, "staged-traces")
	store := newFindingStore(opts.MaxFindings, maxDrawsLimit, stagingDir)
	if baseRep != nil {
		bKeys := make(map[findingKey]bool, len(baseByKey))
		for k := range baseByKey {
			bKeys[k] = true
		}
		store.SetBaselineKeys(bKeys)
	}

	var deadline time.Time
	var durationCtx context.Context
	var cancelDuration context.CancelFunc
	if opts.Duration > 0 {
		deadline = time.Now().Add(opts.Duration)
		durationCtx, cancelDuration = context.WithDeadline(runCtx, deadline)
	} else {
		durationCtx, cancelDuration = context.WithCancel(runCtx)
	}
	defer cancelDuration()

	var (
		roundsCompleted int
		totalRuns       int
		totalChecks     int64
		totalDiscards   int64
		anyHomunEvents  bool
		covAgg          roundTelemetry
		adaptiveSched   *ucbScheduler
		stopReason      = "rounds_completed"
	)
	if opts.Mode == ModeAdaptive {
		adaptiveSched = newUCBScheduler()
	}

	pkgNames := make([]string, len(compiled))
	for i, cp := range compiled {
		pkgNames[i] = cp.info.ImportPath
	}

	for round := 0; ; round++ {
		if opts.Rounds > 0 && round >= opts.Rounds {
			stopReason = "rounds_completed"
			break
		}
		if durationCtx.Err() != nil {
			if interrupted.Load() {
				stopReason = "interrupted"
			} else if runCtx.Err() != nil {
				stopReason = "canceled"
			} else {
				stopReason = "duration_elapsed"
			}
			break
		}

		var roundMode Mode
		if adaptiveSched != nil {
			roundMode = adaptiveSched.Select()
		} else {
			roundMode = modeForRound(opts.Mode, round)
		}
		var frontierBefore int
		if adaptiveSched != nil && absFrontierDir != "" {
			frontierBefore = countFrontierFiles(absFrontierDir)
		}
		var roundObs roundTelemetry
		roundJobsRan := 0
		failFastHitThisRound := false
		roundTestsStarted := 0
		roundTruncated := false

		// Rotate starting package offset each round so late packages are never starved.
		startIdx := round % len(compiled)
		type roundJob struct {
			offset    int
			cp        compiledPkg
			roundSeed uint64
		}
		jobs := make([]roundJob, len(compiled))
		for offset := range len(compiled) {
			cp := compiled[(startIdx+offset)%len(compiled)]
			jobs[offset] = roundJob{
				offset:    offset,
				cp:        cp,
				roundSeed: deriveRoundSeed(masterSeed, cp.info.ImportPath, round),
			}
		}

		var stderrMu sync.Mutex
		logRound := func(pkg string, seed uint64) {
			if !opts.Verbose {
				return
			}
			stderrMu.Lock()
			fmt.Fprintf(opts.Stderr, "homun explore: round=%d mode=%s pkg=%s seed=%d\n",
				round+1, roundMode, pkg, seed)
			stderrMu.Unlock()
		}

		reconcileSlot := func(job roundJob, res pkgRoundResult) {
			totalRuns++
			roundJobsRan++
			roundTestsStarted += res.testsStarted
			if len(res.events) > 0 {
				anyHomunEvents = true
			}
			rec := reconcilePackageRound(store, job.cp.info.ImportPath, round+1, roundMode, job.roundSeed, res, &totalChecks, &totalDiscards)
			roundObs.add(rec.telemetry)
			covAgg.add(rec.telemetry)
			switch opts.FailOn {
			case FailOnNew:
				if baseRep != nil {
					if rec.addedNewVsBaseline {
						failFastHitThisRound = true
					}
				} else if rec.addedNewNonKnown {
					failFastHitThisRound = true
				}
			default:
				if rec.addedAny {
					failFastHitThisRound = true
				}
			}
			if res.roundDir != "" {
				_ = os.RemoveAll(res.roundDir)
			}
		}

		if opts.Parallel > 1 && len(jobs) > 1 {
			results := make([]pkgRoundResult, len(jobs))
			ran := make([]bool, len(jobs))
			jobsCh := make(chan roundJob, len(jobs))
			for _, job := range jobs {
				jobsCh <- job
			}
			close(jobsCh)

			numWorkers := min(opts.Parallel, len(jobs))
			var wg sync.WaitGroup
			for range numWorkers {
				wg.Go(func() {
					for job := range jobsCh {
						if durationCtx.Err() != nil {
							continue
						}
						logRound(job.cp.info.ImportPath, job.roundSeed)
						results[job.offset] = executePackageRound(durationCtx, opts, t2jBin, job.cp, round, roundMode, job.roundSeed, effectiveCover, goCover, tmpDir)
						ran[job.offset] = true
					}
				})
			}
			wg.Wait()

			// Reconcile strictly in deterministic ascending offset order.
			for _, job := range jobs {
				if !ran[job.offset] {
					roundTruncated = true
					continue
				}
				res := results[job.offset]
				if res.truncated {
					roundTruncated = true
				}
				reconcileSlot(job, res)
			}
		} else {
			for _, job := range jobs {
				if durationCtx.Err() != nil {
					roundTruncated = true
					break
				}
				logRound(job.cp.info.ImportPath, job.roundSeed)
				res := executePackageRound(durationCtx, opts, t2jBin, job.cp, round, roundMode, job.roundSeed, effectiveCover, goCover, tmpDir)
				reconcileSlot(job, res)
				if res.truncated {
					roundTruncated = true
					break
				}
			}
		}

		// Only report "no tests matched" if nothing ran AND no crash/init panic was discovered.
		if round == 0 && !roundTruncated && roundTestsStarted == 0 && store.TotalHits() == 0 {
			return nil, &ExitError{Code: 2, Msg: "homun explore: no tests matched (check -run / -skip patterns)"}
		}

		if !roundTruncated {
			roundsCompleted++
		}
		if adaptiveSched != nil && roundJobsRan > 0 {
			if absFrontierDir != "" {
				roundObs.FrontierDelta = max(countFrontierFiles(absFrontierDir)-frontierBefore, 0)
			}
			adaptiveSched.Observe(roundMode, roundObs)
		}

		if opts.FailFast && failFastHitThisRound {
			stopReason = "fail_fast"
			break
		}
		if durationCtx.Err() != nil {
			if interrupted.Load() {
				stopReason = "interrupted"
			} else if runCtx.Err() != nil {
				stopReason = "canceled"
			} else {
				stopReason = "duration_elapsed"
			}
			break
		}
	}

	if stopReason == "canceled" {
		return nil, runCtx.Err()
	}

	if !anyHomunEvents && totalRuns > 0 {
		warnings = append(warnings, "no homun.Check runtime telemetry observed (tests may not call homun.Check or all properties were skipped)")
	}

	findings := store.SortedFindings()

	// Replay verification pass against compiled binaries (respects SIGINT/SIGTERM cancellation).
	if !interrupted.Load() {
		for _, f := range findings {
			if runCtx.Err() != nil || interrupted.Load() {
				break
			}
			if f.Kind != "failure" || !f.ValidToken || f.ReplayToken == "" || f.Flaky || f.AlsoFound || f.TestName == "" {
				continue
			}
			cp, ok := pkgBins[f.Package]
			if !ok {
				continue
			}
			if verifyReplay(runCtx, opts, cp, f, tmpDir) {
				f.Verified = true
			}
		}
	}

	// Populate ReproduceCmd before corpus promotion / report writing.
	for _, f := range findings {
		f.ReproduceCmd = FormatReproduceCmd(f, opts, resolvedInjectPkgs, maxDrawsEnv)
	}

	// Opt-in minimal corpus promotion (skipped when interrupted).
	if opts.SaveCorpus && !interrupted.Load() {
		pWarns := promoteCorpus(modRoot, pkgDirs, findings)
		warnings = append(warnings, pWarns...)
	}

	var newCount, knownCount int
	for _, f := range findings {
		if f.Known {
			knownCount++
		} else {
			newCount++
		}
	}

	baselineSummary := applyBaselineDiff(opts.BaselinePath, baseRep, baseByKey, findings)

	var frontierSummary *FrontierSummary
	if absFrontierDir != "" {
		finalSeeds := countFrontierFiles(absFrontierDir)
		frontierSummary = &FrontierSummary{
			Dir:          absFrontierDir,
			InitialSeeds: initialSeeds,
			FinalSeeds:   finalSeeds,
			AddedSeeds:   max(finalSeeds-initialSeeds, 0),
		}
	}

	var covSummary *ExploreCoverageSummary
	if adaptiveSched != nil || covAgg.hasAnyCoverageSignal() {
		covSummary = &ExploreCoverageSummary{
			CovHits:        covAgg.CovHits,
			CovEdges:       covAgg.CovEdges,
			CovBuckets:     covAgg.CovBuckets,
			NoveltyHits:    covAgg.NoveltyHits,
			CmpProgress:    covAgg.CmpProgress,
			PeakCorpusSize: covAgg.PeakCorpusSize,
		}
		if adaptiveSched != nil {
			covSummary.StrategyStats = adaptiveSched.Summary()
		}
	}

	finishedAt := time.Now()
	repParallel := 0
	if opts.Parallel > 1 {
		repParallel = opts.Parallel
	}
	rep := &Report{
		Schema:            "homun.explore.v1",
		MasterSeed:        masterSeed,
		MasterSeedHex:     formatSeedHex(masterSeed),
		Mode:              string(opts.Mode),
		CoverEnabled:      effectiveCover,
		CoverMode:         coverMode,
		Parallel:          repParallel,
		StartedAt:         startedAt.UTC(),
		FinishedAt:        finishedAt.UTC(),
		DurationMS:        finishedAt.Sub(startedAt).Milliseconds(),
		Interrupted:       interrupted.Load(),
		StopReason:        stopReason,
		RoundsCompleted:   roundsCompleted,
		Packages:          pkgNames,
		SkippedPackages:   skippedPkgs,
		TotalChecks:       totalChecks,
		TotalDiscards:     totalDiscards,
		TotalRuns:         totalRuns,
		UniqueFindings:    len(findings),
		NewFindings:       newCount,
		KnownFindings:     knownCount,
		TotalOccurrences:  store.TotalHits(),
		FindingsTruncated: store.Truncated(),
		Baseline:          baselineSummary,
		Frontier:          frontierSummary,
		Inject:            injectSummary,
		Coverage:          covSummary,
		Warnings:          warnings,
		Findings:          findings,
	}

	if opts.OutDir != "" {
		if err := WriteArtifacts(opts.OutDir, rep, opts, resolvedInjectPkgs, maxDrawsEnv); err != nil {
			return rep, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: %v", err)}
		}
	}

	if opts.SARIFPath != "" {
		sarifData, err := RenderSARIF(rep, opts, modRoot, pkgInfoByPath)
		if err != nil {
			return rep, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: %v", err)}
		}
		if err := WriteSARIF(opts.SARIFPath, sarifData); err != nil {
			return rep, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: %v", err)}
		}
	}

	if opts.Summary != "" {
		md := RenderMarkdown(rep, opts.OutDir != "")
		if err := WriteSummary(opts.Summary, md, opts.Stderr); err != nil {
			return rep, &ExitError{Code: 2, Msg: fmt.Sprintf("homun explore: %v", err)}
		}
	}

	_, _ = io.WriteString(opts.Stdout, FormatConsoleSummary(rep, opts.OutDir))
	if opts.SARIFPath != "" {
		_, _ = fmt.Fprintf(opts.Stdout, "  sarif: %s\n", stripANSI(opts.SARIFPath))
	}

	if interrupted.Load() {
		code := signalExitCode(loadSigName(&interruptSig))
		return rep, &ExitError{Code: code, Msg: fmt.Sprintf("homun explore: interrupted (%s)", stopReason)}
	}

	shouldFail := false
	switch opts.FailOn {
	case FailOnNew:
		if rep.Baseline != nil {
			shouldFail = rep.Baseline.NewFindings > 0 || store.DroppedBaselineNew() > 0
		} else {
			shouldFail = rep.NewFindings > 0 || store.DroppedNew() > 0
		}
	default:
		shouldFail = rep.UniqueFindings > 0 || store.DroppedAny() > 0
	}
	if shouldFail {
		return rep, &ExitError{
			Code: 1,
			Msg:  fmt.Sprintf("homun explore: discovered %d unique finding(s) (%d new, %d known)", rep.UniqueFindings, rep.NewFindings, rep.KnownFindings),
		}
	}
	return rep, nil
}

type pkgRoundResult struct {
	roundDir      string
	traceDir      string
	summary       *pkgRunSummary
	events        []runtimeEvent
	testsStarted  int
	exitCode      int
	signaled      bool
	truncated     bool
	roundTimedOut bool
	launchErr     error
}

func executePackageRound(
	ctx context.Context,
	opts Options,
	t2jBin string,
	cp compiledPkg,
	round int,
	roundMode Mode,
	roundSeed uint64,
	effectiveCover bool,
	goCover bool,
	tmpRoot string,
) pkgRoundResult {
	roundDir, err := os.MkdirTemp(tmpRoot, fmt.Sprintf("r%d-*", round))
	if err != nil {
		return pkgRoundResult{launchErr: err}
	}
	traceDir := filepath.Join(roundDir, "traces")
	if err := os.MkdirAll(traceDir, 0o700); err != nil {
		return pkgRoundResult{roundDir: roundDir, launchErr: err}
	}
	eventsPath := filepath.Join(roundDir, "events.jsonl")

	testArgs := []string{
		"-test.v=test2json",
		"-test.paniconexit0",
		"-test.timeout=" + opts.RoundTimeout.String(),
	}
	if opts.RunPattern != "" {
		testArgs = append(testArgs, "-test.run="+opts.RunPattern)
	}
	if opts.SkipPattern != "" {
		testArgs = append(testArgs, "-test.skip="+opts.SkipPattern)
	}
	if roundMode == ModeCoverage && effectiveCover {
		testArgs = append(testArgs, "-test.parallel=1")
	}

	env := buildRoundEnv(cp.info.Dir, opts, roundMode, roundSeed, eventsPath, traceDir)
	if goCover {
		covDir := filepath.Join(roundDir, "gocover")
		if err := os.MkdirAll(covDir, 0o700); err == nil {
			env = append(env, "GOCOVERDIR="+covDir)
		}
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		return pkgRoundResult{roundDir: roundDir, traceDir: traceDir, launchErr: err}
	}

	binCmd := exec.Command(cp.binPath, testArgs...)
	binCmd.Dir = cp.info.Dir
	binCmd.Env = env
	binCmd.Stdout = pw
	binCmd.Stderr = pw
	configureCmdProcGroup(binCmd)

	t2jCmd := exec.Command(t2jBin, "-t", "-p", cp.info.ImportPath)
	t2jCmd.Dir = cp.info.Dir
	t2jCmd.Stdin = pr
	t2jOut, err := t2jCmd.StdoutPipe()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return pkgRoundResult{roundDir: roundDir, traceDir: traceDir, launchErr: err}
	}

	if err := t2jCmd.Start(); err != nil {
		_ = t2jOut.Close()
		_ = pr.Close()
		_ = pw.Close()
		return pkgRoundResult{roundDir: roundDir, traceDir: traceDir, launchErr: err}
	}
	_ = pr.Close()

	if err := binCmd.Start(); err != nil {
		_ = pw.Close()
		_ = t2jCmd.Wait()
		return pkgRoundResult{roundDir: roundDir, traceDir: traceDir, launchErr: err}
	}
	launchedPID := binCmd.Process.Pid
	_ = pw.Close()

	var summary *pkgRunSummary
	var parseWG sync.WaitGroup
	parseWG.Go(func() {
		summary = parseTest2JSONStream(t2jOut)
	})

	binDone := make(chan struct{})
	var procMu sync.Mutex
	var reaped bool
	var truncated atomic.Bool
	var roundTimedOut atomic.Bool

	// Hard per-round timeout guards against hangs outside testing's own timer (e.g. TestMain setup).
	hardGrace := 15 * time.Second
	if opts.RoundTimeout < 2*time.Second {
		hardGrace = 2 * time.Second
	}
	hardTimer := time.NewTimer(opts.RoundTimeout + hardGrace)
	defer hardTimer.Stop()

	var watchWG sync.WaitGroup
	watchWG.Go(func() {
		select {
		case <-ctx.Done():
			if terminateCmdGroup(binCmd, binDone, 2*time.Second, &procMu, &reaped) {
				truncated.Store(true)
			}
		case <-hardTimer.C:
			if terminateCmdGroup(binCmd, binDone, 2*time.Second, &procMu, &reaped) {
				roundTimedOut.Store(true)
			}
		case <-binDone:
		}
	})

	waitErr := binCmd.Wait()
	procMu.Lock()
	reaped = true
	procMu.Unlock()
	close(binDone)
	watchWG.Wait()

	parseDone := make(chan struct{})
	go func() {
		parseWG.Wait()
		close(parseDone)
	}()
	select {
	case <-parseDone:
	case <-time.After(3 * time.Second):
		// Never signal launchedPID after binCmd.Wait() has reaped it (PGID reuse risk).
		// Kill test2json directly as fallback so parseWG.Wait() cannot hang.
		if t2jCmd.Process != nil {
			_ = t2jCmd.Process.Kill()
		}
		<-parseDone
	}
	_ = t2jCmd.Wait()

	if summary == nil {
		summary = &pkgRunSummary{Tests: make(map[string]*testState)}
	}
	exitCode, signaled := processExitStatus(waitErr)
	events := readEventsFile(eventsPath, launchedPID)

	return pkgRoundResult{
		roundDir:      roundDir,
		traceDir:      traceDir,
		summary:       summary,
		events:        events,
		testsStarted:  summary.totalTestsStarted(),
		exitCode:      exitCode,
		signaled:      signaled,
		truncated:     truncated.Load(),
		roundTimedOut: roundTimedOut.Load(),
	}
}

func buildRoundEnv(pkgDir string, opts Options, roundMode Mode, roundSeed uint64, eventsPath, traceDir string) []string {
	env := sanitizedBaseEnv(pkgDir)
	env = append(env,
		"HOMUN_NO_CACHE=1",
		"HOMUN_SAVE_CORPUS=0",
		"HOMUN_SEED="+strconv.FormatUint(roundSeed, 10),
		"HOMUN_MAX_FAILURES="+strconv.Itoa(opts.MaxFailures),
		"HOMUN_EXPLORE_EVENTS="+eventsPath,
		"HOMUN_TRACE_JSON="+traceDir,
	)
	if opts.Checks > 0 {
		env = append(env, "HOMUN_CHECKS="+strconv.Itoa(opts.Checks))
	}
	if opts.FrontierDir != "" {
		env = append(env, "HOMUN_FRONTIER_DIR="+opts.FrontierDir)
	}
	switch roundMode {
	case ModeDefault:
		// Leave HOMUN_SWARM and HOMUN_COVERAGE_GUIDED unset to respect test-level options.
		if opts.Workers > 0 {
			env = append(env, "HOMUN_WORKERS="+strconv.Itoa(opts.Workers))
		}
	case ModeSwarm:
		env = append(env, "HOMUN_SWARM=1")
		if opts.Workers > 0 {
			env = append(env, "HOMUN_WORKERS="+strconv.Itoa(opts.Workers))
		}
	case ModeCoverage:
		env = append(env, "HOMUN_COVERAGE_GUIDED=1")
	}
	return env
}

func sanitizedBaseEnv(pkgDir string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") && !strings.HasPrefix(kv, "HOMUN_MAX_DRAWS=") {
			continue
		}
		if strings.HasPrefix(kv, "PWD=") || strings.HasPrefix(kv, "GOCOVERDIR=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PWD="+pkgDir)
	return env
}

func modeForRound(m Mode, round int) Mode {
	if m != ModeMixed {
		return m
	}
	switch round % 3 {
	case 0:
		return ModeDefault
	case 1:
		return ModeSwarm
	default:
		return ModeCoverage
	}
}

func deriveRoundSeed(master uint64, importPath string, round int) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(importPath))
	x := master ^ h.Sum64() ^ (uint64(round+1) * 0x9e3779b97f4a7c15)
	// SplitMix64 finalizer
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x = x ^ (x >> 31)
	if x == 0 {
		return 1
	}
	return x
}

func generateRandomSeed() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		if v := binary.LittleEndian.Uint64(b[:]); v != 0 {
			return v
		}
	}
	v := uint64(time.Now().UnixNano())
	if v == 0 {
		return 1
	}
	return v
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			if len(t) > 160 {
				return t[:160]
			}
			return t
		}
	}
	return ""
}

func loadSigName(v *atomic.Value) string {
	if s, ok := v.Load().(string); ok {
		return s
	}
	return "interrupt"
}

func countFrontierFiles(dir string) int {
	count := 0
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".frontier") && !strings.HasPrefix(name, ".tmp-") {
			count++
		}
		return nil
	})
	return count
}
