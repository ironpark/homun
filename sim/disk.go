package sim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/internal/tracesite"
)

const (
	defaultDiskSectorSize  = 4096
	minDiskSectorSize      = 8
	defaultDiskTraceEvents = 1024
	rootInodeID            = uint64(1)
)

var nextDiskID atomic.Uint64

// Sentinel errors returned by Disk and File operations (wrapped in *fs.PathError where appropriate).
var (
	// ErrNoSpace indicates a write or file creation exceeded DiskConfig.CapacityBytes or MaxFiles.
	ErrNoSpace = errors.New("sim: no space left on device")
	// ErrIO indicates an injected disk I/O error on read, write, or sync.
	ErrIO = errors.New("sim: disk I/O error")
	// ErrReadOnly indicates a mutating operation was attempted while the disk is read-only.
	ErrReadOnly = errors.New("sim: read-only filesystem")
	// ErrFileClosed indicates a File handle was closed or invalidated by a power loss/reboot.
	// It wraps fs.ErrClosed so errors.Is(err, fs.ErrClosed) also matches.
	ErrFileClosed = fmt.Errorf("sim: %w (file closed or invalidated by power loss)", fs.ErrClosed)
	// ErrPowerLoss indicates an armed mid-operation power loss cut the disk off until Reboot() is called.
	ErrPowerLoss = errors.New("sim: power loss (call Disk.Reboot to remount)")
)

// FsyncFailMode controls how Disk handles pending dirty records when File.Sync fails with an error.
type FsyncFailMode uint8

const (
	// FsyncClearDirty (default, simplified Linux 4.13+ model): the failed sync retires the
	// inode's pending dirty records from the journal without committing them to durable storage,
	// while keeping live volatile bytes readable. A subsequent Sync() will NOT resurrect those
	// retired records unless the bytes are rewritten.
	FsyncClearDirty FsyncFailMode = iota
	// FsyncKeepDirty: the failed sync leaves pending dirty records in the journal so a later
	// Sync() can retry and commit them to durable storage.
	FsyncKeepDirty
)

// DiskConfig configures a deterministic in-memory virtual filesystem (Disk).
//
// Unlike Network[M], Disk does NOT require a testing/synctest bubble: it works both in
// plain homun.Check / stateful.Run tests and inside homun.SyncTest alongside Network[M].
type DiskConfig struct {
	// SectorSize is the logical sector size in bytes used for capacity charging and torn-write
	// alignment. Must be 0 (defaults to 4096) or a power of two >= 8. Small values (e.g., 16 or 64)
	// make torn writes bite even on small WAL frames.
	SectorSize int

	// CapacityBytes limits total distinct live allocated sector bytes across all open and linked
	// files (0 = unlimited). Overwriting already-allocated sectors succeeds at capacity; allocating
	// new sectors beyond capacity returns a short write plus ErrNoSpace.
	CapacityBytes int64

	// MaxFiles limits the total number of live inodes (files and directories, 0 = unlimited).
	MaxFiles int

	// MaxTraceEvents caps the retained chronological disk trace ring buffer (0 defaults to 1024).
	MaxTraceEvents int

	// FsyncFailMode controls dirty-record handling after a failed File.Sync (default FsyncClearDirty).
	FsyncFailMode FsyncFailMode

	// Clock optionally supplies virtual elapsed timestamps (e.g. net.Elapsed) attached to
	// DiskTraceEvent.At for alignment with sim.Network and stateful.History in homun ui.
	// It is invoked while Disk.mu is held, so it must be lock-free and non-reentrant with
	// respect to *Disk. Leave nil for standalone disk tests (At stays 0 and text output omits timestamps).
	Clock func() time.Duration
}

type diskInode struct {
	id       uint64
	isDir    bool
	mode     fs.FileMode
	size     int64
	sectors  map[int64][]byte  // sectorIdx -> CoW slice of length sectorSize
	entries  map[string]uint64 // dir child name -> child inodeID
	modSeq   uint64
	modeSeq  uint64
	truncGen uint64
}

func (in *diskInode) cloneShallow() *diskInode {
	cp := &diskInode{
		id:       in.id,
		isDir:    in.isDir,
		mode:     in.mode,
		size:     in.size,
		modSeq:   in.modSeq,
		modeSeq:  in.modeSeq,
		truncGen: in.truncGen,
	}
	if len(in.sectors) > 0 {
		cp.sectors = make(map[int64][]byte, len(in.sectors))
		// CoW: callers must allocate fresh slice before mutating
		maps.Copy(cp.sectors, in.sectors)
	}
	if len(in.entries) > 0 {
		cp.entries = make(map[string]uint64, len(in.entries))
		maps.Copy(cp.entries, in.entries)
	}
	return cp
}

