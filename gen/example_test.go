package gen_test

import (
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"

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

func ExampleIntMin() {
	var minimal int
	res := homun.Run("int_min", func(t *homun.T) {
		n := t.Draw("n", gen.IntMin(100))
		if n >= 100 {
			minimal = n
			t.Fatalf("n=%d", n)
		}
	}, homun.WithSeed(1), homun.WithChecks(20))

	fmt.Printf("passed=%v minimal=%d\n", res.Passed, minimal)
	// Output:
	// passed=false minimal=100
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

func ExampleBytesRegex() {
	re := regexp.MustCompile(`^[a-f0-9]{4}$`)
	res := homun.Run("hex_bytes", func(t *homun.T) {
		b := t.Draw("hex", gen.BytesRegex(`^[a-f0-9]{4}$`))
		if !re.Match(b) {
			t.Fatalf("invalid hex bytes %q", b)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleRuneFrom() {
	var minimal rune
	g := gen.RuneFrom([]rune{'_'}, unicode.Digit)
	res := homun.Run("rune_from", func(t *homun.T) {
		r := t.Draw("r", g)
		if r == '_' || unicode.IsDigit(r) {
			minimal = r
			t.Fatalf("matched %q", r)
		}
	}, homun.WithSeed(3), homun.WithChecks(20))

	fmt.Printf("passed=%v minimal=%q\n", res.Passed, minimal)
	// Output:
	// passed=false minimal='_'
}

func ExampleStringOf() {
	g := gen.StringOf(gen.RuneFrom([]rune{'a', 'b', 'c'}), 2, 6)
	res := homun.Run("string_of", func(t *homun.T) {
		s := t.Draw("s", g)
		if len(s) < 2 || len(s) > 6 {
			t.Fatalf("bad length %q", s)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleStringUTF8Edge() {
	res := homun.Run("utf8_edge", func(t *homun.T) {
		s := t.Draw("s", gen.StringUTF8Edge(0, 16))
		if !utf8.ValidString(s) {
			t.Fatalf("invalid utf8: %x", s)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExamplePermutation() {
	base := []int{1, 2, 3, 4}
	var minimal []int
	res := homun.Run("perm_inversion", func(t *homun.T) {
		p := t.Draw("p", gen.Permutation(base))
		if !slices.IsSorted(p) {
			minimal = slices.Clone(p)
			t.Fatalf("not sorted: %v", p)
		}
	}, homun.WithSeed(5), homun.WithChecks(50))

	fmt.Printf("passed=%v len=%d sorted=%v\n", res.Passed, len(minimal), slices.IsSorted(minimal))
	// Output:
	// passed=false len=4 sorted=false
}

func ExampleUniqueSliceBy() {
	type record struct {
		ID   int
		Tags []string
	}
	recGen := homun.Custom(func(s *homun.Source) record {
		return record{
			ID:   s.Draw(gen.IntRange(1, 50)),
			Tags: s.Draw(gen.SliceOf(gen.StringAlphaNum(1, 4), 0, 3)),
		}
	})

	res := homun.Run("unique_records", func(t *homun.T) {
		xs := t.Draw("xs", gen.UniqueSliceBy(recGen, 0, 8, func(r record) int { return r.ID }))
		seen := make(map[int]bool, len(xs))
		for _, r := range xs {
			if seen[r.ID] {
				t.Fatalf("duplicate ID %d", r.ID)
			}
			seen[r.ID] = true
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleMapOfValues() {
	type item struct {
		Code string
		Qty  int
	}
	itemGen := homun.Custom(func(s *homun.Source) item {
		return item{
			Code: s.Draw(gen.StringAlphaNum(2, 5)),
			Qty:  s.Draw(gen.IntRange(1, 10)),
		}
	})

	res := homun.Run("map_of_values", func(t *homun.T) {
		m := t.Draw("items", gen.MapOfValues(itemGen, 0, 6, func(it item) string { return it.Code }))
		for k, v := range m {
			if k != v.Code {
				t.Fatalf("key %q != item code %q", k, v.Code)
			}
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleIPPrefix() {
	res := homun.Run("ip_prefix", func(t *homun.T) {
		p := t.Draw("cidr", gen.IPPrefix())
		if !p.IsValid() || !p.Masked().IsValid() {
			t.Fatalf("invalid prefix: %v", p)
		}
	}, homun.WithSeed(1), homun.WithChecks(50))

	fmt.Printf("passed=%v\n", res.Passed)
	// Output:
	// passed=true
}

func ExampleOneOfGen() {
	// Use gen.OneOf for concrete values; use gen.OneOfGen to choose among generators.
	methodGen := gen.OneOf("GET", "POST", "DELETE")
	portGen := gen.OneOfGen(gen.Const(80), gen.Const(443), gen.IntRange(8000, 8080))

	res := homun.Run("oneof_vs_oneofgen", func(t *homun.T) {
		m := t.Draw("method", methodGen)
		p := t.Draw("port", portGen)
		if m == "" || p <= 0 {
			t.Fatalf("invalid (%q, %d)", m, p)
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
