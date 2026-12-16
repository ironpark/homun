package homun_test

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func ExampleRun() {
	var minimal []int
	res := homun.Run("sum_below_100", func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 200), 0, 20))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		if sum >= 100 {
			minimal = slices.Clone(xs)
			t.Fatalf("sum %d >= 100", sum)
		}
	}, homun.WithSeed(42), homun.WithChecks(200))

	fmt.Printf("passed=%v status=%s minimal=%v\n", res.Passed, res.ShrinkStatus, minimal)
	// Output:
	// passed=false status=converged minimal=[100]
}

func ExampleCustom() {
	type User struct {
		Name string
		Age  int
	}
	userGen := homun.Custom(func(s *homun.Source) User {
		return User{
			Name: s.Draw(gen.StringAlphaNum(3, 10)),
			Age:  s.Draw(gen.IntRange(18, 99)),
		}
	})

	res := homun.Run("valid_user", func(t *homun.T) {
		u := t.Draw("user", userGen)
		if len(u.Name) < 3 || u.Age < 18 || u.Age > 99 {
			t.Fatalf("invalid user: %+v", u)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v checks=%d\n", res.Passed, res.Checks)
	// Output:
	// passed=true checks=50
}

func ExampleGen_Map() {
	var zero homun.Gen[int]
	evenLabelGen := gen.IntRange(0, 20).
		Filter(func(n int) bool { return n%2 == 0 }).
		Map(func(n int) string { return fmt.Sprintf("even:%d", n) })

	res := homun.Run("even_label", func(t *homun.T) {
		s := t.Draw("label", evenLabelGen)
		if !strings.HasPrefix(s, "even:") {
			t.Fatalf("unexpected label %q", s)
		}
	}, homun.WithSeed(1), homun.WithChecks(40))

	fmt.Printf("zero=%v passed=%v checks=%d\n", zero.IsZero(), res.Passed, res.Checks)
	// Output:
	// zero=true passed=true checks=40
}

func ExampleDiffProperty() {
	refSort := func(xs []int) ([]int, error) {
		out := slices.Clone(xs)
		slices.Sort(out)
		return out, nil
	}
	buggySort := func(xs []int) ([]int, error) {
		out := slices.Clone(xs)
		slices.Sort(out)
		if len(out) >= 2 && out[len(out)-1] >= 10 {
			out[0], out[1] = out[1], out[0]
		}
		return out, nil
	}

	prop := homun.DiffProperty(homun.DiffSpec[[]int, []int]{
		Gen:       gen.SliceOf(gen.IntRange(0, 50), 0, 10),
		Clone:     slices.Clone[[]int],
		Reference: refSort,
		Candidate: buggySort,
		Equal:     slices.Equal[[]int],
	})

	res := homun.Run("diff_sort", prop, homun.WithSeed(3), homun.WithChecks(100))
	fmt.Printf("passed=%v has_value_mismatch=%v\n", res.Passed, strings.Contains(res.FailureSig, "diff:value_mismatch"))
	// Output:
	// passed=false has_value_mismatch=true
}

func ExampleWithPropID() {
	res := homun.Run("display_name", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 100))
		if x >= 10 {
			t.Fatalf("exceeded 10: %d", x)
		}
	}, homun.WithPropID("stable_prop_id"), homun.WithSeed(7), homun.WithChecks(100))

	fmt.Printf("passed=%v has_replay=%v\n", res.Passed, res.Replay != "")
	// Output:
	// passed=false has_replay=true
}

func ExampleT_Cover() {
	res := homun.Run("cover_signs", func(t *homun.T) {
		n := t.Draw("n", gen.IntRange(-50, 50))
		t.Classify("zero", n == 0)
		t.Cover("positive", 20, n > 0)
		t.Cover("negative", 20, n < 0)
	}, homun.WithSeed(1), homun.WithChecks(100), homun.WithStats())

	fmt.Printf("passed=%v checks=%d has_stats=%v\n", res.Passed, res.CoverChecks, res.StatsReport != "")
	// Output:
	// passed=true checks=100 has_stats=true
}

func ExampleT_Context() {
	canceledBeforeCleanup := 0
	res := homun.Run("iter_context", func(t *homun.T) {
		ctx := t.Context()
		fmt.Fprintln(t.Output(), "iteration log via Output()")
		t.Cleanup(func() {
			if ctx.Err() != nil {
				canceledBeforeCleanup++
			}
		})
	}, homun.WithSeed(1), homun.WithChecks(10))

	fmt.Printf("passed=%v canceled_before_cleanup=%d\n", res.Passed, canceledBeforeCleanup)
	// Output:
	// passed=true canceled_before_cleanup=10
}

func ExampleT_Target() {
	res := homun.Run("targeted_peak", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 100_000))
		dist := x - 42_195
		if dist < 0 {
			dist = -dist
		}
		t.Target(-float64(dist))
		if dist <= 5 {
			t.Fatalf("reached target window: x=%d", x)
		}
	}, homun.WithSeed(1), homun.WithChecks(300))

	fmt.Printf("passed=%v status=%s has_replay=%v\n", res.Passed, res.ShrinkStatus, res.Replay != "")
	// Output:
	// passed=false status=converged has_replay=true
}

func ExampleT_TargetNamed() {
	res := homun.Run("targeted_multi", func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 20))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		t.TargetNamed("len", float64(len(xs)))
		t.TargetNamed("sum", float64(sum))
	}, homun.WithSeed(2), homun.WithChecks(150))

	fmt.Printf("passed=%v reached_len=%v reached_sum=%v\n",
		res.Passed, res.TargetBest["len"] >= 15, res.TargetBest["sum"] >= 1000)
	// Output:
	// passed=true reached_len=true reached_sum=true
}
