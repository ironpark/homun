package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"maps"
	"slices"
	"strings"
)

type bundlePoolIR struct {
	rawName      string
	exportedName string
	methodName   string
	rawType      types.Type
	typeExpr     string
	hasTypeParam bool
}

type paramIR struct {
	name          string
	rawName       string
	isUnnamed     bool
	fieldName     string
	gensFieldName string
	typeExpr      string
	rawType       types.Type
	genExpr       string
	isError       bool
	cloneable     bool
	bundlePool    *bundlePoolIR
	bundleMixed   bool
}

type methodIR struct {
	name                string
	hasCtx              bool
	ctxParam            string
	customArgs          bool
	params              []paramIR
	results             []paramIR
	boundPools          []*bundlePoolIR
	ambiguousPositional map[string]int
}

func (m methodIR) hasBundles() bool {
	return len(m.boundPools) > 0
}

func (m methodIR) hasStrictBundles() bool {
	for _, p := range m.params {
		if p.bundlePool != nil && !p.bundleMixed {
			return true
		}
	}
	return false
}

func (m methodIR) hasMixedBundles() bool {
	for _, p := range m.params {
		if p.bundlePool != nil && p.bundleMixed {
			return true
		}
	}
	return false
}

func (m methodIR) hasUnboundParams() bool {
	for _, p := range m.params {
		if p.bundlePool == nil {
			return true
		}
	}
	return false
}

func (m methodIR) hasFallbackArgsGens() bool {
	return m.hasUnboundParams() || m.hasMixedBundles()
}

type statefulCtx struct {
	ifaceName   string
	ifaceExpr   string
	modelIface  string
	builderType string

	tps                []typeParamIR
	tpDecl             string
	tpArgs             string
	allDecl            string
	allArgs            string
	modelTP            string
	tpSet              map[string]bool
	tpGenVars          map[string]string
	tpCloneFields      map[string]string
	tpNoCloneFields    map[string]string
	tpWithCloneMethods map[string]string
	tpNoCloneMethods   map[string]string
	tpGenParams        []string
	tpGenCallArgs      []string
	tpGenFields        map[string]string

	actRecv string
	bRecv   string
	gRecv   string
	mVar    string
	sVar    string
	sutVar  string
	argsVar string
	descVar string
	specVar string

	statefulAlias          string
	fmtAlias               string
	mathAlias              string
	reflectAlias           string
	mutableHelperName      string
	unsafeBundleHelperName string

	methods              []methodIR
	bundlePools          []*bundlePoolIR
	hasCustomArgs        bool
	hasGenericBundlePool bool
	needsValidate        bool

	unboundMethodName   map[string]string
	mixedProbMethodName map[string]string
}

// safeVar picks a local or receiver identifier that never collides with interface
// type parameters or currently registered import aliases.
func (c *statefulCtx) safeVar(g *generator, base, fallback string) string {
	conflicts := func(name string) bool {
		if c.tpSet[name] {
			return true
		}
		_, usedAlias := g.imports.byAlias[name]
		return usedAlias
	}
	if !conflicts(base) {
		return base
	}
	name := fallback
	for i := 2; conflicts(name); i++ {
		name = fmt.Sprintf("%s%d", fallback, i)
	}
	return name
}

func (g *generator) emitStateful(b *bytes.Buffer, tgt *statefulTarget) error {
	ctx, iface, err := g.prepareStatefulCtx(tgt)
	if err != nil {
		return err
	}
	g.typeParamGenVars = ctx.tpGenVars
	defer func() { g.typeParamGenVars = nil }()

	if err := g.analyzeStatefulMethods(ctx, iface, tgt); err != nil {
		return err
	}
	if err := g.resolveStatefulBundles(ctx, tgt.bundles); err != nil {
		return err
	}
	if err := g.prepareStatefulParamGens(ctx); err != nil {
		return err
	}
	if err := g.emitStatefulArgsAndGens(b, ctx); err != nil {
		return err
	}
	g.emitStatefulModelInterface(b, ctx)
	g.emitStatefulActions(b, ctx)
	g.emitStatefulSuiteBuilder(b, ctx)
	if ctx.needsValidate {
		g.emitStatefulValidate(b, ctx)
	}
	g.emitStatefulConfigs(b, ctx)
	return nil
}

func (g *generator) prepareStatefulCtx(tgt *statefulTarget) (*statefulCtx, *types.Interface, error) {
	tn := tgt.obj
	ifaceName := tgt.stem
	unaliased := types.Unalias(tgt.typ)
	iface, ok := unaliased.Underlying().(*types.Interface)
	if !ok {
		return nil, nil, fmt.Errorf("homun gen: %q is not an interface type", ifaceName)
	}
	if !iface.IsMethodSet() {
		return nil, nil, fmt.Errorf("homun gen: constraint-only interface %q is not supported", ifaceName)
	}
	if iface.NumMethods() == 0 {
		return nil, nil, fmt.Errorf("homun gen: interface %q has no methods", ifaceName)
	}
	if !tn.Exported() && !g.isInOutPkg(tn.Pkg()) {
		return nil, nil, fmt.Errorf("homun gen: interface %q is unexported and cannot be generated into package %s", tn.Name(), g.outPkg)
	}

	tps, err := g.extractTypeParamsFromType(tgt.typ, ifaceName)
	if err != nil {
		return nil, nil, err
	}

	ctx := &statefulCtx{
		ifaceName:          ifaceName,
		modelIface:         ifaceName + "Model",
		builderType:        ifaceName + "SuiteBuilder",
		tps:                tps,
		tpDecl:             formatTypeParamDecl(tps),
		tpArgs:             formatTypeParamArgs(tps),
		tpSet:              make(map[string]bool, len(tps)),
		tpGenVars:          make(map[string]string, len(tps)),
		tpCloneFields:      make(map[string]string, len(tps)),
		tpNoCloneFields:    make(map[string]string, len(tps)),
		tpWithCloneMethods: make(map[string]string, len(tps)),
		tpNoCloneMethods:   make(map[string]string, len(tps)),
	}
	usedTPVars := make(map[string]bool, len(tps))
	usedCloneFields := make(map[string]bool, len(tps)*2)
	usedCloneMethods := make(map[string]bool, len(tps)*2)
	for _, tp := range tps {
		ctx.tpSet[tp.name] = true
		ctx.tpGenVars[tp.name] = uniqueIdent("gen"+tp.name, usedTPVars)
		ctx.tpCloneFields[tp.name] = uniqueIdent("clone"+tp.name, usedCloneFields)
		ctx.tpNoCloneFields[tp.name] = uniqueIdent("noClone"+tp.name, usedCloneFields)
		ctx.tpWithCloneMethods[tp.name] = uniqueIdent("WithClone"+exportIdent(tp.name), usedCloneMethods)
		ctx.tpNoCloneMethods[tp.name] = uniqueIdent("NoClone"+exportIdent(tp.name), usedCloneMethods)
	}

	// Validate spec.Skip, spec.CustomArgs, and spec.Bundle entries against the actual interface method set.
	ifaceMethodNames := make(map[string]bool, iface.NumMethods())
	for fn := range iface.Methods() {
		ifaceMethodNames[fn.Name()] = true
	}
	for _, mname := range slices.Sorted(maps.Keys(tgt.skipMethods)) {
		if !ifaceMethodNames[mname] {
			return nil, nil, fmt.Errorf("homun gen: spec.Skip: method %s.%s does not exist", ifaceName, mname)
		}
	}
	for _, mname := range slices.Sorted(maps.Keys(tgt.customArgs)) {
		if !ifaceMethodNames[mname] {
			return nil, nil, fmt.Errorf("homun gen: spec.CustomArgs: method %s.%s does not exist", ifaceName, mname)
		}
	}
	for _, pool := range tgt.bundles {
		for _, sel := range pool.selectors {
			if !ifaceMethodNames[sel.method] {
				return nil, nil, fmt.Errorf("homun gen: spec.Bundle pool %q: method %s.%s does not exist", pool.rawName, ifaceName, sel.method)
			}
		}
	}

	if err := g.declareTopLevel(ctx.modelIface); err != nil {
		return nil, nil, err
	}
	if err := g.declareTopLevel(ctx.builderType); err != nil {
		return nil, nil, err
	}
	if err := g.declareTopLevel("New" + ifaceName + "Suite"); err != nil {
		return nil, nil, err
	}

	// Avoid shadowing when the interface itself or one of its type parameters is named "M".
	modelTP := "M"
	if ifaceName == modelTP || ctx.tpSet[modelTP] {
		modelTP = "Model"
		for i := 2; ifaceName == modelTP || ctx.tpSet[modelTP]; i++ {
			modelTP = fmt.Sprintf("Model%d", i)
		}
	}
	ctx.modelTP = modelTP

	ctx.actRecv = ctx.safeVar(g, "a", "act")
	ctx.bRecv = ctx.safeVar(g, "b", "bld")
	ctx.gRecv = ctx.safeVar(g, "g", "gens")
	ctx.mVar = ctx.safeVar(g, "m", "mdl")
	ctx.sVar = ctx.safeVar(g, "s", "src")
	ctx.sutVar = ctx.safeVar(g, "sut", "target")
	ctx.argsVar = ctx.safeVar(g, "args", "callArg")
	ctx.descVar = ctx.safeVar(g, "desc", "obsDesc")
	ctx.specVar = ctx.safeVar(g, "spec", "modelSpec")

	ctx.allDecl = formatTypeParamDeclWithExtra(tps, modelTP+" any")
	ctx.allArgs = formatTypeParamArgsWithExtra(tps, modelTP)
	ctx.ifaceExpr = g.targetTypeExpr(tn, tps)
	ctx.statefulAlias = g.imports.add("github.com/ironpark/homun/stateful", "stateful")

	return ctx, iface, nil
}

