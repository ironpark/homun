package explore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	if err := checkNativeExecutionTarget(); err != nil {
		return nil, &ExitError{Code: 2, Msg: err.Error()}
	}

	// Set up graceful cancellation on SIGINT/SIGTERM (second signal exits immediately).
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var interrupted atomic.Bool
	var interruptSig atomic.Value // string: "interrupt" or "terminated"
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	sigDone := make(chan struct{})
	defer close(sigDone)
	go func() {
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
	}()

	// Discover packages via `go list -json`.
	runnablePkgs, skippedPkgs, err := discoverPackages(runCtx, opts)
	if err != nil {
		if interrupted.Load() {
			return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during package discovery"}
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
			Targets:     inj.targets,
			Packages:    resolvedInjectPkgs,
			Deps:        opts.InjectDeps,
			Granularity: gran,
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
	for idx, p := range runnablePkgs {
		if runCtx.Err() != nil {
			break
		}
		ext := ".test"
		if runtime.GOOS == "windows" {
			ext = ".test.exe"
		}
		binPath := filepath.Join(binsDir, fmt.Sprintf("pkg_%03d%s", idx, ext))
		if err := compileTestBinary(runCtx, opts, p.ImportPath, binPath, overlayFile, effectiveCover); err != nil {
			if interrupted.Load() {
				return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during test compilation"}
			}
			return nil, &ExitError{Code: 2, Msg: err.Error()}
		}
		cp := compiledPkg{info: p, binPath: binPath}
		compiled = append(compiled, cp)
		pkgDirs[p.ImportPath] = p.Dir
		pkgBins[p.ImportPath] = cp
	}
	if interrupted.Load() {
		return nil, &ExitError{Code: signalExitCode(loadSigName(&interruptSig)), Msg: "homun explore: interrupted during test compilation"}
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
		stopReason      = "rounds_completed"
	)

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
			} else {
				stopReason = "duration_elapsed"
			}
			break
		}

		roundMode := modeForRound(opts.Mode, round)
		failFastHitThisRound := false
		roundTestsStarted := 0
		roundTruncated := false

		// Rotate starting package offset each round so late packages are never starved.
		startIdx := round % len(compiled)
		for offset := range len(compiled) {
			if durationCtx.Err() != nil {
				roundTruncated = true
				break
			}
			cp := compiled[(startIdx+offset)%len(compiled)]
			roundSeed := deriveRoundSeed(masterSeed, cp.info.ImportPath, round)

			if opts.Verbose {
				fmt.Fprintf(opts.Stderr, "homun explore: round=%d mode=%s pkg=%s seed=%d\n",
					round+1, roundMode, cp.info.ImportPath, roundSeed)
			}

			res := executePackageRound(durationCtx, opts, t2jBin, cp, round, roundMode, roundSeed, effectiveCover, tmpDir)
			totalRuns++
			roundTestsStarted += res.testsStarted

			// Merge events (always keep complete events flushed before truncation/interrupt).
			if len(res.events) > 0 {
				anyHomunEvents = true
			}
			rec := reconcilePackageRound(store, cp.info.ImportPath, round+1, roundMode, roundSeed, res, &totalChecks, &totalDiscards)
			switch opts.FailOn {
			case FailOnNew:
				if rec.addedNewNonKnown {
					failFastHitThisRound = true
				}
			default:
				if rec.addedAny {
					failFastHitThisRound = true
				}
			}

			// Clean up per-round temp dir now that winning traces are staged.
			if res.roundDir != "" {
				_ = os.RemoveAll(res.roundDir)
			}

			if res.truncated {
				roundTruncated = true
				break
			}
		}

		// Only report "no tests matched" if nothing ran AND no crash/init panic was discovered.
		if round == 0 && !roundTruncated && roundTestsStarted == 0 && store.TotalHits() == 0 {
			return nil, &ExitError{Code: 2, Msg: "homun explore: no tests matched (check -run / -skip patterns)"}
		}

		if !roundTruncated {
			roundsCompleted++
		}

		if opts.FailFast && failFastHitThisRound {
			stopReason = "fail_fast"
			break
		}
		if durationCtx.Err() != nil {
			if interrupted.Load() {
				stopReason = "interrupted"
			} else {
				stopReason = "duration_elapsed"
			}
			break
		}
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

	finishedAt := time.Now()
	rep := &Report{
		Schema:            "homun.explore.v1",
		MasterSeed:        masterSeed,
		MasterSeedHex:     formatSeedHex(masterSeed),
		Mode:              string(opts.Mode),
		CoverEnabled:      effectiveCover,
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
		Inject:            injectSummary,
		Warnings:          warnings,
		Findings:          findings,
	}

	if opts.OutDir != "" {
		if err := WriteArtifacts(opts.OutDir, rep, opts, resolvedInjectPkgs, maxDrawsEnv); err != nil {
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

	if interrupted.Load() {
		code := signalExitCode(loadSigName(&interruptSig))
		return rep, &ExitError{Code: code, Msg: fmt.Sprintf("homun explore: interrupted (%s)", stopReason)}
	}

	shouldFail := false
	switch opts.FailOn {
	case FailOnNew:
		shouldFail = rep.NewFindings > 0 || store.DroppedNew() > 0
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
	if effectiveCover {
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
	var truncated atomic.Bool
	var roundTimedOut atomic.Bool

	// Hard per-round timeout guards against hangs outside testing's own timer (e.g. TestMain setup).
	hardGrace := 15 * time.Second
	if opts.RoundTimeout < 2*time.Second {
		hardGrace = 2 * time.Second
	}
	hardTimer := time.NewTimer(opts.RoundTimeout + hardGrace)
	defer hardTimer.Stop()

	go func() {
		select {
		case <-ctx.Done():
			truncated.Store(true)
			terminateCmdGroup(binCmd, binDone, 2*time.Second)
		case <-hardTimer.C:
			roundTimedOut.Store(true)
			terminateCmdGroup(binCmd, binDone, 2*time.Second)
		case <-binDone:
		}
	}()

	waitErr := binCmd.Wait()
	close(binDone)

	// Reap any leaked child processes in the test's process group that inherited stdout/stderr
	// so parseWG.Wait() can never hang waiting for EOF from an orphaned grandchild.
	killProcessGroupImmediate(launchedPID)

	parseDone := make(chan struct{})
	go func() {
		parseWG.Wait()
		close(parseDone)
	}()
	select {
	case <-parseDone:
	case <-time.After(3 * time.Second):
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

type reconcileResult struct {
	addedAny         bool
	addedNewNonKnown bool
}

func reconcilePackageRound(
	store *FindingStore,
	pkg string,
	round int,
	mode Mode,
	roundSeed uint64,
	res pkgRoundResult,
	totalChecks *int64,
	totalDiscards *int64,
) reconcileResult {
	var out reconcileResult
	recordedAnyInRun := false
	record := func(added, known bool) {
		recordedAnyInRun = true
		if added {
			out.addedAny = true
			if !known {
				out.addedNewNonKnown = true
			}
		}
	}

	if res.launchErr != nil {
		added := store.AddSynthesized(pkg, round, mode, roundSeed, "launch_error", "", "launch_error", res.launchErr.Error())
		record(added, false)
		return out
	}

	// Track which tests had a homun failure event, and avoid double-counting checks/discards
	// across multiple failures emitted by a single Check call with WithMaxFailures > 1.
	type checkKey struct{ propID, testName string }
	type sigKey struct{ propID, sig string }
	countedChecks := make(map[checkKey]bool)
	explainedTests := make(map[string]bool)
	primarySigSeen := make(map[sigKey]bool)

	for _, ev := range res.events {
		if ev.DuplicatePropID && ev.PropID != "" {
			store.MarkDuplicatePropID(pkg, ev.PropID)
		}
		if ev.Kind != "pass" && !ev.AlsoFound {
			primarySigSeen[sigKey{propID: ev.PropID, sig: ev.FailureSig}] = true
		}
	}

	for _, ev := range res.events {
		ck := checkKey{propID: ev.PropID, testName: ev.TestName}
		if !countedChecks[ck] {
			countedChecks[ck] = true
			*totalChecks += int64(ev.Checks)
			*totalDiscards += int64(ev.Discards)
		}
		if ev.Kind == "pass" {
			continue
		}
		if ev.TestName != "" {
			explainedTests[ev.TestName] = true
		}
		// Avoid double-counting an AlsoFound event when the same signature was already
		// emitted as a primary shrunk failure in this round (e.g. under WithMaxFailures > 1).
		if ev.AlsoFound && primarySigSeen[sigKey{propID: ev.PropID, sig: ev.FailureSig}] {
			continue
		}
		added := store.AddRuntimeEvent(pkg, round, mode, roundSeed, ev, res.traceDir)
		record(added, ev.Known)
	}

	sum := res.summary
	// Always reconcile completed failed tests (even if a later test was truncated by -duration/SIGINT).
	for _, ts := range sum.failedLeafTests() {
		if ts.HasRace {
			sig := "race"
			if len(ts.RaceFrames) > 0 {
				sig = "race(" + strings.Join(ts.RaceFrames, ",") + ")"
			}
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "race", ts.Name, sig, "WARNING: DATA RACE detected")
			record(added, false)
			continue
		}
		if explainedTests[ts.Name] && !ts.HasOwnError && !ts.HasPanic {
			continue
		}
		if ts.HasPanic {
			sig := "panic"
			if ts.PanicFrame != "" {
				sig = "panic(@" + ts.PanicFrame + ")"
			}
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "crash", ts.Name, sig, ts.PanicLine)
			record(added, false)
			continue
		}
		sig := "test_failure"
		if ts.FirstFailLoc != "" {
			sig = "test_failure(@" + ts.FirstFailLoc + ")"
		}
		summaryText := ts.FirstFailLine
		if summaryText == "" {
			summaryText = firstNonEmptyLine(string(ts.OutputTail))
		}
		added := store.AddSynthesized(pkg, round, mode, roundSeed, "test_failure", ts.Name, sig, summaryText)
		record(added, false)
	}

	// Do NOT synthesize package-level timeout/crash findings if this round was cut short by -duration or SIGINT.
	if res.truncated {
		return out
	}

	// Package-level non-zero exit (or hard round timeout) with no captured finding -> timeout, race, or crash.
	if (res.exitCode != 0 || res.signaled || res.roundTimedOut) && !recordedAnyInRun {
		switch {
		case sum.HasTimeout || res.roundTimedOut:
			running := slices.Clone(sum.RunningTests)
			slices.Sort(running)
			running = slices.Compact(running)
			testName := ""
			sig := "timeout"
			if len(running) == 1 {
				testName = running[0]
				sig = "timeout(" + running[0] + ")"
			} else if len(running) > 1 {
				sig = "timeout(" + strings.Join(running, ",") + ")"
			}
			msg := sum.TimeoutLine
			if msg == "" {
				msg = "test binary timed out"
			}
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "timeout", testName, sig, msg)
			record(added, false)
		case sum.HasRace:
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "race", "", "race", "WARNING: DATA RACE detected")
			record(added, false)
		default:
			sig := fmt.Sprintf("crash(exit=%d)", res.exitCode)
			if sum.PanicFrame != "" {
				sig = "crash(@" + sum.PanicFrame + ")"
			}
			msg := sum.PanicLine
			if msg == "" {
				msg = fmt.Sprintf("test binary exited abnormally (exit=%d, signaled=%t)", res.exitCode, res.signaled)
			}
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "crash", "", sig, msg)
			record(added, false)
		}
	}

	return out
}

