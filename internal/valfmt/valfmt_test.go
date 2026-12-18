package valfmt_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/ironpark/homun/internal/valfmt"
)

type ptrStringer struct {
	label string
}

func (p *ptrStringer) String() string {
	return "ptr:" + p.label
}

type structStringerOnly struct {
	X int
}

func (s structStringerOnly) String() string {
	return "should-not-use-for-plain-struct"
}

type textAndStringer struct {
	raw *int
}

func (t textAndStringer) MarshalText() ([]byte, error) {
	return []byte(t.String()), nil
}

func (t textAndStringer) String() string {
	if t.raw == nil {
		return "empty-id"
	}
	return fmt.Sprintf("id-%d", *t.raw)
}

type colorEnum int

func (c colorEnum) String() string {
	switch c {
	case 1:
		return "red"
	default:
		return "unknown"
	}
}

type cyclicPtr *cyclicPtr

func TestFormatBasicAndNil(t *testing.T) {
	if got := valfmt.Format(nil); got != "<nil>" {
		t.Fatalf("Format(nil) = %q, want <nil>", got)
	}
	if got := valfmt.Format(42); got != "42" {
		t.Fatalf("Format(42) = %q, want 42", got)
	}
	if got := valfmt.Format("hello"); got != `"hello"` {
		t.Fatalf("Format(\"hello\") = %q, want \"hello\"", got)
	}
	if got := valfmt.Format(struct{ A int }{A: 7}); got != "struct { A int }{A:7}" {
		t.Fatalf("Format(struct) = %q", got)
	}
}

func TestFormatPointersAndDepthBound(t *testing.T) {
	var nilInt *int
	if got := valfmt.Format(nilInt); got != "(*int)(nil)" {
		t.Fatalf("Format(nil *int) = %q, want (*int)(nil)", got)
	}

	var nilStringer *ptrStringer
	if got := valfmt.Format(nilStringer); got != "(*valfmt_test.ptrStringer)(nil)" {
		t.Fatalf("Format(nil *ptrStringer) = %q", got)
	}

	ps := &ptrStringer{label: "ok"}
	if got := valfmt.Format(ps); got != "ptr:ok (*valfmt_test.ptrStringer)" {
		t.Fatalf("Format(&ptrStringer) = %q", got)
	}

	n := 9
	p1 := &n
	p2 := &p1
	if got := valfmt.Format(p2); got != "&&9" {
		t.Fatalf("Format(&&9) = %q, want &&9", got)
	}

	// Self-referential pointer must break immediately via active-path cycle detection.
	var c cyclicPtr
	c = &c
	got := valfmt.Format(c)
	if !strings.Contains(got, "<cycle>") {
		t.Fatalf("Format(cyclicPtr) = %q, want <cycle>", got)
	}

	// Non-cyclic deep pointer chain must still stop cleanly at maxDepth (8).
	type node struct{ next *node }
	head := &node{}
	cur := head
	for range 12 {
		cur.next = &node{}
		cur = cur.next
	}
	gotDeep := valfmt.Format(head)
	if !strings.Contains(gotDeep, "(...)") && !strings.Contains(gotDeep, "{...}") {
		t.Fatalf("Format(deep linked list) = %q, want depth truncation", gotDeep)
	}
}

func TestFormatTimeAndBytes(t *testing.T) {
	tm := time.Date(2026, 4, 15, 12, 34, 56, 789000000, time.UTC)
	if got := valfmt.Format(tm); got != "2026-04-15T12:34:56.789Z" {
		t.Fatalf("Format(time.Time) = %q", got)
	}

	var nilBytes []byte
	if got := valfmt.Format(nilBytes); got != "[]byte(nil)" {
		t.Fatalf("Format(nil []byte) = %q", got)
	}
	if got := valfmt.Format([]byte("abc")); got != `[]byte("abc")` {
		t.Fatalf("Format(valid UTF-8 []byte) = %q", got)
	}
	invalid := []byte{0xff, 0xfe, 0x01}
	if got := valfmt.Format(invalid); got != "[]byte{0xff, 0xfe, 0x1}" {
		t.Fatalf("Format(invalid UTF-8 []byte) = %q", got)
	}
}

