// Package atomicfile provides atomic sibling-temp-file writes with strict permissions.
package atomicfile

import (
	"os"
	"path/filepath"
)

// WriteHTMLFile atomically writes pre-rendered HTML content to path with 0600 permissions.
func WriteHTMLFile(path, content string) error {
	return WriteFile(path, ".homun-timeline-*.html", content)
}

// WriteFile writes content atomically to path (0600 permissions) using a sibling temp file.
func WriteFile(path, tmpPattern, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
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
