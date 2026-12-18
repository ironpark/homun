package homun

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func isCIEnv() bool {
	v := strings.TrimSpace(os.Getenv("CI"))
	return v != "" && !strings.EqualFold(v, "false") && v != "0"
}

// resolveCachePath computes a collision-resistant 128-bit SHA-256 cache file path
// under os.UserCacheDir()/homun (or cfg.cacheDir) scoped to (cwd, propID).
// Returns "" if caching is disabled, running under CI, or cwd/cacheDir cannot be resolved.
func resolveCachePath(cfg config, propID string) string {
	if cfg.noCache || isCIEnv() || propID == "" {
		return ""
	}
	baseDir := cfg.cacheDir
	if baseDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil || dir == "" {
			return ""
		}
		baseDir = filepath.Join(dir, "homun")
	}
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(cwd + "\x00" + propID))
	key := hex.EncodeToString(sum[:16])
	return filepath.Join(baseDir, key[:2], key+".replay")
}

func loadCachedReplay(path string) (replay string, sig string, ok bool) {
	if path == "" {
		return "", "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" {
		return "", "", false
	}
	line1, rest, hasRest := strings.Cut(raw, "\n")
	replay = strings.TrimSpace(line1)
	if replay == "" {
		return "", "", false
	}
	if hasRest {
		for line := range strings.SplitSeq(rest, "\n") {
			line = strings.TrimSpace(line)
			if s, found := strings.CutPrefix(line, "sig="); found {
				s = strings.TrimSpace(s)
				if u, err := strconv.Unquote(s); err == nil {
					sig = u
				} else {
					sig = s
				}
				break
			}
		}
	}
	return replay, sig, true
}

// writeFileAtomic writes content + newline atomically using temp file + rename.
func writeFileAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".homun-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content + "\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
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

// saveCachedReplay atomically writes replay (and optional FailureSig metadata) to the
// out-of-tree local cache directory. Best-effort: filesystem errors are silently ignored.
func saveCachedReplay(path, replay, sig string) {
	if path == "" || replay == "" {
		return
	}
	content := replay
	if sig != "" {
		content = replay + "\nsig=" + strconv.Quote(sig)
	}
	_ = writeFileAtomic(path, content)
}

func removeCachedReplay(path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
}

// sanitizePropDir converts a test/property ID into a safe, collision-resistant directory
// component under testdata/homun/ by appending a short SHA-256 suffix of the raw ID.
func sanitizePropDir(propID string) string {
	var b strings.Builder
	for _, r := range propID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	prefix := b.String()
	if prefix == "" {
		prefix = "homun"
	}
	sum := sha256.Sum256([]byte(propID))
	return prefix + "_" + hex.EncodeToString(sum[:4])
}

// timelineFilename computes a safe, cross-package collision-resistant HTML filename
// by hashing (cwd, propID) so `go test ./...` with HOMUN_HTML_TIMELINE=<dir> never overwrites
// identically-named tests from different packages.
func timelineFilename(propID string) string {
	return artifactFilename(propID, ".html")
}

func traceJSONFilename(propID string) string {
	return artifactFilename(propID, ".json")
}

func artifactFilename(propID, ext string) string {
	cwd, _ := os.Getwd()
	var b strings.Builder
	for _, r := range propID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	prefix := b.String()
	if prefix == "" {
		prefix = "homun"
	}
	sum := sha256.Sum256([]byte(cwd + "\x00" + propID))
	return prefix + "_" + hex.EncodeToString(sum[:6]) + ext
}

func resolveCorpusBaseAndSubdir(cfg config, propID string) (baseDir, propSubdir string) {
	base := cfg.corpusDir
	if base == "" {
		base = filepath.Join("testdata", "homun")
	}
	return base, sanitizePropDir(propID)
}

func resolveCorpusDir(cfg config, propID string) string {
	base, sub := resolveCorpusBaseAndSubdir(cfg, propID)
	return filepath.Join(base, sub)
}

type corpusEntry struct {
	baseDir    string
	propSubdir string
	fileName   string
	path       string
	absPath    string
	replay     string
	rawBytes   []byte
	origInfo   os.FileInfo
}

const maxCorpusFileBytes = 4 * 1024 * 1024 // 4 MiB

// loadCorpusEntries reads all regular *.replay files in baseDir/propSubdir in deterministic
// sorted filename order using os.Root confinement so neither propSubdir nor any file inside
// it can escape via symlinks. Returns nil if the directory does not exist.
func loadCorpusEntries(baseDir, propSubdir string) ([]corpusEntry, []string) {
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []string{baseDir + ": " + err.Error()}
	}
	defer baseRoot.Close()

	dirInfo, err := baseRoot.Lstat(propSubdir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []string{filepath.Join(baseDir, propSubdir) + ": " + err.Error()}
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, []string{filepath.Join(baseDir, propSubdir) + ": skipping symlink or non-directory property corpus path"}
	}

	propRoot, err := baseRoot.OpenRoot(propSubdir)
	if err != nil {
		return nil, []string{filepath.Join(baseDir, propSubdir) + ": " + err.Error()}
	}
	defer propRoot.Close()

	dirFile, err := propRoot.Open(".")
	if err != nil {
		return nil, []string{filepath.Join(baseDir, propSubdir) + ": " + err.Error()}
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return nil, []string{filepath.Join(baseDir, propSubdir) + ": " + err.Error()}
	}

	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".replay") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)

	displayDir := filepath.Join(baseDir, propSubdir)
	absDir, _ := filepath.Abs(displayDir)
	out := make([]corpusEntry, 0, len(names))
	var warnings []string
	for _, name := range names {
		p := filepath.Join(displayDir, name)
		fi, err := propRoot.Lstat(name)
		if err != nil {
			warnings = append(warnings, p+": "+err.Error())
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			warnings = append(warnings, p+": skipping non-regular file")
			continue
		}
		if fi.Size() > maxCorpusFileBytes {
			warnings = append(warnings, p+": exceeds 4 MiB size cap")
			continue
		}
		b, err := propRoot.ReadFile(name)
		if err != nil {
			warnings = append(warnings, p+": "+err.Error())
			continue
		}
		if int64(len(b)) > maxCorpusFileBytes {
			warnings = append(warnings, p+": exceeds 4 MiB size cap")
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			warnings = append(warnings, p+": empty corpus file")
			continue
		}
		absP := filepath.Join(absDir, name)
		out = append(out, corpusEntry{
			baseDir:    baseDir,
			propSubdir: propSubdir,
			fileName:   name,
			path:       p,
			absPath:    absP,
			replay:     s,
			rawBytes:   b,
			origInfo:   fi,
		})
	}
	return out, warnings
}

