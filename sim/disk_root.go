package sim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

var (
	errEmptyPath      = errors.New("empty path")
	errPathEscapes    = errors.New("path escapes from parent")
	errOpenRootNotDir = errors.New("not a directory")
	errNotDirectory   = syscall.ENOTDIR
)

// Truncate changes the size of the named file directly under Disk.mu without opening a
// handle or modifying file offsets.
func (d *Disk) Truncate(name string, size int64) error {
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: name, Err: fs.ErrInvalid}
	}
	trailingSlash := strings.HasSuffix(filepath.ToSlash(name), "/")
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return &fs.PathError{Op: "truncate", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("truncate", name); err != nil {
		return err
	}
	_, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return &fs.PathError{Op: "truncate", Path: name, Err: err}
	}
	if in.isDir {
		return &fs.PathError{Op: "truncate", Path: name, Err: fs.ErrInvalid}
	}
	if trailingSlash {
		return &fs.PathError{Op: "truncate", Path: name, Err: errNotDirectory}
	}
	if err := d.checkArmedPowerLossLocked("truncate", name); err != nil {
		return err
	}
	d.truncateInodeLocked(in, size, cleaned)
	return nil
}

// Root confines file operations to a single directory inode on a *sim.Disk, matching Go 1.27's
// os.Root semantics:
//   - Pinned to the directory's inode ID and disk BootGen (rename/recreate does not retarget).
//   - Resolves paths component-by-component (missing/../x fails with ENOENT; file/ fails with ENOTDIR).
//   - Rejects absolute paths and escaping ".." traversals.
//   - Close is idempotent and leaves previously opened *File handles valid.
type Root struct {
	mu      sync.Mutex
	closed  bool
	disk    *Disk
	inodeID uint64
	bootGen uint64
	name    string
}

// OpenRoot opens the named directory on d and returns an inode-pinned *Root handle.
func (d *Disk) OpenRoot(name string) (*Root, error) {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("open", name); err != nil {
		return nil, err
	}
	id, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	if !in.isDir {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errOpenRootNotDir}
	}
	d.openCount[id]++
	return &Root{
		disk:    d,
		inodeID: id,
		bootGen: d.bootGen,
		name:    name,
	}, nil
}

// Name returns the name passed to OpenRoot.
func (r *Root) Name() string {
	if r == nil {
		return ""
	}
	return r.name
}

// Close releases the root directory reference. Subsequent calls return nil; already-opened
// *File handles remain valid.
func (r *Root) Close() error {
	if r == nil || r.disk == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	d := r.disk
	ino := r.inodeID
	bg := r.bootGen
	r.mu.Unlock()

	d.mu.Lock()
	if d.bootGen == bg {
		if n := d.openCount[ino]; n <= 1 {
			delete(d.openCount, ino)
		} else {
			d.openCount[ino] = n - 1
		}
		d.gcVolatileIfUnlinkedLocked(ino)
	}
	d.mu.Unlock()
	return nil
}

func checkNilRoot(r *Root, op, rawPath string) error {
	if r == nil || r.disk == nil {
		return &fs.PathError{Op: op, Path: rawPath, Err: os.ErrInvalid}
	}
	return nil
}

func (r *Root) checkRootLocked(op, rawPath string) (*diskInode, error) {
	if r.closed {
		return nil, &fs.PathError{Op: op, Path: rawPath, Err: fs.ErrClosed}
	}
	if err := r.disk.checkAliveLocked(op, rawPath); err != nil {
		return nil, err
	}
	if r.disk.bootGen != r.bootGen {
		return nil, &fs.PathError{Op: op, Path: rawPath, Err: ErrFileClosed}
	}
	in := r.disk.volatile.inodes[r.inodeID]
	if in == nil || !in.isDir {
		return nil, &fs.PathError{Op: op, Path: rawPath, Err: fs.ErrNotExist}
	}
	return in, nil
}

