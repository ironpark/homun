package overlay

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"hash/fnv"
	"path/filepath"
)

// collectCovRewrites injects zero-newline `<covAlias>.Hit(<siteID>);` basic-block/edge probes
// at function, branch, loop, and switch/select clause entries AND wraps non-constant concrete
// integer/string comparison BinaryExprs with `<covAlias>.Cmp*(<siteID>, lhs, rhs)` CmpLog hooks
// inside non-excluded functions (`init()`, `//go:nosplit`, and `//go:noescape` are skipped).
func collectCovRewrites(
	file *ast.File,
	typesPkg *types.Package,
	info *types.Info,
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

	siteHash := func(off int, tag byte) uint32 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(pkgPath))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(baseName))
		_, _ = h.Write([]byte{tag})
		var buf [4]byte
		buf[0] = byte(off)
		buf[1] = byte(off >> 8)
		buf[2] = byte(off >> 16)
		buf[3] = byte(off >> 24)
		_, _ = h.Write(buf[:])
		return h.Sum32() & 0xffff
	}

	emitHit := func(pos token.Pos) {
		if !pos.IsValid() {
			return
		}
		off := tf.Offset(pos) + 1
		if off <= 0 || off > len(src) || seenOffsets[off] {
			return
		}
		seenOffsets[off] = true
		siteID := siteHash(off, 0)

		patches = append(patches, bytePatch{
			start: off,
			end:   off,
			order: patchOrderCovPrefix,
			repl:  fmt.Sprintf("%s.Hit(%d);", covAlias, siteID),
		})
		used = true
	}

	emitCmp := func(bin *ast.BinaryExpr) {
		if info == nil || bin == nil || !bin.Pos().IsValid() || !bin.OpPos.IsValid() || !bin.End().IsValid() {
			return
		}
		fnName, ok := classifyCmpBinaryExpr(bin, info)
		if !ok {
			return
		}
		exprStart := tf.Offset(bin.Pos())
		opStart := tf.Offset(bin.OpPos)
		opStr := bin.Op.String()
		opEnd := opStart + len(opStr)
		exprEnd := tf.Offset(bin.End())
		if exprStart < 0 || exprStart >= opStart || opStart >= opEnd || opEnd >= exprEnd || exprEnd > len(src) {
			return
		}
		if string(src[opStart:opEnd]) != opStr {
			return
		}
		lead := ""
		if exprStart > 0 && isIdentOrDigitByte(src[exprStart-1]) {
			lead = " "
		}
		siteID := siteHash(opStart, 1)
		patches = append(patches,
			bytePatch{
				start: exprStart,
				end:   exprStart,
				order: patchOrderExprOpen,
				repl:  fmt.Sprintf("%s%s.%s(%d, ", lead, covAlias, fnName, siteID),
			},
			bytePatch{
				start: opStart,
				end:   opEnd,
				order: patchOrderDefault,
				repl:  ", ",
			},
			bytePatch{
				start: exprEnd,
				end:   exprEnd,
				order: patchOrderExprClose,
				repl:  ")",
			},
		)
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
		case *ast.BinaryExpr:
			emitCmp(node)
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

type cmpOperandClass uint8

const (
	cmpOpUnsupported cmpOperandClass = iota
	cmpOpConcreteInt
	cmpOpConcreteStr
	cmpOpUntypedIntConst
	cmpOpUntypedStrConst
)

func classifyCmpOperand(tv types.TypeAndValue) (cmpOperandClass, types.Type) {
	if tv.Type == nil {
		return cmpOpUnsupported, nil
	}
	t := types.Unalias(tv.Type)
	if _, isTP := t.(*types.TypeParam); isTP {
		return cmpOpUnsupported, nil
	}
	if b, ok := t.(*types.Basic); ok {
		switch b.Kind() {
		case types.UntypedInt, types.UntypedRune:
			if tv.Value == nil {
				return cmpOpUnsupported, nil
			}
			return cmpOpUntypedIntConst, nil
		case types.UntypedString:
			if tv.Value == nil {
				return cmpOpUnsupported, nil
			}
			return cmpOpUntypedStrConst, nil
		default:
			if b.Info()&types.IsUntyped != 0 {
				return cmpOpUnsupported, nil
			}
			if b.Info()&types.IsInteger != 0 {
				return cmpOpConcreteInt, t
			}
			if b.Kind() == types.String {
				return cmpOpConcreteStr, t
			}
			return cmpOpUnsupported, nil
		}
	}
	if named, ok := t.(*types.Named); ok {
		if b, ok := named.Underlying().(*types.Basic); ok && b.Info()&types.IsUntyped == 0 {
			if b.Info()&types.IsInteger != 0 {
				return cmpOpConcreteInt, t
			}
			if b.Kind() == types.String {
				return cmpOpConcreteStr, t
			}
		}
	}
	return cmpOpUnsupported, nil
}

func classifyCmpBinaryExpr(bin *ast.BinaryExpr, info *types.Info) (string, bool) {
	var intFn, strFn string
	switch bin.Op {
	case token.EQL:
		intFn, strFn = "CmpEq", "CmpStrEq"
	case token.NEQ:
		intFn, strFn = "CmpNe", "CmpStrNe"
	case token.LSS:
		intFn = "CmpLt"
	case token.LEQ:
		intFn = "CmpLe"
	case token.GTR:
		intFn = "CmpGt"
	case token.GEQ:
		intFn = "CmpGe"
	default:
		return "", false
	}

	tv, ok := info.Types[bin]
	if !ok || tv.Value != nil || tv.Type == nil {
		return "", false
	}
	// Require predeclared/untyped bool result so defined boolean targets (e.g. `type MyBool bool; var b MyBool = x == 5`)
	// are never broken by typed `bool` returned from CmpEq/CmpStrEq.
	bt, ok := tv.Type.(*types.Basic)
	if !ok || (bt.Kind() != types.Bool && bt.Kind() != types.UntypedBool) {
		return "", false
	}

	tvX, okX := info.Types[bin.X]
	tvY, okY := info.Types[bin.Y]
	if !okX || !okY {
		return "", false
	}
	cx, tx := classifyCmpOperand(tvX)
	cy, ty := classifyCmpOperand(tvY)

	switch {
	case cx == cmpOpConcreteInt && cy == cmpOpConcreteInt:
		if types.Identical(tx, ty) {
			return intFn, true
		}
	case cx == cmpOpConcreteInt && cy == cmpOpUntypedIntConst:
		return intFn, true
	case cx == cmpOpUntypedIntConst && cy == cmpOpConcreteInt:
		return intFn, true
	case strFn != "" && cx == cmpOpConcreteStr && cy == cmpOpConcreteStr:
		if types.Identical(tx, ty) {
			return strFn, true
		}
	case strFn != "" && cx == cmpOpConcreteStr && cy == cmpOpUntypedStrConst:
		return strFn, true
	case strFn != "" && cx == cmpOpUntypedStrConst && cy == cmpOpConcreteStr:
		return strFn, true
	}
	return "", false
}

func isIdentOrDigitByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b >= 0x80
}
