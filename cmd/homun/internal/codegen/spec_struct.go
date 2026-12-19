package codegen

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"math"
	"regexp/syntax"

	"golang.org/x/tools/go/packages"
)

func parseStructSpec(
	pkg *packages.Package,
	fnDecl *ast.FuncDecl,
	paramObj *types.Var,
	funcTPs []*types.TypeParam,
	markerCall *ast.CallExpr,
	isPtr bool,
	specAliases map[string]bool,
	dotImported bool,
) (*structTarget, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	markerLabel := "spec.Struct"
	if isPtr {
		markerLabel = "spec.PtrStruct"
	}
	ptr, ok := types.Unalias(paramObj.Type()).(*types.Pointer)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: %s parameter must be a pointer to a struct (e.g. `func _(o *Order)`)", pos, markerLabel)
	}
	tn, declTyp, isConcreteInst, err := extractTargetTypeName(pkg, fnDecl.Pos(), ptr.Elem(), funcTPs, true)
	if err != nil {
		return nil, err
	}
	unaliased := types.Unalias(declTyp)
	st, ok := unaliased.Underlying().(*types.Struct)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: %s target %s is not a struct type", pos, markerLabel, tn.Name())
	}

	// Positive validation: ensure no struct field has Typ[Invalid] (e.g. test-only struct
	// referencing an ungenerated symbol).
	for i := range st.NumFields() {
		if hasInvalidType(st.Field(i).Type(), map[types.Type]bool{}) {
			return nil, fmt.Errorf("homun gen: %s: struct %s field %s has unresolved or invalid type", pos, tn.Name(), st.Field(i).Name())
		}
	}

	tpMap := buildFuncToDeclTPMap(funcTPs, declTyp)

	tgt := &structTarget{
		stem:           tn.Name(),
		nodeLabel:      tn.Name(),
		obj:            tn,
		typ:            declTyp,
		constraints:    make(map[int]FieldConstraint),
		isPtr:          isPtr,
		isConcreteInst: isConcreteInst,
	}

	// Parse StructOption arguments on spec.Struct(o, opts...) / spec.PtrStruct(o, opts...).
	seenName := false
	seenSkipUnexp := false
	for _, optExpr := range markerCall.Args[1:] {
		optCall, ok := optExpr.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: %s option must be a direct call (e.g. spec.Name(...) or spec.SkipUnexported())", pkg.Fset.Position(optExpr.Pos()), markerLabel)
		}
		optName, err := resolveSpecFunc(pkg, optCall, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		switch optName {
		case "Name":
			if seenName {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.Name option", pkg.Fset.Position(optCall.Pos()))
			}
			stem, err := evalStringConst(pkg, optCall.Args[0], "spec.Name")
			if err != nil {
				return nil, err
			}
			if !token.IsIdentifier(stem) || stem == "_" {
				return nil, fmt.Errorf("homun gen: %s: spec.Name(%q) must be a valid Go identifier", pkg.Fset.Position(optCall.Pos()), stem)
			}
			tgt.stem = stem
			seenName = true
		case "SkipUnexported":
			if seenSkipUnexp {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.SkipUnexported option", pkg.Fset.Position(optCall.Pos()))
			}
			tgt.skipUnexported = true
			seenSkipUnexp = true
		default:
			return nil, fmt.Errorf("homun gen: %s: spec.%s is not a valid %s option", pkg.Fset.Position(optCall.Pos()), optName, markerLabel)
		}
	}
	tgt.hasExplicitName = seenName
	if isConcreteInst && !seenName {
		return nil, fmt.Errorf("homun gen: %s: concrete generic instantiation %s requires an explicit spec.Name(...) option", pos, types.TypeString(declTyp, types.RelativeTo(pkg.Types)))
	}

	// Track per-field rule applications and source positions for conflict diagnostics.
	type ruleRec struct {
		kind string
		pos  token.Position
	}
	fieldRules := make(map[int][]ruleRec)
	checkConflict := func(fieldIdx int, fieldName, kind string, curPos token.Position) error {
		prevs := fieldRules[fieldIdx]
		for _, prev := range prevs {
			compatible := (prev.kind == "Min" && kind == "Max") ||
				(prev.kind == "Max" && kind == "Min") ||
				(prev.kind == "TimeMin" && kind == "TimeMax") ||
				(prev.kind == "TimeMax" && kind == "TimeMin") ||
				(prev.kind == "MinLen" && kind == "MaxLen") ||
				(prev.kind == "MaxLen" && kind == "MinLen")
			if !compatible {
				return fmt.Errorf("homun gen: %s: conflicting/duplicate rule spec.%s on %s.%s (conflicts with spec.%s at %s)",
					curPos, kind, tgt.stem, fieldName, prev.kind, prev.pos)
			}
		}
		fieldRules[fieldIdx] = append(prevs, ruleRec{kind: kind, pos: curPos})
		return nil
	}

	// Parse subsequent statements in the spec body.
	for _, stmt := range fnDecl.Body.List[1:] {
		stmtPos := pkg.Fset.Position(stmt.Pos())
		exprStmt, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: only direct spec.* rule calls are allowed in %s body", stmtPos, markerLabel)
		}
		call, ok := exprStmt.X.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: only direct spec.* rule calls are allowed in %s body", stmtPos, markerLabel)
		}
		ruleName, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		if ruleName == "Struct" || ruleName == "PtrStruct" || ruleName == "Stateful" {
			return nil, fmt.Errorf("homun gen: %s: duplicate marker spec.%s inside spec body (declare one spec per `func _`)", stmtPos, ruleName)
		}
		if ruleName == "Skip" || ruleName == "CustomArgs" || ruleName == "Bundle" {
			return nil, fmt.Errorf("homun gen: %s: spec.%s is only valid inside spec.Stateful", stmtPos, ruleName)
		}
		if ruleName == "Name" || ruleName == "SkipUnexported" {
			return nil, fmt.Errorf("homun gen: %s: pass spec.%s as an option to %s(%s, spec.%s(...))", stmtPos, ruleName, markerLabel, paramObj.Name(), ruleName)
		}
		if ruleName == "Elem" || ruleName == "NullElem" {
			return nil, fmt.Errorf("homun gen: %s: spec.%s must be passed as the first argument to a field constraint (e.g. spec.Range(spec.%s(&%s.<Field>), ...))", stmtPos, ruleName, ruleName, paramObj.Name())
		}

		fieldIdx, fieldVar, targetTyp, wrapElem, err := resolveFieldTarget(pkg, call.Args[0], paramObj, st, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		if ruleName == "Ignore" && wrapElem {
			return nil, fmt.Errorf("homun gen: %s: spec.Ignore applies to the field directly (use `spec.Ignore(&%s.%s)`)", stmtPos, paramObj.Name(), fieldVar.Name())
		}
		if err := checkConflict(fieldIdx, fieldVar.Name(), ruleName, stmtPos); err != nil {
			return nil, err
		}
		fc := tgt.constraints[fieldIdx]
		fc.Pos = stmtPos
		if wrapElem {
			fc.WrapElem = true
		}

		switch ruleName {
		case "Ignore":
			fc.Ignore = true

		case "Range":
			minVal, err := evalNumericConst(pkg, call.Args[1], "spec.Range lo")
			if err != nil {
				return nil, err
			}
			maxVal, err := evalNumericConst(pkg, call.Args[2], "spec.Range hi")
			if err != nil {
				return nil, err
			}
			fc.HasMin = true
			fc.MinConst = minVal
			fc.HasMax = true
			fc.MaxConst = maxVal

		case "Min":
			minVal, err := evalNumericConst(pkg, call.Args[1], "spec.Min")
			if err != nil {
				return nil, err
			}
			fc.HasMin = true
			fc.MinConst = minVal

		case "Max":
			maxVal, err := evalNumericConst(pkg, call.Args[1], "spec.Max")
			if err != nil {
				return nil, err
			}
			fc.HasMax = true
			fc.MaxConst = maxVal

		case "ComplexRange":
			minR, err := evalNumericConst(pkg, call.Args[1], "spec.ComplexRange minReal")
			if err != nil {
				return nil, err
			}
			maxR, err := evalNumericConst(pkg, call.Args[2], "spec.ComplexRange maxReal")
			if err != nil {
				return nil, err
			}
			minI, err := evalNumericConst(pkg, call.Args[3], "spec.ComplexRange minImag")
			if err != nil {
				return nil, err
			}
			maxI, err := evalNumericConst(pkg, call.Args[4], "spec.ComplexRange maxImag")
			if err != nil {
				return nil, err
			}
			fc.HasComplexRange = true
			fc.ComplexMinReal = minR
			fc.ComplexMaxReal = maxR
			fc.ComplexMinImag = minI
			fc.ComplexMaxImag = maxI

		case "TimeRange":
			minStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeRange lo")
			if err != nil {
				return nil, err
			}
			maxStr, err := evalStringConst(pkg, call.Args[2], "spec.TimeRange hi")
			if err != nil {
				return nil, err
			}
			lo, err := parseTimeBound(minStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeRange lo %q: %w", stmtPos, minStr, err)
			}
			hi, err := parseTimeBound(maxStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeRange hi %q: %w", stmtPos, maxStr, err)
			}
			fc.HasTimeMin = true
			fc.TimeMin = lo
			fc.HasTimeMax = true
			fc.TimeMax = hi

		case "TimeMin":
			minStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeMin")
			if err != nil {
				return nil, err
			}
			lo, err := parseTimeBound(minStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeMin %q: %w", stmtPos, minStr, err)
			}
			fc.HasTimeMin = true
			fc.TimeMin = lo

		case "TimeMax":
			maxStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeMax")
			if err != nil {
				return nil, err
			}
			hi, err := parseTimeBound(maxStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeMax %q: %w", stmtPos, maxStr, err)
			}
			fc.HasTimeMax = true
			fc.TimeMax = hi

		case "Len":
			if err := checkLenTargetType(stmtPos, targetTyp); err != nil {
				return nil, err
			}
			lo, err := evalNonNegIntConst(pkg, call.Args[1], "spec.Len lo")
			if err != nil {
				return nil, err
			}
			hi, err := evalNonNegIntConst(pkg, call.Args[2], "spec.Len hi")
			if err != nil {
				return nil, err
			}
			if lo > hi {
				return nil, fmt.Errorf("homun gen: %s: spec.Len lo (%d) > hi (%d)", stmtPos, lo, hi)
			}
			fc.HasMinLen = true
			fc.MinLen = lo
			fc.HasMaxLen = true
			fc.MaxLen = hi

		case "MinLen":
			if err := checkLenTargetType(stmtPos, targetTyp); err != nil {
				return nil, err
			}
			lo, err := evalNonNegIntConst(pkg, call.Args[1], "spec.MinLen")
			if err != nil {
				return nil, err
			}
			if fc.HasMaxLen && lo > fc.MaxLen {
				return nil, fmt.Errorf("homun gen: %s: spec.MinLen (%d) > spec.MaxLen (%d)", stmtPos, lo, fc.MaxLen)
			}
			fc.HasMinLen = true
			fc.MinLen = lo

		case "MaxLen":
			if err := checkLenTargetType(stmtPos, targetTyp); err != nil {
				return nil, err
			}
			hi, err := evalNonNegIntConst(pkg, call.Args[1], "spec.MaxLen")
			if err != nil {
				return nil, err
			}
			if fc.HasMinLen && fc.MinLen > hi {
				return nil, fmt.Errorf("homun gen: %s: spec.MinLen (%d) > spec.MaxLen (%d)", stmtPos, fc.MinLen, hi)
			}
			fc.HasMaxLen = true
			fc.MaxLen = hi

		case "Regex":
			pat, err := evalStringConst(pkg, call.Args[1], "spec.Regex")
			if err != nil {
				return nil, err
			}
			if _, err := syntax.Parse(pat, syntax.Perl); err != nil {
				return nil, fmt.Errorf("homun gen: %s: invalid regex %q: %w", stmtPos, pat, err)
			}
			fc.HasRegex = true
			fc.Regex = pat

		case "OneOf":
			if len(call.Args) < 2 {
				return nil, fmt.Errorf("homun gen: %s: spec.OneOf requires at least one constant value", stmtPos)
			}
			wantKind, err := expectedOneOfConstKind(stmtPos, targetTyp)
			if err != nil {
				return nil, err
			}
			vals := make([]constant.Value, 0, len(call.Args)-1)
			for i, arg := range call.Args[1:] {
				tv := pkg.TypesInfo.Types[arg]
				if tv.Value == nil {
					return nil, fmt.Errorf("homun gen: %s: spec.OneOf value %d must be a compile-time constant", pkg.Fset.Position(arg.Pos()), i+1)
				}
				if tv.Value.Kind() != wantKind {
					return nil, fmt.Errorf("homun gen: %s: spec.OneOf value %d (%v) does not match field type %s", pkg.Fset.Position(arg.Pos()), i+1, tv.Value, targetTyp)
				}
				vals = append(vals, tv.Value)
			}
			fc.HasOneOf = true
			fc.OneOfConst = vals

		case "Custom":
			customPkg, customPkgName, customIdent, customTArgs, err := resolveCustomFuncArg(pkg, call.Args[1], tpMap)
			if err != nil {
				return nil, err
			}
			fc.CustomPkg = customPkg
			fc.CustomPkgName = customPkgName
			fc.CustomIdent = customIdent
			fc.CustomTypeArgTypes = customTArgs

		default:
			return nil, fmt.Errorf("homun gen: %s: unsupported spec.%s in spec.Struct", stmtPos, ruleName)
		}

		tgt.constraints[fieldIdx] = fc
	}

	return tgt, nil
}

