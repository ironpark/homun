package overlay

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// exprClassifier caches recursive AST type/const classifications per file so deeply nested
// expressions (e.g. 100 chained additions or nested min/max calls) run in strict O(N) time.
type exprClassifier struct {
	info               *types.Info
	untypedConstMemo   map[ast.Expr]uint8 // 0=unvisited, 1=false, 2=true
	untypedBuiltinMemo map[ast.Expr]uint8
	untypedBoolMemo    map[ast.Expr]uint8
	targetNumericMemo  map[ast.Expr]uint8
}

func newExprClassifier(info *types.Info) *exprClassifier {
	return &exprClassifier{
		info:               info,
		untypedConstMemo:   make(map[ast.Expr]uint8),
		untypedBuiltinMemo: make(map[ast.Expr]uint8),
		untypedBoolMemo:    make(map[ast.Expr]uint8),
		targetNumericMemo:  make(map[ast.Expr]uint8),
	}
}

type typeNameCtx struct {
	file             *ast.File
	typesPkg         *types.Package
	info             *types.Info
	opts             Options
	osAlias          string
	timeAlias        string
	syncAlias        string
	netAlias         string
	usedOS           *bool
	usedTime         *bool
	usedSync         *bool
	usedNet          *bool
	pkgUsedNames     map[string]bool
	extraFileAliases map[string]string
}

type forwardedArg struct {
	text        string
	origStart   int
	hasNL       bool
	usedLineDir bool
}

type hoistedDecl struct {
	text        string
	usedLineDir bool
}

