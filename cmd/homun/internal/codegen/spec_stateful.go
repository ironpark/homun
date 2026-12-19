package codegen

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

func parseStatefulSpec(
	pkg *packages.Package,
	fnDecl *ast.FuncDecl,
	paramObj *types.Var,
	funcTPs []*types.TypeParam,
	markerCall *ast.CallExpr,
	specAliases map[string]bool,
	dotImported bool,
) (*statefulTarget, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	tn, declTyp, _, err := extractTargetTypeName(pkg, fnDecl.Pos(), paramObj.Type(), funcTPs, false)
	if err != nil {
		return nil, err
	}
	unaliased := types.Unalias(declTyp)
	iface, ok := unaliased.Underlying().(*types.Interface)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: spec.Stateful target %s is not an interface type", pos, tn.Name())
	}
	if !iface.IsMethodSet() {
		return nil, fmt.Errorf("homun gen: %s: constraint-only interface %q is not supported", pos, tn.Name())
	}
	if iface.NumMethods() == 0 {
		return nil, fmt.Errorf("homun gen: %s: interface %q has no methods", pos, tn.Name())
	}
	for m := range iface.Methods() {
		if hasInvalidType(m.Type(), map[types.Type]bool{}) {
			return nil, fmt.Errorf("homun gen: %s: interface %s method %s has unresolved or invalid type", pos, tn.Name(), m.Name())
		}
	}

	tgt := &statefulTarget{
		stem:        tn.Name(),
		obj:         tn,
		typ:         declTyp,
		skipMethods: make(map[string]bool),
		customArgs:  make(map[string]bool),
	}

	// Parse StatefulOption arguments on spec.Stateful(s, opts...).
	seenName := false
	for _, optExpr := range markerCall.Args[1:] {
		optCall, ok := optExpr.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: spec.Stateful option must be a direct call (e.g. spec.Name(...))", pkg.Fset.Position(optExpr.Pos()))
		}
		optName, err := resolveSpecFunc(pkg, optCall, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		if optName != "Name" {
			return nil, fmt.Errorf("homun gen: %s: spec.%s is not a valid spec.Stateful option", pkg.Fset.Position(optCall.Pos()), optName)
		}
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
	}

	// Build interface method lookup map by method name (instantiated generic interfaces
	// produce distinct *types.Func objects, so matching by method name after MethodVal check is exact).
	ifaceMethods := make(map[string]*types.Func, iface.NumMethods())
	for m := range iface.Methods() {
		ifaceMethods[m.Name()] = m
	}

	type bundleVarState struct {
		poolIndex int
		rawName   string
	}
	bundleVars := make(map[*types.Var]*bundleVarState)
	seenExportedPool := make(map[string]string)
	type paramKey struct {
		method string
		param  string
	}
	seenParamBind := make(map[paramKey]string)

	for _, stmt := range fnDecl.Body.List[1:] {
		stmtPos := pkg.Fset.Position(stmt.Pos())
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` bindings are allowed in spec.Stateful body", stmtPos)
			}
			lhsIdent, ok := s.Lhs[0].(*ast.Ident)
			if !ok || lhsIdent.Name == "_" {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle must be assigned to a named local variable", stmtPos)
			}
			rhsCall, ok := s.Rhs[0].(*ast.CallExpr)
			if !ok {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` bindings are allowed in spec.Stateful body", stmtPos)
			}
			fnName, err := resolveSpecFunc(pkg, rhsCall, specAliases, dotImported)
			if err != nil {
				return nil, err
			}
			if fnName != "Bundle" {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` may be assigned in spec.Stateful body", stmtPos)
			}
			poolName, err := evalStringConst(pkg, rhsCall.Args[0], "spec.Bundle")
			if err != nil {
				return nil, err
			}
			if !token.IsIdentifier(poolName) || poolName == "_" {
				return nil, fmt.Errorf("homun gen: %s: invalid spec.Bundle pool name %q (must be a valid Go identifier)", stmtPos, poolName)
			}
			exportedPool := exportIdent(poolName)
			if prev, dup := seenExportedPool[exportedPool]; dup {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.Bundle pool %q on %s (collides with %q as Bundle%s)", stmtPos, poolName, tgt.stem, prev, exportedPool)
			}
			seenExportedPool[exportedPool] = poolName
			vObj, ok := pkg.TypesInfo.Defs[lhsIdent].(*types.Var)
			if !ok || vObj == nil {
				return nil, fmt.Errorf("homun gen: %s: unresolved bundle variable %q", stmtPos, lhsIdent.Name)
			}
			idx := len(tgt.bundles)
			tgt.bundles = append(tgt.bundles, bundlePoolSpec{
				rawName:      poolName,
				exportedName: exportedPool,
			})
			bundleVars[vObj] = &bundleVarState{poolIndex: idx, rawName: poolName}

		case *ast.ExprStmt:
			call, ok := s.X.(*ast.CallExpr)
			if !ok {
				return nil, fmt.Errorf("homun gen: %s: only spec.Skip, spec.CustomArgs, and pool.Bind/BindMixed calls are allowed in spec.Stateful body", stmtPos)
			}
			// Check if this is `poolVar.Bind(...)` or `poolVar.BindMixed(...)`.
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if recvIdent, ok := sel.X.(*ast.Ident); ok {
					if vObj, ok := pkg.TypesInfo.Uses[recvIdent].(*types.Var); ok {
						if bv, isBundle := bundleVars[vObj]; isBundle {
							if sel.Sel.Name != "Bind" && sel.Sel.Name != "BindMixed" {
								return nil, fmt.Errorf("homun gen: %s: unsupported method %s on spec.BundleSpec (expected Bind or BindMixed)", stmtPos, sel.Sel.Name)
							}
							if call.Ellipsis.IsValid() || len(call.Args) != 2 {
								return nil, fmt.Errorf("homun gen: %s: %s.%s expects (method, paramName)", stmtPos, recvIdent.Name, sel.Sel.Name)
							}
							methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
							if err != nil {
								return nil, err
							}
							paramName, err := evalStringConst(pkg, call.Args[1], "Bundle."+sel.Sel.Name+" param")
							if err != nil {
								return nil, err
							}
							if paramName == "_" {
								return nil, fmt.Errorf("homun gen: %s: cannot bind blank parameter \"_\"; use positional names arg0, arg1, ... for unnamed parameters", stmtPos)
							}
							if err := validateMethodParamName(stmtPos, tgt.stem, ifaceMethods[methodName], paramName); err != nil {
								return nil, err
							}
							pk := paramKey{method: methodName, param: paramName}
							if prevPool, dup := seenParamBind[pk]; dup {
								return nil, fmt.Errorf("homun gen: %s: duplicate bundle binding for %s.%s.%s (already bound to pool %q)", stmtPos, tgt.stem, methodName, paramName, prevPool)
							}
							seenParamBind[pk] = bv.rawName
							tgt.bundles[bv.poolIndex].selectors = append(tgt.bundles[bv.poolIndex].selectors, bundleSelectorSpec{
								method: methodName,
								param:  paramName,
								mixed:  sel.Sel.Name == "BindMixed",
							})
							continue
						}
					}
				}
			}

			fnName, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
			if err != nil {
				return nil, err
			}
			switch fnName {
			case "Skip":
				methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
				if err != nil {
					return nil, err
				}
				if tgt.skipMethods[methodName] {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.Skip on %s.%s", stmtPos, tgt.stem, methodName)
				}
				if tgt.customArgs[methodName] {
					return nil, fmt.Errorf("homun gen: %s: %s.%s cannot appear in both spec.Skip and spec.CustomArgs", stmtPos, tgt.stem, methodName)
				}
				tgt.skipMethods[methodName] = true

			case "CustomArgs":
				methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
				if err != nil {
					return nil, err
				}
				if tgt.customArgs[methodName] {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.CustomArgs on %s.%s", stmtPos, tgt.stem, methodName)
				}
				if tgt.skipMethods[methodName] {
					return nil, fmt.Errorf("homun gen: %s: %s.%s cannot appear in both spec.Skip and spec.CustomArgs", stmtPos, tgt.stem, methodName)
				}
				tgt.customArgs[methodName] = true

			default:
				return nil, fmt.Errorf("homun gen: %s: spec.%s is not valid inside spec.Stateful body", stmtPos, fnName)
			}

		default:
			return nil, fmt.Errorf("homun gen: %s: unsupported statement in spec.Stateful body", stmtPos)
		}
	}

	// Cross-check bundle pools: non-empty and no conflicts with Skip/CustomArgs.
	for _, pool := range tgt.bundles {
		if len(pool.selectors) == 0 {
			return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) has no Bind/BindMixed selectors", pos, pool.rawName)
		}
		for _, sel := range pool.selectors {
			if tgt.skipMethods[sel.method] {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) cannot bind skipped method %s.%s", pos, pool.rawName, tgt.stem, sel.method)
			}
			if tgt.customArgs[sel.method] {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) cannot be combined with spec.CustomArgs on %s.%s", pos, pool.rawName, tgt.stem, sel.method)
			}
		}
	}

	return tgt, nil
}

func resolveInterfaceMethodVal(pkg *packages.Package, expr ast.Expr, paramObj *types.Var, ifaceMethods map[string]*types.Func) (string, error) {
	pos := pkg.Fset.Position(expr.Pos())
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", fmt.Errorf("homun gen: %s: expected method value `%s.<Method>`", pos, paramObj.Name())
	}
	baseIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[baseIdent] != paramObj {
		return "", fmt.Errorf("homun gen: %s: method reference must be a method value on spec receiver `%s.<Method>` (not a method expression or other value)", pos, paramObj.Name())
	}
	selection := pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.MethodVal {
		return "", fmt.Errorf("homun gen: %s: `%s.%s` is not a method value", pos, paramObj.Name(), sel.Sel.Name)
	}
	methodName := sel.Sel.Name
	if _, ok := ifaceMethods[methodName]; !ok {
		return "", fmt.Errorf("homun gen: %s: method %s does not exist on target interface", pos, methodName)
	}
	return methodName, nil
}

func validateMethodParamName(pos token.Position, ifaceStem string, fn *types.Func, want string) error {
	sig := fn.Type().(*types.Signature)
	pTuple := sig.Params()
	startIdx := 0
	if pTuple.Len() > 0 && isContextType(pTuple.At(0).Type()) {
		if pTuple.At(0).Name() == want {
			return fmt.Errorf("homun gen: %s: cannot bind leading context.Context parameter %q on %s.%s", pos, want, ifaceStem, fn.Name())
		}
		startIdx = 1
	}
	var bindable []string
	for p := startIdx; p < pTuple.Len(); p++ {
		rn := pTuple.At(p).Name()
		posName := fmt.Sprintf("arg%d", p-startIdx)
		if rn != "" && rn != "_" {
			bindable = append(bindable, rn)
			if rn == want {
				return nil
			}
		} else {
			bindable = append(bindable, posName)
			if posName == want {
				return nil
			}
		}
	}
	if len(bindable) == 0 {
		return fmt.Errorf("homun gen: %s: %s.%s has no bindable parameters", pos, ifaceStem, fn.Name())
	}
	return fmt.Errorf("homun gen: %s: %s.%s has no parameter %q (bindable parameters: %s)",
		pos, ifaceStem, fn.Name(), want, strings.Join(bindable, ", "))
}