func TestFormatTextMarshalerAndStringer(t *testing.T) {
	addr := netip.MustParseAddr("192.0.2.10")
	gotAddr := valfmt.Format(addr)
	if gotAddr != "192.0.2.10 (netip.Addr)" {
		t.Fatalf("Format(netip.Addr) = %q", gotAddr)
	}
	if strings.Contains(gotAddr, "0x") {
		t.Fatalf("netip.Addr leaked pointer address: %q", gotAddr)
	}

	v := 77
	ts := textAndStringer{raw: &v}
	gotTS := valfmt.Format(ts)
	if gotTS != "id-77 (valfmt_test.textAndStringer)" {
		t.Fatalf("Format(textAndStringer) = %q", gotTS)
	}
	if strings.Contains(gotTS, "0x") {
		t.Fatalf("textAndStringer leaked pointer address: %q", gotTS)
	}

	// Non-struct fmt.Stringer uses String().
	if got := valfmt.Format(5 * time.Second); got != "5s (time.Duration)" {
		t.Fatalf("Format(time.Duration) = %q", got)
	}
	if got := valfmt.Format(colorEnum(1)); got != "red (valfmt_test.colorEnum)" {
		t.Fatalf("Format(colorEnum) = %q", got)
	}

	// Plain struct implementing only fmt.Stringer (not TextMarshaler) uses %#v.
	if got := valfmt.Format(structStringerOnly{X: 3}); got != "valfmt_test.structStringerOnly{X:3}" {
		t.Fatalf("Format(structStringerOnly) = %q", got)
	}
}

func TestFormatFuncAndChanNoAddressLeak(t *testing.T) {
	fn := func(x int) int { return x + 1 }
	if got := valfmt.Format(fn); got != "<func>" {
		t.Fatalf("Format(func) = %q, want <func>", got)
	}
	var nilFn func()
	if got := valfmt.Format(nilFn); got != "<func>" {
		t.Fatalf("Format(nil func) = %q, want <func>", got)
	}

	ch := make(chan int, 1)
	if got := valfmt.Format(ch); got != "<chan>" {
		t.Fatalf("Format(chan) = %q, want <chan>", got)
	}
	var nilCh chan string
	if got := valfmt.Format(nilCh); got != "<chan>" {
		t.Fatalf("Format(nil chan) = %q, want <chan>", got)
	}

	// Pointer to func / chan dereferences cleanly without leaking address.
	pFn := &fn
	if got := valfmt.Format(pFn); got != "&<func>" {
		t.Fatalf("Format(&func) = %q, want &<func>", got)
	}
	pCh := &ch
	if got := valfmt.Format(pCh); got != "&<chan>" {
		t.Fatalf("Format(&chan) = %q, want &<chan>", got)
	}
}

type panicStringer struct{}

func (panicStringer) String() string { panic("stringer boom") }

type panicError struct{}

func (panicError) Error() string { panic("error boom") }

type panicPtrStringer struct{}

func (panicPtrStringer) String() string { panic(new(int)) }

type panicCyclicMapStringer struct{}

func (panicCyclicMapStringer) String() string {
	m := map[string]any{}
	m["self"] = m
	panic(m)
}