// splitLocalRootComponents validates rawName without collapsing "missing/../x" and returns
// individual path components plus whether rawName carried a trailing slash or trailing ".".
func splitLocalRootComponents(op, rawName string) (parts []string, trailingSlash bool, trailingDot bool, err error) {
	if rawName == "" {
		return nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errEmptyPath}
	}
	if strings.ContainsRune(rawName, 0) {
		return nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: fs.ErrInvalid}
	}
	if filepath.VolumeName(rawName) != "" {
		return nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errPathEscapes}
	}
	slash := filepath.ToSlash(rawName)
	if strings.HasPrefix(slash, "/") || filepath.IsAbs(rawName) {
		return nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errPathEscapes}
	}
	trailingSlash = strings.HasSuffix(slash, "/")
	lastNonEmpty := ""
	depth := 0
	for _, seg := range strings.Split(slash, "/") {
		if seg == "" {
			continue
		}
		lastNonEmpty = seg
		if seg == "." {
			continue
		}
		if seg == ".." {
			depth--
			if depth < 0 {
				return nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errPathEscapes}
			}
			parts = append(parts, seg)
			continue
		}
		depth++
		parts = append(parts, seg)
	}
	trailingDot = lastNonEmpty == "."
	return parts, trailingSlash, trailingDot, nil
}

// resolveWalkLocked walks components step-by-step from rootIn using a stack so "missing/../x"
// properly returns ENOENT and "file/" or "file/." returns ENOTDIR.
func (r *Root) resolveWalkLocked(op, rawName string, rootIn *diskInode) (targetID uint64, targetIn *diskInode, parentID uint64, parentIn *diskInode, base string, err error) {
	parts, trailingSlash, trailingDot, err := splitLocalRootComponents(op, rawName)
	if err != nil {
		return 0, nil, 0, nil, "", err
	}
	type frame struct {
		id uint64
		in *diskInode
	}
	stack := []frame{{id: r.inodeID, in: rootIn}}
	for _, seg := range parts {
		cur := stack[len(stack)-1]
		if !cur.in.isDir {
			return 0, nil, 0, nil, "", &fs.PathError{Op: op, Path: rawName, Err: errNotDirectory}
		}
		if seg == ".." {
			if len(stack) <= 1 {
				return 0, nil, 0, nil, "", &fs.PathError{Op: op, Path: rawName, Err: errPathEscapes}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		cid, ok := cur.in.entries[seg]
		if !ok {
			return 0, nil, 0, nil, "", &fs.PathError{Op: op, Path: rawName, Err: fs.ErrNotExist}
		}
		cin := r.disk.volatile.inodes[cid]
		if cin == nil {
			return 0, nil, 0, nil, "", &fs.PathError{Op: op, Path: rawName, Err: fs.ErrNotExist}
		}
		stack = append(stack, frame{id: cid, in: cin})
		parentID, parentIn, base = cur.id, cur.in, seg
	}
	top := stack[len(stack)-1]
	if (trailingSlash || trailingDot) && !top.in.isDir {
		return 0, nil, 0, nil, "", &fs.PathError{Op: op, Path: rawName, Err: errNotDirectory}
	}
	if len(stack) == 1 {
		return top.id, top.in, 0, nil, ".", nil
	}
	return top.id, top.in, parentID, parentIn, base, nil
}

// resolveForCreateLocked walks all components except the final entry name.
func (r *Root) resolveForCreateLocked(op, rawName string, rootIn *diskInode) (parentID uint64, parentIn *diskInode, base string, existingID uint64, existingIn *diskInode, trailingSlash bool, trailingDot bool, err error) {
	parts, trailing, dot, err := splitLocalRootComponents(op, rawName)
	if err != nil {
		return 0, nil, "", 0, nil, false, false, err
	}
	if len(parts) == 0 {
		return 0, nil, "", r.inodeID, rootIn, trailing, dot, nil
	}
	last := parts[len(parts)-1]
	if last == ".." {
		tid, tin, _, _, _, werr := r.resolveWalkLocked(op, rawName, rootIn)
		return 0, nil, "", tid, tin, trailing, dot, werr
	}
	type frame struct {
		id uint64
		in *diskInode
	}
	stack := []frame{{id: r.inodeID, in: rootIn}}
	for _, seg := range parts[:len(parts)-1] {
		cur := stack[len(stack)-1]
		if !cur.in.isDir {
			return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errNotDirectory}
		}
		if seg == ".." {
			if len(stack) <= 1 {
				return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errPathEscapes}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		cid, ok := cur.in.entries[seg]
		if !ok {
			return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: fs.ErrNotExist}
		}
		cin := r.disk.volatile.inodes[cid]
		if cin == nil {
			return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: fs.ErrNotExist}
		}
		stack = append(stack, frame{id: cid, in: cin})
	}
	par := stack[len(stack)-1]
	if !par.in.isDir {
		return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errNotDirectory}
	}
	if cid, ok := par.in.entries[last]; ok {
		cin := r.disk.volatile.inodes[cid]
		if cin != nil {
			if (trailing || dot) && !cin.isDir {
				return 0, nil, "", 0, nil, false, false, &fs.PathError{Op: op, Path: rawName, Err: errNotDirectory}
			}
			return par.id, par.in, last, cid, cin, trailing, dot, nil
		}
	}
	return par.id, par.in, last, 0, nil, trailing, dot, nil
}

