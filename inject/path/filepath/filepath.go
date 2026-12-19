// Package filepath is a stdlib-shaped shim used by `homun test -inject=os` overlays to route
// path/filepath.WalkDir and path/filepath.Walk through github.com/ironpark/homun/inject/os so
// directory traversal sees mounted/bound *sim.Disk trees transparently.
package filepath

import (
	"errors"
	"io/fs"
	stdfilepath "path/filepath"

	injectos "github.com/ironpark/homun/inject/os"
)

// WalkDir walks the file tree rooted at root using inject/os.Lstat and inject/os.ReadDir,
// matching stdlib path/filepath.WalkDir ordering, OS path separators, and SkipDir/SkipAll rules.
func WalkDir(root string, fn fs.WalkDirFunc) error {
	info, err := injectos.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walkDir(root, fs.FileInfoToDirEntry(info), fn)
	}
	if errors.Is(err, stdfilepath.SkipDir) || errors.Is(err, stdfilepath.SkipAll) {
		return nil
	}
	return err
}

func walkDir(path string, d fs.DirEntry, fn fs.WalkDirFunc) error {
	if !d.IsDir() {
		return fn(path, d, nil)
	}
	if err := fn(path, d, nil); err != nil {
		if errors.Is(err, stdfilepath.SkipDir) {
			return nil
		}
		return err
	}
	dirs, err := injectos.ReadDir(path)
	if err != nil {
		err = fn(path, d, err)
		if err != nil {
			if errors.Is(err, stdfilepath.SkipDir) {
				return nil
			}
			return err
		}
		return nil
	}
	for _, entry := range dirs {
		child := stdfilepath.Join(path, entry.Name())
		if err := walkDir(child, entry, fn); err != nil {
			if errors.Is(err, stdfilepath.SkipDir) {
				if !entry.IsDir() {
					return nil
				}
				continue
			}
			return err
		}
	}
	return nil
}

// Walk walks the file tree rooted at root using inject/os.Lstat and inject/os.ReadDir,
// matching stdlib path/filepath.Walk ordering and SkipDir/SkipAll rules.
func Walk(root string, fn stdfilepath.WalkFunc) error {
	info, err := injectos.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walk(root, info, fn)
	}
	if errors.Is(err, stdfilepath.SkipDir) || errors.Is(err, stdfilepath.SkipAll) {
		return nil
	}
	return err
}

func walk(path string, info fs.FileInfo, fn stdfilepath.WalkFunc) error {
	if !info.IsDir() {
		return fn(path, info, nil)
	}
	if err := fn(path, info, nil); err != nil {
		if errors.Is(err, stdfilepath.SkipDir) {
			return nil
		}
		return err
	}
	entries, err := injectos.ReadDir(path)
	if err != nil {
		return fn(path, info, err)
	}
	for _, entry := range entries {
		filename := stdfilepath.Join(path, entry.Name())
		fileInfo, err := injectos.Lstat(filename)
		if err != nil {
			if err := fn(filename, fileInfo, err); err != nil && !errors.Is(err, stdfilepath.SkipDir) {
				return err
			}
			continue
		}
		err = walk(filename, fileInfo, fn)
		if err != nil {
			if !fileInfo.IsDir() || !errors.Is(err, stdfilepath.SkipDir) {
				return err
			}
		}
	}
	return nil
}
