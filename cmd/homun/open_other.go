//go:build !unix

package main

import (
	"fmt"
	"io"
	"os"
)

// readRegularFileBounded verifies path is a regular non-symlink file and reads at most
// maxBytes bytes from the open descriptor.
func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular or symlink file %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return nil, fmt.Errorf("refusing non-regular or changed file %s", path)
	}
	if ffi.Size() > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return data, nil
}