func TestFormatCyclicContainersNoStackOverflow(t *testing.T) {
	m := map[string]any{}
	m["self"] = m
	gotMap := valfmt.Format(m)
	if !strings.Contains(gotMap, "<cycle>") {
		t.Fatalf("expected cycle-broken map, got %q", gotMap)
	}

	s := make([]any, 1)
	s[0] = s
	gotSlice := valfmt.Format(s)
	if !strings.Contains(gotSlice, "<cycle>") {
		t.Fatalf("expected cycle-broken slice, got %q", gotSlice)
	}

	// Wide self-referential slice must break immediately in O(width), never 64^8 blowup.
	wide := make([]any, 16)
	for i := range wide {
		wide[i] = wide
	}
	gotWide := valfmt.Format(wide)
	if len(gotWide) > 2048 || !strings.Contains(gotWide, "<cycle>") {
		t.Fatalf("wide self-referential slice blew up: len=%d sample=%q", len(gotWide), gotWide[:min(len(gotWide), 120)])
	}

	// Non-cyclic exponential DAG must stay bounded by total node/byte budgets.
	dag := []any{1, 2, 3, 4}
	for range 8 {
		next := make([]any, 8)
		for i := range next {
			next[i] = dag
		}
		dag = next
	}
	gotDAG := valfmt.Format(dag)
	if len(gotDAG) > 16384 || !strings.Contains(gotDAG, "...") {
		t.Fatalf("exponential DAG was not budget-capped: len=%d", len(gotDAG))
	}

	// Self-referential map with colliding formatted keys (*int pointing to equal values) must
	// preserve active-path cycle tracking during tie-break sorting and terminate with <cycle>.
	a, b := 1, 1
	cm := map[*int]any{}
	cm[&a] = cm
	cm[&b] = cm
	first := valfmt.Format(cm)
	if !strings.Contains(first, "<cycle>") || strings.Contains(first, "0x") {
		t.Fatalf("expected deterministic address-free <cycle> for colliding cyclic map, got %q", first)
	}
	for range 20 {
		if got := valfmt.Format(cm); got != first {
			t.Fatalf("colliding cyclic map formatting was nondeterministic:\n  first=%q\n  got  =%q", first, got)
		}
	}
	cm2 := map[*int]any{}
	cm2[&a] = cm2
	cm2[&b] = 99
	if d := valfmt.Diff(cm, cm2); strings.Contains(d, "0x") {
		t.Fatalf("Diff on colliding cyclic maps leaked heap address: %q", d)
	}

	// Wide colliding cyclic map (64 keys) must still emit actual <cycle> entries rather than
	// exhausting the main output budget during tie-breaking and collapsing to T{...}.
	wideColl := map[*int]any{}
	for range 64 {
		k := new(int)
		*k = 1
		wideColl[k] = wideColl
	}
	gotWideColl := valfmt.Format(wideColl)
	if !strings.Contains(gotWideColl, "<cycle>") || strings.Contains(gotWideColl, "0x") {
		t.Fatalf("expected wide colliding cyclic map to emit <cycle> entries, got %q", gotWideColl)
	}

	// Colliding pointer keys whose truncated value strings ALSO tie ([96]int sharing [0..63])
	// must still produce 100% deterministic Diff output across repeated runs.
	k1, k2 := new(int), new(int)
	*k1, *k2 = 1, 1
	var zero96, arrA, arrB [96]int
	for i := 64; i < 80; i++ {
		arrA[i] = 1
	}
	for i := 80; i < 96; i++ {
		arrB[i] = 1
	}
	ref96 := map[*int][96]int{k1: zero96, k2: zero96}
	cand96 := map[*int][96]int{k1: arrA, k2: arrB}
	firstDiff := valfmt.Diff(ref96, cand96)
	if !strings.Contains(firstDiff, "[64]: 0 != 1") {
		t.Fatalf("expected deterministic [64] diff first, got:\n%s", firstDiff)
	}
	for range 100 {
		if got := valfmt.Diff(ref96, cand96); got != firstDiff {
			t.Fatalf("nondeterministic Diff on colliding truncated-value map:\n--- first ---\n%s\n--- got ---\n%s", firstDiff, got)
		}
	}
}

