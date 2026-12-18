package overlay

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// collectSchedRewrites collects line-preserving AST byte patches for `-inject=sched`:
//   - `sync.{Mutex,RWMutex,WaitGroup,Once,OnceFunc,OnceValue,OnceValues}` qualifier swaps
//   - `runtime.Gosched` -> `__homun_sched.Yield`
//   - `context.AfterFunc` -> `__homun_sched.AfterFunc`
//   - `go func() { ... }()` and `go fn(args...)` -> `__homun_sched.Go(...)` with parent-evaluated `:=` hoisting
//   - `<-ch`, `v, ok := <-ch`, `ch <- v` -> `__homun_sched.{Recv,Recv2,SendTo}` (excluding `select` comm ops)
//   - `select` `CommClause` & `for range ch` body preemption points (`__homun_sched.Point();`)
//
// Assumes os/time qualifier patches have already been collected in `basePatches` so hoisted
// `go` statement arguments seamlessly inherit os/time/sync/channel rewrites with zero overlap.
func collectSchedRewrites(
	fset *token.FileSet,
	file *ast.File,
	info *types.Info,
	src []byte,
	tf *token.File,
	origPath string,
	syncAlias string,
	schedAlias string,
	goVarPrefix string,
	basePatches []bytePatch,
) (mergedPatches []bytePatch, usedSync bool, usedSched bool, rewrittenIdents map[*ast.Ident]bool, err error) {
	rewrittenIdents = make(map[*ast.Ident]bool)
	patches := slices.Clone(basePatches)

	// 1. Identify excluded function spans (`init()`, `//go:nosplit`, `//go:noescape`).
	excludedFuncs := collectExcludedFuncNodes(file)

	// 2. Identify `select` CommClause channel operations that must stay raw Go syntax,
	//    and comma-ok `v, ok := <-ch` / `var v, ok = <-ch` receives (including parenthesized forms).
	selectCommSkip := make(map[ast.Node]bool)
	commaOkOuter := make(map[*ast.UnaryExpr]ast.Expr)
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CommClause:
			if node.Comm != nil {
				selectCommSkip[node.Comm] = true
				switch comm := node.Comm.(type) {
				case *ast.SendStmt:
					selectCommSkip[comm] = true
				case *ast.ExprStmt:
					if un, ok := ast.Unparen(comm.X).(*ast.UnaryExpr); ok && un.Op == token.ARROW {
						selectCommSkip[un] = true
					}
				case *ast.AssignStmt:
					if len(comm.Rhs) == 1 {
						if un, ok := ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr); ok && un.Op == token.ARROW {
							selectCommSkip[un] = true
						}
					}
				}
			}
		case *ast.AssignStmt:
			if len(node.Lhs) == 2 && len(node.Rhs) == 1 {
				if un, ok := ast.Unparen(node.Rhs[0]).(*ast.UnaryExpr); ok && un.Op == token.ARROW {
					commaOkOuter[un] = node.Rhs[0]
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == 2 && len(node.Values) == 1 {
				if un, ok := ast.Unparen(node.Values[0]).(*ast.UnaryExpr); ok && un.Op == token.ARROW {
					commaOkOuter[un] = node.Values[0]
				}
			}
		}
		return true
	})

	// 3. First pass: collect all non-GoStmt sched patches (`sync.*`, `runtime.Gosched`,
	//    `context.AfterFunc`, `<-ch`, `ch <- v`, `select` / `for range ch` points) AND
	//    collect `go` statements in post-order (innermost first) for overlap-free hoisting.
	var (
		firstErr error
		goStmts  []*ast.GoStmt
	)

	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		if n == nil || firstErr != nil {
			return
		}
		if fd, ok := n.(*ast.FuncDecl); ok && excludedFuncs[fd] {
			// Still rewrite sync types in signature/body if needed, but skip concurrency hooks.
			rewriteSyncSelectorsOnly(fset, fd, info, src, tf, origPath, syncAlias, &patches, &usedSync, rewrittenIdents, &firstErr)
			return
		}

		switch node := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := node.X.(*ast.Ident); ok {
				if pkgName, ok := info.Uses[id].(*types.PkgName); ok && pkgName != nil && pkgName.Imported() != nil {
					impPath := pkgName.Imported().Path()
					sym := node.Sel.Name
					switch impPath {
					case "sync":
						policy := syncSymbolPolicy[sym]
						switch policy {
						case symRewrite:
							start := tf.Offset(id.Pos())
							end := tf.Offset(id.End())
							if start >= 0 && end <= len(src) && start < end {
								patches = append(patches, bytePatch{
									start: start,
									end:   end,
									order: patchOrderDefault,
									repl:  syncAlias,
								})
								rewrittenIdents[id] = true
								usedSync = true
							}
							return
						case symPassthrough:
							return
						case symUnsupported, symUnknown:
							pos := fset.Position(node.Pos())
							firstErr = fmt.Errorf("overlay: %s:%d: sync.%s is unsupported under -inject=sched", origPath, pos.Line, sym)
							return
						}
					case "runtime":
						if sym == "Gosched" {
							start := tf.Offset(node.Pos())
							end := tf.Offset(node.End())
							if start >= 0 && end <= len(src) && start < end {
								nlCount := bytes.Count(src[start:end], []byte("\n"))
								repl := schedAlias + ".Yield"
								if nlCount > 0 {
									repl = schedAlias + "./*" + strings.Repeat("\n", nlCount) + "*/Yield"
								}
								patches = append(patches, bytePatch{
									start: start,
									end:   end,
									order: patchOrderDefault,
									repl:  repl,
								})
								rewrittenIdents[id] = true
								usedSched = true
							}
							return
						}
					case "context":
						if sym == "AfterFunc" {
							start := tf.Offset(node.Pos())
							end := tf.Offset(node.End())
							if start >= 0 && end <= len(src) && start < end {
								nlCount := bytes.Count(src[start:end], []byte("\n"))
								repl := schedAlias + ".AfterFunc"
								if nlCount > 0 {
									repl = schedAlias + "./*" + strings.Repeat("\n", nlCount) + "*/AfterFunc"
								}
								patches = append(patches, bytePatch{
									start: start,
									end:   end,
									order: patchOrderDefault,
									repl:  repl,
								})
								rewrittenIdents[id] = true
								usedSched = true
							}
							return
						}
					}
				}
			}

		case *ast.UnaryExpr:
			if node.Op == token.ARROW && !selectCommSkip[node] {
				outer, isCommaOk := commaOkOuter[node]
				outerStart := tf.Offset(node.OpPos)
				xStart := tf.Offset(node.X.Pos())
				xEnd := tf.Offset(node.X.End())
				outerEnd := xEnd
				if isCommaOk && outer != nil {
					outerStart = tf.Offset(outer.Pos())
					outerEnd = tf.Offset(outer.End())
				}
				if outerStart >= 0 && xStart > outerStart && xEnd >= xStart && outerEnd <= len(src) && outerEnd >= xEnd {
					fnName := schedAlias + ".Recv("
					if isCommaOk {
						fnName = schedAlias + ".Recv2("
					}
					lead := ""
					if needsLeadingSpace(src, outerStart) {
						lead = " "
					}
					nlOpen := bytes.Count(src[outerStart:xStart], []byte("\n"))
					openRepl := lead + fnName
					if nlOpen > 0 {
						openRepl += "/*" + strings.Repeat("\n", nlOpen) + "*/"
					}
					nlClose := bytes.Count(src[xEnd:outerEnd], []byte("\n"))
					closeRepl := ")"
					if nlClose > 0 {
						closeRepl = "/*" + strings.Repeat("\n", nlClose) + "*/)"
					}
					patches = append(patches,
						bytePatch{start: outerStart, end: xStart, order: patchOrderDefault, repl: openRepl},
						bytePatch{start: xEnd, end: outerEnd, order: patchOrderExprClose, repl: closeRepl},
					)
					usedSched = true
				}
			}

		case *ast.SendStmt:
			if !selectCommSkip[node] {
				chStart := tf.Offset(node.Chan.Pos())
				arrowStart := tf.Offset(node.Arrow)
				arrowEnd := arrowStart + 2 // "<-"
				valEnd := tf.Offset(node.Value.End())
				if chStart >= 0 && arrowStart >= chStart && arrowEnd <= len(src) && valEnd <= len(src) && valEnd >= arrowEnd {
					lead := ""
					if needsLeadingSpace(src, chStart) {
						lead = " "
					}
					// Use curried SendTo(ch)(v) so generic T is inferred solely from ch's
					// element type, preserving normal Go assignability for concrete values
					// sent on interface-typed or defined-slice channels.
					patches = append(patches,
						bytePatch{start: chStart, end: chStart, order: patchOrderExprOpen, repl: lead + schedAlias + ".SendTo("},
						bytePatch{start: arrowStart, end: arrowEnd, order: patchOrderDefault, repl: ")("},
						bytePatch{start: valEnd, end: valEnd, order: patchOrderExprClose, repl: ")"},
					)
					usedSched = true
				}
			}

		case *ast.CommClause:
			// Inject a preemption point right after `:` inside every `select` case/default clause.
			// Always include `;` so empty same-line clauses (`default:case <-ch:`) remain valid Go.
			colonEnd := tf.Offset(node.Colon) + 1
			if colonEnd > 0 && colonEnd <= len(src) {
				patches = append(patches, bytePatch{
					start: colonEnd,
					end:   colonEnd,
					order: patchOrderStmtPrefix,
					repl:  " " + schedAlias + ".Point();",
				})
				usedSched = true
			}

		case *ast.RangeStmt:
			// Inject a preemption point at the start of `for ... := range ch { ... }` loop bodies.
			if node.X != nil && node.Body != nil {
				if tv, ok := info.Types[node.X]; ok && isChanType(tv.Type) {
					braceEnd := tf.Offset(node.Body.Lbrace) + 1
					if braceEnd > 0 && braceEnd <= len(src) {
						patches = append(patches, bytePatch{
							start: braceEnd,
							end:   braceEnd,
							order: patchOrderStmtPrefix,
							repl:  " " + schedAlias + ".Point();",
						})
						usedSched = true
					}
				}
			}
		}

		// Recurse into children, collecting GoStmts in post-order (innermost first).
		ast.Inspect(n, func(child ast.Node) bool {
			if child == n {
				return true
			}
			if child == nil || firstErr != nil {
				return false
			}
			walk(child)
			return false
		})

		if gs, ok := n.(*ast.GoStmt); ok {
			goStmts = append(goStmts, gs)
		}
	}
	walk(file)

	if firstErr != nil {
		return nil, false, false, nil, firstErr
	}

	// 4. Process GoStmts in post-order (innermost first) so nested `go` statements compose
	//    cleanly without overlapping byte patches.
	for _, gs := range goStmts {
		if err := rewriteGoStmt(fset, gs, info, src, tf, origPath, schedAlias, goVarPrefix, &patches); err != nil {
			return nil, false, false, nil, err
		}
		usedSched = true
	}

	return patches, usedSync, usedSched, rewrittenIdents, nil
}

