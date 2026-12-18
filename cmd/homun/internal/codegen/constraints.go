package codegen

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"time"
)

// FieldConstraint is the typed intermediate representation for per-field generator
// constraints, lowered from either legacy `homun:"..."` struct tags or programmatic
// `github.com/ironpark/homun/spec` declarations.
type FieldConstraint struct {
	Pos    token.Position // source position of the spec rule (zero in legacy tag mode)
	Ignore bool

	HasMin   bool
	MinRaw   string         // populated by tag parser (and for diagnostic display)
	MinConst constant.Value // populated by spec parser (exact go/constant value)
	HasMax   bool
	MaxRaw   string
	MaxConst constant.Value

	HasTimeMin bool
	TimeMin    time.Time
	HasTimeMax bool
	TimeMax    time.Time

	HasMinLen bool
	MinLen    int
	HasMaxLen bool
	MaxLen    int

	HasRegex bool
	Regex    string

	HasOneOf   bool
	OneOfRaw   []string         // populated by tag parser
	OneOfConst []constant.Value // populated by spec parser (ordered, lossless)

	// Custom generator function reference.
	// In legacy tag mode, CustomIdent holds the local function name.
	// In spec mode, CustomPkg/CustomPkgName/CustomIdent/CustomTypeArgTypes preserve full
	// package qualification and optional (explicit or inferred) generic type arguments.
	CustomIdent        string
	CustomPkg          string
	CustomPkgName      string
	CustomTypeArgTypes []types.Type
}

// HasAnyConstraint reports whether any value/length/pattern/oneof constraint is set.
func (fc FieldConstraint) HasAnyConstraint() bool {
	return fc.HasMin || fc.HasMax ||
		fc.HasTimeMin || fc.HasTimeMax ||
		fc.HasMinLen || fc.HasMaxLen ||
		fc.HasRegex || fc.HasOneOf
}

// fieldTagToConstraint converts a parsed legacy `homun:"..."` tag into FieldConstraint
// with identical semantics.
func fieldTagToConstraint(ft FieldTag) FieldConstraint {
	return FieldConstraint{
		Ignore:      ft.Ignore,
		HasMin:      ft.HasMin,
		MinRaw:      ft.MinRaw,
		HasMax:      ft.HasMax,
		MaxRaw:      ft.MaxRaw,
		HasMinLen:   ft.HasMinLen,
		MinLen:      ft.MinLen,
		HasMaxLen:   ft.HasMaxLen,
		MaxLen:      ft.MaxLen,
		HasRegex:    ft.HasRegex,
		Regex:       ft.Regex,
		HasOneOf:    ft.HasOneOf,
		OneOfRaw:    ft.OneOf,
		CustomIdent: ft.Custom,
	}
}

// structTarget represents one struct generator target (either from legacy `-type` flags
// or from a `spec.Struct` declaration).
type structTarget struct {
	stem           string                  // generated identifier stem (e.g. "Order", or renamed via spec.Name)
	nodeLabel      string                  // Source.Node label (canonical declared name for tape stability)
	obj            *types.TypeName         // target type object (may be an alias or named type)
	typ            types.Type              // target type (preserves alias if targeted via alias)
	constraints    map[int]FieldConstraint // field index -> effective constraint (non-nil in spec mode)
	skipUnexported bool                    // opt-in via spec.SkipUnexported() for external plain-data structs
	fromSpec       bool                    // true when discovered from homun/spec
}

// statefulTarget represents one stateful interface suite target (either from legacy
// `-stateful` flags or from a `spec.Stateful` declaration).
type statefulTarget struct {
	stem        string
	obj         *types.TypeName
	typ         types.Type
	skipMethods map[string]bool
	customArgs  map[string]bool
	bundles     []bundlePoolSpec
	fromSpec    bool
}

// effectiveFieldConstraint returns the single effective FieldConstraint for field i of tgt,
// shared by both Tarjan SCC analysis and struct emission.
func effectiveFieldConstraint(tgt *structTarget, st *types.Struct, i int) (FieldConstraint, error) {
	if tgt.fromSpec {
		if fc, ok := tgt.constraints[i]; ok {
			return fc, nil
		}
		return FieldConstraint{}, nil
	}
	rawTag, err := LookupHomunStructTag(st.Tag(i))
	if err != nil {
		return FieldConstraint{}, err
	}
	ft, err := ParseFieldTag(rawTag)
	if err != nil {
		return FieldConstraint{}, err
	}
	return fieldTagToConstraint(ft), nil
}

// hasNoCopyLock mirrors `go vet copylocks` (lockPath): it reports whether value type t
// is or contains (through struct fields or arrays) a lock value — specifically a type
// whose pointer receiver implements Lock()+Unlock() while its value receiver does not
// (covering sync.Mutex, sync.RWMutex, sync.Once, sync.WaitGroup, sync.Cond, atomic.Int64,
// protoimpl.MessageState, and custom sync.noCopy types, without false positives on
// sync.Locker interfaces, atomic.Value, or value-receiver Lock/Unlock types).
//
// Cycle tracking uses the full instantiated type string as a DFS stack guard so distinct
// generic instantiations like Box[int] and Box[sync.Mutex] are both inspected.
func hasNoCopyLock(t types.Type, stack map[string]bool) (string, bool) {
	if t == nil {
		return "", false
	}
	u := types.Unalias(t)
	if _, isIface := u.Underlying().(*types.Interface); isIface {
		return "", false
	}
	if _, isPtr := u.Underlying().(*types.Pointer); isPtr {
		return "", false
	}

	visitKey := types.TypeString(u, nil)
	if stack[visitKey] {
		return "", false
	}
	stack[visitKey] = true
	defer delete(stack, visitKey)

	if hasPtrOnlyLockUnlock(u) {
		return types.TypeString(u, nil), true
	}

	switch x := u.Underlying().(type) {
	case *types.Array:
		return hasNoCopyLock(x.Elem(), stack)
	case *types.Struct:
		for f := range x.Fields() {
			if reason, bad := hasNoCopyLock(f.Type(), stack); bad {
				return fmt.Sprintf("field %s (%s)", f.Name(), reason), true
			}
		}
	}
	return "", false
}

// hasPtrOnlyLockUnlock reports whether *t implements Lock()+Unlock() (0 params, 0 results)
// while t itself does not — matching `go vet copylocks`.
func hasPtrOnlyLockUnlock(t types.Type) bool {
	if _, isNamed := t.(*types.Named); !isNamed {
		return false
	}
	return methodSetHasLocker(types.NewMethodSet(types.NewPointer(t))) &&
		!methodSetHasLocker(types.NewMethodSet(t))
}

func methodSetHasLocker(ms *types.MethodSet) bool {
	hasLock := false
	hasUnlock := false
	for sel := range ms.Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 0 {
			continue
		}
		switch fn.Name() {
		case "Lock":
			hasLock = true
		case "Unlock":
			hasUnlock = true
		}
	}
	return hasLock && hasUnlock
}
