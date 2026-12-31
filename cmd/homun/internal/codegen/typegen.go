package codegen

import (
	"fmt"
	"go/constant"
	"go/types"
	"math"
	"strconv"
	"strings"
	"time"
)

type mutualTracker struct {
	scc     map[*structTarget]bool
	used    []*structTarget
	varBy   map[*structTarget]string
	reserve map[string]bool
}

func (m *mutualTracker) record(target *structTarget) string {
	if v, ok := m.varBy[target]; ok {
		return v
	}
	v := uniqueIdent("_sub"+target.stem, m.reserve)
	m.varBy[target] = v
	m.used = append(m.used, target)
	return v
}

type selfRecCtx struct {
	rootTarget  *structTarget
	rootType    types.Type
	rootNamed   *types.Named
	rootOrigin  types.Type
	subVar      string
	guarded     bool
	blockReason string
	usedSelf    bool
	mutual      *mutualTracker
}

func (c *selfRecCtx) child(guarded bool, blockReason string) *selfRecCtx {
	if c == nil {
		return nil
	}
	br := c.blockReason
	if br == "" {
		br = blockReason
	}
	return &selfRecCtx{
		rootTarget:  c.rootTarget,
		rootType:    c.rootType,
		rootNamed:   c.rootNamed,
		rootOrigin:  c.rootOrigin,
		subVar:      c.subVar,
		guarded:     guarded,
		blockReason: br,
		mutual:      c.mutual,
	}
}

func (c *selfRecCtx) matchesUniformSelf(unaliased types.Type) bool {
	if c.rootType != nil && types.Identical(unaliased, c.rootType) {
		return true
	}
	if c.rootNamed == nil {
		return types.Identical(unaliased, c.rootOrigin)
	}
	elemNamed, ok := unaliased.(*types.Named)
	if !ok || elemNamed.Origin() != c.rootNamed.Origin() {
		return false
	}
	rootTPs := c.rootNamed.TypeParams()
	if rootTPs == nil || rootTPs.Len() == 0 {
		return elemNamed.TypeArgs() == nil || elemNamed.TypeArgs().Len() == 0
	}
	elemTAs := elemNamed.TypeArgs()
	if elemTAs == nil || elemTAs.Len() != rootTPs.Len() {
		return false
	}
	for i := range rootTPs.Len() {
		if !types.Identical(elemTAs.At(i), rootTPs.At(i)) {
			return false
		}
	}
	return true
}

type stdlibTypeKey struct {
	pkgPath string
	objName string
}

type stdlibValueDomain struct {
	errLabel     string
	genCall      string
	derefPkg     string
	derefPkgName string
	derefVar     string
}

var stdlibValueDomains = map[stdlibTypeKey]stdlibValueDomain{
	{"uuid", "UUID"}:                    {errLabel: "uuid.UUID", genCall: ".UUIDv4()"},
	{"net/netip", "Addr"}:               {errLabel: "netip.Addr", genCall: ".IPAddr()"},
	{"net/netip", "Prefix"}:             {errLabel: "netip.Prefix", genCall: ".IPPrefix()"},
	{"net/netip", "AddrPort"}:           {errLabel: "netip.AddrPort", genCall: ".AddrPort()"},
	{"encoding/json", "RawMessage"}:     {errLabel: "json.RawMessage", genCall: ".JSONRawMessage(3)"},
	{"encoding/json/jsontext", "Value"}: {errLabel: "jsontext.Value", genCall: ".JSONTextValue(3)"},
	{"net/url", "URL"}:                  {errLabel: "url.URL", genCall: ".ParsedURL()", derefPkg: "net/url", derefPkgName: "url", derefVar: "u"},
	{"net/url", "Values"}:               {errLabel: "url.Values", genCall: ".URLValues()"},
	{"net/http", "Header"}:              {errLabel: "http.Header", genCall: ".HTTPHeader()"},
	{"net/http", "Cookie"}:              {errLabel: "http.Cookie", genCall: ".HTTPCookie()", derefPkg: "net/http", derefPkgName: "http", derefVar: "c"},
	{"net/mail", "Address"}:             {errLabel: "mail.Address", genCall: ".MailAddress()", derefPkg: "net/mail", derefPkgName: "mail", derefVar: "a"},
	{"net", "IP"}:                       {errLabel: "net.IP", genCall: ".NetIP()"},
	{"net", "IPNet"}:                    {errLabel: "net.IPNet", genCall: ".NetIPNet()", derefPkg: "net", derefPkgName: "net", derefVar: "n"},
	{"net", "HardwareAddr"}:             {errLabel: "net.HardwareAddr", genCall: ".MACAddr()"},
	{"io/fs", "FileMode"}:               {errLabel: "fs.FileMode", genCall: ".FileMode()"},
}

type sqlNullWrapperSpec struct {
	fieldName string
	elemType  string
	innerCall string
	isTime    bool
}

