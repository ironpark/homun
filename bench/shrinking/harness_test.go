package main

import (
	"testing"
)

// Every challenge's documented optimum must satisfy its precondition, falsify the
// property and be judged optimal; otherwise the report would measure the wrong thing.
func TestChallengeDefinitions(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range Challenges() {
		if seen[c.Name] {
			t.Errorf("duplicate challenge %q", c.Name)
		}
		seen[c.Name] = true
		if err := c.SelfTest(); err != nil {
			t.Error(err)
		}
		for _, lib := range libraries {
			if c.Runners[lib] == nil {
				t.Errorf("%s: no %s runner", c.Name, lib)
			}
		}
	}
}

// Every runner must find, shrink and report a counterexample on a challenge that
// always fails quickly, proving the counterexample capture works for each library.
func TestRunnersCaptureCounterexample(t *testing.T) {
	for _, c := range Challenges() {
		if c.Name != "reverse" {
			continue
		}
		for _, lib := range libraries {
			tr := c.Runners[lib](1, Options{Checks: 1000})
			if !tr.Found || tr.Cex == "" {
				t.Fatalf("%s/%s: no counterexample captured: %+v", c.Name, lib, tr)
			}
			if tr.Evals == 0 || tr.ShrinkEvals == 0 {
				t.Errorf("%s/%s: evaluations not counted: %+v", c.Name, lib, tr)
			}
		}
	}
}

// Every challenge must run end to end in every library without panicking.
func TestAllChallengesRun(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every challenge")
	}
	for _, c := range append(Challenges(), QualityChallenges()...) {
		for _, lib := range libraries {
			t.Run(c.Name+"/"+lib, func(t *testing.T) {
				tr := c.Runners[lib](1, Options{Checks: 10000})
				if tr.Found && tr.Cex == "" {
					t.Errorf("found a failure but captured no counterexample: %+v", tr)
				}
			})
		}
	}
}

func TestParseCexTakesLastMarkedLine(t *testing.T) {
	cex, opt, ok := parseCex([]string{
		"[rapid] draw x: []int{5, 3}",
		cexMarker + "false\t[5 3]",
		"unrelated",
		cexMarker + "true\t[0 1]\n",
	})
	if !ok || cex != "[0 1]" || !opt {
		t.Fatalf("parseCex = %q, %v, %v", cex, opt, ok)
	}
	if _, _, ok := parseCex([]string{"nothing here"}); ok {
		t.Fatal("parseCex reported a counterexample without a marker")
	}
}