func needsLeadingSpace(src []byte, pos int) bool {
	if pos <= 0 || pos > len(src) {
		return false
	}
	b := src[pos-1]
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b >= 0x80
}

func isChanType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if _, ok := t.Underlying().(*types.Chan); ok {
		return true
	}
	if tp, ok := t.(*types.TypeParam); ok {
		if iface, ok := tp.Constraint().Underlying().(*types.Interface); ok {
			return interfaceAllChans(iface)
		}
	}
	return false
}

func interfaceAllChans(iface *types.Interface) bool {
	if iface == nil || iface.NumEmbeddeds() == 0 {
		return false
	}
	sawTerm := false
	for i := range iface.NumEmbeddeds() {
		emb := types.Unalias(iface.EmbeddedType(i))
		switch u := emb.(type) {
		case *types.Union:
			for j := range u.Len() {
				sawTerm = true
				if _, ok := types.Unalias(u.Term(j).Type()).Underlying().(*types.Chan); !ok {
					return false
				}
			}
		case *types.Chan:
			sawTerm = true
		case *types.Interface:
			if !interfaceAllChans(u) {
				return false
			}
			sawTerm = true
		default:
			if _, ok := u.Underlying().(*types.Chan); !ok {
				return false
			}
			sawTerm = true
		}
	}
	return sawTerm
}

