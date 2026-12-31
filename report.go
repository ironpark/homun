package homun

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/homun/internal/atomicfile"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/valfmt"
)

func formatMultiFailureReport(propID, testName string, seed uint64, failures []collectedFailure) string {
	if len(failures) == 1 {
		f := failures[0]
		return formatFailureReport(propID, testName, seed, true, len(f.origOut.canonical), f.origOut, &f.shrinkRes)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "homun: collected %d distinct failures for %s (seed=%d)\n", len(failures), testName, seed)
	for i, f := range failures {
		fmt.Fprintf(&b, "\n--- failure %d/%d (%s) ---\n", i+1, len(failures), f.shrinkRes.BestSig)
		b.WriteString(formatFailureReport(propID, testName, seed, true, len(f.origOut.canonical), f.origOut, &f.shrinkRes))
		if i+1 < len(failures) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func isArtifactsEnabled() bool {
	fl := flag.Lookup("test.artifacts")
	if fl == nil {
		return false
	}
	v := fl.Value.String()
	return v == "true" || v == "1"
}

func resolveArtifactPath(t *testing.T, envKey, defaultSubdir, filename, allowFileExt string) string {
	env := strings.TrimSpace(os.Getenv(envKey))
	if env == "" || env == "0" || strings.EqualFold(env, "false") {
		return ""
	}
	if env == "1" || strings.EqualFold(env, "true") {
		var dir string
		if isArtifactsEnabled() {
			dir = t.ArtifactDir()
		} else {
			dir = filepath.Join(os.TempDir(), defaultSubdir)
		}
		if dir == "" {
			return ""
		}
		return filepath.Join(dir, filename)
	}
	if allowFileExt != "" && strings.HasSuffix(strings.ToLower(env), allowFileExt) {
		return env
	}
	return filepath.Join(env, filename)
}

// maybeWriteHTMLTimeline writes a self-contained HTML timeline ONCE for the final failure
// payload when HOMUN_HTML_TIMELINE is set (and not in dry-run prune mode).
// When HOMUN_HTML_TIMELINE=1:
//   - If `go test -artifacts` is active, writes into Go 1.27's persistent t.ArtifactDir().
//   - Otherwise writes into a persistent directory under os.TempDir()/homun-timelines so the
//     file survives after `go test` exits (t.ArtifactDir() is deleted on exit without -artifacts).
//
// Write errors are logged without masking the actual test failure.
func maybeWriteHTMLTimeline(t *testing.T, propID string, cfg config, replayToken string, payload runPayload) string {
	if payload.htmlTimeline == nil || cfg.pruneMode == pruneDryRun {
		return ""
	}
	path := resolveArtifactPath(t, "HOMUN_HTML_TIMELINE", "homun-timelines", timelineFilename(propID), "")
	if path == "" {
		return ""
	}
	content := payload.htmlTimeline(propID, replayToken, payloadFailureSummary(payload))
	if err := atomicfile.WriteHTMLFile(path, content); err != nil {
		t.Logf("homun: failed to write HTML timeline to %s: %v", path, err)
		return ""
	}
	return fmt.Sprintf("\nhtml timeline: %s", path)
}

func payloadFailureSummary(p runPayload) string {
	if len(p.failMsgs) > 0 {
		return firstLineSummary(p.failMsgs[0])
	}
	if p.panicVal != nil {
		return firstLineSummary(fmt.Sprintf("panic: %s", formatPanicOrErr(p.panicVal)))
	}
	if len(p.cleanupErrs) > 0 {
		return firstLineSummary(fmt.Sprintf("cleanup error: %s", formatPanicOrErr(p.cleanupErrs[0])))
	}
	return ""
}

func firstLineSummary(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

// maybeWriteTraceJSON writes a homun.trace.v1 JSON file ONCE for the final failure payload
// when HOMUN_TRACE_JSON is set (and not in dry-run prune mode).
// When HOMUN_TRACE_JSON=1:
//   - If `go test -artifacts` is active, writes into Go 1.27's persistent t.ArtifactDir().
//   - Otherwise writes into os.TempDir()/homun-traces so the file survives after `go test` exits.
//
// When HOMUN_TRACE_JSON ends with ".json", writes directly to that file path; otherwise treats
// it as an output directory.
func maybeWriteTraceJSON(t *testing.T, propID string, cfg config, replayToken string, payload runPayload) string {
	if payload.traceJSON == nil || cfg.pruneMode == pruneDryRun {
		return ""
	}
	path := resolveArtifactPath(t, "HOMUN_TRACE_JSON", "homun-traces", traceJSONFilename(propID), ".json")
	if path == "" {
		return ""
	}
	data, err := payload.traceJSON(propID, replayToken, payloadFailureSummary(payload))
	if err != nil {
		t.Logf("homun: failed to encode trace JSON for %s: %v", path, err)
		return ""
	}
	if err := atomicfile.WriteFile(path, ".homun-trace-*.json", string(data)); err != nil {
		t.Logf("homun: failed to write trace JSON to %s: %v", path, err)
		return ""
	}
	return fmt.Sprintf("\ntrace json: %s\n  inspect: homun ui %s", path, path)
}

func formatGoTestRunPattern(testName string) string {
	if testName == "" {
		return "^$"
	}
	parts := strings.Split(testName, "/")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return "^" + strings.Join(parts, "/") + "$"
}

func formatFailureReport(propID, testName string, seed uint64, hasSeed bool, origLen int, orig runOutcome, sRes *tape.ShrinkResult) string {
	var b strings.Builder
	if sRes == nil {
		fmt.Fprintf(&b, "homun: property failed (%s)\n", orig.sig)
		b.WriteString(formatPayloadDetails(orig.payload))
		if hasSeed {
			fmt.Fprintf(&b, "\nseed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d", seed)
		}
		return b.String()
	}

	payload, _ := sRes.BestPayload.(runPayload)
	replayStr := tape.EncodeReplay(propID, sRes.BestChoices, sRes.BestSpans)
	runPat := formatGoTestRunPattern(testName)

	fmt.Fprintf(&b, "homun: property failed after shrinking (%s, status=%s, runs=%d, choices=%d->%d)\n",
		sRes.BestSig, sRes.Status, sRes.Runs, origLen, len(sRes.Best))
	if sRes.Status == tape.ShrinkFlaky && sRes.FlakyDetail != "" {
		fmt.Fprintf(&b, "flaky diagnosis:\n  %s\n", sRes.FlakyDetail)
	}
	b.WriteString(formatPayloadDetails(payload))
	fmt.Fprintf(&b, "\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s", replayStr, runPat)
	if hasSeed {
		fmt.Fprintf(&b, "\n  HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s", seed, runPat)
	}

	if sRes.AlsoFound != nil {
		afPayload, _ := sRes.AlsoFound.Payload.(runPayload)
		afReplay := tape.EncodeReplay(propID, sRes.AlsoFound.Choices, sRes.AlsoFound.Spans)
		qualifier := "distinct"
		if tape.ShortlexLess(sRes.AlsoFound.Tape, sRes.Best) {
			qualifier = "smaller distinct"
		}
		fmt.Fprintf(&b, "\n\nalso found %s failure (%s, choices=%d):\n%s\n  HOMUN_REPLAY=%s go test -run=%s",
			qualifier, sRes.AlsoFound.Sig, len(sRes.AlsoFound.Tape), formatPayloadDetails(afPayload), afReplay, runPat)
	}
	return b.String()
}

func formatPayloadDetails(p runPayload) string {
	var b strings.Builder
	if len(p.drawn) > 0 {
		b.WriteString("drawn:\n")
		for _, d := range p.drawn {
			fmt.Fprintf(&b, "  %s = %s\n", d.label, formatDrawnValue(d.val))
		}
	}
	if len(p.failMsgs) > 0 {
		b.WriteString("failure:\n")
		for _, m := range p.failMsgs {
			fmt.Fprintf(&b, "  %s\n", m)
		}
	}
	if p.panicVal != nil {
		fmt.Fprintf(&b, "panic: %s\n", formatPanicOrErr(p.panicVal))
		if p.panicStack != "" {
			lines := strings.Split(p.panicStack, "\n")
			limit := min(len(lines), 12)
			for _, ln := range lines[:limit] {
				if ln != "" {
					fmt.Fprintf(&b, "  %s\n", ln)
				}
			}
		}
	}
	if len(p.logs) > 0 {
		b.WriteString("logs:\n")
		for _, l := range p.logs {
			fmt.Fprintf(&b, "  %s\n", strings.TrimRight(l, "\n"))
		}
	}
	if len(p.cleanupErrs) > 0 {
		b.WriteString("cleanup errors:\n")
		for _, ce := range p.cleanupErrs {
			fmt.Fprintf(&b, "  %s\n", formatPanicOrErr(ce))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatPanicOrErr(v any) string {
	if s, ok := v.(string); ok {
		const maxLen = 4096
		if len(s) <= maxLen {
			return s
		}
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			cut = maxLen
		}
		return s[:cut] + "..."
	}
	return valfmt.Format(v)
}

func formatDrawnValue(v any) string {
	return valfmt.Format(v)
}