type diskState struct {
	inodes map[uint64]*diskInode
}

func newDiskState() diskState {
	root := &diskInode{
		id:      rootInodeID,
		isDir:   true,
		mode:    fs.ModeDir | 0o755,
		entries: make(map[string]uint64),
	}
	return diskState{
		inodes: map[uint64]*diskInode{rootInodeID: root},
	}
}

func (st diskState) clone() diskState {
	cp := diskState{
		inodes: make(map[uint64]*diskInode, len(st.inodes)),
	}
	for id, in := range st.inodes {
		cp.inodes[id] = in.cloneShallow()
	}
	return cp
}

type journalKind uint8

const (
	jWrite journalKind = iota
	jTruncate
	jCreate
	jMkdir
	jRemove
	jRename
	jChmod
)

type journalRec struct {
	seq         uint64
	kind        journalKind
	inodeID     uint64
	off         int64
	data        []byte // immutable snapshot for jWrite
	newSize     int64
	truncGen    uint64
	parentID    uint64
	name        string
	dstParentID uint64
	dstName     string
	targetID    uint64
	victimID    uint64 // replaced inode for jRename (0 if none)
	targetMode  fs.FileMode
	targetIsDir bool
}

type oneShotFault struct {
	remaining int
	tornBytes int
	err       error
}

type armedPowerLoss struct {
	remaining int
	plan      CrashPlan
}

// Disk is a deterministic two-plane (volatile page cache + durable storage + pending journal)
// virtual POSIX filesystem for crash-consistency and storage DST testing.
//
// Concurrency contract:
//   - Disk protects internal state with a mutex and is safe for concurrent use under -race.
//   - For deterministic Choice-Tape shrinking and strict homun.Replay, drive Disk from a single
//     writer goroutine at a time (or stop/join node goroutines before calling PowerLoss/Reboot).
type Disk struct {
	diskID         uint64
	sectorSize     int
	maxFiles       int
	traceSites     tracesite.Recorder
	maxTraceEvents int
	fsyncFailMode  FsyncFailMode
	clock          func() time.Duration

	mu            sync.Mutex
	bootGen       uint64
	opSeq         uint64
	tempSeq       uint64
	nextInodeID   uint64
	durable       diskState
	volatile      diskState
	journal       []journalRec
	openCount     map[uint64]int
	capacityBytes int64
	readOnly      bool

	dead          bool
	pendingCrash  *diskState
	pendingReport CrashReport
	armedCrash    *armedPowerLoss
	failWrite     *oneShotFault
	failSync      *oneShotFault
	failRead      *oneShotFault

	traceRing    collections.RingBuffer[DiskTraceEvent]
	droppedTrace int
	stats        DiskStats
}

// NewDisk constructs an empty deterministic virtual filesystem rooted at "/".
// Panics if DiskConfig fields are invalid.
func NewDisk(cfg DiskConfig) *Disk {
	sec := cfg.SectorSize
	if sec == 0 {
		sec = defaultDiskSectorSize
	}
	if sec < minDiskSectorSize || (sec&(sec-1)) != 0 {
		panic(fmt.Sprintf("sim.NewDisk: SectorSize (%d) must be 0 or a power of two >= %d", cfg.SectorSize, minDiskSectorSize))
	}
	if cfg.CapacityBytes < 0 {
		panic("sim.NewDisk: CapacityBytes must not be negative")
	}
	if cfg.MaxFiles < 0 {
		panic("sim.NewDisk: MaxFiles must not be negative")
	}
	if cfg.MaxTraceEvents < 0 {
		panic("sim.NewDisk: MaxTraceEvents must not be negative")
	}
	maxTrace := cfg.MaxTraceEvents
	if maxTrace == 0 {
		maxTrace = defaultDiskTraceEvents
	}
	return &Disk{
		diskID:         nextDiskID.Add(1),
		sectorSize:     sec,
		maxFiles:       cfg.MaxFiles,
		traceSites:     tracesite.New(),
		maxTraceEvents: maxTrace,
		fsyncFailMode:  cfg.FsyncFailMode,
		clock:          cfg.Clock,
		bootGen:        1,
		nextInodeID:    rootInodeID + 1,
		durable:        newDiskState(),
		volatile:       newDiskState(),
		openCount:      make(map[uint64]int),
		capacityBytes:  cfg.CapacityBytes,
	}
}

// SectorSize returns the configured logical sector size in bytes.
func (d *Disk) SectorSize() int { return d.sectorSize }

// BootGen returns the current disk mount generation (incremented on every PowerLoss / Reboot).
func (d *Disk) BootGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bootGen
}

// IsDead reports whether an armed mid-operation power loss has cut off the disk until Reboot().
func (d *Disk) IsDead() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dead
}