func collectExcludedFuncNodes(file *ast.File) map[*ast.FuncDecl]bool {
	out := make(map[*ast.FuncDecl]bool)
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Recv == nil && fd.Name.Name == "init" {
			out[fd] = true
			continue
		}
		if fd.Doc != nil {
			for _, c := range fd.Doc.List {
				if strings.HasPrefix(c.Text, "//go:nosplit") || strings.HasPrefix(c.Text, "//go:noescape") {
					out[fd] = true
					break
				}
			}
		}
	}
	return out
}

func rewriteSyncSelectorsOnly(
	fset *token.FileSet,
	root ast.Node,
	info *types.Info,
	src []byte,
	tf *token.File,
	origPath string,
	syncAlias string,
	patches *[]bytePatch,
	usedSync *bool,
	rewrittenIdents map[*ast.Ident]bool,
	firstErr *error,
) {
	ast.Inspect(root, func(n ast.Node) bool {
		if *firstErr != nil {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		pkgName, ok := info.Uses[id].(*types.PkgName)
		if !ok || pkgName == nil || pkgName.Imported() == nil || pkgName.Imported().Path() != "sync" {
			return true
		}
		switch syncSymbolPolicy[sel.Sel.Name] {
		case symRewrite:
			start := tf.Offset(id.Pos())
			end := tf.Offset(id.End())
			if start >= 0 && end <= len(src) && start < end {
				*patches = append(*patches, bytePatch{
					start: start,
					end:   end,
					order: patchOrderDefault,
					repl:  syncAlias,
				})
				rewrittenIdents[id] = true
				*usedSync = true
			}
			return false
		case symUnsupported, symUnknown:
			pos := fset.Position(sel.Pos())
			*firstErr = fmt.Errorf("overlay: %s:%d: sync.%s is unsupported under -inject=sched", origPath, pos.Line, sel.Sel.Name)
			return false
		}
		return true
	})
}

type forwardedArg struct {
	text      string
	origStart int
	hasNL     bool
}

func rewriteGoStmt(
	fset *token.FileSet,
	gs *ast.GoStmt,
	info *types.Info,
	src []byte,
	tf *token.File,
	origPath string,
	schedAlias string,
	goVarPrefix string,
	patches *[]bytePatch,
) error {
	call := gs.Call
	if call == nil {
		return nil
	}
	goStart := tf.Offset(gs.Go)
	funStart := tf.Offset(call.Fun.Pos())
	lparen := tf.Offset(call.Lparen)
	rparenEnd := tf.Offset(call.Rparen) + 1
	if goStart < 0 || funStart < goStart || lparen < funStart || rparenEnd > len(src) {
		return nil
	}

	// Fast path 1: exact `go func() { body }()` (zero params, zero results, zero args).
	// Uses two pinpoint non-overlapping patches around `go ` and `()` so every line and
	// every inner rewrite inside `body` stays untouched in place!
	if lit, isDirectLit := call.Fun.(*ast.FuncLit); isDirectLit && len(call.Args) == 0 &&
		(lit.Type.Params == nil || lit.Type.Params.NumFields() == 0) &&
		(lit.Type.Results == nil || lit.Type.Results.NumFields() == 0) {
		nlOpen := bytes.Count(src[goStart:funStart], []byte("\n"))
		openRepl := schedAlias + ".Go("
		if nlOpen > 0 {
			openRepl += "/*" + strings.Repeat("\n", nlOpen) + "*/"
		}
		nlClose := bytes.Count(src[lparen:rparenEnd], []byte("\n"))
		closeRepl := ")"
		if nlClose > 0 {
			closeRepl = "/*" + strings.Repeat("\n", nlClose) + "*/)"
		}
		*patches = append(*patches,
			bytePatch{start: goStart, end: funStart, order: patchOrderDefault, repl: openRepl},
			bytePatch{start: lparen, end: rparenEnd, order: patchOrderDefault, repl: closeRepl},
		)
		return nil
	}

	// Fast path 2: function literal with arguments, variadic params, non-void return values,
	// or parenthesized literal (`go (func() { ... })()`).
	// Keep the function literal body untouched at its EXACT original line numbers by flattening
	// hoisted arg declarations onto a single line before `func`, and preserving original
	// newlines in the `(args...)` closing span!
	if _, isLit := ast.Unparen(call.Fun).(*ast.FuncLit); isLit {
		hoistDecls, fwdArgs, err := buildHoistedArgs(call, info, src, tf, goVarPrefix, *patches)
		if err != nil {
			pos := fset.Position(gs.Pos())
			return fmt.Errorf("overlay: %s:%d: %w", origPath, pos.Line, err)
		}
		if hoistDecls != "" {
			flat, ok := flattenGoExprToSingleLine(hoistDecls)
			if !ok {
				pos := fset.Position(gs.Pos())
				return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for hoisted go func literal", origPath, pos.Line)
			}
			hoistDecls = flat
		}

		// Remove inner patches strictly inside `(args...)` (already spliced into hoistDecls/fwdArgs).
		dropPatchesInRange(patches, lparen, rparenEnd)

		var openBuf strings.Builder
		if hoistDecls != "" {
			openBuf.WriteString("{ ")
			openBuf.WriteString(hoistDecls)
			openBuf.WriteString("; ")
		}
		openBuf.WriteString(schedAlias)
		openBuf.WriteString(".Go(func() { (")
		nlOpenOrig := bytes.Count(src[goStart:funStart], []byte("\n"))
		if nlOpenOrig > 0 {
			openBuf.WriteString("/*")
			openBuf.WriteString(strings.Repeat("\n", nlOpenOrig))
			openBuf.WriteString("*/")
		}

		var closeBuf strings.Builder
		closeBuf.WriteString(")(")
		writeAlignedArgs(&closeBuf, src, lparen, fwdArgs)
		closeBuf.WriteString(") })")
		if hoistDecls != "" {
			closeBuf.WriteString(" }")
		}

		nlCloseOrig := bytes.Count(src[lparen:rparenEnd], []byte("\n"))
		nlCloseOut := strings.Count(closeBuf.String(), "\n")
		if nlCloseOut < nlCloseOrig {
			closeBuf.WriteString("/*")
			closeBuf.WriteString(strings.Repeat("\n", nlCloseOrig-nlCloseOut))
			closeBuf.WriteString("*/")
		} else if nlCloseOut > nlCloseOrig {
			pos := fset.Position(gs.Pos())
			return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for hoisted go func literal", origPath, pos.Line)
		}

		*patches = append(*patches,
			bytePatch{start: goStart, end: funStart, order: patchOrderDefault, repl: openBuf.String()},
			bytePatch{start: lparen, end: rparenEnd, order: patchOrderDefault, repl: closeBuf.String()},
		)
		return nil
	}

	// General case: `go fn(args...)` (including method values, func variables, indexed slices/maps,
	// builtins, generic instantiations, multi-value `go f(g())`, and variadic `go f(s...)`).
	funEnd := tf.Offset(call.Fun.End())
	funText := applySubPatches(src, funStart, funEnd, *patches)
	flatFun, ok := flattenGoExprToSingleLine(funText)
	if !ok {
		pos := fset.Position(gs.Pos())
		return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for go callee expression", origPath, pos.Line)
	}
	funText = flatFun

	hoistDecls, fwdArgs, err := buildHoistedArgs(call, info, src, tf, goVarPrefix, *patches)
	if err != nil {
		pos := fset.Position(gs.Pos())
		return fmt.Errorf("overlay: %s:%d: %w", origPath, pos.Line, err)
	}
	if hoistDecls != "" {
		flat, ok := flattenGoExprToSingleLine(hoistDecls)
		if !ok {
			pos := fset.Position(gs.Pos())
			return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for hoisted go arguments", origPath, pos.Line)
		}
		hoistDecls = flat
	}

	var preStmts []string
	callTarget := funText
	if shouldHoistFun(call.Fun, info) {
		fVar := goVarPrefix + "_f"
		preStmts = append(preStmts, fVar+" := "+funText)
		callTarget = fVar
	}
	if hoistDecls != "" {
		preStmts = append(preStmts, hoistDecls)
	}

	var out strings.Builder
	if len(preStmts) > 0 {
		out.WriteString("{ ")
		out.WriteString(strings.Join(preStmts, "; "))
		out.WriteString("; ")
		out.WriteString(schedAlias)
		out.WriteString(".Go(func() { ")
		out.WriteString(callTarget)
		out.WriteByte('(')
		writeAlignedArgs(&out, src, goStart, fwdArgs)
		out.WriteString(") }) }")
	} else {
		out.WriteString(schedAlias)
		out.WriteString(".Go(func() { ")
		out.WriteString(callTarget)
		out.WriteByte('(')
		writeAlignedArgs(&out, src, goStart, fwdArgs)
		out.WriteString(") })")
	}

	origNL := bytes.Count(src[goStart:rparenEnd], []byte("\n"))
	outNL := strings.Count(out.String(), "\n")
	if outNL < origNL {
		out.WriteString("/*")
		out.WriteString(strings.Repeat("\n", origNL-outNL))
		out.WriteString("*/")
	} else if outNL > origNL {
		pos := fset.Position(gs.Pos())
		return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for hoisted go statement", origPath, pos.Line)
	}

	// Replace all inner patches strictly inside [goStart, rparenEnd) with the single hoisted patch,
	// preserving any enclosing statement-prefix patch (`Point();`) right at goStart.
	dropPatchesInRange(patches, goStart, rparenEnd)
	*patches = append(*patches, bytePatch{
		start: goStart,
		end:   rparenEnd,
		order: patchOrderDefault,
		repl:  out.String(),
	})
	return nil
}

// writeAlignedArgs emits call arguments while preserving exact original line positions for
// any inline multi-line arguments (such as FuncLit callbacks passed to `go serve(..., func() { ... })`).
func writeAlignedArgs(buf *strings.Builder, src []byte, spanStart int, args []forwardedArg) {
	curNL := strings.Count(buf.String(), "\n")
	for i, a := range args {
		if i > 0 {
			buf.WriteString(", ")
		}
		if a.hasNL && a.origStart >= spanStart && a.origStart <= len(src) {
			wantNL := bytes.Count(src[spanStart:a.origStart], []byte("\n"))
			if wantNL > curNL {
				buf.WriteString(strings.Repeat("\n", wantNL-curNL))
				curNL = wantNL
			}
		}
		buf.WriteString(a.text)
		if a.hasNL {
			curNL += strings.Count(a.text, "\n")
		}
	}
}

func shouldHoistFun(fun ast.Expr, info *types.Info) bool {
	fun = ast.Unparen(fun)
	switch f := fun.(type) {
	case *ast.Ident:
		obj := info.Uses[f]
		if _, isBuiltin := obj.(*types.Builtin); isBuiltin {
			return false
		}
		if _, isFunc := obj.(*types.Func); isFunc {
			return false
		}
		return true
	case *ast.SelectorExpr:
		// Method value (`obj.Method`) or struct field (`obj.Fn`) MUST be hoisted so the receiver
		// evaluates in the parent goroutine. Static method expressions (`(*T).M`) are immutable.
		if sel := info.Selections[f]; sel != nil {
			return sel.Kind() != types.MethodExpr
		}
		// Package-qualified identifier (`pkg.Sym`): keep declared functions (`*types.Func`) inline,
		// but ALWAYS hoist package-level function variables (`*types.Var`, e.g. `pkg.Hook`).
		if id, ok := ast.Unparen(f.X).(*ast.Ident); ok {
			if _, isPkg := info.Uses[id].(*types.PkgName); isPkg {
				if _, isFunc := info.Uses[f.Sel].(*types.Func); isFunc {
					return false
				}
				return true
			}
		}
		return true
	case *ast.IndexExpr:
		// Generic function instantiation (`fn[int]`, `pkg.Fn[int]`) stays inline;
		// slice/array/map indexing (`handlers[i()]`, `pkg.Handlers[k]`) MUST be hoisted in parent!
		return !isGenericFuncInstantiation(f.X, info)
	case *ast.IndexListExpr:
		return !isGenericFuncInstantiation(f.X, info)
	case *ast.FuncLit:
		return false
	default:
		return true
	}
}

func isGenericFuncInstantiation(x ast.Expr, info *types.Info) bool {
	x = ast.Unparen(x)
	switch e := x.(type) {
	case *ast.Ident:
		if _, ok := info.Instances[e]; ok {
			_, isFunc := info.Uses[e].(*types.Func)
			return isFunc
		}
	case *ast.SelectorExpr:
		if _, ok := info.Instances[e.Sel]; ok && info.Selections[e] == nil {
			_, isFunc := info.Uses[e.Sel].(*types.Func)
			return isFunc
		}
	}
	return false
}

func isDeclaredFuncExpr(arg ast.Expr, info *types.Info) bool {
	arg = ast.Unparen(arg)
	switch e := arg.(type) {
	case *ast.Ident:
		_, isFunc := info.Uses[e].(*types.Func)
		return isFunc
	case *ast.SelectorExpr:
		if info.Selections[e] == nil {
			if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
				if _, isPkg := info.Uses[id].(*types.PkgName); isPkg {
					_, isFunc := info.Uses[e.Sel].(*types.Func)
					return isFunc
				}
			}
		}
	case *ast.IndexExpr:
		return isGenericFuncInstantiation(e.X, info)
	case *ast.IndexListExpr:
		return isGenericFuncInstantiation(e.X, info)
	}
	return false
}