func TestFormatNestedErrorsPointersAndPanics(t *testing.T) {
	type res struct {
		N   int
		Err error
		Ch  chan int
		Fn  func()
		Ptr *int
	}
	v := 42
	wrapped := fmt.Errorf("write failed: %w", io.ErrShortWrite)
	got := valfmt.Format(res{
		N:   1,
		Err: wrapped,
		Ch:  make(chan int),
		Fn:  func() {},
		Ptr: &v,
	})
	if strings.Contains(got, "0x") {
		t.Fatalf("nested struct leaked heap address: %q", got)
	}
	if !strings.Contains(got, `Err:error("write failed: short write")`) {
		t.Fatalf("expected readable error text, got %q", got)
	}
	if !strings.Contains(got, "Ch:<chan>") || !strings.Contains(got, "Fn:<func>") || !strings.Contains(got, "Ptr:&42") {
		t.Fatalf("expected clean nested chan/func/ptr formatting, got %q", got)
	}

	// Slice and map of pointers must not leak heap addresses.
	a, b := 1, 2
	gotSlice := valfmt.Format([]*int{&a, &b, nil})
	if gotSlice != "[]*int{&1, &2, (*int)(nil)}" {
		t.Fatalf("Format([]*int) = %q", gotSlice)
	}
	gotMap := valfmt.Format(map[string]*int{"b": &b, "a": &a})
	if gotMap != `map[string]*int{"a":&1, "b":&2}` {
		t.Fatalf("Format(map[string]*int) = %q", gotMap)
	}

	// Panicking Stringer/Error must recover cleanly without crashing or leaking pointer addresses.
	var ps *panicStringer = &panicStringer{}
	if gotPS := valfmt.Format(ps); !strings.Contains(gotPS, "<panic: string>") {
		t.Fatalf("expected recovered stringer panic, got %q", gotPS)
	}
	if gotPE := valfmt.Format(panicError{}); !strings.Contains(gotPE, "<panic: string>") {
		t.Fatalf("expected recovered error panic, got %q", gotPE)
	}
	if gotPtrPanic := valfmt.Format(&panicPtrStringer{}); !strings.Contains(gotPtrPanic, "<panic: *int>") || strings.Contains(gotPtrPanic, "0x") {
		t.Fatalf("expected address-free pointer panic format, got %q", gotPtrPanic)
	}
	if gotCyclicPanic := valfmt.Format(&panicCyclicMapStringer{}); !strings.Contains(gotCyclicPanic, "<panic: map[string]interface {}>") || strings.Contains(gotCyclicPanic, "0x") {
		t.Fatalf("expected safe cyclic-map panic format, got %q", gotCyclicPanic)
	}
	if gotSimple := valfmt.Format(errors.New("plain err")); gotSimple != `error("plain err")` {
		t.Fatalf("Format(errors.New) = %q", gotSimple)
	}
}