func (g *generator) analyzeStatefulMethods(ctx *statefulCtx, iface *types.Interface, tgt *statefulTarget) error {
	methods := make([]methodIR, 0, iface.NumMethods())
	for fn := range iface.Methods() {
		if tgt.skipMethods[fn.Name()] {
			continue
		}
		if !fn.Exported() && !g.isInOutPkg(fn.Pkg()) {
			return fmt.Errorf("homun gen: %s.%s is unexported and cannot be invoked from package %s", ctx.ifaceName, fn.Name(), g.outPkg)
		}
		sig := fn.Type().(*types.Signature)
		if sig.Variadic() {
			return fmt.Errorf("homun gen: %s.%s: variadic methods are not supported (skip with spec.Skip(s.%s))", ctx.ifaceName, fn.Name(), fn.Name())
		}

		isCustom := tgt.customArgs[fn.Name()]
		if isCustom {
			ctx.hasCustomArgs = true
		}

		mir := methodIR{name: fn.Name(), customArgs: isCustom}
		pTuple := sig.Params()
		startIdx := 0
		if pTuple.Len() > 0 && isContextType(pTuple.At(0).Type()) {
			mir.hasCtx = true
			if cname := pTuple.At(0).Name(); cname != "" && cname != "_" {
				mir.ctxParam = cname
			}
			startIdx = 1
			g.imports.add("context", "context")
		}

		explicitParamNames := make(map[string]bool, pTuple.Len())
		usedParamNames := make(map[string]bool, pTuple.Len())
		for p := startIdx; p < pTuple.Len(); p++ {
			if rn := pTuple.At(p).Name(); rn != "" && rn != "_" {
				explicitParamNames[rn] = true
				usedParamNames[rn] = true
			}
		}

		usedFieldNames := make(map[string]bool)
		usedGensFieldNames := map[string]bool{"Gen": true} // reserve ArgsGens.Gen() method name
		for p := startIdx; p < pTuple.Len(); p++ {
			v := pTuple.At(p)
			if err := g.checkVisibleFromOutPkg(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s param %d: %w", ctx.ifaceName, fn.Name(), p, err)
			}
			rawName := v.Name()
			isUnnamed := rawName == "" || rawName == "_"
			pname := rawName
			if isUnnamed {
				posName := fmt.Sprintf("arg%d", p-startIdx)
				if explicitParamNames[posName] {
					if mir.ambiguousPositional == nil {
						mir.ambiguousPositional = make(map[string]int)
					}
					mir.ambiguousPositional[posName] = p - startIdx
					pname = uniqueIdent(posName, usedParamNames)
				} else {
					pname = posName
					usedParamNames[pname] = true
				}
			}
			fname := uniqueIdent(exportIdent(pname), usedFieldNames)
			gfname := uniqueIdent(exportIdent(pname), usedGensFieldNames)
			mir.params = append(mir.params, paramIR{
				name:          pname,
				rawName:       rawName,
				isUnnamed:     isUnnamed,
				fieldName:     fname,
				gensFieldName: gfname,
				typeExpr:      g.typeString(v.Type()),
				rawType:       v.Type(),
			})
		}

		usedResultNames := map[string]bool{
			ctx.mVar: true, ctx.argsVar: true, "callArgs": true,
			ctx.actRecv: true, ctx.sutVar: true, ctx.descVar: true,
		}
		rTuple := sig.Results()
		for r := range rTuple.Len() {
			v := rTuple.At(r)
			if err := g.checkVisibleFromOutPkg(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s result %d: %w", ctx.ifaceName, fn.Name(), r, err)
			}
			isErr := isErrorType(v.Type())
			if !isErr {
				unaliasedRes := types.Unalias(v.Type())
				if _, isTP := unaliasedRes.(*types.TypeParam); !isTP {
					if _, isIface := unaliasedRes.Underlying().(*types.Interface); isIface {
						return fmt.Errorf("homun gen: %s.%s result %d (%s): interface/handle return types are not supported (skip with spec.Skip(%q))",
							ctx.ifaceName, fn.Name(), r, v.Type(), fn.Name())
					}
				}
				if err := g.validateCloneableType(v.Type(), map[string]bool{}, 0); err != nil {
					return fmt.Errorf("homun gen: %s.%s result %d: %w", ctx.ifaceName, fn.Name(), r, err)
				}
			}
			rname := v.Name()
			if rname == "" || rname == "_" {
				if isErr {
					rname = "err"
				} else {
					rname = fmt.Sprintf("res%d", r)
				}
			}
			gotName := uniqueIdent("got"+exportIdent(rname), usedResultNames)
			mir.results = append(mir.results, paramIR{
				name:      gotName,
				fieldName: exportIdent(rname),
				typeExpr:  g.typeString(v.Type()),
				rawType:   v.Type(),
				isError:   isErr,
				cloneable: !isErr && g.isMutableType(v.Type(), map[types.Type]bool{}),
			})
		}
		methods = append(methods, mir)
	}
	if len(methods) == 0 {
		return fmt.Errorf("homun gen: interface %q has no remaining methods after spec.Skip", ctx.ifaceName)
	}
	ctx.methods = methods
	return nil
}

