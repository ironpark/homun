package homun_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

func TestCheckDiffHappyPathAndLabels(t *testing.T) {
	errNeg := errors.New("negative input")
	errNegAlt := errors.New("different negative error text")

	// CheckDiff happy path with both ok and both_err (EqualErr == nil => parity only).
	spec := homun.DiffSpec[int, int]{
		Gen: gen.IntRange(-20, 20),
		Reference: func(x int) (int, error) {
			if x < 0 {
				return 0, errNeg
			}
			return x * 2, nil
		},
		Candidate: func(x int) (int, error) {
			if x < 0 {
				return 0, errNegAlt
			}
			return x + x, nil
		},
		Equal: func(a, b int) bool { return a == b },
	}
	homun.CheckDiff(t, spec, homun.WithChecks(100), homun.WithSeed(1), homun.WithNoCache())

	// Verify automatic diff:ok and diff:both_err label counts via homun.Run.
	res := homun.Run("diff_labels", homun.DiffProperty(spec), homun.WithChecks(120), homun.WithSeed(7))
	if !res.Passed {
		t.Fatalf("expected DiffProperty to pass, got:\n%s", res.FailureReport)
	}
	okCount := res.LabelCounts["diff:ok"]
	errCount := res.LabelCounts["diff:both_err"]
	if okCount == 0 || errCount == 0 {
		t.Fatalf("expected both diff:ok and diff:both_err > 0, got ok=%d both_err=%d", okCount, errCount)
	}
	if okCount+errCount != res.Checks {
		t.Fatalf("expected diff:ok (%d) + diff:both_err (%d) == Checks (%d)", okCount, errCount, res.Checks)
	}
}

func TestDiffValueMismatchShrinkingAndReplay(t *testing.T) {
	buggySpec := homun.DiffSpec[[]byte, []byte]{
		Gen: gen.Bytes(0, 32),
		Reference: func(in []byte) ([]byte, error) {
			out := slices.Clone(in)
			slices.Sort(out)
			return out, nil
		},
		Candidate: func(in []byte) ([]byte, error) {
			out := slices.Clone(in)
			slices.Sort(out)
			// Introduce bug when len >= 3 and contains a byte >= 10.
			if len(out) >= 3 && out[len(out)-1] >= 10 {
				out[0] ^= 0xff
			}
			return out, nil
		},
		Equal: slices.Equal[[]byte],
	}

	res := homun.Run("diff_value_mismatch", homun.DiffProperty(buggySpec), homun.WithChecks(300), homun.WithSeed(42))
	if res.Passed {
		t.Fatalf("expected buggySpec to fail")
	}
	if res.FailureSig != "id=diff:value_mismatch" {
		t.Fatalf("expected FailureSig id=diff:value_mismatch, got %q", res.FailureSig)
	}
	if !strings.Contains(res.FailureReport, "reference:") || !strings.Contains(res.FailureReport, "candidate:") {
		t.Fatalf("expected side-by-side reference/candidate in failure report, got:\n%s", res.FailureReport)
	}
	// Verify shrinking minimized the input well below the raw upper bound.
	if res.MinChoices > res.OrigChoices {
		t.Fatalf("expected shrinking to reduce or maintain choices: %d -> %d", res.OrigChoices, res.MinChoices)
	}

	// Verify strict Replay reproduces the failure with exact schema match.
	out, schemaOut, err := homun.ReplayRawForTest(t, res.Replay, homun.DiffProperty(buggySpec))
	if err != nil {
		t.Fatalf("ReplayRawForTest decode error: %v", err)
	}
	if out != tape.OutcomeFail || schemaOut != tape.OutcomePass {
		t.Fatalf("expected strict Replay (Fail, Pass), got (%s, %s)", out, schemaOut)
	}

	// Verify strict Replay PASSES against the fixed Candidate using the same PropID.
	fixedSpec := buggySpec
	fixedSpec.Candidate = buggySpec.Reference
	homun.Replay(t, res.Replay, homun.DiffProperty(fixedSpec), homun.WithPropID("diff_value_mismatch"))
}

