package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
)

func (g *generator) typeString(t types.Type) string {
	return types.TypeString(t, func(other *types.Package) string {
		if other == nil {
			return ""
		}
		if g.samePkg && other.Path() == g.srcPkg.Path() {
			return ""
		}
		return g.imports.add(other.Path(), other.Name())
	})
}

// formatTypeForError formats t for diagnostic error messages without mutating g.imports.
func (g *generator) formatTypeForError(t types.Type) string {
	return types.TypeString(t, types.RelativeTo(g.srcPkg))
}

type importSpec struct {
	alias   string
	pkgName string
	path    string
}

type importSet struct {
	reserved map[string]bool
	byPath   map[string]string
	byAlias  map[string]string
	pkgNames map[string]string
}

func newImportSet(reserved map[string]bool) *importSet {
	return &importSet{
		reserved: reserved,
		byPath:   make(map[string]string),
		byAlias:  make(map[string]string),
		pkgNames: make(map[string]string),
	}
}

func (is *importSet) add(pkgPath, preferredName string) string {
	if alias, ok := is.byPath[pkgPath]; ok {
		return alias
	}
	name := preferredName
	if name == "" {
		name = filepath.Base(pkgPath)
	}
	alias := name
	for i := 2; ; i++ {
		existingPath, taken := is.byAlias[alias]
		if (!taken || existingPath == pkgPath) && !is.reserved[alias] {
			break
		}
		alias = fmt.Sprintf("%s%d", name, i)
	}
	is.byPath[pkgPath] = alias
	is.byAlias[alias] = pkgPath
	is.pkgNames[pkgPath] = name
	return alias
}

func (is *importSet) write(b *bytes.Buffer) {
	if len(is.byPath) == 0 {
		return
	}
	var stdlib, ext []importSpec
	for p, alias := range is.byPath {
		spec := importSpec{alias: alias, pkgName: is.pkgNames[p], path: p}
		if !strings.Contains(p, ".") {
			stdlib = append(stdlib, spec)
		} else {
			ext = append(ext, spec)
		}
	}
	sortSpecs := func(s []importSpec) {
		slices.SortFunc(s, func(a, b importSpec) int {
			return strings.Compare(a.path, b.path)
		})
	}
	sortSpecs(stdlib)
	sortSpecs(ext)

	b.WriteString("import (\n")
	writeGroup := func(specs []importSpec) {
		for _, sp := range specs {
			// Compare alias against actual declared package name (not just filepath.Base(path))
			// so packages whose directory name differs from package name (e.g. b/foo2 declaring
			// `package foo` imported under alias `foo2`) still emit an explicit alias.
			if sp.alias != sp.pkgName {
				fmt.Fprintf(b, "\t%s %q\n", sp.alias, sp.path)
			} else {
				fmt.Fprintf(b, "\t%q\n", sp.path)
			}
		}
	}
	writeGroup(stdlib)
	if len(stdlib) > 0 && len(ext) > 0 {
		b.WriteByte('\n')
	}
	writeGroup(ext)
	b.WriteString(")\n\n")
}