// pruneStaleCorpusEntry safely previews or removes a single confirmed-stale corpus file
// strictly confined via os.Root to entry.baseDir/entry.propSubdir.
// It rejects symlinks at ANY path component (propSubdir or file), non-regular files,
// replaced files (os.SameFile check), or files modified since they were read.
func pruneStaleCorpusEntry(entry corpusEntry, dryRun bool, reportPath, reason string) (string, error) {
	if !dryRun && isCIEnv() {
		return "", nil
	}
	baseRoot, err := os.OpenRoot(entry.baseDir)
	if err != nil {
		return "", err
	}
	defer baseRoot.Close()

	dirInfo, err := baseRoot.Lstat(entry.propSubdir)
	if err != nil {
		return "", err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return "", errors.New("refusing to prune inside symlink or non-directory corpus path")
	}

	propRoot, err := baseRoot.OpenRoot(entry.propSubdir)
	if err != nil {
		return "", err
	}
	defer propRoot.Close()

	fi, err := propRoot.Lstat(entry.fileName)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", errors.New("refusing to prune non-regular file")
	}
	if entry.origInfo != nil && !os.SameFile(entry.origInfo, fi) {
		return "", errors.New("file identity changed during prune; skipping")
	}
	cur, err := propRoot.ReadFile(entry.fileName)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(cur, entry.rawBytes) {
		return "", errors.New("file content changed during prune; skipping")
	}

	if dryRun {
		line := fmt.Sprintf("[dry-run] prune stale %s (%s)", entry.path, reason)
		appendPruneReport(reportPath, line)
		return line, nil
	}

	if err := propRoot.Remove(entry.fileName); err != nil {
		return "", err
	}
	line := fmt.Sprintf("pruned stale %s (%s)", entry.path, reason)
	appendPruneReport(reportPath, line)
	return line, nil
}

func appendPruneReport(reportPath, line string) {
	if reportPath == "" || line == "" {
		return
	}
	f, err := os.OpenFile(reportPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, line)
	_ = f.Close()
}

// saveCorpusEntry atomically writes a permanent regression corpus entry under testdata/homun
// ONLY when explicitly opted in via HOMUN_SAVE_CORPUS=1 or WithSaveCorpus(true) (never in CI).
// All directory creation, temporary file creation, and atomic renaming are confined via os.Root
// to baseDir so a symlinked property subdirectory or target file can never escape the corpus tree.
func saveCorpusEntry(cfg config, propID, replay string) (string, error) {
	if !cfg.saveCorpus || isCIEnv() || replay == "" {
		return "", nil
	}
	baseDir, propSubdir := resolveCorpusBaseAndSubdir(cfg, propID)
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "", err
	}
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return "", err
	}
	defer baseRoot.Close()

	if dirInfo, err := baseRoot.Lstat(propSubdir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := baseRoot.Mkdir(propSubdir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	} else if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return "", errors.New("refusing to save corpus inside symlink or non-directory path")
	}

	propRoot, err := baseRoot.OpenRoot(propSubdir)
	if err != nil {
		return "", err
	}
	defer propRoot.Close()

	sum := sha256.Sum256([]byte(replay))
	name := hex.EncodeToString(sum[:8]) + ".replay"
	if fi, err := propRoot.Lstat(name); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return "", errors.New("refusing to overwrite non-regular or symlink corpus file")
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
	return filepath.Join(baseDir, propSubdir, name), nil
}
