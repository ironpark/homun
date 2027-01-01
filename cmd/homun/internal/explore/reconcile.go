package explore

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

type reconcileResult struct {
	addedAny           bool
	addedNewNonKnown   bool
	addedNewVsBaseline bool
	telemetry          roundTelemetry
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
	prevBaselineNew := store.AddedBaselineNew()
	record := func(added, known bool) {
		recordedAnyInRun = true
		if added {
			out.addedAny = true
			out.telemetry.NewFindings++
			if !known {
				out.addedNewNonKnown = true
			}
			if cur := store.AddedBaselineNew(); cur > prevBaselineNew {
				out.addedNewVsBaseline = true
				prevBaselineNew = cur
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
			out.telemetry.CovHits += int64(max(ev.CovHits, 0))
			out.telemetry.CovEdges += int64(max(ev.CovEdges, 0))
			out.telemetry.CovBuckets += int64(max(ev.CovBuckets, 0))
			out.telemetry.NoveltyHits += int64(max(ev.NoveltyHits, 0))
			out.telemetry.CmpProgress += int64(max(ev.CmpProgress, 0))
			if ev.CorpusSize > out.telemetry.PeakCorpusSize {
				out.telemetry.PeakCorpusSize = ev.CorpusSize
			}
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
	recordedLeafRace := false
	recordedLeafPanic := false
	// Always reconcile completed failed tests (even if a later test was truncated by -duration/SIGINT).
	for _, ts := range sum.failedLeafTests() {
		if ts.HasRace {
			sig := "race"
			if len(ts.RaceFrames) > 0 {
				sig = "race(" + strings.Join(ts.RaceFrames, ",") + ")"
			}
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "race", ts.Name, sig, "WARNING: DATA RACE detected")
			record(added, false)
			recordedLeafRace = true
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
			recordedLeafPanic = true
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

	// Package-level non-zero exit (or hard round timeout): capture package-level timeout, race,
	// or panic even when another test already failed in the same round, and fall back to generic
	// crash only when nothing else was recorded.
	if res.exitCode != 0 || res.signaled || res.roundTimedOut {
		recordedPkgEvent := false
		if sum.HasTimeout || res.roundTimedOut {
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
			recordedPkgEvent = true
		}
		if sum.HasRace && !recordedLeafRace {
			added := store.AddSynthesized(pkg, round, mode, roundSeed, "race", "", "race", "WARNING: DATA RACE detected")
			record(added, false)
			recordedPkgEvent = true
		}
		if sum.HasPanic && !recordedLeafPanic {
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
			recordedPkgEvent = true
		}
		if !recordedPkgEvent && !recordedAnyInRun {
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
	cmd := exec.Command(cp.binPath, args...)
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

	if err := cmd.Start(); err != nil {
		return false
	}
	done := make(chan struct{})
	var procMu sync.Mutex
	var reaped bool
	var watchWG sync.WaitGroup
	watchWG.Go(func() {
		select {
		case <-vCtx.Done():
			terminateCmdGroup(cmd, done, 2*time.Second, &procMu, &reaped)
		case <-done:
		}
	})
	runErr := cmd.Wait()
	procMu.Lock()
	reaped = true
	procMu.Unlock()
	close(done)
	watchWG.Wait()

	if runErr == nil || vCtx.Err() != nil {
		return false // Replay passed or canceled -> bug did not verify!
	}
	raw, err := readBoundedFile(evPath, 32<<20)
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(f.ReplayToken)))
	wantHex := hex.EncodeToString(sum[:])
	// Require post-validation REPLAY_FAIL matching exact token hash, propID, and FailureSig
	// (rejects overruns, discards, and schema mismatches that exit non-zero after REPLAY_RUN).
	// Parsed as JSONL so multiline or whitespace-padded FailureID/PropID match verbatim.
	type replayEvent struct {
		Kind        string `json:"kind"`
		TokenSHA256 string `json:"token_sha256"`
		PropID      string `json:"prop_id"`
		FailureSig  string `json:"failure_sig"`
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev replayEvent
		if json.Unmarshal([]byte(line), &ev) == nil &&
			ev.Kind == "REPLAY_FAIL" &&
			ev.TokenSHA256 == wantHex &&
			ev.PropID == f.PropID &&
			ev.FailureSig == f.FailureSig {
			return true
		}
	}
	return false
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return nil, fmt.Errorf("invalid or oversized file %s", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return b, nil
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