// PendingCount returns the number of un-fsynced dirty records currently in the pending journal.
func (d *Disk) PendingCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.journal)
}

func cleanDiskPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fs.ErrInvalid
	}
	// Normalize leading/trailing slashes into clean root-relative path ("." for root).
	p := strings.TrimLeft(raw, "/")
	if p == "" {
		return ".", nil
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ".", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fs.ErrInvalid
	}
	return cleaned, nil
}

func splitParentBase(cleaned string) (parent, base string) {
	if cleaned == "." {
		return ".", ""
	}
	dir, file := path.Split(cleaned)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	return dir, file
}

func (st diskState) lookup(cleaned string) (uint64, *diskInode, error) {
	if cleaned == "." {
		in := st.inodes[rootInodeID]
		return rootInodeID, in, nil
	}
	curID := rootInodeID
	cur := st.inodes[curID]
	for part := range strings.SplitSeq(cleaned, "/") {
		if cur == nil || !cur.isDir {
			return 0, nil, fs.ErrNotExist
		}
		nextID, ok := cur.entries[part]
		if !ok {
			return 0, nil, fs.ErrNotExist
		}
		curID = nextID
		cur = st.inodes[curID]
	}
	if cur == nil {
		return 0, nil, fs.ErrNotExist
	}
	return curID, cur, nil
}

func (d *Disk) nextSeqLocked() uint64 {
	d.opSeq++
	return d.opSeq
}

func (d *Disk) checkAliveLocked(op, p string) error {
	if d.dead {
		return &fs.PathError{Op: op, Path: p, Err: ErrPowerLoss}
	}
	return nil
}

func (d *Disk) checkWritableLocked(op, p string) error {
	if err := d.checkAliveLocked(op, p); err != nil {
		return err
	}
	if d.readOnly {
		d.stats.InjectedErrors++
		return &fs.PathError{Op: op, Path: p, Err: ErrReadOnly}
	}
	return nil
}

// checkArmedPowerLossLocked decrements any armed power-loss countdown before a mutating op.
// If the countdown hits 0, it snapshots the crash image, marks the disk dead, and returns ErrPowerLoss.
func (d *Disk) checkArmedPowerLossLocked(op, p string) error {
	if d.armedCrash == nil {
		return nil
	}
	if d.armedCrash.remaining > 0 {
		d.armedCrash.remaining--
		return nil
	}
	plan := d.armedCrash.plan
	d.armedCrash = nil
	projected, rep := projectState(d.durable, d.journal, d.sectorSize, plan)
	d.pendingCrash = &projected
	d.pendingReport = rep
	d.dead = true
	d.stats.PowerLosses++
	d.stats.DroppedDirtyOps += rep.Dropped
	if rep.TornBytes > 0 {
		d.stats.TornWrites++
	}
	d.recordTraceLocked(DiskEventPowerLoss, p, fmt.Sprintf("armed %s", rep.String()))
	return &fs.PathError{Op: op, Path: p, Err: ErrPowerLoss}
}

func (d *Disk) liveAllocatedBytesLocked() int64 {
	var sectors int64
	for _, in := range d.volatile.inodes {
		if !in.isDir {
			sectors += int64(len(in.sectors))
		}
	}
	return sectors * int64(d.sectorSize)
}

// isVolatileReachableLocked reports whether target is reachable in d.volatile from either
// rootInodeID or any currently open directory inode (such as an unlinked pinned *Root).
func (d *Disk) isVolatileReachableLocked(target uint64) bool {
	if isReachableInState(d.volatile, target) {
		return true
	}
	for openID, cnt := range d.openCount {
		if cnt <= 0 {
			continue
		}
		if in := d.volatile.inodes[openID]; in != nil && in.isDir && isInSubtree(&d.volatile, openID, target) {
			return true
		}
	}
	return false
}

func (d *Disk) gcVolatileIfUnlinkedLocked(id uint64) {
	if id == rootInodeID || d.openCount[id] > 0 {
		return
	}
	in := d.volatile.inodes[id]
	if in == nil {
		return
	}
	if !in.isDir {
		// Check if id is still linked anywhere in volatile dir tree or under an open directory.
		if d.isVolatileReachableLocked(id) {
			return
		}
		delete(d.volatile.inodes, id)
		return
	}
	// Directory inode: build the reachable set ONCE (from rootInodeID + open dir inodes).
	// Return early if id is still reachable; otherwise reclaim its unreachable volatile
	// subtree using that exact reachable set.
	reachable := make(map[uint64]struct{})
	markReachable := func(startID uint64) {
		if _, already := reachable[startID]; already {
			return
		}
		walkReachableInodes(&d.volatile, startID, func(cur uint64) bool {
			reachable[cur] = struct{}{}
			return true
		})
	}
	markReachable(rootInodeID)
	for openID, cnt := range d.openCount {
		if cnt <= 0 {
			continue
		}
		if openIn := d.volatile.inodes[openID]; openIn != nil && openIn.isDir {
			markReachable(openID)
		}
	}
	if _, ok := reachable[id]; ok {
		return
	}
	var subtree []uint64
	walkReachableInodes(&d.volatile, id, func(subID uint64) bool {
		subtree = append(subtree, subID)
		return true
	})
	for _, subID := range subtree {
		if subID == rootInodeID || d.openCount[subID] > 0 {
			continue
		}
		if _, ok := reachable[subID]; ok {
			continue
		}
		delete(d.volatile.inodes, subID)
	}
}

