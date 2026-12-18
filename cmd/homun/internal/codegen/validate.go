package codegen

import (
	"bytes"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

func hasGeneratedHeader(src []byte) bool {
	// Match an exact whole header line (after optional leading //go:build or // +build
	// preamble lines), never a prefix match on a modified/hand-written first line.
	rest := src
	for range 4 {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte(generatedHeader)) {
			return true
		}
		if len(trimmed) > 0 && !bytes.HasPrefix(trimmed, []byte("//go:build ")) && !bytes.HasPrefix(trimmed, []byte("// +build ")) {
			return false
		}
		if !found {
			break
		}
		rest = after
	}
	return false
}

func readRegularFileIfExists(path string) ([]byte, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, true, fmt.Errorf("refusing non-regular or symlink file %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

func parsePackageClause(src []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if err != nil || f == nil || f.Name == nil {
		return ""
	}
	return f.Name.Name
}

// validateOutputsWithTypes type-checks all proposed generated files simultaneously
// in memory via packages.Config.Overlay, requiring zero compile/type errors across
// all packages, test compilation units, and transitive dependencies before writing to disk.
func validateOutputsWithTypes(absDir string, overlays map[string][]byte, buildFlags []string) error {
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes,
		Dir:        absDir,
		BuildFlags: buildFlags,
		Tests:      true,
		Overlay:    overlays,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return fmt.Errorf("homun gen: type-check load failed: %w", err)
	}

	expected := make(map[string]string, len(overlays))
	found := make(map[string]bool, len(overlays))
	for p := range overlays {
		clean := filepath.Clean(p)
		expected[clean] = filepath.Base(clean)
	}

	var genErrs []string
	seenErr := make(map[string]bool)
	recordErr := func(pos, msg string) {
		line := fmt.Sprintf("%s: %s", pos, msg)
		if pos == "" {
			line = msg
		}
		if !seenErr[line] {
			seenErr[line] = true
			genErrs = append(genErrs, line)
		}
	}

	for _, p := range pkgs {
		for _, f := range p.CompiledGoFiles {
			cf := filepath.Clean(f)
			if _, ok := expected[cf]; ok {
				found[cf] = true
			}
		}
		for _, e := range p.Errors {
			recordErr(e.Pos, e.Msg)
		}
	}
	packages.Visit(pkgs, func(p *packages.Package) bool {
		for _, e := range p.Errors {
			recordErr(e.Pos, e.Msg)
		}
		return true
	}, nil)

	for cleanOut, base := range expected {
		if !found[cleanOut] {
			return fmt.Errorf("homun gen: generated file %s was not included in package compilation unit", base)
		}
	}
	if len(genErrs) > 0 {
		return fmt.Errorf("homun gen: generated code failed go/types validation:\n  %s", strings.Join(genErrs, "\n  "))
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".homun-gen-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