func expectedOneOfConstKind(pos token.Position, targetTyp types.Type) (constant.Kind, error) {
	b, ok := types.Unalias(targetTyp).Underlying().(*types.Basic)
	if !ok {
		return constant.Unknown, fmt.Errorf("homun gen: %s: spec.OneOf is not valid on field type %s", pos, targetTyp)
	}
	switch b.Kind() {
	case types.String:
		return constant.String, nil
	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
		types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
		return constant.Int, nil
	default:
		return constant.Unknown, fmt.Errorf("homun gen: %s: spec.OneOf is only valid on string or integer fields (got %s)", pos, targetTyp)
	}
}

func resolveFieldTarget(
	pkg *packages.Package,
	expr ast.Expr,
	paramObj *types.Var,
	st *types.Struct,
	specAliases map[string]bool,
	dotImported bool,
) (int, *types.Var, types.Type, bool, error) {
	if call, ok := expr.(*ast.CallExpr); ok {
		wrapperName, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
		if err != nil {
			return -1, nil, nil, false, err
		}
		if wrapperName != "Elem" && wrapperName != "NullElem" {
			return -1, nil, nil, false, fmt.Errorf("homun gen: %s: expected `&%s.<Field>`, `spec.Elem(&%s.<Field>)`, or `spec.NullElem(&%s.<Field>)`",
				pkg.Fset.Position(expr.Pos()), paramObj.Name(), paramObj.Name(), paramObj.Name())
		}
		fi, fVar, err := resolveDirectFieldPtr(pkg, call.Args[0], paramObj, st)
		if err != nil {
			return -1, nil, nil, false, err
		}
		u := types.Unalias(fVar.Type())
		switch wrapperName {
		case "Elem":
			ptr, ok := u.Underlying().(*types.Pointer)
			if !ok {
				return -1, nil, nil, false, fmt.Errorf("homun gen: %s: spec.Elem requires a pointer field (got %s)", pkg.Fset.Position(expr.Pos()), fVar.Type())
			}
			return fi, fVar, ptr.Elem(), true, nil
		case "NullElem":
			named, ok := u.(*types.Named)
			if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "database/sql" || named.Obj().Name() != "Null" || named.TypeArgs() == nil || named.TypeArgs().Len() != 1 {
				return -1, nil, nil, false, fmt.Errorf("homun gen: %s: spec.NullElem requires a sql.Null[T] field (got %s)", pkg.Fset.Position(expr.Pos()), fVar.Type())
			}
			return fi, fVar, named.TypeArgs().At(0), true, nil
		}
	}
	fi, fVar, err := resolveDirectFieldPtr(pkg, expr, paramObj, st)
	if err != nil {
		return -1, nil, nil, false, err
	}
	return fi, fVar, fVar.Type(), false, nil
}