// Open opens the named file or directory inside r for reading.
func (r *Root) Open(name string) (*File, error) {
	return r.OpenFile(name, os.O_RDONLY, 0)
}

// Create creates or truncates the named file inside r for reading and writing.
func (r *Root) Create(name string) (*File, error) {
	return r.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

// OpenFile opens or creates a file inside r with standard os.O_* flags.
func (r *Root) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	if flag&^supportedOpenFlags != 0 {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	access := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	if access == (os.O_WRONLY | os.O_RDWR) {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	if perm > fs.ModePerm {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}

	canRead := access == os.O_RDONLY || access == os.O_RDWR
	canWrite := access == os.O_WRONLY || access == os.O_RDWR
	wantsMutate := canWrite || (flag&(os.O_CREATE|os.O_TRUNC)) != 0

	if err := checkNilRoot(r, "openat", name); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("openat", name)
	if err != nil {
		return nil, err
	}
	if wantsMutate && d.readOnly {
		d.stats.InjectedErrors++
		return nil, &fs.PathError{Op: "openat", Path: name, Err: ErrReadOnly}
	}
	parentID, parentIn, base, existingID, existingIn, trailing, dot, err := r.resolveForCreateLocked("openat", name, rootIn)
	if err != nil {
		return nil, err
	}
	if existingID != 0 {
		if flag&(os.O_CREATE|os.O_EXCL) == (os.O_CREATE | os.O_EXCL) {
			return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrExist}
		}
		if existingIn.isDir {
			if canWrite || flag&os.O_TRUNC != 0 {
				return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
			}
			d.openCount[existingID]++
			return &File{
				disk:    d,
				inodeID: existingID,
				path:    name,
				bootGen: d.bootGen,
				isDir:   true,
				canRead: true,
			}, nil
		}
		if flag&os.O_TRUNC != 0 {
			if err := d.checkArmedPowerLossLocked("openat", name); err != nil {
				return nil, err
			}
			d.truncateInodeLocked(existingIn, 0, name)
		}
		d.openCount[existingID]++
		return &File{
			disk:     d,
			inodeID:  existingID,
			path:     name,
			bootGen:  d.bootGen,
			canRead:  canRead,
			canWrite: canWrite,
			append:   flag&os.O_APPEND != 0,
		}, nil
	}
	if flag&os.O_CREATE == 0 {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrNotExist}
	}
	if dot {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrNotExist}
	}
	if trailing {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
		d.stats.InjectedErrors++
		return nil, &fs.PathError{Op: "openat", Path: name, Err: ErrNoSpace}
	}
	if err := d.checkArmedPowerLossLocked("openat", name); err != nil {
		return nil, err
	}
	mode := perm.Perm()
	if mode == 0 {
		mode = 0o644
	}
	seq := d.nextSeqLocked()
	newID := d.nextInodeID
	d.nextInodeID++
	d.volatile.inodes[newID] = &diskInode{
		id:      newID,
		mode:    mode,
		modSeq:  seq,
		modeSeq: seq,
	}
	if parentIn.entries == nil {
		parentIn.entries = make(map[string]uint64)
	}
	parentIn.entries[base] = newID
	parentIn.modSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:        seq,
		kind:       jCreate,
		parentID:   parentID,
		name:       base,
		targetID:   newID,
		targetMode: mode,
	})
	d.recordTraceLocked(DiskEventCreate, name, fmt.Sprintf("ino=%d", newID))
	d.openCount[newID]++
	return &File{
		disk:     d,
		inodeID:  newID,
		path:     name,
		bootGen:  d.bootGen,
		canRead:  canRead,
		canWrite: canWrite,
		append:   flag&os.O_APPEND != 0,
	}, nil
}