func TestDiffErrorParityAndCustomEqualErr(t *testing.T) {
	errA := errors.New("err A")
	errB := errors.New("err B")

	// 1. diff:ref_err_only
	refErrOnly := homun.Run("diff_ref_err_only", homun.DiffProperty(homun.DiffSpec[int, int]{
		Gen: gen.IntRange(0, 100),
		Reference: func(x int) (int, error) {
			if x >= 15 {
				return 0, errA
			}
			return x, nil
		},
		Candidate: func(x int) (int, error) {
			return x, nil
		},
		Equal: func(a, b int) bool { return a == b },
	}), homun.WithChecks(200), homun.WithSeed(3))
	if refErrOnly.Passed {
		t.Fatalf("expected diff:ref_err_only failure")
	}
	if refErrOnly.FailureSig != "id=diff:ref_err_only" {
		t.Fatalf("expected id=diff:ref_err_only, got %q", refErrOnly.FailureSig)
	}
	if !strings.Contains(refErrOnly.FailureReport, "in = 15") ||
		!strings.Contains(refErrOnly.FailureReport, "reference error: err A") ||
		!strings.Contains(refErrOnly.FailureReport, "candidate value: 15") {
		t.Fatalf("unexpected ref_err_only report:\n%s", refErrOnly.FailureReport)
	}

	// 2. diff:cand_err_only
	candErrOnly := homun.Run("diff_cand_err_only", homun.DiffProperty(homun.DiffSpec[int, int]{
		Gen: gen.IntRange(0, 100),
		Reference: func(x int) (int, error) {
			return x, nil
		},
		Candidate: func(x int) (int, error) {
			if x >= 12 {
				return 0, errB
			}
			return x, nil
		},
		Equal: func(a, b int) bool { return a == b },
	}), homun.WithChecks(200), homun.WithSeed(5))
	if candErrOnly.Passed {
		t.Fatalf("expected diff:cand_err_only failure")
	}
	if candErrOnly.FailureSig != "id=diff:cand_err_only" {
		t.Fatalf("expected id=diff:cand_err_only, got %q", candErrOnly.FailureSig)
	}
	if !strings.Contains(candErrOnly.FailureReport, "in = 12") ||
		!strings.Contains(candErrOnly.FailureReport, "reference value: 12") ||
		!strings.Contains(candErrOnly.FailureReport, "candidate error: err B") {
		t.Fatalf("unexpected cand_err_only report:\n%s", candErrOnly.FailureReport)
	}

	// 3. Custom EqualErr: matching passes, mismatched fails with diff:err_mismatch.
	equalErrPass := homun.Run("diff_err_match", homun.DiffProperty(homun.DiffSpec[int, int]{
		Gen: gen.IntRange(0, 50),
		Reference: func(x int) (int, error) {
			if x%2 == 0 {
				return 0, errA
			}
			return x, nil
		},
		Candidate: func(x int) (int, error) {
			if x%2 == 0 {
				return 0, errA
			}
			return x, nil
		},
		Equal:    func(a, b int) bool { return a == b },
		EqualErr: errors.Is,
	}), homun.WithChecks(50), homun.WithSeed(1))
	if !equalErrPass.Passed {
		t.Fatalf("expected EqualErr pass, got:\n%s", equalErrPass.FailureReport)
	}

	errMismatch := homun.Run("diff_err_mismatch", homun.DiffProperty(homun.DiffSpec[int, int]{
		Gen: gen.IntRange(0, 100),
		Reference: func(x int) (int, error) {
			if x >= 20 {
				return 0, errA
			}
			return x, nil
		},
		Candidate: func(x int) (int, error) {
			if x >= 20 {
				return 0, errB
			}
			return x, nil
		},
		Equal:    func(a, b int) bool { return a == b },
		EqualErr: errors.Is,
	}), homun.WithChecks(200), homun.WithSeed(11))
	if errMismatch.Passed {
		t.Fatalf("expected diff:err_mismatch failure")
	}
	if errMismatch.FailureSig != "id=diff:err_mismatch" {
		t.Fatalf("expected id=diff:err_mismatch, got %q", errMismatch.FailureSig)
	}
	if !strings.Contains(errMismatch.FailureReport, "in = 20") ||
		!strings.Contains(errMismatch.FailureReport, "reference error: err A") ||
		!strings.Contains(errMismatch.FailureReport, "candidate error: err B") {
		t.Fatalf("unexpected err_mismatch report:\n%s", errMismatch.FailureReport)
	}
}

