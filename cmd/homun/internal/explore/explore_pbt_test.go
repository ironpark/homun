package explore

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExplore_PBT_ShortlexDedupOrderInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x12345678, 0x9abcdef0))

	traceDir := t.TempDir()
	traceFile := "sample.trace.json"
	if err := os.WriteFile(filepath.Join(traceDir, traceFile), []byte(`{"schema":"homun.trace.v1"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for trial := range 100 {
		propID := fmt.Sprintf("TestProp_%d", trial)
		n := 2 + rng.IntN(14)
		events := make([]runtimeEvent, n)
		expectAnyValid := false
		expectDup := false
		for i := range n {
			flaky := rng.IntN(5) == 0
			alsoFound := !flaky && rng.IntN(5) == 0
			tok := ""
			switch rng.IntN(5) {
			case 0:
				// Missing token -> ValidToken == false
				tok = ""
			case 1:
				// Mismatched PropHash -> ValidToken == false
				tok = makeTestV1Token("OtherProp", []uint64{0})
			default:
				length := rng.IntN(6)
				vals := make([]uint64, length)
				for j := range vals {
					vals[j] = uint64(rng.IntN(8))
				}
				tok = makeTestV1Token(propID, vals)
				expectAnyValid = true
			}
			tFile := ""
			if rng.IntN(3) == 0 {
				tFile = traceFile
			}
			dup := rng.IntN(8) == 0
			if dup {
				expectDup = true
			}
			events[i] = runtimeEvent{
				Kind:            "failure",
				PropID:          propID,
				TestName:        propID,
				FailureSig:      "id=bug",
				ReplayToken:     tok,
				Flaky:           flaky,
				AlsoFound:       alsoFound,
				DuplicatePropID: dup,
				TraceJSONFile:   tFile,
				Seed:            uint64(i + 1),
			}
		}

		markBefore := trial%4 == 0
		markAfter := trial%4 == 1
		if markBefore || markAfter {
			expectDup = true
		}

		// Insert events in original order vs shuffled order; the winning replay token,
		// tier, validity, trace presence, and DuplicatePropID propagation MUST match!
		storeA := newFindingStore(100, 1000, t.TempDir())
		if markBefore {
			storeA.MarkDuplicatePropID("example.com/p", propID)
		}
		for i, ev := range events {
			storeA.AddRuntimeEvent("example.com/p", i+1, ModeDefault, ev.Seed, ev, traceDir)
		}
		if markAfter {
			storeA.MarkDuplicatePropID("example.com/p", propID)
		}

		perm := rng.Perm(len(events))
		storeB := newFindingStore(100, 1000, t.TempDir())
		if markAfter {
			storeB.MarkDuplicatePropID("example.com/p", propID)
		}
		for i, idx := range perm {
			ev := events[idx]
			storeB.AddRuntimeEvent("example.com/p", i+1, ModeDefault, ev.Seed, ev, traceDir)
		}
		if markBefore {
			storeB.MarkDuplicatePropID("example.com/p", propID)
		}

		fa := storeA.SortedFindings()
		fb := storeB.SortedFindings()
		if len(fa) != 1 || len(fb) != 1 {
			t.Fatalf("trial %d: expected 1 deduped finding, got %d vs %d", trial, len(fa), len(fb))
		}
		a, b := fa[0], fb[0]
		if a.ReplayToken != b.ReplayToken || a.ValidToken != b.ValidToken ||
			a.Flaky != b.Flaky || a.AlsoFound != b.AlsoFound ||
			(a.StagedTracePath != "") != (b.StagedTracePath != "") {
			t.Fatalf("trial %d: order-dependent winner!\n  A: tok=%q valid=%v flaky=%v also=%v trace=%v\n  B: tok=%q valid=%v flaky=%v also=%v trace=%v",
				trial, a.ReplayToken, a.ValidToken, a.Flaky, a.AlsoFound, a.StagedTracePath != "",
				b.ReplayToken, b.ValidToken, b.Flaky, b.AlsoFound, b.StagedTracePath != "")
		}
		if a.Occurrences != n || b.Occurrences != n {
			t.Fatalf("trial %d: expected %d occurrences, got %d vs %d", trial, n, a.Occurrences, b.Occurrences)
		}
		if a.DuplicatePropID != expectDup || b.DuplicatePropID != expectDup {
			t.Fatalf("trial %d: DuplicatePropID mismatch: A=%v B=%v want=%v", trial, a.DuplicatePropID, b.DuplicatePropID, expectDup)
		}
		if !expectAnyValid && (a.ValidToken || b.ValidToken) {
			t.Fatalf("trial %d: unexpected ValidToken when no valid tokens were inserted", trial)
		}
	}

	// Deterministic tie-breaker: identical tier & shortlex token -> candidate WITH trace beats one WITHOUT, in both orders.
	tok := makeTestV1Token("TestTie", []uint64{1, 2})
	evNoTrace := runtimeEvent{Kind: "failure", PropID: "TestTie", TestName: "TestTie", FailureSig: "sig", ReplayToken: tok, Seed: 1}
	evWithTrace := runtimeEvent{Kind: "failure", PropID: "TestTie", TestName: "TestTie", FailureSig: "sig", ReplayToken: tok, TraceJSONFile: traceFile, Seed: 2}
	for _, order := range [][2]runtimeEvent{{evNoTrace, evWithTrace}, {evWithTrace, evNoTrace}} {
		st := newFindingStore(10, 1000, t.TempDir())
		st.AddRuntimeEvent("example.com/p", 1, ModeDefault, order[0].Seed, order[0], traceDir)
		st.AddRuntimeEvent("example.com/p", 2, ModeDefault, order[1].Seed, order[1], traceDir)
		got := st.SortedFindings()
		if len(got) != 1 || got[0].StagedTracePath == "" {
			t.Fatalf("expected trace tie-breaker to preserve staged trace regardless of order, got %+v", got)
		}
	}
}

func assertSafeMDCell(t *testing.T, raw, cell string) {
	t.Helper()
	if strings.ContainsAny(cell, "<>![]`\r\n\x1b") {
		t.Fatalf("escapeMDCell leaked unsafe char in %q (raw=%q)", cell, raw)
	}
	for i := 0; i < len(cell); i++ {
		if cell[i] == '|' {
			bs := 0
			for j := i - 1; j >= 0 && cell[j] == '\\'; j-- {
				bs++
			}
			if bs%2 == 0 {
				t.Fatalf("escapeMDCell left unescaped pipe at idx %d (preceded by %d backslashes) in %q (raw=%q)", i, bs, cell, raw)
			}
		}
	}
}

