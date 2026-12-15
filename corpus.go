package homun

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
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

func loadCachedReplay(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", false
	}
	return s, true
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

// saveCachedReplay atomically writes replay to the out-of-tree local cache directory.
// Best-effort: any filesystem error (sandbox, read-only home, concurrent rename) is silently ignored.
func saveCachedReplay(path, replay string) {
	if path == "" || replay == "" {
		return
	}
	_ = writeFileAtomic(path, replay)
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

func resolveCorpusDir(cfg config, propID string) string {
	base := cfg.corpusDir
	if base == "" {
		base = filepath.Join("testdata", "homun")
	}
	return filepath.Join(base, sanitizePropDir(propID))
}

type corpusEntry struct {
	path   string
	replay string
}

const maxCorpusFileBytes = 4 * 1024 * 1024 // 4 MiB

// loadCorpusEntries reads all regular *.replay files in the permanent regression corpus directory
// in deterministic sorted filename order. Returns nil if the directory does not exist.
func loadCorpusEntries(dir string) ([]corpusEntry, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".replay") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)

	out := make([]corpusEntry, 0, len(names))
	var warnings []string
	for _, name := range names {
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			warnings = append(warnings, p+": "+err.Error())
			continue
		}
		if !fi.Mode().IsRegular() {
			warnings = append(warnings, p+": skipping non-regular file")
			continue
		}
		if fi.Size() > maxCorpusFileBytes {
			warnings = append(warnings, p+": exceeds 4 MiB size cap")
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			warnings = append(warnings, p+": "+err.Error())
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			warnings = append(warnings, p+": empty corpus file")
			continue
		}
		out = append(out, corpusEntry{path: p, replay: s})
	}
	return out, warnings
}

// saveCorpusEntry atomically writes a permanent regression corpus entry under testdata/homun
// ONLY when explicitly opted in via HOMUN_SAVE_CORPUS=1 or WithSaveCorpus(true) (never in CI).
func saveCorpusEntry(cfg config, propID, replay string) (string, error) {
	if !cfg.saveCorpus || isCIEnv() || replay == "" {
		return "", nil
	}
	dir := resolveCorpusDir(cfg, propID)
	sum := sha256.Sum256([]byte(replay))
	name := hex.EncodeToString(sum[:8]) + ".replay"
	path := filepath.Join(dir, name)
	if err := writeFileAtomic(path, replay); err != nil {
		return "", err
	}
	return path, nil
}
