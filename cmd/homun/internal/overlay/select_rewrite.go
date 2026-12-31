package overlay

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

type selectTarget struct {
	stmt      *ast.SelectStmt
	labeled   *ast.LabeledStmt // non-nil if immediately wrapped by `L: select { ... }`
	labelName string
}

type selectCommKind uint8

const (
	commDefault selectCommKind = iota
	commSend
	commRecvBare   // case <-ch:
	commRecvAssign // case v := <-ch:, case v, ok := <-ch:, case a[i()] = <-ch:, ...
)

type parsedSelectClause struct {
	cc        *ast.CommClause
	clauseIdx int // index in sel.Body.List (0..M-1)
	commIdx   int // index among comm clauses (0..N-1), -1 for default
	kind      selectCommKind

	chExpr   ast.Expr
	chType   types.Type
	rhsExpr  ast.Expr
	lhsExprs []ast.Expr
	tok      token.Token
}

// collectLowerableSelects identifies all non-excluded select statements with >= 2
// communication clauses that are safe to lower deterministically. A labeled select
// (`L: select { ... }`) targeted by `goto L` in the enclosing function falls back to
// raw Go `select` with existing clause-colon `Point()` hooks.
func collectLowerableSelects(
	file *ast.File,
	excludedFuncs map[*ast.FuncDecl]bool,
) (targets map[*ast.SelectStmt]*selectTarget, loweredClauses map[*ast.CommClause]bool) {
	targets = make(map[*ast.SelectStmt]*selectTarget)
	loweredClauses = make(map[*ast.CommClause]bool)
	labelOfSelect := make(map[*ast.SelectStmt]*ast.LabeledStmt)

	var walk func(n ast.Node, curGotos map[string]bool)
	walk = func(n ast.Node, curGotos map[string]bool) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.FuncDecl:
			if excludedFuncs[node] {
				return
			}
			if node.Body != nil {
				walk(node.Body, collectFuncGotoLabels(node.Body))
			}
			return
		case *ast.FuncLit:
			if node.Body != nil {
				walk(node.Body, collectFuncGotoLabels(node.Body))
			}
			return
		case *ast.LabeledStmt:
			if sel, ok := node.Stmt.(*ast.SelectStmt); ok {
				labelOfSelect[sel] = node
			}
		case *ast.SelectStmt:
			if node.Body != nil {
				commCount := 0
				for _, st := range node.Body.List {
					if cc, ok := st.(*ast.CommClause); ok && cc.Comm != nil {
						commCount++
					}
				}
				ls := labelOfSelect[node]
				hasGoto := ls != nil && ls.Label != nil && curGotos[ls.Label.Name]
				if commCount >= 2 && !hasGoto {
					st := &selectTarget{stmt: node}
					if ls != nil && ls.Label != nil {
						st.labeled = ls
						st.labelName = ls.Label.Name
					}
					targets[node] = st
					for _, stmt := range node.Body.List {
						if cc, ok := stmt.(*ast.CommClause); ok {
							loweredClauses[cc] = true
						}
					}
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == n {
				return true
			}
			if child == nil {
				return false
			}
			walk(child, curGotos)
			return false
		})
	}
	walk(file, nil)
	return targets, loweredClauses
}

func collectFuncGotoLabels(body *ast.BlockStmt) map[string]bool {
	gotos := make(map[string]bool)
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		if bs, ok := n.(*ast.BranchStmt); ok && bs.Tok == token.GOTO && bs.Label != nil {
			gotos[bs.Label.Name] = true
		}
		return true
	})
	return gotos
}