// resolveStatefulBundles resolves and validates spec.Bundle pools before parameter generator
// synthesis so invalid bundle handle types (e.g. any, struct{ V any }, float64) report
// clear spec.Bundle errors.
func (g *generator) resolveStatefulBundles(ctx *statefulCtx, rawBundles []bundlePoolSpec) error {
	methodIdxByName := make(map[string]int, len(ctx.methods))
	modelMethodNames := map[string]bool{"InitSUT": true, "InitModel": true}
	for i, m := range ctx.methods {
		methodIdxByName[m.name] = i
		modelMethodNames["Model"+m.name] = true
	}

	for _, poolSpec := range rawBundles {
		methodName := "Bundle" + poolSpec.exportedName
		if modelMethodNames[methodName] {
			return fmt.Errorf("homun gen: spec.Bundle pool %q method %s collides with existing %sModel method", poolSpec.rawName, methodName, ctx.ifaceName)
		}
		modelMethodNames[methodName] = true

		type boundRef struct {
			mi    int
			pi    int
			mixed bool
		}
		refs := make([]boundRef, 0, len(poolSpec.selectors))
		var firstType types.Type
		var firstTypeExpr string
		var firstSel bundleSelectorSpec

		for _, sel := range poolSpec.selectors {
			mi, ok := methodIdxByName[sel.method]
			if !ok {
				return fmt.Errorf("homun gen: spec.Bundle pool %q: method %s.%s is not available", poolSpec.rawName, ctx.ifaceName, sel.method)
			}
			m := &ctx.methods[mi]
			if m.hasCtx && m.ctxParam != "" && sel.param == m.ctxParam {
				return fmt.Errorf("homun gen: spec.Bundle pool %q: cannot bind leading context.Context parameter %s.%s.%s", poolSpec.rawName, ctx.ifaceName, m.name, sel.param)
			}
			if posIdx, amb := m.ambiguousPositional[sel.param]; amb {
				return fmt.Errorf("homun gen: spec.Bundle pool %q: parameter selector %q on %s.%s is ambiguous (parameter %d is unnamed while another parameter is explicitly named %q); give all parameters explicit names",
					poolSpec.rawName, sel.param, ctx.ifaceName, m.name, posIdx, sel.param)
			}
			pi := -1
			for idx, p := range m.params {
				if p.name == sel.param {
					pi = idx
					break
				}
			}
			if pi < 0 {
				if m.hasCtx && len(m.params) == 0 {
					return fmt.Errorf("homun gen: spec.Bundle pool %q: %s.%s has no bindable parameters (leading context.Context cannot be bound)", poolSpec.rawName, ctx.ifaceName, m.name)
				}
				if len(m.params) == 0 {
					return fmt.Errorf("homun gen: spec.Bundle pool %q: %s.%s has no parameters (cannot bind %q)", poolSpec.rawName, ctx.ifaceName, m.name, sel.param)
				}
				avail := make([]string, len(m.params))
				for idx, p := range m.params {
					avail[idx] = p.name
				}
				return fmt.Errorf("homun gen: spec.Bundle pool %q: parameter %q not found on %s.%s (available: %s)", poolSpec.rawName, sel.param, ctx.ifaceName, m.name, strings.Join(avail, ", "))
			}

			pType := m.params[pi].rawType
			if firstType == nil {
				firstType = pType
				firstTypeExpr = m.params[pi].typeExpr
				firstSel = sel
			} else if !types.Identical(types.Unalias(firstType), types.Unalias(pType)) {
				return fmt.Errorf("homun gen: spec.Bundle pool %q: mismatched parameter types: %s.%s.%s has type %s, %s.%s.%s has type %s",
					poolSpec.rawName, ctx.ifaceName, firstSel.method, firstSel.param, g.formatTypeForError(firstType), ctx.ifaceName, sel.method, sel.param, g.formatTypeForError(pType))
			}
			refs = append(refs, boundRef{mi: mi, pi: pi, mixed: sel.mixed})
		}

		hasTP, err := g.validateBundleHandleType(firstType, map[string]bool{}, 0)
		if err != nil {
			return fmt.Errorf("homun gen: spec.Bundle pool %q (%s.%s.%s): %w", poolSpec.rawName, ctx.ifaceName, firstSel.method, firstSel.param, err)
		}
		if hasTP {
			ctx.hasGenericBundlePool = true
		}

		poolIR := &bundlePoolIR{
			rawName:      poolSpec.rawName,
			exportedName: poolSpec.exportedName,
			methodName:   methodName,
			rawType:      firstType,
			typeExpr:     firstTypeExpr,
			hasTypeParam: hasTP,
		}
		ctx.bundlePools = append(ctx.bundlePools, poolIR)
		for _, ref := range refs {
			ctx.methods[ref.mi].params[ref.pi].bundlePool = poolIR
			ctx.methods[ref.mi].params[ref.pi].bundleMixed = ref.mixed
		}
	}
	return nil
}

func (g *generator) prepareStatefulParamGens(ctx *statefulCtx) error {
	needsFmt := false
	for mi := range ctx.methods {
		m := &ctx.methods[mi]
		seenPool := make(map[*bundlePoolIR]bool)
		for pi := range m.params {
			p := &m.params[pi]
			if p.bundlePool != nil && !seenPool[p.bundlePool] {
				seenPool[p.bundlePool] = true
				m.boundPools = append(m.boundPools, p.bundlePool)
			}
			if m.customArgs {
				// Custom-arg methods allow arbitrary parameter types (e.g. io.Reader, func(...));
				// still snapshot cloneable mutable params (even when Prepare is set) so SUT mutations
				// never corrupt Action.args or bypass WithClone<T>.
				p.cloneable = g.isMutableType(p.rawType, map[types.Type]bool{}) &&
					g.validateCloneableType(p.rawType, map[string]bool{}, 0) == nil
			} else {
				paramPos := pi
				if m.hasCtx {
					paramPos++
				}
				if err := validateStatefulParamType(p.rawType, map[string]bool{}, 0); err != nil {
					return fmt.Errorf("homun gen: %s.%s param %d: %w (or use spec.CustomArgs(%q) / spec.Skip(%q))",
						ctx.ifaceName, m.name, paramPos, err, m.name, m.name)
				}
				// Preserve exact `==` identity (e.g. pointer handles like *int / *Session) for
				// bundle-bound parameters instead of deep-cloning them into fresh addresses.
				if p.bundlePool == nil && g.isMutableType(p.rawType, map[types.Type]bool{}) {
					if err := g.validateCloneableType(p.rawType, map[string]bool{}, 0); err != nil {
						return fmt.Errorf("homun gen: %s.%s param %d: %w (or use -custom-args=%s / -skip-methods=%s)",
							ctx.ifaceName, m.name, paramPos, err, m.name, m.name)
					}
					p.cloneable = true
				}
				var err error
				p.genExpr, err = g.genExprForType(p.rawType, FieldConstraint{}, map[types.Type]bool{}, false)
				if err != nil {
					return fmt.Errorf("homun gen: %s.%s param %s: %w (or use spec.CustomArgs(%q) / spec.Skip(%q))",
						ctx.ifaceName, m.name, p.name, err, m.name, m.name)
				}
			}
		}
		// Preserve exact `==` identity on producer results whose type matches a declared spec.Bundle
		// pool on this interface (so pointer handles returned by Create() stay identical in Bundle).
		if len(ctx.bundlePools) > 0 {
			for ri := range m.results {
				r := &m.results[ri]
				if r.isError || !r.cloneable {
					continue
				}
				for _, pool := range ctx.bundlePools {
					if types.Identical(types.Unalias(r.rawType), types.Unalias(pool.rawType)) {
						r.cloneable = false
						break
					}
				}
			}
		}
		if len(m.results) > 0 {
			needsFmt = true
		} else {
			for _, p := range m.params {
				if !isFuncType(p.rawType) {
					needsFmt = true
					break
				}
			}
		}
	}

	ctx.needsValidate = len(ctx.tps) > 0 || ctx.hasCustomArgs || len(ctx.bundlePools) > 0
	if ctx.needsValidate {
		needsFmt = true
	}
	if needsFmt {
		ctx.fmtAlias = g.imports.add("fmt", "fmt")
	}
	for _, m := range ctx.methods {
		if m.hasMixedBundles() {
			ctx.mathAlias = g.imports.add("math", "math")
			break
		}
	}
	if len(ctx.tps) > 0 {
		ctx.mutableHelperName = g.ensureMutableReflectHelper(ctx.ifaceName)
		ctx.reflectAlias = g.imports.add("reflect", "reflect")
	}
	if ctx.hasGenericBundlePool {
		ctx.unsafeBundleHelperName = g.ensureUnsafeBundleReflectHelper(ctx.ifaceName)
		ctx.reflectAlias = g.imports.add("reflect", "reflect")
	}
	for _, tp := range ctx.tps {
		ctx.tpGenParams = append(ctx.tpGenParams, fmt.Sprintf("%s %s.Gen[%s]", ctx.tpGenVars[tp.name], g.homunAlias, tp.name))
		ctx.tpGenCallArgs = append(ctx.tpGenCallArgs, ctx.tpGenVars[tp.name])
	}
	return nil
}

