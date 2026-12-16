package valfmt_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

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

	// Self-referential pointer must stop cleanly at depth >= 8 without infinite recursion.
	var c cyclicPtr
	c = &c
	got := valfmt.Format(c)
	if !strings.HasPrefix(got, "&&&&&&&&") || !strings.HasSuffix(got, "(...)") {
		t.Fatalf("Format(cyclicPtr) = %q, want 8 derefs then (...)", got)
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
