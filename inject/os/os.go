// Package os is a stdlib-shaped shim used by `homun test -inject=os` overlays to route
// filesystem operations to mounted/bound *sim.Disk instances (with transparent fallback to
// the real Go stdlib os package when unbound).
//
// Its exported type and function names intentionally match Go's standard os package so
// overlay instrumentation requires only a qualifier swap (preserving embedded field names
// such as `struct{ *os.File }` and exact line numbers).
package os

import (
	"errors"
	"io"
	"io/fs"
	stdos "os"
	"path/filepath"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/sim"
)

// File is a drop-in replacement for *os.File used by `homun test -inject=os` overlays.
// It delegates to *sim.File when routed to a simulated Disk, or to a real *os.File when unbound.
type File struct {
	rawName string
	simFile *sim.File
	osFile  *stdos.File
}

var (
	_ fs.ReadDirFile = (*File)(nil)
	_ io.ReaderAt    = (*File)(nil)
	_ io.WriterAt    = (*File)(nil)
	_ io.Seeker      = (*File)(nil)
	_ io.WriteCloser = (*File)(nil)
)

func resolve(op, rawPath string) (*sim.Disk, string, string, error) {
	hooks := injectrt.GetDiskHooks()
	if hooks == nil || hooks.ResolvePath == nil {
		return nil, "", "", nil
	}
	dAny, diskPath, prefix, err := hooks.ResolvePath(rawPath)
	if err != nil {
		return nil, "", "", &fs.PathError{Op: op, Path: rawPath, Err: err}
	}
	if dAny == nil {
		return nil, "", "", nil
	}
	return dAny.(*sim.Disk), diskPath, prefix, nil
}

func remapPathErr(err error, rawPath string) error {
	if err == nil {
		return nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Path != rawPath {
		return &fs.PathError{Op: pe.Op, Path: rawPath, Err: pe.Err}
	}
	return err
}

// Name returns the original path passed to Open/Create/OpenFile/CreateTemp.
func (f *File) Name() string {
	if f == nil {
		return ""
	}
	if f.rawName != "" {
		return f.rawName
	}
	if f.simFile != nil {
		return f.simFile.Name()
	}
	if f.osFile != nil {
		return f.osFile.Name()
	}
	return ""
}

func (f *File) Read(p []byte) (int, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		n, err := f.simFile.Read(p)
		return n, remapPathErr(err, f.rawName)
	}
	return f.osFile.Read(p)
}

func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		n, err := f.simFile.ReadAt(p, off)
		return n, remapPathErr(err, f.rawName)
	}
	return f.osFile.ReadAt(p, off)
}

func (f *File) Write(p []byte) (int, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		n, err := f.simFile.Write(p)
		return n, remapPathErr(err, f.rawName)
	}
	return f.osFile.Write(p)
}

func (f *File) WriteString(s string) (int, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		n, err := f.simFile.Write([]byte(s))
		return n, remapPathErr(err, f.rawName)
	}
	return f.osFile.WriteString(s)
}

func (f *File) WriteAt(p []byte, off int64) (int, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		n, err := f.simFile.WriteAt(p, off)
		return n, remapPathErr(err, f.rawName)
	}
	return f.osFile.WriteAt(p, off)
}

func (f *File) Seek(offset int64, whence int) (int64, error) {
	if f == nil {
		return 0, stdos.ErrInvalid
	}
	if f.simFile != nil {
		pos, err := f.simFile.Seek(offset, whence)
		return pos, remapPathErr(err, f.rawName)
	}
	return f.osFile.Seek(offset, whence)
}

func (f *File) Truncate(size int64) error {
	if f == nil {
		return stdos.ErrInvalid
	}
	if f.simFile != nil {
		return remapPathErr(f.simFile.Truncate(size), f.rawName)
	}
	return f.osFile.Truncate(size)
}

func (f *File) Sync() error {
	if f == nil {
		return stdos.ErrInvalid
	}
	if f.simFile != nil {
		return remapPathErr(f.simFile.Sync(), f.rawName)
	}
	return f.osFile.Sync()
}

func (f *File) Stat() (fs.FileInfo, error) {
	if f == nil {
		return nil, stdos.ErrInvalid
	}
	if f.simFile != nil {
		info, err := f.simFile.Stat()
		return remapRootInfoName(info, f.rawName), remapPathErr(err, f.rawName)
	}
	return f.osFile.Stat()
}

func (f *File) ReadDir(n int) ([]fs.DirEntry, error) {
	if f == nil {
		return nil, stdos.ErrInvalid
	}
	if f.simFile != nil {
		entries, err := f.simFile.ReadDir(n)
		return entries, remapPathErr(err, f.rawName)
	}
	return f.osFile.ReadDir(n)
}

