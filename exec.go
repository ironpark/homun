package homun

import (
	"fmt"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

type runPayload struct {
	drawn        []drawnEntry
	logs         []string
	labels       map[string]int
	covers       map[string]coverEntry
	targets      map[string]float64
	always       map[string]int
	sometimes    map[string]bool
	failMsgs     []string
	panicVal     any
	panicStack   string
	cleanupErrs  []any
	htmlTimeline func(title, replayToken, failure string) string
	traceJSON    func(title, replayToken, failure string) ([]byte, error)
}

type runOutcome struct {
	outcome            tape.Outcome
	sig                tape.FailureSig
	synctestDeadlocked bool
	maxDrawsHit        bool
	choices            []tape.Choice
	canonical          []uint64
	spans              []tape.Span
	repeats            []tape.RepeatMeta
	shrinkHints        []tape.ShrinkHint
	payload            runPayload
}

// runSingle executes prop once on the caller's goroutine with sentinel panic isolation.
// If prop invokes runtime.Goexit (e.g., outer *testing.T.Fatal), onGoexit (if non-nil) is
// called directly inside the defer before the goroutine exits because Goexit cannot return.
func runSingle(outer testing.TB, propName string, src *tape.Source, prop func(*T), onGoexit func() string) (res runOutcome) {
	h := newT(outer, propName, src)
	normalExit := false
	panicked := false
	var overrunReason string

	defer func() {
		src.CloseOpenSpans()

		// Detect runtime.Goexit(): recover() is nil AND normalExit was never reached.
		if !normalExit && !panicked {
			_ = h.runCleanups()
			if outer != nil && !outer.Skipped() {
				extra := ""
				if onGoexit != nil {
					extra = onGoexit()
				}
				outer.Errorf("homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)%s", extra)
			}
			return
		}

		// Execute cleanups BEFORE finalizing Outcome so cleanup failures/panics are handled properly.
		cOut := h.runCleanups()
		h.mu.Lock()
		res.synctestDeadlocked = h.synctestDeadlocked
		h.mu.Unlock()
		snap := h.takeSnapshot()
		labels, covers, targets, always, sometimes := h.snapshotStats()

		res.choices = src.Choices()
		res.canonical = src.RawValues()
		res.spans = src.Spans()
		res.repeats = src.Repeats()
		res.shrinkHints = src.ShrinkHints()
		res.payload.drawn = snap.drawn
		res.payload.logs = snap.logs
		res.payload.labels = labels
		res.payload.covers = covers
		res.payload.targets = targets
		res.payload.always = always
		res.payload.sometimes = sometimes
		res.payload.htmlTimeline = snap.htmlTimeline
		res.payload.traceJSON = snap.traceJSON
		if overrunReason != "" {
			res.payload.failMsgs = append(res.payload.failMsgs, overrunReason)
		}
		res.payload.failMsgs = append(res.payload.failMsgs, snap.failMsgs...)
		bubbleErrs := h.takeBubbleCleanupErrs()
		if len(bubbleErrs) > 0 {
			res.payload.cleanupErrs = append(bubbleErrs, cOut.errors...)
		} else {
			res.payload.cleanupErrs = cOut.errors
		}

		// Handle cleanup failures/panics:
		//   - Body already Failed: preserve primary failure (cleanup errors attached above).
		//   - Cleanup panicked: ALWAYS promote to OutcomeFail (even after Discard or Overrun).
		//   - Body Overrun or Discarded (Assume/Skip): ignore non-panic cleanup assertions.
		//   - Body Passed: promote both cleanup assertions and cleanup panics to Fail.
		if res.outcome != tape.OutcomeFail {
			if cOut.panicked {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        snap.failID,
					Kind:      tape.FailurePanic,
					Location:  cOut.panicLoc,
					PanicType: cOut.panicType,
				}
				res.payload.panicVal = cOut.panicVal
				res.payload.panicStack = cOut.panicStack
			} else if res.outcome == tape.OutcomeOverrun || res.outcome == tape.OutcomeDiscard {
				// Keep OutcomeOverrun / OutcomeDiscard; do not promote non-panic cleanup assertions.
			} else if snap.failed {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       snap.failID,
					Kind:     tape.FailureAssert,
					Location: snap.failLoc,
				}
			} else if normalExit {
				if snap.skipped {
					res.outcome = tape.OutcomeDiscard
				} else {
					res.outcome = tape.OutcomePass
				}
			}
		}
	}()

	func() {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			panicked = true
			failed, _, failID, failLoc := h.status()
			switch sig := r.(type) {
			case tape.FailNowSignal:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       failID,
					Kind:     tape.FailureAssert,
					Location: failLoc,
				}
			case tape.SkipNowSignal:
				if failed {
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeDiscard
				}
			case tape.DiscardSignal:
				if strings.Contains(sig.Reason, "max draws") || strings.Contains(sig.Reason, "max steps") {
					res.maxDrawsHit = true
				}
				if failed {
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeDiscard
				}
			case tape.OverrunSignal:
				overrunReason = sig.Reason
				if failed {
					// Preserve any failure already recorded on t before hitting tape EOF/overrun
					// so a schema change after a failing assertion never masks a real regression.
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeOverrun
				}
			case tape.CapturedPanicSignal:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  sig.Location,
					PanicType: sig.PanicType,
				}
				res.payload.panicVal = sig.Val
				res.payload.panicStack = sig.Stack
			case syncTestBubbledPanic:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  sig.location,
					PanicType: sig.panicType,
				}
				res.payload.panicVal = sig.val
				res.payload.panicStack = sig.stack
			default:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  h.captureUserLocation(),
					PanicType: fmt.Sprintf("%T", r),
				}
				res.payload.panicVal = r
				res.payload.panicStack = tape.TrimPanicStack(string(debug.Stack()))
			}
		}()

		prop(h)
		normalExit = true
	}()

	if normalExit {
		failed, skipped, failID, failLoc := h.status()
		if failed {
			res.outcome = tape.OutcomeFail
			res.sig = tape.FailureSig{
				ID:       failID,
				Kind:     tape.FailureAssert,
				Location: failLoc,
			}
		} else if skipped {
			res.outcome = tape.OutcomeDiscard
		} else {
			res.outcome = tape.OutcomePass
		}
	}
	return res
}

