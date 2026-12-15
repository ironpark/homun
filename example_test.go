package homun_test

import (
	"fmt"
	"slices"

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
