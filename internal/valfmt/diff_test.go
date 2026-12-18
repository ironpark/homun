package valfmt_test

import (
	"errors"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/homun/internal/valfmt"
)

func TestDiffNestedStructsSlicesMapsAndPointers(t *testing.T) {
	type Item struct {
		Name  string
		Price int
	}
	type Order struct {
		ID      string
		Items   []Item
		Meta    map[string]string
		Note    *string
		Updated time.Time
		Addr    netip.Addr
		Err     error
		hidden  int
	}

	noteA := "fast"
	noteB := "slow"
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	ref := Order{
		ID: "ord-1",
		Items: []Item{
			{Name: "apple", Price: 100},
			{Name: "banana", Price: 200},
		},
		Meta: map[string]string{
			"env":   "prod",
			"onlyR": "yes",
		},
		Note:    &noteA,
		Updated: t1,
		Addr:    netip.MustParseAddr("127.0.0.1"),
		Err:     errors.New("eof"),
		hidden:  1,
	}
	cand := Order{
		ID: "ord-1",
		Items: []Item{
			{Name: "apple", Price: 100},
			{Name: "banana", Price: 250},
			{Name: "cherry", Price: 300},
		},
		Meta: map[string]string{
			"env":   "staging",
			"onlyC": "no",
		},
		Note:    &noteB,
		Updated: t2,
		Addr:    netip.MustParseAddr("::1"),
		Err:     errors.New("timeout"),
		hidden:  2,
	}

	got := valfmt.Diff(ref, cand)
	for _, want := range []string{
		".Items: len 2 != 3",
		".Items[1].Price: 200 != 250",
		`.Items[2]: <missing> != valfmt_test.Item{Name:"cherry", Price:300}`,
		`.Meta["env"]: "prod" != "staging"`,
		`.Meta["onlyC"]: <missing> != "no"`,
		`.Meta["onlyR"]: "yes" != <missing>`,
		`.Note: "fast" != "slow"`,
		".Updated: 2026-01-01T00:00:00Z != 2026-01-02T00:00:00Z",
		".Addr: 127.0.0.1 (netip.Addr) != ::1 (netip.Addr)",
		`.Err: error("eof") != error("timeout")`,
		".hidden: 1 != 2",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Diff output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "0x") {
		t.Fatalf("Diff leaked raw pointer address:\n%s", got)
	}
	// Equal structs produce empty diff.
	if eq := valfmt.Diff(ref, ref); eq != "" {
		t.Fatalf("expected empty diff for identical values, got:\n%s", eq)
	}
}

func TestDiffAtomicTopLevelAndNilCases(t *testing.T) {
	// Top-level scalars and []byte return "" (side-by-side formatting suffices).
	if got := valfmt.Diff(1, 2); got != "" {
		t.Fatalf("expected empty diff for top-level ints, got %q", got)
	}
	if got := valfmt.Diff("a", "b"); got != "" {
		t.Fatalf("expected empty diff for top-level strings, got %q", got)
	}
	if got := valfmt.Diff([]byte("abc"), []byte("abd")); got != "" {
		t.Fatalf("expected empty diff for top-level []byte, got %q", got)
	}
	if got := valfmt.Diff(nil, nil); got != "" {
		t.Fatalf("expected empty diff for nil/nil, got %q", got)
	}

	// Nil slice vs empty slice inside struct.
	type S struct {
		Vals []int
		Raw  []byte
		Any  any
	}
	got := valfmt.Diff(
		S{Vals: nil, Raw: nil, Any: 1},
		S{Vals: []int{}, Raw: []byte{}, Any: "1"},
	)
	for _, want := range []string{
		".Vals: []int(nil) != []int{}",
		`.Raw: []byte(nil) != []byte("")`,
		`.Any: type int != string (1 != "1")`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}

	// NaN inside struct must report a difference.
	type F struct{ X float64 }
	if gotF := valfmt.Diff(F{X: math.NaN()}, F{X: math.NaN()}); !strings.Contains(gotF, ".X: NaN != NaN") {
		t.Fatalf("expected NaN diff, got %q", gotF)
	}
}

type diffCycleNode struct {
	Val  int
	Next *diffCycleNode
}

type panicErr struct{}

func (panicErr) Error() string { panic(new(int)) }