// isUntypedConst reports whether e is a compile-time constant expression whose intrinsic
// type (before call-argument contextual conversion recorded in info.Types) is untyped.
func isUntypedConst(e ast.Expr, info *types.Info) bool {
	e = ast.Unparen(e)
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil {
		return false
	}
	switch node := e.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		if c, ok := info.Uses[node].(*types.Const); ok && c != nil {
			basic, ok := c.Type().(*types.Basic)
			return ok && (basic.Info()&types.IsUntyped) != 0
		}
		return false
	case *ast.SelectorExpr:
		if info.Selections[node] == nil {
			if c, ok := info.Uses[node.Sel].(*types.Const); ok && c != nil {
				basic, ok := c.Type().(*types.Basic)
				return ok && (basic.Info()&types.IsUntyped) != 0
			}
		}
		return false
	case *ast.UnaryExpr:
		return isUntypedConst(node.X, info)
	case *ast.BinaryExpr:
		if node.Op == token.SHL || node.Op == token.SHR {
			return isUntypedConst(node.X, info)
		}
		return isUntypedConst(node.X, info) && isUntypedConst(node.Y, info)
	default:
		return false
	}
}

// isUntypedBoolExpr reports whether e is a non-constant expression whose intrinsic Go type
// (before call-argument contextual conversion) is untyped bool (e.g. `x > 0`, `!(a == b)`).
func isUntypedBoolExpr(e ast.Expr, info *types.Info) bool {
	e = ast.Unparen(e)
	if tv, ok := info.Types[e]; ok && tv.Type != nil {
		if basic, ok := tv.Type.(*types.Basic); ok && basic.Kind() == types.UntypedBool {
			return true
		}
	}
	switch node := e.(type) {
	case *ast.BinaryExpr:
		switch node.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return true
		case token.LAND, token.LOR:
			xUntyped := isUntypedConst(node.X, info) || isUntypedBoolExpr(node.X, info)
			yUntyped := isUntypedConst(node.Y, info) || isUntypedBoolExpr(node.Y, info)
			return xUntyped && yUntyped
		}
	case *ast.UnaryExpr:
		if node.Op == token.NOT {
			return isUntypedBoolExpr(node.X, info)
		}
	}
	return false
}