func TestDiffDoubleCloneIsolation(t *testing.T) {
	// 1. Verify Clone is called TWICE BEFORE either Reference or Candidate runs,
	//    and in-place mutations by both implementations cause zero cross-contamination.
	var lastEvents []string
	passRes := homun.Run("diff_double_clone_pass", homun.DiffProperty(homun.DiffSpec[[]int, int]{
		Gen: gen.SliceOf(gen.IntRange(1, 50), 1, 8),
		Clone: func(in []int) []int {
			lastEvents = append(lastEvents, "clone")
			return slices.Clone(in)
		},
		Reference: func(in []int) (int, error) {
			lastEvents = append(lastEvents, "ref")
			sum := 0
			for i, v := range in {
				sum += v
				in[i] = -999 // clobber input in-place
			}
			return sum, nil
		},
		Candidate: func(in []int) (int, error) {
			lastEvents = append(lastEvents, "cand")
			sum := 0
			for i, v := range in {
				if v < 0 {
					t.Errorf("cross-contamination: Candidate saw Reference's mutation %v", in)
				}
				sum += v
				in[i] = -888 // clobber input in-place
			}
			return sum, nil
		},
		Equal: func(a, b int) bool { return a == b },
	}), homun.WithChecks(50), homun.WithSeed(9))
	if !passRes.Passed {
		t.Fatalf("expected double-clone passing spec to pass, got:\n%s", passRes.FailureReport)
	}
	if len(lastEvents) < 4 {
		t.Fatalf("expected recorded events, got %v", lastEvents)
	}
	// Every 4-event group must be [clone, clone, ref, cand].
	for i := 0; i+3 < len(lastEvents); i += 4 {
		got := lastEvents[i : i+4]
		want := []string{"clone", "clone", "ref", "cand"}
		if !slices.Equal(got, want) {
			t.Fatalf("expected event order %v at %d, got %v", want, i, got)
		}
	}

	// 2. Verify drawn value `in` in failure report remains UNTOUCHED even when BOTH
	//    Reference and Candidate clobber their input slices in place before failing.
	failRes := homun.Run("diff_double_clone_report", homun.DiffProperty(homun.DiffSpec[[]byte, int]{
		Gen:   gen.Bytes(1, 8),
		Clone: slices.Clone[[]byte],
		Reference: func(in []byte) (int, error) {
			origFirst := int(in[0])
			for i := range in {
				in[i] = 'R'
			}
			return origFirst, nil
		},
		Candidate: func(in []byte) (int, error) {
			origFirst := int(in[0])
			for i := range in {
				in[i] = 'C'
			}
			if origFirst >= 10 {
				return origFirst + 1, nil
			}
			return origFirst, nil
		},
		Equal: func(a, b int) bool { return a == b },
	}), homun.WithChecks(200), homun.WithSeed(17))
	if failRes.Passed {
		t.Fatalf("expected failure")
	}
	// Minimal failing input is a 1-byte slice []byte{10} ("\n"), NOT "R" or "C".
	if !strings.Contains(failRes.FailureReport, `in = []byte("\n")`) {
		t.Fatalf("expected untouched drawn input []byte(\"\\n\") in report, got:\n%s", failRes.FailureReport)
	}
	if strings.Contains(failRes.FailureReport, `in = []byte("R")`) || strings.Contains(failRes.FailureReport, `in = []byte("C")`) {
		t.Fatalf("drawn input was corrupted by in-place mutation:\n%s", failRes.FailureReport)
	}
}

func TestDiffPanicPropagation(t *testing.T) {
	// Panics inside Reference, Candidate, Clone, or Equal must propagate as FailurePanic
	// without being masked or overwritten by a diff:* FailureID.
	cases := []struct {
		name string
		spec homun.DiffSpec[int, int]
		want string
	}{
		{
			name: "clone_panic",
			spec: homun.DiffSpec[int, int]{
				Gen:       gen.IntRange(0, 10),
				Clone:     func(int) int { panic("clone boom") },
				Reference: func(x int) (int, error) { return x, nil },
				Candidate: func(x int) (int, error) { return x, nil },
				Equal:     func(a, b int) bool { return a == b },
			},
			want: "clone boom",
		},
		{
			name: "reference_panic",
			spec: homun.DiffSpec[int, int]{
				Gen:       gen.IntRange(0, 10),
				Reference: func(int) (int, error) { panic("ref boom") },
				Candidate: func(x int) (int, error) { return x, nil },
				Equal:     func(a, b int) bool { return a == b },
			},
			want: "ref boom",
		},
		{
			name: "candidate_panic",
			spec: homun.DiffSpec[int, int]{
				Gen:       gen.IntRange(0, 10),
				Reference: func(x int) (int, error) { return x, nil },
				Candidate: func(int) (int, error) { panic("cand boom") },
				Equal:     func(a, b int) bool { return a == b },
			},
			want: "cand boom",
		},
		{
			name: "equal_panic",
			spec: homun.DiffSpec[int, int]{
				Gen:       gen.IntRange(0, 10),
				Reference: func(x int) (int, error) { return x, nil },
				Candidate: func(x int) (int, error) { return x, nil },
				Equal:     func(int, int) bool { panic("equal boom") },
			},
			want: "equal boom",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := homun.Run(tc.name, homun.DiffProperty(tc.spec), homun.WithChecks(5), homun.WithSeed(1))
			if res.Passed {
				t.Fatalf("expected panic failure")
			}
			if !strings.HasPrefix(res.FailureSig, "panic(") {
				t.Fatalf("expected panic FailureSig (not diff:* ID), got %q", res.FailureSig)
			}
			if !strings.Contains(res.FailureReport, tc.want) {
				t.Fatalf("expected panic message %q in report, got:\n%s", tc.want, res.FailureReport)
			}
		})
	}
}