func TestDiffCyclesTruncationAndPanicSafety(t *testing.T) {
	// 1. Cyclic pointer graphs terminate cleanly without stack overflow or 0x leaks.
	a := &diffCycleNode{Val: 1}
	a.Next = a
	b := &diffCycleNode{Val: 2}
	b.Next = b
	got := valfmt.Diff(a, b)
	if !strings.Contains(got, ".Val: 1 != 2") {
		t.Fatalf("expected .Val diff on cyclic structs, got:\n%s", got)
	}
	if strings.Contains(got, "0x") {
		t.Fatalf("leaked raw pointer address in cyclic diff:\n%s", got)
	}

	// 2. Self-referential maps/slices terminate cleanly.
	m1 := map[string]any{"x": 1}
	m1["self"] = m1
	m2 := map[string]any{"x": 2}
	m2["self"] = m2
	gotMap := valfmt.Diff(m1, m2)
	if !strings.Contains(gotMap, `["x"]: 1 != 2`) {
		t.Fatalf("expected cyclic map diff on [\"x\"], got:\n%s", gotMap)
	}

	// 3. Truncation cap bounds huge slice diffs cleanly.
	s1 := make([]int, 50)
	s2 := make([]int, 50)
	for i := range s2 {
		s2[i] = i + 1
	}
	gotBig := valfmt.Diff(s1, s2)
	if !strings.Contains(gotBig, "... (more differences omitted)") {
		t.Fatalf("expected truncation marker on 50 differing elements, got:\n%s", gotBig)
	}

	// 4. Panicking error method inside struct does not crash or leak pointer address.
	type Wrap struct{ E error }
	gotErr := valfmt.Diff(Wrap{E: panicErr{}}, Wrap{E: errors.New("ok")})
	if !strings.Contains(gotErr, "<panic: *int>") || strings.Contains(gotErr, "0x") {
		t.Fatalf("expected safe panic placeholder without 0x address, got:\n%s", gotErr)
	}

	// 5. Typed-nil error pointer vs non-nil error pointer.
	type myErr struct{ msg string }
	var nilErr *myErr
	_ = nilErr
	gotPtrErr := valfmt.Diff(Wrap{E: (*diffCustomErr)(nil)}, Wrap{E: &diffCustomErr{msg: "boom"}})
	if !strings.Contains(gotPtrErr, ".E:") || strings.Contains(gotPtrErr, "0x") {
		t.Fatalf("unexpected typed-nil error diff:\n%s", gotPtrErr)
	}
}

type diffCustomErr struct{ msg string }

func (e *diffCustomErr) Error() string { return e.msg }

type textMarshalerAny struct {
	V any
}

func (textMarshalerAny) MarshalText() ([]byte, error) { return []byte("tm"), nil }

