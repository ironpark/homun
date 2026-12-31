package codegen

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

var knownSpecFuncs = map[string]bool{
	"Struct":         true,
	"PtrStruct":      true,
	"Stateful":       true,
	"Name":           true,
	"SkipUnexported": true,
	"Elem":           true,
	"NullElem":       true,
	"Ignore":         true,
	"Range":          true,
	"Min":            true,
	"Max":            true,
	"ComplexRange":   true,
	"TimeRange":      true,
	"TimeMin":        true,
	"TimeMax":        true,
	"Len":            true,
	"MinLen":         true,
	"MaxLen":         true,
	"Regex":          true,
	"OneOf":          true,
	"Custom":         true,
	"Skip":           true,
	"CustomArgs":     true,
	"Bundle":         true,
}

func discoverSpecUnit(pkg *packages.Package, dir, absDir, outRelName string, isExtTest bool, existingOwned map[string]existingSpecOutput) (*specUnit, error) {
	// Reject any parse or non-redundant package list errors in this compilation unit immediately.
	// When loading without NeedDeps (so stdlib/external deps use cached export data instead of
	// re-parsing from source), `go list -export` also surfaces a `# <pkg>\n...` ListError summary
	// for test packages that have expected Pass-1 type errors (such as bootstrap references to
	// not-yet-generated symbols). Ignore that redundant summary here when go/types populated
	// Syntax + TypesInfo + TypeErrors; Pass 1 positive validation and Pass 2 enforce full soundness.
	for _, e := range pkg.Errors {
		switch e.Kind {
		case packages.ParseError:
			return nil, fmt.Errorf("homun gen: %s: %s", e.Pos, e.Msg)
		case packages.ListError:
			if strings.HasPrefix(e.Msg, "# ") && pkg.TypesInfo != nil && len(pkg.Syntax) > 0 && len(pkg.TypeErrors) > 0 {
				continue
			}
			return nil, fmt.Errorf("homun gen: %s: %s", e.Pos, e.Msg)
		}
	}

	unit := &specUnit{
		pkg:        pkg,
		outPath:    filepath.Join(dir, outRelName),
		absOutPath: filepath.Join(absDir, outRelName),
		isExtTest:  isExtTest,
	}

	seenDefaultStruct := make(map[string]string) // canonical key -> first unnamed default file:line
	seenCanonicalIface := make(map[string]string)
	seenStructStem := make(map[string]string)
	seenIfaceStem := make(map[string]string)

	for _, file := range pkg.Syntax {
		fname := filepath.Clean(pkg.Fset.File(file.Pos()).Name())
		if !strings.HasSuffix(fname, "_test.go") {
			continue
		}
		if _, isStub := existingOwned[fname]; isStub {
			continue
		}

		specAliases, dotImported := findSpecImportAliases(file)

		// Reject any spec call or first-class spec function reference outside top-level `func _`.
		if err := rejectMisplacedSpecRefs(pkg, file, specAliases, dotImported); err != nil {
			return nil, err
		}

		for _, decl := range file.Decls {
			fnDecl, ok := decl.(*ast.FuncDecl)
			if !ok || fnDecl.Name == nil || fnDecl.Name.Name != "_" {
				continue
			}
			if fnDecl.Body == nil {
				continue
			}
			if !bodyReferencesSpec(pkg, fnDecl.Body, specAliases, dotImported) {
				continue
			}

			// Validate blank function signature.
			pos := pkg.Fset.Position(fnDecl.Pos())
			if fnDecl.Recv != nil {
				return nil, fmt.Errorf("homun gen: %s: spec declaration must be a top-level function without a receiver", pos)
			}
			if fnDecl.Type.Results != nil && len(fnDecl.Type.Results.List) > 0 {
				return nil, fmt.Errorf("homun gen: %s: spec declaration `func _` must not declare return values", pos)
			}
			paramIdent, paramObj, err := extractSingleSpecParam(pkg, fnDecl)
			if err != nil {
				return nil, err
			}
			if len(fnDecl.Body.List) == 0 {
				return nil, fmt.Errorf("homun gen: %s: empty spec declaration", pos)
			}

			// Extract type params declared on `func _[P1 C1, ...]`.
			funcTPs, err := extractFuncTypeParams(pkg, fnDecl)
			if err != nil {
				return nil, err
			}

			// First statement MUST be `spec.Struct(param, opts...)`, `spec.PtrStruct(param, opts...)`, or `spec.Stateful(param, opts...)`.
			markerCall, markerName, err := parseLeadingMarker(pkg, fnDecl.Body.List[0], paramIdent, paramObj, specAliases, dotImported)
			if err != nil {
				return nil, err
			}

			switch markerName {
			case "Struct", "PtrStruct":
				tgt, err := parseStructSpec(pkg, fnDecl, paramObj, funcTPs, markerCall, markerName == "PtrStruct", specAliases, dotImported)
				if err != nil {
					return nil, err
				}
				ck := canonicalTargetKey(tgt.typ)
				if !tgt.hasExplicitName {
					if prev, dup := seenDefaultStruct[ck]; dup {
						return nil, fmt.Errorf("homun gen: %s: duplicate default spec for %s (already declared at %s; add spec.Name(...) to declare a named variant)", pos, tgt.obj.Name(), prev)
					}
					seenDefaultStruct[ck] = pos.String()
				}
				if prev, dup := seenStructStem[tgt.stem]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate generated stem %q (already declared at %s; disambiguate with spec.Name(...))", pos, tgt.stem, prev)
				}
				seenStructStem[tgt.stem] = pos.String()
				unit.structTargets = append(unit.structTargets, tgt)

			case "Stateful":
				tgt, err := parseStatefulSpec(pkg, fnDecl, paramObj, funcTPs, markerCall, specAliases, dotImported)
				if err != nil {
					return nil, err
				}
				ck := canonicalTargetKey(tgt.typ)
				if prev, dup := seenCanonicalIface[ck]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.Stateful for %s (already declared at %s)", pos, tgt.obj.Name(), prev)
				}
				seenCanonicalIface[ck] = pos.String()
				if prev, dup := seenIfaceStem[tgt.stem]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate generated stateful stem %q (already declared at %s; disambiguate with spec.Name(...))", pos, tgt.stem, prev)
				}
				seenIfaceStem[tgt.stem] = pos.String()
				unit.statefulTargets = append(unit.statefulTargets, tgt)

			default:
				return nil, fmt.Errorf("homun gen: %s: spec declaration must begin with spec.Struct, spec.PtrStruct, or spec.Stateful, got spec.%s", pos, markerName)
			}
		}
	}

	// Deterministic ordering by generated stem (independent of file name or position).
	slices.SortFunc(unit.structTargets, func(a, b *structTarget) int {
		return strings.Compare(a.stem, b.stem)
	})
	slices.SortFunc(unit.statefulTargets, func(a, b *statefulTarget) int {
		return strings.Compare(a.stem, b.stem)
	})
	return unit, nil
}

