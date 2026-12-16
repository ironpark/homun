// Command shrinking runs shrink-quality benchmarks against homun and rapid with
// identical generators, seeds and length bounds, and writes a Markdown report.
// Suites: the jlink/shrinking-challenge entries (-suite challenge, the default) and
// tests ported from Hypothesis's test_shrink_quality.py (-suite quality).
//
//	go run . -n 100 -out REPORT.md
//	go run . -suite quality -n 100 -out REPORT-quality.md
//	go run . -run 'bound5|calculator' -lib homun -n 20
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var libraries = []string{"homun", "rapid"}

// Result groups the trials for one (challenge, library) pair.
type Result struct {
	Challenge string  `json:"challenge"`
	Library   string  `json:"library"`
	Trials    []Trial `json:"trials"`
}

func main() {
	// rapid's Check calls testing.Short, which requires the testing flags to be registered.
	testing.Init()

	var (
		suite    = flag.String("suite", "challenge", "challenge (jlink/shrinking-challenge), quality (Hypothesis shrink-quality tests) or all")
		n        = flag.Int("n", 100, "trials (distinct seeds) per challenge and library")
		runRe    = flag.String("run", "", "regexp selecting challenges by name")
		libsFlag = flag.String("lib", strings.Join(libraries, ","), "comma-separated libraries to run")
		checks   = flag.Int("checks", 10000, "passing inputs tried before a trial gives up on finding a failure")
		hShrinks = flag.Int("homun-max-shrinks", 0, "homun shrink evaluation budget (0 = library default)")
		seed     = flag.Uint64("seed", 1, "seed of the first trial; trial i uses seed+i")
		top      = flag.Int("top", 5, "most common results listed per challenge and library")
		out      = flag.String("out", "", "write the Markdown report to this file instead of stdout")
		jsonOut  = flag.String("json", "", "also write raw per-trial results as JSON to this file")
		quiet    = flag.Bool("q", false, "suppress progress output on stderr")
	)
	flag.Parse()

	var all []Challenge
	switch *suite {
	case "challenge":
		all = Challenges()
	case "quality":
		all = QualityChallenges()
	case "all":
		all = append(Challenges(), QualityChallenges()...)
	default:
		fatalf("unknown -suite %q (want challenge, quality or all)", *suite)
	}

	var filter *regexp.Regexp
	if *runRe != "" {
		var err error
		if filter, err = regexp.Compile(*runRe); err != nil {
			fatalf("invalid -run: %v", err)
		}
	}
	libs := strings.Split(*libsFlag, ",")
	for _, l := range libs {
		if !slices.Contains(libraries, l) {
			fatalf("unknown library %q (want one of %s)", l, strings.Join(libraries, ", "))
		}
	}
	if *n <= 0 || *checks <= 0 {
		fatalf("-n and -checks must be positive")
	}

	opts := Options{Checks: *checks, HomunMaxShrinks: *hShrinks}
	var selected []Challenge
	var results []Result
	for _, c := range all {
		if filter != nil && !filter.MatchString(c.Name) {
			continue
		}
		selected = append(selected, c)
		for _, lib := range libs {
			r := Result{Challenge: c.Name, Library: lib}
			start := time.Now()
			for i := range *n {
				r.Trials = append(r.Trials, c.Runners[lib](*seed+uint64(i), opts))
			}
			if !*quiet {
				s := summarize(r.Trials)
				fmt.Fprintf(os.Stderr, "%-30s %-6s found %3d/%d  optimal %5.1f%%  distinct %3d  (%v)\n",
					c.Name, lib, s.found, len(r.Trials), s.optimalPct, s.distinct, time.Since(start).Round(time.Millisecond))
			}
			results = append(results, r)
		}
	}
	if len(selected) == 0 {
		fatalf("-run %q matched no challenge in suite %q", *runRe, *suite)
	}

	var w io.Writer = os.Stdout
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			fatalf("%v", err)
		}
		defer f.Close()
		w = f
	}
	writeReport(w, reportMeta{
		trials: *n, checks: *checks, homunMaxShrinks: *hShrinks, seed: *seed, top: *top, libs: libs,
	}, selected, results)

	if *jsonOut != "" {
		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			fatalf("%v", err)
		}
		if err := os.WriteFile(*jsonOut, data, 0o644); err != nil {
			fatalf("%v", err)
		}
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "shrinking: "+format+"\n", args...)
	os.Exit(2)
}
