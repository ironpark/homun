package overlay

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"hash/fnv"
	"path/filepath"
)

// collectCovRewrites injects zero-newline `<covAlias>.Hit(<siteID>);` probes at
// function, branch, loop, and switch/select clause entries inside non-excluded functions
// (`init()`, `//go:nosplit`, and `//go:noescape` are skipped along with nested FuncLits).
func collectCovRewrites(
	file *ast.File,
	typesPkg *types.Package,
	src []byte,
	tf *token.File,
	origPath string,
	covAlias string,
	patches []bytePatch,
) ([]bytePatch, bool) {
	excluded := collectExcludedFuncNodes(file)
	pkgPath := ""
	if typesPkg != nil {
		pkgPath = typesPkg.Path()
	}
	baseName := filepath.Base(origPath)
	seenOffsets := make(map[int]bool)
	used := false

	emitHit := func(pos token.Pos) {
		if !pos.IsValid() {
			return
		}
		off := tf.Offset(pos) + 1
		if off <= 0 || off > len(src) || seenOffsets[off] {
			return
		}
		seenOffsets[off] = true
		h := fnv.New32a()
		_, _ = h.Write([]byte(pkgPath))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(baseName))
		_, _ = h.Write([]byte{0})
		var buf [4]byte
		buf[0] = byte(off)
		buf[1] = byte(off >> 8)
		buf[2] = byte(off >> 16)
		buf[3] = byte(off >> 24)
		_, _ = h.Write(buf[:])
		siteID := h.Sum32() & 0xffff

		patches = append(patches, bytePatch{
			start: off,
			end:   off,
			order: patchOrderCovPrefix,
			repl:  fmt.Sprintf("%s.Hit(%d);", covAlias, siteID),
		})
		used = true
	}

	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.FuncDecl:
			if excluded[node] || node.Body == nil {
				return
			}
			emitHit(node.Body.Lbrace)
		case *ast.FuncLit:
			if node.Body != nil {
				emitHit(node.Body.Lbrace)
			}
		case *ast.IfStmt:
			if node.Body != nil {
				emitHit(node.Body.Lbrace)
			}
			if elseBlk, ok := node.Else.(*ast.BlockStmt); ok && elseBlk != nil {
				emitHit(elseBlk.Lbrace)
			}
		case *ast.ForStmt:
			if node.Body != nil {
				emitHit(node.Body.Lbrace)
			}
		case *ast.RangeStmt:
			if node.Body != nil {
				emitHit(node.Body.Lbrace)
			}
		case *ast.CaseClause:
			emitHit(node.Colon)
		case *ast.CommClause:
			emitHit(node.Colon)
		}

		ast.Inspect(n, func(child ast.Node) bool {
			if child == n {
				return true
			}
			if child == nil {
				return false
			}
			walk(child)
			return false
		})
	}

	walk(file)
	return patches, used
}