func TestFormatAndDiffUnexportedWellKnownStdlibTypes(t *testing.T) {
	type unexportedStdlib struct {
		ep   netip.AddrPort
		addr netip.Addr
		pfx  netip.Prefix
		at   time.Time
		ttl  time.Duration
		id   uuid.UUID
	}
	type nestedWrap struct {
		inner unexportedStdlib
	}

	u1 := uuid.UUID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x47, 0x08, 0x89, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	u2 := uuid.UUID{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x40, 0x11, 0x82, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	v1 := unexportedStdlib{
		ep:   netip.MustParseAddrPort("127.0.0.1:8080"),
		addr: netip.MustParseAddr("10.0.0.1"),
		pfx:  netip.MustParsePrefix("192.168.1.0/24"),
		at:   time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC),
		ttl:  5 * time.Second,
		id:   u1,
	}
	v2 := unexportedStdlib{
		ep:   netip.MustParseAddrPort("127.0.0.1:9090"),
		addr: netip.MustParseAddr("10.0.0.2"),
		pfx:  netip.MustParsePrefix("192.168.2.0/24"),
		at:   time.Date(2026, 12, 18, 4, 5, 6, 0, time.UTC),
		ttl:  10 * time.Second,
		id:   u2,
	}

	// Both value and pointer, nested structs, and arrays must format cleanly with zero internal leaks.
	for _, sample := range []any{v1, &v1, nestedWrap{inner: v1}, [1]unexportedStdlib{v1}} {
		got := valfmt.Format(sample)
		for _, want := range []string{
			"127.0.0.1:8080 (netip.AddrPort)",
			"10.0.0.1 (netip.Addr)",
			"192.168.1.0/24 (netip.Prefix)",
			"2026-12-18T01:02:03Z",
			"5s (time.Duration)",
			u1.String() + " (uuid.UUID)",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("Format(%T) missing %q:\n  got=%s", sample, want, got)
			}
		}
		for _, forbid := range []string{"uint128", "unique.Handle", "0x"} {
			if strings.Contains(got, forbid) {
				t.Fatalf("Format(%T) leaked internal detail %q:\n  got=%s", sample, forbid, got)
			}
		}
	}

	// Equal structs with unexported well-known fields must diff to "".
	if d := valfmt.Diff(v1, v1); d != "" {
		t.Fatalf("expected empty Diff for equal unexported stdlib structs, got:\n%s", d)
	}
	// Differing unexported well-known fields must produce concise atomic field lines.
	diffOut := valfmt.Diff(v1, v2)
	for _, want := range []string{
		".ep: 127.0.0.1:8080 (netip.AddrPort) != 127.0.0.1:9090 (netip.AddrPort)",
		".addr: 10.0.0.1 (netip.Addr) != 10.0.0.2 (netip.Addr)",
		".pfx: 192.168.1.0/24 (netip.Prefix) != 192.168.2.0/24 (netip.Prefix)",
		".at: 2026-12-18T01:02:03Z != 2026-12-18T04:05:06Z",
		".ttl: 5s (time.Duration) != 10s (time.Duration)",
		".id: " + u1.String() + " (uuid.UUID) != " + u2.String() + " (uuid.UUID)",
	} {
		if !strings.Contains(diffOut, want) {
			t.Fatalf("Diff missing %q:\n%s", want, diffOut)
		}
	}
	if strings.Contains(diffOut, "uint128") || strings.Contains(diffOut, "unique.Handle") {
		t.Fatalf("Diff leaked internal netip representation:\n%s", diffOut)
	}

	// Unexported interface (any) and map containers holding well-known stdlib types must also
	// format and diff cleanly without leaking internal fields.
	type unexportedContainers struct {
		i any
		m map[netip.Addr]unexportedStdlib
	}
	c1 := unexportedContainers{
		i: v1,
		m: map[netip.Addr]unexportedStdlib{v1.addr: v1},
	}
	c2 := unexportedContainers{
		i: v2,
		m: map[netip.Addr]unexportedStdlib{v1.addr: v2},
	}
	gotC := valfmt.Format(c1)
	for _, want := range []string{"127.0.0.1:8080 (netip.AddrPort)", "10.0.0.1 (netip.Addr)", "2026-12-18T01:02:03Z"} {
		if !strings.Contains(gotC, want) {
			t.Fatalf("Format(unexportedContainers) missing %q:\n  got=%s", want, gotC)
		}
	}
	for _, forbid := range []string{"uint128", "unique.Handle", "wall:", "0x"} {
		if strings.Contains(gotC, forbid) {
			t.Fatalf("Format(unexportedContainers) leaked %q:\n  got=%s", forbid, gotC)
		}
	}
	diffC := valfmt.Diff(c1, c2)
	for _, want := range []string{
		".i.ep: 127.0.0.1:8080 (netip.AddrPort) != 127.0.0.1:9090 (netip.AddrPort)",
		".m[10.0.0.1 (netip.Addr)].at: 2026-12-18T01:02:03Z != 2026-12-18T04:05:06Z",
	} {
		if !strings.Contains(diffC, want) {
			t.Fatalf("Diff(unexportedContainers) missing %q:\n%s", want, diffC)
		}
	}
	for _, forbid := range []string{"uint128", "unique.Handle", "wall:", "0x"} {
		if strings.Contains(diffC, forbid) {
			t.Fatalf("Diff(unexportedContainers) leaked %q:\n%s", forbid, diffC)
		}
	}

	// Regression guard: descending through unexported struct fields MUST NOT invoke arbitrary
	// user String()/Error()/MarshalText() methods.
	var called int
	type outerWithPrivateUser struct {
		u privateUserStringer
		a any
	}
	priv := outerWithPrivateUser{
		u: privateUserStringer{calls: &called, tag: "secret"},
		a: privateUserStringer{calls: &called, tag: "secret2"},
	}
	_ = valfmt.Format(priv)
	_ = valfmt.Diff(priv, outerWithPrivateUser{
		u: privateUserStringer{calls: &called, tag: "other"},
		a: privateUserStringer{calls: &called, tag: "other2"},
	})
	if called != 0 {
		t.Fatalf("unexported user Stringer was invoked %d times (must remain 0)", called)
	}
}

