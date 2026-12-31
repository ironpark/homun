package valfmt_test

import (
	"go/format"
	"go/parser"
	"go/token"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/ironpark/homun/internal/valfmt"
)

type sampleItem struct {
	Name   string
	Count  int
	hidden int
}

type sampleBox[T any] struct {
	Value T
}

type namedBytes []byte

func mustParseGoExpr(t *testing.T, expr string) {
	t.Helper()
	src := "package p\nfunc f() { _ = " + expr + " }\n"
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, "repro_test.go", src, parser.ParseComments); err != nil {
		t.Fatalf("GoLiteral emitted invalid Go syntax:\n  expr: %s\n  err:  %v", expr, err)
	}
	if _, err := format.Source([]byte(src)); err != nil {
		t.Fatalf("go/format failed on GoLiteral output:\n  expr: %s\n  err:  %v", expr, err)
	}
}

func TestGoLiteral_ValidSyntaxAndSemantics(t *testing.T) {
	type cyclicNode struct {
		Val  int
		Next *cyclicNode
	}
	cyc := &cyclicNode{Val: 7}
	cyc.Next = cyc

	u32 := uint32(99)
	asciiBytes := []byte("hi")
	var nilIntPtr *int
	type localTagged struct {
		P string `json:"a/b"`
	}
	cases := []struct {
		name      string
		val       any
		localPkg  string
		wantExact bool
		wantSub   string
	}{
		{"nil", nil, "", true, "any(nil)"},
		{"typed_nil_ptr", nilIntPtr, "", true, "(*int)(nil)"},
		{"ptr_to_nil_ptr", &nilIntPtr, "", true, "new(*int)"},
		{"ptr_to_ascii_bytes", &asciiBytes, "", true, `new([]byte("hi"))`},
		{"escape_heavy_string", strings.Repeat("\x00", 1500), "", false, `bytes omitted`},
		{"complex_inf_nan", complex(math.Inf(1), math.NaN()), "", true, `complex(math.Inf(1), math.NaN())`},
		{"struct_tag_with_slash", struct {
			P string `json:"a/b"`
		}{P: "ok"}, "", true, `"json:\"a/b\""`},
		{"local_generic_vargen", sampleBox[localTagged]{Value: localTagged{P: "x"}}, "valfmt_test", true, `sampleBox[localTagged]{`},
		{"int", 42, "", true, "42"},
		{"uint32_ptr", &u32, "", true, "new(uint32(99))"},
		{"nan", math.NaN(), "", true, "math.NaN()"},
		{"neg_zero", math.Copysign(0, -1), "", true, "math.Copysign(0, -1)"},
		{"printable_bytes", []byte("hello"), "", true, `[]byte("hello")`},
		{"binary_bytes", []byte{0x00, 0xff}, "", true, `[]byte{0x00, 0xff}`},
		{"named_bytes", namedBytes{0xde, 0xad}, "valfmt_test", true, `namedBytes{0xde, 0xad}`},
		{"sorted_map", map[string]int{"b": 2, "a": 1}, "", true, `map[string]int{"a": 1, "b": 2}`},
		{"local_struct", sampleItem{Name: "x", Count: 3}, "valfmt_test", true, `sampleItem{Name: "x", Count: 3}`},
		{"unexported_field", sampleItem{Name: "x", hidden: 9}, "valfmt_test", false, `unexported field(s) omitted`},
		{"generic_type_strips_path", sampleBox[sampleItem]{Value: sampleItem{Name: "g"}}, "valfmt_test", true, `sampleBox[sampleItem]{`},
		{"cycle_safe", cyc, "valfmt_test", false, `cycle`},
		{"chan_safe", make(chan int), "", false, `(chan int)(nil) /* unrepresentable chan */`},
		{"time_fixed_zone", time.Date(2026, 12, 22, 10, 0, 0, 0, time.FixedZone("KST", 9*3600)), "", true, `time.FixedZone("KST", 32400)`},
		{"netip_addr", netip.MustParseAddr("127.0.0.1"), "", true, `netip.MustParseAddr("127.0.0.1")`},
		{"uuid", uuid.MustParse("11111111-2222-3333-4444-555555555555"), "", true, `uuid.MustParse("11111111-2222-3333-4444-555555555555")`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lit, exact := valfmt.GoLiteral(tc.val, tc.localPkg)
			if exact != tc.wantExact {
				t.Fatalf("exact=%v, want %v (lit=%s)", exact, tc.wantExact, lit)
			}
			if !strings.Contains(lit, tc.wantSub) {
				t.Fatalf("lit=%q missing %q", lit, tc.wantSub)
			}
			if strings.Contains(lit, "0x000") || strings.Contains(lit, "0xc00") {
				t.Fatalf("raw heap address leaked in %q", lit)
			}
			mustParseGoExpr(t, lit)
		})
	}
}

func TestGoLiteral_BoundaryTruncationAndDeterminism(t *testing.T) {
	// 4093 'a' + '\n' previously panicked in quoteGoStringLiteral (hi == len(s)).
	edge := strings.Repeat("a", 4093) + "\n"
	lit, exact := valfmt.GoLiteral(edge, "")
	if exact {
		t.Fatalf("expected truncated edge string to have exact=false")
	}
	if strings.Contains(lit, "panic:") || !strings.Contains(lit, "bytes omitted") {
		t.Fatalf("unexpected edge literal: %q", lit)
	}
	mustParseGoExpr(t, lit)

	// Large map (> 128 entries) must cap deterministically without scanning all keys.
	bigMap := make(map[int]int, 200)
	for i := range 200 {
		bigMap[i] = i
	}
	mlit, mexact := valfmt.GoLiteral(bigMap, "")
	if mexact || !strings.Contains(mlit, "+200 entries omitted") {
		t.Fatalf("unexpected big map literal: exact=%v lit=%s", mexact, mlit)
	}
	mustParseGoExpr(t, mlit)

	// Distinct pointer keys with identical formatted values must sort deterministically by value.
	k1, k2 := 1, 1
	cm := map[*int]string{&k1: "b", &k2: "a"}
	first, _ := valfmt.GoLiteral(cm, "")
	for range 20 {
		got, _ := valfmt.GoLiteral(cm, "")
		if got != first {
			t.Fatalf("non-deterministic colliding map literal:\nfirst=%s\ngot=%s", first, got)
		}
	}
	if strings.Index(first, `"a"`) > strings.Index(first, `"b"`) {
		t.Fatalf("expected value tie-break ordering a before b, got %s", first)
	}
}
