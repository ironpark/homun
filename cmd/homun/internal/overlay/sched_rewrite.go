package overlay

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

type commaOkInfo struct {
	outer       ast.Expr
	witnessExpr string // non-empty for defined ~bool ok targets (`&ok` or `&((&struct{ x T }{}).x)`)
	skipRaw     bool   // true only for unnameable unexported external ~bool non-ident LHS
}

// collectSchedRewrites collects line-preserving AST byte patches for `-inject=sched`:
//   - `sync.{Mutex,RWMutex,WaitGroup,Once,OnceFunc,OnceValue,OnceValues}` qualifier swaps
//   - `runtime.Gosched` -> `__homun_sched.Yield`
//   - `context.AfterFunc` -> `__homun_sched.AfterFunc`
//   - `go func() { ... }()` and `go fn(args...)` -> `__homun_sched.Go(...)` with parent-evaluated `:=` hoisting
//   - `<-ch`, `v, ok := <-ch`, `ch <- v` -> `__homun_sched.{Recv,Recv2,Recv2Like,SendTo}` (excluding `select` comm ops)
//   - `select` `CommClause` & `for range ch` body preemption points (`__homun_sched.Point();`)
//
// Assumes os/time qualifier patches have already been collected in `basePatches` so hoisted
// `go` statement arguments seamlessly inherit os/time/sync/channel rewrites with zero overlap.
func collectSchedRewrites(
	fset *token.FileSet,
	file *ast.File,
	typesPkg *types.Package,
	info *types.Info,
	src []byte,
	tf *token.File,
	origPath string,
	pkgUsedNames map[string]bool,
	opts Options,
	osAlias string,
	timeAlias string,
	syncAlias string,
	netAlias string,
	schedAlias string,
	goVarPrefix string,
	selectVarPrefix string,
	usedOS *bool,
	usedTime *bool,
	usedNet *bool,
	basePatches []bytePatch,
) (mergedPatches []bytePatch, usedSync bool, usedSched bool, rewrittenIdents map[*ast.Ident]bool, extraFileAliases map[string]string, err error) {
	rewrittenIdents = make(map[*ast.Ident]bool)
	extraFileAliases = make(map[string]string)
	patches := slices.Clone(basePatches)
	cls := newExprClassifier(info)
	tnCtx := &typeNameCtx{
		file:             file,
		typesPkg:         typesPkg,
		info:             info,
		opts:             opts,
		osAlias:          osAlias,
		timeAlias:        timeAlias,
		syncAlias:        syncAlias,
		netAlias:         netAlias,
		usedOS:           usedOS,
		usedTime:         usedTime,
		usedSync:         &usedSync,
		usedNet:          usedNet,
		pkgUsedNames:     pkgUsedNames,
		extraFileAliases: extraFileAliases,
	}

	// 1. Identify excluded function spans (`init()`, `//go:nosplit`, `//go:noescape`) and
	//    multi-comm `select` statements eligible for deterministic lowering.
	excludedFuncs := collectExcludedFuncNodes(file)
	selectTargets, loweredSelectClauses := collectLowerableSelects(file, excludedFuncs)

	// 2. Identify `select` CommClause channel operations that must stay raw Go syntax,
	//    and comma-ok `v, ok := <-ch` / `v, ok = <-ch` / `var v, ok = <-ch` receives
	//    (including parenthesized forms and defined ~bool targets like `type Flag bool`).
	selectCommSkip := make(map[ast.Node]bool)
	commaOkMap := make(map[*ast.UnaryExpr]commaOkInfo)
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
					witness, skipRaw := commaOkDefinedBoolWitness(node.Lhs[1], nil, node.Rhs[0].Pos(), tnCtx, src, tf)
					commaOkMap[un] = commaOkInfo{outer: node.Rhs[0], witnessExpr: witness, skipRaw: skipRaw}
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == 2 && len(node.Values) == 1 {
				if un, ok := ast.Unparen(node.Values[0]).(*ast.UnaryExpr); ok && un.Op == token.ARROW {
					witness, skipRaw := commaOkDefinedBoolWitness(node.Names[1], node.Type, node.Values[0].Pos(), tnCtx, src, tf)
					commaOkMap[un] = commaOkInfo{outer: node.Values[0], witnessExpr: witness, skipRaw: skipRaw}
				}
			}
		}
		return true
	})

	// 3. First pass: collect all non-GoStmt/non-lowered-SelectStmt sched patches (`sync.*`,
	//    `runtime.Gosched`, `context.AfterFunc`, `<-ch`, `ch <- v`, optional `sync/atomic`
	//    callee wrappers, unlowered `select` & `for range ch` points) AND collect `go` and
	//    lowerable `select` statements in unified post-order (innermost first).
	var (
		firstErr       error
		postOrderNodes []ast.Node
	)
	injectAtomic := opts.Granularity == "atomic"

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

		case *ast.CallExpr:
			if !opts.InjectTime && isTimeAfterFuncCall(node, info) {
				arg := node.Args[1]
				argStart := tf.Offset(arg.Pos())
				argEnd := tf.Offset(arg.End())
				if argStart >= 0 && argEnd <= len(src) && argStart < argEnd {
					patches = append(patches,
						bytePatch{start: argStart, end: argStart, order: patchOrderExprOpen, repl: schedAlias + ".Tracked("},
						bytePatch{start: argEnd, end: argEnd, order: patchOrderExprClose, repl: ")"},
					)
					usedSched = true
				}
			}

		case *ast.UnaryExpr:
			if node.Op == token.ARROW && !selectCommSkip[node] {
				ck, isCommaOk := commaOkMap[node]
				if isCommaOk && ck.skipRaw {
					break
				}
				outerStart := tf.Offset(node.OpPos)
				xStart := tf.Offset(node.X.Pos())
				xEnd := tf.Offset(node.X.End())
				outerEnd := xEnd
				if isCommaOk && ck.outer != nil {
					outerStart = tf.Offset(ck.outer.Pos())
					outerEnd = tf.Offset(ck.outer.End())
				}
				if outerStart >= 0 && xStart > outerStart && xEnd >= xStart && outerEnd <= len(src) && outerEnd >= xEnd {
					fnName := schedAlias + ".Recv("
					if isCommaOk {
						if ck.witnessExpr != "" {
							fnName = schedAlias + ".Recv2Like("
						} else {
							fnName = schedAlias + ".Recv2("
						}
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
					closeSuffix := ")"
					if isCommaOk && ck.witnessExpr != "" {
						closeSuffix = ", " + ck.witnessExpr + ")"
					}
					closeRepl := closeSuffix
					if nlClose > 0 {
						closeRepl = "/*" + strings.Repeat("\n", nlClose) + "*/" + closeSuffix
					}
					closeOrder := patchOrderExprClose
					if outerEnd > xEnd {
						closeOrder = patchOrderDefault
					}
					patches = append(patches,
						bytePatch{start: outerStart, end: xStart, order: patchOrderDefault, repl: openRepl},
						bytePatch{start: xEnd, end: outerEnd, order: closeOrder, repl: closeRepl},
					)
					usedSched = true
				}
			}

		case *ast.CommClause:
			// Inject a preemption point right after `:` inside every non-lowered `select` clause.
			// Lowered multi-comm selects emit `<schedAlias>.Point();` inside their dispatch switch.
			// Always include `;` so empty same-line clauses (`default:case <-ch:`) remain valid Go.
			if !loweredSelectClauses[node] {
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

		// Recurse into children, collecting post-order expression wrappers and Go/Select nodes
		// (innermost first) so nested wrappers sharing a start offset (e.g. `p.Load().Load() <- 1`)
		// compose in strict inside-out order.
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

		switch node := n.(type) {
		case *ast.SelectorExpr:
			if injectAtomic {
				if wrapFn, ok := atomicWrapName(node, info); ok {
					selStart := tf.Offset(node.Pos())
					selEnd := tf.Offset(node.End())
					if selStart >= 0 && selEnd <= len(src) && selStart < selEnd {
						lead := ""
						if needsLeadingSpace(src, selStart) {
							lead = " "
						}
						patches = append(patches,
							bytePatch{start: selStart, end: selStart, order: patchOrderExprOpen, repl: lead + schedAlias + "." + wrapFn + "("},
							bytePatch{start: selEnd, end: selEnd, order: patchOrderExprClose, repl: ")"},
						)
						usedSched = true
					}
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
		case *ast.GoStmt:
			postOrderNodes = append(postOrderNodes, node)
		case *ast.SelectStmt:
			if selectTargets[node] != nil {
				postOrderNodes = append(postOrderNodes, node)
			}
		}
	}
	walk(file)

	if firstErr != nil {
		return nil, false, false, nil, nil, firstErr
	}

	// 4. Process GoStmts and lowered SelectStmts in unified post-order (innermost first) so
	//    nested `go` and `select` statements compose cleanly without overlapping byte patches.
	selectSeq := 0
	for _, node := range postOrderNodes {
		switch stmt := node.(type) {
		case *ast.GoStmt:
			if err := rewriteGoStmt(fset, stmt, tnCtx, cls, src, tf, origPath, schedAlias, goVarPrefix, &patches); err != nil {
				return nil, false, false, nil, nil, err
			}
			usedSched = true
		case *ast.SelectStmt:
			selectSeq++
			if err := rewriteSelectStmt(fset, file, info, selectTargets[stmt], selectSeq, src, tf, origPath, schedAlias, selectVarPrefix, &patches); err != nil {
				return nil, false, false, nil, nil, err
			}
			usedSched = true
		}
	}

	return patches, usedSync, usedSched, rewrittenIdents, extraFileAliases, nil
}

// atomicWrapName reports whether sel resolves to a function, method value, or method
// expression declared in stdlib "sync/atomic" and returns the matching sched.Wrap* helper.
func atomicWrapName(sel *ast.SelectorExpr, info *types.Info) (string, bool) {
	if sel == nil || info == nil {
		return "", false
	}
	tv, ok := info.Types[sel]
	if !ok || !tv.IsValue() || tv.Type == nil {
		return "", false
	}
	sig, ok := tv.Type.Underlying().(*types.Signature)
	if !ok || sig == nil || sig.Variadic() {
		return "", false
	}
	var fnObj *types.Func
	if selection := info.Selections[sel]; selection != nil {
		if selection.Kind() != types.MethodVal && selection.Kind() != types.MethodExpr {
			return "", false
		}
		fnObj, _ = selection.Obj().(*types.Func)
	} else if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok {
		if pkgName, ok := info.Uses[id].(*types.PkgName); ok && pkgName != nil && pkgName.Imported() != nil && pkgName.Imported().Path() == "sync/atomic" {
			fnObj, _ = info.Uses[sel.Sel].(*types.Func)
		}
	}
	if fnObj == nil || fnObj.Pkg() == nil || fnObj.Pkg().Path() != "sync/atomic" {
		return "", false
	}
	nParams := sig.Params().Len()
	nResults := sig.Results().Len()
	switch {
	case nParams == 0 && nResults == 1:
		return "Wrap0R", true
	case nParams == 1 && nResults == 0:
		return "Wrap1V", true
	case nParams == 1 && nResults == 1:
		return "Wrap1R", true
	case nParams == 2 && nResults == 0:
		return "Wrap2V", true
	case nParams == 2 && nResults == 1:
		return "Wrap2R", true
	case nParams == 3 && nResults == 1:
		return "Wrap3R", true
	default:
		return "", false
	}
}

// collectNodeEnvRewrites collects lightweight, line-preserving AST byte patches that propagate
// sim.NodeEnv across child goroutines when one of os/time/net/rand is injected WITHOUT
// -inject=sched:
//   - `go ...` -> `__homun_sim.Go(...)` (reusing go_hoist.go parent-evaluated `:=` hoisting)
//   - `wg.Go(fn)` (on `sync.WaitGroup` / `*sync.WaitGroup`) -> `wg.Go(__homun_sim.BindFunc(fn))`
//   - `context.AfterFunc` -> `__homun_sim.AfterFunc`
//
// Assumes os/time/net/rand qualifier patches are already present in basePatches so hoisted
// `go` statement arguments inherit them seamlessly with zero overlap.
func collectNodeEnvRewrites(
	fset *token.FileSet,
	file *ast.File,
	typesPkg *types.Package,
	info *types.Info,
	src []byte,
	tf *token.File,
	origPath string,
	pkgUsedNames map[string]bool,
	opts Options,
	osAlias string,
	timeAlias string,
	netAlias string,
	simAlias string,
	goVarPrefix string,
	usedOS *bool,
	usedTime *bool,
	usedNet *bool,
	basePatches []bytePatch,
) (mergedPatches []bytePatch, usedSim bool, rewrittenIdents map[*ast.Ident]bool, extraFileAliases map[string]string, err error) {
	rewrittenIdents = make(map[*ast.Ident]bool)
	extraFileAliases = make(map[string]string)
	patches := slices.Clone(basePatches)
	cls := newExprClassifier(info)
	tnCtx := &typeNameCtx{
		file:             file,
		typesPkg:         typesPkg,
		info:             info,
		opts:             opts,
		osAlias:          osAlias,
		timeAlias:        timeAlias,
		netAlias:         netAlias,
		usedOS:           usedOS,
		usedTime:         usedTime,
		usedNet:          usedNet,
		pkgUsedNames:     pkgUsedNames,
		extraFileAliases: extraFileAliases,
	}

	excludedFuncs := collectExcludedFuncNodes(file)
	var goStmts []*ast.GoStmt

	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		if fd, ok := n.(*ast.FuncDecl); ok && excludedFuncs[fd] {
			return
		}

		switch node := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := node.X.(*ast.Ident); ok {
				if pkgName, ok := info.Uses[id].(*types.PkgName); ok && pkgName != nil && pkgName.Imported() != nil {
					if pkgName.Imported().Path() == "context" && node.Sel.Name == "AfterFunc" {
						start := tf.Offset(node.Pos())
						end := tf.Offset(node.End())
						if start >= 0 && end <= len(src) && start < end {
							nlCount := bytes.Count(src[start:end], []byte("\n"))
							repl := simAlias + ".AfterFunc"
							if nlCount > 0 {
								repl = simAlias + "./*" + strings.Repeat("\n", nlCount) + "*/AfterFunc"
							}
							patches = append(patches, bytePatch{
								start: start,
								end:   end,
								order: patchOrderDefault,
								repl:  repl,
							})
							rewrittenIdents[id] = true
							usedSim = true
						}
						return
					}
				}
			}

		case *ast.CallExpr:
			if argIdx, ok := syncWaitGroupGoArgIndex(node, info); ok {
				arg := node.Args[argIdx]
				argStart := tf.Offset(arg.Pos())
				argEnd := tf.Offset(arg.End())
				if argStart >= 0 && argEnd <= len(src) && argStart < argEnd {
					patches = append(patches,
						bytePatch{start: argStart, end: argStart, order: patchOrderExprOpen, repl: simAlias + ".BindFunc("},
						bytePatch{start: argEnd, end: argEnd, order: patchOrderExprClose, repl: ")"},
					)
					usedSim = true
				}
			} else if !opts.InjectTime && isTimeAfterFuncCall(node, info) {
				arg := node.Args[1]
				argStart := tf.Offset(arg.Pos())
				argEnd := tf.Offset(arg.End())
				if argStart >= 0 && argEnd <= len(src) && argStart < argEnd {
					patches = append(patches,
						bytePatch{start: argStart, end: argStart, order: patchOrderExprOpen, repl: simAlias + ".BindFunc("},
						bytePatch{start: argEnd, end: argEnd, order: patchOrderExprClose, repl: ")"},
					)
					usedSim = true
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
			walk(child)
			return false
		})

		if gs, ok := n.(*ast.GoStmt); ok {
			goStmts = append(goStmts, gs)
		}
	}
	walk(file)

	// Process GoStmts in post-order (innermost first) so nested `go` statements compose
	// cleanly without overlapping byte patches.
	for _, gs := range goStmts {
		if err := rewriteGoStmt(fset, gs, tnCtx, cls, src, tf, origPath, simAlias, goVarPrefix, &patches); err != nil {
			return nil, false, nil, nil, err
		}
		usedSim = true
	}

	return patches, usedSim, rewrittenIdents, extraFileAliases, nil
}

// syncWaitGroupGoArgIndex reports whether call invokes (*sync.WaitGroup).Go (as either a
// method value `wg.Go(fn)` / `embedded.Go(fn)` or method expression `(*sync.WaitGroup).Go(&wg, fn)`),
// returning the index of the `fn` argument and true if matched.
func syncWaitGroupGoArgIndex(call *ast.CallExpr, info *types.Info) (int, bool) {
	if call == nil || call.Ellipsis.IsValid() {
		return 0, false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "Go" {
		return 0, false
	}
	selection := info.Selections[sel]
	if selection == nil {
		return 0, false
	}
	fnObj, ok := selection.Obj().(*types.Func)
	if !ok || fnObj == nil || fnObj.Pkg() == nil || fnObj.Pkg().Path() != "sync" {
		return 0, false
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok || sig == nil || sig.Recv() == nil {
		return 0, false
	}
	recvType := types.Unalias(sig.Recv().Type())
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = types.Unalias(ptr.Elem())
	}
	named, ok := recvType.(*types.Named)
	if !ok || named == nil || named.Obj() == nil || named.Obj().Pkg() == nil {
		return 0, false
	}
	if named.Obj().Pkg().Path() != "sync" || named.Obj().Name() != "WaitGroup" {
		return 0, false
	}
	switch selection.Kind() {
	case types.MethodVal:
		if len(call.Args) == 1 {
			return 0, true
		}
	case types.MethodExpr:
		if len(call.Args) == 2 {
			return 1, true
		}
	}
	return 0, false
}

func isTimeAfterFuncCall(call *ast.CallExpr, info *types.Info) bool {
	if call == nil || call.Ellipsis.IsValid() || len(call.Args) != 2 {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "AfterFunc" {
		return false
	}
	fnObj, ok := info.Uses[sel.Sel].(*types.Func)
	return ok && fnObj != nil && fnObj.Pkg() != nil && fnObj.Pkg().Path() == "time"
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
			return interfaceRestrictsTo(iface, isUnderlyingChan)
		}
	}
	return false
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