func isReachableInState(st diskState, target uint64) bool {
	return isInSubtree(&st, rootInodeID, target)
}

// supportedOpenFlags is the exact mask of os.O_* flags accepted by Disk.OpenFile.
const supportedOpenFlags = os.O_RDONLY | os.O_WRONLY | os.O_RDWR | os.O_CREATE | os.O_EXCL | os.O_TRUNC | os.O_APPEND

// Open opens the named file or directory for reading.
// Calling Sync() on an opened directory flushes pending directory entries (identical to SyncDir).
func (d *Disk) Open(name string) (*File, error) {
	return d.OpenFile(name, os.O_RDONLY, 0)
}

// Create creates or truncates the named file for reading and writing.
func (d *Disk) Create(name string) (*File, error) {
	return d.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
}

// OpenFile opens or creates a file with standard os.O_* flags.
// Unsupported flags (such as os.O_SYNC) fail explicitly with *fs.PathError wrapping fs.ErrInvalid.
func (d *Disk) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	if flag&^supportedOpenFlags != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	access := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	if access == (os.O_WRONLY | os.O_RDWR) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}

	canRead := access == os.O_RDONLY || access == os.O_RDWR
	canWrite := access == os.O_WRONLY || access == os.O_RDWR
	wantsMutate := canWrite || (flag&(os.O_CREATE|os.O_TRUNC)) != 0

	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("open", name); err != nil {
		return nil, err
	}
	if wantsMutate && d.readOnly {
		d.stats.InjectedErrors++
		return nil, &fs.PathError{Op: "open", Path: name, Err: ErrReadOnly}
	}

	id, in, lookupErr := d.volatile.lookup(cleaned)
	if lookupErr == nil {
		if flag&(os.O_CREATE|os.O_EXCL) == (os.O_CREATE | os.O_EXCL) {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrExist}
		}
		if in.isDir {
			if canWrite || flag&os.O_TRUNC != 0 {
				return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
			}
			d.openCount[id]++
			return &File{
				disk:    d,
				inodeID: id,
				path:    cleaned,
				bootGen: d.bootGen,
				isDir:   true,
				canRead: true,
			}, nil
		}
		if flag&os.O_TRUNC != 0 {
			if err := d.checkArmedPowerLossLocked("open", name); err != nil {
				return nil, err
			}
			d.truncateInodeLocked(in, 0, cleaned)
		}
		d.openCount[id]++
		return &File{
			disk:     d,
			inodeID:  id,
			path:     cleaned,
			bootGen:  d.bootGen,
			canRead:  canRead,
			canWrite: canWrite,
			append:   flag&os.O_APPEND != 0,
		}, nil
	}

	if flag&os.O_CREATE == 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	parentPath, base := splitParentBase(cleaned)
	parentID, parentIn, perr := d.volatile.lookup(parentPath)
	if perr != nil || !parentIn.isDir {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
		d.stats.InjectedErrors++
		return nil, &fs.PathError{Op: "open", Path: name, Err: ErrNoSpace}
	}
	if err := d.checkArmedPowerLossLocked("open", name); err != nil {
		return nil, err
	}
	return d.createFileInodeLocked(parentID, parentIn, base, cleaned, flag, perm), nil
}

func (d *Disk) releaseInodeRefLocked(id, bootGen uint64) {
	if bootGen != d.bootGen || d.openCount[id] <= 0 {
		return
	}
	d.openCount[id]--
	if d.openCount[id] == 0 {
		delete(d.openCount, id)
		d.gcVolatileIfUnlinkedLocked(id)
	}
}

func (d *Disk) createFileInodeLocked(parentID uint64, parentIn *diskInode, base, tracePath string, flag int, perm fs.FileMode) *File {
	access := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	canRead := access == os.O_RDONLY || access == os.O_RDWR
	canWrite := access == os.O_WRONLY || access == os.O_RDWR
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
	d.recordTraceLocked(DiskEventCreate, tracePath, fmt.Sprintf("ino=%d", newID))
	d.openCount[newID]++
	return &File{
		disk:     d,
		inodeID:  newID,
		path:     tracePath,
		bootGen:  d.bootGen,
		canRead:  canRead,
		canWrite: canWrite,
		append:   flag&os.O_APPEND != 0,
	}
}