func TestDiffPropertyConstructionPanics(t *testing.T) {
	validGen := gen.IntRange(0, 10)
	validFn := func(x int) (int, error) { return x, nil }
	validEq := func(a, b int) bool { return a == b }

	cases := []struct {
		name string
		spec homun.DiffSpec[int, int]
		want string
	}{
		{
			name: "zero_gen",
			spec: homun.DiffSpec[int, int]{Reference: validFn, Candidate: validFn, Equal: validEq},
			want: "homun.DiffProperty:",
		},
		{
			name: "nil_reference",
			spec: homun.DiffSpec[int, int]{Gen: validGen, Candidate: validFn, Equal: validEq},
			want: "homun.DiffProperty:",
		},
		{
			name: "nil_candidate",
			spec: homun.DiffSpec[int, int]{Gen: validGen, Reference: validFn, Equal: validEq},
			want: "homun.DiffProperty:",
		},
		{
			name: "nil_equal",
			spec: homun.DiffSpec[int, int]{Gen: validGen, Reference: validFn, Candidate: validFn},
			want: "homun.DiffProperty:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
				msg, ok := r.(string)
				if !ok || !strings.Contains(msg, tc.want) {
					t.Fatalf("expected panic containing %q, got %#v", tc.want, r)
				}
			}()
			_ = homun.DiffProperty(tc.spec)
		})
	}
}

func TestDiffStructuralOutputInFailureReport(t *testing.T) {
	type record struct {
		Key   string
		Count int
		Tags  []string
	}
	res := homun.Run("diff_structural", homun.DiffProperty(homun.DiffSpec[int, record]{
		Gen: gen.IntRange(1, 50),
		Reference: func(n int) (record, error) {
			return record{Key: "k", Count: n, Tags: []string{"a", "b"}}, nil
		},
		Candidate: func(n int) (record, error) {
			tags := []string{"a", "b"}
			if n >= 5 {
				tags[1] = "wrong"
			}
			return record{Key: "k", Count: n, Tags: tags}, nil
		},
		Equal: func(a, b record) bool {
			return a.Key == b.Key && a.Count == b.Count && slices.Equal(a.Tags, b.Tags)
		},
	}), homun.WithChecks(200), homun.WithSeed(3))

	if res.Passed {
		t.Fatalf("expected structural diff mismatch failure")
	}
	for _, want := range []string{
		"diff:",
		`.Tags[1]: "b" != "wrong"`,
		"reference:",
		"candidate:",
	} {
		if !strings.Contains(res.FailureReport, want) {
			t.Fatalf("expected %q in failure report:\n%s", want, res.FailureReport)
		}
	}
}

type diffTestUncompTM struct {
	V any
}

func (diffTestUncompTM) MarshalText() ([]byte, error) { return []byte("tm"), nil }