// rewriteSelectStmt lowers a multi-comm `select` statement into a Go-spec-compliant
// block with deterministic multi-ready case selection via `<schedAlias>.SelectStart(N)`,
// zero new `sched.Point()` calls (keeping only the single existing clause-body `Point()`),
// exact once-in-source-order evaluation of channel and send-RHS operands, delayed receive-LHS
// evaluation inside the chosen dispatch case, and exact line-number preservation.
func rewriteSelectStmt(
	fset *token.FileSet,
	file *ast.File,
	info *types.Info,
	target *selectTarget,
	selectID int,
	src []byte,
	tf *token.File,
	origPath string,
	schedAlias string,
	selectVarPrefix string,
	patches *[]bytePatch,
) error {
	sel := target.stmt
	if sel == nil || sel.Body == nil {
		return nil
	}

	clauses := make([]parsedSelectClause, 0, len(sel.Body.List))
	comms := make([]parsedSelectClause, 0, len(sel.Body.List))
	defaultIdx := -1

	for ci, stmt := range sel.Body.List {
		cc, ok := stmt.(*ast.CommClause)
		if !ok {
			continue
		}
		pc := parsedSelectClause{
			cc:        cc,
			clauseIdx: ci,
			commIdx:   -1,
		}
		if cc.Comm == nil {
			pc.kind = commDefault
			defaultIdx = ci
		} else {
			pc.commIdx = len(comms)
			switch comm := cc.Comm.(type) {
			case *ast.SendStmt:
				pc.kind = commSend
				pc.chExpr = comm.Chan
				pc.rhsExpr = comm.Value
			case *ast.ExprStmt:
				un, ok := ast.Unparen(comm.X).(*ast.UnaryExpr)
				if !ok || un.Op != token.ARROW {
					return nil
				}
				pc.kind = commRecvBare
				pc.chExpr = un.X
			case *ast.AssignStmt:
				if len(comm.Rhs) != 1 || len(comm.Lhs) < 1 || len(comm.Lhs) > 2 {
					return nil
				}
				un, ok := ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr)
				if !ok || un.Op != token.ARROW {
					return nil
				}
				pc.kind = commRecvAssign
				pc.chExpr = un.X
				pc.lhsExprs = comm.Lhs
				pc.tok = comm.Tok
			default:
				return nil
			}
			if tv, ok := info.Types[pc.chExpr]; ok {
				pc.chType = tv.Type
			}
			comms = append(comms, pc)
		}
		clauses = append(clauses, pc)
	}

	nComms := len(comms)
	if nComms < 2 {
		return nil
	}

	headerStart := tf.Offset(sel.Select)
	headerLine := fset.Position(sel.Select).Line
	if target.labeled != nil {
		headerStart = tf.Offset(target.labeled.Label.Pos())
		headerLine = fset.Position(target.labeled.Label.Pos()).Line
	}
	lbraceEnd := tf.Offset(sel.Body.Lbrace) + 1
	lbraceLine := fset.Position(sel.Body.Lbrace).Line
	rbraceStart := tf.Offset(sel.Body.Rbrace)
	rbraceEnd := rbraceStart + 1
	if headerStart < 0 || lbraceEnd <= headerStart || rbraceStart < lbraceEnd || rbraceEnd > len(src) {
		return nil
	}

	pfx := fmt.Sprintf("%s_%d", selectVarPrefix, selectID)
	chVar := func(k int) string { return fmt.Sprintf("%s_c%d", pfx, k) }
	svVar := func(k int) string { return fmt.Sprintf("%s_sv%d", pfx, k) }
	rvVar := func(k int) string { return fmt.Sprintf("%s_rv%d", pfx, k) }
	okVar := func(k int) string { return fmt.Sprintf("%s_ok%d", pfx, k) }
	chosenVar := pfx + "_chosen"
	startVar := pfx + "_start"
	kVar := pfx + "_k"
	abVar := pfx + "_ab"
	leaveVar := pfx + "_leave"

	// 1. Build header patch replacing `[headerStart, lbraceEnd)`:
	//    { <decls>; <poll loop>; <blocking fallback>; [L:] switch __chosen {
	var hdr strings.Builder
	hdr.WriteString("{ ")
	headerUsedLineDir := false

	for k, c := range comms {
		chStart := tf.Offset(c.chExpr.Pos())
		chEnd := tf.Offset(c.chExpr.End())
		chLine := fset.Position(c.chExpr.Pos()).Line
		rawCh := applySubPatches(src, chStart, chEnd, *patches)
		flatCh, ld, ok := flattenGoExprWithLines(rawCh, chLine, headerLine)
		if !ok {
			pos := fset.Position(c.chExpr.Pos())
			return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for select channel operand", origPath, pos.Line)
		}
		headerUsedLineDir = headerUsedLineDir || ld
		fmt.Fprintf(&hdr, "%s := %s; ", chVar(k), flatCh)

		switch c.kind {
		case commSend:
			rhsStart := tf.Offset(c.rhsExpr.Pos())
			rhsEnd := tf.Offset(c.rhsExpr.End())
			rhsLine := fset.Position(c.rhsExpr.Pos()).Line
			rawRhs := applySubPatches(src, rhsStart, rhsEnd, *patches)
			flatRhs, ld, ok := flattenGoExprWithLines(rawRhs, rhsLine, headerLine)
			if !ok {
				pos := fset.Position(c.rhsExpr.Pos())
				return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for select send operand", origPath, pos.Line)
			}
			headerUsedLineDir = headerUsedLineDir || ld
			fmt.Fprintf(&hdr, "%s := %s.ValFor(%s)(%s); ", svVar(k), schedAlias, chVar(k), flatRhs)
		case commRecvAssign:
			fmt.Fprintf(&hdr, "%s := %s.Zero(%s); ", rvVar(k), schedAlias, chVar(k))
			if len(c.lhsExprs) == 2 {
				// Use `(0 == 1)` rather than `var ... bool` so locally shadowed `bool`/`false` never break compilation.
				fmt.Fprintf(&hdr, "%s := (0 == 1); ", okVar(k))
			}
		}
	}

	// Deterministic multi-ready polling inside sched.Run; pure native select outside sched.Run
	// (avoiding nil-gap bias when running instrumented binaries outside sched.Run).
	fmt.Fprintf(&hdr, "%s := -1; if %s.Active() { %s := %s.SelectStart(%d); ", chosenVar, schedAlias, startVar, schedAlias, nComms)
	fmt.Fprintf(&hdr, "for %s := 0; %s < %d; %s++ { switch (%s + %s) %% %d { ", kVar, kVar, nComms, kVar, startVar, kVar, nComms)
	for k, c := range comms {
		fmt.Fprintf(&hdr, "case %d: select { ", k)
		writeSelectCaseArm(&hdr, c, chVar(k), svVar(k), rvVar(k), okVar(k), chosenVar)
		hdr.WriteString("default: }; ")
	}
	fmt.Fprintf(&hdr, "}; if %s >= 0 { break } }; ", chosenVar)

	if defaultIdx >= 0 {
		fmt.Fprintf(&hdr, "if %s < 0 { %s = %d } ", chosenVar, chosenVar, defaultIdx)
	} else {
		fmt.Fprintf(&hdr, "if %s < 0 { ", chosenVar)
		// Deterministically nil out later same-direction duplicate channel temps in rotation
		// order so blocking selects on aliased channels (including distinct defined channel
		// types with identical underlying element types) never fall back to random selection.
		if nComms <= 16 && !isIdentShadowed(file, info, sel.Pos(), "nil") {
			for i := range nComms {
				for j := i + 1; j < nComms; j++ {
					if sameSelectDir(comms[i].kind, comms[j].kind) && canCompareAndNilChan(comms[i].chType, comms[j].chType) {
						conv := "AsRecv"
						if comms[i].kind == commSend {
							conv = "AsSend"
						}
						fmt.Fprintf(&hdr,
							"if %s != nil && %s.%s(%s) == %s.%s(%s) { if (%d-%s+%d)%%%d < (%d-%s+%d)%%%d { %s = nil } else { %s = nil } }; ",
							chVar(i), schedAlias, conv, chVar(i), schedAlias, conv, chVar(j),
							i, startVar, nComms, nComms,
							j, startVar, nComms, nComms,
							chVar(j), chVar(i),
						)
					}
				}
			}
		}
		fmt.Fprintf(&hdr, "func() { %s, %s := %s.SelectEnterBlock(); defer %s(); select { ", abVar, leaveVar, schedAlias, leaveVar)
		for k, c := range comms {
			writeSelectCaseArm(&hdr, c, chVar(k), svVar(k), rvVar(k), okVar(k), chosenVar)
		}
		fmt.Fprintf(&hdr, "case <-%s: %s.SelectAbort(); } }() } ", abVar, schedAlias)
	}
	hdr.WriteString("} else { select { ")
	for k, c := range comms {
		writeSelectCaseArm(&hdr, c, chVar(k), svVar(k), rvVar(k), okVar(k), chosenVar)
	}
	if defaultIdx >= 0 {
		fmt.Fprintf(&hdr, "default: %s = %d; ", chosenVar, defaultIdx)
	}
	hdr.WriteString("} }; ")

	if target.labelName != "" {
		fmt.Fprintf(&hdr, "%s: ", target.labelName)
	}
	fmt.Fprintf(&hdr, "switch %s {", chosenVar)

	nlHeader := bytes.Count(src[headerStart:lbraceEnd], []byte("\n"))
	if nlHeader > 0 {
		hdr.WriteString("/*")
		hdr.WriteString(strings.Repeat("\n", nlHeader))
		hdr.WriteString("*/")
	}
	if headerUsedLineDir {
		fmt.Fprintf(&hdr, " /*line :%d:1*/", lbraceLine)
	}

	// 2. Build each clause header patch `[cc.Case, cc.Colon+1)` BEFORE dropping sub-patches
	//    inside `[cc.Case, cc.Colon)` so LHS expressions inherit inner rewrites cleanly.
	clausePatches := make([]bytePatch, 0, len(clauses))
	dropRanges := make([][2]int, 0, len(clauses))
	for ci, c := range clauses {
		caseStart := tf.Offset(c.cc.Case)
		colonPos := tf.Offset(c.cc.Colon)
		colonEnd := colonPos + 1
		if caseStart < 0 || colonPos < caseStart || colonEnd > len(src) {
			return nil
		}
		caseLine := fset.Position(c.cc.Case).Line
		colonLine := fset.Position(c.cc.Colon).Line
		clauseUsedLineDir := false

		var cb strings.Builder
		if ci == len(clauses)-1 {
			// Put the final clause under `default:` so terminating selects inside
			// value-returning functions never trigger Go's "missing return" error.
			cb.WriteString("default:")
		} else {
			fmt.Fprintf(&cb, "case %d:", ci)
		}

		// Yield BEFORE receive-LHS evaluation/assignment so the chosen case stays
		// serialized under the 1-token scheduler before touching user memory.
		fmt.Fprintf(&cb, " %s.Point();", schedAlias)

		if c.kind == commRecvAssign {
			tokStr := "="
			if c.tok == token.DEFINE {
				tokStr = ":="
			}
			l0Start := tf.Offset(c.lhsExprs[0].Pos())
			l0End := tf.Offset(c.lhsExprs[0].End())
			l0Line := fset.Position(c.lhsExprs[0].Pos()).Line
			rawL0 := applySubPatches(src, l0Start, l0End, *patches)
			flatL0, ld, ok := flattenGoExprWithLines(rawL0, l0Line, caseLine)
			if !ok {
				pos := fset.Position(c.lhsExprs[0].Pos())
				return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for select receive LHS", origPath, pos.Line)
			}
			clauseUsedLineDir = clauseUsedLineDir || ld

			if len(c.lhsExprs) == 1 {
				fmt.Fprintf(&cb, " %s %s %s;", flatL0, tokStr, rvVar(c.commIdx))
			} else {
				l1Start := tf.Offset(c.lhsExprs[1].Pos())
				l1End := tf.Offset(c.lhsExprs[1].End())
				l1Line := fset.Position(c.lhsExprs[1].Pos()).Line
				rawL1 := applySubPatches(src, l1Start, l1End, *patches)
				flatL1, ld, ok := flattenGoExprWithLines(rawL1, l1Line, caseLine)
				if !ok {
					pos := fset.Position(c.lhsExprs[1].Pos())
					return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for select receive ok LHS", origPath, pos.Line)
				}
				clauseUsedLineDir = clauseUsedLineDir || ld
				// `(__ok == (0 == 0))` yields an untyped bool assignable to any defined `~bool` type
				// without referencing `true`/`false` or spelling unnameable types.
				fmt.Fprintf(&cb, " %s, %s %s %s, (%s == (0 == 0));", flatL0, flatL1, tokStr, rvVar(c.commIdx), okVar(c.commIdx))
			}
		}

		nlClause := bytes.Count(src[caseStart:colonEnd], []byte("\n"))
		if nlClause > 0 {
			cb.WriteString("/*")
			cb.WriteString(strings.Repeat("\n", nlClause))
			cb.WriteString("*/")
		}
		if clauseUsedLineDir {
			fmt.Fprintf(&cb, " /*line :%d:1*/", colonLine)
		}

		clausePatches = append(clausePatches, bytePatch{
			start: caseStart,
			end:   colonEnd,
			order: patchOrderDefault,
			repl:  cb.String(),
		})
		// Drop patches strictly inside `[caseStart, colonPos)` (NOT `colonEnd`) so any zero-width
		// patch belonging to the first statement of the case body right after `:` is preserved.
		dropRanges = append(dropRanges, [2]int{caseStart, colonPos})
	}

	// 3. Drop consumed comm-clause sub-patches and append pinpoint select patches.
	for _, r := range dropRanges {
		dropPatchesInRange(patches, r[0], r[1])
	}
	*patches = append(*patches, bytePatch{
		start: headerStart,
		end:   lbraceEnd,
		order: patchOrderDefault,
		repl:  hdr.String(),
	})
	*patches = append(*patches, clausePatches...)
	*patches = append(*patches, bytePatch{
		start: rbraceStart,
		end:   rbraceEnd,
		order: patchOrderDefault,
		repl:  "} }",
	})
	return nil
}

