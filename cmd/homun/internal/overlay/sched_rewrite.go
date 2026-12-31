package overlay

import (
	"bytes"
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

	// 1. Identify excluded function spans (`init()`, `//go:nosplit`, `//go:noescape`),
	//    multi-comm `select` statements, and channel `for range ch` loops eligible for
	//    deterministic abortable lowering.
	excludedFuncs := collectExcludedFuncNodes(file)
	selectTargets, loweredSelectClauses := collectLowerableSelects(file, excludedFuncs)
	rangeTargets := collectLowerableChanRanges(file, info, excludedFuncs)
	rangeVarPrefix := pickHygienicPrefix("__homun_r", pkgUsedNames)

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
							patches, usedSched = appendSelectorRewrite(patches, tf, src, node, id, schedAlias, "Yield", rewrittenIdents, usedSched)
							return
						}
					case "context":
						if sym == "AfterFunc" {
							patches, usedSched = appendSelectorRewrite(patches, tf, src, node, id, schedAlias, "AfterFunc", rewrittenIdents, usedSched)
							return
						}
					case "time":
						if !opts.InjectTime && sym == "AfterFunc" {
							patches, usedSched = appendSelectorRewrite(patches, tf, src, node, id, schedAlias, "TimeAfterFunc", rewrittenIdents, usedSched)
							return
						}
					}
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
			// For non-lowered channel range loops (e.g. goto target or type-param channel),
			// keep the body-entry preemption point fallback.
			if rangeTargets[node] == nil && node.X != nil && node.Body != nil {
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
		case *ast.RangeStmt:
			if rangeTargets[node] != nil {
				postOrderNodes = append(postOrderNodes, node)
			}
		}
	}
	walk(file)

	if firstErr != nil {
		return nil, false, false, nil, nil, firstErr
	}

	// 4. Process GoStmts, lowered SelectStmts, and lowered channel RangeStmts in unified
	//    post-order (innermost first) so nested constructs compose without overlapping patches.
	selectSeq := 0
	rangeSeq := 0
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
		case *ast.RangeStmt:
			rangeSeq++
			if err := rewriteChanRangeStmt(fset, rangeTargets[stmt], rangeSeq, src, tf, origPath, schedAlias, rangeVarPrefix, &patches); err != nil {
				return nil, false, false, nil, nil, err
			}
			usedSched = true
		}
	}

	return patches, usedSync, usedSched, rewrittenIdents, extraFileAliases, nil
}

type chanRangeTarget struct {
	stmt      *ast.RangeStmt
	labeled   *ast.LabeledStmt
	labelName string
}