var sqlNullWrapperSpecs = map[string]sqlNullWrapperSpec{
	"NullString":  {fieldName: "String", elemType: "string", innerCall: ".StringAlphaNum(0, 16)"},
	"NullInt64":   {fieldName: "Int64", elemType: "int64", innerCall: ".IntRange[int64](-1000, 1000)"},
	"NullInt32":   {fieldName: "Int32", elemType: "int32", innerCall: ".IntRange[int32](-1000, 1000)"},
	"NullInt16":   {fieldName: "Int16", elemType: "int16", innerCall: ".IntRange[int16](-1000, 1000)"},
	"NullByte":    {fieldName: "Byte", elemType: "byte", innerCall: ".UintRange[byte](0, 255)"},
	"NullFloat64": {fieldName: "Float64", elemType: "float64", innerCall: ".FloatRange[float64](-1000, 1000)"},
	"NullBool":    {fieldName: "Bool", elemType: "bool", innerCall: ".Bool()"},
	"NullTime":    {fieldName: "Time", isTime: true},
}

var stdlibPtrDomains = map[stdlibTypeKey]string{
	{"math/big", "Int"}:     ".BigInt(128)",
	{"math/big", "Rat"}:     ".BigRat(64)",
	{"net/url", "URL"}:      ".ParsedURL()",
	{"net", "IPNet"}:        ".NetIPNet()",
	{"net/http", "Cookie"}:  ".HTTPCookie()",
	{"net/mail", "Address"}: ".MailAddress()",
	{"time", "Location"}:    ".TimeZone()",
}

func (g *generator) genExprForType(t types.Type, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool) (string, error) {
	return g.genExprForTypeRec(t, fc, visiting, isStructField, nil)
}

