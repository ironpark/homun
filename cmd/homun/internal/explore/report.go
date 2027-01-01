package explore

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const maxInlineReplayChars = 2048

var reANSI = regexp.MustCompile(`\x1b\[[0-9:;<=>?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b`)

func stripANSI(s string) string {
	return reANSI.ReplaceAllString(s, "")
}

// FormatReproduceCmd builds a shell-safe, copy-pasteable reproduction command for f.
func FormatReproduceCmd(f *Finding, opts Options, resolvedInjectPkgs []string, maxDraws string) string {
	var envParts []string
	if maxDraws != "" {
		envParts = append(envParts, "HOMUN_MAX_DRAWS="+shellQuote(maxDraws))
	}

	hasToken := f.ValidToken && f.ReplayToken != ""
	if hasToken {
		tok := f.ReplayToken
		if len(tok) > maxInlineReplayChars && f.ReplayFile != "" {
			replayPath := f.ReplayFile
			if opts.OutDir != "" && !filepath.IsAbs(replayPath) {
				replayPath = filepath.ToSlash(filepath.Join(opts.OutDir, filepath.FromSlash(replayPath)))
			}
			envParts = append(envParts, `HOMUN_REPLAY="$(cat `+shellQuote(replayPath)+`)"`)
		} else {
			envParts = append(envParts, "HOMUN_REPLAY="+shellQuote(tok))
		}
	} else {
		envParts = append(envParts, "HOMUN_NO_CACHE=1")
		if f.BestSeed != 0 {
			envParts = append(envParts, "HOMUN_SEED="+strconv.FormatUint(f.BestSeed, 10))
		}
		switch Mode(f.BestMode) {
		case ModeSwarm:
			envParts = append(envParts, "HOMUN_SWARM=1")
		case ModeCoverage:
			envParts = append(envParts, "HOMUN_COVERAGE_GUIDED=1")
		}
		if opts.Checks > 0 {
			envParts = append(envParts, "HOMUN_CHECKS="+strconv.Itoa(opts.Checks))
		}
		if opts.Workers > 0 && Mode(f.BestMode) != ModeCoverage {
			envParts = append(envParts, "HOMUN_WORKERS="+strconv.Itoa(opts.Workers))
		}
		if opts.MaxFailures > 1 {
			envParts = append(envParts, "HOMUN_MAX_FAILURES="+strconv.Itoa(opts.MaxFailures))
		}
	}

	var goTestFlags []string
	goTestFlags = append(goTestFlags, "-count=1")
	if f.Kind == "timeout" && opts.RoundTimeout > 0 {
		goTestFlags = append(goTestFlags, "-timeout="+shellQuote(opts.RoundTimeout.String()))
	}
	if opts.Tags != "" {
		goTestFlags = append(goTestFlags, "-tags="+shellQuote(opts.Tags))
	}
	if opts.Race {
		goTestFlags = append(goTestFlags, "-race")
	}
	if !hasToken && opts.Cover && opts.Inject == "" {
		goTestFlags = append(goTestFlags, "-cover")
		if opts.CoverPkg != "" {
			goTestFlags = append(goTestFlags, "-coverpkg="+shellQuote(opts.CoverPkg))
		}
	}
	if f.TestName != "" {
		goTestFlags = append(goTestFlags, "-run="+shellQuote(anchorTestPattern(f.TestName)))
	} else if opts.RunPattern != "" {
		goTestFlags = append(goTestFlags, "-run="+shellQuote(opts.RunPattern))
	}
	if opts.SkipPattern != "" && f.TestName == "" {
		goTestFlags = append(goTestFlags, "-skip="+shellQuote(opts.SkipPattern))
	}
	goTestFlags = append(goTestFlags, shellQuote(f.Package))

	var cmdParts []string
	cmdParts = append(cmdParts, envParts...)
	if opts.Inject != "" {
		cmdParts = append(cmdParts, "homun", "test", "-inject="+shellQuote(opts.Inject))
		if len(resolvedInjectPkgs) > 0 {
			cmdParts = append(cmdParts, "-inject-pkg="+shellQuote(strings.Join(resolvedInjectPkgs, ",")))
		}
		if opts.InjectDeps {
			cmdParts = append(cmdParts, "-inject-deps")
		}
		if !hasToken && opts.Cover {
			cmdParts = append(cmdParts, "-inject-cover")
		}
		if opts.InjectGranularity != "" {
			cmdParts = append(cmdParts, "-inject-granularity="+shellQuote(opts.InjectGranularity))
		}
		cmdParts = append(cmdParts, "--")
		cmdParts = append(cmdParts, goTestFlags...)
	} else {
		cmdParts = append(cmdParts, "go", "test")
		cmdParts = append(cmdParts, goTestFlags...)
	}
	return strings.Join(cmdParts, " ")
}