func findSpecImportAliases(file *ast.File) (aliases map[string]bool, dotImported bool) {
	aliases = make(map[string]bool)
	for _, imp := range file.Imports {
		if unquoteImport(imp) != specPkgPath {
			continue
		}
		if imp.Name == nil {
			aliases["spec"] = true
		} else if imp.Name.Name == "." {
			dotImported = true
		} else if imp.Name.Name != "_" {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, dotImported
}

func rejectMisplacedSpecRefs(pkg *packages.Package, file *ast.File, specAliases map[string]bool, dotImported bool) error {
	for _, decl := range file.Decls {
		if fnDecl, ok := decl.(*ast.FuncDecl); ok && fnDecl.Name != nil && fnDecl.Name.Name == "_" && fnDecl.Recv == nil {
			continue
		}
		var badErr error
		ast.Inspect(decl, func(n ast.Node) bool {
			if badErr != nil {
				return false
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				if name, isSpec := identifySpecCallCandidate(pkg, x, specAliases, dotImported); isSpec {
					pos := pkg.Fset.Position(x.Pos())
					badErr = fmt.Errorf("homun gen: %s: spec.%s must be declared inside a top-level `func _(x *T)` or `func _[P any](x *T[P])` spec function", pos, name)
					return false
				}
			case *ast.Ident:
				if obj := pkg.TypesInfo.Uses[x]; obj != nil {
					if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
						pos := pkg.Fset.Position(x.Pos())
						badErr = fmt.Errorf("homun gen: %s: spec.%s cannot be referenced as a value outside a top-level `func _` spec function", pos, fn.Name())
						return false
					}
				}
			}
			return true
		})
		if badErr != nil {
			return badErr
		}
	}
	return nil
}

func bodyReferencesSpec(pkg *packages.Package, body *ast.BlockStmt, specAliases map[string]bool, dotImported bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			if _, ok := identifySpecCallCandidate(pkg, x, specAliases, dotImported); ok {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && specAliases[id.Name] {
				if obj := pkg.TypesInfo.Uses[id]; obj == nil {
					found = true
					return false
				} else if pn, ok := obj.(*types.PkgName); ok && pn.Imported().Path() == specPkgPath {
					found = true
					return false
				}
			}
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[x]; obj != nil {
				if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

// identifySpecCallCandidate detects both resolved calls to github.com/ironpark/homun/spec
// and unresolved syntactic calls targeting an alias of that import (so typos like spec.Strcut
// never silently disappear during Pass 1, while dot-imported local shadowing funcs are ignored).
func identifySpecCallCandidate(pkg *packages.Package, call *ast.CallExpr, specAliases map[string]bool, dotImported bool) (string, bool) {
	fun := unwrapIndexExpr(call.Fun)
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if obj := pkg.TypesInfo.Uses[f.Sel]; obj != nil {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
				return fn.Name(), true
			}
		}
		if id, ok := f.X.(*ast.Ident); ok && specAliases[id.Name] {
			if obj := pkg.TypesInfo.Uses[id]; obj == nil {
				return f.Sel.Name, true
			} else if pn, ok := obj.(*types.PkgName); ok && pn.Imported().Path() == specPkgPath {
				return f.Sel.Name, true
			}
		}
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[f]; obj != nil {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
				return fn.Name(), true
			}
			// Resolved to a non-spec symbol (e.g. a shadowing local func `Len`): NOT a spec call.
			return "", false
		}
		if dotImported && knownSpecFuncs[f.Name] {
			return f.Name, true
		}
	}
	return "", false
}

// resolveSpecFunc strictly resolves call to a known *types.Func in github.com/ironpark/homun/spec
// and performs positive validation on its arity, Instances entry, and all argument types.
func resolveSpecFunc(pkg *packages.Package, call *ast.CallExpr, specAliases map[string]bool, dotImported bool) (string, error) {
	pos := pkg.Fset.Position(call.Pos())
	if call.Ellipsis.IsValid() {
		return "", fmt.Errorf("homun gen: %s: variadic slice expansion `...` is not supported in spec declarations", pos)
	}
	fun := unwrapIndexExpr(call.Fun)
	var calleeIdent *ast.Ident
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		calleeIdent = f.Sel
		if id, ok := f.X.(*ast.Ident); ok {
			if obj := pkg.TypesInfo.Uses[id]; obj != nil {
				if pn, ok := obj.(*types.PkgName); !ok || pn.Imported().Path() != specPkgPath {
					if isBundleSpecBindCall(pkg, f) {
						return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, f.Sel.Name)
					}
					return "", fmt.Errorf("homun gen: %s: call does not resolve to %q", pos, specPkgPath)
				}
			}
		} else if isBundleSpecBindCall(pkg, f) {
			return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, f.Sel.Name)
		}
	case *ast.Ident:
		calleeIdent = f
	default:
		return "", fmt.Errorf("homun gen: %s: unsupported statement in spec declaration (expected spec.<Func>(...))", pos)
	}

	obj := pkg.TypesInfo.Uses[calleeIdent]
	if obj == nil {
		if cand, ok := identifySpecCallCandidate(pkg, call, specAliases, dotImported); ok {
			return "", fmt.Errorf("homun gen: %s: unresolved call spec.%s (check spelling, imports, or upgrade the homun CLI)", pos, cand)
		}
		return "", fmt.Errorf("homun gen: %s: unresolved call %s in spec declaration", pos, calleeIdent.Name)
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != specPkgPath {
		return "", fmt.Errorf("homun gen: %s: only %q calls are allowed inside a spec declaration", pos, specPkgPath)
	}
	if fn.Name() == "Bind" || fn.Name() == "BindMixed" {
		return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, fn.Name())
	}
	if !knownSpecFuncs[fn.Name()] {
		return "", fmt.Errorf("homun gen: %s: unsupported spec.%s (upgrade the homun CLI)", pos, fn.Name())
	}

	// Strict arity check against the resolved function signature (prevents any panics
	// on malformed calls like spec.Name() or spec.Range(&o.N, 1)).
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return "", fmt.Errorf("homun gen: %s: unexpected non-signature type for spec.%s", pos, fn.Name())
	}
	nParams := sig.Params().Len()
	if sig.Variadic() {
		if len(call.Args) < nParams-1 {
			return "", fmt.Errorf("homun gen: %s: spec.%s expects at least %d argument(s), got %d", pos, fn.Name(), nParams-1, len(call.Args))
		}
	} else {
		if len(call.Args) != nParams {
			return "", fmt.Errorf("homun gen: %s: spec.%s expects %d argument(s), got %d", pos, fn.Name(), nParams, len(call.Args))
		}
	}

	// Positive validation: verify generic instantiation has no Typ[Invalid].
	if inst, ok := pkg.TypesInfo.Instances[calleeIdent]; ok {
		if inst.Type == nil || hasInvalidType(inst.Type, map[types.Type]bool{}) {
			return "", fmt.Errorf("homun gen: %s: spec.%s has invalid instantiated type (check imports and type errors)", pos, fn.Name())
		}
		if inst.TypeArgs != nil {
			for ta := range inst.TypeArgs.Types() {
				if hasInvalidType(ta, map[types.Type]bool{}) {
					return "", fmt.Errorf("homun gen: %s: spec.%s has invalid type argument", pos, fn.Name())
				}
			}
		}
	} else if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		return "", fmt.Errorf("homun gen: %s: spec.%s failed type inference (check argument types)", pos, fn.Name())
	}

	// Positive validation: every argument must have a recorded non-invalid type.
	for i, arg := range call.Args {
		tv, ok := pkg.TypesInfo.Types[arg]
		if !ok || tv.Type == nil || hasInvalidType(tv.Type, map[types.Type]bool{}) {
			return "", fmt.Errorf("homun gen: %s: spec.%s argument %d has unresolved or invalid type", pos, fn.Name(), i+1)
		}
	}

	return fn.Name(), nil
}

