package gen_test

import (
	"encoding/json/v2"
	"fmt"
	"regexp"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func ExampleFloatRange() {
	var minimal float64
	res := homun.Run("float_band", func(t *homun.T) {
		x := t.Draw("x", gen.FloatRange(0.0, 1.0))
		if x > 0.5 && x < 0.6 {
			minimal = x
			t.Fatalf("in band: %g", x)
		}
	}, homun.WithSeed(7), homun.WithChecks(400))

	fmt.Printf("passed=%v shrunk=%.2f\n", res.Passed, minimal)
	// Output:
	// passed=false shrunk=0.51
}

func ExampleStringRegex() {
	const pattern = `^[A-Z]{3}-[0-9]{4}$`
	re := regexp.MustCompile(pattern)

	res := homun.Run("sku_regex", func(t *homun.T) {
		sku := t.Draw("sku", gen.StringRegex(pattern))
		if !re.MatchString(sku) {
			t.Fatalf("invalid sku %q", sku)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleRecursive() {
	type node struct {
		val   int
		child *node
	}
	treeGen := gen.Recursive(4,
		gen.IntRange(0, 100).Map(func(v int) *node { return &node{val: v} }),
		func(sub homun.Gen[*node]) homun.Gen[*node] {
			return sub.Map(func(c *node) *node { return &node{child: c} })
		},
	)

	var maxVal func(*node) int
	maxVal = func(n *node) int {
		if n.child == nil {
			return n.val
		}
		return maxVal(n.child)
	}

	var shrunk *node
	res := homun.Run("unwrap_leaf", func(t *homun.T) {
		n := t.Draw("tree", treeGen)
		if maxVal(n) >= 50 {
			shrunk = n
			t.Fatalf("leaf >= 50")
		}
	}, homun.WithSeed(3), homun.WithChecks(200))

	fmt.Printf("passed=%v unwrapped_to_leaf=%v val=%d\n", res.Passed, shrunk != nil && shrunk.child == nil, shrunk.val)
	// Output:
	// passed=false unwrapped_to_leaf=true val=50
}

func ExampleJSONValue() {
	res := homun.Run("valid_json", func(t *homun.T) {
		raw := t.Draw("doc", gen.JSONValue(3))
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("invalid JSON %q: %v", string(raw), err)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}
