package main

import (
	"cmp"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

type summary struct {
	found         int
	optimal       int
	optimalPct    float64 // of found trials
	distinct      int
	meanShrink    float64
	minShrink     int
	maxShrink     int
	medianTime    time.Duration
	maxTime       time.Duration
	totalTime     time.Duration
	topResults    []countedResult
	notes         map[string]int
	trialsTotal   int
	foundFraction float64
}

type countedResult struct {
	cex     string
	count   int
	optimal bool
}

func summarize(trials []Trial) summary {
	s := summary{trialsTotal: len(trials), notes: map[string]int{}}
	counts := map[string]*countedResult{}
	var shrinkEvals []int
	var times []time.Duration
	for _, t := range trials {
		times = append(times, t.Duration)
		s.totalTime += t.Duration
		if !t.Found {
			s.notes[t.Note]++
			continue
		}
		s.found++
		if t.Optimal {
			s.optimal++
		}
		shrinkEvals = append(shrinkEvals, t.ShrinkEvals)
		if cr, ok := counts[t.Cex]; ok {
			cr.count++
		} else {
			counts[t.Cex] = &countedResult{cex: t.Cex, count: 1, optimal: t.Optimal}
		}
	}
	s.distinct = len(counts)
	if len(trials) > 0 {
		s.foundFraction = float64(s.found) / float64(len(trials))
	}
	if s.found > 0 {
		s.optimalPct = 100 * float64(s.optimal) / float64(s.found)
		total := 0
		for _, e := range shrinkEvals {
			total += e
		}
		s.meanShrink = float64(total) / float64(len(shrinkEvals))
		s.minShrink, s.maxShrink = slices.Min(shrinkEvals), slices.Max(shrinkEvals)
	}
	if len(times) > 0 {
		slices.Sort(times)
		s.medianTime = times[len(times)/2]
		s.maxTime = times[len(times)-1]
	}
	for _, cr := range counts {
		s.topResults = append(s.topResults, *cr)
	}
	slices.SortFunc(s.topResults, func(a, b countedResult) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(len(a.cex), len(b.cex)), strings.Compare(a.cex, b.cex))
	})
	return s
}

type reportMeta struct {
	trials, checks, top int
	homunMaxShrinks     int
	seed                uint64
	libs                []string
}

func moduleVersion(path string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, d := range bi.Deps {
		if d.Path != path {
			continue
		}
		if d.Replace != nil {
			return "local checkout " + gitDescribe(d.Replace.Path)
		}
		return d.Version
	}
	return "unknown"
}

// gitDescribe identifies a replaced local module, flagging uncommitted changes so a
// report never silently mixes work-in-progress results with a release baseline.
func gitDescribe(dir string) string {
	out, err := exec.Command("git", "-C", dir, "describe", "--tags", "--match", "v*", "--always", "--dirty").Output()
	if err != nil {
		return "(" + dir + ", not a git checkout)"
	}
	return "`" + strings.TrimSpace(string(out)) + "`"
}