func (d *Disk) renameEntryLocked(
	srcParentID uint64, srcParentIn *diskInode, srcBase string, srcID uint64, srcIn *diskInode,
	dstParentID uint64, dstParentIn *diskInode, dstBase string, victimID uint64,
	oldTrace, newTrace string,
) {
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
	d.recordTraceLocked(DiskEventRename, oldTrace, fmt.Sprintf("-> %s (ino=%d)", newTrace, srcID))
}

func (d *Disk) chmodInodeLocked(in *diskInode, mode fs.FileMode) {
	perm := mode & chmodModeMask
	if in.isDir {
		in.mode = fs.ModeDir | perm
	} else {
		in.mode = perm
	}
	seq := d.nextSeqLocked()
	in.modSeq = seq
	in.modeSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:         seq,
		kind:        jChmod,
		inodeID:     in.id,
		targetMode:  in.mode,
		targetIsDir: in.isDir,
	})
}

// ReadFile reads the entire contents of the named file.
func (d *Disk) ReadFile(name string) ([]byte, error) {
	f, err := d.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if f.isDir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	return io.ReadAll(f)
}

// WriteFile writes data to the named file, creating or truncating it (without calling Sync).
func (d *Disk) WriteFile(name string, data []byte, perm fs.FileMode) error {
	f, err := d.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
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

// Mkdir creates a single directory. Parent must already exist.
func (d *Disk) Mkdir(name string, perm fs.FileMode) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil || cleaned == "." {
		return &fs.PathError{Op: "mkdir", Path: name, Err: fs.ErrInvalid}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("mkdir", name); err != nil {
		return err
	}
	if _, _, err := d.volatile.lookup(cleaned); err == nil {
		return &fs.PathError{Op: "mkdir", Path: name, Err: fs.ErrExist}
	}
	parentPath, base := splitParentBase(cleaned)
	parentID, parentIn, err := d.volatile.lookup(parentPath)
	if err != nil || !parentIn.isDir {
		return &fs.PathError{Op: "mkdir", Path: name, Err: fs.ErrNotExist}
	}
	if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
		d.stats.InjectedErrors++
		return &fs.PathError{Op: "mkdir", Path: name, Err: ErrNoSpace}
	}
	if err := d.checkArmedPowerLossLocked("mkdir", name); err != nil {
		return err
	}
	d.mkdirOneLocked(parentID, parentIn, base, perm, cleaned)
	return nil
}

func (d *Disk) mkdirOneLocked(parentID uint64, parentIn *diskInode, base string, perm fs.FileMode, fullPath string) uint64 {
	mode := fs.ModeDir | perm.Perm()
	if perm.Perm() == 0 {
		mode = fs.ModeDir | 0o755
	}
	seq := d.nextSeqLocked()
	newID := d.nextInodeID
	d.nextInodeID++
	d.volatile.inodes[newID] = &diskInode{
		id:      newID,
		isDir:   true,
		mode:    mode,
		entries: make(map[string]uint64),
		modSeq:  seq,
		modeSeq: seq,
	}
	if parentIn.entries == nil {
		parentIn.entries = make(map[string]uint64)
	}
	parentIn.entries[base] = newID
	parentIn.modSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:         seq,
		kind:        jMkdir,
		parentID:    parentID,
		name:        base,
		targetID:    newID,
		targetMode:  mode,
		targetIsDir: true,
	})
	d.recordTraceLocked(DiskEventMkdir, fullPath, fmt.Sprintf("ino=%d", newID))
	return newID
}

// MkdirAll creates a directory along with any necessary parents, emitting one dir journal op per created parent.
func (d *Disk) MkdirAll(name string, perm fs.FileMode) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if cleaned == "." {
		return d.checkAliveLocked("mkdir", name)
	}
	if err := d.checkWritableLocked("mkdir", name); err != nil {
		return err
	}
	curID := rootInodeID
	cur := d.volatile.inodes[curID]
	parts := strings.Split(cleaned, "/")
	curPath := ""
	for _, part := range parts {
		if curPath == "" {
			curPath = part
		} else {
			curPath += "/" + part
		}
		if nextID, ok := cur.entries[part]; ok {
			nextIn := d.volatile.inodes[nextID]
			if nextIn == nil || !nextIn.isDir {
				return &fs.PathError{Op: "mkdir", Path: curPath, Err: fs.ErrExist}
			}
			curID = nextID
			cur = nextIn
			continue
		}
		if d.maxFiles > 0 && len(d.volatile.inodes) >= d.maxFiles {
			d.stats.InjectedErrors++
			return &fs.PathError{Op: "mkdir", Path: curPath, Err: ErrNoSpace}
		}
		if err := d.checkArmedPowerLossLocked("mkdir", curPath); err != nil {
			return err
		}
		newID := d.mkdirOneLocked(curID, cur, part, perm, curPath)
		curID = newID
		cur = d.volatile.inodes[newID]
	}
	return nil
}

