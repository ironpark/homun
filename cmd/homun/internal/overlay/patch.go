package overlay

import (
	"bytes"
	"cmp"
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

const (
	patchOrderExprClose  = -20 // Zero-width close wrapper before a following token/span (e.g. `)` before `<-` in `<-c<-1`)
	patchOrderStmtPrefix = -10 // Statement prefix at boundary (e.g. `Point();` after `:` or `{`)
	patchOrderExprOpen   = -5  // Expression open wrapper at expr start (e.g. `SendTo(`)
	patchOrderDefault    = 0   // Standard span replacement (`start < end`) or import injection
)

type bytePatch struct {
	start int
	end   int
	order int
	repl  string
}

func appendSelectorRewrite(
	patches []bytePatch,
	tf *token.File,
	src []byte,
	node *ast.SelectorExpr,
	id *ast.Ident,
	alias, sym string,
	rewrittenIdents map[*ast.Ident]bool,
	used bool,
) ([]bytePatch, bool) {
	start := tf.Offset(node.Pos())
	end := tf.Offset(node.End())
	if start < 0 || end > len(src) || start >= end {
		return patches, used
	}
	repl := alias + "." + preserveNewlinesComment(src[start:end]) + sym
	patches = append(patches, bytePatch{
		start: start,
		end:   end,
		order: patchOrderDefault,
		repl:  repl,
	})
	rewrittenIdents[id] = true
	return patches, true
}

func preserveNewlinesComment(span []byte) string {
	if nlCount := bytes.Count(span, []byte("\n")); nlCount > 0 {
		return "/*" + strings.Repeat("\n", nlCount) + "*/"
	}
	return ""
}

func applyBytePatches(src []byte, patches []bytePatch) []byte {
	slices.SortStableFunc(patches, compareBytePatchesDesc)
	out := slices.Clone(src)
	for _, p := range patches {
		updated := make([]byte, 0, len(out)-(p.end-p.start)+len(p.repl))
		updated = append(updated, out[:p.start]...)
		updated = append(updated, p.repl...)
		updated = append(updated, out[p.end:]...)
		out = updated
	}
	return out
}

func applySubPatches(src []byte, baseStart, baseEnd int, allPatches []bytePatch) string {
	var sub []bytePatch
	for _, p := range allPatches {
		if p.start == baseStart && p.end == baseStart && p.order == patchOrderStmtPrefix {
			continue
		}
		if p.start >= baseStart && p.end <= baseEnd {
			sub = append(sub, bytePatch{
				start: p.start - baseStart,
				end:   p.end - baseStart,
				order: p.order,
				repl:  p.repl,
			})
		}
	}
	if len(sub) == 0 {
		return string(src[baseStart:baseEnd])
	}
	return string(applyBytePatches(src[baseStart:baseEnd], sub))
}

func dropPatchesInRange(patches *[]bytePatch, start, end int) {
	kept := (*patches)[:0]
	for _, p := range *patches {
		// Preserve statement-prefix hooks (e.g. `Point();` after `:` or `{`) sitting immediately
		// before `start`, since they belong to the enclosing clause/loop rather than this node.
		if p.start == start && p.end == start && p.order == patchOrderStmtPrefix {
			kept = append(kept, p)
			continue
		}
		if p.start >= start && p.end <= end {
			continue
		}
		kept = append(kept, p)
	}
	*patches = kept
}

func compareBytePatchesDesc(a, b bytePatch) int {
	if c := cmp.Compare(b.start, a.start); c != 0 {
		return c
	}
	if c := cmp.Compare(b.order, a.order); c != 0 {
		return c
	}
	return cmp.Compare(b.end, a.end)
}