func anchorTestPattern(testName string) string {
	parts := strings.Split(testName, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

// WriteArtifacts atomically writes findings/*, report.json, and report.md under outDir.
func WriteArtifacts(outDir string, rep *Report, opts Options, resolvedInjectPkgs []string, maxDraws string) error {
	if outDir == "" {
		return nil
	}
	if lfi, err := os.Lstat(outDir); err == nil {
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return fmt.Errorf("refusing symlink or non-directory -out path %s", outDir)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return fmt.Errorf("create -out dir %s: %w", outDir, err)
		}
	} else {
		return err
	}

	findingsDir := filepath.Join(outDir, "findings")
	if len(rep.Findings) > 0 {
		if lfi, err := os.Lstat(findingsDir); err == nil {
			if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
				return fmt.Errorf("refusing symlink or non-directory findings dir %s", findingsDir)
			}
		} else if os.IsNotExist(err) {
			if err := os.MkdirAll(findingsDir, 0o755); err != nil {
				return fmt.Errorf("create findings dir: %w", err)
			}
		} else {
			return err
		}
	}

	for _, f := range rep.Findings {
		if f.ValidToken && f.ReplayToken != "" {
			relReplay := filepath.ToSlash(filepath.Join("findings", f.ID+".replay"))
			dstReplay := filepath.Join(outDir, "findings", f.ID+".replay")
			if err := writeAtomicBytes(dstReplay, []byte(f.ReplayToken+"\n"), 0o644); err != nil {
				return fmt.Errorf("write replay artifact %s: %w", dstReplay, err)
			}
			f.ReplayFile = relReplay
		}
		if f.StagedTracePath != "" {
			data, err := os.ReadFile(f.StagedTracePath)
			if err == nil && len(data) > 0 {
				relTrace := filepath.ToSlash(filepath.Join("findings", f.ID+".trace.json"))
				dstTrace := filepath.Join(outDir, "findings", f.ID+".trace.json")
				if err := writeAtomicBytes(dstTrace, data, 0o644); err != nil {
					return fmt.Errorf("write trace artifact %s: %w", dstTrace, err)
				}
				f.TraceJSONFile = relTrace
				f.InspectCmd = "homun ui " + shellQuote(filepath.Join(outDir, "findings", f.ID+".trace.json"))
			}
		}
		// Refresh ReproduceCmd now that ReplayFile is populated (needed for >2 KiB tokens).
		f.ReproduceCmd = FormatReproduceCmd(f, opts, resolvedInjectPkgs, maxDraws)
	}

	rawJSON, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report.json: %w", err)
	}
	rawJSON = append(rawJSON, '\n')
	if err := writeAtomicBytes(filepath.Join(outDir, "report.json"), rawJSON, 0o644); err != nil {
		return fmt.Errorf("write report.json: %w", err)
	}

	md := RenderMarkdown(rep, true)
	if err := writeAtomicBytes(filepath.Join(outDir, "report.md"), []byte(md), 0o644); err != nil {
		return fmt.Errorf("write report.md: %w", err)
	}
	return nil
}