func (f *File) Readdirnames(n int) ([]string, error) {
	if f == nil {
		return nil, stdos.ErrInvalid
	}
	if f.simFile != nil {
		names, err := f.simFile.Readdirnames(n)
		return names, remapPathErr(err, f.rawName)
	}
	return f.osFile.Readdirnames(n)
}

func (f *File) Chmod(mode fs.FileMode) error {
	if f == nil {
		return stdos.ErrInvalid
	}
	if f.simFile != nil {
		return remapPathErr(f.simFile.Chmod(mode), f.rawName)
	}
	return f.osFile.Chmod(mode)
}

func (f *File) Close() error {
	if f == nil {
		return stdos.ErrInvalid
	}
	if f.simFile != nil {
		return remapPathErr(f.simFile.Close(), f.rawName)
	}
	return f.osFile.Close()
}

// Open routes os.Open to the matching mounted/bound sim.Disk or falls back to stdlib os.Open.
func Open(name string) (*File, error) {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		sf, err := d.Open(diskPath)
		if err != nil {
			return nil, remapPathErr(err, name)
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := stdos.Open(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

// Create routes os.Create to the matching mounted/bound sim.Disk or falls back to stdlib os.Create.
func Create(name string) (*File, error) {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		sf, err := d.Create(diskPath)
		if err != nil {
			return nil, remapPathErr(err, name)
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := stdos.Create(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

// OpenFile routes os.OpenFile to the matching mounted/bound sim.Disk or falls back to stdlib os.OpenFile.
func OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		sf, err := d.OpenFile(diskPath, flag, perm)
		if err != nil {
			return nil, remapPathErr(err, name)
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := stdos.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

// ReadFile routes os.ReadFile to the matching mounted/bound sim.Disk or falls back to stdlib os.ReadFile.
func ReadFile(name string) ([]byte, error) {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		b, err := d.ReadFile(diskPath)
		return b, remapPathErr(err, name)
	}
	return stdos.ReadFile(name)
}

// WriteFile routes os.WriteFile to the matching mounted/bound sim.Disk or falls back to stdlib os.WriteFile.
func WriteFile(name string, data []byte, perm fs.FileMode) error {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.WriteFile(diskPath, data, perm), name)
	}
	return stdos.WriteFile(name, data, perm)
}

// Rename routes os.Rename atomically against the mount table or falls back to stdlib os.Rename.
func Rename(oldpath, newpath string) error {
	if hooks := injectrt.GetDiskHooks(); hooks != nil && hooks.ResolveRename != nil {
		dAny, oldDiskPath, newDiskPath, err := hooks.ResolveRename(oldpath, newpath)
		if err != nil {
			return err
		}
		if dAny != nil {
			err := dAny.(*sim.Disk).Rename(oldDiskPath, newDiskPath)
			if err != nil {
				if le, ok := errors.AsType[*stdos.LinkError](err); ok {
					return &stdos.LinkError{Op: le.Op, Old: oldpath, New: newpath, Err: le.Err}
				}
				return &stdos.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
			}
			return nil
		}
	}
	return stdos.Rename(oldpath, newpath)
}

// Remove routes os.Remove to the matching mounted/bound sim.Disk or falls back to stdlib os.Remove.
func Remove(name string) error {
	d, diskPath, _, err := resolve("remove", name)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.Remove(diskPath), name)
	}
	return stdos.Remove(name)
}

// RemoveAll routes os.RemoveAll to the matching mounted/bound sim.Disk or falls back to stdlib os.RemoveAll.
func RemoveAll(path string) error {
	d, diskPath, _, err := resolve("removeall", path)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.RemoveAll(diskPath), path)
	}
	return stdos.RemoveAll(path)
}

// Mkdir routes os.Mkdir to the matching mounted/bound sim.Disk or falls back to stdlib os.Mkdir.
func Mkdir(name string, perm fs.FileMode) error {
	d, diskPath, _, err := resolve("mkdir", name)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.Mkdir(diskPath, perm), name)
	}
	return stdos.Mkdir(name, perm)
}

// MkdirAll routes os.MkdirAll to the matching mounted/bound sim.Disk or falls back to stdlib os.MkdirAll.
func MkdirAll(path string, perm fs.FileMode) error {
	d, diskPath, _, err := resolve("mkdir", path)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.MkdirAll(diskPath, perm), path)
	}
	return stdos.MkdirAll(path, perm)
}

// Stat routes os.Stat to the matching mounted/bound sim.Disk or falls back to stdlib os.Stat.
// When a mounted root reports Name() == ".", it is remapped to filepath.Base(name) so idioms
// like filepath.WalkDir skipping dotfiles never accidentally skip the entire root.
func Stat(name string) (fs.FileInfo, error) {
	d, diskPath, _, err := resolve("stat", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		info, err := d.Stat(diskPath)
		return remapRootInfoName(info, name), remapPathErr(err, name)
	}
	return stdos.Stat(name)
}

