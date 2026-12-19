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
	rawName string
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
		return &Root{rawName: name, simRoot: sr}, nil
	}
	or, err := stdos.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Root{rawName: or.Name(), osRoot: or}, nil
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

func (r *Root) checkNil(op, name string) error {
	if r == nil || (r.simRoot == nil && r.osRoot == nil) {
		return &fs.PathError{Op: op, Path: name, Err: stdos.ErrInvalid}
	}
	return nil
}

func (r *Root) Name() string {
	if r == nil {
		return ""
	}
	if r.rawName != "" {
		return r.rawName
	}
	if r.simRoot != nil {
		return r.simRoot.Name()
	}
	if r.osRoot != nil {
		return r.osRoot.Name()
	}
	return ""
}

func (r *Root) Close() error {
	if r == nil {
		return nil
	}
	if r.simRoot != nil {
		return r.simRoot.Close()
	}
	if r.osRoot != nil {
		return r.osRoot.Close()
	}
	return nil
}

func joinRootPath(dir, name string) string {
	if dir == "" {
		return name
	}
	if stdos.IsPathSeparator(dir[len(dir)-1]) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

func (r *Root) Open(name string) (*File, error) {
	if err := r.checkNil("openat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		sf, err := r.simRoot.Open(name)
		if err != nil {
			return nil, err
		}
		return &File{rawName: joinRootPath(r.rawName, name), simFile: sf}, nil
	}
	of, err := r.osRoot.Open(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) Create(name string) (*File, error) {
	if err := r.checkNil("openat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		sf, err := r.simRoot.Create(name)
		if err != nil {
			return nil, err
		}
		return &File{rawName: joinRootPath(r.rawName, name), simFile: sf}, nil
	}
	of, err := r.osRoot.Create(name)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	if err := r.checkNil("openat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		sf, err := r.simRoot.OpenFile(name, flag, perm)
		if err != nil {
			return nil, err
		}
		return &File{rawName: joinRootPath(r.rawName, name), simFile: sf}, nil
	}
	of, err := r.osRoot.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &File{rawName: of.Name(), osFile: of}, nil
}

func (r *Root) OpenRoot(name string) (*Root, error) {
	if err := r.checkNil("openat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		sr, err := r.simRoot.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		return &Root{rawName: joinRootPath(r.rawName, name), simRoot: sr}, nil
	}
	or, err := r.osRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Root{rawName: or.Name(), osRoot: or}, nil
}

func (r *Root) ReadFile(name string) ([]byte, error) {
	if err := r.checkNil("openat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		return r.simRoot.ReadFile(name)
	}
	return r.osRoot.ReadFile(name)
}

func (r *Root) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if err := r.checkNil("openat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.WriteFile(name, data, perm)
	}
	return r.osRoot.WriteFile(name, data, perm)
}

func (r *Root) Mkdir(name string, perm fs.FileMode) error {
	if err := r.checkNil("mkdirat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.Mkdir(name, perm)
	}
	return r.osRoot.Mkdir(name, perm)
}

func (r *Root) MkdirAll(name string, perm fs.FileMode) error {
	if err := r.checkNil("mkdirat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.MkdirAll(name, perm)
	}
	return r.osRoot.MkdirAll(name, perm)
}

func (r *Root) Remove(name string) error {
	if err := r.checkNil("unlinkat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.Remove(name)
	}
	return r.osRoot.Remove(name)
}

func (r *Root) RemoveAll(name string) error {
	if err := r.checkNil("RemoveAll", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.RemoveAll(name)
	}
	return r.osRoot.RemoveAll(name)
}

func (r *Root) Rename(oldname, newname string) error {
	if err := r.checkNil("renameat", oldname); err != nil {
		return &stdos.LinkError{Op: "renameat", Old: oldname, New: newname, Err: stdos.ErrInvalid}
	}
	if r.simRoot != nil {
		return r.simRoot.Rename(oldname, newname)
	}
	return r.osRoot.Rename(oldname, newname)
}

func (r *Root) Stat(name string) (fs.FileInfo, error) {
	if err := r.checkNil("statat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		return r.simRoot.Stat(name)
	}
	return r.osRoot.Stat(name)
}

func (r *Root) Lstat(name string) (fs.FileInfo, error) {
	if err := r.checkNil("lstatat", name); err != nil {
		return nil, err
	}
	if r.simRoot != nil {
		return r.simRoot.Lstat(name)
	}
	return r.osRoot.Lstat(name)
}

func (r *Root) Chmod(name string, mode fs.FileMode) error {
	if err := r.checkNil("chmodat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		return r.simRoot.Chmod(name, mode)
	}
	return r.osRoot.Chmod(name, mode)
}

func (r *Root) FS() fs.FS {
	if r == nil || (r.simRoot == nil && r.osRoot == nil) {
		return (*sim.Root)(nil).FS()
	}
	if r.simRoot != nil {
		return r.simRoot.FS()
	}
	return r.osRoot.FS()
}

// Explicitly unsupported metadata/link methods on simulated *sim.Disk roots (delegated when host-backed).
func (r *Root) Chown(name string, uid, gid int) error {
	if err := r.checkNil("chownat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("chownat", name); err != nil {
			return err
		}
		return &fs.PathError{Op: "chownat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Chown(name, uid, gid)
}

func (r *Root) Lchown(name string, uid, gid int) error {
	if err := r.checkNil("lchownat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("lchownat", name); err != nil {
			return err
		}
		return &fs.PathError{Op: "lchownat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Lchown(name, uid, gid)
}

func (r *Root) Chtimes(name string, atime, mtime stdtime.Time) error {
	if err := r.checkNil("chtimesat", name); err != nil {
		return err
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("chtimesat", name); err != nil {
			return err
		}
		return &fs.PathError{Op: "chtimesat", Path: name, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Chtimes(name, atime, mtime)
}

func (r *Root) Link(oldname, newname string) error {
	if err := r.checkNil("link", oldname); err != nil {
		return &stdos.LinkError{Op: "link", Old: oldname, New: newname, Err: stdos.ErrInvalid}
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("link", oldname); err != nil {
			if pe, ok := errors.AsType[*fs.PathError](err); ok {
				err = pe.Err
			}
			return &stdos.LinkError{Op: "link", Old: oldname, New: newname, Err: err}
		}
		return &stdos.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Link(oldname, newname)
}

func (r *Root) Symlink(oldname, newname string) error {
	if err := r.checkNil("symlink", oldname); err != nil {
		return &stdos.LinkError{Op: "symlink", Old: oldname, New: newname, Err: stdos.ErrInvalid}
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("symlink", oldname); err != nil {
			if pe, ok := errors.AsType[*fs.PathError](err); ok {
				err = pe.Err
			}
			return &stdos.LinkError{Op: "symlink", Old: oldname, New: newname, Err: err}
		}
		return &stdos.LinkError{Op: "symlink", Old: oldname, New: newname, Err: errors.ErrUnsupported}
	}
	return r.osRoot.Symlink(oldname, newname)
}

func (r *Root) Readlink(name string) (string, error) {
	if err := r.checkNil("readlinkat", name); err != nil {
		return "", err
	}
	if r.simRoot != nil {
		if err := r.simRoot.CheckAlive("readlinkat", name); err != nil {
			return "", err
		}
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
	localized, err := filepath.Localize(name)
	if err != nil {
		return "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	return joinRootPath(string(dir), localized), nil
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
		if d.IsDead() {
			return "", &fs.PathError{Op: "readlink", Path: name, Err: sim.ErrPowerLoss}
		}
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
	var dstRoot *sim.Root
	defer func() {
		if dstRoot != nil {
			dstRoot.Close()
		}
	}()

	return fs.WalkDir(fsys, ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			switch entry.Type() {
			case fs.ModeDir:
				if err := d.MkdirAll(diskPath, 0o777); err != nil {
					return remapPathErr(err, dir)
				}
				root, err := d.OpenRoot(diskPath)
				if err != nil {
					return remapPathErr(err, dir)
				}
				dstRoot = root
				return nil
			case fs.ModeSymlink:
				if d.IsDead() {
					return &fs.PathError{Op: "CopyFS", Path: filepath.Join(dir, p), Err: sim.ErrPowerLoss}
				}
				return &fs.PathError{Op: "CopyFS", Path: filepath.Join(dir, p), Err: errors.ErrUnsupported}
			default:
				return &fs.PathError{Op: "CopyFS", Path: filepath.Join(dir, p), Err: fs.ErrInvalid}
			}
		}
		if dstRoot == nil {
			return &fs.PathError{Op: "CopyFS", Path: filepath.Join(dir, p), Err: fs.ErrInvalid}
		}
		fpath, err := filepath.Localize(p)
		if err != nil {
			return &fs.PathError{Op: "Copy", Path: filepath.Join(dir, p), Err: err}
		}
		fullDst := filepath.Join(dir, fpath)
		switch entry.Type() {
		case fs.ModeDir:
			return remapPathErr(dstRoot.MkdirAll(fpath, 0o777), fullDst)
		case fs.ModeSymlink:
			if d.IsDead() {
				return &fs.PathError{Op: "Copy", Path: fullDst, Err: sim.ErrPowerLoss}
			}
			return &fs.PathError{Op: "Copy", Path: fullDst, Err: errors.ErrUnsupported}
		case 0:
			r, err := fsys.Open(p)
			if err != nil {
				return err
			}
			defer r.Close()
			info, err := r.Stat()
			if err != nil {
				return err
			}

			mode := 0o666 | (info.Mode() & 0o111)
			w, err := dstRoot.OpenFile(fpath, stdos.O_WRONLY|stdos.O_CREATE|stdos.O_EXCL, mode)
			if err != nil {
				return remapPathErr(err, fullDst)
			}
			_, cerr := io.Copy(w, r)
			werr := w.Close()
			if cerr != nil {
				var pe *fs.PathError
				if errors.As(cerr, &pe) {
					return remapPathErr(cerr, fullDst)
				}
				return &fs.PathError{Op: "Copy", Path: fullDst, Err: cerr}
			}
			return remapPathErr(werr, fullDst)
		default:
			return &fs.PathError{Op: "CopyFS", Path: fullDst, Err: fs.ErrInvalid}
		}
	})
}
