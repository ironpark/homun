package sim

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"sync"
	"time"
)

// File is an open file or directory handle backed by a Disk.
// It implements io.Reader, io.ReaderAt, io.Writer, io.WriterAt, io.Seeker, and io.Closer.
type File struct {
	disk       *Disk
	inodeID    uint64
	path       string
	bootGen    uint64
	isDir      bool
	canRead    bool
	canWrite   bool
	append     bool
	mu         sync.Mutex
	off        int64
	dirEntries []fs.DirEntry
	dirPos     int
	closed     bool
}

func (fl *File) checkHandleLocked(op string) error {
	if fl.closed || fl.disk == nil {
		return &fs.PathError{Op: op, Path: fl.path, Err: ErrFileClosed}
	}
	return nil
}

func (fl *File) checkDiskHandleLocked(op string) (*diskInode, error) {
	if fl.disk.dead {
		return nil, &fs.PathError{Op: op, Path: fl.path, Err: ErrPowerLoss}
	}
	if fl.bootGen != fl.disk.bootGen {
		return nil, &fs.PathError{Op: op, Path: fl.path, Err: ErrFileClosed}
	}
	in := fl.disk.volatile.inodes[fl.inodeID]
	if in == nil {
		return nil, &fs.PathError{Op: op, Path: fl.path, Err: ErrFileClosed}
	}
	return in, nil
}

// Read reads up to len(p) bytes from the current file offset.
func (fl *File) Read(p []byte) (int, error) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("read"); err != nil {
		return 0, err
	}
	if !fl.canRead || fl.isDir {
		return 0, &fs.PathError{Op: "read", Path: fl.path, Err: fs.ErrInvalid}
	}
	n, err := fl.disk.readAt(fl, p, fl.off)
	fl.off += int64(n)
	return n, err
}

// ReadAt reads len(p) bytes starting at byte offset off without modifying the file cursor.
func (fl *File) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &fs.PathError{Op: "read", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("read"); err != nil {
		return 0, err
	}
	if !fl.canRead || fl.isDir {
		return 0, &fs.PathError{Op: "read", Path: fl.path, Err: fs.ErrInvalid}
	}

	n, err := fl.disk.readAt(fl, p, off)
	if err == nil && n < len(p) {
		return n, io.EOF
	}
	return n, err
}

func (d *Disk) readAt(fl *File, p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	in, err := fl.checkDiskHandleLocked("read")
	if err != nil {
		return 0, err
	}
	if d.failRead != nil {
		if d.failRead.remaining == 0 {
			ferr := d.failRead.err
			d.failRead = nil
			d.stats.InjectedErrors++
			d.recordTraceLocked(DiskEventError, fl.path, fmt.Sprintf("read: %v", ferr))
			return 0, &fs.PathError{Op: "read", Path: fl.path, Err: ferr}
		}
		d.failRead.remaining--
	}
	d.stats.Reads++
	if len(p) == 0 {
		return 0, nil
	}
	if off >= in.size {
		return 0, io.EOF
	}
	avail := in.size - off
	want := min(int64(len(p)), avail)
	copied := 0
	secSize := int64(d.sectorSize)
	for int64(copied) < want {
		curOff := off + int64(copied)
		secIdx := curOff / secSize
		secOff := int(curOff % secSize)
		chunk := int(min(want-int64(copied), secSize-int64(secOff)))
		if sec, ok := in.sectors[secIdx]; ok {
			copy(p[copied:copied+chunk], sec[secOff:secOff+chunk])
		} else {
			clear(p[copied : copied+chunk])
		}
		copied += chunk
	}
	return copied, nil
}

// Write writes len(p) bytes at the current offset (or at EOF atomically when opened with O_APPEND).
func (fl *File) Write(p []byte) (int, error) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("write"); err != nil {
		return 0, err
	}
	if !fl.canWrite || fl.isDir {
		return 0, &fs.PathError{Op: "write", Path: fl.path, Err: fs.ErrInvalid}
	}
	n, newOff, err := fl.disk.writeAt(fl, p, fl.off, fl.append)
	fl.off = newOff
	return n, err
}