type privateUserStringer struct {
	calls *int
	tag   string
}

func (p privateUserStringer) String() string {
	if p.calls != nil {
		*p.calls++
	}
	return "SHOULD_NOT_CALL:" + p.tag
}

func (p privateUserStringer) Error() string {
	return p.String()
}

func (p privateUserStringer) MarshalText() ([]byte, error) {
	return []byte(p.String()), nil
}

func TestFormatNaNMapKeysAndBoundedBytes(t *testing.T) {
	// 1. NaN map keys must format their real value (not <nil>) and tie-break deterministically.
	nanMap := map[float64]int{math.NaN(): 42}
	if got := valfmt.Format(nanMap); got != "map[float64]int{NaN:42}" {
		t.Fatalf("Format(NaN map) = %q, want map[float64]int{NaN:42}", got)
	}
	multiNaN := map[float64]int{math.NaN(): 10, math.NaN(): 20}
	for range 20 {
		if got := valfmt.Format(multiNaN); got != "map[float64]int{NaN:10, NaN:20}" {
			t.Fatalf("Format(multi NaN map) = %q, want deterministic NaN:10, NaN:20", got)
		}
	}

	// 2. []byte NUL and invalid UTF-8 slices stay bounded under 8 KiB.
	nulBytes := make([]byte, 4096)
	if got := valfmt.Format(nulBytes); len(got) > 5000 {
		t.Fatalf("Format(4KiB NUL []byte) exceeded budget: len=%d", len(got))
	}
	badBytes := make([]byte, 4096)
	for i := range badBytes {
		badBytes[i] = 0xff
	}
	if got := valfmt.Format(badBytes); len(got) > 5000 {
		t.Fatalf("Format(4KiB invalid UTF-8 []byte) exceeded budget: len=%d", len(got))
	}

	// 3. Multi-byte UTF-8 []byte > 4 KiB trims on rune boundary and stays valid UTF-8.
	krBytes := []byte(strings.Repeat("가", 2000)) // 6000 bytes
	gotKR := valfmt.Format(krBytes)
	if !utf8.ValidString(gotKR) || !strings.HasPrefix(gotKR, `[]byte("가`) {
		t.Fatalf("expected UTF-8 boundary truncation for []byte, got %q", gotKR[:min(len(gotKR), 64)])
	}

	// 4. Unexported []byte struct field formats as []byte("...").
	type hasPrivBytes struct{ b []byte }
	if got := valfmt.Format(hasPrivBytes{b: []byte("hi")}); got != `valfmt_test.hasPrivBytes{b:[]byte("hi")}` {
		t.Fatalf("Format(unexported []byte) = %q", got)
	}

	// 5. Wide compound-key map does not burn main budget and emit empty {...}.
	type compoundKey struct{ A, B, C, D int }
	wide := make(map[compoundKey]int, 90)
	for i := range 90 {
		wide[compoundKey{i, i + 1, i + 2, i + 3}] = i
	}
	gotWide := valfmt.Format(wide)
	if gotWide == "map[valfmt_test.compoundKey]int{...}" {
		t.Fatalf("wide compound-key map emitted empty truncated map: %q", gotWide)
	}
}
