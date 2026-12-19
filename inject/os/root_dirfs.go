package os

import (
	"errors"
	"io"
	"io/fs"
	stdos "os"
	"path/filepath"
	stdtime "time"

	"github.com/ironpark/homun/sim"
)

// Truncate routes os.Truncate to sim.Disk.Truncate or falls back to stdlib os.Truncate.
func Truncate(name string, size int64) error {
	d, diskPath, _, err := resolve("truncate", name)
	if err != nil {
		return err
	}
	if d != nil {
		return remapPathErr(d.Truncate(diskPath, size), name)
	}
	return stdos.Truncate(name, size)
}

// SameFile reports whether fi1 and fi2 describe the same file (for both sim.Disk and host OS pairs).
func SameFile(fi1, fi2 fs.FileInfo) bool {
	if r1, ok := fi1.(renamedFileInfo); ok {
		fi1 = r1.FileInfo
	}
	if r2, ok := fi2.(renamedFileInfo); ok {
		fi2 = r2.FileInfo
	}
	if sim.SameFile(fi1, fi2) {
		return true
	}
	return stdos.SameFile(fi1, fi2)
}

// Root is a drop-in replacement for *os.Root used by `homun test -inject=os` overlays.
// Backed by an inode-pinned *sim.Root on simulated disks or a real *os.Root when unbound.
type Root struct {
	simRoot *sim.Root
	osRoot  *stdos.Root
}

// OpenRoot routes os.OpenRoot to sim.Disk.OpenRoot (inode-pinned) or falls back to stdlib os.OpenRoot.
func OpenRoot(name string) (*Root, error) {
	d, diskPath, _, err := resolve("open", name)
	if err != nil {
		return nil, err
	}
	if d != nil {
		sr, err := d.OpenRoot(diskPath)
		if err != nil {
			return nil, remapPathErr(err, name)
		}
		return &Root{simRoot: sr}, nil
	}
	or, err := stdos.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Root{osRoot: or}, nil
}

// OpenInRoot opens name inside dir using OpenRoot.
func OpenInRoot(dir, name string) (*File, error) {
	r, err := OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Open(name)
}

func (r *Root) Name() string {
	if r == nil {
		return ""
	}
	if r.simRoot != nil {
		return r.simRoot.Name()
	}
	return r.osRoot.Name()
}

func (r *Root) Close() error {
	if r == nil {
		return nil
	}
	if r.simRoot != nil {
		return r.simRoot.Close()
	}
	return r.osRoot.Close()
}