func writeReport(w io.Writer, m reportMeta, challenges []Challenge, results []Result) {
	byKey := map[string]summary{}
	for _, r := range results {
		byKey[r.Challenge+"/"+r.Library] = summarize(r.Trials)
	}

	suites := map[string]bool{}
	for _, c := range challenges {
		suites[c.Suite] = true
	}
	fmt.Fprintf(w, "# Shrink quality report\n\n")
	if suites["challenge"] {
		fmt.Fprintf(w, "- Challenges from [jlink/shrinking-challenge](https://github.com/jlink/shrinking-challenge).\n")
	}
	if suites["quality"] {
		fmt.Fprintf(w, "- Tests ported from Hypothesis's [test_shrink_quality.py](https://github.com/HypothesisWorks/hypothesis/blob/a9914c7/hypothesis/tests/quality/test_shrink_quality.py) (commit a9914c7). Each optimum is restated so that it does not depend on Hypothesis's own value ordering.\n")
	}
	fmt.Fprintf(w, "\nEvery library runs with identical generators, seeds and length bounds.\n\n")
	fmt.Fprintf(w, "| Setting | Value |\n|---|---|\n")
	fmt.Fprintf(w, "| Trials per challenge | %d (seeds %d..%d) |\n", m.trials, m.seed, m.seed+uint64(m.trials)-1)
	fmt.Fprintf(w, "| Checks per trial | %d |\n", m.checks)
	fmt.Fprintf(w, "| List length bound | %d |\n", maxLen)
	if m.homunMaxShrinks > 0 {
		fmt.Fprintf(w, "| homun shrink budget | %d evaluations |\n", m.homunMaxShrinks)
	} else {
		fmt.Fprintf(w, "| Shrink budgets | library defaults |\n")
	}
	for _, lib := range m.libs {
		path := map[string]string{"homun": "github.com/ironpark/homun", "rapid": "pgregory.net/rapid"}[lib]
		fmt.Fprintf(w, "| %s | %s |\n", lib, moduleVersion(path))
	}
	fmt.Fprintf(w, "| Go | %s %s/%s |\n\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)

	fmt.Fprintf(w, "**Optimal** is the share of found failures that shrank to the optimum given per challenge. ")
	fmt.Fprintf(w, "**Distinct** counts the different final counterexamples (1 means perfectly normalized). ")
	fmt.Fprintf(w, "**Shrink evals** are property evaluations after the first failure, including each library's final replay. ")
	fmt.Fprintf(w, "The better value of each metric is in bold; a parenthesised count means not every trial found a failure.\n\n")

	fmt.Fprintf(w, "## Summary\n")
	for _, suite := range []string{"challenge", "quality"} {
		var cs []Challenge
		for _, c := range challenges {
			if c.Suite == suite {
				cs = append(cs, c)
			}
		}
		if len(cs) == 0 {
			continue
		}
		if len(suites) > 1 {
			fmt.Fprintf(w, "\n### %s suite\n", suite)
		}
		writeOverall(w, m.libs, cs, byKey)
		writePerChallenge(w, m.libs, cs, byKey)
	}

	fmt.Fprintf(w, "\n## Details\n")
	for _, c := range challenges {
		fmt.Fprintf(w, "\n### %s\n\n%s.\n\nOptimum: %s.\n", c.Name, c.Desc, c.Optimum)
		for _, lib := range m.libs {
			s := byKey[c.Name+"/"+lib]
			fmt.Fprintf(w, "\n**%s**: found %d/%d, optimal %s, %d distinct, shrink evals %s (mean / max), time %s / %s (median / max).\n\n",
				lib, s.found, s.trialsTotal, pct(s), s.distinct, evals(s), round(s.medianTime), round(s.maxTime))
			for i, cr := range s.topResults {
				if i == m.top {
					fmt.Fprintf(w, "- … %d more\n", len(s.topResults)-m.top)
					break
				}
				mark := ""
				if cr.optimal {
					mark = " ✓"
				}
				fmt.Fprintf(w, "- `%s` (%.0f%%)%s\n", truncate(cr.cex, 200), 100*float64(cr.count)/float64(s.trialsTotal), mark)
			}
			for note, cnt := range s.notes {
				fmt.Fprintf(w, "- _%s_ (%d trials)\n", note, cnt)
			}
		}
	}
}

func pct(s summary) string {
	if s.found == 0 {
		return "–"
	}
	return fmt.Sprintf("%.0f%%", s.optimalPct)
}

func evals(s summary) string {
	if s.found == 0 {
		return "–"
	}
	return fmt.Sprintf("%.0f / %d", s.meanShrink, s.maxShrink)
}

func round(d time.Duration) string {
	switch {
	case d >= time.Second:
		return d.Round(10 * time.Millisecond).String()
	case d >= time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Microsecond).String()
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// metric is one comparable column of the summary tables.
type metric struct {
	title  string
	higher bool // true if a higher value is better
	value  func(s summary) (float64, bool)
	format func(s summary, v float64) string
}

var perChallengeMetrics = []metric{
	{"Optimal", true,
		// A trial set that found nothing ranks below any that found something.
		func(s summary) (float64, bool) {
			if s.found == 0 {
				return -1, s.trialsTotal > 0
			}
			return s.optimalPct, true
		},
		func(s summary, v float64) string {
			out := "–"
			if s.found > 0 {
				out = fmt.Sprintf("%.0f%%", v)
			}
			if s.found < s.trialsTotal {
				out += fmt.Sprintf(" (%d/%d found)", s.found, s.trialsTotal)
			}
			return out
		}},
	{"Distinct", false,
		func(s summary) (float64, bool) { return float64(s.distinct), s.found > 0 },
		func(_ summary, v float64) string { return fmt.Sprintf("%.0f", v) }},
	{"Shrink evals", false,
		func(s summary) (float64, bool) { return s.meanShrink, s.found > 0 },
		func(_ summary, v float64) string { return fmt.Sprintf("%.0f", v) }},
	{"Median time", false,
		func(s summary) (float64, bool) { return float64(s.medianTime), s.found > 0 },
		func(_ summary, v float64) string { return round(time.Duration(v)) }},
}

// writePerChallenge renders one row per challenge with each metric's libraries side by side.
func writePerChallenge(w io.Writer, libs []string, cs []Challenge, byKey map[string]summary) {
	fmt.Fprintf(w, "\n| Challenge |")
	for _, mt := range perChallengeMetrics {
		for _, lib := range libs {
			fmt.Fprintf(w, " %s<br>%s |", mt.title, lib)
		}
	}
	fmt.Fprintf(w, "\n|---|%s\n", strings.Repeat("---:|", len(perChallengeMetrics)*len(libs)))
	for _, c := range cs {
		fmt.Fprintf(w, "| %s |", c.Name)
		for _, mt := range perChallengeMetrics {
			ss := make([]summary, len(libs))
			for i, lib := range libs {
				ss[i] = byKey[c.Name+"/"+lib]
			}
			for _, cell := range compareCells(mt, ss) {
				fmt.Fprintf(w, " %s |", cell)
			}
		}
		fmt.Fprintf(w, "\n")
	}
}

// compareCells formats a metric across libraries, bolding the best value(s) when the
// libraries differ and every library has a value to compare.
func compareCells(mt metric, ss []summary) []string {
	vals := make([]float64, len(ss))
	oks := make([]bool, len(ss))
	comparable := len(ss) > 1
	for i, s := range ss {
		vals[i], oks[i] = mt.value(s)
		comparable = comparable && oks[i]
	}
	best := 0.0
	if comparable {
		best = vals[0]
		for _, v := range vals[1:] {
			if (mt.higher && v > best) || (!mt.higher && v < best) {
				best = v
			}
		}
		comparable = slices.ContainsFunc(vals, func(v float64) bool { return v != best })
	}
	cells := make([]string, len(ss))
	for i, s := range ss {
		switch {
		case !oks[i]:
			cells[i] = "–"
		case comparable && vals[i] == best:
			cells[i] = "**" + mt.format(s, vals[i]) + "**"
		default:
			cells[i] = mt.format(s, vals[i])
		}
	}
	return cells
}

// writeOverall renders suite-level totals with one column per library.
func writeOverall(w io.Writer, libs []string, cs []Challenge, byKey map[string]summary) {
	type agg struct {
		found, optimal, trials, perfect, normalized, challenges int
		evals                                                   float64
		dur                                                     time.Duration
	}
	aggs := make([]agg, len(libs))
	for i, lib := range libs {
		a := &aggs[i]
		for _, c := range cs {
			s := byKey[c.Name+"/"+lib]
			a.challenges++
			a.found += s.found
			a.optimal += s.optimal
			a.trials += s.trialsTotal
			a.evals += s.meanShrink * float64(s.found)
			a.dur += s.totalTime
			if s.found > 0 && s.optimal == s.trialsTotal {
				a.perfect++
			}
			if s.found == s.trialsTotal && s.distinct == 1 {
				a.normalized++
			}
		}
	}
	rows := []struct {
		title  string
		higher bool
		value  func(a agg) float64
		format func(a agg) string
	}{
		{"Optimal (all found failures)", true,
			func(a agg) float64 { return ratio(a.optimal, a.found) },
			func(a agg) string {
				return fmt.Sprintf("%.1f%% (%d/%d)", 100*ratio(a.optimal, a.found), a.optimal, a.found)
			}},
		{"Challenges always optimal", true,
			func(a agg) float64 { return float64(a.perfect) },
			func(a agg) string { return fmt.Sprintf("%d/%d", a.perfect, a.challenges) }},
		{"Challenges always the same result", true,
			func(a agg) float64 { return float64(a.normalized) },
			func(a agg) string { return fmt.Sprintf("%d/%d", a.normalized, a.challenges) }},
		{"Failures found", true,
			func(a agg) float64 { return float64(a.found) },
			func(a agg) string { return fmt.Sprintf("%d/%d", a.found, a.trials) }},
		{"Mean shrink evals per failure", false,
			func(a agg) float64 { return a.evals / float64(max(a.found, 1)) },
			func(a agg) string { return fmt.Sprintf("%.0f", a.evals/float64(max(a.found, 1))) }},
		{"Total time", false,
			func(a agg) float64 { return float64(a.dur) },
			func(a agg) string { return round(a.dur) }},
	}
	fmt.Fprintf(w, "\n| Overall |")
	for _, lib := range libs {
		fmt.Fprintf(w, " %s |", lib)
	}
	fmt.Fprintf(w, "\n|---|%s\n", strings.Repeat("---:|", len(libs)))
	for _, r := range rows {
		fmt.Fprintf(w, "| %s |", r.title)
		best := r.value(aggs[0])
		allEqual := true
		for _, a := range aggs[1:] {
			v := r.value(a)
			if v != best {
				allEqual = false
			}
			if (r.higher && v > best) || (!r.higher && v < best) {
				best = v
			}
		}
		for _, a := range aggs {
			cell := r.format(a)
			if len(aggs) > 1 && !allEqual && r.value(a) == best {
				cell = "**" + cell + "**"
			}
			fmt.Fprintf(w, " %s |", cell)
		}
		fmt.Fprintf(w, "\n")
	}
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}