// OpenRoot opens a nested subdirectory inside r and returns an independent inode-pinned *Root.
func (r *Root) OpenRoot(name string) (*Root, error) {
	if err := checkNilRoot(r, "openat", name); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("openat", name)
	if err != nil {
		return nil, err
	}
	tid, tin, _, _, _, err := r.resolveWalkLocked("openat", name, rootIn)
	if err != nil {
		return nil, err
	}
	if !tin.isDir {
		return nil, &fs.PathError{Op: "openat", Path: name, Err: errOpenRootNotDir}
	}
	d.openCount[tid]++
	return &Root{
		disk:    d,
		inodeID: tid,
		bootGen: d.bootGen,
		name:    filepath.Join(r.name, name),
	}, nil
}

// Stat returns FileInfo for the named file or directory inside r.
func (r *Root) Stat(name string) (fs.FileInfo, error) {
	if err := checkNilRoot(r, "statat", name); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("statat", name)
	if err != nil {
		return nil, err
	}
	tid, tin, _, _, base, err := r.resolveWalkLocked("statat", name, rootIn)
	if err != nil {
		return nil, err
	}
	return diskFileInfo{
		diskID:  d.diskID,
		inodeID: tid,
		name:    base,
		size:    tin.size,
		mode:    tin.mode,
		modSeq:  tin.modSeq,
		isDir:   tin.isDir,
	}, nil
}

// Lstat matches Stat on sim.Disk (no symlinks).
func (r *Root) Lstat(name string) (fs.FileInfo, error) {
	return r.Stat(name)
}

// ReadFile reads the entire named file inside r.
func (r *Root) ReadFile(name string) ([]byte, error) {
	f, err := r.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if f.isDir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	return io.ReadAll(f)
}