// emitStatefulArgsAndGens emits per-method Args structs (carrying interface type params
// uniformly when generic) and unconditional ArgsGens / Default<Iface><Method>ArgsGens for
// non-custom methods with params.
func (g *generator) emitStatefulArgsAndGens(b *bytes.Buffer, ctx *statefulCtx) error {
	for _, m := range ctx.methods {
		argsType := ctx.ifaceName + m.name + "Args"
		if err := g.declareTopLevel(argsType); err != nil {
			return err
		}
		if err := g.declareTopLevel(ctx.ifaceName + m.name + "Action"); err != nil {
			return err
		}
		fmt.Fprintf(b, "// %s holds generated arguments for %s.%s.\n", argsType, ctx.ifaceName, m.name)
		fmt.Fprintf(b, "type %s%s struct {\n", argsType, ctx.tpDecl)
		for _, p := range m.params {
			fmt.Fprintf(b, "\t%s %s\n", p.fieldName, p.typeExpr)
		}
		fmt.Fprintf(b, "}\n\n")

		if !m.customArgs && len(m.params) > 0 {
			argsGensType := argsType + "Gens"
			defaultArgsGensFn := "Default" + argsGensType
			if err := g.declareTopLevel(argsGensType); err != nil {
				return err
			}
			if err := g.declareTopLevel(defaultArgsGensFn); err != nil {
				return err
			}
			argsExpr := argsType + ctx.tpArgs

			fmt.Fprintf(b, "// %s holds per-parameter generators for %s.%s.\n", argsGensType, ctx.ifaceName, m.name)
			fmt.Fprintf(b, "type %s%s struct {\n", argsGensType, ctx.tpDecl)
			for _, p := range m.params {
				fmt.Fprintf(b, "\t%s %s.Gen[%s]\n", p.gensFieldName, g.homunAlias, p.typeExpr)
			}
			fmt.Fprintf(b, "}\n\n")

			fmt.Fprintf(b, "// %s returns default parameter generators for %s.%s.\n", defaultArgsGensFn, ctx.ifaceName, m.name)
			fmt.Fprintf(b, "func %s%s(%s) %s%s {\n", defaultArgsGensFn, ctx.tpDecl, strings.Join(ctx.tpGenParams, ", "), argsGensType, ctx.tpArgs)
			fmt.Fprintf(b, "\treturn %s%s{\n", argsGensType, ctx.tpArgs)
			for _, p := range m.params {
				fmt.Fprintf(b, "\t\t%s: %s,\n", p.gensFieldName, p.genExpr)
			}
			fmt.Fprintf(b, "\t}\n}\n\n")

			fmt.Fprintf(b, "// Gen combines the parameter generators into a %s.Gen[%s].\n", g.homunAlias, argsExpr)
			fmt.Fprintf(b, "func (%s %s%s) Gen() %s.Gen[%s] {\n", ctx.gRecv, argsGensType, ctx.tpArgs, g.homunAlias, argsExpr)
			fmt.Fprintf(b, "\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, ctx.sVar, g.homunAlias, argsExpr)
			fmt.Fprintf(b, "\t\treturn %s{\n", argsExpr)
			for _, p := range m.params {
				fmt.Fprintf(b, "\t\t\t%s: %s.Draw(%s.%s),\n", p.fieldName, ctx.sVar, ctx.gRecv, p.gensFieldName)
			}
			fmt.Fprintf(b, "\t\t}\n\t})\n}\n\n")
		}
	}
	return nil
}

// emitStatefulModelInterface emits the <Iface>Model[..., M any] specification interface.
func (g *generator) emitStatefulModelInterface(b *bytes.Buffer, ctx *statefulCtx) {
	fmt.Fprintf(b, "// %s defines the reference model specification for %s.\n", ctx.modelIface, ctx.ifaceName)
	fmt.Fprintf(b, "type %s%s interface {\n", ctx.modelIface, ctx.allDecl)
	fmt.Fprintf(b, "\tInitSUT() %s\n", ctx.ifaceExpr)
	fmt.Fprintf(b, "\tInitModel() %s\n", ctx.modelTP)
	for _, pool := range ctx.bundlePools {
		fmt.Fprintf(b, "\t%s(%s %s) %s.Bundle[%s]\n", pool.methodName, ctx.mVar, ctx.modelTP, ctx.statefulAlias, pool.typeExpr)
	}
	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		var sigParams []string
		sigParams = append(sigParams, ctx.mVar+" *"+ctx.modelTP)
		if len(m.params) > 0 {
			sigParams = append(sigParams, ctx.argsVar+" "+argsExpr)
		}
		for _, r := range m.results {
			sigParams = append(sigParams, fmt.Sprintf("%s %s", r.name, r.typeExpr))
		}
		fmt.Fprintf(b, "\tModel%s(%s) error\n", m.name, strings.Join(sigParams, ", "))
	}
	fmt.Fprintf(b, "}\n\n")
}

