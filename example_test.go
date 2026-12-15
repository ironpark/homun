package homun_test

import (
	"fmt"
	"slices"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func ExampleRun() {
	var minimal []int
	res := homun.Run("sum_below_50", func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 20))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		if sum >= 50 {
			minimal = slices.Clone(xs)
			t.Fatalf("sum %d >= 50", sum)
		}
	}, homun.WithSeed(42), homun.WithChecks(200))

	fmt.Printf("passed=%v minimal=%v\n", res.Passed, minimal)
	// Output:
	// passed=false minimal=[50]
}

func ExampleCustom() {
	type Point struct {
		X, Y int
	}
	pointGen := homun.Custom(func(s *homun.Source) Point {
		return Point{
			X: s.Draw(gen.IntRange(0, 10)),
			Y: s.Draw(gen.IntRange(0, 10)),
		}
	})

	p := pointGen.Example(1)
	fmt.Printf("inRange=%v\n", p.X >= 0 && p.X <= 10 && p.Y >= 0 && p.Y <= 10)
	// Output:
	// inRange=true
}

func ExampleGen_Map() {
	evenGen := gen.IntRange(1, 50).Map(func(n int) int { return n * 2 })
	v := evenGen.Example(7)
	fmt.Printf("even=%v inRange=%v\n", v%2 == 0, v >= 2 && v <= 100)
	// Output:
	// even=true inRange=true
}