// needsShiftContext reports whether e is a non-constant expression whose type depends on
// call-argument target typing because it is built from untyped-LHS shift operations
// (e.g. `1 << s`, `^(1 << s)`, `(1 << s1) | (1 << s2)`).
func needsShiftContext(e ast.Expr, info *types.Info) bool {
	e = ast.Unparen(e)
	if tv, ok := info.Types[e]; ok && tv.Value != nil {
		return false
	}
	switch node := e.(type) {
	case *ast.BinaryExpr:
		if node.Op == token.SHL || node.Op == token.SHR {
			return isUntypedConst(node.X, info) || needsShiftContext(node.X, info)
		}
		xUntyped := isUntypedConst(node.X, info)
		xShift := needsShiftContext(node.X, info)
		yUntyped := isUntypedConst(node.Y, info)
		yShift := needsShiftContext(node.Y, info)
		return (xUntyped || xShift) && (yUntyped || yShift) && (xShift || yShift)
	case *ast.UnaryExpr:
		return needsShiftContext(node.X, info)
	}
	return false
}

// hoistShiftOperands hoists ONLY the runtime shift-count RHS expressions inside a
// context-typed untyped shift expression (e.g. `1 << s` -> `__a0 := s`, forwarding `1 << __a0`)
// so both parent evaluation order and exact Go contextual parameter typing are preserved.
func hoistShiftOperands(
	arg ast.Expr,
	info *types.Info,
	src []byte,
	tf *token.File,
	allPatches []bytePatch,
	baseName string,
) (lhsNames []string, rhsExprs []string, rewrittenExpr string) {
	argStart := tf.Offset(arg.Pos())
	argEnd := tf.Offset(arg.End())

	// Collect all non-constant shift RHS expressions in source order.
	var rhsNodes []ast.Expr
	var collect func(e ast.Expr)
	collect = func(e ast.Expr) {
		e = ast.Unparen(e)
		switch node := e.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.SHL || node.Op == token.SHR {
				if needsShiftContext(node.X, info) {
					collect(node.X)
				}
				if tv, ok := info.Types[node.Y]; !ok || tv.Value == nil {
					rhsNodes = append(rhsNodes, node.Y)
				}
			} else {
				if needsShiftContext(node.X, info) {
					collect(node.X)
				}
				if needsShiftContext(node.Y, info) {
					collect(node.Y)
				}
			}
		case *ast.UnaryExpr:
			collect(node.X)
		}
	}
	collect(arg)

	if len(rhsNodes) == 0 {
		return nil, nil, applySubPatches(src, argStart, argEnd, allPatches)
	}

	subPatches := slices.Clone(allPatches)
	for j, rhs := range rhsNodes {
		rStart := tf.Offset(rhs.Pos())
		rEnd := tf.Offset(rhs.End())
		rhsText := applySubPatches(src, rStart, rEnd, allPatches)
		name := fmt.Sprintf("%s_s%d", baseName, j)
		lhsNames = append(lhsNames, name)
		rhsExprs = append(rhsExprs, rhsText)
		dropPatchesInRange(&subPatches, rStart, rEnd)
		subPatches = append(subPatches, bytePatch{
			start: rStart,
			end:   rEnd,
			order: patchOrderDefault,
			repl:  name,
		})
	}
	return lhsNames, rhsExprs, applySubPatches(src, argStart, argEnd, subPatches)
}

