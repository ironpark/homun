package codegen

import (
	"fmt"
	"go/types"
	"math"
	"strconv"
	"strings"
	"time"
)

type mutualTracker struct {
	scc     map[string]bool
	used    []string
	varBy   map[string]string
	reserve map[string]bool
}

func (m *mutualTracker) record(target string) string {
	if v, ok := m.varBy[target]; ok {
		return v
	}
	v := uniqueIdent("_sub"+target, m.reserve)
	m.varBy[target] = v
	m.used = append(m.used, target)
	return v
}

type selfRecCtx struct {
	rootName    string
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
		rootName:    c.rootName,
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

func (g *generator) genExprForType(t types.Type, ft FieldTag, visiting map[types.Type]bool, isStructField bool) (string, error) {
	return g.genExprForTypeRec(t, ft, visiting, isStructField, nil)
}

func (g *generator) genExprForTypeRec(t types.Type, ft FieldTag, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, error) {
	if ft.Custom != "" {
		g.customFns[ft.Custom] = true
		return ft.Custom + "()", nil
	}

	unaliased := types.Unalias(t)
	if tp, ok := unaliased.(*types.TypeParam); ok {
		if ft.HasAnyConstraint() {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on generic type parameter %s", tp.Obj().Name())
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
				return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
			}
			if !selfRec.guarded {
				return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
			}
			if !selfRec.matchesUniformSelf(unaliased) {
				return "", fmt.Errorf("non-uniform recursive type %s requires `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
			}
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on recursive struct field %s", g.typeString(t))
			}
			if selfRec.mutual != nil && selfRec.mutual.scc[selfRec.rootName] {
				return selfRec.mutual.record(selfRec.rootName), nil
			}
			selfRec.usedSelf = true
			return selfRec.subVar, nil
		}
		return "", fmt.Errorf("recursive type %s requires `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
	}

	// Walk type alias chains step-by-step BEFORE full unaliasing so both direct sibling
	// aliases (`-type=ItemAlias,Container`) and alias chains (`Other = ItemAlias = Item`)
	// delegate to the first requested sibling alias generator.
	for cur := t; cur != nil; {
		alias, ok := cur.(*types.Alias)
		if !ok {
			break
		}
		if alias.Obj().Pkg() != nil && alias.Obj().Pkg().Path() == g.srcPkg.Path() && g.siblings[alias.Obj().Name()] {
			objName := alias.Obj().Name()
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on struct field %s", objName)
			}
			if selfRec != nil && selfRec.mutual != nil && selfRec.mutual.scc[objName] {
				if selfRec.blockReason != "" {
					return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
				}
				if !selfRec.guarded {
					return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
				}
				return selfRec.mutual.record(objName), nil
			}
			if targs := alias.TypeArgs(); targs != nil && targs.Len() > 0 {
				var typeArgStrs, genArgStrs []string
				for ta := range targs.Types() {
					typeArgStrs = append(typeArgStrs, g.typeString(ta))
					var childSelf *selfRecCtx
					if selfRec != nil && selfRec.guarded {
						childSelf = selfRec.child(true, "")
					}
					ge, err := g.genExprForTypeRec(ta, FieldTag{}, visiting, isStructField, childSelf)
					if err != nil {
						return "", err
					}
					if childSelf != nil && childSelf.usedSelf {
						selfRec.usedSelf = true
					}
					genArgStrs = append(genArgStrs, ge)
				}
				return fmt.Sprintf("Default%sGens[%s](%s).Gen()", objName, strings.Join(typeArgStrs, ", "), strings.Join(genArgStrs, ", ")), nil
			}
			return fmt.Sprintf("Default%sGens().Gen()", objName), nil
		}
		cur = alias.Rhs()
	}

	// Recognize well-known Go 1.27 standard library types and sibling structs after unwrapping type aliases.
	if named, ok := unaliased.(*types.Named); ok && named.Obj().Pkg() != nil {
		pkgPath := named.Obj().Pkg().Path()
		objName := named.Obj().Name()
		switch {
		case pkgPath == "uuid" && objName == "UUID":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on uuid.UUID")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".UUIDv4()", nil
		case pkgPath == "net/netip" && objName == "Addr":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.Addr")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".IPAddr()", nil
		case pkgPath == "net/netip" && objName == "Prefix":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.Prefix")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".IPPrefix()", nil
		case pkgPath == "net/netip" && objName == "AddrPort":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.AddrPort")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".AddrPort()", nil
		case pkgPath == "time" && objName == "Time":
			if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on time.Time")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			timeAlias := g.imports.add("time", "time")
			lo := time.Unix(0, 0).UTC()
			hi := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
			if !ft.HasMin && !ft.HasMax {
				return fmt.Sprintf("%s.Time(%s.Unix(0, 0).UTC(), %s.Date(2035, 1, 1, 0, 0, 0, 0, %s.UTC))",
					genAlias, timeAlias, timeAlias, timeAlias), nil
			}
			if ft.HasMin {
				parsed, err := parseTimeBound(ft.MinRaw)
				if err != nil {
					return "", fmt.Errorf("invalid time min %q (expected RFC3339 or YYYY-MM-DD): %w", ft.MinRaw, err)
				}
				lo = parsed
				if !ft.HasMax && lo.After(hi) {
					return "", fmt.Errorf("time min (%s) exceeds default max (%s); specify an explicit max tag", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
				}
			}
			if ft.HasMax {
				parsed, err := parseTimeBound(ft.MaxRaw)
				if err != nil {
					return "", fmt.Errorf("invalid time max %q (expected RFC3339 or YYYY-MM-DD): %w", ft.MaxRaw, err)
				}
				hi = parsed
				if !ft.HasMin && hi.Before(lo) {
					return "", fmt.Errorf("time max (%s) is below default min (%s); specify an explicit min tag", hi.Format(time.RFC3339), lo.Format(time.RFC3339))
				}
			}
			if lo.After(hi) {
				return "", fmt.Errorf("time min (%s) > max (%s)", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
			}
			return fmt.Sprintf("%s.Time(%s.Unix(%d, %d).UTC(), %s.Unix(%d, %d).UTC())",
				genAlias, timeAlias, lo.Unix(), lo.Nanosecond(), timeAlias, hi.Unix(), hi.Nanosecond()), nil
		case pkgPath == "time" && objName == "Duration":
			if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on time.Duration")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			timeAlias := g.imports.add("time", "time")
			lo := -24 * time.Hour
			hi := 24 * time.Hour
			if ft.HasMin {
				d, err := time.ParseDuration(ft.MinRaw)
				if err != nil {
					return "", fmt.Errorf("invalid duration min %q: %w", ft.MinRaw, err)
				}
				lo = d
				if !ft.HasMax && lo > hi {
					return "", fmt.Errorf("duration min (%s) exceeds default max (%s); specify an explicit max tag", lo, hi)
				}
			}
			if ft.HasMax {
				d, err := time.ParseDuration(ft.MaxRaw)
				if err != nil {
					return "", fmt.Errorf("invalid duration max %q: %w", ft.MaxRaw, err)
				}
				hi = d
				if !ft.HasMin && hi < lo {
					return "", fmt.Errorf("duration max (%s) is below default min (%s); specify an explicit min tag", hi, lo)
				}
			}
			if lo > hi {
				return "", fmt.Errorf("duration min (%s) > max (%s)", lo, hi)
			}
			return fmt.Sprintf("%s.Duration(%s.Duration(%d), %s.Duration(%d))", genAlias, timeAlias, int64(lo), timeAlias, int64(hi)), nil
		case pkgPath == "database/sql" && objName == "Null" && named.TypeArgs() != nil && named.TypeArgs().Len() == 1:
			ta := named.TypeArgs().At(0)
			childSelf := selfRec.child(true, "")
			elemExpr, err := g.genExprForTypeRec(ta, ft, visiting, isStructField, childSelf)
			if err != nil {
				return "", err
			}
			if childSelf != nil && childSelf.usedSelf {
				selfRec.usedSelf = true
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return fmt.Sprintf("%s.SQLNull(0.3, %s)", genAlias, elemExpr), nil
		case pkgPath == "database/sql" && (objName == "NullString" || objName == "NullInt64" || objName == "NullInt32" ||
			objName == "NullInt16" || objName == "NullByte" || objName == "NullFloat64" || objName == "NullBool" || objName == "NullTime"):
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on sql.%s", objName)
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			sqlAlias := g.imports.add("database/sql", "sql")
			switch objName {
			case "NullString":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.StringAlphaNum(0, 16)).Map(func(n %s.Null[string]) %s.NullString { return %s.NullString{String: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullInt64":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.IntRange[int64](-1000, 1000)).Map(func(n %s.Null[int64]) %s.NullInt64 { return %s.NullInt64{Int64: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullInt32":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.IntRange[int32](-1000, 1000)).Map(func(n %s.Null[int32]) %s.NullInt32 { return %s.NullInt32{Int32: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullInt16":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.IntRange[int16](-1000, 1000)).Map(func(n %s.Null[int16]) %s.NullInt16 { return %s.NullInt16{Int16: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullByte":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.UintRange[byte](0, 255)).Map(func(n %s.Null[byte]) %s.NullByte { return %s.NullByte{Byte: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullFloat64":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.FloatRange[float64](-1000, 1000)).Map(func(n %s.Null[float64]) %s.NullFloat64 { return %s.NullFloat64{Float64: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullBool":
				return fmt.Sprintf("%s.SQLNull(0.3, %s.Bool()).Map(func(n %s.Null[bool]) %s.NullBool { return %s.NullBool{Bool: n.V, Valid: n.Valid} })",
					genAlias, genAlias, sqlAlias, sqlAlias, sqlAlias), nil
			case "NullTime":
				timeAlias := g.imports.add("time", "time")
				return fmt.Sprintf("%s.SQLNull(0.3, %s.Time(%s.Unix(0, 0).UTC(), %s.Date(2035, 1, 1, 0, 0, 0, 0, %s.UTC))).Map(func(n %s.Null[%s.Time]) %s.NullTime { return %s.NullTime{Time: n.V, Valid: n.Valid} })",
					genAlias, genAlias, timeAlias, timeAlias, timeAlias, sqlAlias, timeAlias, sqlAlias, sqlAlias), nil
			}
		case pkgPath == "encoding/json" && objName == "RawMessage":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on json.RawMessage")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".JSONRawMessage(3)", nil
		case pkgPath == "encoding/json/jsontext" && objName == "Value":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on jsontext.Value")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".JSONTextValue(3)", nil
		case pkgPath == "net/url" && objName == "URL":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on url.URL")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			urlAlias := g.imports.add("net/url", "url")
			return fmt.Sprintf("%s.ParsedURL().Map(func(u *%s.URL) %s.URL { return *u })", genAlias, urlAlias, urlAlias), nil
		case pkgPath == "net/url" && objName == "Values":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on url.Values")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".URLValues()", nil
		case pkgPath == "net/http" && objName == "Header":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on http.Header")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".HTTPHeader()", nil
		case pkgPath == "net/http" && objName == "Cookie":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on http.Cookie")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			httpAlias := g.imports.add("net/http", "http")
			return fmt.Sprintf("%s.HTTPCookie().Map(func(c *%s.Cookie) %s.Cookie { return *c })", genAlias, httpAlias, httpAlias), nil
		case pkgPath == "net/mail" && objName == "Address":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on mail.Address")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			mailAlias := g.imports.add("net/mail", "mail")
			return fmt.Sprintf("%s.MailAddress().Map(func(a *%s.Address) %s.Address { return *a })", genAlias, mailAlias, mailAlias), nil
		case pkgPath == "net" && objName == "IP":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on net.IP")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".NetIP()", nil
		case pkgPath == "net" && objName == "IPNet":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on net.IPNet")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			netAlias := g.imports.add("net", "net")
			return fmt.Sprintf("%s.NetIPNet().Map(func(n *%s.IPNet) %s.IPNet { return *n })", genAlias, netAlias, netAlias), nil
		case pkgPath == "net" && objName == "HardwareAddr":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on net.HardwareAddr")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".MACAddr()", nil
		case pkgPath == "io/fs" && objName == "FileMode":
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on fs.FileMode")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".FileMode()", nil
		}

		if pkgPath == g.srcPkg.Path() && g.siblings[objName] {
			if ft.HasAnyConstraint() {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on struct field %s", objName)
			}
			if selfRec != nil && selfRec.mutual != nil && selfRec.mutual.scc[objName] {
				if selfRec.blockReason != "" {
					return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
				}
				if !selfRec.guarded {
					return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
				}
				return selfRec.mutual.record(objName), nil
			}
			if targs := named.TypeArgs(); targs != nil && targs.Len() > 0 {
				var typeArgStrs, genArgStrs []string
				for ta := range targs.Types() {
					typeArgStrs = append(typeArgStrs, g.typeString(ta))
					var childSelf *selfRecCtx
					if selfRec != nil && selfRec.guarded {
						childSelf = selfRec.child(true, "")
					}
					ge, err := g.genExprForTypeRec(ta, FieldTag{}, visiting, isStructField, childSelf)
					if err != nil {
						return "", err
					}
					if childSelf != nil && childSelf.usedSelf {
						selfRec.usedSelf = true
					}
					genArgStrs = append(genArgStrs, ge)
				}
				return fmt.Sprintf("Default%sGens[%s](%s).Gen()", objName, strings.Join(typeArgStrs, ", "), strings.Join(genArgStrs, ", ")), nil
			}
			return fmt.Sprintf("Default%sGens().Gen()", objName), nil
		}
	}

	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	typeExpr := g.typeString(t)
	_, isDefined := unaliased.(*types.Named)

	switch u := unaliased.Underlying().(type) {
	case *types.Basic:
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		return g.genExprForBasic(unaliased, u, typeExpr, genAlias, ft)

	case *types.Pointer:
		// Recognize pointer-idiomatic Go standard library domain types directly before generic PtrOrNil.
		if elemNamed, ok := types.Unalias(u.Elem()).(*types.Named); ok && elemNamed.Obj().Pkg() != nil {
			pkgPath := elemNamed.Obj().Pkg().Path()
			objName := elemNamed.Obj().Name()
			var ptrBase string
			switch {
			case pkgPath == "math/big" && objName == "Int":
				ptrBase = ".BigInt(128)"
			case pkgPath == "math/big" && objName == "Rat":
				ptrBase = ".BigRat(64)"
			case pkgPath == "net/url" && objName == "URL":
				ptrBase = ".ParsedURL()"
			case pkgPath == "net" && objName == "IPNet":
				ptrBase = ".NetIPNet()"
			case pkgPath == "net/http" && objName == "Cookie":
				ptrBase = ".HTTPCookie()"
			case pkgPath == "net/mail" && objName == "Address":
				ptrBase = ".MailAddress()"
			case pkgPath == "time" && objName == "Location":
				ptrBase = ".TimeZone()"
			}
			if ptrBase != "" {
				if ft.HasAnyConstraint() {
					return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on %s", typeExpr)
				}
				genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
				base := genAlias + ptrBase
				if isDefined {
					underExpr := g.typeString(u)
					return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
				}
				return base, nil
			}
		}
		if ft.HasMinLen || ft.HasMaxLen {
			// Allow len tags to pass down ONLY if element is string/slice/map.
			switch types.Unalias(u.Elem()).Underlying().(type) {
			case *types.Slice, *types.Map:
			case *types.Basic:
				if types.Unalias(u.Elem()).Underlying().(*types.Basic).Kind() != types.String {
					return "", fmt.Errorf("min_len/max_len tags are not valid on %s", typeExpr)
				}
			default:
				return "", fmt.Errorf("min_len/max_len tags are not valid on %s", typeExpr)
			}
		}
		childSelf := selfRec.child(true, "")
		elemExpr, err := g.genExprForTypeRec(u.Elem(), ft, visiting, isStructField, childSelf)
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
		if ft.HasAnyConstraint() {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on fixed-length array type %s", typeExpr)
		}
		const maxAutoArrayLen = 1024
		if u.Len() > maxAutoArrayLen {
			return "", fmt.Errorf("array type %s has length %d exceeding automatic codegen limit (%d); use `homun:\"custom=<fn>\"` or `homun:\"-\"`",
				typeExpr, u.Len(), maxAutoArrayLen)
		}
		if u.Len() == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return fmt.Sprintf("%s.Const(%s{})", genAlias, typeExpr), nil
		}
		childSelf := selfRec.child(selfRec != nil && selfRec.guarded, "")
		elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelf)
		if err != nil {
			return "", err
		}
		if childSelf != nil && childSelf.usedSelf {
			selfRec.usedSelf = true
		}
		return fmt.Sprintf("%s.Custom(func(_s *%s.Source) %s { var _out %s; for _i := range _out { _out[_i] = _s.Draw(%s) }; return _out })",
			g.homunAlias, g.homunAlias, typeExpr, typeExpr, elemExpr), nil

	case *types.Slice:
		if ft.HasMin || ft.HasMax || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/regex/oneof tags are not valid on slice type %s (use min_len/max_len)", typeExpr)
		}
		minLen, maxLen := 0, 8
		if ft.HasMinLen {
			minLen = ft.MinLen
		}
		if ft.HasMaxLen {
			maxLen = ft.MaxLen
		}
		if !ft.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("min_len (%d) exceeds default max_len (%d) on %s; specify an explicit max_len tag", minLen, maxLen, typeExpr)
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
					childSelf = selfRec.child(false, fmt.Sprintf("slice min_len=%d > 0 cannot terminate at leaf depth (set min_len=0)", minLen))
				}
			}
			elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelf)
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
		if ft.HasMin || ft.HasMax || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/regex/oneof tags are not valid on map type %s (use min_len/max_len)", typeExpr)
		}
		minLen, maxLen := 0, 8
		if ft.HasMinLen {
			minLen = ft.MinLen
		}
		if ft.HasMaxLen {
			maxLen = ft.MaxLen
		}
		if !ft.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("min_len (%d) exceeds default max_len (%d) on %s; specify an explicit max_len tag", minLen, maxLen, typeExpr)
		}
		var childSelfK, childSelfV *selfRecCtx
		if selfRec != nil {
			if minLen == 0 || selfRec.guarded {
				childSelfK = selfRec.child(true, "")
				childSelfV = selfRec.child(true, "")
			} else {
				reason := fmt.Sprintf("map min_len=%d > 0 cannot terminate at leaf depth (set min_len=0)", minLen)
				childSelfK = selfRec.child(false, reason)
				childSelfV = selfRec.child(false, reason)
			}
		}
		kExpr, err := g.genExprForTypeRec(u.Key(), FieldTag{}, visiting, isStructField, childSelfK)
		if err != nil {
			return "", err
		}
		vExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelfV)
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
			return "", fmt.Errorf("unsupported type %s (use `homun:\"custom=<fn>\"`, add to -type=..., or mark `homun:\"-\"`)", typeExpr)
		}
		return "", fmt.Errorf("unsupported parameter type %s (add struct type to -type=... or use a supported basic/collection type)", typeExpr)
	}
}

