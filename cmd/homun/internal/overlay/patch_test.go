package overlay

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestApplyBytePatchesOrderingAndTieBreaking(t *testing.T) {
	// 1. Multiple zero-width wrappers at identical (start, order, end) must match
	//    the descending-splice behavior: later-appended wrapper appears on the LEFT.
	src := []byte("x")
	got := string(applyBytePatches(src, []bytePatch{
		{start: 0, end: 0, order: patchOrderExprOpen, repl: "A("},
		{start: 0, end: 0, order: patchOrderExprOpen, repl: "B("},
		{start: 1, end: 1, order: patchOrderExprClose, repl: ")"},
		{start: 1, end: 1, order: patchOrderExprClose, repl: ")"},
	}))
	if got != "B(A(x))" {
		t.Fatalf("same-offset wrapper order = %q, want %q", got, "B(A(x))")
	}

	// 2. Distinct order constants at the same offset:
	//    patchOrderExprClose (-20) < patchOrderStmtPrefix (-10) < patchOrderExprOpen (-5) < patchOrderDefault (0).
	got2 := string(applyBytePatches([]byte("val"), []bytePatch{
		{start: 0, end: 3, order: patchOrderDefault, repl: "NEW"},
		{start: 0, end: 0, order: patchOrderExprOpen, repl: "OPEN("},
		{start: 0, end: 0, order: patchOrderStmtPrefix, repl: "PFX;"},
		{start: 0, end: 0, order: patchOrderExprClose, repl: ")CLOSE"},
	}))
	if got2 != ")CLOSEPFX;OPEN(NEW" {
		t.Fatalf("order precedence = %q, want %q", got2, ")CLOSEPFX;OPEN(NEW")
	}

	// 3. Large patch count linear-time sanity check.
	const n = 10_000
	var b strings.Builder
	patches := make([]bytePatch, 0, n)
	for i := range n {
		off := b.Len()
		b.WriteString("aa ")
		patches = append(patches, bytePatch{start: off, end: off + 2, order: patchOrderDefault, repl: fmt.Sprintf("b%d", i)})
	}
	res := applyBytePatches([]byte(b.String()), patches)
	if !bytes.HasPrefix(res, []byte("b0 b1 ")) || !bytes.HasSuffix(res, []byte(fmt.Sprintf("b%d ", n-1))) {
		t.Fatalf("large patch output unexpected prefix/suffix")
	}
}