func shouldHoistArg(arg ast.Expr, info *types.Info) bool {
	if _, isLit := ast.Unparen(arg).(*ast.FuncLit); isLit {
		return false
	}
	if isDeclaredFuncExpr(arg, info) {
		// Keep declared / generic functions inline to preserve contextual generic inference.
		return false
	}
	tv, ok := info.Types[arg]
	if !ok {
		return true
	}
	if tv.IsNil() || tv.Value != nil {
		// Never hoist untyped `nil` or compile-time constants (avoids `:= nil` / untyped constant issues).
		return false
	}
	return true
}

func buildHoistedArgs(
	call *ast.CallExpr,
	info *types.Info,
	src []byte,
	tf *token.File,
	goVarPrefix string,
	allPatches []bytePatch,
) (hoistDecls string, forwarded []forwardedArg, err error) {
	if len(call.Args) == 0 {
		return "", nil, nil
	}

	// Handle multi-value call argument expansion: `go f(g())` where `g()` returns a tuple.
	if len(call.Args) == 1 {
		if tv, ok := info.Types[call.Args[0]]; ok {
			if tup, isTup := tv.Type.(*types.Tuple); isTup && tup.Len() > 1 {
				argStart := tf.Offset(call.Args[0].Pos())
				argEnd := tf.Offset(call.Args[0].End())
				argText := applySubPatches(src, argStart, argEnd, allPatches)
				names := make([]string, tup.Len())
				for i := range tup.Len() {
					names[i] = fmt.Sprintf("%s_a%d", goVarPrefix, i)
				}
				joined := strings.Join(names, ", ")
				fwdText := joined
				if call.Ellipsis.IsValid() {
					fwdText += "..."
				}
				return joined + " := " + argText, []forwardedArg{{text: fwdText, origStart: argStart}}, nil
			}
		}
	}

	var lhsNames []string
	var rhsExprs []string

	for i, arg := range call.Args {
		argStart := tf.Offset(arg.Pos())
		argEnd := tf.Offset(arg.End())
		argText := applySubPatches(src, argStart, argEnd, allPatches)

		isLastEllipsis := i == len(call.Args)-1 && call.Ellipsis.IsValid()
		if !shouldHoistArg(arg, info) {
			txt := argText
			if isLastEllipsis {
				txt += "..."
			}
			forwarded = append(forwarded, forwardedArg{
				text:      txt,
				origStart: argStart,
				hasNL:     strings.Contains(txt, "\n"),
			})
			continue
		}

		name := fmt.Sprintf("%s_a%d", goVarPrefix, i)
		if !isLastEllipsis && needsShiftContext(arg, info) {
			sLHS, sRHS, rewritten := hoistShiftOperands(arg, info, src, tf, allPatches, name)
			lhsNames = append(lhsNames, sLHS...)
			rhsExprs = append(rhsExprs, sRHS...)
			flatRewritten, ok := flattenGoExprToSingleLine(rewritten)
			if ok {
				rewritten = flatRewritten
			}
			forwarded = append(forwarded, forwardedArg{
				text:      rewritten,
				origStart: argStart,
				hasNL:     strings.Contains(rewritten, "\n"),
			})
			continue
		}

		lhsNames = append(lhsNames, name)
		rhsExprs = append(rhsExprs, argText)
		fwdText := name
		if isLastEllipsis {
			fwdText += "..."
		} else if isUntypedBoolExpr(arg, info) {
			// Restore untyped-bool assignability (e.g. `type Flag bool; go w(x > 0)`) without
			// referencing `true`/`false` (which could be shadowed) or naming target types.
			fwdText = "(" + name + " != (0 == 1))"
		}
		forwarded = append(forwarded, forwardedArg{
			text:      fwdText,
			origStart: argStart,
		})
	}

	if len(lhsNames) > 0 {
		hoistDecls = strings.Join(lhsNames, ", ") + " := " + strings.Join(rhsExprs, ", ")
	}
	return hoistDecls, forwarded, nil
}