func collectLowerableChanRanges(
	file *ast.File,
	info *types.Info,
	excludedFuncs map[*ast.FuncDecl]bool,
) map[*ast.RangeStmt]*chanRangeTarget {
	targets := make(map[*ast.RangeStmt]*chanRangeTarget)
	labelOfRange := make(map[*ast.RangeStmt]*ast.LabeledStmt)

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
			if rs, ok := node.Stmt.(*ast.RangeStmt); ok {
				labelOfRange[rs] = node
			}
		case *ast.RangeStmt:
			if node.X != nil && node.Body != nil && node.Value == nil {
				if tv, ok := info.Types[node.X]; ok && tv.Type != nil {
					if _, isTP := types.Unalias(tv.Type).(*types.TypeParam); !isTP && isChanType(tv.Type) {
						ls := labelOfRange[node]
						hasGoto := ls != nil && ls.Label != nil && curGotos[ls.Label.Name]
						if !hasGoto {
							rt := &chanRangeTarget{stmt: node}
							if ls != nil && ls.Label != nil {
								rt.labeled = ls
								rt.labelName = ls.Label.Name
							}
							targets[node] = rt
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
	return targets
}

func rewriteChanRangeStmt(
	fset *token.FileSet,
	target *chanRangeTarget,
	rangeID int,
	src []byte,
	tf *token.File,
	origPath string,
	schedAlias string,
	rangeVarPrefix string,
	patches *[]bytePatch,
) error {
	rs := target.stmt
	if rs == nil || rs.X == nil || rs.Body == nil {
		return nil
	}
	headerStart := tf.Offset(rs.For)
	headerLine := fset.Position(rs.For).Line
	if target.labeled != nil {
		headerStart = tf.Offset(target.labeled.Label.Pos())
		headerLine = fset.Position(target.labeled.Label.Pos()).Line
	}
	lbraceEnd := tf.Offset(rs.Body.Lbrace) + 1
	lbraceLine := fset.Position(rs.Body.Lbrace).Line
	rbraceStart := tf.Offset(rs.Body.Rbrace)
	rbraceEnd := rbraceStart + 1
	if headerStart < 0 || lbraceEnd <= headerStart || rbraceStart < lbraceEnd || rbraceEnd > len(src) {
		return nil
	}

	xStart := tf.Offset(rs.X.Pos())
	xEnd := tf.Offset(rs.X.End())
	xLine := fset.Position(rs.X.Pos()).Line
	rawX := applySubPatches(src, xStart, xEnd, *patches)
	flatX, usedLineDir, ok := flattenGoExprWithLines(rawX, xLine, headerLine)
	if !ok {
		return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for channel range operand", origPath, xLine)
	}

	pfx := fmt.Sprintf("%s_%d", rangeVarPrefix, rangeID)
	chVar := pfx + "_c"
	valVar := pfx + "_v"
	okVar := pfx + "_ok"

	var hdr strings.Builder
	fmt.Fprintf(&hdr, "{ %s := %s; ", chVar, flatX)
	if target.labelName != "" {
		fmt.Fprintf(&hdr, "%s: ", target.labelName)
	}
	hdr.WriteString("for { ")

	keyBlank := rs.Key == nil
	if id, isID := rs.Key.(*ast.Ident); isID && id.Name == "_" {
		keyBlank = true
	}
	if keyBlank {
		fmt.Fprintf(&hdr, "if _, %s := %s.Recv2(%s); !%s { break };", okVar, schedAlias, chVar, okVar)
	} else {
		kStart := tf.Offset(rs.Key.Pos())
		kEnd := tf.Offset(rs.Key.End())
		kLine := fset.Position(rs.Key.Pos()).Line
		rawK := applySubPatches(src, kStart, kEnd, *patches)
		flatK, ld, ok := flattenGoExprWithLines(rawK, kLine, headerLine)
		if !ok {
			return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for channel range target", origPath, kLine)
		}
		usedLineDir = usedLineDir || ld
		tokStr := "="
		if rs.Tok == token.DEFINE {
			tokStr = ":="
		}
		fmt.Fprintf(&hdr, "%s, %s := %s.Recv2(%s); if !%s { break }; %s %s %s;", valVar, okVar, schedAlias, chVar, okVar, flatK, tokStr, valVar)
	}

	nlHeader := bytes.Count(src[headerStart:lbraceEnd], []byte("\n"))
	if nlHeader > 0 {
		hdr.WriteString("/*")
		hdr.WriteString(strings.Repeat("\n", nlHeader))
		hdr.WriteString("*/")
	}
	if usedLineDir {
		fmt.Fprintf(&hdr, " /*line :%d:1*/", lbraceLine)
	}

	dropPatchesInRange(patches, headerStart, lbraceEnd-1)
	*patches = append(*patches,
		bytePatch{start: headerStart, end: lbraceEnd, order: patchOrderDefault, repl: hdr.String()},
		bytePatch{start: rbraceStart, end: rbraceEnd, order: patchOrderDefault, repl: "} }"},
	)
	return nil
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
					impPath := pkgName.Imported().Path()
					if impPath == "context" && node.Sel.Name == "AfterFunc" {
						patches, usedSim = appendSelectorRewrite(patches, tf, src, node, id, simAlias, "AfterFunc", rewrittenIdents, usedSim)
						return
					}
					if !opts.InjectTime && impPath == "time" && node.Sel.Name == "AfterFunc" {
						patches, usedSim = appendSelectorRewrite(patches, tf, src, node, id, simAlias, "TimeAfterFunc", rewrittenIdents, usedSim)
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
