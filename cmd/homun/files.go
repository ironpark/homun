package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// readRegularFileBounded verifies path is a regular non-symlink file, opens it safely,
// checks descriptor identity against Lstat, and reads at most maxBytes bytes.
func readRegularFileBounded(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("refusing non-regular or symlink file %s", path)
	}
	f, err := openRegularReadOnly(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return nil, nil, fmt.Errorf("refusing non-regular or changed file %s", path)
	}
	if ffi.Size() > maxBytes {
		return nil, nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return data, ffi, nil
}

// readRootFileBounded reads at most maxBytes bytes from a regular file confined inside root.
func readRootFileBounded(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular file %s", name)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", name, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", name, maxBytes)
	}
	return data, nil
}

// sanitizedHomunEnv returns os.Environ() with inherited HOMUN_* variables stripped
// (except HOMUN_MAX_DRAWS) so subprocess `go test` runs cannot be hijacked by parent env vars.
func sanitizedHomunEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") && !strings.HasPrefix(kv, "HOMUN_MAX_DRAWS=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func validatePkgPattern(cmdName, raw string) (string, error) {
	pkgPat := strings.TrimSpace(raw)
	if pkgPat == "" || strings.HasPrefix(pkgPat, "-") {
		return "", fmt.Errorf("%s: invalid -pkg pattern %q", cmdName, pkgPat)
	}
	return pkgPat, nil
}