func verifyReplay(ctx context.Context, opts Options, cp compiledPkg, f *Finding, tmpRoot string) bool {
	evFile, err := os.CreateTemp(tmpRoot, "verify-replay-*.log")
	if err != nil {
		return false
	}
	evPath := evFile.Name()
	_ = evFile.Close()
	defer os.Remove(evPath)

	verifyTimeout := min(opts.RoundTimeout, 30*time.Second)
	if verifyTimeout <= 0 {
		verifyTimeout = 30 * time.Second
	}
	vCtx, cancel := context.WithTimeout(ctx, verifyTimeout+5*time.Second)
	defer cancel()

	args := []string{
		"-test.paniconexit0",
		"-test.timeout=" + verifyTimeout.String(),
		"-test.run=" + anchorTestPattern(f.TestName),
	}
	cmd := exec.CommandContext(vCtx, cp.binPath, args...)
	cmd.Dir = cp.info.Dir
	env := sanitizedBaseEnv(cp.info.Dir)
	env = append(env,
		"HOMUN_NO_CACHE=1",
		"HOMUN_SAVE_CORPUS=0",
		"HOMUN_REPLAY="+f.ReplayToken,
		"HOMUN_REPLAY_EVENTS="+evPath,
	)
	cmd.Env = env
	configureCmdProcGroup(cmd)

	runErr := cmd.Run()
	if cmd.Process != nil {
		killProcessGroupImmediate(cmd.Process.Pid)
	}
	if runErr == nil || vCtx.Err() != nil {
		return false // Replay passed or canceled -> bug did not verify!
	}
	raw, err := os.ReadFile(evPath)
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(f.ReplayToken)))
	// Require post-validation REPLAY_FAIL matching exact token hash, propID, and FailureSig
	// (rejects overruns, discards, and schema mismatches that exit non-zero after REPLAY_RUN).
	wantLine := fmt.Sprintf("REPLAY_FAIL\t%s\t%s\t%s", hex.EncodeToString(sum[:]), f.PropID, f.FailureSig)
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) == wantLine {
			return true
		}
	}
	return false
}