// Remove removes a single file or empty directory.
// Open handles to a removed file remain usable until closed or invalidated by PowerLoss.
func (d *Disk) Remove(name string) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil || cleaned == "." {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrInvalid}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("remove", name); err != nil {
		return err
	}
	parentPath, base := splitParentBase(cleaned)
	parentID, parentIn, err := d.volatile.lookup(parentPath)
	if err != nil || !parentIn.isDir {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	targetID, ok := parentIn.entries[base]
	if !ok {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	targetIn := d.volatile.inodes[targetID]
	if targetIn != nil && targetIn.isDir && len(targetIn.entries) > 0 {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrExist}
	}
	if err := d.checkArmedPowerLossLocked("remove", name); err != nil {
		return err
	}
	d.removeEntryLocked(parentID, parentIn, base, targetID, cleaned)
	return nil
}

func (d *Disk) removeEntryLocked(parentID uint64, parentIn *diskInode, base string, targetID uint64, fullPath string) {
	seq := d.nextSeqLocked()
	delete(parentIn.entries, base)
	parentIn.modSeq = seq
	d.journal = append(d.journal, journalRec{
		seq:      seq,
		kind:     jRemove,
		parentID: parentID,
		name:     base,
		targetID: targetID,
	})
	d.gcVolatileIfUnlinkedLocked(targetID)
	d.recordTraceLocked(DiskEventRemove, fullPath, fmt.Sprintf("ino=%d", targetID))
}

// RemoveAll removes path and any children it contains (no-op if path does not exist).
func (d *Disk) RemoveAll(name string) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil || cleaned == "." {
		return &fs.PathError{Op: "removeall", Path: name, Err: fs.ErrInvalid}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("removeall", name); err != nil {
		return err
	}
	parts := strings.Split(cleaned, "/")
	curID := rootInodeID
	cur := d.volatile.inodes[curID]
	for _, part := range parts[:len(parts)-1] {
		if cur == nil {
			return nil
		}
		if !cur.isDir {
			return &fs.PathError{Op: "removeall", Path: name, Err: errNotDirectory}
		}
		childID, ok := cur.entries[part]
		if !ok {
			return nil
		}
		curID, cur = childID, d.volatile.inodes[childID]
	}
	if cur == nil {
		return nil
	}
	if !cur.isDir {
		return &fs.PathError{Op: "removeall", Path: name, Err: errNotDirectory}
	}
	base := parts[len(parts)-1]
	targetID, ok := cur.entries[base]
	if !ok {
		return nil
	}
	return d.removeSubtreeLocked(curID, cur, base, targetID, cleaned, map[uint64]bool{})
}

func (d *Disk) removeSubtreeLocked(parentID uint64, parentIn *diskInode, base string, targetID uint64, fullPath string, visited map[uint64]bool) error {
	if visited[targetID] {
		return nil
	}
	visited[targetID] = true
	targetIn := d.volatile.inodes[targetID]
	if targetIn != nil && targetIn.isDir && len(targetIn.entries) > 0 {
		names := make([]string, 0, len(targetIn.entries))
		for k := range targetIn.entries {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, childName := range names {
			childID := targetIn.entries[childName]
			if err := d.removeSubtreeLocked(targetID, targetIn, childName, childID, fullPath+"/"+childName, visited); err != nil {
				return err
			}
		}
	}
	if err := d.checkArmedPowerLossLocked("remove", fullPath); err != nil {
		return err
	}
	d.removeEntryLocked(parentID, parentIn, base, targetID, fullPath)
	return nil
}

// Rename atomically renames oldpath to newpath in a single journal record (replacing an existing
// regular file at newpath if present). Durable visibility requires SyncDir on the parent directory(ies).
func (d *Disk) Rename(oldpath, newpath string) error {
	oldClean, err := cleanDiskPath(oldpath)
	if err != nil || oldClean == "." {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrInvalid}
	}
	newClean, err := cleanDiskPath(newpath)
	if err != nil || newClean == "." {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrInvalid}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("rename", oldpath); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err.(*fs.PathError).Err}
	}
	srcParentPath, srcBase := splitParentBase(oldClean)
	srcParentID, srcParentIn, err := d.volatile.lookup(srcParentPath)
	if err != nil || !srcParentIn.isDir {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
	}
	srcID, ok := srcParentIn.entries[srcBase]
	if !ok {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
	}
	srcIn := d.volatile.inodes[srcID]
	if oldClean == newClean {
		return nil
	}
	dstParentPath, dstBase := splitParentBase(newClean)
	dstParentID, dstParentIn, err := d.volatile.lookup(dstParentPath)
	if err != nil || !dstParentIn.isDir {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
	}
	if srcIn.isDir && strings.HasPrefix(newClean, oldClean+"/") {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrInvalid}
	}
	var victimID uint64
	if existingID, exists := dstParentIn.entries[dstBase]; exists {
		existingIn := d.volatile.inodes[existingID]
		if existingIn != nil {
			if srcIn.isDir != existingIn.isDir {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrInvalid}
			}
			if existingIn.isDir && len(existingIn.entries) > 0 {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrExist}
			}
		}
		victimID = existingID
	}
	if err := d.checkArmedPowerLossLocked("rename", oldpath); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: ErrPowerLoss}
	}
	d.renameEntryLocked(srcParentID, srcParentIn, srcBase, srcID, srcIn, dstParentID, dstParentIn, dstBase, victimID, oldClean, newClean)
	return nil
}