func (g *generator) genExprForTypeRec(t types.Type, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, error) {
	if fc.CustomIdent != "" && !fc.WrapElem {
		typeArgsStr := ""
		if len(fc.CustomTypeArgTypes) > 0 {
			parts := make([]string, len(fc.CustomTypeArgTypes))
			for i, ta := range fc.CustomTypeArgTypes {
				if err := g.checkVisibleFromOutPkg(ta, map[types.Type]bool{}); err != nil {
					return "", fmt.Errorf("custom type argument: %w", err)
				}
				parts[i] = g.typeString(ta)
			}
			typeArgsStr = "[" + strings.Join(parts, ", ") + "]"
		}
		if fc.CustomPkg != "" && (g.outPkgPath == "" || fc.CustomPkg != g.outPkgPath) {
			alias := g.imports.add(fc.CustomPkg, fc.CustomPkgName)
			return alias + "." + fc.CustomIdent + typeArgsStr + "()", nil
		}
		return fc.CustomIdent + typeArgsStr + "()", nil
	}

	unaliased := types.Unalias(t)
	if tp, ok := unaliased.(*types.TypeParam); ok {
		if fc.HasAnyConstraint() {
			return "", fmt.Errorf("constraints are not valid on generic type parameter %s", tp.Obj().Name())
		}
		if vname, ok := g.typeParamGenVars[tp.Obj().Name()]; ok {
			return vname, nil
		}
		return "", fmt.Errorf("unexpected generic type parameter %s", tp.Obj().Name())
	}

	visitKey := unaliased
	if named, ok := unaliased.(*types.Named); ok {
		visitKey = named.Origin()
	}
	if visiting[visitKey] {
		if selfRec != nil && visitKey == selfRec.rootOrigin {
			if selfRec.blockReason != "" {
				return "", fmt.Errorf("recursive type %s: %s; use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t), selfRec.blockReason)
			}
			if !selfRec.guarded {
				return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with spec.MinLen(0) or use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t))
			}
			if !selfRec.matchesUniformSelf(unaliased) {
				return "", fmt.Errorf("non-uniform recursive type %s requires spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t))
			}
			if fc.HasAnyConstraint() {
				return "", fmt.Errorf("constraints are not valid on recursive struct field %s", g.typeString(t))
			}
			if selfRec.rootTarget != nil && selfRec.rootTarget.isPtr {
				return "", g.errNonPtrRefToPtrStruct(t, selfRec.rootTarget, isStructField)
			}
			if selfRec.mutual != nil && selfRec.mutual.scc[selfRec.rootTarget] {
				return selfRec.mutual.record(selfRec.rootTarget), nil
			}
			selfRec.usedSelf = true
			return selfRec.subVar, nil
		}
		return "", fmt.Errorf("recursive type %s requires spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t))
	}

	// Walk type alias chains step-by-step BEFORE full unaliasing so sibling alias chains
	// delegate to the first declared sibling alias generator.
	for cur := t; cur != nil; {
		alias, ok := cur.(*types.Alias)
		if !ok {
			break
		}
		if sib := g.lookupSiblingObj(alias.Obj()); sib != nil {
			if sib.isPtr {
				return "", g.errNonPtrRefToPtrStruct(t, sib, isStructField)
			}
			return g.genExprForSiblingRef(t, sib, alias.TypeArgs(), fc, visiting, isStructField, selfRec)
		}
		cur = alias.Rhs()
	}

	// Recognize well-known Go 1.27 standard library types and sibling structs after unwrapping type aliases.
	if named, ok := unaliased.(*types.Named); ok && named.Obj().Pkg() != nil {
		if expr, handled, err := g.genExprForNamedStdlib(named, fc, visiting, isStructField, selfRec); handled || err != nil {
			return expr, err
		}

		sib, ambigStems := g.lookupSiblingNamedWithAmbiguity(named)
		if len(ambigStems) > 0 {
			return "", fmt.Errorf("ambiguous sibling specs for %s (%s); declare one default spec without spec.Name(...) or use spec.Custom(&x.<Field>, fn)",
				g.formatTypeForError(named), strings.Join(ambigStems, ", "))
		}
		if sib != nil {
			if sib.isPtr {
				return "", g.errNonPtrRefToPtrStruct(t, sib, isStructField)
			}
			return g.genExprForSiblingRef(t, sib, named.TypeArgs(), fc, visiting, isStructField, selfRec)
		}
	}

	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	typeExpr := g.typeString(t)
	_, isDefined := unaliased.(*types.Named)

	switch u := unaliased.Underlying().(type) {
	case *types.Basic:
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		return g.genExprForBasic(unaliased, u, typeExpr, genAlias, fc)

	case *types.Pointer:
		// Recognize pointer-idiomatic Go standard library domain types directly before generic PtrOrNil,
		// unless the user explicitly wrapped the element via spec.Elem(&x.PtrField).
		if !fc.WrapElem {
			if expr, handled, err := g.genExprForPtrStdlib(u, typeExpr, isDefined, fc); handled || err != nil {
				return expr, err
			}
		}
		innerFC := fc
		innerFC.WrapElem = false
		childSelf := selfRec.child(true, "")
		// Recognize PtrStruct self-recursion, PtrStruct mutual SCC members, and PtrStruct siblings
		// directly via gen.OrNil(0.3, ...) so we never emit double-pointer homun.Gen[**T].
		if innerFC.CustomIdent == "" {
			if ptrExpr, handled, err := g.genExprForPtrStructElem(u.Elem(), innerFC, visiting, isStructField, childSelf); handled || err != nil {
				if err != nil {
					return "", err
				}
				if childSelf != nil && childSelf.usedSelf {
					selfRec.usedSelf = true
				}
				genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
				base := fmt.Sprintf("%s.OrNil(0.3, %s)", genAlias, ptrExpr)
				if isDefined {
					underExpr := g.typeString(u)
					return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
				}
				return base, nil
			}
		}
		elemExpr, err := g.genExprForTypeRec(u.Elem(), innerFC, visiting, isStructField, childSelf)
		if err != nil {
			return "", err
		}
		if childSelf != nil && childSelf.usedSelf {
			selfRec.usedSelf = true
		}
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		base := fmt.Sprintf("%s.PtrOrNil(0.3, %s)", genAlias, elemExpr)
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	case *types.Array:
		if fc.HasAnyConstraint() {
			return "", fmt.Errorf("constraints are not valid on fixed-length array type %s", typeExpr)
		}
		const maxAutoArrayLen = 1024
		if u.Len() > maxAutoArrayLen {
			return "", fmt.Errorf("array type %s has length %d exceeding automatic codegen limit (%d); use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)",
				typeExpr, u.Len(), maxAutoArrayLen)
		}
		if u.Len() == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return fmt.Sprintf("%s.Const(%s{})", genAlias, typeExpr), nil
		}
		childSelf := selfRec.child(selfRec != nil && selfRec.guarded, "")
		elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldConstraint{}, visiting, isStructField, childSelf)
		if err != nil {
			return "", err
		}
		if childSelf != nil && childSelf.usedSelf {
			selfRec.usedSelf = true
		}
		return fmt.Sprintf("%s.Custom(func(_s *%s.Source) %s { var _out %s; for _i := range _out { _out[_i] = _s.Draw(%s) }; return _out })",
			g.homunAlias, g.homunAlias, typeExpr, typeExpr, elemExpr), nil

	case *types.Slice:
		if fc.HasMin || fc.HasMax || fc.HasComplexRange || fc.HasTimeMin || fc.HasTimeMax || fc.HasRegex || fc.HasOneOf {
			return "", fmt.Errorf("only spec.Len/MinLen/MaxLen constraints are valid on slice type %s", typeExpr)
		}
		minLen, maxLen := 0, 8
		if fc.HasMinLen {
			minLen = fc.MinLen
		}
		if fc.HasMaxLen {
			maxLen = fc.MaxLen
		}
		if !fc.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("spec.MinLen (%d) exceeds default spec.MaxLen (%d) on %s; specify an explicit spec.MaxLen", minLen, maxLen, typeExpr)
		}

		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		var base string
		if basic, ok := types.Unalias(u.Elem()).(*types.Basic); ok && basic.Kind() == types.Byte {
			base = fmt.Sprintf("%s.Bytes(%d, %d)", genAlias, minLen, maxLen)
		} else {
			var childSelf *selfRecCtx
			if selfRec != nil {
				if minLen == 0 {
					childSelf = selfRec.child(true, "")
				} else if selfRec.guarded {
					childSelf = selfRec.child(true, "")
				} else {
					childSelf = selfRec.child(false, fmt.Sprintf("slice spec.MinLen=%d > 0 cannot terminate at leaf depth (set spec.MinLen(0))", minLen))
				}
			}
			elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldConstraint{}, visiting, isStructField, childSelf)
			if err != nil {
				return "", err
			}
			if childSelf != nil && childSelf.usedSelf {
				selfRec.usedSelf = true
			}
			base = fmt.Sprintf("%s.SliceOf(%s, %d, %d)", genAlias, elemExpr, minLen, maxLen)
		}
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	case *types.Map:
		if fc.HasMin || fc.HasMax || fc.HasComplexRange || fc.HasTimeMin || fc.HasTimeMax || fc.HasRegex || fc.HasOneOf {
			return "", fmt.Errorf("only spec.Len/MinLen/MaxLen constraints are valid on map type %s", typeExpr)
		}
		minLen, maxLen := 0, 8
		if fc.HasMinLen {
			minLen = fc.MinLen
		}
		if fc.HasMaxLen {
			maxLen = fc.MaxLen
		}
		if !fc.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("spec.MinLen (%d) exceeds default spec.MaxLen (%d) on %s; specify an explicit spec.MaxLen", minLen, maxLen, typeExpr)
		}
		var childSelfK, childSelfV *selfRecCtx
		if selfRec != nil {
			if minLen == 0 || selfRec.guarded {
				childSelfK = selfRec.child(true, "")
				childSelfV = selfRec.child(true, "")
			} else {
				reason := fmt.Sprintf("map spec.MinLen=%d > 0 cannot terminate at leaf depth (set spec.MinLen(0))", minLen)
				childSelfK = selfRec.child(false, reason)
				childSelfV = selfRec.child(false, reason)
			}
		}
		kExpr, err := g.genExprForTypeRec(u.Key(), FieldConstraint{}, visiting, isStructField, childSelfK)
		if err != nil {
			return "", err
		}
		vExpr, err := g.genExprForTypeRec(u.Elem(), FieldConstraint{}, visiting, isStructField, childSelfV)
		if err != nil {
			return "", err
		}
		if (childSelfK != nil && childSelfK.usedSelf) || (childSelfV != nil && childSelfV.usedSelf) {
			selfRec.usedSelf = true
		}
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		base := fmt.Sprintf("%s.MapOf(%s, %s, %d, %d)", genAlias, kExpr, vExpr, minLen, maxLen)
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	default:
		if isStructField {
			return "", fmt.Errorf("unsupported type %s (use spec.Custom(&x.<Field>, fn), declare a sibling spec.Struct, or spec.Ignore(&x.<Field>))", typeExpr)
		}
		return "", fmt.Errorf("unsupported parameter type %s (declare a sibling spec.Struct or use spec.CustomArgs)", typeExpr)
	}
}