func resolveDirectFieldPtr(pkg *packages.Package, expr ast.Expr, paramObj *types.Var, st *types.Struct) (int, *types.Var, error) {
	pos := pkg.Fset.Position(expr.Pos())
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return -1, nil, fmt.Errorf("homun gen: %s: first argument must be a direct field pointer `&%s.<Field>`", pos, paramObj.Name())
	}
	sel, ok := unary.X.(*ast.SelectorExpr)
	if !ok {
		return -1, nil, fmt.Errorf("homun gen: %s: first argument must be a direct field pointer `&%s.<Field>`", pos, paramObj.Name())
	}
	baseIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[baseIdent] != paramObj {
		return -1, nil, fmt.Errorf("homun gen: %s: field pointer must select directly on spec parameter `&%s.<Field>` (nested paths like `&%s.Inner.X` are not supported; declare a sibling spec for the inner struct)", pos, paramObj.Name(), paramObj.Name())
	}
	selection := pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.FieldVal {
		return -1, nil, fmt.Errorf("homun gen: %s: `&%s.%s` does not resolve to a struct field", pos, paramObj.Name(), sel.Sel.Name)
	}
	idx := selection.Index()
	if len(idx) != 1 {
		return -1, nil, fmt.Errorf("homun gen: %s: `&%s.%s` is a promoted embedded field; constrain the embedded field directly or declare a sibling spec for the embedded struct", pos, paramObj.Name(), sel.Sel.Name)
	}
	fi := idx[0]
	if fi < 0 || fi >= st.NumFields() {
		return -1, nil, fmt.Errorf("homun gen: %s: field index out of range for %s", pos, sel.Sel.Name)
	}
	return fi, st.Field(fi), nil
}