// WriteFile writes data to the named file inside r, creating it if necessary.
func (r *Root) WriteFile(name string, data []byte, perm fs.FileMode) error {
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// Mkdir creates a directory inside r.
func (r *Root) Mkdir(name string, perm fs.FileMode) error {
	if err := checkNilRoot(r, "mkdirat", name); err != nil {
		return err
	}
	if perm > fs.ModePerm {
		return &fs.PathError{Op: "mkdirat", Path: name, Err: fs.ErrInvalid}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("mkdirat", name)
	if err != nil {
		return err
	}
	if err := d.checkWritableLocked("mkdirat", name); err != nil {
		return err
	}
	parentID, parentIn, base, existingID, _, _, dot, err := r.resolveForCreateLocked("mkdirat", name, rootIn)
	if err != nil {
		return err
	}
	if existingID != 0 || dot {
		return &fs.PathError{Op: "mkdirat", Path: name, Err: fs.ErrExist}
	}
	if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
		d.stats.InjectedErrors++
		return &fs.PathError{Op: "mkdirat", Path: name, Err: ErrNoSpace}
	}
	if err := d.checkArmedPowerLossLocked("mkdirat", name); err != nil {
		return err
	}
	d.mkdirOneLocked(parentID, parentIn, base, perm.Perm(), name)
	return nil
}

// MkdirAll creates a directory and any missing parents inside r.
func (r *Root) MkdirAll(name string, perm fs.FileMode) error {
	if err := checkNilRoot(r, "mkdirat", name); err != nil {
		return err
	}
	if perm > fs.ModePerm {
		return &fs.PathError{Op: "mkdirat", Path: name, Err: fs.ErrInvalid}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("mkdirat", name)
	if err != nil {
		return err
	}
	parts, _, _, err := splitLocalRootComponents("mkdirat", name)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return nil
	}
	if err := d.checkWritableLocked("mkdirat", name); err != nil {
		return err
	}
	mode := perm.Perm()
	if mode == 0 {
		mode = 0o755
	}
	type frame struct {
		id uint64
		in *diskInode
	}
	stack := []frame{{id: r.inodeID, in: rootIn}}
	for _, seg := range parts {
		cur := stack[len(stack)-1]
		if !cur.in.isDir {
			return &fs.PathError{Op: "mkdirat", Path: name, Err: errNotDirectory}
		}
		if seg == ".." {
			if len(stack) <= 1 {
				return &fs.PathError{Op: "mkdirat", Path: name, Err: errPathEscapes}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if cid, ok := cur.in.entries[seg]; ok {
			cin := d.volatile.inodes[cid]
			if cin == nil || !cin.isDir {
				return &fs.PathError{Op: "mkdirat", Path: name, Err: errNotDirectory}
			}
			stack = append(stack, frame{id: cid, in: cin})
			continue
		}
		if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
			d.stats.InjectedErrors++
			return &fs.PathError{Op: "mkdirat", Path: name, Err: ErrNoSpace}
		}
		if err := d.checkArmedPowerLossLocked("mkdirat", name); err != nil {
			return err
		}
		newID := d.mkdirOneLocked(cur.id, cur.in, seg, mode, seg)
		stack = append(stack, frame{id: newID, in: d.volatile.inodes[newID]})
	}
	return nil
}

// Remove deletes the named file or empty directory inside r.
func (r *Root) Remove(name string) error {
	if err := checkNilRoot(r, "unlinkat", name); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("unlinkat", name)
	if err != nil {
		return err
	}
	if err := d.checkWritableLocked("unlinkat", name); err != nil {
		return err
	}
	parts, _, dot, err := splitLocalRootComponents("unlinkat", name)
	if err != nil {
		return err
	}
	if dot || len(parts) == 0 || parts[len(parts)-1] == ".." {
		return &fs.PathError{Op: "unlinkat", Path: name, Err: syscall.EINVAL}
	}
	tid, tin, parentID, parentIn, base, err := r.resolveWalkLocked("unlinkat", name, rootIn)
	if err != nil {
		return err
	}
	if tid == r.inodeID {
		return &fs.PathError{Op: "unlinkat", Path: name, Err: syscall.EINVAL}
	}
	if tin.isDir && len(tin.entries) > 0 {
		return &fs.PathError{Op: "unlinkat", Path: name, Err: fs.ErrExist}
	}
	if err := d.checkArmedPowerLossLocked("unlinkat", name); err != nil {
		return err
	}
	d.removeEntryLocked(parentID, parentIn, base, tid, name)
	return nil
}

// RemoveAll deletes the named path and any children inside r. Rejects ".", "sub/.", and trailing
// ".." with syscall.EINVAL matching Go 1.27's os.Root.RemoveAll.
func (r *Root) RemoveAll(name string) error {
	if err := checkNilRoot(r, "RemoveAll", name); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("RemoveAll", name)
	if err != nil {
		return err
	}
	trimmed := name
	if slash := filepath.ToSlash(name); strings.HasSuffix(slash, "/") && strings.TrimRight(slash, "/") != "" {
		trimmed = strings.TrimRight(slash, "/")
	}
	parts, _, dot, err := splitLocalRootComponents("RemoveAll", trimmed)
	if err != nil {
		return err
	}
	if dot || len(parts) == 0 || parts[len(parts)-1] == ".." {
		return &fs.PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}
	if err := d.checkWritableLocked("RemoveAll", name); err != nil {
		return err
	}
	tid, _, parentID, parentIn, base, err := r.resolveWalkLocked("RemoveAll", trimmed, rootIn)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if tid == r.inodeID {
		return &fs.PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}
	return d.removeSubtreeLocked(parentID, parentIn, base, tid, name, make(map[uint64]bool))
}

// Rename atomically renames oldname to newname within r.
func (r *Root) Rename(oldname, newname string) error {
	if err := checkNilRoot(r, "renameat", oldname); err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("renameat", oldname)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	if err := d.checkWritableLocked("renameat", oldname); err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	oldParts, _, oldDot, err := splitLocalRootComponents("renameat", oldname)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	if oldDot || len(oldParts) == 0 || oldParts[len(oldParts)-1] == ".." {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EINVAL}
	}
	srcID, srcIn, srcParentID, srcParentIn, srcBase, err := r.resolveWalkLocked("renameat", oldname, rootIn)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	if srcID == r.inodeID {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EINVAL}
	}
	dstParentID, dstParentIn, dstBase, dstID, dstIn, dstTrailing, dstDot, err := r.resolveForCreateLocked("renameat", newname, rootIn)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	if dstDot || dstBase == "" || dstBase == "." || dstBase == ".." || dstID == r.inodeID {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EINVAL}
	}
	if dstTrailing && !srcIn.isDir {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: errNotDirectory}
	}
	if srcParentID == dstParentID && srcBase == dstBase {
		return nil
	}
	if srcIn.isDir && isSubtreeDescendant(d.volatile, srcID, dstParentID) {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: fs.ErrInvalid}
	}
	var victimID uint64
	if dstID != 0 {
		if srcIn.isDir != dstIn.isDir {
			return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: fs.ErrInvalid}
		}
		if dstIn.isDir && len(dstIn.entries) > 0 {
			return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: fs.ErrExist}
		}
		victimID = dstID
	}
	if err := d.checkArmedPowerLossLocked("renameat", oldname); err != nil {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: err.(*fs.PathError).Err}
	}
	seq := d.nextSeqLocked()
	delete(srcParentIn.entries, srcBase)
	if dstParentIn.entries == nil {
		dstParentIn.entries = make(map[string]uint64)
	}
	dstParentIn.entries[dstBase] = srcID
	srcParentIn.modSeq = seq
	dstParentIn.modSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:         seq,
		kind:        jRename,
		parentID:    srcParentID,
		name:        srcBase,
		dstParentID: dstParentID,
		dstName:     dstBase,
		targetID:    srcID,
		victimID:    victimID,
		targetMode:  srcIn.mode,
		targetIsDir: srcIn.isDir,
	})
	if victimID != 0 && victimID != srcID {
		d.gcVolatileIfUnlinkedLocked(victimID)
	}
	d.recordTraceLocked(DiskEventRename, oldname, fmt.Sprintf("-> %s (ino=%d)", newname, srcID))
	return nil
}