// Stat returns FileInfo for the named file or directory.
func (d *Disk) Stat(name string) (fs.FileInfo, error) {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("stat", name); err != nil {
		return nil, err
	}
	_, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	_, base := splitParentBase(cleaned)
	if cleaned == "." {
		base = "."
	}
	return diskFileInfo{
		diskID:  d.diskID,
		inodeID: in.id,
		name:    base,
		size:    in.size,
		mode:    in.mode,
		modSeq:  in.modSeq,
		isDir:   in.isDir,
	}, nil
}

// ReadDir reads the named directory and returns its entries sorted lexicographically by name.
func (d *Disk) ReadDir(name string) ([]fs.DirEntry, error) {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("readdir", name); err != nil {
		return nil, err
	}
	_, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	if !in.isDir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	return d.readDirInodeLocked(in), nil
}

const chmodModeMask = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// Chmod updates the permission bits of the named file or directory and journals the metadata update.
func (d *Disk) Chmod(name string, mode fs.FileMode) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkWritableLocked("chmod", name); err != nil {
		return err
	}
	_, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: name, Err: err}
	}
	if err := d.checkArmedPowerLossLocked("chmod", name); err != nil {
		return err
	}
	d.chmodInodeLocked(in, mode)
	return nil
}

var errPatternHasSeparator = errors.New("pattern contains path separator")

func splitTempPattern(pattern string) (prefix, suffix string, err error) {
	if strings.ContainsRune(pattern, '/') || (os.PathSeparator != '/' && strings.ContainsRune(pattern, os.PathSeparator)) {
		return "", "", errPatternHasSeparator
	}
	if idx := strings.LastIndexByte(pattern, '*'); idx >= 0 {
		return pattern[:idx], pattern[idx+1:], nil
	}
	return pattern, "", nil
}