// Lstat routes os.Lstat to the matching mounted/bound sim.Disk (no symlinks) or falls back to stdlib os.Lstat.
func Lstat(name string) (fs.FileInfo, error) {
	d, diskPath, _, err := resolve("lstat", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		info, err := d.Stat(diskPath)
		return remapRootInfoName(info, name), remapPathErr(err, name)
	}
	return stdos.Lstat(name)
}

type renamedFileInfo struct {
	fs.FileInfo
	name string
}

func (r renamedFileInfo) Name() string { return r.name }

func remapRootInfoName(info fs.FileInfo, rawPath string) fs.FileInfo {
	if info == nil || info.Name() != "." || rawPath == "" || rawPath == "." {
		return info
	}
	base := filepath.Base(rawPath)
	if base == "." {
		return info
	}
	return renamedFileInfo{FileInfo: info, name: base}
}

// ReadDir routes os.ReadDir to the matching mounted/bound sim.Disk or falls back to stdlib os.ReadDir.
func ReadDir(name string) ([]fs.DirEntry, error) {
	d, diskPath, _, err := resolve("readdir", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		entries, err := d.ReadDir(diskPath)
		return entries, remapPathErr(err, name)
	}
	return stdos.ReadDir(name)
}

// Chmod routes os.Chmod to the matching mounted/bound sim.Disk or falls back to stdlib os.Chmod.
func Chmod(name string, mode fs.FileMode) error {
	d, diskPath, _, err := resolve("chmod", name)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.Chmod(diskPath, mode), name)
	}
	return stdos.Chmod(name, mode)
}

func resolveTempDir(op, dir string) (*sim.Disk, string, string, error) {
	if dir != "" {
		return resolve(op, dir)
	}
	d, diskDir, mountPrefix, err := resolve(op, stdos.TempDir())
	if err != nil {
		return nil, "", "", err
	}
	if d != nil {
		if mountPrefix == "" {
			// Matched BoundDisk fallback (not a MountDisk prefix): use disk root ".".
			return d, ".", "", nil
		}
		return d, diskDir, mountPrefix, nil
	}
	return nil, "", "", nil
}

// CreateTemp routes os.CreateTemp to the matching mounted/bound sim.Disk (deterministic suffix)
// or falls back to stdlib os.CreateTemp.
func CreateTemp(dir, pattern string) (*File, error) {
	d, diskDir, mountPrefix, err := resolveTempDir("createtemp", dir)
	if err != nil {
		return nil, err
	}
	if d != nil {
		sf, err := d.CreateTemp(diskDir, pattern)
		if err != nil {
			return nil, remapTempErr(err, dir, mountPrefix, pattern)
		}
		rawName := sf.Name()
		if mountPrefix != "" {
			rawName = filepath.Join(mountPrefix, filepath.FromSlash(sf.Name()))
		} else if dir != "" {
			rawName = filepath.Join(dir, filepath.Base(sf.Name()))
		}
		return &File{rawName: rawName, simFile: sf}, nil
	}
	of, err := stdos.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

// MkdirTemp routes os.MkdirTemp to the matching mounted/bound sim.Disk (deterministic suffix)
// or falls back to stdlib os.MkdirTemp.
func MkdirTemp(dir, pattern string) (string, error) {
	d, diskDir, mountPrefix, err := resolveTempDir("mkdirtemp", dir)
	if err != nil {
		return "", err
	}
	if d != nil {
		created, err := d.MkdirTemp(diskDir, pattern)
		if err != nil {
			return "", remapTempErr(err, dir, mountPrefix, pattern)
		}
		if mountPrefix != "" {
			return filepath.Join(mountPrefix, filepath.FromSlash(created)), nil
		}
		if dir != "" {
			return filepath.Join(dir, filepath.Base(created)), nil
		}
		return created, nil
	}
	return stdos.MkdirTemp(dir, pattern)
}

func remapTempErr(err error, dir, mountPrefix, pattern string) error {
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		return err
	}
	if pattern != "" && pe.Path == pattern {
		return err
	}
	if mountPrefix != "" && pe.Path != "" {
		return &fs.PathError{Op: pe.Op, Path: filepath.Join(mountPrefix, filepath.FromSlash(pe.Path)), Err: pe.Err}
	}
	if dir != "" && pe.Path != "" && !filepath.IsAbs(pe.Path) {
		return &fs.PathError{Op: pe.Op, Path: filepath.Join(dir, filepath.Base(pe.Path)), Err: pe.Err}
	}
	return err
}