// emitStatefulActions emits per-method Action structs with String, Pre, and Invoke methods.
func (g *generator) emitStatefulActions(b *bytes.Buffer, ctx *statefulCtx) {
	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		actType := ctx.ifaceName + m.name + "Action"

		fmt.Fprintf(b, "type %s%s struct {\n", actType, ctx.allDecl)
		fmt.Fprintf(b, "\tspec %s%s\n", ctx.modelIface, ctx.allArgs)
		fmt.Fprintf(b, "\tpre  func(%s, %s) bool\n", ctx.modelTP, argsExpr)
		if m.customArgs {
			fmt.Fprintf(b, "\tprepare func(%s) %s\n", argsExpr, argsExpr)
		}
		for _, tp := range ctx.tps {
			fmt.Fprintf(b, "\t%s func(%s) %s\n", ctx.tpCloneFields[tp.name], tp.name, tp.name)
		}
		fmt.Fprintf(b, "\targs %s\n", argsExpr)
		if m.hasStrictBundles() {
			fmt.Fprintf(b, "\temptyBundle bool\n")
		}
		fmt.Fprintf(b, "}\n\n")

		if len(m.params) == 0 {
			fmt.Fprintf(b, "func (%s %s%s) String() string { return %q }\n\n", ctx.actRecv, actType, ctx.allArgs, m.name+"()")
		} else {
			var placeholders, vals []string
			for _, p := range m.params {
				// Avoid fmt.Sprintf("%#v", fn) which triggers `go vet` printf error on func values.
				if isFuncType(p.rawType) {
					placeholders = append(placeholders, "<func>")
					continue
				}
				if isWellKnownImmutable(p.rawType) {
					placeholders = append(placeholders, "%v")
				} else {
					placeholders = append(placeholders, "%#v")
				}
				vals = append(vals, ctx.actRecv+".args."+p.fieldName)
			}
			if m.hasStrictBundles() {
				fmt.Fprintf(b, "func (%s %s%s) String() string {\n", ctx.actRecv, actType, ctx.allArgs)
				fmt.Fprintf(b, "\tif %s.emptyBundle {\n\t\treturn \"<empty bundle>\"\n\t}\n", ctx.actRecv)
				if len(vals) == 0 {
					fmt.Fprintf(b, "\treturn %q\n}\n\n", m.name+"("+strings.Join(placeholders, ", ")+")")
				} else {
					fmt.Fprintf(b, "\treturn %s.Sprintf(%q, %s)\n}\n\n",
						ctx.fmtAlias, m.name+"("+strings.Join(placeholders, ", ")+")", strings.Join(vals, ", "))
				}
			} else if len(vals) == 0 {
				fmt.Fprintf(b, "func (%s %s%s) String() string { return %q }\n\n",
					ctx.actRecv, actType, ctx.allArgs, m.name+"("+strings.Join(placeholders, ", ")+")")
			} else {
				fmt.Fprintf(b, "func (%s %s%s) String() string {\n\treturn %s.Sprintf(%q, %s)\n}\n\n",
					ctx.actRecv, actType, ctx.allArgs, ctx.fmtAlias, m.name+"("+strings.Join(placeholders, ", ")+")", strings.Join(vals, ", "))
			}
		}

		fmt.Fprintf(b, "func (%s %s%s) Pre(%s %s) bool {\n", ctx.actRecv, actType, ctx.allArgs, ctx.mVar, ctx.modelTP)
		if m.hasStrictBundles() {
			fmt.Fprintf(b, "\tif %s.emptyBundle {\n\t\treturn false\n\t}\n", ctx.actRecv)
			for _, p := range m.params {
				if p.bundlePool != nil && !p.bundleMixed {
					fmt.Fprintf(b, "\tif !%s.spec.%s(%s).Contains(%s.args.%s) {\n\t\treturn false\n\t}\n",
						ctx.actRecv, p.bundlePool.methodName, ctx.mVar, ctx.actRecv, p.fieldName)
				}
			}
		}
		fmt.Fprintf(b, "\tif %s.pre != nil {\n\t\treturn %s.pre(%s, %s.args)\n\t}\n\treturn true\n}\n\n", ctx.actRecv, ctx.actRecv, ctx.mVar, ctx.actRecv)

		fmt.Fprintf(b, "func (%s %s%s) Invoke(%s %s) %s.Observation[%s] {\n", ctx.actRecv, actType, ctx.allArgs, ctx.sutVar, ctx.ifaceExpr, ctx.statefulAlias, ctx.modelTP)
		argBase := ctx.actRecv + ".args"
		if m.customArgs {
			fmt.Fprintf(b, "\tcallArgs := %s.args\n", ctx.actRecv)
			fmt.Fprintf(b, "\tif %s.prepare != nil {\n\t\tcallArgs = %s.prepare(callArgs)\n\t}\n", ctx.actRecv, ctx.actRecv)
			argBase = "callArgs"
		}
		var callArgs []string
		if m.hasCtx {
			ctxAlias := g.imports.add("context", "context")
			callArgs = append(callArgs, ctxAlias+".Background()")
		}
		for _, p := range m.params {
			argExpr := argBase + "." + p.fieldName
			// Always deep-clone cloneable mutable inputs (including generic type params with WithClone<P>)
			// even when Prepare<Method> is set, so Prepare only needs to rebuild non-cloneable handles
			// (e.g. io.Reader) without accidentally bypassing deep-cloning on other fields.
			if p.cloneable {
				argExpr = g.deepCloneExpr(argExpr, p.rawType, 0, ctx.actRecv, ctx.tpCloneFields)
			}
			callArgs = append(callArgs, argExpr)
		}
		if len(m.results) == 0 {
			fmt.Fprintf(b, "\t%s.%s(%s)\n", ctx.sutVar, m.name, strings.Join(callArgs, ", "))
			fmt.Fprintf(b, "\t%s := \"ok\"\n", ctx.descVar)
		} else {
			var lhs []string
			for _, r := range m.results {
				lhs = append(lhs, r.name)
			}
			fmt.Fprintf(b, "\t%s := %s.%s(%s)\n", strings.Join(lhs, ", "), ctx.sutVar, m.name, strings.Join(callArgs, ", "))
			for _, r := range m.results {
				if r.cloneable {
					fmt.Fprintf(b, "\t%s = %s\n", r.name, g.deepCloneExpr(r.name, r.rawType, 0, ctx.actRecv, ctx.tpCloneFields))
				}
			}
			var rPlaceholders, rVals []string
			for _, r := range m.results {
				rPlaceholders = append(rPlaceholders, "%v")
				rVals = append(rVals, r.name)
			}
			fmt.Fprintf(b, "\t%s := %s.Sprintf(%q, %s)\n", ctx.descVar, ctx.fmtAlias, "("+strings.Join(rPlaceholders, ", ")+")", strings.Join(rVals, ", "))
		}

		var modelCallArgs []string
		modelCallArgs = append(modelCallArgs, ctx.mVar)
		if len(m.params) > 0 {
			modelCallArgs = append(modelCallArgs, ctx.actRecv+".args")
		}
		for _, r := range m.results {
			modelCallArgs = append(modelCallArgs, r.name)
		}
		fmt.Fprintf(b, "\treturn %s.Observe(%s, func(%s *%s) error {\n\t\treturn %s.spec.Model%s(%s)\n\t})\n}\n\n",
			ctx.statefulAlias, ctx.descVar, ctx.mVar, ctx.modelTP, ctx.actRecv, m.name, strings.Join(modelCallArgs, ", "))
	}
}