// WriteAt writes len(p) bytes starting at offset off without updating the sequential cursor.
// Matching os.File, WriteAt returns an error on files opened with os.O_APPEND.
func (fl *File) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &fs.PathError{Op: "write", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("write"); err != nil {
		return 0, err
	}
	if !fl.canWrite || fl.isDir || fl.append {
		return 0, &fs.PathError{Op: "write", Path: fl.path, Err: fs.ErrInvalid}
	}

	n, _, err := fl.disk.writeAt(fl, p, off, false)
	return n, err
}

func (d *Disk) writeAt(fl *File, p []byte, off int64, isAppend bool) (int, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	in, err := fl.checkDiskHandleLocked("write")
	if err != nil {
		return 0, off, err
	}
	if d.readOnly {
		d.stats.InjectedErrors++
		return 0, off, &fs.PathError{Op: "write", Path: fl.path, Err: ErrReadOnly}
	}
	if err := d.checkArmedPowerLossLocked("write", fl.path); err != nil {
		return 0, off, err
	}
	origOff := off
	if isAppend {
		off = in.size
	}
	if off < 0 || int64(len(p)) > math.MaxInt64-off {
		return 0, origOff, &fs.PathError{Op: "write", Path: fl.path, Err: fs.ErrInvalid}
	}

	var injectedErr error
	writeSlice := p
	if d.failWrite != nil {
		if d.failWrite.remaining == 0 {
			f := d.failWrite
			d.failWrite = nil
			injectedErr = f.err
			d.stats.InjectedErrors++
			torn := min(max(f.tornBytes, 0), len(p))
			writeSlice = p[:torn]
			if torn > 0 && torn < len(p) {
				d.stats.TornWrites++
			}
			d.recordTraceLocked(DiskEventError, fl.path, fmt.Sprintf("write(torn=%d/%d): %v", torn, len(p), injectedErr))
		} else {
			d.failWrite.remaining--
		}
	}

	if len(writeSlice) == 0 {
		if injectedErr != nil {
			return 0, origOff, &fs.PathError{Op: "write", Path: fl.path, Err: injectedErr}
		}
		d.stats.Writes++
		return 0, off, nil
	}

	// Enforce CapacityBytes by charging only newly allocated sectors.
	secSize := int64(d.sectorSize)
	allowedBytes := len(writeSlice)
	var capErr error
	if d.capacityBytes > 0 {
		used := d.liveAllocatedBytesLocked()
		seenNew := make(map[int64]bool)
		pos := 0
		for pos < len(writeSlice) {
			curOff := off + int64(pos)
			secIdx := curOff / secSize
			secOff := int(curOff % secSize)
			chunk := int(min(int64(len(writeSlice)-pos), secSize-int64(secOff)))
			_, exists := in.sectors[secIdx]
			if !exists && !seenNew[secIdx] {
				if used+secSize > d.capacityBytes {
					allowedBytes = pos
					capErr = ErrNoSpace
					d.stats.InjectedErrors++
					d.recordTraceLocked(DiskEventError, fl.path, fmt.Sprintf("write(enospc at %d/%d)", pos, len(writeSlice)))
					break
				}
				used += secSize
				seenNew[secIdx] = true
			}
			pos += chunk
		}
	}

	actual := writeSlice[:allowedBytes]
	if len(actual) > 0 {
		dataCopy := slices.Clone(actual)
		seq := d.nextSeqLocked()
		recSize := off + int64(len(dataCopy))
		writeBytesToInode(in, off, dataCopy, recSize, d.sectorSize, seq)
		d.journal = append(d.journal, journalRec{
			seq:      seq,
			kind:     jWrite,
			inodeID:  in.id,
			off:      off,
			data:     dataCopy,
			newSize:  recSize,
			truncGen: in.truncGen,
		})
		d.stats.Writes++
		d.stats.BytesWritten += int64(len(dataCopy))
		d.recordTraceLocked(DiskEventWrite, fl.path, fmt.Sprintf("off=%d len=%d size=%d", off, len(dataCopy), in.size))
	}
	newOff := origOff
	if len(actual) > 0 {
		newOff = off + int64(len(actual))
	}
	if capErr != nil {
		return len(actual), newOff, &fs.PathError{Op: "write", Path: fl.path, Err: capErr}
	}
	if injectedErr != nil {
		return len(actual), newOff, &fs.PathError{Op: "write", Path: fl.path, Err: injectedErr}
	}
	return len(actual), newOff, nil
}

