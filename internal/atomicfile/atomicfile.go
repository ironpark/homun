// Package atomicfile provides atomic sibling-temp-file writes with strict permissions.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteHTMLFile atomically writes pre-rendered HTML content to path with 0600 permissions.
func WriteHTMLFile(path, content string) error {
	return WriteFile(path, ".homun-timeline-*.html", content)
}

func isSystemTempDir(cleanDir string) bool {
	return cleanDir == "/tmp" || cleanDir == "/var/tmp" || cleanDir == filepath.Clean(os.TempDir())
}

// WriteFile writes content atomically to path (0600 permissions) using a sibling temp file.
// It rejects symlink target files, non-regular target files, and symlink or foreign-owned
// parent directories (allowing root-owned sticky system temp directories such as /tmp).
func WriteFile(path, tmpPattern, content string) error {
	dir := filepath.Dir(path)
	cleanDir := filepath.Clean(dir)
	sysTmp := isSystemTempDir(cleanDir)

	if !sysTmp {
		if fi, err := os.Lstat(cleanDir); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return fmt.Errorf("atomicfile: refusing to write into symlink or non-directory %s", dir)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := verifySafeDir(dir, sysTmp); err != nil {
		return err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("atomicfile: refusing to overwrite symlink or non-regular file %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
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
