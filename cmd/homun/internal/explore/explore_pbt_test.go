package explore

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
)

func TestExplore_PBT_ShortlexDedupOrderInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x12345678, 0x9abcdef0))

	for trial := range 100 {
		propID := fmt.Sprintf("TestProp_%d", trial)
		n := 2 + rng.IntN(12)
		events := make([]runtimeEvent, n)
		for i := range n {
			length := rng.IntN(8)
			vals := make([]uint64, length)
			for j := range vals {
				vals[j] = uint64(rng.IntN(50))
			}
			flaky := rng.IntN(5) == 0
			alsoFound := !flaky && rng.IntN(5) == 0
			events[i] = runtimeEvent{
				Kind:        "failure",
				PropID:      propID,
				TestName:    propID,
				FailureSig:  "id=bug",
				ReplayToken: makeTestV1Token(propID, vals),
				Flaky:       flaky,
				AlsoFound:   alsoFound,
				Seed:        uint64(i + 1),
			}
		}

		// Insert events in original order vs shuffled order; the winning replay token
		// MUST be identical regardless of arrival order!
		storeA := newFindingStore(100, 1000, t.TempDir())
		for i, ev := range events {
			storeA.AddRuntimeEvent("example.com/p", i+1, ModeDefault, ev.Seed, ev, "")
		}
		perm := rng.Perm(len(events))
		storeB := newFindingStore(100, 1000, t.TempDir())
		for i, idx := range perm {
			ev := events[idx]
			storeB.AddRuntimeEvent("example.com/p", i+1, ModeDefault, ev.Seed, ev, "")
		}

		fa := storeA.SortedFindings()
		fb := storeB.SortedFindings()
		if len(fa) != 1 || len(fb) != 1 {
			t.Fatalf("trial %d: expected 1 deduped finding, got %d vs %d", trial, len(fa), len(fb))
		}
		if fa[0].ReplayToken != fb[0].ReplayToken || fa[0].Flaky != fb[0].Flaky || fa[0].AlsoFound != fb[0].AlsoFound {
			t.Fatalf("trial %d: order-dependent winner!\n  A: tok=%s flaky=%v also=%v\n  B: tok=%s flaky=%v also=%v",
				trial, fa[0].ReplayToken, fa[0].Flaky, fa[0].AlsoFound,
				fb[0].ReplayToken, fb[0].Flaky, fb[0].AlsoFound)
		}
		if fa[0].Occurrences != n || fb[0].Occurrences != n {
			t.Fatalf("trial %d: expected %d occurrences, got %d vs %d", trial, n, fa[0].Occurrences, fb[0].Occurrences)
		}
	}
}

func TestExplore_PBT_SlugBasenameAndMarkdownSafety(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xdeadbeef, 0xcafebabe))
	alphabet := []rune("abcXYZ012_-./\\<>|&`'\"\n\r\t $()[]{};!")

	randStr := func(maxLen int) string {
		n := rng.IntN(maxLen + 1)
		var b strings.Builder
		for range n {
			b.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}

	for trial := range 200 {
		pkg := randStr(40)
		prop := randStr(40)
		sig := randStr(40)
		slug := stableFindingSlug(pkg, prop, sig)

		if !isSafeBasename(slug) {
			t.Fatalf("trial %d: slug %q is not a safe basename", trial, slug)
		}
		if filepath.Base(slug) != slug || strings.ContainsAny(slug, `/\ `) {
			t.Fatalf("trial %d: slug %q contains path separators or spaces", trial, slug)
		}

		// Markdown cell escaping must never leave raw <, >, unescaped |, newlines, or backticks.
		cell := escapeMDCell(prop + sig)
		if strings.ContainsAny(cell, "<>\r\n`") || strings.Contains(strings.ReplaceAll(cell, `\|`, ""), "|") {
			t.Fatalf("trial %d: escapeMDCell leaked unsafe char in %q", trial, cell)
		}

		// Markdown text escaping must never leave raw <, >, or newlines.
		txt := escapeMDText(prop + sig)
		if strings.ContainsAny(txt, "<>\r\n") {
			t.Fatalf("trial %d: escapeMDText leaked unsafe char in %q", trial, txt)
		}

		// Any path containing slash/backslash or .. must be rejected by isSafeBasename and isSafeCorpusSubdir.
		for _, bad := range []string{"", ".", "..", "../a", "a/b", `a\b`, "/abs"} {
			if isSafeBasename(bad) || isSafeCorpusSubdir(bad) {
				t.Fatalf("expected unsafe path %q to be rejected", bad)
			}
		}

		// Derived round seeds are always non-zero and deterministic.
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
	outputs := []string{
		"    foo_test.go:12: failed\n",
		"WARNING: DATA RACE\n",
		"      /src/pkg/app.go:44 +0x123\n",
		"panic: runtime error: index out of range\n",
		"panic: test timed out after 2s\n",
		"running tests:\n",
		"\tTestA (2s)\n",
		"not json garbage {{{",
	}

	for range 100 {
		var sb strings.Builder
		lines := 1 + rng.IntN(40)
		for range lines {
			if rng.IntN(6) == 0 {
				sb.WriteString(outputs[rng.IntN(len(outputs))])
				sb.WriteByte('\n')
				continue
			}
			act := actions[rng.IntN(len(actions))]
			testName := ""
			switch rng.IntN(4) {
			case 1:
				testName = "TestParent"
			case 2:
				testName = "TestParent/ChildA"
			case 3:
				testName = "TestOther"
			}
			out := ""
			if act == "output" {
				out = outputs[rng.IntN(len(outputs))]
			}
			fmt.Fprintf(&sb, `{"Action":%q,"Package":"example.com/p","Test":%q,"Output":%q}`+"\n", act, testName, out)
		}

		sum := parseTest2JSONStream(strings.NewReader(sb.String()))
		leaves := sum.failedLeafTests()
		// Invariant: an ancestor may only appear alongside a failed child if the ancestor
		// emitted its own independent error, race, or panic.
		for i, a := range leaves {
			for j, b := range leaves {
				if i != j && strings.HasPrefix(b.Name, a.Name+"/") && !a.HasOwnError && !a.HasRace && !a.HasPanic {
					t.Fatalf("ancestor %q (no own error/race/panic) appeared alongside child %q in failedLeafTests", a.Name, b.Name)
				}
			}
		}
	}
}