func assertSafeMDText(t *testing.T, raw, txt string) {
	t.Helper()
	if strings.ContainsAny(txt, "<>![]`\r\n\x1b") {
		t.Fatalf("escapeMDText leaked unsafe char in %q (raw=%q)", txt, raw)
	}
}

func TestExplore_PBT_SlugBasenameAndMarkdownSafety(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xdeadbeef, 0xcafebabe))
	tokens := []string{
		"a", "b", "Z", "0", "_", "-", ".", "/", `\`, `\|`, `\\|`, `\\\|`,
		"<", ">", "|", "&", "`", "'", `"`, "\n", "\r", "\t", " ",
		"(", ")", "[", "]", "{", "}", ";", "!",
		"\x1b[31m", "\x1b[1;32m", "\x1b[0m", "\x1b[?25l",
		"\x1b]0;title\x07", "\x1b]8;;https://evil.example\x1b\\", "\x1b",
	}

	randStr := func(maxParts int) string {
		n := rng.IntN(maxParts + 1)
		var b strings.Builder
		for range n {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
		return b.String()
	}

	// Explicit regression cases for \| and ANSI CSI/OSC sequences.
	for _, raw := range []string{
		`a\|b`,
		`a\\|b`,
		`\|`,
		"\x1b[31mred\x1b[0m|\x1b]0;title\x07",
		"\x1b]8;;http://x\x1b\\![img](x)[link](y)`code`\r\n<script>",
	} {
		cell := escapeMDCell(raw)
		assertSafeMDCell(t, raw, cell)
		if strings.Contains(cell, "title") || strings.Contains(cell, "http://x") {
			t.Fatalf("escapeMDCell failed to strip OSC payload from %q -> %q", raw, cell)
		}
		txt := escapeMDText(raw)
		assertSafeMDText(t, raw, txt)
		if strings.Contains(txt, "title") || strings.Contains(txt, "http://x") {
			t.Fatalf("escapeMDText failed to strip OSC payload from %q -> %q", raw, txt)
		}
	}

	for trial := range 250 {
		pkg := randStr(24)
		prop := randStr(24)
		sig := randStr(24)
		slug := stableFindingSlug(pkg, prop, sig)

		if !isSafeBasename(slug) {
			t.Fatalf("trial %d: slug %q is not a safe basename", trial, slug)
		}
		if filepath.Base(slug) != slug || strings.ContainsAny(slug, `/\ `) {
			t.Fatalf("trial %d: slug %q contains path separators or spaces", trial, slug)
		}

		combined := prop + sig
		assertSafeMDCell(t, combined, escapeMDCell(combined))
		assertSafeMDText(t, combined, escapeMDText(combined))

		for _, bad := range []string{"", ".", "..", "../a", "a/b", `a\b`, "/abs"} {
			if isSafeBasename(bad) || isSafeCorpusSubdir(bad) {
				t.Fatalf("expected unsafe path %q to be rejected", bad)
			}
		}

		master := rng.Uint64()
		s1 := deriveRoundSeed(master, pkg, trial)
		s2 := deriveRoundSeed(master, pkg, trial)
		if s1 == 0 || s1 != s2 {
			t.Fatalf("trial %d: invalid round seed %d vs %d", trial, s1, s2)
		}
	}
}

