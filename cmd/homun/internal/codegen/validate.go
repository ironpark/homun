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

func hasLegacyGeneratedHeader(src []byte) bool {
	return hasHeaderLine(src, generatedHeader)
}

func hasGeneratedHeader(src []byte) bool {
	return hasHeaderLine(src, generatedHeader) || hasHeaderLine(src, specGeneratedHeader)
}

func hasSpecGeneratedHeader(src []byte) bool {
	return hasHeaderLine(src, specGeneratedHeader)
}

func hasHeaderLine(src []byte, header string) bool {
	// Only match an exact whole header line (after optional leading //go:build or // +build
	// preamble lines), never a prefix match on a modified/hand-written first line.
	rest := src
	for range 4 {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte(header)) {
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

func sameDirPath(a, b string) bool {
	if a == b {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(fa, fb)
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return ra == rb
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

// validateGeneratedWithTypes type-checks the freshly generated file in memory against
// the target package (including its *_test.go files) before writing anything to disk.
func validateGeneratedWithTypes(absDir, absOutPath string, formatted []byte, buildFlags []string, customFns map[string]bool, strictCustom bool) error {
	return validateOutputsWithTypes(absDir, map[string][]byte{absOutPath: formatted}, buildFlags, customFns, strictCustom, false)
}

// validateOutputsWithTypes type-checks one or more freshly generated files simultaneously
// in memory via packages.Config.Overlay. When checkAllPackageErrors is true (spec mode),
// any remaining compile/type error in the affected compilation units (including ordinary
// test files and spec declarations) fails validation.
func validateOutputsWithTypes(absDir string, overlays map[string][]byte, buildFlags []string, customFns map[string]bool, strictCustom, checkAllPackageErrors bool) error {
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
		containsAny := false
		for _, f := range p.CompiledGoFiles {
			cf := filepath.Clean(f)
			if _, ok := expected[cf]; ok {
				containsAny = true
				found[cf] = true
			}
		}
		if !checkAllPackageErrors && !containsAny {
			continue
		}
		for _, e := range p.Errors {
			belongsToGenerated := false
			for cleanOut, base := range expected {
				if errorBelongsToFile(e.Pos, cleanOut, base) {
					belongsToGenerated = true
					break
				}
			}
			if !checkAllPackageErrors && !belongsToGenerated {
				continue
			}
			// Allow undefined custom=<fn> in legacy scaffolding mode before the user writes their
			// test helper, except in strict `-check` or spec mode where the package must compile cleanly.
			if !strictCustom && !checkAllPackageErrors && isUnwrittenCustomFnError(e.Msg, customFns) {
				continue
			}
			recordErr(e.Pos, e.Msg)
		}
	}
	if checkAllPackageErrors {
		// Also check transitive imported dependencies so a broken production dependency
		// cannot slip past Pass 2.
		packages.Visit(pkgs, func(p *packages.Package) bool {
			for _, e := range p.Errors {
				recordErr(e.Pos, e.Msg)
			}
			return true
		}, nil)
	}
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

func errorBelongsToFile(pos, cleanAbsPath, base string) bool {
	if pos == "" {
		return false
	}
	// Format is usually "/abs/path/file.go:line:col" or "file.go:line:col".
	filePart := pos
	if idx := strings.IndexByte(pos, ':'); idx > 0 {
		// On Windows drive letters like C:\..., check after index 1.
		if idx == 1 && len(pos) > 2 && (pos[2] == '\\' || pos[2] == '/') {
			if next := strings.IndexByte(pos[2:], ':'); next >= 0 {
				filePart = pos[:2+next]
			}
		} else {
			filePart = pos[:idx]
		}
	}
	cleanPos := filepath.Clean(filePart)
	return cleanPos == cleanAbsPath || cleanPos == base
}

func isUnwrittenCustomFnError(msg string, customFns map[string]bool) bool {
	if len(customFns) == 0 {
		return false
	}
	const prefix = "undefined: "
	if !strings.HasPrefix(msg, prefix) {
		return false
	}
	ident := strings.TrimSpace(strings.TrimPrefix(msg, prefix))
	return customFns[ident]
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
