package gen_test

import (
	"fmt"
	"regexp"

	"github.com/ironpark/homun/gen"
)

func ExampleIntRange() {
	v := gen.IntRange(10, 20).Example(1)
	fmt.Printf("inRange=%v\n", v >= 10 && v <= 20)
	// Output:
	// inRange=true
}

func ExampleStringRegex() {
	const pattern = `^[a-z]{3}-[0-9]{2}$`
	s := gen.StringRegex(pattern).Example(1)
	fmt.Printf("matched=%v\n", regexp.MustCompile(pattern).MatchString(s))
	// Output:
	// matched=true
}

func ExampleSliceOf() {
	xs := gen.SliceOf(gen.IntRange(0, 9), 2, 5).Example(1)
	fmt.Printf("validLen=%v\n", len(xs) >= 2 && len(xs) <= 5)
	// Output:
	// validLen=true
}
