package explore

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
)

const (
	maxTestOutputTailBytes = 16 * 1024
	maxTrackedTests        = 50_000
	maxTrackedRunningTests = 4096
)

type test2jsonEvent struct {
	Action     string  `json:"Action"`
	Package    string  `json:"Package"`
	Test       string  `json:"Test"`
	Elapsed    float64 `json:"Elapsed"`
	Output     string  `json:"Output"`
	OutputType string  `json:"OutputType"`
}

type testState struct {
	Name          string
	Started       bool
	Passed        bool
	Failed        bool
	Skipped       bool
	Elapsed       float64
	HasRace       bool
	RaceFrames    []string
	HasPanic      bool
	PanicLine     string
	PanicFrame    string
	HasOwnError   bool
	FirstFailLoc  string
	FirstFailLine string
	OutputTail    []byte
	OutputTrunc   bool

	// Streaming helper state
	capturingRace  bool
	capturingPanic bool
	hasErrorLoc    bool
}

type pkgRunSummary struct {
	Tests        map[string]*testState
	PkgPassed    bool
	PkgFailed    bool
	HasTimeout   bool
	TimeoutLine  string
	RunningTests []string
	HasRace      bool
	HasPanic     bool
	PanicLine    string
	PanicFrame   string
	PkgTail      []byte

	inRunningTests bool
	capturingPanic bool
}

var (
	reTestFileLine = regexp.MustCompile(`^\s*([A-Za-z0-9_.-]+\.go:\d+):\s*(.*)$`)
	reStackFrame   = regexp.MustCompile(`^\s*([^\s]+\.go:\d+)`)
	reHexAddr      = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	reGoroutineID  = regexp.MustCompile(`goroutine \d+`)
	reRunningTest  = regexp.MustCompile(`^\s*(\S+)\s+\([^)]+\)\s*$`)
)

func parseTest2JSONStream(r io.Reader) *pkgRunSummary {
	sum := &pkgRunSummary{
		Tests: make(map[string]*testState),
	}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readLineBounded(br, maxEventLineBytes)
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if strings.HasPrefix(trimmed, "{") {
				var ev test2jsonEvent
				if jErr := json.Unmarshal([]byte(trimmed), &ev); jErr == nil {
					sum.apply(ev)
				}
			}
		}
		if err != nil {
			break
		}
	}
	return sum
}

func (s *pkgRunSummary) getTest(name string) *testState {
	ts, ok := s.Tests[name]
	if !ok {
		if len(s.Tests) >= maxTrackedTests {
			return nil
		}
		ts = &testState{Name: name}
		s.Tests[name] = ts
	}
	return ts
}

func (s *pkgRunSummary) apply(ev test2jsonEvent) {
	if ev.Test == "" {
		switch ev.Action {
		case "pass":
			s.PkgPassed = true
		case "fail":
			s.PkgFailed = true
		case "output":
			s.scanPkgOutput(ev.Output)
			appendTail(&s.PkgTail, nil, ev.Output)
		}
		return
	}

	ts := s.getTest(ev.Test)
	if ts == nil {
		return
	}
	switch ev.Action {
	case "run":
		ts.Started = true
	case "pass":
		ts.Passed = true
		ts.Elapsed = ev.Elapsed
	case "fail":
		ts.Failed = true
		ts.Elapsed = ev.Elapsed
	case "skip":
		ts.Skipped = true
		ts.Elapsed = ev.Elapsed
	case "output":
		s.scanTestOutput(ts, ev.Output, ev.OutputType)
		appendTail(&ts.OutputTail, &ts.OutputTrunc, ev.Output)
	}
}

func (s *pkgRunSummary) scanPkgOutput(raw string) {
	raw = strings.TrimSuffix(raw, "\n")
	for line := range strings.SplitSeq(raw, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			if s.inRunningTests {
				s.inRunningTests = false
			}
			continue
		}
		if strings.Contains(trim, "test timed out after") {
			s.HasTimeout = true
			if s.TimeoutLine == "" {
				s.TimeoutLine = trim
			}
			continue
		}
		if strings.HasPrefix(trim, "running tests:") {
			s.inRunningTests = true
			continue
		}
		if s.inRunningTests {
			if m := reRunningTest.FindStringSubmatch(trim); len(m) == 2 {
				if len(s.RunningTests) < maxTrackedRunningTests {
					s.RunningTests = append(s.RunningTests, m[1])
				}
				continue
			}
			s.inRunningTests = false
		}
		if strings.Contains(trim, "WARNING: DATA RACE") {
			s.HasRace = true
		}
		if strings.HasPrefix(trim, "panic:") || strings.HasPrefix(trim, "fatal error:") {
			s.HasPanic = true
			if s.PanicLine == "" {
				s.PanicLine = normalizeCrashLine(trim)
			}
			s.capturingPanic = true
			continue
		}
		if s.capturingPanic && s.PanicFrame == "" {
			if f := extractUserFrame(trim); f != "" {
				s.PanicFrame = f
				s.capturingPanic = false
			}
		}
	}
}