func writeBytesToInode(in *diskInode, off int64, data []byte, newSize int64, sectorSize int, seq uint64) {
	if in.sectors == nil {
		in.sectors = make(map[int64][]byte)
	}
	secSize := int64(sectorSize)
	pos := 0
	for pos < len(data) {
		curOff := off + int64(pos)
		secIdx := curOff / secSize
		secOff := int(curOff % secSize)
		chunk := int(min(int64(len(data)-pos), secSize-int64(secOff)))
		// Always allocate a fresh sector slice (CoW) so clones/durable snapshots never alias.
		buf := make([]byte, sectorSize)
		if old, ok := in.sectors[secIdx]; ok {
			copy(buf, old)
		}
		copy(buf[secOff:secOff+chunk], data[pos:pos+chunk])
		in.sectors[secIdx] = buf
		pos += chunk
	}
	if newSize > in.size {
		in.size = newSize
	}
	in.modSeq = seq
}

// Seek sets the offset for the next Read or Write on the file.
func (fl *File) Seek(offset int64, whence int) (int64, error) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("seek"); err != nil {
		return 0, err
	}
	if fl.isDir {
		return 0, &fs.PathError{Op: "seek", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.disk.mu.Lock()
	in, err := fl.checkDiskHandleLocked("seek")
	var size int64
	if err == nil {
		size = in.size
	}
	fl.disk.mu.Unlock()
	if err != nil {
		return 0, err
	}
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = fl.off
	case io.SeekEnd:
		base = size
	default:
		return 0, &fs.PathError{Op: "seek", Path: fl.path, Err: fs.ErrInvalid}
	}
	if (offset > 0 && base > math.MaxInt64-offset) || (offset < 0 && base+offset < 0) {
		return 0, &fs.PathError{Op: "seek", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.off = base + offset
	return fl.off, nil
}

// Truncate changes the size of the file without changing the I/O offset.
// Shrinking frees whole sectors past the new EOF and zeroes the retained tail suffix.
func (fl *File) Truncate(size int64) error {
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("truncate"); err != nil {
		return err
	}
	if !fl.canWrite || fl.isDir {
		return &fs.PathError{Op: "truncate", Path: fl.path, Err: fs.ErrInvalid}
	}

	fl.disk.mu.Lock()
	defer fl.disk.mu.Unlock()

	in, err := fl.checkDiskHandleLocked("truncate")
	if err != nil {
		return err
	}
	if fl.disk.readOnly {
		fl.disk.stats.InjectedErrors++
		return &fs.PathError{Op: "truncate", Path: fl.path, Err: ErrReadOnly}
	}
	if err := fl.disk.checkArmedPowerLossLocked("truncate", fl.path); err != nil {
		return err
	}
	fl.disk.truncateInodeLocked(in, size, fl.path)
	return nil
}

func (d *Disk) truncateInodeLocked(in *diskInode, newSize int64, displayPath string) {
	seq := d.nextSeqLocked()
	in.truncGen++
	applyTruncateToInode(in, newSize, d.sectorSize, seq)
	d.journal = append(d.journal, journalRec{
		seq:      seq,
		kind:     jTruncate,
		inodeID:  in.id,
		newSize:  newSize,
		truncGen: in.truncGen,
	})
	d.recordTraceLocked(DiskEventTruncate, displayPath, fmt.Sprintf("size=%d", newSize))
}

func applyTruncateToInode(in *diskInode, newSize int64, sectorSize int, seq uint64) {
	if newSize < in.size && len(in.sectors) > 0 {
		secSize := int64(sectorSize)
		lastKeepSec := int64(-1)
		tailKeep := 0
		if newSize > 0 {
			lastKeepSec = (newSize - 1) / secSize
			tailKeep = int(newSize % secSize)
		}
		for secIdx, old := range in.sectors {
			if secIdx > lastKeepSec {
				delete(in.sectors, secIdx)
			} else if secIdx == lastKeepSec && tailKeep != 0 {
				buf := make([]byte, sectorSize)
				copy(buf[:tailKeep], old[:tailKeep])
				in.sectors[secIdx] = buf
			}
		}
	}
	in.size = newSize
	in.modSeq = seq
}

// Sync flushes this file's pending writes and size updates to durable storage.
// When called on an opened directory handle, Sync flushes that directory's entries (same as SyncDir).
// Sync on a regular file does NOT flush its parent directory entry.
func (fl *File) Sync() error {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("sync"); err != nil {
		return err
	}

	fl.disk.mu.Lock()
	defer fl.disk.mu.Unlock()

	in, err := fl.checkDiskHandleLocked("sync")
	if err != nil {
		return err
	}
	if err := fl.disk.checkArmedPowerLossLocked("sync", fl.path); err != nil {
		return err
	}
	if in.isDir {
		return fl.disk.syncDirInodeLocked(in.id, fl.path)
	}
	if err := fl.disk.consumeSyncFaultLocked("sync", fl.path); err != nil {
		if fl.disk.fsyncFailMode == FsyncClearDirty {
			fl.disk.dropInodeDataJournalLocked(in.id)
		}
		return err
	}
	fl.disk.flushInodeDataJournalLocked(in)
	fl.disk.stats.Syncs++
	fl.disk.recordTraceLocked(DiskEventSync, fl.path, fmt.Sprintf("ino=%d size=%d", in.id, in.size))
	return nil
}

// SyncData flushes this file's pending writes and size updates (alias of Sync for regular files).
func (fl *File) SyncData() error {
	return fl.Sync()
}

// Stat returns FileInfo for this open file or directory handle.
func (fl *File) Stat() (fs.FileInfo, error) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("stat"); err != nil {
		return nil, err
	}

	fl.disk.mu.Lock()
	defer fl.disk.mu.Unlock()
	in, err := fl.checkDiskHandleLocked("stat")
	if err != nil {
		return nil, err
	}
	_, base := splitParentBase(fl.path)
	if fl.path == "." {
		base = "."
	}
	return diskFileInfo{
		diskID:  fl.disk.diskID,
		inodeID: fl.inodeID,
		name:    base,
		size:    in.size,
		mode:    in.mode,
		modSeq:  in.modSeq,
		isDir:   in.isDir,
	}, nil
}

// ReadDir implements fs.ReadDirFile for directory handles.
func (fl *File) ReadDir(n int) ([]fs.DirEntry, error) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("readdir"); err != nil {
		return nil, err
	}
	if !fl.isDir {
		return nil, &fs.PathError{Op: "readdir", Path: fl.path, Err: fs.ErrInvalid}
	}
	fl.disk.mu.Lock()
	in, err := fl.checkDiskHandleLocked("readdir")
	if err != nil {
		fl.disk.mu.Unlock()
		return nil, err
	}
	if fl.dirEntries == nil {
		fl.dirEntries = fl.disk.readDirInodeLocked(in)
	}
	fl.disk.mu.Unlock()
	if n <= 0 {
		rem := fl.dirEntries[fl.dirPos:]
		fl.dirPos = len(fl.dirEntries)
		return slices.Clone(rem), nil
	}
	if fl.dirPos >= len(fl.dirEntries) {
		return nil, io.EOF
	}
	rem := len(fl.dirEntries) - fl.dirPos
	if n > rem {
		n = rem
	}
	out := slices.Clone(fl.dirEntries[fl.dirPos : fl.dirPos+n])
	fl.dirPos += n
	return out, nil
}