func writeSelectCaseArm(buf *strings.Builder, c parsedSelectClause, chVar, svVar, rvVar, okVar, chosenVar string) {
	switch c.kind {
	case commSend:
		fmt.Fprintf(buf, "case %s <- %s: %s = %d; ", chVar, svVar, chosenVar, c.clauseIdx)
	case commRecvBare:
		fmt.Fprintf(buf, "case <-%s: %s = %d; ", chVar, chosenVar, c.clauseIdx)
	case commRecvAssign:
		if len(c.lhsExprs) == 2 {
			fmt.Fprintf(buf, "case %s, %s = <-%s: %s = %d; ", rvVar, okVar, chVar, chosenVar, c.clauseIdx)
		} else {
			fmt.Fprintf(buf, "case %s = <-%s: %s = %d; ", rvVar, chVar, chosenVar, c.clauseIdx)
		}
	}
}

func sameSelectDir(a, b selectCommKind) bool {
	if a == commSend && b == commSend {
		return true
	}
	return (a == commRecvBare || a == commRecvAssign) && (b == commRecvBare || b == commRecvAssign)
}

func canCompareAndNilChan(t1, t2 types.Type) bool {
	if t1 == nil || t2 == nil {
		return false
	}
	u1 := types.Unalias(t1)
	u2 := types.Unalias(t2)
	if _, isTP := u1.(*types.TypeParam); isTP {
		return false
	}
	if _, isTP := u2.(*types.TypeParam); isTP {
		return false
	}
	c1, ok1 := u1.Underlying().(*types.Chan)
	c2, ok2 := u2.Underlying().(*types.Chan)
	if !ok1 || !ok2 {
		return false
	}
	return types.Identical(c1.Elem(), c2.Elem())
}

func isIdentShadowed(file *ast.File, info *types.Info, pos token.Pos, name string) bool {
	if file == nil || info == nil {
		return true
	}
	fileScope := info.Scopes[file]
	if fileScope == nil {
		return false
	}
	cur := fileScope.Innermost(pos)
	if cur == nil {
		return false
	}
	_, obj := cur.LookupParent(name, pos)
	return obj != nil && obj != types.Universe.Lookup(name)
}