// flattenGoExprToSingleLine converts a valid multi-line Go expression or declaration into an
// equivalent single-line token stream using go/scanner, preserving Go's exact ASI semicolons,
// dropping comments, and converting multi-line raw string literals to equivalent quoted strings.
func flattenGoExprToSingleLine(code string) (string, bool) {
	if !strings.Contains(code, "\n") {
		return code, true
	}
	fset := token.NewFileSet()
	src := []byte(code)
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	hadErr := false
	s.Init(file, src, func(token.Position, string) {
		hadErr = true
	}, scanner.ScanComments)

	type tokItem struct {
		tok token.Token
		val string
	}
	var toks []tokItem
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT {
			continue
		}
		var val string
		switch {
		case tok == token.SEMICOLON:
			val = ";"
		case tok == token.STRING && strings.HasPrefix(lit, "`") && strings.Contains(lit, "\n"):
			raw := strings.ReplaceAll(lit[1:len(lit)-1], "\r", "")
			val = strconv.Quote(raw)
		case lit != "":
			val = lit
		default:
			val = tok.String()
		}
		toks = append(toks, tokItem{tok: tok, val: val})
	}
	if hadErr {
		return "", false
	}
	// Strip implicit/trailing semicolons right at the end of the snippet.
	for len(toks) > 0 && toks[len(toks)-1].tok == token.SEMICOLON {
		toks = toks[:len(toks)-1]
	}
	var buf strings.Builder
	for i, t := range toks {
		if i > 0 {
			buf.WriteByte(' ')
		}
		buf.WriteString(t.val)
	}
	return buf.String(), true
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
	slices.SortStableFunc(sub, compareBytePatchesDesc)
	out := slices.Clone(src[baseStart:baseEnd])
	for _, p := range sub {
		updated := make([]byte, 0, len(out)-(p.end-p.start)+len(p.repl))
		updated = append(updated, out[:p.start]...)
		updated = append(updated, p.repl...)
		updated = append(updated, out[p.end:]...)
		out = updated
	}
	return string(out)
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