// Name returns the path passed when opening this file handle.
func (fl *File) Name() string {
	if fl == nil {
		return ""
	}
	return fl.path
}

// Chmod updates the permission bits of the open file or directory handle and journals the update.
func (fl *File) Chmod(mode fs.FileMode) error {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if err := fl.checkHandleLocked("chmod"); err != nil {
		return err
	}
	fl.disk.mu.Lock()
	defer fl.disk.mu.Unlock()
	in, err := fl.checkDiskHandleLocked("chmod")
	if err != nil {
		return err
	}
	if err := fl.disk.checkWritableLocked("chmod", fl.path); err != nil {
		return err
	}
	if err := fl.disk.checkArmedPowerLossLocked("chmod", fl.path); err != nil {
		return err
	}
	perm := mode & chmodModeMask
	if in.isDir {
		in.mode = fs.ModeDir | perm
	} else {
		in.mode = perm
	}
	seq := fl.disk.nextSeqLocked()
	in.modSeq = seq
	in.modeSeq = seq
	fl.disk.journal = append(fl.disk.journal, journalRec{
		seq:         seq,
		kind:        jChmod,
		inodeID:     in.id,
		targetMode:  in.mode,
		targetIsDir: in.isDir,
	})
	return nil
}

// Readdirnames reads the contents of the directory associated with fl and returns a slice
// of up to n entry names in lexicographical order.
func (fl *File) Readdirnames(n int) ([]string, error) {
	entries, err := fl.ReadDir(n)
	if len(entries) == 0 {
		if err == nil && n <= 0 {
			return []string{}, nil
		}
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, err
}

// Close closes the file handle, freeing an unlinked inode once its last open handle closes.
func (fl *File) Close() error {
	fl.mu.Lock()
	if fl.closed {
		fl.mu.Unlock()
		return &fs.PathError{Op: "close", Path: fl.path, Err: ErrFileClosed}
	}
	fl.closed = true
	d := fl.disk
	id := fl.inodeID
	gen := fl.bootGen
	fl.mu.Unlock()

	if d != nil {
		d.mu.Lock()
		if gen == d.bootGen && d.openCount[id] > 0 {
			d.openCount[id]--
			if d.openCount[id] == 0 {
				delete(d.openCount, id)
				d.gcVolatileIfUnlinkedLocked(id)
			}
		}
		d.mu.Unlock()
	}
	return nil
}

var (
	_ fs.ReadDirFile = (*File)(nil)
	_ io.ReaderAt    = (*File)(nil)
	_ io.WriterAt    = (*File)(nil)
	_ io.Seeker      = (*File)(nil)
)

// deterministicEpoch anchors FileInfo.ModTime to logical op sequences (never wall clock).
var deterministicEpoch = time.Unix(1_700_000_000, 0).UTC()

type diskFileInfo struct {
	diskID  uint64
	inodeID uint64
	name    string
	size    int64
	mode    fs.FileMode
	modSeq  uint64
	isDir   bool
}

// SameFile reports whether fi1 and fi2 describe the same virtual file on the same Disk instance.
func SameFile(fi1, fi2 fs.FileInfo) bool {
	a, ok1 := fi1.(diskFileInfo)
	b, ok2 := fi2.(diskFileInfo)
	if !ok1 || !ok2 {
		return false
	}
	return a.diskID != 0 && a.diskID == b.diskID && a.inodeID == b.inodeID
}

func (fi diskFileInfo) Name() string      { return fi.name }
func (fi diskFileInfo) Size() int64       { return fi.size }
func (fi diskFileInfo) Mode() fs.FileMode { return fi.mode }
func (fi diskFileInfo) ModTime() time.Time {
	return deterministicEpoch.Add(time.Duration(fi.modSeq) * time.Millisecond)
}
func (fi diskFileInfo) IsDir() bool { return fi.isDir }
func (fi diskFileInfo) Sys() any    { return nil }

type diskDirEntry struct {
	info diskFileInfo
}

func (de diskDirEntry) Name() string               { return de.info.name }
func (de diskDirEntry) IsDir() bool                { return de.info.isDir }
func (de diskDirEntry) Type() fs.FileMode          { return de.info.mode.Type() }
func (de diskDirEntry) Info() (fs.FileInfo, error) { return de.info, nil }