func readEventsFile(path string, expectedPID int) []runtimeEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []runtimeEvent
	br := bufio.NewReaderSize(f, 64*1024)
	for len(out) < maxEventLinesPerRun {
		line, err := readLineBounded(br, maxEventLineBytes)
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
				var ev runtimeEvent
				if jErr := json.Unmarshal([]byte(trimmed), &ev); jErr == nil {
					if ev.V == 1 && ev.PID == expectedPID {
						out = append(out, ev)
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return out
}

// readLineBounded reads a single '\n'-terminated line up to maxBytes; lines exceeding maxBytes
// are discarded cleanly up to the next '\n'.
func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	exceeded := false
	for {
		frag, err := br.ReadSlice('\n')
		if !exceeded {
			if len(buf)+len(frag) > maxBytes {
				exceeded = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if exceeded {
			return nil, err
		}
		return buf, err
	}
}

func validateAndNormalizeOptions(opts Options) (parsedInject, bool, Options, error) {
	if opts.Mode == "" {
		opts.Mode = ModeMixed
	}
	switch opts.Mode {
	case ModeMixed, ModeDefault, ModeSwarm, ModeCoverage:
	default:
		return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid -mode %q (valid: mixed, default, swarm, coverage)", opts.Mode)
	}

	if opts.FailOn == "" {
		opts.FailOn = FailOnAny
	}
	switch opts.FailOn {
	case FailOnAny, FailOnNew:
	default:
		return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid -fail-on %q (valid: any, new)", opts.FailOn)
	}

	if opts.Duration < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -duration must be >= 0")
	}
	if opts.Rounds < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -rounds must be >= 0")
	}
	if opts.Duration == 0 && opts.Rounds == 0 {
		opts.Rounds = defaultRounds
	}
	if opts.Checks < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -checks must be >= 0")
	}
	if opts.Workers < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -workers must be >= 0")
	}
	if opts.MaxFailures <= 0 {
		opts.MaxFailures = defaultMaxFailures
	}
	if opts.MaxFindings <= 0 {
		opts.MaxFindings = defaultMaxFindings
	}
	if opts.RoundTimeout <= 0 {
		opts.RoundTimeout = defaultRoundTimeout
	}

	for _, p := range opts.Packages {
		if strings.HasPrefix(strings.TrimSpace(p), "-") {
			return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid package pattern %q", p)
		}
	}
	if len(opts.Packages) == 0 {
		opts.Packages = []string{"./..."}
	}

	inj, err := parseInjectOptions(opts)
	if err != nil {
		return parsedInject{}, false, opts, err
	}

	goflags := os.Getenv("GOFLAGS")
	if inj.enabled {
		if goflagsHasFlag(goflags, "overlay") {
			return parsedInject{}, false, opts, errors.New("homun explore: GOFLAGS contains -overlay, which conflicts with -inject")
		}
		for _, cf := range []string{"cover", "coverpkg", "coverprofile", "covermode"} {
			if goflagsHasFlag(goflags, cf) {
				return parsedInject{}, false, opts, fmt.Errorf("homun explore: GOFLAGS contains -%s, which bypasses -inject overlays in Go", cf)
			}
		}
		if (opts.CoverSet && opts.Cover) || opts.CoverPkg != "" {
			return parsedInject{}, false, opts, errors.New("homun explore: -cover/-coverpkg cannot be combined with -inject because Go's cover tool instruments original un-overlaid files and bypasses -inject")
		}
		opts.Cover = false
		return inj, false, opts, nil
	}

	effectiveCover := opts.Cover
	if !opts.CoverSet {
		effectiveCover = opts.Mode == ModeMixed || opts.Mode == ModeCoverage
	}
	if opts.CoverPkg != "" && !effectiveCover {
		return parsedInject{}, false, opts, errors.New("homun explore: -coverpkg requires -cover")
	}
	opts.Cover = effectiveCover
	return inj, effectiveCover, opts, nil
}