// Chmod updates permission bits for the named file or directory inside r.
func (r *Root) Chmod(name string, mode fs.FileMode) error {
	if err := checkNilRoot(r, "chmodat", name); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := r.checkRootLocked("chmodat", name)
	if err != nil {
		return err
	}
	if err := d.checkWritableLocked("chmodat", name); err != nil {
		return err
	}
	_, tin, _, _, _, err := r.resolveWalkLocked("chmodat", name, rootIn)
	if err != nil {
		return err
	}
	if err := d.checkArmedPowerLossLocked("chmodat", name); err != nil {
		return err
	}
	perm := mode & chmodModeMask
	if tin.isDir {
		tin.mode = fs.ModeDir | perm
	} else {
		tin.mode = perm
	}
	seq := d.nextSeqLocked()
	tin.modSeq = seq
	tin.modeSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:         seq,
		kind:        jChmod,
		inodeID:     tin.id,
		targetMode:  tin.mode,
		targetIsDir: tin.isDir,
	})
	return nil
}

// FS returns an fs.FS rooted at r implementing fs.StatFS, fs.ReadFileFS, fs.ReadDirFS, and fs.ReadLinkFS.
func (r *Root) FS() fs.FS {
	return simRootFS{r: r}
}

type simRootFS struct {
	r *Root
}

var (
	_ fs.FS         = simRootFS{}
	_ fs.StatFS     = simRootFS{}
	_ fs.ReadFileFS = simRootFS{}
	_ fs.ReadDirFS  = simRootFS{}
	_ fs.ReadLinkFS = simRootFS{}
)

func (s simRootFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	f, err := s.r.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (s simRootFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	return s.r.Stat(name)
}

func (s simRootFS) Lstat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrInvalid}
	}
	return s.r.Lstat(name)
}

func (s simRootFS) ReadLink(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	if err := checkNilRoot(s.r, "readlink", name); err != nil {
		return "", err
	}
	s.r.mu.Lock()
	d := s.r.disk
	d.mu.Lock()
	_, err := s.r.checkRootLocked("readlink", name)
	d.mu.Unlock()
	s.r.mu.Unlock()
	if err != nil {
		return "", err
	}
	return "", &fs.PathError{Op: "readlink", Path: name, Err: errors.ErrUnsupported}
}

func (s simRootFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	return s.r.ReadFile(name)
}

func (s simRootFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if err := checkNilRoot(s.r, "readdir", name); err != nil {
		return nil, err
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	d := s.r.disk
	d.mu.Lock()
	defer d.mu.Unlock()

	rootIn, err := s.r.checkRootLocked("readdir", name)
	if err != nil {
		return nil, err
	}
	_, tin, _, _, _, err := s.r.resolveWalkLocked("readdir", name, rootIn)
	if err != nil {
		return nil, err
	}
	if !tin.isDir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errNotDirectory}
	}
	return d.readDirInodeLocked(tin), nil
}

// ReadDir reads the named directory inside r, returning entries sorted lexically.
func (r *Root) ReadDir(name string) ([]fs.DirEntry, error) {
	return simRootFS{r: r}.ReadDir(name)
}

func isSubtreeDescendant(st diskState, ancestorID, targetID uint64) bool {
	if ancestorID == targetID {
		return true
	}
	queue := []uint64{ancestorID}
	seen := map[uint64]bool{ancestorID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		in := st.inodes[cur]
		if in == nil || !in.isDir {
			continue
		}
		for _, childID := range in.entries {
			if childID == targetID {
				return true
			}
			if !seen[childID] {
				seen[childID] = true
				queue = append(queue, childID)
			}
		}
	}
	return false
}
