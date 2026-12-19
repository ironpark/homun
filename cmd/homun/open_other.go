//go:build !unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func openRegularReadOnly(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) || base == "/" || filepath.VolumeName(path) == path {
		return nil, fmt.Errorf("refusing invalid file path %s", path)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(base)
}