func parseInjectOptions(opts Options) (parsedInject, error) {
	var inj parsedInject
	raw := strings.TrimSpace(opts.Inject)
	if raw == "" {
		if len(opts.InjectPkgs) > 0 || opts.InjectDeps || opts.InjectGranularity != "" {
			return inj, errors.New("homun explore: -inject-pkg, -inject-deps, and -inject-granularity require -inject")
		}
		return inj, nil
	}
	inj.enabled = true
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(raw, ",") {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		switch t {
		case "os":
			inj.injectOS = true
		case "time":
			inj.injectTime = true
		case "sched":
			inj.injectSched = true
		case "net":
			inj.injectNet = true
		case "rand":
			inj.injectRand = true
		case "all":
			inj.injectOS = true
			inj.injectTime = true
			inj.injectSched = true
			inj.injectNet = true
			inj.injectRand = true
		default:
			return inj, fmt.Errorf("homun explore: unknown -inject target %q (valid: os, time, sched, net, rand, all)", t)
		}
		if !seen[t] {
			seen[t] = true
			inj.targets = append(inj.targets, t)
		}
	}
	if len(inj.targets) == 0 {
		return inj, errors.New("homun explore: -inject must specify at least one target")
	}
	gran := strings.TrimSpace(opts.InjectGranularity)
	if gran != "" {
		if gran != "sync" && gran != "atomic" {
			return inj, fmt.Errorf("homun explore: invalid -inject-granularity %q (valid: sync, atomic)", gran)
		}
		if !inj.injectSched {
			return inj, errors.New("homun explore: -inject-granularity requires -inject=sched (or all)")
		}
		inj.granularity = gran
	}
	return inj, nil
}