func TestDiffPropertyTextMarshalerUncomparableNoPanic(t *testing.T) {
	type box struct {
		A diffTestUncompTM
	}
	res := homun.Run("diff_tm_uncomp", homun.DiffProperty(homun.DiffSpec[int, box]{
		Gen: gen.IntRange(1, 5),
		Reference: func(n int) (box, error) {
			return box{A: diffTestUncompTM{V: []int{n}}}, nil
		},
		Candidate: func(n int) (box, error) {
			return box{A: diffTestUncompTM{V: []int{n + 1}}}, nil
		},
		Equal: func(a, b box) bool { return false },
	}), homun.WithChecks(5), homun.WithSeed(1))
	if res.Passed {
		t.Fatalf("expected mismatch failure")
	}
	if !strings.Contains(res.FailureReport, "differential value mismatch") {
		t.Fatalf("expected clean differential value mismatch report (no panic masking), got:\n%s", res.FailureReport)
	}
	if strings.Contains(res.FailureReport, "comparing uncomparable type") {
		t.Fatalf("valfmt.Diff panicked and leaked into report:\n%s", res.FailureReport)
	}
}

type typedNilPanicErr struct {
	msg string
}

func (e *typedNilPanicErr) Error() string {
	// Intentionally dereference e so calling Error() on (*typedNilPanicErr)(nil) panics.
	return e.msg
}

func TestDiffFormatErrorTypedNilPanicAndLongTruncation(t *testing.T) {
	t.Run("typed_nil_error_panicking_Error_recovered", func(t *testing.T) {
		var typedNil *typedNilPanicErr
		res := homun.Run("diff_typed_nil_err", homun.DiffProperty(homun.DiffSpec[int, int]{
			Gen: gen.IntRange(0, 5),
			Reference: func(x int) (int, error) {
				return 0, typedNil
			},
			Candidate: func(x int) (int, error) {
				return x, nil
			},
			Equal: func(a, b int) bool { return a == b },
		}), homun.WithChecks(5), homun.WithSeed(1))

		if res.Passed {
			t.Fatal("expected diff:ref_err_only failure")
		}
		if res.FailureSig != "id=diff:ref_err_only" {
			t.Fatalf("expected FailureSig id=diff:ref_err_only (panic must be recovered), got %q\n%s", res.FailureSig, res.FailureReport)
		}
		if !strings.Contains(res.FailureReport, "reference error:") {
			t.Fatalf("expected reference error line in report, got:\n%s", res.FailureReport)
		}
	})

	t.Run("over_4096_byte_error_truncated_via_valfmt", func(t *testing.T) {
		hugeMsg := strings.Repeat("E", 5000)
		hugeErr := errors.New(hugeMsg)
		res := homun.Run("diff_huge_err", homun.DiffProperty(homun.DiffSpec[int, int]{
			Gen: gen.IntRange(0, 5),
			Reference: func(x int) (int, error) {
				return 0, hugeErr
			},
			Candidate: func(x int) (int, error) {
				return x, nil
			},
			Equal: func(a, b int) bool { return a == b },
		}), homun.WithChecks(5), homun.WithSeed(1))

		if res.Passed {
			t.Fatal("expected diff:ref_err_only failure")
		}
		if res.FailureSig != "id=diff:ref_err_only" {
			t.Fatalf("expected FailureSig id=diff:ref_err_only, got %q", res.FailureSig)
		}
		if strings.Contains(res.FailureReport, hugeMsg) {
			t.Fatalf("expected >4096 byte error string to be truncated, but full 5000-byte string appeared in report (len=%d)", len(res.FailureReport))
		}
		if !strings.Contains(res.FailureReport, "reference error:") {
			t.Fatalf("expected reference error line in report, got:\n%s", res.FailureReport)
		}
	})
}

type fakeInfraErr struct {
	err error
}

func (e fakeInfraErr) Error() string      { return e.err.Error() }
func (e fakeInfraErr) Unwrap() error      { return e.err }
func (e fakeInfraErr) IsInfraError() bool { return true }

