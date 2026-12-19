package main

import (
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/homun"
	"pgregory.net/rapid"
)

// Options are the knobs shared by both libraries for one trial.
type Options struct {
	Checks          int // passing inputs to try before giving up on finding a failure
	HomunMaxShrinks int // homun.WithMaxShrinks; 0 keeps the library default
}

// Trial is the outcome of one property run (search + shrink) under one seed.
type Trial struct {
	Seed        uint64        `json:"seed"`
	Found       bool          `json:"found"`
	Cex         string        `json:"cex,omitempty"`
	Optimal     bool          `json:"optimal"`
	Evals       int           `json:"evals"`        // total property evaluations
	ShrinkEvals int           `json:"shrink_evals"` // evaluations after the first failure
	Duration    time.Duration `json:"duration_ns"`
	Note        string        `json:"note,omitempty"`
}

// cexMarker tags the log line that carries the counterexample. Both libraries keep the
// logs of the final (shrunk) failing run, so the last tagged line is the shrunk result.
const cexMarker = "shrinkbench-cex\t"

func cexLine[T any](p Prop[T], x T) string {
	return fmt.Sprintf("%s%t\t%s", cexMarker, p.Optimal(x), p.Show(x))
}

func parseCex(lines []string) (cex string, optimal, ok bool) {
	for _, line := range slices.Backward(lines) {
		rest, found := strings.CutPrefix(strings.TrimRight(line, "\n"), cexMarker)
		if !found {
			continue
		}
		opt, show, _ := strings.Cut(rest, "\t")
		return show, opt == "true", true
	}
	return "", false, false
}

// counter tracks property evaluations, splitting off those made after the first failure.
type counter struct {
	evals, shrinkEvals int
	failed             bool
}

func (c *counter) enter() {
	c.evals++
	if c.failed {
		c.shrinkEvals++
	}
}

// ---------------------------------------------------------------------------
// homun

func runHomun[T any](name string, g homun.Gen[T], p Prop[T], seed uint64, o Options) Trial {
	var c counter
	start := time.Now()
	res := homun.Run("shrinkbench/"+name, func(t *homun.T) {
		c.enter()
		x := t.Draw("x", g)
		if p.Pre != nil {
			t.Assume(p.Pre(x))
		}
		if !p.Holds(x) {
			c.failed = true
			t.Logf("%s", cexLine(p, x))
			t.FailNow()
		}
	}, homunOptions(seed, o)...)
	tr := Trial{Seed: seed, Evals: c.evals, ShrinkEvals: c.shrinkEvals, Duration: time.Since(start)}
	if res.Passed {
		tr.Note = "no failure found"
		return tr
	}
	cex, opt, ok := parseCex(res.Logs)
	if !ok {
		tr.Note = firstLine(res.FailureReport)
		return tr
	}
	tr.Found, tr.Cex, tr.Optimal = true, cex, opt
	return tr
}

func homunOptions(seed uint64, o Options) []homun.Option {
	opts := []homun.Option{homun.WithSeed(seed), homun.WithChecks(o.Checks)}
	if o.HomunMaxShrinks > 0 {
		opts = append(opts, homun.WithMaxShrinks(o.HomunMaxShrinks))
	}
	return opts
}

// ---------------------------------------------------------------------------
// rapid

// rapid reads its seed and check count from package-level flags, so trials must run
// sequentially. setRapidFlag panics on unknown flags to surface rapid API drift loudly.
func setRapidFlag(name, value string) {
	if err := flag.Set(name, value); err != nil {
		panic(fmt.Sprintf("rapid flag %s: %v", name, err))
	}
}

func runRapid[T any](name string, g *rapid.Generator[T], p Prop[T], seed uint64, o Options) Trial {
	setRapidFlag("rapid.seed", strconv.FormatUint(seed, 10))
	setRapidFlag("rapid.checks", strconv.Itoa(o.Checks))
	setRapidFlag("rapid.nofailfile", "true")

	var c counter
	tb := &recordingTB{name: "shrinkbench/" + name}
	start := time.Now()
	tb.run(func() {
		rapid.Check(tb, func(t *rapid.T) {
			c.enter()
			x := g.Draw(t, "x")
			if p.Pre != nil && !p.Pre(x) {
				t.SkipNow()
			}
			if !p.Holds(x) {
				c.failed = true
				t.Logf("%s", cexLine(p, x))
				t.FailNow()
			}
		})
	})
	tr := Trial{Seed: seed, Evals: c.evals, ShrinkEvals: c.shrinkEvals, Duration: time.Since(start)}
	if !tb.failed {
		tr.Note = "no failure found"
		return tr
	}
	cex, opt, ok := parseCex(tb.logs)
	if !ok {
		tr.Note = firstLine(strings.Join(tb.errors, "\n"))
		return tr
	}
	tr.Found, tr.Cex, tr.Optimal = true, cex, opt
	return tr
}

// recordingTB is an in-process rapid.TB that records logs and failures instead of
// reporting them to a *testing.T.
type recordingTB struct {
	name   string
	logs   []string
	errors []string
	failed bool
}

type failNowSignal struct{}

func (r *recordingTB) run(fn func()) {
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(failNowSignal); !ok {
				panic(v)
			}
		}
	}()
	fn()
}

func (r *recordingTB) Helper()      {}
func (r *recordingTB) Name() string { return r.name }
func (r *recordingTB) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}
func (r *recordingTB) Log(args ...any)                   { r.logs = append(r.logs, fmt.Sprint(args...)) }
func (r *recordingTB) Skipf(format string, args ...any)  { r.SkipNow() }
func (r *recordingTB) Skip(args ...any)                  { r.SkipNow() }
func (r *recordingTB) SkipNow()                          { panic(failNowSignal{}) }
func (r *recordingTB) Errorf(format string, args ...any) { r.fail(fmt.Sprintf(format, args...)) }
func (r *recordingTB) Error(args ...any)                 { r.fail(fmt.Sprint(args...)) }
func (r *recordingTB) Fatalf(format string, args ...any) { r.Errorf(format, args...); r.FailNow() }
func (r *recordingTB) Fatal(args ...any)                 { r.Error(args...); r.FailNow() }
func (r *recordingTB) FailNow()                          { r.failed = true; panic(failNowSignal{}) }
func (r *recordingTB) Fail()                             { r.failed = true }
func (r *recordingTB) Failed() bool                      { return r.failed }

func (r *recordingTB) fail(msg string) {
	r.failed = true
	r.errors = append(r.errors, msg)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}