func checkLenTargetType(pos token.Position, targetTyp types.Type) error {
	switch u := types.Unalias(targetTyp).Underlying().(type) {
	case *types.Slice, *types.Map:
		return nil
	case *types.Basic:
		if u.Kind() == types.String {
			return nil
		}
	}
	return fmt.Errorf("homun gen: %s: spec.Len/MinLen/MaxLen is only valid on string, slice, or map fields (got %s)", pos, targetTyp)
}

func evalNumericConst(pkg *packages.Package, expr ast.Expr, label string) (constant.Value, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || (tv.Value.Kind() != constant.Int && tv.Value.Kind() != constant.Float) {
		return nil, fmt.Errorf("homun gen: %s: %s must be a compile-time numeric constant", pkg.Fset.Position(expr.Pos()), label)
	}
	return tv.Value, nil
}

func evalStringConst(pkg *packages.Package, expr ast.Expr, label string) (string, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", fmt.Errorf("homun gen: %s: %s must be a compile-time string constant", pkg.Fset.Position(expr.Pos()), label)
	}
	return constant.StringVal(tv.Value), nil
}

func evalNonNegIntConst(pkg *packages.Package, expr ast.Expr, label string) (int, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || tv.Value.Kind() != constant.Int {
		return 0, fmt.Errorf("homun gen: %s: %s must be a compile-time integer constant", pkg.Fset.Position(expr.Pos()), label)
	}
	v, ok := constant.Int64Val(tv.Value)
	if !ok || v < 0 || uint64(v) > uint64(math.MaxInt) {
		return 0, fmt.Errorf("homun gen: %s: %s must be a non-negative integer constant fitting in int", pkg.Fset.Position(expr.Pos()), label)
	}
	return int(v), nil
}