func rewriteGoStmt(
	fset *token.FileSet,
	gs *ast.GoStmt,
	tnCtx *typeNameCtx,
	cls *exprClassifier,
	src []byte,
	tf *token.File,
	origPath string,
	schedAlias string,
	goVarPrefix string,
	patches *[]bytePatch,
) error {
	info := tnCtx.info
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
	goLine := fset.Position(gs.Go).Line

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
			// Emit preserved newlines AFTER `)` so a multiline `(\n)` never puts a newline
			// between `}` and `)` inside `__homun_sched.Go(func() { ... })`.
			closeRepl = ")/*" + strings.Repeat("\n", nlClose) + "*/"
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
	// hoisted arg declarations onto a single line with `/*line :L:1*/` directives before `func`,
	// restoring `/*line :<goLine>:1*/` right before `func`, and preserving original newlines in `(args...)`!
	if _, isLit := ast.Unparen(call.Fun).(*ast.FuncLit); isLit {
		hoist, fwdArgs, err := buildHoistedArgs(fset, call, goLine, tnCtx, cls, src, tf, goVarPrefix, *patches)
		if err != nil {
			pos := fset.Position(gs.Pos())
			return fmt.Errorf("overlay: %s:%d: %w", origPath, pos.Line, err)
		}

		// Remove inner patches strictly inside `(args...)` (already spliced into hoist/fwdArgs).
		dropPatchesInRange(patches, lparen, rparenEnd)

		var openBuf strings.Builder
		if hoist.text != "" {
			openBuf.WriteString("{ ")
			openBuf.WriteString(hoist.text)
			if hoist.usedLineDir {
				fmt.Fprintf(&openBuf, " /*line :%d:1*/", goLine)
			}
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

		lparenLine := fset.Position(call.Lparen).Line
		var closeBuf strings.Builder
		closeBuf.WriteString(")(")
		writeAlignedArgs(&closeBuf, src, lparen, lparenLine, fwdArgs)
		closeBuf.WriteString(") })")
		if hoist.text != "" {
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
	funLine := fset.Position(call.Fun.Pos()).Line
	rawFunText := applySubPatches(src, funStart, funEnd, *patches)
	funText, funUsedLine, ok := flattenGoExprWithLines(rawFunText, funLine, goLine)
	if !ok {
		pos := fset.Position(gs.Pos())
		return fmt.Errorf("overlay: %s:%d: unable to preserve line numbers for go callee expression", origPath, pos.Line)
	}

	hoist, fwdArgs, err := buildHoistedArgs(fset, call, goLine, tnCtx, cls, src, tf, goVarPrefix, *patches)
	if err != nil {
		pos := fset.Position(gs.Pos())
		return fmt.Errorf("overlay: %s:%d: %w", origPath, pos.Line, err)
	}

	var preStmts []string
	usedLineDir := hoist.usedLineDir
	callTarget := funText
	if shouldHoistFun(call.Fun, info) {
		fVar := goVarPrefix + "_f"
		preStmts = append(preStmts, fVar+" := "+funText)
		callTarget = fVar
		usedLineDir = usedLineDir || funUsedLine
	} else if funUsedLine {
		// Inline multiline non-hoisted callee: restore goLine right after callTarget.
		callTarget = funText + fmt.Sprintf(" /*line :%d:1*/", goLine)
	}
	if hoist.text != "" {
		preStmts = append(preStmts, hoist.text)
	}

	var out strings.Builder
	if len(preStmts) > 0 {
		out.WriteString("{ ")
		out.WriteString(strings.Join(preStmts, "; "))
		if usedLineDir {
			fmt.Fprintf(&out, " /*line :%d:1*/", goLine)
		}
		out.WriteString("; ")
		out.WriteString(schedAlias)
		out.WriteString(".Go(func() { ")
		out.WriteString(callTarget)
		out.WriteByte('(')
		writeAlignedArgs(&out, src, goStart, goLine, fwdArgs)
		out.WriteString(") }) }")
	} else {
		out.WriteString(schedAlias)
		out.WriteString(".Go(func() { ")
		out.WriteString(callTarget)
		out.WriteByte('(')
		writeAlignedArgs(&out, src, goStart, goLine, fwdArgs)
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
// any inline multi-line arguments (such as FuncLit callbacks) and restoring the exact current
// emit line (`spanLine + curNL`) after any forwarded argument that emitted `/*line :L:1*/`.
func writeAlignedArgs(buf *strings.Builder, src []byte, spanStart, spanLine int, args []forwardedArg) {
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
		if a.usedLineDir {
			fmt.Fprintf(buf, " /*line :%d:1*/", spanLine+curNL)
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
func (c *exprClassifier) isUntypedConst(e ast.Expr) bool {
	e = ast.Unparen(e)
	if v := c.untypedConstMemo[e]; v != 0 {
		return v == 2
	}
	res := false
	if tv, ok := c.info.Types[e]; ok && tv.Value != nil {
		switch node := e.(type) {
		case *ast.BasicLit:
			res = true
		case *ast.Ident:
			if k, ok := c.info.Uses[node].(*types.Const); ok && k != nil {
				basic, ok := k.Type().(*types.Basic)
				res = ok && (basic.Info()&types.IsUntyped) != 0
			}
		case *ast.SelectorExpr:
			if c.info.Selections[node] == nil {
				if k, ok := c.info.Uses[node.Sel].(*types.Const); ok && k != nil {
					basic, ok := k.Type().(*types.Basic)
					res = ok && (basic.Info()&types.IsUntyped) != 0
				}
			}
		case *ast.UnaryExpr:
			res = c.isUntypedConst(node.X)
		case *ast.BinaryExpr:
			if node.Op == token.SHL || node.Op == token.SHR {
				res = c.isUntypedConst(node.X)
			} else {
				res = c.isUntypedConst(node.X) && c.isUntypedConst(node.Y)
			}
		case *ast.CallExpr:
			// Go 1.27 may constant-fold untyped `min(1, 2)` / `max(1, 2)` into tv.Value != nil.
			res = c.isUntypedBuiltinCall(node)
		}
	}
	if res {
		c.untypedConstMemo[e] = 2
	} else {
		c.untypedConstMemo[e] = 1
	}
	return res
}

// isUntypedBuiltinCall reports whether e is a non-constant Go builtin call (`min`, `max`,
// `complex`, `real`, `imag`) whose arguments are all untyped constants or untyped builtin
// calls, making its intrinsic result untyped (so hoisting via `:=` without target type
// conversion would default to `int`/`float64`/`complex128`).
func (c *exprClassifier) isUntypedBuiltinCall(e ast.Expr) bool {
	e = ast.Unparen(e)
	if v := c.untypedBuiltinMemo[e]; v != 0 {
		return v == 2
	}
	res := false
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) > 0 {
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
			if b, ok := c.info.Uses[id].(*types.Builtin); ok && b != nil {
				switch b.Name() {
				case "min", "max", "complex", "real", "imag":
					allUntyped := true
					for _, a := range call.Args {
						if !c.isUntypedConst(a) && !c.isUntypedBuiltinCall(a) {
							allUntyped = false
							break
						}
					}
					res = allUntyped
				}
			}
		}
	}
	if res {
		c.untypedBuiltinMemo[e] = 2
	} else {
		c.untypedBuiltinMemo[e] = 1
	}
	return res
}

// isUntypedBoolExpr reports whether e is a non-constant expression whose intrinsic Go type
// (before call-argument contextual conversion) is untyped bool (e.g. `x > 0`, `!(a == b)`).
func (c *exprClassifier) isUntypedBoolExpr(e ast.Expr) bool {
	e = ast.Unparen(e)
	if v := c.untypedBoolMemo[e]; v != 0 {
		return v == 2
	}
	res := false
	if tv, ok := c.info.Types[e]; ok && tv.Type != nil {
		if basic, ok := tv.Type.(*types.Basic); ok && basic.Kind() == types.UntypedBool {
			res = true
		}
	}
	if !res {
		switch node := e.(type) {
		case *ast.BinaryExpr:
			switch node.Op {
			case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
				res = true
			case token.LAND, token.LOR:
				xUntyped := c.isUntypedConst(node.X) || c.isUntypedBoolExpr(node.X)
				yUntyped := c.isUntypedConst(node.Y) || c.isUntypedBoolExpr(node.Y)
				res = xUntyped && yUntyped
			}
		case *ast.UnaryExpr:
			if node.Op == token.NOT {
				res = c.isUntypedBoolExpr(node.X)
			}
		}
	}
	if res {
		c.untypedBoolMemo[e] = 2
	} else {
		c.untypedBoolMemo[e] = 1
	}
	return res
}

// needsTargetNumericContext reports whether e is a non-constant numeric/bitwise expression
// whose standalone `:=` type would lose call-argument target typing (such as `1 << s`,
// `^(1 << s)`, `min(1, 2) << s`, or `min(1, 2)`).
//
// Strictly excludes comparison (`==`, `<`, ...) and logical (`&&`, `||`) operators so
// short-circuiting expressions like `false && 1<<sideEffect() == 1` are never decomposed!
// Memoized per node so arbitrarily deep expression trees classify in strict O(N) time.
func (c *exprClassifier) needsTargetNumericContext(e ast.Expr) bool {
	e = ast.Unparen(e)
	if v := c.targetNumericMemo[e]; v != 0 {
		return v == 2
	}
	res := false
	if tv, ok := c.info.Types[e]; ok && tv.Value != nil {
		res = false
	} else if c.isUntypedBuiltinCall(e) {
		res = true
	} else {
		switch node := e.(type) {
		case *ast.BinaryExpr:
			switch node.Op {
			case token.SHL, token.SHR:
				res = c.isUntypedConst(node.X) || c.isUntypedBuiltinCall(node.X) || c.needsTargetNumericContext(node.X)
			case token.ADD, token.SUB, token.MUL, token.QUO, token.REM,
				token.AND, token.OR, token.XOR, token.AND_NOT:
				xConst := c.isUntypedConst(node.X) || c.isUntypedBuiltinCall(node.X)
				xShift := !xConst && c.needsTargetNumericContext(node.X)
				if xConst || xShift {
					yConst := c.isUntypedConst(node.Y) || c.isUntypedBuiltinCall(node.Y)
					yShift := !yConst && c.needsTargetNumericContext(node.Y)
					res = (yConst || yShift) && (xShift || yShift)
				}
			}
		case *ast.UnaryExpr:
			switch node.Op {
			case token.ADD, token.SUB, token.XOR:
				res = c.needsTargetNumericContext(node.X)
			}
		}
	}
	if res {
		c.targetNumericMemo[e] = 2
	} else {
		c.targetNumericMemo[e] = 1
	}
	return res
}

// nameableTypeAt resolves an exact, unshadowed Go type expression for t at lexical position
// pos using go/types' own lexical Scope.Innermost(pos).LookupParent(name, pos).
// Handles predeclared basic types (with hygienic file-scope alias fallback when shadowed locally),
// rewritten stdlib types (`sync.Mutex` -> `__homun_sync.Mutex`, `os.File`, `time.Timer`),
// type aliases (`type MyFlag = dep.Flag`), package/local/dot-imported/imported named types
// (including generic instantiations like `Flag[chan (<-chan int)]`), generic type params,
// and composite pointer/slice/array/map/chan types.
func nameableTypeAt(
	t types.Type,
	pos token.Pos,
	tnCtx *typeNameCtx,
) (string, bool) {
	if t == nil || tnCtx == nil {
		return "", false
	}
	file, typesPkg, info := tnCtx.file, tnCtx.typesPkg, tnCtx.info
	var curScope *types.Scope
	if fileScope := info.Scopes[file]; fileScope != nil {
		curScope = fileScope.Innermost(pos)
	}
	if curScope == nil && typesPkg != nil {
		curScope = typesPkg.Scope()
	}
	if curScope == nil {
		return "", false
	}

	// Try naming a *types.Alias directly in scope BEFORE unaliasing (e.g. `type MyFlag = dep.Flag`
	// declared in another file of this package when the current file does not import `dep`).
	if al, ok := t.(*types.Alias); ok {
		if s, ok := nameTypeObjInScope(al.Obj(), al.TypeArgs(), pos, curScope, tnCtx); ok {
			return s, true
		}
	}

	t = types.Unalias(t)
	switch u := t.(type) {
	case *types.Basic:
		if (u.Info() & types.IsUntyped) != 0 {
			return "", false
		}
		name := u.Name()
		_, obj := curScope.LookupParent(name, pos)
		if obj != nil && obj == types.Universe.Lookup(name) {
			return name, true
		}
		// If the predeclared basic type is shadowed locally inside a function (e.g. `uint64 := 0`),
		// check whether it is unshadowed at file/package scope and synthesize a hygienic file-scope
		// alias (`type __homun_t_uint64 = uint64`) so parent-side type conversions still work!
		if fileScope := info.Scopes[file]; fileScope != nil && len(file.Decls) > 0 {
			_, fileObj := fileScope.LookupParent(name, file.Name.Pos())
			if fileObj != nil && fileObj == types.Universe.Lookup(name) {
				if existing, ok := tnCtx.extraFileAliases[name]; ok {
					return existing, true
				}
				alias := pickHygienicAlias("__homun_t_"+name, tnCtx.pkgUsedNames)
				tnCtx.pkgUsedNames[alias] = true
				tnCtx.extraFileAliases[name] = alias
				return alias, true
			}
		}
		return "", false

	case *types.TypeParam:
		obj := u.Obj()
		if obj == nil {
			return "", false
		}
		_, found := curScope.LookupParent(obj.Name(), pos)
		if found == obj {
			return obj.Name(), true
		}
		return "", false

	case *types.Named:
		return nameTypeObjInScope(u.Obj(), u.TypeArgs(), pos, curScope, tnCtx)

	case *types.Pointer:
		if elem, ok := nameableTypeAt(u.Elem(), pos, tnCtx); ok {
			return "*" + elem, true
		}
	case *types.Slice:
		if elem, ok := nameableTypeAt(u.Elem(), pos, tnCtx); ok {
			return "[]" + elem, true
		}
	case *types.Array:
		if elem, ok := nameableTypeAt(u.Elem(), pos, tnCtx); ok {
			return fmt.Sprintf("[%d]%s", u.Len(), elem), true
		}
	case *types.Map:
		if k, ok := nameableTypeAt(u.Key(), pos, tnCtx); ok {
			if v, ok := nameableTypeAt(u.Elem(), pos, tnCtx); ok {
				return "map[" + k + "]" + v, true
			}
		}
	case *types.Chan:
		if elem, ok := nameableTypeAt(u.Elem(), pos, tnCtx); ok {
			switch u.Dir() {
			case types.SendOnly:
				return "chan<- " + elem, true
			case types.RecvOnly:
				return "<-chan " + elem, true
			default:
				// Go requires parentheses for `chan (<-chan T)` because `chan <-chan T` parses as `chan<- (chan T)`.
				if strings.HasPrefix(elem, "<-chan ") {
					return "chan (" + elem + ")", true
				}
				return "chan " + elem, true
			}
		}
	}
	return "", false
}

func nameTypeObjInScope(
	obj *types.TypeName,
	targs *types.TypeList,
	pos token.Pos,
	curScope *types.Scope,
	tnCtx *typeNameCtx,
) (string, bool) {
	if obj == nil {
		return "", false
	}
	file, typesPkg, info := tnCtx.file, tnCtx.typesPkg, tnCtx.info
	argsSuffix := ""
	if targs != nil && targs.Len() > 0 {
		parts := make([]string, targs.Len())
		for i := range targs.Len() {
			s, ok := nameableTypeAt(targs.At(i), pos, tnCtx)
			if !ok {
				return "", false
			}
			parts[i] = s
		}
		argsSuffix = "[" + strings.Join(parts, ", ") + "]"
	}
	// Redirect rewritten stdlib types (`sync.Mutex`, `os.File`, `time.Timer`, `net.Dialer`,
	// `net.ListenConfig`) to their injected shim aliases so generated witnesses & conversions
	// match rewritten declarations even after original stdlib imports are blanked.
	if obj.Pkg() != nil {
		switch obj.Pkg().Path() {
		case "sync":
			if tnCtx.opts.InjectSched && syncSymbolPolicy[obj.Name()] == symRewrite {
				if tnCtx.usedSync != nil {
					*tnCtx.usedSync = true
				}
				return tnCtx.syncAlias + "." + obj.Name() + argsSuffix, true
			}
		case "os":
			if tnCtx.opts.InjectOS && osSymbolPolicy[obj.Name()] == symRewrite {
				if tnCtx.usedOS != nil {
					*tnCtx.usedOS = true
				}
				return tnCtx.osAlias + "." + obj.Name() + argsSuffix, true
			}
		case "time":
			if tnCtx.opts.InjectTime && timeSymbolPolicy[obj.Name()] == symRewrite {
				if tnCtx.usedTime != nil {
					*tnCtx.usedTime = true
				}
				return tnCtx.timeAlias + "." + obj.Name() + argsSuffix, true
			}
		case "net":
			if tnCtx.opts.InjectNet && netSymbolPolicy[obj.Name()] == symRewrite {
				if tnCtx.usedNet != nil {
					*tnCtx.usedNet = true
				}
				return tnCtx.netAlias + "." + obj.Name() + argsSuffix, true
			}
		}
	}
	// Direct lookup handles package-level, function-local, AND dot-imported types!
	if _, found := curScope.LookupParent(obj.Name(), pos); found == obj {
		return obj.Name() + argsSuffix, true
	}
	// Imported exported type via file import qualifier (`dep.Flag`, `dep.GenFlag[int]`).
	if obj.Pkg() != nil && obj.Pkg() != typesPkg && obj.Exported() {
		targetPath := obj.Pkg().Path()
		for _, imp := range file.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil || impPath != targetPath {
				continue
			}
			if imp.Name != nil && (imp.Name.Name == "_" || imp.Name.Name == ".") {
				continue
			}
			var pkgObj types.Object
			if imp.Name != nil {
				pkgObj = info.Defs[imp.Name]
			} else {
				pkgObj = info.Implicits[imp]
			}
			pn, ok := pkgObj.(*types.PkgName)
			if !ok || pn == nil {
				continue
			}
			if _, found := curScope.LookupParent(pn.Name(), pos); found == pn {
				return pn.Name() + "." + obj.Name() + argsSuffix, true
			}
		}
	}
	return "", false
}

// hoistShiftOperands is the fallback for truly unnameable target types (e.g. unexported
// integer types from another package): it hoists shift-count RHS expressions in the parent
// AND adds a parent-side negative-shift check (`_ = 1 << __a0_s0`) so negative shift panics
// still occur in the parent goroutine before spawning the child.
func hoistShiftOperands(
	fset *token.FileSet,
	arg ast.Expr,
	goLine int,
	info *types.Info,
	cls *exprClassifier,
	src []byte,
	tf *token.File,
	allPatches []bytePatch,
	baseName string,
) (lhsNames []string, rhsExprs []string, guardStmts []string, rewrittenExpr string, usedLineDir bool) {
	argStart := tf.Offset(arg.Pos())
	argEnd := tf.Offset(arg.End())

	var rhsNodes []ast.Expr
	var collect func(e ast.Expr)
	collect = func(e ast.Expr) {
		e = ast.Unparen(e)
		switch node := e.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.SHL || node.Op == token.SHR {
				if cls.needsTargetNumericContext(node.X) {
					collect(node.X)
				}
				// Recurse into nested untyped-shift RHS (e.g. `1<<(1<<sh)`) so Go preserves
				// contextual unsigned shift-RHS typing rather than defaulting `(1<<sh)` to signed `int`!
				if cls.needsTargetNumericContext(node.Y) {
					collect(node.Y)
				} else if tv, ok := info.Types[node.Y]; !ok || tv.Value == nil {
					rhsNodes = append(rhsNodes, node.Y)
				}
			} else {
				if cls.needsTargetNumericContext(node.X) {
					collect(node.X)
				}
				if cls.needsTargetNumericContext(node.Y) {
					collect(node.Y)
				}
			}
		case *ast.UnaryExpr:
			collect(node.X)
		case *ast.CallExpr:
			for _, a := range node.Args {
				if cls.needsTargetNumericContext(a) {
					collect(a)
				}
			}
		}
	}
	collect(arg)

	if len(rhsNodes) == 0 {
		return nil, nil, nil, applySubPatches(src, argStart, argEnd, allPatches), false
	}

	subPatches := slices.Clone(allPatches)
	for j, rhs := range rhsNodes {
		rStart := tf.Offset(rhs.Pos())
		rEnd := tf.Offset(rhs.End())
		rLine := fset.Position(rhs.Pos()).Line
		rawRHS := applySubPatches(src, rStart, rEnd, allPatches)
		flatRHS, ld, ok := flattenGoExprWithLines(rawRHS, rLine, goLine)
		if ok {
			rawRHS = flatRHS
			usedLineDir = usedLineDir || ld
		}
		name := fmt.Sprintf("%s_s%d", baseName, j)
		lhsNames = append(lhsNames, name)
		rhsExprs = append(rhsExprs, rawRHS)
		// Trigger negative-shift panic in the parent goroutine (matching Go's `go` spec).
		guardStmts = append(guardStmts, "_ = 1 << "+name)
		dropPatchesInRange(&subPatches, rStart, rEnd)
		subPatches = append(subPatches, bytePatch{
			start: rStart,
			end:   rEnd,
			order: patchOrderDefault,
			repl:  name,
		})
	}
	return lhsNames, rhsExprs, guardStmts, applySubPatches(src, argStart, argEnd, subPatches), usedLineDir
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
	fset *token.FileSet,
	call *ast.CallExpr,
	goLine int,
	tnCtx *typeNameCtx,
	cls *exprClassifier,
	src []byte,
	tf *token.File,
	goVarPrefix string,
	allPatches []bytePatch,
) (hoist hoistedDecl, forwarded []forwardedArg, err error) {
	info := tnCtx.info
	if len(call.Args) == 0 {
		return hoistedDecl{}, nil, nil
	}

	// Handle multi-value call argument expansion: `go f(g())` where `g()` returns a tuple.
	if len(call.Args) == 1 {
		if tv, ok := info.Types[call.Args[0]]; ok {
			if tup, isTup := tv.Type.(*types.Tuple); isTup && tup.Len() > 1 {
				argStart := tf.Offset(call.Args[0].Pos())
				argEnd := tf.Offset(call.Args[0].End())
				argLine := fset.Position(call.Args[0].Pos()).Line
				rawText := applySubPatches(src, argStart, argEnd, allPatches)
				flatText, usedLD, ok := flattenGoExprWithLines(rawText, argLine, goLine)
				if !ok {
					return hoistedDecl{}, nil, fmt.Errorf("unable to preserve line numbers for hoisted multi-value go argument")
				}
				names := make([]string, tup.Len())
				for i := range tup.Len() {
					names[i] = fmt.Sprintf("%s_a%d", goVarPrefix, i)
				}
				joined := strings.Join(names, ", ")
				fwdText := joined
				if call.Ellipsis.IsValid() {
					fwdText += "..."
				}
				return hoistedDecl{text: joined + " := " + flatText, usedLineDir: usedLD},
					[]forwardedArg{{text: fwdText, origStart: argStart}}, nil
			}
		}
	}

	// Emit sequential per-arg statements when a fallback guard is needed so panics in arg[i]
	// ALWAYS fire BEFORE side effects in arg[i+1] (strict Go left-to-right order).
	var stmts []string
	var pendingLHS []string
	var pendingRHS []string
	flushPending := func() {
		if len(pendingLHS) > 0 {
			stmts = append(stmts, strings.Join(pendingLHS, ", ")+" := "+strings.Join(pendingRHS, ", "))
			pendingLHS = pendingLHS[:0]
			pendingRHS = pendingRHS[:0]
		}
	}
	usedLineDir := false

	for i, arg := range call.Args {
		argStart := tf.Offset(arg.Pos())
		argEnd := tf.Offset(arg.End())
		argLine := fset.Position(arg.Pos()).Line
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
		if !isLastEllipsis && cls.needsTargetNumericContext(arg) {
			// Evaluate the ENTIRE shift/builtin expression in the parent with an explicit
			// conversion to its exact lexical target type (`uint64(1<<s)`, `int(min(1<<s, 4))`,
			// `uint64(1/(1<<s))`, `localU(1<<s)`, `GenU64[__homun_sync.Mutex](1<<s)`),
			// preserving both target typing and all parent-side panics in left-to-right order!
			if tv, ok := info.Types[arg]; ok && tv.Type != nil {
				if typeName, canName := nameableTypeAt(tv.Type, arg.Pos(), tnCtx); canName {
					flatArg, ld, ok := flattenGoExprWithLines(argText, argLine, goLine)
					if !ok {
						return hoistedDecl{}, nil, fmt.Errorf("unable to preserve line numbers for hoisted go argument")
					}
					usedLineDir = usedLineDir || ld
					pendingLHS = append(pendingLHS, name)
					pendingRHS = append(pendingRHS, typeName+"("+flatArg+")")
					forwarded = append(forwarded, forwardedArg{text: name, origStart: argStart})
					continue
				}
			}
			// Fallback for truly unnameable target types (unexported external types):
			// hoist shift counts + evaluate the pure rewritten skeleton in the parent using its
			// underlying predeclared basic type (or hygienic file-scope alias if shadowed locally)
			// immediately before later arguments are evaluated!
			sLHS, sRHS, guards, rewritten, ld := hoistShiftOperands(fset, arg, goLine, info, cls, src, tf, allPatches, name)
			usedLineDir = usedLineDir || ld
			pendingLHS = append(pendingLHS, sLHS...)
			pendingRHS = append(pendingRHS, sRHS...)
			flushPending()
			flatRewritten, ld2, ok := flattenGoExprWithLines(rewritten, argLine, goLine)
			if ok {
				rewritten = flatRewritten
			}
			evaluatedFullInParent := false
			if ok {
				if tv, hasTV := info.Types[arg]; hasTV && tv.Type != nil {
					if underName, canNameUnder := nameableTypeAt(tv.Type.Underlying(), arg.Pos(), tnCtx); canNameUnder {
						stmts = append(stmts, "_ = "+underName+"("+rewritten+")")
						usedLineDir = usedLineDir || ld2
						evaluatedFullInParent = true
					}
				}
			}
			if !evaluatedFullInParent {
				stmts = append(stmts, guards...)
			}
			forwarded = append(forwarded, forwardedArg{
				text:        rewritten,
				origStart:   argStart,
				hasNL:       strings.Contains(rewritten, "\n"),
				usedLineDir: ok && ld2,
			})
			continue
		}

		flatArg, ld, ok := flattenGoExprWithLines(argText, argLine, goLine)
		if !ok {
			return hoistedDecl{}, nil, fmt.Errorf("unable to preserve line numbers for hoisted go argument")
		}
		usedLineDir = usedLineDir || ld
		pendingLHS = append(pendingLHS, name)
		pendingRHS = append(pendingRHS, flatArg)
		fwdText := name
		if isLastEllipsis {
			fwdText += "..."
		} else if cls.isUntypedBoolExpr(arg) {
			// Restore untyped-bool assignability (e.g. `type Flag bool; go w(x > 0)`) without
			// referencing `true`/`false` (which could be shadowed) or naming target types.
			fwdText = "(" + name + " != (0 == 1))"
		}
		forwarded = append(forwarded, forwardedArg{
			text:      fwdText,
			origStart: argStart,
		})
	}

	flushPending()
	return hoistedDecl{
		text:        strings.Join(stmts, "; "),
		usedLineDir: usedLineDir,
	}, forwarded, nil
}

// flattenGoExprWithLines converts a valid Go expression into an equivalent single-line token
// stream using go/scanner, preserving Go's exact ASI semicolons, converting multi-line raw
// string literals to equivalent quoted strings, and emitting inline `/*line :L:1*/` directives
// whenever the snippet spans multiple lines or originates on a different line than goLine so
// runtime.Caller and stack traces inside hoisted expressions report exact original line numbers.
func flattenGoExprWithLines(code string, baseLine, goLine int) (flat string, usedLineDir bool, ok bool) {
	hasNL := strings.Contains(code, "\n")
	if !hasNL && (baseLine == 0 || baseLine == goLine) {
		return code, false, true
	}
	fset := token.NewFileSet()
	src := []byte(code)
	file := fset.AddFile("", fset.Base(), len(src))
	if baseLine > 0 {
		file.AddLineColumnInfo(0, "", baseLine, 1)
	}
	var s scanner.Scanner
	hadErr := false
	s.Init(file, src, func(token.Position, string) {
		hadErr = true
	}, scanner.ScanComments)

	type tokItem struct {
		tok  token.Token
		val  string
		line int
	}
	var toks []tokItem
	for {
		pos, tok, lit := s.Scan()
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
		toks = append(toks, tokItem{tok: tok, val: val, line: fset.Position(pos).Line})
	}
	if hadErr {
		return "", false, false
	}
	// Strip implicit/trailing semicolons right at the end of the snippet.
	for len(toks) > 0 && toks[len(toks)-1].tok == token.SEMICOLON {
		toks = toks[:len(toks)-1]
	}

	var buf strings.Builder
	curLine := goLine
	for i, t := range toks {
		if i > 0 {
			buf.WriteByte(' ')
		}
		if baseLine > 0 && t.tok != token.SEMICOLON && t.line > 0 && t.line != curLine {
			fmt.Fprintf(&buf, "/*line :%d:1*/ ", t.line)
			curLine = t.line
			usedLineDir = true
		}
		buf.WriteString(t.val)
	}
	return buf.String(), usedLineDir, true
}