func isBundleSpecBindCall(pkg *packages.Package, sel *ast.SelectorExpr) bool {
	if sel.Sel.Name != "Bind" && sel.Sel.Name != "BindMixed" {
		return false
	}
	tv, ok := pkg.TypesInfo.Types[sel.X]
	if !ok || tv.Type == nil {
		return false
	}
	named, ok := types.Unalias(tv.Type).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == specPkgPath && named.Obj().Name() == "BundleSpec"
}

func unwrapIndexExpr(expr ast.Expr) ast.Expr {
	switch e := expr.(type) {
	case *ast.IndexExpr:
		return e.X
	case *ast.IndexListExpr:
		return e.X
	default:
		return expr
	}
}

func hasInvalidType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	if t == types.Typ[types.Invalid] {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch x := t.(type) {
	case *types.Basic:
		return x.Kind() == types.Invalid
	case *types.Alias:
		if targs := x.TypeArgs(); targs != nil {
			for ta := range targs.Types() {
				if hasInvalidType(ta, seen) {
					return true
				}
			}
		}
		return hasInvalidType(x.Rhs(), seen)
	case *types.Named:
		if targs := x.TypeArgs(); targs != nil {
			for ta := range targs.Types() {
				if hasInvalidType(ta, seen) {
					return true
				}
			}
		}
		orig := x.Origin()
		if !seen[orig] {
			seen[orig] = true
			if hasInvalidType(orig.Underlying(), seen) {
				return true
			}
		}
		return false
	case *types.Pointer:
		return hasInvalidType(x.Elem(), seen)
	case *types.Slice:
		return hasInvalidType(x.Elem(), seen)
	case *types.Array:
		return hasInvalidType(x.Elem(), seen)
	case *types.Map:
		return hasInvalidType(x.Key(), seen) || hasInvalidType(x.Elem(), seen)
	case *types.Chan:
		return hasInvalidType(x.Elem(), seen)
	case *types.Signature:
		if x.Params() != nil {
			for p := range x.Params().Variables() {
				if hasInvalidType(p.Type(), seen) {
					return true
				}
			}
		}
		if x.Results() != nil {
			for r := range x.Results().Variables() {
				if hasInvalidType(r.Type(), seen) {
					return true
				}
			}
		}
		return false
	case *types.Struct:
		for f := range x.Fields() {
			if hasInvalidType(f.Type(), seen) {
				return true
			}
		}
		return false
	case *types.Interface:
		for m := range x.Methods() {
			if hasInvalidType(m.Type(), seen) {
				return true
			}
		}
		return false
	}
	return false
}