func (g *generator) errNonPtrRefToPtrStruct(t types.Type, sib *structTarget, isStructField bool) error {
	targetStr := g.formatTypeForError(sib.typ)
	if isStructField {
		return fmt.Errorf("non-pointer value field of type %s cannot reference spec.PtrStruct %s (which generates homun.Gen[*%s]); use a pointer field *%s, spec.Custom(&x.<Field>, fn), or declare spec.Struct",
			g.formatTypeForError(t), sib.stem, targetStr, targetStr)
	}
	return fmt.Errorf("non-pointer parameter of type %s cannot reference spec.PtrStruct %s (which generates homun.Gen[*%s]); use a pointer parameter *%s, spec.CustomArgs, or declare spec.Struct",
		g.formatTypeForError(t), sib.stem, targetStr, targetStr)
}

func (g *generator) genExprForSiblingRef(t types.Type, sib *structTarget, targs *types.TypeList, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, error) {
	if fc.HasAnyConstraint() {
		return "", fmt.Errorf("constraints are not valid on struct field %s", sib.stem)
	}
	if selfRec != nil && selfRec.mutual != nil && selfRec.mutual.scc[sib] {
		if selfRec.blockReason != "" {
			return "", fmt.Errorf("recursive type %s: %s; use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t), selfRec.blockReason)
		}
		if !selfRec.guarded {
			return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(t))
		}
		return selfRec.mutual.record(sib), nil
	}
	if sibTPs := typeParamsOf(sib.typ); sibTPs != nil && sibTPs.Len() > 0 && targs != nil && targs.Len() > 0 {
		var typeArgStrs, genArgStrs []string
		for ta := range targs.Types() {
			typeArgStrs = append(typeArgStrs, g.typeString(ta))
			var childSelf *selfRecCtx
			if selfRec != nil && selfRec.guarded {
				childSelf = selfRec.child(true, "")
			}
			ge, err := g.genExprForTypeRec(ta, FieldConstraint{}, visiting, isStructField, childSelf)
			if err != nil {
				return "", err
			}
			if childSelf != nil && childSelf.usedSelf {
				selfRec.usedSelf = true
			}
			genArgStrs = append(genArgStrs, ge)
		}
		return fmt.Sprintf("Default%sGens[%s](%s).Gen()", sib.stem, strings.Join(typeArgStrs, ", "), strings.Join(genArgStrs, ", ")), nil
	}
	return fmt.Sprintf("Default%sGens().Gen()", sib.stem), nil
}