func (g *generator) genExprForBasic(unaliased types.Type, b *types.Basic, typeExpr, genAlias string, ft FieldTag) (string, error) {
	isNamed := unaliased != b

	switch b.Kind() {
	case types.Bool:
		if ft.HasAnyConstraint() {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on bool type %s", typeExpr)
		}
		if isNamed {
			return fmt.Sprintf("%s.Bool().Map(func(v bool) %s { return %s(v) })", genAlias, typeExpr, typeExpr), nil
		}
		return genAlias + ".Bool()", nil

	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex {
			return "", fmt.Errorf("min_len/max_len/regex tags are not valid on signed integer type %s", typeExpr)
		}
		bitSize, typeLo, typeHi := g.signedBitBounds(b.Kind())
		if ft.HasOneOf {
			var vals []string
			for _, raw := range ft.OneOf {
				v, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(raw), "_", ""), 0, bitSize)
				if err != nil || v < typeLo || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %q (out of range [%d, %d])", typeExpr, raw, typeLo, typeHi)
				}
				vals = append(vals, strconv.FormatInt(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := defaultSignedBounds(b.Kind())
		if ft.HasMin {
			v, err := strconv.ParseInt(strings.ReplaceAll(ft.MinRaw, "_", ""), 0, bitSize)
			if err != nil || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s min %q (out of range [%d, %d])", typeExpr, ft.MinRaw, typeLo, typeHi)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseInt(strings.ReplaceAll(ft.MaxRaw, "_", ""), 0, bitSize)
			if err != nil || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s max %q (out of range [%d, %d])", typeExpr, ft.MaxRaw, typeLo, typeHi)
			}
			hi = v
			if !ft.HasMin && hi < lo {
				return "", fmt.Errorf("max (%d) is below default min (%d) on %s; specify an explicit min tag", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.IntRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex {
			return "", fmt.Errorf("min_len/max_len/regex tags are not valid on unsigned integer type %s", typeExpr)
		}
		bitSize, typeHi := g.unsignedBitBounds(b.Kind())
		if ft.HasOneOf {
			var vals []string
			for _, raw := range ft.OneOf {
				v, err := strconv.ParseUint(strings.ReplaceAll(strings.TrimSpace(raw), "_", ""), 0, bitSize)
				if err != nil || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %q (out of range [0, %d])", typeExpr, raw, typeHi)
				}
				vals = append(vals, strconv.FormatUint(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := uint64(0), defaultUnsignedMax(b.Kind())
		if ft.HasMin {
			v, err := strconv.ParseUint(strings.ReplaceAll(ft.MinRaw, "_", ""), 0, bitSize)
			if err != nil || v > typeHi {
				return "", fmt.Errorf("invalid %s min %q (out of range [0, %d])", typeExpr, ft.MinRaw, typeHi)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseUint(strings.ReplaceAll(ft.MaxRaw, "_", ""), 0, bitSize)
			if err != nil || v > typeHi {
				return "", fmt.Errorf("invalid %s max %q (out of range [0, %d])", typeExpr, ft.MaxRaw, typeHi)
			}
			hi = v
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.UintRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Float32, types.Float64:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on float type %s", typeExpr)
		}
		bitSize := 64
		if b.Kind() == types.Float32 {
			bitSize = 32
		}
		lo, hi := -1000.0, 1000.0
		if ft.HasMin {
			v, err := strconv.ParseFloat(strings.ReplaceAll(ft.MinRaw, "_", ""), bitSize)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return "", fmt.Errorf("invalid %s min %q (must be finite)", typeExpr, ft.MinRaw)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%g) exceeds default max (%g) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseFloat(strings.ReplaceAll(ft.MaxRaw, "_", ""), bitSize)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return "", fmt.Errorf("invalid %s max %q (must be finite)", typeExpr, ft.MaxRaw)
			}
			hi = v
			if !ft.HasMin && hi < lo {
				return "", fmt.Errorf("max (%g) is below default min (%g) on %s; specify an explicit min tag", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%g) > max (%g)", lo, hi)
		}
		return fmt.Sprintf("%s.FloatRange[%s](%s, %s)", genAlias, typeExpr,
			strconv.FormatFloat(lo, 'g', -1, bitSize),
			strconv.FormatFloat(hi, 'g', -1, bitSize)), nil

	case types.Complex64, types.Complex128:
		if ft.HasAnyConstraint() {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on complex type %s", typeExpr)
		}
		return fmt.Sprintf("%s.ComplexRange[%s](-1000, 1000, -1000, 1000)", genAlias, typeExpr), nil

	case types.String:
		if ft.HasMin || ft.HasMax {
			return "", fmt.Errorf("min/max tags are not valid on string type %s (use min_len/max_len, regex, or oneof)", typeExpr)
		}
		if ft.HasOneOf {
			var quoted []string
			for _, opt := range ft.OneOf {
				quoted = append(quoted, strconv.Quote(opt))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(quoted, ", ")), nil
		}
		base := genAlias + ".StringAlphaNum(0, 16)"
		if ft.HasRegex {
			base = fmt.Sprintf("%s.StringRegex(%q)", genAlias, ft.Regex)
		} else if ft.HasMinLen || ft.HasMaxLen {
			minLen := ft.MinLen
			maxLen := ft.MaxLen
			if !ft.HasMaxLen {
				if minLen > 16 {
					return "", fmt.Errorf("min_len (%d) exceeds default max_len (16) on %s; specify an explicit max_len tag", minLen, typeExpr)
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