func extractSingleSpecParam(pkg *packages.Package, fnDecl *ast.FuncDecl) (*ast.Ident, *types.Var, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	params := fnDecl.Type.Params
	if params == nil || len(params.List) != 1 || len(params.List[0].Names) != 1 {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration `func _` must take exactly one named parameter (e.g. `func _(o *Order)`)", pos)
	}
	if _, isEllipsis := params.List[0].Type.(*ast.Ellipsis); isEllipsis {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration parameter must not be variadic", pos)
	}
	ident := params.List[0].Names[0]
	if ident.Name == "_" {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration parameter must be named (not `_`)", pos)
	}
	obj, ok := pkg.TypesInfo.Defs[ident].(*types.Var)
	if !ok || obj == nil || hasInvalidType(obj.Type(), map[types.Type]bool{}) {
		return nil, nil, fmt.Errorf("homun gen: %s: spec parameter %q has unresolved or invalid type", pos, ident.Name)
	}
	return ident, obj, nil
}

func extractFuncTypeParams(pkg *packages.Package, fnDecl *ast.FuncDecl) ([]*types.TypeParam, error) {
	if fnDecl.Type.TypeParams == nil || len(fnDecl.Type.TypeParams.List) == 0 {
		return nil, nil
	}
	var out []*types.TypeParam
	for _, field := range fnDecl.Type.TypeParams.List {
		for _, ident := range field.Names {
			tn, ok := pkg.TypesInfo.Defs[ident].(*types.TypeName)
			if !ok || tn == nil {
				return nil, fmt.Errorf("homun gen: %s: unresolved type parameter %q", pkg.Fset.Position(ident.Pos()), ident.Name)
			}
			tp, ok := tn.Type().(*types.TypeParam)
			if !ok || hasInvalidType(tp.Constraint(), map[types.Type]bool{}) {
				return nil, fmt.Errorf("homun gen: %s: invalid type parameter %q", pkg.Fset.Position(ident.Pos()), ident.Name)
			}
			out = append(out, tp)
		}
	}
	return out, nil
}