// RenderMarkdown renders an HTML/Markdown-safe summary suitable for report.md and $GITHUB_STEP_SUMMARY.
func RenderMarkdown(rep *Report, hasOutDir bool) string {
	var b strings.Builder
	status := "PASS"
	if rep.UniqueFindings > 0 {
		status = fmt.Sprintf("FAIL (%d unique finding(s))", rep.UniqueFindings)
	} else if rep.Interrupted {
		status = "INTERRUPTED (0 findings)"
	}

	fmt.Fprintf(&b, "# homun explore Report — %s\n\n", status)
	b.WriteString("| Metric | Value |\n|---|---|\n")
	fmt.Fprintf(&b, "| Mode | `%s` (cover=%t) |\n", escapeMDCell(rep.Mode), rep.CoverEnabled)
	if rep.Parallel > 1 {
		fmt.Fprintf(&b, "| Parallel | `%d` packages/round |\n", rep.Parallel)
	}
	fmt.Fprintf(&b, "| Master Seed | `%d` (`%s`) |\n", rep.MasterSeed, rep.MasterSeedHex)
	fmt.Fprintf(&b, "| Stop Reason | `%s` (interrupted=%t) |\n", escapeMDCell(rep.StopReason), rep.Interrupted)
	fmt.Fprintf(&b, "| Rounds / Runs | `%d` rounds / `%d` package runs |\n", rep.RoundsCompleted, rep.TotalRuns)
	fmt.Fprintf(&b, "| Checks / Discards | `%d` checks / `%d` discards |\n", rep.TotalChecks, rep.TotalDiscards)
	fmt.Fprintf(&b, "| Duration | `%dms` |\n", rep.DurationMS)
	fmt.Fprintf(&b, "| Findings | `%d` unique (`%d` new, `%d` known, `%d` total hits) |\n",
		rep.UniqueFindings, rep.NewFindings, rep.KnownFindings, rep.TotalOccurrences)
	if rep.Baseline != nil {
		fmt.Fprintf(&b, "| Baseline Diff | `+%d` new, `%d` existing, `%d` resolved (`%s`) |\n",
			rep.Baseline.NewFindings, rep.Baseline.ExistingFindings, rep.Baseline.ResolvedFindings, escapeMDCell(rep.Baseline.Path))
	}
	if rep.Frontier != nil {
		fmt.Fprintf(&b, "| Frontier Corpus | `%d` -> `%d` (`+%d`, `%s`) |\n",
			rep.Frontier.InitialSeeds, rep.Frontier.FinalSeeds, rep.Frontier.AddedSeeds, escapeMDCell(rep.Frontier.Dir))
	}
	if rep.Coverage != nil {
		fmt.Fprintf(&b, "| Coverage Telemetry | `hits=+%d`, `edges=+%d`, `buckets=+%d`, `cmp=+%d`, `novelty=+%d`, `peak_corpus=%d` |\n",
			rep.Coverage.CovHits, rep.Coverage.CovEdges, rep.Coverage.CovBuckets,
			rep.Coverage.CmpProgress, rep.Coverage.NoveltyHits, rep.Coverage.PeakCorpusSize)
		if len(rep.Coverage.StrategyStats) > 0 {
			var parts []string
			for _, st := range rep.Coverage.StrategyStats {
				parts = append(parts, fmt.Sprintf("`%s`: %d rounds (reward=%.2f, findings=%d)",
					escapeMDCell(st.Mode), st.Rounds, st.TotalReward, st.Findings))
			}
			fmt.Fprintf(&b, "| Adaptive Scheduler | %s |\n", strings.Join(parts, ", "))
		}
	}
	if rep.Inject != nil {
		fmt.Fprintf(&b, "| Inject | `%s` (granularity=`%s`, deps=%t) |\n",
			escapeMDCell(strings.Join(rep.Inject.Targets, ",")),
			escapeMDCell(rep.Inject.Granularity),
			rep.Inject.Deps)
	}
	b.WriteString("\n")

	if rep.FindingsTruncated {
		b.WriteString("> **Warning**: Findings were capped by `-max-findings`; additional distinct failures may exist.\n\n")
	}

	if len(rep.Warnings) > 0 {
		b.WriteString("## Warnings\n\n")
		for _, w := range rep.Warnings {
			fmt.Fprintf(&b, "- %s\n", escapeMDText(w))
		}
		b.WriteString("\n")
	}

	if len(rep.Findings) == 0 {
		b.WriteString("No failures discovered.\n")
		if rep.Baseline != nil && len(rep.Baseline.Resolved) > 0 {
			writeResolvedBaselineMD(&b, rep.Baseline.Resolved)
		}
		return b.String()
	}

	b.WriteString("## Unique Findings\n\n")
	b.WriteString("| # | Package | Property | Signature | Kind | Choices | Hits | Status |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	for i, f := range rep.Findings {
		choices := "-"
		if f.ValidToken {
			choices = strconv.Itoa(f.MinChoices)
		}
		var flags []string
		if f.Known {
			flags = append(flags, "known")
		} else {
			flags = append(flags, "new")
		}
		if f.BaselineStatus != "" {
			flags = append(flags, "baseline:"+f.BaselineStatus)
		}
		if f.Verified {
			flags = append(flags, "verified")
		}
		if f.Flaky {
			flags = append(flags, "flaky")
		}
		if f.AlsoFound {
			flags = append(flags, "also-found")
		}
		fmt.Fprintf(&b, "| %d | `%s` | `%s` | `%s` | `%s` | %s | %d | %s |\n",
			i+1,
			escapeMDCell(f.Package),
			escapeMDCell(f.PropID),
			escapeMDCell(f.FailureSig),
			escapeMDCell(f.Kind),
			choices,
			f.Occurrences,
			strings.Join(flags, ", "),
		)
	}
	b.WriteString("\n")

	for i, f := range rep.Findings {
		title := fmt.Sprintf("%d. %s — %s (%s)", i+1, f.PropID, f.FailureSig, f.Package)
		fmt.Fprintf(&b, "<details>\n<summary>%s</summary>\n\n", escapeMDText(title))
		if f.Summary != "" {
			fmt.Fprintf(&b, "- **Summary**: %s\n", escapeMDText(f.Summary))
		}
		fmt.Fprintf(&b, "- **Best Discovery**: round `%d`, mode `%s`, seed `%d` (`%s`), occurrences `%d`\n",
			f.BestRound, escapeMDCell(f.BestMode), f.BestSeed, f.BestSeedHex, f.Occurrences)
		if hasOutDir && f.ReplayFile != "" {
			fmt.Fprintf(&b, "- **Replay File**: `%s`\n", escapeMDCell(f.ReplayFile))
		}
		if hasOutDir && f.TraceJSONFile != "" {
			fmt.Fprintf(&b, "- **Trace JSON**: `%s`\n", escapeMDCell(f.TraceJSONFile))
		}
		if f.CorpusSavedFile != "" {
			fmt.Fprintf(&b, "- **Promoted Corpus**: `%s`\n", escapeMDCell(f.CorpusSavedFile))
		}
		if f.ValidToken && f.ReplayToken != "" && len(f.ReplayToken) > maxInlineReplayChars {
			fmt.Fprintf(&b, "- **Replay Token**: omitted inline (%d bytes; see replay file)\n", len(f.ReplayToken))
		}
		cmdBlock := f.ReproduceCmd
		if f.InspectCmd != "" {
			cmdBlock += "\n" + f.InspectCmd
		}
		fence := markdownCodeFence(cmdBlock)
		b.WriteString("\n" + fence + "sh\n")
		b.WriteString(cmdBlock)
		b.WriteString("\n" + fence + "\n\n</details>\n\n")
	}

	if rep.Baseline != nil && len(rep.Baseline.Resolved) > 0 {
		writeResolvedBaselineMD(&b, rep.Baseline.Resolved)
	}

	return b.String()
}