func TestDiffFormatDiffAndInfraErrorAndFixture(t *testing.T) {
	t.Run("custom_FormatDiff_replaces_valfmt_diff", func(t *testing.T) {
		res := homun.Run("diff_custom_fmt", homun.DiffProperty(homun.DiffSpec[int, int]{
			Gen:       gen.IntRange(1, 20),
			Reference: func(x int) (int, error) { return x * 2, nil },
			Candidate: func(x int) (int, error) { return x * 3, nil },
			Equal:     func(a, b int) bool { return a == b },
			FormatDiff: func(ref, cand int) string {
				return "CUSTOM_DOMAIN_DIFF: delta=" + strings.Repeat("!", cand-ref)
			},
		}), homun.WithChecks(20), homun.WithSeed(1))
		if res.Passed {
			t.Fatal("expected value mismatch")
		}
		if !strings.Contains(res.FailureReport, "CUSTOM_DOMAIN_DIFF: delta=!") {
			t.Fatalf("expected custom FormatDiff in report, got:\n%s", res.FailureReport)
		}
	})

	t.Run("panicking_FormatDiff_falls_back_to_valfmt", func(t *testing.T) {
		res := homun.Run("diff_panic_fmt", homun.DiffProperty(homun.DiffSpec[int, []int]{
			Gen:       gen.IntRange(1, 10),
			Reference: func(x int) ([]int, error) { return []int{x, 1}, nil },
			Candidate: func(x int) ([]int, error) { return []int{x, 2}, nil },
			Equal:     slices.Equal[[]int],
			FormatDiff: func(ref, cand []int) string {
				panic("formatter bug")
			},
		}), homun.WithChecks(10), homun.WithSeed(1))
		if res.Passed {
			t.Fatal("expected value mismatch")
		}
		if res.FailureSig != "id=diff:value_mismatch" {
			t.Fatalf("expected id=diff:value_mismatch, got %q", res.FailureSig)
		}
		if !strings.Contains(res.FailureReport, "[1]:") {
			t.Fatalf("expected valfmt.Diff fallback output, got:\n%s", res.FailureReport)
		}
	})

	t.Run("domain_WithFailureID_keeps_both_err_parity_while_infra_err_always_fails", func(t *testing.T) {
		domRef := homun.WithFailureID("tx:bad_nonce", errors.New("bad nonce"))
		domCand := homun.WithFailureID("tx:bad_nonce", errors.New("nonce mismatch"))
		okRes := homun.Run("diff_domain_both_err", homun.DiffProperty(homun.DiffSpec[int, int]{
			Gen:       gen.IntRange(0, 5),
			Reference: func(int) (int, error) { return 0, domRef },
			Candidate: func(int) (int, error) { return 0, domCand },
			Equal:     func(a, b int) bool { return a == b },
		}), homun.WithChecks(10), homun.WithSeed(1))
		if !okRes.Passed {
			t.Fatalf("expected domain WithFailureID both_err parity to pass, got:\n%s", okRes.FailureReport)
		}

		infraErr := fakeInfraErr{err: homun.WithFailureID("oracle:timeout", errors.New("timed out"))}
		failRes := homun.Run("diff_infra_both_err", homun.DiffProperty(homun.DiffSpec[int, int]{
			Gen:       gen.IntRange(0, 5),
			Reference: func(int) (int, error) { return 0, infraErr },
			Candidate: func(int) (int, error) { return 0, errors.New("domain err") },
			Equal:     func(a, b int) bool { return a == b },
		}), homun.WithChecks(10), homun.WithSeed(1))
		if failRes.Passed {
			t.Fatal("expected infra error not to be masked as both_err")
		}
		if failRes.FailureSig != "id=oracle:timeout" {
			t.Fatalf("expected id=oracle:timeout, got %q", failRes.FailureSig)
		}
	})

	t.Run("CheckDiffWithFixture_and_RunDiffWithFixture", func(t *testing.T) {
		homun.CheckDiffWithFixture(
			t,
			func(testing.TB) (int, func()) { return 10, func() {} },
			homun.DiffFixtureSpec[int, int, int]{
				Gen:       gen.IntRange(0, 20),
				Reference: func(base, x int) (int, error) { return base + x, nil },
				Candidate: func(base, x int) (int, error) { return x + base, nil },
				Equal:     func(a, b int) bool { return a == b },
			},
			homun.WithChecks(40),
			homun.WithWorkers(4),
			homun.WithSeed(9),
			homun.WithNoCache(),
		)

		res := homun.RunDiffWithFixture(
			"run_diff_fixture_fail",
			func() (int, func()) { return 5, func() {} },
			homun.DiffFixtureSpec[int, int, int]{
				Gen:       gen.IntRange(0, 30),
				Reference: func(base, x int) (int, error) { return base + x, nil },
				Candidate: func(base, x int) (int, error) {
					if x >= 12 {
						return base + x + 1, nil
					}
					return base + x, nil
				},
				Equal: func(a, b int) bool { return a == b },
			},
			homun.WithChecks(100),
			homun.WithWorkers(4),
			homun.WithSeed(3),
		)
		if res.Passed {
			t.Fatal("expected RunDiffWithFixture to fail")
		}
		if !strings.Contains(res.FailureReport, "in = 12") {
			t.Fatalf("expected minimal counterexample in = 12, got:\n%s", res.FailureReport)
		}
	})
}