func parseLeadingMarker(pkg *packages.Package, stmt ast.Stmt, paramIdent *ast.Ident, paramObj *types.Var, specAliases map[string]bool, dotImported bool) (*ast.CallExpr, string, error) {
	pos := pkg.Fset.Position(stmt.Pos())
	exprStmt, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)`, `spec.PtrStruct(%s, ...)`, or `spec.Stateful(%s, ...)`", pos, paramIdent.Name, paramIdent.Name, paramIdent.Name)
	}
	call, ok := exprStmt.X.(*ast.CallExpr)
	if !ok {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)`, `spec.PtrStruct(%s, ...)`, or `spec.Stateful(%s, ...)`", pos, paramIdent.Name, paramIdent.Name, paramIdent.Name)
	}
	name, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
	if err != nil {
		return nil, "", err
	}
	if name != "Struct" && name != "PtrStruct" && name != "Stateful" {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)`, `spec.PtrStruct(%s, ...)`, or `spec.Stateful(%s, ...)`, got `spec.%s`", pos, paramIdent.Name, paramIdent.Name, paramIdent.Name, name)
	}
	if len(call.Args) == 0 {
		return nil, "", fmt.Errorf("homun gen: %s: spec.%s requires target parameter %q as first argument", pos, name, paramIdent.Name)
	}
	argIdent, ok := call.Args[0].(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[argIdent] != paramObj {
		return nil, "", fmt.Errorf("homun gen: %s: first argument to spec.%s must be the spec parameter %q", pos, name, paramIdent.Name)
	}
	return call, name, nil
}

// extractTargetTypeName resolves the target *types.TypeName and its canonical type from
// targetTyp, enforcing 1-to-1 ordered type parameter matching for open generic specs and
// preserving concrete generic instantiations (e.g. Page[int]) when allowConcreteInst is true.
func extractTargetTypeName(pkg *packages.Package, pos token.Pos, targetTyp types.Type, funcTPs []*types.TypeParam, allowConcreteInst bool) (*types.TypeName, types.Type, bool, error) {
	p := pkg.Fset.Position(pos)
	switch x := targetTyp.(type) {
	case *types.Alias:
		targs := x.TypeArgs()
		isConcrete, err := verifyTypeParamMatch(p, x.Obj().Name(), targs, funcTPs, allowConcreteInst)
		if err != nil {
			return nil, nil, false, err
		}
		if isConcrete {
			return x.Obj(), x, true, nil
		}
		return x.Obj(), x.Obj().Type(), false, nil
	case *types.Named:
		targs := x.TypeArgs()
		isConcrete, err := verifyTypeParamMatch(p, x.Obj().Name(), targs, funcTPs, allowConcreteInst)
		if err != nil {
			return nil, nil, false, err
		}
		if isConcrete {
			return x.Obj(), x, true, nil
		}
		return x.Obj(), x.Origin(), false, nil
	default:
		return nil, nil, false, fmt.Errorf("homun gen: %s: spec target must be a named struct or interface type, got %s", p, targetTyp)
	}
}

func verifyTypeParamMatch(pos token.Position, name string, targs *types.TypeList, funcTPs []*types.TypeParam, allowConcreteInst bool) (bool, error) {
	if len(funcTPs) == 0 {
		if targs != nil && targs.Len() > 0 {
			if !allowConcreteInst {
				return false, fmt.Errorf("homun gen: %s: concrete generic instantiation %s[...] is not supported for spec.Stateful; write a generic spec `func _[T ...](x %s[T])` or declare a type alias", pos, name, name)
			}
			return true, nil
		}
		return false, nil
	}
	if targs == nil || targs.Len() != len(funcTPs) {
		return false, fmt.Errorf("homun gen: %s: generic spec type arguments on %s must match `func _` type parameters 1-to-1 in declaration order", pos, name)
	}
	for i, tp := range funcTPs {
		if !types.Identical(targs.At(i), tp) {
			return false, fmt.Errorf("homun gen: %s: generic spec type argument %d on %s must be %s (in declaration order; partial, reordered, or repeated instantiations are not supported)", pos, i+1, name, tp.Obj().Name())
		}
	}
	return false, nil
}

func canonicalTargetKey(t types.Type) string {
	return canonicalSCCKey(t)
}

func buildFuncToDeclTPMap(funcTPs []*types.TypeParam, declTyp types.Type) map[*types.TypeParam]types.Type {
	if len(funcTPs) == 0 {
		return nil
	}
	declTPs := typeParamsOf(declTyp)
	if declTPs == nil || declTPs.Len() != len(funcTPs) {
		return nil
	}
	m := make(map[*types.TypeParam]types.Type, len(funcTPs))
	for i, ftp := range funcTPs {
		m[ftp] = declTPs.At(i)
	}
	return m
}

// substituteTypeParams recursively replaces spec-function type parameters (e.g. `E`)
// with the target declaration's canonical type parameters (e.g. `T`) so emitted
// `spec.Custom` generic type arguments bind cleanly in `Default<Stem>Gens[T any]`.
func substituteTypeParams(t types.Type, tpMap map[*types.TypeParam]types.Type) types.Type {
	if len(tpMap) == 0 || t == nil {
		return t
	}
	switch x := t.(type) {
	case *types.TypeParam:
		if repl, ok := tpMap[x]; ok {
			return repl
		}
		return x
	case *types.Pointer:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewPointer(elem)
	case *types.Slice:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewSlice(elem)
	case *types.Array:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewArray(elem, x.Len())
	case *types.Map:
		k := substituteTypeParams(x.Key(), tpMap)
		v := substituteTypeParams(x.Elem(), tpMap)
		if k == x.Key() && v == x.Elem() {
			return x
		}
		return types.NewMap(k, v)
	case *types.Chan:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewChan(x.Dir(), elem)
	case *types.Alias:
		targs := x.TypeArgs()
		if targs == nil || targs.Len() == 0 {
			return x
		}
		newArgs := make([]types.Type, targs.Len())
		changed := false
		for i := range targs.Len() {
			a := targs.At(i)
			na := substituteTypeParams(a, tpMap)
			newArgs[i] = na
			if na != a {
				changed = true
			}
		}
		if !changed {
			return x
		}
		if inst, err := types.Instantiate(nil, x.Origin(), newArgs, false); err == nil {
			return inst
		}
		return x
	case *types.Named:
		targs := x.TypeArgs()
		if targs == nil || targs.Len() == 0 {
			return x
		}
		newArgs := make([]types.Type, targs.Len())
		changed := false
		for i := range targs.Len() {
			a := targs.At(i)
			na := substituteTypeParams(a, tpMap)
			newArgs[i] = na
			if na != a {
				changed = true
			}
		}
		if !changed {
			return x
		}
		if inst, err := types.Instantiate(nil, x.Origin(), newArgs, false); err == nil {
			return inst
		}
		return x
	case *types.Struct:
		fields := make([]*types.Var, x.NumFields())
		tags := make([]string, x.NumFields())
		changed := false
		for i := range x.NumFields() {
			f := x.Field(i)
			ft := substituteTypeParams(f.Type(), tpMap)
			tags[i] = x.Tag(i)
			if ft != f.Type() {
				changed = true
				fields[i] = types.NewField(f.Pos(), f.Pkg(), f.Name(), ft, f.Embedded())
			} else {
				fields[i] = f
			}
		}
		if !changed {
			return x
		}
		return types.NewStruct(fields, tags)
	case *types.Tuple:
		vars := make([]*types.Var, x.Len())
		changed := false
		for i := range x.Len() {
			v := x.At(i)
			vt := substituteTypeParams(v.Type(), tpMap)
			if vt != v.Type() {
				changed = true
				vars[i] = types.NewVar(v.Pos(), v.Pkg(), v.Name(), vt)
			} else {
				vars[i] = v
			}
		}
		if !changed {
			return x
		}
		return types.NewTuple(vars...)
	case *types.Signature:
		params, _ := substituteTypeParams(x.Params(), tpMap).(*types.Tuple)
		results, _ := substituteTypeParams(x.Results(), tpMap).(*types.Tuple)
		if params == x.Params() && results == x.Results() {
			return x
		}
		return types.NewSignatureType(x.Recv(), nil, nil, params, results, x.Variadic())
	case *types.Interface:
		changed := false
		methods := make([]*types.Func, x.NumExplicitMethods())
		for i := range x.NumExplicitMethods() {
			m := x.ExplicitMethod(i)
			sig, _ := m.Type().(*types.Signature)
			ns, _ := substituteTypeParams(sig, tpMap).(*types.Signature)
			if ns != sig {
				changed = true
				methods[i] = types.NewFunc(m.Pos(), m.Pkg(), m.Name(), ns)
			} else {
				methods[i] = m
			}
		}
		embeddeds := make([]types.Type, x.NumEmbeddeds())
		for i := range x.NumEmbeddeds() {
			et := x.EmbeddedType(i)
			if union, ok := et.(*types.Union); ok {
				terms := make([]*types.Term, union.Len())
				uChanged := false
				for j := range union.Len() {
					tm := union.Term(j)
					nt := substituteTypeParams(tm.Type(), tpMap)
					if nt != tm.Type() {
						uChanged = true
						changed = true
						terms[j] = types.NewTerm(tm.Tilde(), nt)
					} else {
						terms[j] = tm
					}
				}
				if uChanged {
					embeddeds[i] = types.NewUnion(terms)
				} else {
					embeddeds[i] = et
				}
				continue
			}
			nt := substituteTypeParams(et, tpMap)
			if nt != et {
				changed = true
			}
			embeddeds[i] = nt
		}
		if !changed {
			return x
		}
		iface := types.NewInterfaceType(methods, embeddeds)
		iface.Complete()
		return iface
	default:
		return t
	}
}