func writeResolvedBaselineMD(b *strings.Builder, resolved []BaselineFindingRef) {
	b.WriteString("\n## Resolved Since Baseline\n\n")
	b.WriteString("| # | Package | Property | Signature | Kind |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for i, r := range resolved {
		fmt.Fprintf(b, "| %d | `%s` | `%s` | `%s` | `%s` |\n",
			i+1, escapeMDCell(r.Package), escapeMDCell(r.PropID), escapeMDCell(r.FailureSig), escapeMDCell(r.Kind))
	}
	b.WriteString("\n")
}

// WriteSummary writes or appends the Markdown report to the requested summary target.
func WriteSummary(target, md string, stderr io.Writer) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	if strings.EqualFold(target, "github") {
		ghPath := strings.TrimSpace(os.Getenv("GITHUB_STEP_SUMMARY"))
		if ghPath == "" {
			if stderr != nil {
				fmt.Fprintln(stderr, "homun explore: warning: -summary=github requested but GITHUB_STEP_SUMMARY is unset; skipping")
			}
			return nil
		}
		f, err := os.OpenFile(ghPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("open GITHUB_STEP_SUMMARY %s: %w", ghPath, err)
		}
		defer f.Close()
		if _, err := f.WriteString("\n" + md); err != nil {
			return fmt.Errorf("append GITHUB_STEP_SUMMARY: %w", err)
		}
		return nil
	}
	if err := writeAtomicBytes(target, []byte(md), 0o644); err != nil {
		return fmt.Errorf("write summary %s: %w", target, err)
	}
	return nil
}

