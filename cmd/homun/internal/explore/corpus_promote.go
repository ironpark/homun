package explore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// promoteCorpus writes final verified, primary, non-flaky v1: replay tokens into each
// main-module package's testdata/homun/<corpus_subdir>/ directory using os.Root-confined
// atomic writes that reject symlinks at every path component.
func promoteCorpus(modRoot string, pkgDirs map[string]string, findings []*Finding) []string {
	var warnings []string
	if modRoot == "" {
		return []string{"-save-corpus skipped: could not determine main module root"}
	}
	cleanModRoot, err := filepath.EvalSymlinks(modRoot)
	if err != nil {
		cleanModRoot = filepath.Clean(modRoot)
	}

	for _, f := range findings {
		if f.Kind != "failure" || !f.ValidToken || f.ReplayToken == "" {
			continue
		}
		if !f.Verified || f.Flaky || f.AlsoFound {
			continue
		}
		if f.DuplicatePropID {
			warnings = append(warnings, fmt.Sprintf("-save-corpus skipped %s (%s): duplicate explicit WithPropID", f.PropID, f.Package))
			continue
		}
		if f.CustomCorpusDir {
			warnings = append(warnings, fmt.Sprintf("-save-corpus skipped %s (%s): property uses custom WithCorpusDir", f.PropID, f.Package))
			continue
		}
		if !isSafeCorpusSubdir(f.CorpusSubdir) {
			warnings = append(warnings, fmt.Sprintf("-save-corpus skipped %s (%s): unsafe corpus_subdir %q", f.PropID, f.Package, f.CorpusSubdir))
			continue
		}
		pkgDir, ok := pkgDirs[f.Package]
		if !ok || pkgDir == "" {
			continue
		}
		cleanPkgDir, err := filepath.EvalSymlinks(pkgDir)
		if err != nil {
			cleanPkgDir = filepath.Clean(pkgDir)
		}
		if !isWithinDir(cleanModRoot, cleanPkgDir) {
			warnings = append(warnings, fmt.Sprintf("-save-corpus skipped %s (%s): package lies outside main module root", f.PropID, f.Package))
			continue
		}

		savedRel, err := saveCorpusEntryConfined(cleanPkgDir, f.CorpusSubdir, f.ReplayToken)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("-save-corpus failed for %s (%s): %v", f.PropID, f.Package, err))
			continue
		}
		f.CorpusSavedFile = savedRel
	}
	return warnings
}

func saveCorpusEntryConfined(pkgDir, corpusSubdir, replay string) (string, error) {
	pkgRoot, err := os.OpenRoot(pkgDir)
	if err != nil {
		return "", err
	}
	defer pkgRoot.Close()

	tdRoot, err := ensureSubdirRoot(pkgRoot, "testdata")
	if err != nil {
		return "", err
	}
	defer tdRoot.Close()

	homunRoot, err := ensureSubdirRoot(tdRoot, "homun")
	if err != nil {
		return "", err
	}
	defer homunRoot.Close()

	propRoot, err := ensureSubdirRoot(homunRoot, corpusSubdir)
	if err != nil {
		return "", err
	}
	defer propRoot.Close()

	sum := sha256.Sum256([]byte(replay))
	name := hex.EncodeToString(sum[:8]) + ".replay"
	if fi, err := propRoot.Lstat(name); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return "", fmt.Errorf("refusing to overwrite non-regular or symlink corpus file %s", name)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	tmpName := ".homun-tmp-" + hex.EncodeToString(rnd[:])
	f, err := propRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(replay + "\n"); err != nil {
		_ = f.Close()
		_ = propRoot.Remove(tmpName)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = propRoot.Remove(tmpName)
		return "", err
	}
	if err := propRoot.Rename(tmpName, name); err != nil {
		_ = propRoot.Remove(tmpName)
		return "", err
	}
	return filepath.ToSlash(filepath.Join("testdata", "homun", corpusSubdir, name)), nil
}

func ensureSubdirRoot(parent *os.Root, name string) (*os.Root, error) {
	fi, err := parent.Lstat(name)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if mkErr := parent.Mkdir(name, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		fi, err = parent.Lstat(name)
		if err != nil {
			return nil, err
		}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, fmt.Errorf("refusing symlink or non-directory component %q", name)
	}
	return parent.OpenRoot(name)
}

func isSafeCorpusSubdir(s string) bool {
	if !isSafeBasename(s) || len(s) > 80 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