func resolveCustomFuncArg(pkg *packages.Package, expr ast.Expr, tpMap map[*types.TypeParam]types.Type) (pkgPath, pkgName, ident string, typeArgs []types.Type, err error) {
	pos := pkg.Fset.Position(expr.Pos())
	var baseExpr ast.Expr
	switch e := expr.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		baseExpr = e
	case *ast.IndexExpr:
		baseExpr = e.X
	case *ast.IndexListExpr:
		baseExpr = e.X
	default:
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom requires a package-level or imported function identifier (closures, variables, and method values are not supported)", pos)
	}

	var fnIdent *ast.Ident
	switch b := baseExpr.(type) {
	case *ast.Ident:
		fnIdent = b
	case *ast.SelectorExpr:
		// Reject method values (`x.Method`); only package-qualified functions (`pkg.Fn`) are allowed.
		if pkg.TypesInfo.Selections[b] != nil {
			return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom does not accept method values; pass a package-level or imported function", pos)
		}
		fnIdent = b.Sel
	default:
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom requires a package-level or imported function identifier", pos)
	}

	obj := pkg.TypesInfo.Uses[fnIdent]
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom argument must resolve to a function declaration (not a variable or closure)", pos)
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() != nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom argument must be a package-level function without a receiver", pos)
	}
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom function %s must have signature func() homun.Gen[T]", pos, fn.Name())
	}
	if fn.Pkg() == nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom does not accept builtin functions", pos)
	}

	// Read Instances unconditionally for generic helper functions so both explicit
	// (`genList[E]`) and Go-inferred (`genList`) instantiations emit valid type arguments,
	// substituting alpha-renamed spec type parameters (`E` -> `T`).
	if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		inst, ok := pkg.TypesInfo.Instances[fnIdent]
		if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() != sig.TypeParams().Len() {
			return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom generic function %s failed type instantiation", pos, fn.Name())
		}
		typeArgs = make([]types.Type, 0, inst.TypeArgs.Len())
		for ta := range inst.TypeArgs.Types() {
			if hasInvalidType(ta, map[types.Type]bool{}) {
				return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom generic type argument is invalid", pos)
			}
			typeArgs = append(typeArgs, substituteTypeParams(ta, tpMap))
		}
	}

	if fn.Pkg().Path() != pkg.Types.Path() && !fn.Exported() {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom function %s.%s is unexported", pos, fn.Pkg().Name(), fn.Name())
	}
	return fn.Pkg().Path(), fn.Pkg().Name(), fn.Name(), typeArgs, nil
}