func (r *Root) Open(name string) (*File, error) {
	if r.simRoot != nil {
		sf, err := r.simRoot.Open(name)
		if err != nil {
			return nil, err
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := r.osRoot.Open(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) Create(name string) (*File, error) {
	if r.simRoot != nil {
		sf, err := r.simRoot.Create(name)
		if err != nil {
			return nil, err
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := r.osRoot.Create(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	if r.simRoot != nil {
		sf, err := r.simRoot.OpenFile(name, flag, perm)
		if err != nil {
			return nil, err
		}
		return &File{rawName: name, simFile: sf}, nil
	}
	of, err := r.osRoot.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) OpenRoot(name string) (*Root, error) {
	if r.simRoot != nil {
		sr, err := r.simRoot.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		return &Root{simRoot: sr}, nil
	}
	or, err := r.osRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Root{osRoot: or}, nil
}

func (r *Root) ReadFile(name string) ([]byte, error) {
	if r.simRoot != nil {
		return r.simRoot.ReadFile(name)
	}
	return r.osRoot.ReadFile(name)
}

func (r *Root) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if r.simRoot != nil {
		return r.simRoot.WriteFile(name, data, perm)
	}
	return r.osRoot.WriteFile(name, data, perm)
}

func (r *Root) Mkdir(name string, perm fs.FileMode) error {
	if r.simRoot != nil {
		return r.simRoot.Mkdir(name, perm)
	}
	return r.osRoot.Mkdir(name, perm)
}

func (r *Root) MkdirAll(name string, perm fs.FileMode) error {
	if r.simRoot != nil {
		return r.simRoot.MkdirAll(name, perm)
	}
	return r.osRoot.MkdirAll(name, perm)
}

func (r *Root) Remove(name string) error {
	if r.simRoot != nil {
		return r.simRoot.Remove(name)
	}
	return r.osRoot.Remove(name)
}

func (r *Root) RemoveAll(name string) error {
	if r.simRoot != nil {
		return r.simRoot.RemoveAll(name)
	}
	return r.osRoot.RemoveAll(name)
}

func (r *Root) Rename(oldname, newname string) error {
	if r.simRoot != nil {
		return r.simRoot.Rename(oldname, newname)
	}
	return r.osRoot.Rename(oldname, newname)
}

func (r *Root) Stat(name string) (fs.FileInfo, error) {
	if r.simRoot != nil {
		return r.simRoot.Stat(name)
	}
	return r.osRoot.Stat(name)
}

func (r *Root) Lstat(name string) (fs.FileInfo, error) {
	if r.simRoot != nil {
		return r.simRoot.Lstat(name)
	}
	return r.osRoot.Lstat(name)
}

func (r *Root) Chmod(name string, mode fs.FileMode) error {
	if r.simRoot != nil {
		return r.simRoot.Chmod(name, mode)
	}
	return r.osRoot.Chmod(name, mode)
}

func (r *Root) FS() fs.FS {
	if r.simRoot != nil {
		return r.simRoot.FS()
	}
	return r.osRoot.FS()
}

// Explicitly unsupported metadata/link methods on simulated *sim.Disk roots (delegated when host-backed).
func (r *Root) Chown(name string, uid, gid int) error {
	if r.simRoot != nil {
		return &fs.PathError{Op: "chownat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Chown(name, uid, gid)
}

func (r *Root) Lchown(name string, uid, gid int) error {
	if r.simRoot != nil {
		return &fs.PathError{Op: "lchownat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Lchown(name, uid, gid)
}

func (r *Root) Chtimes(name string, atime, mtime stdtime.Time) error {
	if r.simRoot != nil {
		return &fs.PathError{Op: "chtimesat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Chtimes(name, atime, mtime)
}

func (r *Root) Link(oldname, newname string) error {
	if r.simRoot != nil {
		return &stdos.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Link(oldname, newname)
}

func (r *Root) Symlink(oldname, newname string) error {
	if r.simRoot != nil {
		return &stdos.LinkError{Op: "symlink", Old: oldname, New: newname, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Symlink(oldname, newname)
}

func (r *Root) Readlink(name string) (string, error) {
	if r.simRoot != nil {
		return "", &fs.PathError{Op: "readlinkat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Readlink(name)
}

// DirFS returns an fs.FS rooted at dir that resolves dynamically per operation against
// MountDisk, NodeEnv.Disk, BoundDisk, or the host OS (matching stdlib os.DirFS semantics).
// Implements fs.FS, fs.StatFS, fs.ReadFileFS, fs.ReadDirFS, and fs.ReadLinkFS.
func DirFS(dir string) fs.FS {
	return dirFS(dir)
}

type dirFS string

var (
	_ fs.FS         = dirFS("")
	_ fs.StatFS     = dirFS("")
	_ fs.ReadFileFS = dirFS("")
	_ fs.ReadDirFS  = dirFS("")
	_ fs.ReadLinkFS = dirFS("")
)

func (dir dirFS) join(op, name string) (string, error) {
	if dir == "" {
		return "", &fs.PathError{Op: op, Path: name, Err: errors.New("os: DirFS with empty root")}
	}
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return string(dir), nil
	}
	return filepath.Join(string(dir), filepath.FromSlash(name)), nil
}

func (dir dirFS) Open(name string) (fs.File, error) {
	full, err := dir.join("open", name)
	if err != nil {
		return nil, err
	}
	f, err := Open(full)
	if err != nil {
		return nil, remapPathErr(err, name)
	}
	return f, nil
}

func (dir dirFS) Stat(name string) (fs.FileInfo, error) {
	full, err := dir.join("stat", name)
	if err != nil {
		return nil, err
	}
	info, err := Stat(full)
	if err != nil {
		return nil, remapPathErr(err, name)
	}
	return info, nil
}

func (dir dirFS) Lstat(name string) (fs.FileInfo, error) {
	full, err := dir.join("lstat", name)
	if err != nil {
		return nil, err
	}
	info, err := Lstat(full)
	if err != nil {
		return nil, remapPathErr(err, name)
	}
	return info, nil
}

func (dir dirFS) ReadLink(name string) (string, error) {
	full, err := dir.join("readlink", name)
	if err != nil {
		return "", err
	}
	d, _, _, err := resolve("readlink", full)
	if err != nil {
		return "", remapPathErr(err, name)
	}
	if d != nil {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: errors.ErrUnsupported}
	}
	rl, ok := stdos.DirFS(string(dir)).(fs.ReadLinkFS)
	if !ok {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: errors.ErrUnsupported}
	}
	return rl.ReadLink(name)
}

func (dir dirFS) ReadFile(name string) ([]byte, error) {
	full, err := dir.join("readfile", name)
	if err != nil {
		return nil, err
	}
	b, err := ReadFile(full)
	if err != nil {
		return nil, remapPathErr(err, name)
	}
	return b, nil
}

func (dir dirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	full, err := dir.join("readdir", name)
	if err != nil {
		return nil, err
	}
	entries, err := ReadDir(full)
	if err != nil {
		return nil, remapPathErr(err, name)
	}
	return entries, nil
}

// CopyFS copies fsys into dir, pinning the destination root when dir resolves to a *sim.Disk
// so callbacks or unmounts during traversal can never redirect writes to the host OS.
// Matches Go 1.27 os.CopyFS O_EXCL/fs.ErrExist semantics; returns errors.ErrUnsupported for
// symlinks on simulated disks.
func CopyFS(dir string, fsys fs.FS) error {
	d, diskPath, _, err := resolve("mkdir", dir)
	if err != nil {
		return err
	}
	if d == nil {
		return stdos.CopyFS(dir, fsys)
	}
	if err := d.MkdirAll(diskPath, 0o777); err != nil {
		return remapPathErr(err, dir)
	}
	dstRoot, err := d.OpenRoot(diskPath)
	if err != nil {
		return remapPathErr(err, dir)
	}
	defer dstRoot.Close()

	return fs.WalkDir(fsys, ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			return nil
		}
		fpath, err := filepath.Localize(p)
		if err != nil {
			return &fs.PathError{Op: "copy", Path: p, Err: err}
		}
		switch entry.Type() {
		case fs.ModeDir:
			return dstRoot.MkdirAll(fpath, 0o777)
		case fs.ModeSymlink:
			return &fs.PathError{Op: "copy", Path: p, Err: errors.ErrUnsupported}
		case 0:
			info, err := entry.Info()
			if err != nil {
				return err
			}
			r, err := fsys.Open(p)
			if err != nil {
				return err
			}
			defer r.Close()

			mode := 0o666 | (info.Mode() & 0o111)
			w, err := dstRoot.OpenFile(fpath, stdos.O_WRONLY|stdos.O_CREATE|stdos.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(w, r)
			werr := w.Close()
			if cerr != nil {
				return cerr
			}
			return werr
		default:
			return &fs.PathError{Op: "copy", Path: p, Err: fs.ErrInvalid}
		}
	})
}