func TestDiffTextMarshalerUncomparableBudgetAndMapDeterminism(t *testing.T) {
	// 1. TextMarshaler struct with dynamic uncomparable any field ([]int, map) must NOT panic.
	type WrapTM struct {
		A textMarshalerAny
	}
	gotSlice := valfmt.Diff(WrapTM{A: textMarshalerAny{V: []int{1}}}, WrapTM{A: textMarshalerAny{V: []int{2}}})
	if !strings.Contains(gotSlice, ".A:") || !strings.Contains(gotSlice, "[]int{1}") || !strings.Contains(gotSlice, "[]int{2}") {
		t.Fatalf("unexpected TextMarshaler slice diff:\n%s", gotSlice)
	}
	gotMap := valfmt.Diff(WrapTM{A: textMarshalerAny{V: map[string]int{"a": 1}}}, WrapTM{A: textMarshalerAny{V: map[string]int{"a": 2}}})
	if !strings.Contains(gotMap, ".A:") {
		t.Fatalf("unexpected TextMarshaler map diff:\n%s", gotMap)
	}

	// 2. Huge 1 MiB Error() values must stay bounded well below 16 KiB.
	type WrapErr struct{ E error }
	bigA := errors.New(strings.Repeat("a", 1<<20))
	bigB := errors.New(strings.Repeat("b", 1<<20))
	gotHuge := valfmt.Diff(WrapErr{E: bigA}, WrapErr{E: bigB})
	if len(gotHuge) > 16*1024 {
		t.Fatalf("Diff output exceeded byte budget on 1MiB errors: len=%d", len(gotHuge))
	}
	if !strings.Contains(gotHuge, ".E:") {
		t.Fatalf("expected .E diff line, got:\n%s", gotHuge)
	}

	// 3. Large map (>128 keys) produces 100% deterministic summary across 100 runs.
	m1 := make(map[int]int, 1000)
	m2 := make(map[int]int, 1000)
	for i := range 1000 {
		m1[i] = i
		m2[i] = i
	}
	m2[500] = -1
	firstBig := valfmt.Diff(m1, m2)
	if !strings.Contains(firstBig, "map diff omitted") {
		t.Fatalf("expected deterministic large-map summary, got:\n%s", firstBig)
	}
	for range 100 {
		if got := valfmt.Diff(m1, m2); got != firstBig {
			t.Fatalf("non-deterministic large-map diff:\nfirst:\n%s\ngot:\n%s", firstBig, got)
		}
	}

	// 4. Colliding formatted keys (distinct *int pointers with same value, and int vs int64 in map[any]int)
	//    must produce 100% deterministic output across 50 runs.
	p1, p2, p3 := 1, 1, 1
	pm1 := map[*int]int{&p1: 10, &p2: 20}
	pm2 := map[*int]int{&p3: 30}
	firstPtr := valfmt.Diff(pm1, pm2)
	for range 50 {
		if got := valfmt.Diff(pm1, pm2); got != firstPtr {
			t.Fatalf("non-deterministic pointer-key map diff:\nfirst:\n%s\ngot:\n%s", firstPtr, got)
		}
	}
	if strings.Contains(firstPtr, "0x") {
		t.Fatalf("pointer-key map diff leaked 0x address:\n%s", firstPtr)
	}

	am1 := map[any]int{int(1): 10, int64(1): 20}
	am2 := map[any]int{int(1): 11, int64(1): 22}
	firstAny := valfmt.Diff(am1, am2)
	for range 50 {
		if got := valfmt.Diff(am1, am2); got != firstAny {
			t.Fatalf("non-deterministic any-key map diff:\nfirst:\n%s\ngot:\n%s", firstAny, got)
		}
	}

	// 5. Equal TextMarshaler struct wrapping map[*int]int with colliding dereferenced values must
	//    ALWAYS produce empty diff (zero false diffs across 200 runs).
	a1, b1 := 1, 1
	tmCol := WrapTM{A: textMarshalerAny{V: map[*int]int{&a1: 2, &b1: 3}}}
	for range 200 {
		if got := valfmt.Diff(tmCol, tmCol); got != "" {
			t.Fatalf("false diff on identical TextMarshaler map[*int]int:\n%s", got)
		}
	}

	// 6. Equal 200-key maps (>128 limit) must stay silent ("").
	eq1 := make(map[int]int, 200)
	eq2 := make(map[int]int, 200)
	for i := range 200 {
		eq1[i] = i
		eq2[i] = i
	}
	if got := valfmt.Diff(eq1, eq2); got != "" {
		t.Fatalf("expected empty diff on identical 200-key maps, got:\n%s", got)
	}

	// 7. 1 MiB NUL error stays bounded after quoting, and multi-byte UTF-8 truncation stays valid UTF-8.
	nulErr := errors.New(strings.Repeat("\x00", 1<<20))
	if f := valfmt.Format(nulErr); len(f) > 5000 {
		t.Fatalf("Format(1MiB NUL error) exceeded cap: len=%d", len(f))
	}
	type WrapStr struct{ S string }
	krA := WrapStr{S: strings.Repeat("가", 5000)}
	krB := WrapStr{S: strings.Repeat("나", 5000)}
	gotKR := valfmt.Diff(krA, krB)
	if !utf8.ValidString(gotKR) {
		t.Fatalf("Diff produced invalid UTF-8 when truncating multi-byte runes")
	}

	// 8. Unexported []byte fields differing past index 64 must still be detected by Diff.
	type PrivBytesWrap struct{ data []byte }
	bA := make([]byte, 80)
	bB := make([]byte, 80)
	bB[70] = 1
	if got := valfmt.Diff(PrivBytesWrap{data: bA}, PrivBytesWrap{data: bB}); got == "" {
		t.Fatal("expected non-empty diff for unexported []byte differing at index 70")
	}
}