// emitStatefulSuiteBuilder emits <Iface>SuiteBuilder, New<Iface>Suite, and all
// compile-time typo-safe builder hook methods.
func (g *generator) emitStatefulSuiteBuilder(b *bytes.Buffer, ctx *statefulCtx) {
	hasBundledUnbound := false
	for _, m := range ctx.methods {
		if m.hasBundles() && m.hasFallbackArgsGens() {
			hasBundledUnbound = true
			break
		}
	}
	ctx.tpGenFields = make(map[string]string, len(ctx.tps))
	if len(ctx.tps) > 0 && hasBundledUnbound {
		usedBuilderFields := map[string]bool{
			"spec": true, "maxSteps": true, "closeSUT": true, "checkInvariant": true, "afterStep": true,
		}
		for _, tp := range ctx.tps {
			usedBuilderFields[ctx.tpCloneFields[tp.name]] = true
			usedBuilderFields[ctx.tpNoCloneFields[tp.name]] = true
		}
		for _, m := range ctx.methods {
			usedBuilderFields["gen"+m.name] = true
			usedBuilderFields["pre"+m.name] = true
			usedBuilderFields["prepare"+m.name] = true
			usedBuilderFields["customGenSet"+m.name] = true
			usedBuilderFields["unbound"+m.name] = true
			usedBuilderFields["mixedProb"+m.name] = true
			usedBuilderFields["weight"+m.name] = true
		}
		for _, tp := range ctx.tps {
			ctx.tpGenFields[tp.name] = uniqueIdent("tpGen"+tp.name, usedBuilderFields)
		}
	}

	fmt.Fprintf(b, "// %s builds sequential and parallel stateful configs for %s.\n", ctx.builderType, ctx.ifaceName)
	fmt.Fprintf(b, "type %s%s struct {\n", ctx.builderType, ctx.allDecl)
	fmt.Fprintf(b, "\tspec           %s%s\n", ctx.modelIface, ctx.allArgs)
	fmt.Fprintf(b, "\tmaxSteps       int\n")
	fmt.Fprintf(b, "\tcloseSUT       func(%s)\n", ctx.ifaceExpr)
	fmt.Fprintf(b, "\tcheckInvariant func(%s, %s) error\n", ctx.ifaceExpr, ctx.modelTP)
	fmt.Fprintf(b, "\tafterStep      func(*%s.T, %s, %s)\n", g.homunAlias, ctx.ifaceExpr, ctx.modelTP)
	for _, tp := range ctx.tps {
		if len(ctx.tpGenFields) > 0 {
			fmt.Fprintf(b, "\t%s %s.Gen[%s]\n", ctx.tpGenFields[tp.name], g.homunAlias, tp.name)
		}
		fmt.Fprintf(b, "\t%s func(%s) %s\n", ctx.tpCloneFields[tp.name], tp.name, tp.name)
		fmt.Fprintf(b, "\t%s bool\n", ctx.tpNoCloneFields[tp.name])
	}
	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		fmt.Fprintf(b, "\tgen%s    func(%s) %s.Gen[%s]\n", m.name, ctx.modelTP, g.homunAlias, argsExpr)
		if m.hasBundles() {
			fmt.Fprintf(b, "\tcustomGenSet%s bool\n", m.name)
			if m.hasFallbackArgsGens() {
				argsGensExpr := ctx.ifaceName + m.name + "ArgsGens" + ctx.tpArgs
				fmt.Fprintf(b, "\tunbound%s func(%s, *%s)\n", m.name, ctx.modelTP, argsGensExpr)
			}
			if m.hasMixedBundles() {
				fmt.Fprintf(b, "\tmixedProb%s float64\n", m.name)
			}
		}
		fmt.Fprintf(b, "\tpre%s    func(%s, %s) bool\n", m.name, ctx.modelTP, argsExpr)
		if m.customArgs {
			fmt.Fprintf(b, "\tprepare%s func(%s) %s\n", m.name, argsExpr, argsExpr)
		}
		fmt.Fprintf(b, "\tweight%s int\n", m.name)
	}
	fmt.Fprintf(b, "}\n\n")

	// Constructor parameter list: spec, then per-type-param Gen[P], then per-custom-args method generator.
	ctorParams := []string{fmt.Sprintf("%s %s%s", ctx.specVar, ctx.modelIface, ctx.allArgs)}
	for _, tp := range ctx.tps {
		ctorParams = append(ctorParams, fmt.Sprintf("%s %s.Gen[%s]", ctx.tpGenVars[tp.name], g.homunAlias, tp.name))
	}
	usedCtorParams := make(map[string]bool, len(ctx.tps)+len(ctx.methods)+1)
	usedCtorParams[ctx.specVar] = true
	for _, tp := range ctx.tps {
		usedCtorParams[ctx.tpGenVars[tp.name]] = true
	}
	customParamVar := make(map[string]string)
	for _, m := range ctx.methods {
		if m.customArgs {
			argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
			pvar := uniqueIdent("gen"+m.name, usedCtorParams)
			customParamVar[m.name] = pvar
			ctorParams = append(ctorParams, fmt.Sprintf("%s func(%s) %s.Gen[%s]", pvar, ctx.modelTP, g.homunAlias, argsExpr))
		}
	}

	fmt.Fprintf(b, "// New%sSuite initializes a %s with default argument generators.\n", ctx.ifaceName, ctx.builderType)
	fmt.Fprintf(b, "func New%sSuite%s(%s) *%s%s {\n", ctx.ifaceName, ctx.allDecl, strings.Join(ctorParams, ", "), ctx.builderType, ctx.allArgs)
	fmt.Fprintf(b, "\treturn &%s%s{\n", ctx.builderType, ctx.allArgs)
	fmt.Fprintf(b, "\t\tspec:     %s,\n", ctx.specVar)
	fmt.Fprintf(b, "\t\tmaxSteps: 50,\n")
	if len(ctx.tpGenFields) > 0 {
		for _, tp := range ctx.tps {
			fmt.Fprintf(b, "\t\t%s: %s,\n", ctx.tpGenFields[tp.name], ctx.tpGenVars[tp.name])
		}
	}
	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		fmt.Fprintf(b, "\t\tweight%s: 1,\n", m.name)
		if m.hasMixedBundles() {
			fmt.Fprintf(b, "\t\tmixedProb%s: 0.75,\n", m.name)
		}
		if m.customArgs {
			fmt.Fprintf(b, "\t\tgen%s: %s,\n", m.name, customParamVar[m.name])
		} else if len(m.params) == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] { return %s.Const(%s{}) },\n", m.name, ctx.modelTP, g.homunAlias, argsExpr, genAlias, argsExpr)
		} else {
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] {\n", m.name, ctx.modelTP, g.homunAlias, argsExpr)
			fmt.Fprintf(b, "\t\t\treturn Default%s%sArgsGens(%s).Gen()\n\t\t},\n", ctx.ifaceName, m.name, strings.Join(ctx.tpGenCallArgs, ", "))
		}
	}
	fmt.Fprintf(b, "\t}\n}\n\n")

	fmt.Fprintf(b, "func (%s *%s%s) MaxSteps(n int) *%s%s { %s.maxSteps = n; return %s }\n", ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) CloseSUT(fn func(%s)) *%s%s { %s.closeSUT = fn; return %s }\n", ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.ifaceExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) CheckInvariant(fn func(%s, %s) error) *%s%s { %s.checkInvariant = fn; return %s }\n", ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.ifaceExpr, ctx.modelTP, ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) AfterStep(fn func(*%s.T, %s, %s)) *%s%s { %s.afterStep = fn; return %s }\n\n", ctx.bRecv, ctx.builderType, ctx.allArgs, g.homunAlias, ctx.ifaceExpr, ctx.modelTP, ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.bRecv)

	for _, tp := range ctx.tps {
		fmt.Fprintf(b, "// %s configures a deep-clone function for generic type parameter %s on SUT inputs and outputs.\n", ctx.tpWithCloneMethods[tp.name], tp.name)
		fmt.Fprintf(b, "func (%s *%s%s) %s(fn func(%s) %s) *%s%s { %s.%s = fn; %s.%s = false; return %s }\n",
			ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.tpWithCloneMethods[tp.name], tp.name, tp.name, ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.tpCloneFields[tp.name], ctx.bRecv, ctx.tpNoCloneFields[tp.name], ctx.bRecv)
		fmt.Fprintf(b, "// %s explicitly opts out of cloning generic type parameter %s (caller guarantees no mutation).\n", ctx.tpNoCloneMethods[tp.name], tp.name)
		fmt.Fprintf(b, "func (%s *%s%s) %s() *%s%s { %s.%s = nil; %s.%s = true; return %s }\n\n",
			ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.tpNoCloneMethods[tp.name], ctx.builderType, ctx.allArgs, ctx.bRecv, ctx.tpCloneFields[tp.name], ctx.bRecv, ctx.tpNoCloneFields[tp.name], ctx.bRecv)
	}

	// Reserve all standard and per-method builder names first so newly added
	// With<Method>UnboundArgs hooks never collide with another interface method
	// (e.g. Touch + TouchUnbound).
	usedBuilderMethods := map[string]bool{
		"MaxSteps":       true,
		"CloseSUT":       true,
		"CheckInvariant": true,
		"AfterStep":      true,
		"Validate":       true,
		"Config":         true,
		"ParallelConfig": true,
	}
	for _, tp := range ctx.tps {
		usedBuilderMethods[ctx.tpWithCloneMethods[tp.name]] = true
		usedBuilderMethods[ctx.tpNoCloneMethods[tp.name]] = true
	}
	for _, m := range ctx.methods {
		usedBuilderMethods["With"+m.name+"Args"] = true
		usedBuilderMethods["Pre"+m.name] = true
		usedBuilderMethods["Weight"+m.name] = true
		if m.customArgs {
			usedBuilderMethods["Prepare"+m.name] = true
		}
	}
	ctx.unboundMethodName = make(map[string]string)
	ctx.mixedProbMethodName = make(map[string]string)
	for _, m := range ctx.methods {
		if m.hasBundles() && m.hasFallbackArgsGens() {
			ctx.unboundMethodName[m.name] = uniqueIdent("With"+m.name+"UnboundArgs", usedBuilderMethods)
		}
		if m.hasMixedBundles() {
			ctx.mixedProbMethodName[m.name] = uniqueIdent("With"+m.name+"MixedProb", usedBuilderMethods)
		}
	}

	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		if m.hasBundles() {
			fmt.Fprintf(b, "func (%s *%s%s) With%sArgs(fn func(%s) %s.Gen[%s]) *%s%s { %s.gen%s = fn; %s.customGenSet%s = true; return %s }\n",
				ctx.bRecv, ctx.builderType, ctx.allArgs, m.name, ctx.modelTP, g.homunAlias, argsExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv, m.name, ctx.bRecv)
			if m.hasFallbackArgsGens() {
				argsGensExpr := ctx.ifaceName + m.name + "ArgsGens" + ctx.tpArgs
				uName := ctx.unboundMethodName[m.name]
				if m.hasMixedBundles() {
					fmt.Fprintf(b, "// %s customizes unbound parameter generators and fallback synthetic generators for mixed (`?`) spec.Bundle parameters on %s (edits to strict bound fields on gens are ignored).\n", uName, m.name)
				} else {
					fmt.Fprintf(b, "// %s customizes the unbound argument generators for %s while keeping spec.Bundle handles strictly bound (edits to bound fields on gens are ignored).\n", uName, m.name)
				}
				fmt.Fprintf(b, "func (%s *%s%s) %s(fn func(%s, *%s)) *%s%s { %s.unbound%s = fn; return %s }\n",
					ctx.bRecv, ctx.builderType, ctx.allArgs, uName, ctx.modelTP, argsGensExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
			}
			if m.hasMixedBundles() {
				pName := ctx.mixedProbMethodName[m.name]
				fmt.Fprintf(b, "// %s sets the probability (in [0, 1], default 0.75) of drawing a live handle from the bundle vs. a synthetic fallback value for mixed (`?`) spec.Bundle parameters on %s.\n", pName, m.name)
				fmt.Fprintf(b, "func (%s *%s%s) %s(p float64) *%s%s { %s.mixedProb%s = p; return %s }\n",
					ctx.bRecv, ctx.builderType, ctx.allArgs, pName, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
			}
		} else {
			fmt.Fprintf(b, "func (%s *%s%s) With%sArgs(fn func(%s) %s.Gen[%s]) *%s%s { %s.gen%s = fn; return %s }\n",
				ctx.bRecv, ctx.builderType, ctx.allArgs, m.name, ctx.modelTP, g.homunAlias, argsExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
		}
		fmt.Fprintf(b, "func (%s *%s%s) Pre%s(fn func(%s, %s) bool) *%s%s { %s.pre%s = fn; return %s }\n",
			ctx.bRecv, ctx.builderType, ctx.allArgs, m.name, ctx.modelTP, argsExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
		if m.customArgs {
			fmt.Fprintf(b, "// Prepare%s transforms a copy of args right before invoking sut.%s on every retry (e.g. rebuilding a fresh io.Reader).\n", m.name, m.name)
			fmt.Fprintf(b, "func (%s *%s%s) Prepare%s(fn func(%s) %s) *%s%s { %s.prepare%s = fn; return %s }\n",
				ctx.bRecv, ctx.builderType, ctx.allArgs, m.name, argsExpr, argsExpr, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
		}
		fmt.Fprintf(b, "func (%s *%s%s) Weight%s(w int) *%s%s { %s.weight%s = w; return %s }\n\n",
			ctx.bRecv, ctx.builderType, ctx.allArgs, m.name, ctx.builderType, ctx.allArgs, ctx.bRecv, m.name, ctx.bRecv)
	}
}

func (g *generator) emitStatefulValidate(b *bytes.Buffer, ctx *statefulCtx) {
	fmt.Fprintf(b, "// Validate checks that all required custom argument generators, bundle bindings, and mutable generic type cloners are valid.\n")
	fmt.Fprintf(b, "func (%s *%s%s) Validate() error {\n", ctx.bRecv, ctx.builderType, ctx.allArgs)
	for _, m := range ctx.methods {
		if m.customArgs {
			fmt.Fprintf(b, "\tif %s.gen%s == nil {\n\t\treturn %s.Errorf(\"homun: %s: custom arg generator for %s is nil\")\n\t}\n",
				ctx.bRecv, m.name, ctx.fmtAlias, ctx.builderType, m.name)
		}
	}
	for _, m := range ctx.methods {
		if m.hasBundles() {
			hintArgs := strings.Join(ctx.tpGenCallArgs, ", ")
			if m.hasFallbackArgsGens() {
				fmt.Fprintf(b, "\tif %s.customGenSet%s {\n\t\treturn %s.Errorf(\"homun: %s: With%sArgs cannot be combined with spec.Bundle on %s.%s; remove it from spec.Bundle and use Default%s%sArgsGens(%s) inside With%sArgs instead, or use %s to customize unbound params\")\n\t}\n",
					ctx.bRecv, m.name, ctx.fmtAlias, ctx.builderType, m.name, ctx.ifaceName, m.name, ctx.ifaceName, m.name, hintArgs, m.name, ctx.unboundMethodName[m.name])
			} else {
				fmt.Fprintf(b, "\tif %s.customGenSet%s {\n\t\treturn %s.Errorf(\"homun: %s: With%sArgs cannot be combined with spec.Bundle on %s.%s; remove it from spec.Bundle and use Default%s%sArgsGens(%s) inside With%sArgs instead\")\n\t}\n",
					ctx.bRecv, m.name, ctx.fmtAlias, ctx.builderType, m.name, ctx.ifaceName, m.name, ctx.ifaceName, m.name, hintArgs, m.name)
			}
		}
		if m.hasMixedBundles() {
			fmt.Fprintf(b, "\tif %s.IsNaN(%s.mixedProb%s) || %s.mixedProb%s < 0 || %s.mixedProb%s > 1 {\n\t\treturn %s.Errorf(\"homun: %s: %s (%%g) must be in [0, 1]\", %s.mixedProb%s)\n\t}\n",
				ctx.mathAlias, ctx.bRecv, m.name, ctx.bRecv, m.name, ctx.bRecv, m.name, ctx.fmtAlias, ctx.builderType, ctx.mixedProbMethodName[m.name], ctx.bRecv, m.name)
		}
	}
	for _, pool := range ctx.bundlePools {
		if pool.hasTypeParam {
			fmt.Fprintf(b, "\tif %s(%s.TypeFor[%s](), map[%s.Type]bool{}) {\n",
				ctx.unsafeBundleHelperName, ctx.reflectAlias, pool.typeExpr, ctx.reflectAlias)
			fmt.Fprintf(b, "\t\treturn %s.Errorf(\"homun: %s: spec.Bundle pool %s handle type (%%v) is not safe for value equality (contains interface, float, complex, or uncomparable type)\", %s.TypeFor[%s]())\n\t}\n",
				ctx.fmtAlias, ctx.builderType, pool.rawName, ctx.reflectAlias, pool.typeExpr)
		}
	}
	for _, tp := range ctx.tps {
		fmt.Fprintf(b, "\tif %s.%s == nil && !%s.%s && %s(%s.TypeFor[%s](), map[%s.Type]bool{}) {\n",
			ctx.bRecv, ctx.tpCloneFields[tp.name], ctx.bRecv, ctx.tpNoCloneFields[tp.name], ctx.mutableHelperName, ctx.reflectAlias, tp.name, ctx.reflectAlias)
		fmt.Fprintf(b, "\t\treturn %s.Errorf(\"homun: %s: type parameter %s (%%v) is mutable; configure %s(...) or opt out with %s()\", %s.TypeFor[%s]())\n\t}\n",
			ctx.fmtAlias, ctx.builderType, tp.name, ctx.tpWithCloneMethods[tp.name], ctx.tpNoCloneMethods[tp.name], ctx.reflectAlias, tp.name)
	}
	fmt.Fprintf(b, "\treturn nil\n}\n\n")
}

func (g *generator) emitStatefulConfigs(b *bytes.Buffer, ctx *statefulCtx) {
	fmt.Fprintf(b, "// Config returns a sequential stateful.Config ready for stateful.Run or stateful.Property.\n")
	fmt.Fprintf(b, "func (%s *%s%s) Config() %s.Config[%s, %s] {\n", ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.statefulAlias, ctx.ifaceExpr, ctx.modelTP)
	if ctx.needsValidate {
		fmt.Fprintf(b, "\tif err := %s.Validate(); err != nil {\n\t\tpanic(err)\n\t}\n", ctx.bRecv)
	}
	fmt.Fprintf(b, "\treturn %s.Config[%s, %s]{\n", ctx.statefulAlias, ctx.ifaceExpr, ctx.modelTP)
	fmt.Fprintf(b, "\t\tMaxSteps:       %s.maxSteps,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tNewSUT:         %s.spec.InitSUT,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tCloseSUT:       %s.closeSUT,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tNewModel:       %s.spec.InitModel,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tCheckInvariant: %s.checkInvariant,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tAfterStep:      %s.afterStep,\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tActions: []%s.ActionSpec[%s, %s]{\n", ctx.statefulAlias, ctx.ifaceExpr, ctx.modelTP)
	for _, m := range ctx.methods {
		argsExpr := ctx.ifaceName + m.name + "Args" + ctx.tpArgs
		actType := ctx.ifaceName + m.name + "Action"
		fmt.Fprintf(b, "\t\t\t%s.Spec(%q, %s.weight%s, func(%s %s) %s.Gen[%s%s] {\n", ctx.statefulAlias, m.name, ctx.bRecv, m.name, ctx.mVar, ctx.modelTP, g.homunAlias, actType, ctx.allArgs)
		var fieldsInit []string
		fieldsInit = append(fieldsInit, fmt.Sprintf("spec: %s.spec", ctx.bRecv), fmt.Sprintf("pre: %s.pre%s", ctx.bRecv, m.name))
		if m.customArgs {
			fieldsInit = append(fieldsInit, fmt.Sprintf("prepare: %s.prepare%s", ctx.bRecv, m.name))
		}
		for _, tp := range ctx.tps {
			cf := ctx.tpCloneFields[tp.name]
			fieldsInit = append(fieldsInit, fmt.Sprintf("%s: %s.%s", cf, ctx.bRecv, cf))
		}
		fieldsInit = append(fieldsInit, fmt.Sprintf("args: %s", ctx.argsVar))

		if m.hasBundles() {
			gensVar := ctx.safeVar(g, "gens", "argGens")
			usedLocals := map[string]bool{ctx.bRecv: true, ctx.mVar: true, ctx.sVar: true, ctx.argsVar: true, gensVar: true}
			for tp := range ctx.tpSet {
				usedLocals[tp] = true
			}
			strictPoolSet := make(map[*bundlePoolIR]bool)
			for _, p := range m.params {
				if p.bundlePool != nil && !p.bundleMixed {
					strictPoolSet[p.bundlePool] = true
				}
			}
			poolVars := make(map[string]string, len(m.boundPools))
			var emptyChecks []string
			for _, pool := range m.boundPools {
				pv := uniqueIdent("pool"+pool.exportedName, usedLocals)
				poolVars[pool.exportedName] = pv
				fmt.Fprintf(b, "\t\t\t\t%s := %s.spec.%s(%s)\n", pv, ctx.bRecv, pool.methodName, ctx.mVar)
				if strictPoolSet[pool] {
					emptyChecks = append(emptyChecks, pv+".Empty()")
				}
			}
			if len(emptyChecks) > 0 {
				fmt.Fprintf(b, "\t\t\t\tif %s {\n", strings.Join(emptyChecks, " || "))
				fmt.Fprintf(b, "\t\t\t\t\treturn %s.Custom(func(%s *%s.Source) %s%s {\n", g.homunAlias, ctx.sVar, g.homunAlias, actType, ctx.allArgs)
				fmt.Fprintf(b, "\t\t\t\t\t\t_ = %s.DrawUint64(0)\n", ctx.sVar)
				fmt.Fprintf(b, "\t\t\t\t\t\treturn %s%s{emptyBundle: true}\n", actType, ctx.allArgs)
				fmt.Fprintf(b, "\t\t\t\t\t})\n\t\t\t\t}\n")
			}
			if m.hasFallbackArgsGens() {
				var bTPGenArgs []string
				for _, tp := range ctx.tps {
					bTPGenArgs = append(bTPGenArgs, ctx.bRecv+"."+ctx.tpGenFields[tp.name])
				}
				fmt.Fprintf(b, "\t\t\t\t%s := Default%s%sArgsGens(%s)\n", gensVar, ctx.ifaceName, m.name, strings.Join(bTPGenArgs, ", "))
				fmt.Fprintf(b, "\t\t\t\tif %s.unbound%s != nil {\n\t\t\t\t\t%s.unbound%s(%s, &%s)\n\t\t\t\t}\n", ctx.bRecv, m.name, ctx.bRecv, m.name, ctx.mVar, gensVar)
			}
			fmt.Fprintf(b, "\t\t\t\treturn %s.Custom(func(%s *%s.Source) %s%s {\n", g.homunAlias, ctx.sVar, g.homunAlias, actType, ctx.allArgs)
			fmt.Fprintf(b, "\t\t\t\t\t%s := %s{\n", ctx.argsVar, argsExpr)
			for _, p := range m.params {
				if p.bundlePool != nil {
					pv := poolVars[p.bundlePool.exportedName]
					if p.bundleMixed {
						fmt.Fprintf(b, "\t\t\t\t\t\t%s: %s.Draw(%s.GenOr(%s.mixedProb%s, %s.%s)),\n", p.fieldName, ctx.sVar, pv, ctx.bRecv, m.name, gensVar, p.gensFieldName)
					} else {
						fmt.Fprintf(b, "\t\t\t\t\t\t%s: %s.Draw(%s.Gen()),\n", p.fieldName, ctx.sVar, pv)
					}
				} else {
					fmt.Fprintf(b, "\t\t\t\t\t\t%s: %s.Draw(%s.%s),\n", p.fieldName, ctx.sVar, gensVar, p.gensFieldName)
				}
			}
			fmt.Fprintf(b, "\t\t\t\t\t}\n")
			fmt.Fprintf(b, "\t\t\t\t\treturn %s%s{%s}\n", actType, ctx.allArgs, strings.Join(fieldsInit, ", "))
			fmt.Fprintf(b, "\t\t\t\t})\n\t\t\t}),\n")
		} else {
			fmt.Fprintf(b, "\t\t\t\treturn %s.gen%s(%s).Map(func(%s %s) %s%s {\n", ctx.bRecv, m.name, ctx.mVar, ctx.argsVar, argsExpr, actType, ctx.allArgs)
			fmt.Fprintf(b, "\t\t\t\t\treturn %s%s{%s}\n", actType, ctx.allArgs, strings.Join(fieldsInit, ", "))
			fmt.Fprintf(b, "\t\t\t\t})\n\t\t\t}),\n")
		}
	}
	fmt.Fprintf(b, "\t\t},\n\t}\n}\n\n")

	fmt.Fprintf(b, "// ParallelConfig wraps Config() into a stateful.ParallelConfig ready for stateful.RunParallel.\n")
	fmt.Fprintf(b, "func (%s *%s%s) ParallelConfig(clone func(%s) %s) %s.ParallelConfig[%s, %s] {\n", ctx.bRecv, ctx.builderType, ctx.allArgs, ctx.modelTP, ctx.modelTP, ctx.statefulAlias, ctx.ifaceExpr, ctx.modelTP)
	fmt.Fprintf(b, "\treturn %s.ParallelConfig[%s, %s]{\n", ctx.statefulAlias, ctx.ifaceExpr, ctx.modelTP)
	fmt.Fprintf(b, "\t\tConfig:     %s.Config(),\n", ctx.bRecv)
	fmt.Fprintf(b, "\t\tCloneModel: clone,\n")
	fmt.Fprintf(b, "\t}\n}\n\n")
}