func TestExplore_PBT_Test2JSONStreamFuzzResilience(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x11223344, 0x55667788))
	actions := []string{"run", "pass", "fail", "skip", "output", "pause", "cont"}
	outputTypes := []string{"", "log", "error"}
	outputs := []string{
		"    foo_test.go:12: failed\n",
		"    foo_test.go:19: homun: shrink summary\n",
		"WARNING: DATA RACE\n",
		"      /src/pkg/app.go:44 +0x123\n",
		"panic: runtime error: index out of range\n",
		"panic: test timed out after 2s\n",
		"running tests:\n",
		"\tTestA (2s)\n",
		strings.Repeat("x", 4096) + "\n",
	}

	for trial := range 120 {
		var sb strings.Builder
		started := make(map[string]bool)
		failed := make(map[string]bool)
		emittedBytes := make(map[string]int)

		lines := 1 + rng.IntN(48)
		for range lines {
			if rng.IntN(7) == 0 {
				sb.WriteString("not json garbage {{{\n")
				continue
			}
			act := actions[rng.IntN(len(actions))]
			testName := ""
			switch rng.IntN(5) {
			case 1:
				testName = "TestParent"
			case 2:
				testName = "TestParent/ChildA"
			case 3:
				testName = "TestParent/ChildA/Grand"
			case 4:
				testName = "TestOther"
			}
			out := ""
			outType := ""
			if act == "output" {
				out = outputs[rng.IntN(len(outputs))]
				outType = outputTypes[rng.IntN(len(outputTypes))]
			}
			if testName != "" {
				switch act {
				case "run":
					started[testName] = true
				case "fail":
					failed[testName] = true
				case "output":
					emittedBytes[testName] += len(out)
				}
			}
			if outType != "" {
				fmt.Fprintf(&sb, `{"Action":%q,"Package":"example.com/p","Test":%q,"Output":%q,"OutputType":%q}`+"\n", act, testName, out, outType)
			} else {
				fmt.Fprintf(&sb, `{"Action":%q,"Package":"example.com/p","Test":%q,"Output":%q}`+"\n", act, testName, out)
			}
		}

		sum := parseTest2JSONStream(strings.NewReader(sb.String()))

		// 1. totalTestsStarted() exact count.
		if got, want := sum.totalTestsStarted(), len(started); got != want {
			t.Fatalf("trial %d: totalTestsStarted() = %d, want %d", trial, got, want)
		}

		// 2. OutputTail length bound & OutputTrunc consistency for every test.
		for name, ts := range sum.Tests {
			if len(ts.OutputTail) > maxTestOutputTailBytes {
				t.Fatalf("trial %d: test %q OutputTail len %d exceeds cap %d", trial, name, len(ts.OutputTail), maxTestOutputTailBytes)
			}
			total := emittedBytes[name]
			if total > maxTestOutputTailBytes {
				if !ts.OutputTrunc || len(ts.OutputTail) != maxTestOutputTailBytes {
					t.Fatalf("trial %d: test %q emitted %d bytes, expected OutputTrunc=true & len=%d, got trunc=%v len=%d",
						trial, name, total, maxTestOutputTailBytes, ts.OutputTrunc, len(ts.OutputTail))
				}
			} else {
				if ts.OutputTrunc || len(ts.OutputTail) != total {
					t.Fatalf("trial %d: test %q emitted %d bytes, expected OutputTrunc=false & len=%d, got trunc=%v len=%d",
						trial, name, total, total, ts.OutputTrunc, len(ts.OutputTail))
				}
			}
		}

		// 3. failedLeafTests invariants: sorted, unique, every leaf Failed==true, exact inclusion criteria.
		leaves := sum.failedLeafTests()
		leafSet := make(map[string]bool, len(leaves))
		for i, lf := range leaves {
			if !lf.Failed {
				t.Fatalf("trial %d: leaf %q has Failed==false", trial, lf.Name)
			}
			if leafSet[lf.Name] {
				t.Fatalf("trial %d: duplicate leaf %q", trial, lf.Name)
			}
			leafSet[lf.Name] = true
			if i > 0 && leaves[i-1].Name >= lf.Name {
				t.Fatalf("trial %d: leaves not strictly sorted: %q >= %q", trial, leaves[i-1].Name, lf.Name)
			}
		}

		var failedNames []string
		for name := range failed {
			failedNames = append(failedNames, name)
		}
		slices.Sort(failedNames)
		for _, name := range failedNames {
			ts := sum.Tests[name]
			hasFailedDescendant := false
			for _, other := range failedNames {
				if strings.HasPrefix(other, name+"/") {
					hasFailedDescendant = true
					break
				}
			}
			wantIncluded := !hasFailedDescendant || ts.HasOwnError || ts.HasRace || ts.HasPanic
			if leafSet[name] != wantIncluded {
				t.Fatalf("trial %d: failed test %q included=%v, want=%v (hasDesc=%v ownErr=%v race=%v panic=%v)",
					trial, name, leafSet[name], wantIncluded, hasFailedDescendant, ts.HasOwnError, ts.HasRace, ts.HasPanic)
			}
		}
	}
}