// genExprForPtrStructElem checks whether pointer element type elem resolves to a PtrStruct
// self-recursion, PtrStruct mutual SCC member, or PtrStruct sibling (returning its
// homun.Gen[*T] expression to be wrapped in gen.OrNil(0.3, ...)).
func (g *generator) genExprForPtrStructElem(elem types.Type, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, bool, error) {
	elemUnaliased := types.Unalias(elem)
	elemVisitKey := elemUnaliased
	if named, ok := elemUnaliased.(*types.Named); ok {
		elemVisitKey = named.Origin()
	}

	// 1. PtrStruct self-recursion (or self-edge in a mutual SCC).
	if visiting[elemVisitKey] {
		if selfRec != nil && elemVisitKey == selfRec.rootOrigin && selfRec.rootTarget != nil && selfRec.rootTarget.isPtr {
			if selfRec.blockReason != "" {
				return "", true, fmt.Errorf("recursive type %s: %s; use spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(elem), selfRec.blockReason)
			}
			if !selfRec.matchesUniformSelf(elemUnaliased) {
				return "", true, fmt.Errorf("non-uniform recursive type %s requires spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)", g.typeString(elem))
			}
			if fc.HasAnyConstraint() {
				return "", true, fmt.Errorf("constraints are not valid on recursive struct field %s", g.typeString(elem))
			}
			if selfRec.mutual != nil && selfRec.mutual.scc[selfRec.rootTarget] {
				return selfRec.mutual.record(selfRec.rootTarget), true, nil
			}
			selfRec.usedSelf = true
			return selfRec.subVar, true, nil
		}
		return "", false, nil
	}

	// 2. Alias chain pointing to a PtrStruct sibling.
	for cur := elem; cur != nil; {
		alias, ok := cur.(*types.Alias)
		if !ok {
			break
		}
		if sib := g.lookupSiblingObj(alias.Obj()); sib != nil {
			if !sib.isPtr {
				return "", false, nil
			}
			expr, err := g.genExprForSiblingRef(elem, sib, alias.TypeArgs(), fc, visiting, isStructField, selfRec)
			return expr, true, err
		}
		cur = alias.Rhs()
	}

	// 3. Named type matching a PtrStruct sibling (or ambiguous sibling set).
	if named, ok := elemUnaliased.(*types.Named); ok && named.Obj().Pkg() != nil {
		sib, ambigStems := g.lookupSiblingNamedWithAmbiguity(named)
		if len(ambigStems) > 0 {
			return "", true, fmt.Errorf("ambiguous sibling specs for %s (%s); declare one default spec without spec.Name(...) or use spec.Custom(&x.<Field>, fn)",
				g.formatTypeForError(named), strings.Join(ambigStems, ", "))
		}
		if sib != nil && sib.isPtr {
			expr, err := g.genExprForSiblingRef(elem, sib, named.TypeArgs(), fc, visiting, isStructField, selfRec)
			return expr, true, err
		}
	}
	return "", false, nil
}

func (g *generator) genExprForNamedStdlib(named *types.Named, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, bool, error) {
	pkgPath := named.Obj().Pkg().Path()
	objName := named.Obj().Name()
	key := stdlibTypeKey{pkgPath: pkgPath, objName: objName}

	if spec, ok := stdlibValueDomains[key]; ok {
		if fc.HasAnyConstraint() {
			return "", true, fmt.Errorf("constraints are not valid on %s", spec.errLabel)
		}
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		if spec.derefPkg != "" {
			pkgAlias := g.imports.add(spec.derefPkg, spec.derefPkgName)
			return fmt.Sprintf("%s%s.Map(func(%s *%s.%s) %s.%s { return *%s })",
				genAlias, spec.genCall, spec.derefVar, pkgAlias, objName, pkgAlias, objName, spec.derefVar), true, nil
		}
		return genAlias + spec.genCall, true, nil
	}

	switch {
	case pkgPath == "time" && objName == "Time":
		expr, err := g.genExprForTime(fc)
		return expr, true, err
	case pkgPath == "time" && objName == "Duration":
		expr, err := g.genExprForDuration(fc)
		return expr, true, err
	case pkgPath == "database/sql" && objName == "Null" && named.TypeArgs() != nil && named.TypeArgs().Len() == 1:
		expr, err := g.genExprForSQLNull(named, fc, visiting, isStructField, selfRec)
		return expr, true, err
	case pkgPath == "database/sql":
		if spec, ok := sqlNullWrapperSpecs[objName]; ok {
			expr, err := g.genExprForSQLNullWrapper(objName, spec, fc)
			return expr, true, err
		}
	}
	return "", false, nil
}

func (g *generator) genExprForPtrStdlib(u *types.Pointer, typeExpr string, isDefined bool, fc FieldConstraint) (string, bool, error) {
	elemNamed, ok := types.Unalias(u.Elem()).(*types.Named)
	if !ok || elemNamed.Obj().Pkg() == nil {
		return "", false, nil
	}
	ptrBase, ok := stdlibPtrDomains[stdlibTypeKey{
		pkgPath: elemNamed.Obj().Pkg().Path(),
		objName: elemNamed.Obj().Name(),
	}]
	if !ok {
		return "", false, nil
	}
	if fc.HasAnyConstraint() {
		return "", true, fmt.Errorf("constraints are not valid on %s", typeExpr)
	}
	genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
	base := genAlias + ptrBase
	if isDefined {
		underExpr := g.typeString(u)
		return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), true, nil
	}
	return base, true, nil
}