func (s *pkgRunSummary) scanTestOutput(ts *testState, raw, outputType string) {
	isErrorOutput := outputType == "error"
	raw = strings.TrimSuffix(raw, "\n")
	for line := range strings.SplitSeq(raw, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if strings.Contains(trim, "test timed out after") {
			s.HasTimeout = true
			if s.TimeoutLine == "" {
				s.TimeoutLine = trim
			}
			continue
		}
		if strings.HasPrefix(trim, "running tests:") {
			s.inRunningTests = true
			continue
		}
		if s.inRunningTests {
			if m := reRunningTest.FindStringSubmatch(trim); len(m) == 2 {
				if len(s.RunningTests) < maxTrackedRunningTests {
					s.RunningTests = append(s.RunningTests, m[1])
				}
				continue
			}
			s.inRunningTests = false
		}
		if strings.Contains(trim, "WARNING: DATA RACE") {
			ts.HasRace = true
			s.HasRace = true
			ts.capturingRace = true
			continue
		}
		if ts.capturingRace && len(ts.RaceFrames) < 2 {
			if f := extractUserFrame(trim); f != "" && !slices.Contains(ts.RaceFrames, f) {
				ts.RaceFrames = append(ts.RaceFrames, f)
			}
		}
		if strings.HasPrefix(trim, "panic:") || strings.HasPrefix(trim, "fatal error:") {
			ts.HasPanic = true
			s.HasPanic = true
			if ts.PanicLine == "" {
				ts.PanicLine = normalizeCrashLine(trim)
			}
			if s.PanicLine == "" {
				s.PanicLine = ts.PanicLine
			}
			ts.capturingPanic = true
			continue
		}
		if ts.capturingPanic && ts.PanicFrame == "" {
			if f := extractUserFrame(trim); f != "" {
				ts.PanicFrame = f
				if s.PanicFrame == "" {
					s.PanicFrame = f
				}
				ts.capturingPanic = false
			}
		}
		if m := reTestFileLine.FindStringSubmatch(trim); len(m) == 3 {
			if !strings.HasPrefix(m[2], "homun:") {
				if isErrorOutput {
					ts.HasOwnError = true
					if !ts.hasErrorLoc {
						ts.FirstFailLoc = m[1]
						ts.FirstFailLine = m[2]
						ts.hasErrorLoc = true
					}
				} else if ts.FirstFailLoc == "" && !ts.hasErrorLoc {
					ts.FirstFailLoc = m[1]
					ts.FirstFailLine = m[2]
				}
			}
		} else if isErrorOutput && !strings.HasPrefix(trim, "homun:") {
			ts.HasOwnError = true
			if !ts.hasErrorLoc && ts.FirstFailLine == "" {
				ts.FirstFailLine = trim
			}
		}
	}
}

func (s *pkgRunSummary) totalTestsStarted() int {
	n := 0
	for _, ts := range s.Tests {
		if ts.Started {
			n++
		}
	}
	return n
}

// failedLeafTests returns deterministically sorted failed tests that do not have a failed subtest,
// PLUS any failed parent test that emitted its own independent error/race/panic.
func (s *pkgRunSummary) failedLeafTests() []*testState {
	var failedNames []string
	for name, ts := range s.Tests {
		if ts.Failed {
			failedNames = append(failedNames, name)
		}
	}
	slices.Sort(failedNames)

	var leaves []*testState
	for _, name := range failedNames {
		ts := s.Tests[name]
		prefix := name + "/"
		hasFailedChild := false
		for _, other := range failedNames {
			if strings.HasPrefix(other, prefix) {
				hasFailedChild = true
				break
			}
		}
		if !hasFailedChild || ts.HasOwnError || ts.HasRace || ts.HasPanic {
			leaves = append(leaves, ts)
		}
	}
	return leaves
}

func extractUserFrame(line string) string {
	m := reStackFrame.FindStringSubmatch(line)
	if len(m) != 2 {
		return ""
	}
	path := m[1]
	// Ignore Go stdlib runtime/testing frames.
	if strings.Contains(path, "/src/runtime/") || strings.Contains(path, "/src/testing/") ||
		strings.HasPrefix(path, "runtime/") || strings.HasPrefix(path, "testing/") {
		return ""
	}
	if idx := strings.LastIndexAny(path, "/\\"); idx >= 0 {
		path = path[idx+1:]
	}
	return path
}

func normalizeCrashLine(line string) string {
	s := strings.TrimSpace(line)
	s = reHexAddr.ReplaceAllString(s, "0x<addr>")
	s = reGoroutineID.ReplaceAllString(s, "goroutine <id>")
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

func appendTail(dst *[]byte, trunc *bool, chunk string) {
	if chunk == "" {
		return
	}
	*dst = append(*dst, chunk...)
	if len(*dst) > maxTestOutputTailBytes {
		*dst = (*dst)[len(*dst)-maxTestOutputTailBytes:]
		if trunc != nil {
			*trunc = true
		}
	}
}
