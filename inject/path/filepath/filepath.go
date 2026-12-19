// Package filepath is a stdlib-shaped shim used by `homun test -inject=os` overlays to route
// path/filepath.WalkDir and path/filepath.Walk through github.com/ironpark/homun/inject/os so
// directory traversal sees mounted/bound *sim.Disk trees transparently.
package filepath

import (
	"io/fs"
	stdfilepath "path/filepath"

	injectos "github.com/ironpark/homun/inject/os"
)

// WalkDir walks the file tree rooted at root using inject/os.Lstat and inject/os.ReadDir,
// matching stdlib path/filepath.WalkDir ordering, OS path separators, and exact SkipDir/SkipAll rules.
func WalkDir(root string, fn fs.WalkDirFunc) error {
	info, err := injectos.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walkDir(root, fs.FileInfoToDirEntry(info), fn)
	}
	if err == stdfilepath.SkipDir || err == stdfilepath.SkipAll {
		return nil
	}
	return err
}

func walkDir(path string, d fs.DirEntry, fn fs.WalkDirFunc) error {
	if !d.IsDir() {
		return fn(path, d, nil)
	}
	if err := fn(path, d, nil); err != nil {
		if err == stdfilepath.SkipDir {
			return nil
		}
		return err
	}
	dirs, err := injectos.ReadDir(path)
	if err != nil {
		err = fn(path, d, err)
		if err != nil {
			if err == stdfilepath.SkipDir {
				return nil
			}
			return err
		}
		// Match Go stdlib: if fn returns nil after a partial ReadDir error, visit returned entries.
	}
	for _, entry := range dirs {
		child := stdfilepath.Join(path, entry.Name())
		if err := walkDir(child, entry, fn); err != nil {
			if err == stdfilepath.SkipDir {
				if !entry.IsDir() {
					return nil
				}
			} else {
				return err
			}
		}
	}
	return nil
}

// Walk walks the file tree rooted at root using inject/os.Lstat and inject/os.ReadDir,
// matching Go stdlib path/filepath.Walk ordering, single-callback ReadDir error handling,
// and exact SkipDir/SkipAll rules.
func Walk(root string, fn stdfilepath.WalkFunc) error {
	info, err := injectos.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walk(root, info, fn)
	}
	if err == stdfilepath.SkipDir || err == stdfilepath.SkipAll {
		return nil
	}
	return err
}

func walk(path string, info fs.FileInfo, fn stdfilepath.WalkFunc) error {
	if !info.IsDir() {
		return fn(path, info, nil)
	}
	// Read directory names before invoking fn so fn is called exactly once per directory
	// (matching Go stdlib path/filepath.Walk).
	entries, err := injectos.ReadDir(path)
	err1 := fn(path, info, err)
	if err != nil || err1 != nil {
		return err1
	}
	for _, entry := range entries {
		filename := stdfilepath.Join(path, entry.Name())
		fileInfo, err := injectos.Lstat(filename)
		if err != nil {
			if err := fn(filename, fileInfo, err); err != nil && err != stdfilepath.SkipDir {
				return err
			}
			continue
		}
		err = walk(filename, fileInfo, fn)
		if err != nil {
			if !fileInfo.IsDir() || err != stdfilepath.SkipDir {
				return err
			}
		}
	}
	return nil
}
