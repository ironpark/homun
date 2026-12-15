package homun

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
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
	// 128-bit SHA-256 digest of (cwd, propID) prevents 32-bit hash collisions across tests.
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

// saveCachedReplay atomically writes replay to the out-of-tree local cache directory.
// Best-effort: any filesystem error (sandbox, read-only home, concurrent rename) is silently ignored.
func saveCachedReplay(path, replay string) {
	if path == "" || replay == "" {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".homun-cache-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(replay + "\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func removeCachedReplay(path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
}