// FormatConsoleSummary formats a concise, copy-pasteable terminal report (works even without -out).
func FormatConsoleSummary(rep *Report, outDir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "homun explore: %s (rounds=%d runs=%d checks=%d seed=%d duration=%dms findings=%d new=%d known=%d)\n",
		rep.StopReason, rep.RoundsCompleted, rep.TotalRuns, rep.TotalChecks, rep.MasterSeed, rep.DurationMS,
		rep.UniqueFindings, rep.NewFindings, rep.KnownFindings)
	if outDir != "" {
		fmt.Fprintf(&b, "  artifacts: %s\n", outDir)
	}
	if rep.Baseline != nil {
		fmt.Fprintf(&b, "  baseline: +%d new, %d existing, %d resolved (%s)\n",
			rep.Baseline.NewFindings, rep.Baseline.ExistingFindings, rep.Baseline.ResolvedFindings, stripANSI(rep.Baseline.Path))
	}
	if rep.Frontier != nil {
		fmt.Fprintf(&b, "  frontier: %d -> %d (+%d) (%s)\n",
			rep.Frontier.InitialSeeds, rep.Frontier.FinalSeeds, rep.Frontier.AddedSeeds, stripANSI(rep.Frontier.Dir))
	}
	if rep.Coverage != nil {
		fmt.Fprintf(&b, "  coverage: hits=+%d edges=+%d buckets=+%d cmp=+%d novelty=+%d peak_corpus=%d\n",
			rep.Coverage.CovHits, rep.Coverage.CovEdges, rep.Coverage.CovBuckets,
			rep.Coverage.CmpProgress, rep.Coverage.NoveltyHits, rep.Coverage.PeakCorpusSize)
		if len(rep.Coverage.StrategyStats) > 0 {
			var parts []string
			for _, st := range rep.Coverage.StrategyStats {
				parts = append(parts, fmt.Sprintf("%s=%dr(%.2f)", st.Mode, st.Rounds, st.TotalReward))
			}
			fmt.Fprintf(&b, "  adaptive: %s\n", strings.Join(parts, " "))
		}
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(&b, "  warning: %s\n", stripANSI(w))
	}
	for i, f := range rep.Findings {
		tag := "new"
		if f.Known {
			tag = "known"
		}
		if f.BaselineStatus != "" {
			tag += ",baseline:" + f.BaselineStatus
		}
		if f.Verified {
			tag += ",verified"
		}
		if f.Flaky {
			tag += ",flaky"
		}
		if f.AlsoFound {
			tag += ",also-found"
		}
		fmt.Fprintf(&b, "\n[%d] %s %s (%s) [%s, hits=%d]\n", i+1, stripANSI(f.Package), stripANSI(f.PropID), stripANSI(f.FailureSig), tag, f.Occurrences)
		if f.Summary != "" {
			fmt.Fprintf(&b, "  summary:   %s\n", stripANSI(f.Summary))
		}
		if f.CorpusSavedFile != "" {
			fmt.Fprintf(&b, "  corpus:    %s\n", stripANSI(f.CorpusSavedFile))
		}
		fmt.Fprintf(&b, "  reproduce: %s\n", stripANSI(f.ReproduceCmd))
		if f.InspectCmd != "" {
			fmt.Fprintf(&b, "  inspect:   %s\n", stripANSI(f.InspectCmd))
		}
	}
	return b.String()
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@' || c == ',' || c == '=' || c == '+' {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func markdownCodeFence(body string) string {
	maxRun := 0
	cur := 0
	for i := 0; i < len(body); i++ {
		if body[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	return strings.Repeat("`", max(3, maxRun+1))
}

func escapeMDText(s string) string {
	s = stripANSI(s)
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"!", "&#33;",
		"[", "&#91;",
		"]", "&#93;",
		`\`, `\\`,
		"`", "'",
		"\r", " ",
		"\n", " ",
	)
	return r.Replace(s)
}

func escapeMDCell(s string) string {
	s = stripANSI(s)
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"!", "&#33;",
		"[", "&#91;",
		"]", "&#93;",
		`\`, `\\`,
		"|", `\|`,
		"`", "'",
		"\r", " ",
		"\n", " ",
	)
	return r.Replace(s)
}