func (g *generator) genExprForTime(fc FieldConstraint) (string, error) {
	if fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasOneOf || fc.HasComplexRange {
		return "", fmt.Errorf("only spec.TimeRange/TimeMin/TimeMax constraints are valid on time.Time")
	}
	genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
	timeAlias := g.imports.add("time", "time")
	lo := time.Unix(0, 0).UTC()
	hi := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
	if !fc.HasTimeMin && !fc.HasTimeMax {
		return fmt.Sprintf("%s.Time(%s.Unix(0, 0).UTC(), %s.Date(2035, 1, 1, 0, 0, 0, 0, %s.UTC))",
			genAlias, timeAlias, timeAlias, timeAlias), nil
	}
	if fc.HasTimeMin {
		lo = fc.TimeMin.UTC()
		if !fc.HasTimeMax && lo.After(hi) {
			return "", fmt.Errorf("time min (%s) exceeds default max (%s); specify an explicit TimeMax", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
		}
	}
	if fc.HasTimeMax {
		hi = fc.TimeMax.UTC()
		if !fc.HasTimeMin && hi.Before(lo) {
			return "", fmt.Errorf("time max (%s) is below default min (%s); specify an explicit TimeMin", hi.Format(time.RFC3339), lo.Format(time.RFC3339))
		}
	}
	if lo.After(hi) {
		return "", fmt.Errorf("time min (%s) > max (%s)", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
	}
	return fmt.Sprintf("%s.Time(%s.Unix(%d, %d).UTC(), %s.Unix(%d, %d).UTC())",
		genAlias, timeAlias, lo.Unix(), lo.Nanosecond(), timeAlias, hi.Unix(), hi.Nanosecond()), nil
}

func (g *generator) genExprForDuration(fc FieldConstraint) (string, error) {
	if fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasTimeMin || fc.HasTimeMax || fc.HasComplexRange {
		return "", fmt.Errorf("only spec.Range/Min/Max/OneOf constraints are valid on time.Duration")
	}
	genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
	timeAlias := g.imports.add("time", "time")
	if fc.HasOneOf {
		vals := make([]string, 0, len(fc.OneOfConst))
		for _, c := range fc.OneOfConst {
			ns, ok := constant.Int64Val(constant.ToInt(c))
			if !ok {
				return "", fmt.Errorf("invalid time.Duration oneof option %v (out of int64 range)", c)
			}
			vals = append(vals, fmt.Sprintf("%s.Duration(%d)", timeAlias, ns))
		}
		return fmt.Sprintf("%s.OneOf[%s.Duration](%s)", genAlias, timeAlias, strings.Join(vals, ", ")), nil
	}
	lo := -24 * time.Hour
	hi := 24 * time.Hour
	if fc.HasMin {
		ns, ok := constant.Int64Val(constant.ToInt(fc.MinConst))
		if !ok {
			return "", fmt.Errorf("invalid duration min %v (out of int64 range)", fc.MinConst)
		}
		lo = time.Duration(ns)
		if !fc.HasMax && lo > hi {
			return "", fmt.Errorf("duration min (%s) exceeds default max (%s); specify an explicit Max", lo, hi)
		}
	}
	if fc.HasMax {
		ns, ok := constant.Int64Val(constant.ToInt(fc.MaxConst))
		if !ok {
			return "", fmt.Errorf("invalid duration max %v (out of int64 range)", fc.MaxConst)
		}
		hi = time.Duration(ns)
		if !fc.HasMin && hi < lo {
			return "", fmt.Errorf("duration max (%s) is below default min (%s); specify an explicit Min", hi, lo)
		}
	}
	if lo > hi {
		return "", fmt.Errorf("duration min (%s) > max (%s)", lo, hi)
	}
	return fmt.Sprintf("%s.Duration(%s.Duration(%d), %s.Duration(%d))", genAlias, timeAlias, int64(lo), timeAlias, int64(hi)), nil
}

func (g *generator) genExprForSQLNull(named *types.Named, fc FieldConstraint, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, error) {
	ta := named.TypeArgs().At(0)
	innerFC := fc
	innerFC.WrapElem = false
	childSelf := selfRec.child(true, "")
	elemExpr, err := g.genExprForTypeRec(ta, innerFC, visiting, isStructField, childSelf)
	if err != nil {
		return "", err
	}
	if childSelf != nil && childSelf.usedSelf {
		selfRec.usedSelf = true
	}
	genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
	return fmt.Sprintf("%s.SQLNull(0.3, %s)", genAlias, elemExpr), nil
}

func (g *generator) genExprForSQLNullWrapper(objName string, spec sqlNullWrapperSpec, fc FieldConstraint) (string, error) {
	if fc.HasAnyConstraint() {
		return "", fmt.Errorf("constraints are not valid on sql.%s", objName)
	}
	genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
	sqlAlias := g.imports.add("database/sql", "sql")
	if spec.isTime {
		timeAlias := g.imports.add("time", "time")
		return fmt.Sprintf("%s.SQLNull(0.3, %s.Time(%s.Unix(0, 0).UTC(), %s.Date(2035, 1, 1, 0, 0, 0, 0, %s.UTC))).Map(func(n %s.Null[%s.Time]) %s.NullTime { return %s.NullTime{Time: n.V, Valid: n.Valid} })",
			genAlias, genAlias, timeAlias, timeAlias, timeAlias, sqlAlias, timeAlias, sqlAlias, sqlAlias), nil
	}
	return fmt.Sprintf("%s.SQLNull(0.3, %s%s).Map(func(n %s.Null[%s]) %s.%s { return %s.%s{%s: n.V, Valid: n.Valid} })",
		genAlias, genAlias, spec.innerCall, sqlAlias, spec.elemType, sqlAlias, objName, sqlAlias, objName, spec.fieldName), nil
}

func (g *generator) genExprForBasic(unaliased types.Type, b *types.Basic, typeExpr, genAlias string, fc FieldConstraint) (string, error) {
	isNamed := unaliased != b

	switch b.Kind() {
	case types.Bool:
		if fc.HasAnyConstraint() {
			return "", fmt.Errorf("constraints are not valid on bool type %s", typeExpr)
		}
		if isNamed {
			return fmt.Sprintf("%s.Bool().Map(func(v bool) %s { return %s(v) })", genAlias, typeExpr, typeExpr), nil
		}
		return genAlias + ".Bool()", nil

	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64:
		if fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasTimeMin || fc.HasTimeMax || fc.HasComplexRange {
			return "", fmt.Errorf("only spec.Range/Min/Max/OneOf constraints are valid on signed integer type %s", typeExpr)
		}
		_, typeLo, typeHi := g.signedBitBounds(b.Kind())
		if fc.HasOneOf {
			vals := make([]string, 0, len(fc.OneOfConst))
			for _, c := range fc.OneOfConst {
				v, ok := constant.Int64Val(constant.ToInt(c))
				if !ok || v < typeLo || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %v (out of range [%d, %d])", typeExpr, c, typeLo, typeHi)
				}
				vals = append(vals, strconv.FormatInt(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := defaultSignedBounds(b.Kind())
		if fc.HasMin {
			v, ok := constant.Int64Val(constant.ToInt(fc.MinConst))
			if !ok || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s min %v (out of range [%d, %d])", typeExpr, fc.MinConst, typeLo, typeHi)
			}
			lo = v
			if !fc.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit spec.Max", lo, hi, typeExpr)
			}
		}
		if fc.HasMax {
			v, ok := constant.Int64Val(constant.ToInt(fc.MaxConst))
			if !ok || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s max %v (out of range [%d, %d])", typeExpr, fc.MaxConst, typeLo, typeHi)
			}
			hi = v
			if !fc.HasMin && hi < lo {
				return "", fmt.Errorf("max (%d) is below default min (%d) on %s; specify an explicit spec.Min", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.IntRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
		if fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasTimeMin || fc.HasTimeMax || fc.HasComplexRange {
			return "", fmt.Errorf("only spec.Range/Min/Max/OneOf constraints are valid on unsigned integer type %s", typeExpr)
		}
		_, typeHi := g.unsignedBitBounds(b.Kind())
		if fc.HasOneOf {
			vals := make([]string, 0, len(fc.OneOfConst))
			for _, c := range fc.OneOfConst {
				v, ok := constant.Uint64Val(constant.ToInt(c))
				if !ok || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %v (out of range [0, %d])", typeExpr, c, typeHi)
				}
				vals = append(vals, strconv.FormatUint(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := uint64(0), defaultUnsignedMax(b.Kind())
		if fc.HasMin {
			v, ok := constant.Uint64Val(constant.ToInt(fc.MinConst))
			if !ok || v > typeHi {
				return "", fmt.Errorf("invalid %s min %v (out of range [0, %d])", typeExpr, fc.MinConst, typeHi)
			}
			lo = v
			if !fc.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit spec.Max", lo, hi, typeExpr)
			}
		}
		if fc.HasMax {
			v, ok := constant.Uint64Val(constant.ToInt(fc.MaxConst))
			if !ok || v > typeHi {
				return "", fmt.Errorf("invalid %s max %v (out of range [0, %d])", typeExpr, fc.MaxConst, typeHi)
			}
			hi = v
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.UintRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Float32, types.Float64:
		if fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasOneOf || fc.HasTimeMin || fc.HasTimeMax || fc.HasComplexRange {
			return "", fmt.Errorf("only spec.Range/Min/Max constraints are valid on float type %s", typeExpr)
		}
		bitSize := 64
		if b.Kind() == types.Float32 {
			bitSize = 32
		}
		lo, hi := -1000.0, 1000.0
		if fc.HasMin {
			v, err := parseFloatConst(fc.MinConst, bitSize)
			if err != nil {
				return "", fmt.Errorf("invalid %s min: %w", typeExpr, err)
			}
			lo = v
			if !fc.HasMax && lo > hi {
				return "", fmt.Errorf("min (%g) exceeds default max (%g) on %s; specify an explicit spec.Max", lo, hi, typeExpr)
			}
		}
		if fc.HasMax {
			v, err := parseFloatConst(fc.MaxConst, bitSize)
			if err != nil {
				return "", fmt.Errorf("invalid %s max: %w", typeExpr, err)
			}
			hi = v
			if !fc.HasMin && hi < lo {
				return "", fmt.Errorf("max (%g) is below default min (%g) on %s; specify an explicit spec.Min", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%g) > max (%g)", lo, hi)
		}
		return fmt.Sprintf("%s.FloatRange[%s](%s, %s)", genAlias, typeExpr,
			strconv.FormatFloat(lo, 'g', -1, bitSize),
			strconv.FormatFloat(hi, 'g', -1, bitSize)), nil

	case types.Complex64, types.Complex128:
		if fc.HasMin || fc.HasMax || fc.HasMinLen || fc.HasMaxLen || fc.HasRegex || fc.HasOneOf || fc.HasTimeMin || fc.HasTimeMax {
			return "", fmt.Errorf("only spec.ComplexRange constraints are valid on complex type %s", typeExpr)
		}
		bitSize := 64
		if b.Kind() == types.Complex64 {
			bitSize = 32
		}
		if !fc.HasComplexRange {
			return fmt.Sprintf("%s.ComplexRange[%s](-1000, 1000, -1000, 1000)", genAlias, typeExpr), nil
		}
		minR, err := parseFloatConst(fc.ComplexMinReal, bitSize)
		if err != nil {
			return "", fmt.Errorf("invalid %s minReal: %w", typeExpr, err)
		}
		maxR, err := parseFloatConst(fc.ComplexMaxReal, bitSize)
		if err != nil {
			return "", fmt.Errorf("invalid %s maxReal: %w", typeExpr, err)
		}
		minI, err := parseFloatConst(fc.ComplexMinImag, bitSize)
		if err != nil {
			return "", fmt.Errorf("invalid %s minImag: %w", typeExpr, err)
		}
		maxI, err := parseFloatConst(fc.ComplexMaxImag, bitSize)
		if err != nil {
			return "", fmt.Errorf("invalid %s maxImag: %w", typeExpr, err)
		}
		if minR > maxR {
			return "", fmt.Errorf("minReal (%g) > maxReal (%g)", minR, maxR)
		}
		if minI > maxI {
			return "", fmt.Errorf("minImag (%g) > maxImag (%g)", minI, maxI)
		}
		return fmt.Sprintf("%s.ComplexRange[%s](%s, %s, %s, %s)", genAlias, typeExpr,
			strconv.FormatFloat(minR, 'g', -1, bitSize),
			strconv.FormatFloat(maxR, 'g', -1, bitSize),
			strconv.FormatFloat(minI, 'g', -1, bitSize),
			strconv.FormatFloat(maxI, 'g', -1, bitSize)), nil

	case types.String:
		if fc.HasMin || fc.HasMax || fc.HasTimeMin || fc.HasTimeMax || fc.HasComplexRange {
			return "", fmt.Errorf("only spec.Len/MinLen/MaxLen/Regex/OneOf constraints are valid on string type %s", typeExpr)
		}
		if fc.HasOneOf {
			quoted := make([]string, 0, len(fc.OneOfConst))
			for _, c := range fc.OneOfConst {
				if c.Kind() != constant.String {
					return "", fmt.Errorf("invalid %s oneof option %v (expected string constant)", typeExpr, c)
				}
				quoted = append(quoted, strconv.Quote(constant.StringVal(c)))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(quoted, ", ")), nil
		}
		base := genAlias + ".StringAlphaNum(0, 16)"
		if fc.HasRegex {
			base = fmt.Sprintf("%s.StringRegex(%q)", genAlias, fc.Regex)
		} else if fc.HasMinLen || fc.HasMaxLen {
			minLen := fc.MinLen
			maxLen := fc.MaxLen
			if !fc.HasMaxLen {
				if minLen > 16 {
					return "", fmt.Errorf("spec.MinLen (%d) exceeds default spec.MaxLen (16) on %s; specify an explicit spec.MaxLen", minLen, typeExpr)
				}
				maxLen = 16
			}
			base = fmt.Sprintf("%s.StringAlphaNum(%d, %d)", genAlias, minLen, maxLen)
		}
		if isNamed {
			return fmt.Sprintf("%s.Map(func(v string) %s { return %s(v) })", base, typeExpr, typeExpr), nil
		}
		return base, nil

	default:
		return "", fmt.Errorf("unsupported basic type %s", typeExpr)
	}
}

func parseFloatConst(c constant.Value, bitSize int) (float64, error) {
	if c == nil {
		return 0, fmt.Errorf("missing numeric constant")
	}
	fc := constant.ToFloat(c)
	if fc.Kind() == constant.Unknown {
		return 0, fmt.Errorf("%v is not a valid float constant", c)
	}
	var v float64
	if bitSize == 32 {
		f32, _ := constant.Float32Val(fc)
		v = float64(f32)
	} else {
		v, _ = constant.Float64Val(fc)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%v must be finite", c)
	}
	return v, nil
}

func (g *generator) signedBitBounds(k types.BasicKind) (bits int, lo, hi int64) {
	switch k {
	case types.Int8:
		return 8, math.MinInt8, math.MaxInt8
	case types.Int16:
		return 16, math.MinInt16, math.MaxInt16
	case types.Int32:
		return 32, math.MinInt32, math.MaxInt32
	case types.Int:
		if g.sizes != nil && g.sizes.Sizeof(types.Typ[types.Int]) == 4 {
			return 32, math.MinInt32, math.MaxInt32
		}
		return 64, math.MinInt64, math.MaxInt64
	default:
		return 64, math.MinInt64, math.MaxInt64
	}
}

func defaultSignedBounds(k types.BasicKind) (int64, int64) {
	if k == types.Int8 {
		return -128, 127
	}
	return -1000, 1000
}

func (g *generator) unsignedBitBounds(k types.BasicKind) (bits int, hi uint64) {
	switch k {
	case types.Uint8:
		return 8, math.MaxUint8
	case types.Uint16:
		return 16, math.MaxUint16
	case types.Uint32:
		return 32, math.MaxUint32
	case types.Uint, types.Uintptr:
		if g.sizes != nil && g.sizes.Sizeof(types.Typ[k]) == 4 {
			return 32, math.MaxUint32
		}
		return 64, math.MaxUint64
	default:
		return 64, math.MaxUint64
	}
}

func parseTimeBound(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateOnly} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse %q as RFC3339 or YYYY-MM-DD", raw)
}

func defaultUnsignedMax(k types.BasicKind) uint64 {
	if k == types.Uint8 {
		return 255
	}
	return 1000
}