// CreateTemp creates a new file in dir using a deterministic monotonic suffix (no randomness)
// so replay tokens remain 100% deterministic. When dir is empty, "." is used.
func (d *Disk) CreateTemp(dir, pattern string) (*File, error) {
	if dir == "" {
		dir = "."
	}
	prefix, suffix, err := splitTempPattern(pattern)
	if err != nil {
		return nil, &fs.PathError{Op: "createtemp", Path: pattern, Err: err}
	}
	for range 10000 {
		d.mu.Lock()
		d.tempSeq++
		seq := d.tempSeq
		d.mu.Unlock()
		name := fmt.Sprintf("%s%08d%s", prefix, seq, suffix)
		full := path.Join(dir, name)
		f, err := d.OpenFile(full, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return nil, err
	}
	return nil, &fs.PathError{Op: "createtemp", Path: path.Join(dir, prefix), Err: fs.ErrExist}
}

// MkdirTemp creates a new directory in dir using a deterministic monotonic suffix (no randomness).
// When dir is empty, "." is used.
func (d *Disk) MkdirTemp(dir, pattern string) (string, error) {
	if dir == "" {
		dir = "."
	}
	prefix, suffix, err := splitTempPattern(pattern)
	if err != nil {
		return "", &fs.PathError{Op: "mkdirtemp", Path: pattern, Err: err}
	}
	for range 10000 {
		d.mu.Lock()
		d.tempSeq++
		seq := d.tempSeq
		d.mu.Unlock()
		name := fmt.Sprintf("%s%08d%s", prefix, seq, suffix)
		full := path.Join(dir, name)
		err := d.Mkdir(full, 0o700)
		if err == nil {
			return full, nil
		}
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return "", err
	}
	return "", &fs.PathError{Op: "mkdirtemp", Path: path.Join(dir, prefix), Err: fs.ErrExist}
}

func (d *Disk) readDirInodeLocked(in *diskInode) []fs.DirEntry {
	names := make([]string, 0, len(in.entries))
	for k := range in.entries {
		names = append(names, k)
	}
	slices.Sort(names)
	out := make([]fs.DirEntry, 0, len(names))
	for _, nm := range names {
		cid := in.entries[nm]
		cin := d.volatile.inodes[cid]
		if cin == nil {
			continue
		}
		out = append(out, diskDirEntry{
			info: diskFileInfo{
				diskID:  d.diskID,
				inodeID: cid,
				name:    nm,
				size:    cin.size,
				mode:    cin.mode,
				modSeq:  cin.modSeq,
				isDir:   cin.isDir,
			},
		})
	}
	return out
}

// FilePaths returns all currently linked regular file paths in deterministic lexicographical order.
func (d *Disk) FilePaths() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	visited := make(map[uint64]bool)
	var walk func(id uint64, prefix string)
	walk = func(id uint64, prefix string) {
		if visited[id] {
			return
		}
		visited[id] = true
		in := d.volatile.inodes[id]
		if in == nil || !in.isDir {
			return
		}
		names := make([]string, 0, len(in.entries))
		for k := range in.entries {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, nm := range names {
			cid := in.entries[nm]
			cin := d.volatile.inodes[cid]
			if cin == nil {
				continue
			}
			p := nm
			if prefix != "" {
				p = prefix + "/" + nm
			}
			if cin.isDir {
				walk(cid, p)
			} else {
				out = append(out, p)
			}
		}
	}
	walk(rootInodeID, "")
	return out
}

// SyncDir flushes pending directory entry mutations for the named directory (plus their
// transitive metadata dependency closure) to durable storage.
// SyncDir does NOT flush file data writes; call File.Sync() on each file explicitly.
func (d *Disk) SyncDir(name string) error {
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return &fs.PathError{Op: "syncdir", Path: name, Err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("syncdir", name); err != nil {
		return err
	}
	dirID, in, err := d.volatile.lookup(cleaned)
	if err != nil {
		return &fs.PathError{Op: "syncdir", Path: name, Err: err}
	}
	if !in.isDir {
		return &fs.PathError{Op: "syncdir", Path: name, Err: fs.ErrInvalid}
	}
	if err := d.checkArmedPowerLossLocked("syncdir", name); err != nil {
		return err
	}
	return d.syncDirInodeLocked(dirID, cleaned)
}

func (d *Disk) syncDirInodeLocked(dirID uint64, displayPath string) error {
	if err := d.consumeSyncFaultLocked("syncdir", displayPath); err != nil {
		if d.fsyncFailMode == FsyncClearDirty {
			d.dropDirJournalLocked(dirID)
		}
		return err
	}
	d.flushDirJournalLocked(dirID)
	d.stats.DirSyncs++
	d.recordTraceLocked(DiskEventDirSync, displayPath, fmt.Sprintf("ino=%d", dirID))
	return nil
}

// SyncAll flushes all pending file data, size, and directory metadata updates to durable storage.
func (d *Disk) SyncAll() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkAliveLocked("syncall", "."); err != nil {
		return err
	}
	if err := d.checkArmedPowerLossLocked("syncall", "."); err != nil {
		return err
	}
	if err := d.consumeSyncFaultLocked("syncall", "."); err != nil {
		if d.fsyncFailMode == FsyncClearDirty {
			d.journal = nil
		}
		return err
	}
	for _, rec := range d.journal {
		applyRecToState(&d.durable, rec, d.sectorSize, 0)
	}
	d.journal = nil
	gcUnreachableInodes(&d.durable)
	d.stats.Syncs++
	d.stats.DirSyncs++
	d.recordTraceLocked(DiskEventSyncAll, ".", "")
	return nil
}

// AsFS returns a standard io/fs.FS view (implementing fs.StatFS, fs.ReadDirFS, and fs.ReadFileFS)
// suitable for read-only consumers and testing/fstest.TestFS conformance verification.
func (d *Disk) AsFS() fs.FS {
	return diskFSAdapter{disk: d}
}

type diskFSAdapter struct {
	disk *Disk
}

func (a diskFSAdapter) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	f, err := a.disk.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (a diskFSAdapter) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	return a.disk.Stat(name)
}

func (a diskFSAdapter) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	return a.disk.ReadDir(name)
}

func (a diskFSAdapter) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	return a.disk.ReadFile(name)
}

var (
	_ fs.FS         = diskFSAdapter{}
	_ fs.StatFS     = diskFSAdapter{}
	_ fs.ReadDirFS  = diskFSAdapter{}
	_ fs.ReadFileFS = diskFSAdapter{}
)