func checkNativeExecutionTarget() error {
	if goos := strings.TrimSpace(os.Getenv("GOOS")); goos != "" && goos != runtime.GOOS {
		return fmt.Errorf("homun explore: cannot execute cross-compiled test binaries (GOOS=%s != host %s)", goos, runtime.GOOS)
	}
	if goarch := strings.TrimSpace(os.Getenv("GOARCH")); goarch != "" && goarch != runtime.GOARCH {
		return fmt.Errorf("homun explore: cannot execute cross-compiled test binaries (GOARCH=%s != host %s)", goarch, runtime.GOARCH)
	}
	return nil
}

func discoverPackages(ctx context.Context, opts Options) (runnable []pkgInfo, skipped []string, err error) {
	args := []string{"list", "-json"}
	if opts.Tags != "" {
		args = append(args, "-tags="+opts.Tags)
	}
	if opts.Race {
		args = append(args, "-race")
	}
	args = append(args, "--")
	args = append(args, opts.Packages...)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = opts.Dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("homun explore: go list failed: %s", msg)
	}

	seen := make(map[string]bool)
	dec := json.NewDecoder(&stdout)
	for {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, fmt.Errorf("homun explore: decode go list output: %w", err)
		}
		if p.ImportPath == "" || seen[p.ImportPath] {
			continue
		}
		seen[p.ImportPath] = true
		if len(p.TestGoFiles) == 0 && len(p.XTestGoFiles) == 0 {
			skipped = append(skipped, p.ImportPath)
			continue
		}
		runnable = append(runnable, p)
	}
	slices.SortFunc(runnable, func(a, b pkgInfo) int {
		return strings.Compare(a.ImportPath, b.ImportPath)
	})
	slices.Sort(skipped)
	return runnable, skipped, nil
}

func discoverModuleRoot(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[0])
}

func resolveTest2JSON(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "tool", "-n", "test2json")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	p := strings.TrimSpace(stdout.String())
	if p == "" {
		return "", errors.New("empty path from go tool -n test2json")
	}
	return p, nil
}

func compileTestBinary(ctx context.Context, opts Options, importPath, binPath, overlayFile string, cover bool) error {
	args := []string{"test", "-c", "-o", binPath}
	if overlayFile != "" {
		args = append(args, "-overlay="+overlayFile)
	}
	if opts.Tags != "" {
		args = append(args, "-tags="+opts.Tags)
	}
	if opts.Race {
		args = append(args, "-race")
	}
	if cover {
		args = append(args, "-cover")
		if opts.CoverPkg != "" {
			args = append(args, "-coverpkg="+opts.CoverPkg)
		}
	}
	// Do NOT pass `--` before importPath: in `go test -c`, `--` starts test-binary args
	// rather than package patterns, which would cause `go test -c` to compile `.` instead.
	args = append(args, importPath)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = opts.Dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("homun explore: compile %s failed:\n%s", importPath, msg)
	}
	return nil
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

func goflagsHasFlag(goflags, flagName string) bool {
	for field := range strings.FieldsSeq(goflags) {
		trimmed := strings.TrimLeft(field, "-")
		if trimmed == "" || trimmed == field {
			continue
		}
		name, _, _ := strings.Cut(trimmed, "=")
		if name == flagName {
			return true
		}
	}
	return false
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