// shrinkFailure runs the unified Choice-Tape shrinker on an initial failing runOutcome.
func shrinkFailure(
	outer testing.TB,
	propID string,
	testName string,
	seed uint64,
	cfg config,
	initialOut runOutcome,
	prop func(*T),
) tape.ShrinkResult {
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	bestCanon := initialOut.canonical
	bestChoices := initialOut.choices
	bestSpans := initialOut.spans
	goexitShrinkHint := func() string {
		if testName == "" {
			return ""
		}
		pat := formatGoTestRunPattern(testName)
		bestSoFarReplay := tape.EncodeReplay(propID, bestChoices, bestSpans)
		return fmt.Sprintf("\n  (occurred during shrinking; last known failing tape)\n  HOMUN_REPLAY=%s go test -run=%s\n  HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s",
			bestSoFarReplay, pat, seed, pat)
	}

	initial := tape.EvalResult{
		Outcome:   initialOut.outcome,
		Choices:   initialOut.choices,
		Canonical: initialOut.canonical,
		Spans:     initialOut.spans,
		Sig:       initialOut.sig,
		Payload:   initialOut.payload,
	}
	maxRuns := cfg.maxShrinks
	if (initialOut.sig.ID == syncTestDeadlockFailureID || initialOut.synctestDeadlocked) && maxRuns > maxSyncTestDeadlockShrinks {
		maxRuns = maxSyncTestDeadlockShrinks
	}
	sCfg := tape.ShrinkConfig{
		MaxRuns:       maxRuns,
		MaxCandidates: cfg.maxCandidates,
		Timeout:       cfg.shrinkTimeout,
		AnyFailure:    cfg.shrinkAny,
	}
	return tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
		ss := tape.NewShrinkSource(cand, limits)
		r := runSingle(outer, propID, ss, prop, goexitShrinkHint)
		if r.outcome == tape.OutcomeFail &&
			(cfg.shrinkAny || initial.Sig.Matches(r.sig)) &&
			tape.ShortlexLess(r.canonical, bestCanon) {
			bestCanon = r.canonical
			bestChoices = r.choices
			bestSpans = r.spans
		}
		return tape.EvalResult{
			Outcome:     r.outcome,
			Choices:     r.choices,
			Canonical:   r.canonical,
			Spans:       r.spans,
			ShrinkHints: r.shrinkHints,
			Sig:         r.sig,
			Payload:     r.payload,
		}
	})
}

type collectedFailure struct {
	origOut   runOutcome
	shrinkRes tape.ShrinkResult
}

type checkExecution struct {
	passed          bool
	gaveUp          bool
	goexited        bool
	coverFailed     bool
	coverSig        string
	coverReport     string
	statsReport     string
	labelCounts     map[string]int
	coverCounts     map[string]int
	coverChecks     int
	alwaysCounts    map[string]int
	sometimesCounts map[string]int
	targetBest      map[string]float64
	seed            uint64
	checks          int
	discards        int
	origOut         runOutcome
	shrinkRes       tape.ShrinkResult
	failures        []collectedFailure
}
