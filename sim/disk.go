package sim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/homun/internal/collections"
)

const (
	defaultDiskSectorSize  = 4096
	minDiskSectorSize      = 8
	defaultDiskTraceEvents = 1024
	rootInodeID            = uint64(1)
)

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
	// Leave nil for standalone disk tests (At stays 0 and text output omits timestamps).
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
		for k, v := range in.sectors {
			cp.sectors[k] = v // CoW: callers must allocate fresh slice before mutating
		}
	}
	if len(in.entries) > 0 {
		cp.entries = make(map[string]uint64, len(in.entries))
		for k, v := range in.entries {
			cp.entries[k] = v
		}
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
	sectorSize     int
	maxFiles       int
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
		sectorSize:     sec,
		maxFiles:       cfg.MaxFiles,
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
	for _, part := range strings.Split(cleaned, "/") {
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

func (d *Disk) gcVolatileIfUnlinkedLocked(id uint64) {
	if id == rootInodeID || d.openCount[id] > 0 {
		return
	}
	// Check if id is still linked anywhere in volatile dir tree.
	if isReachableInState(d.volatile, id) {
		return
	}
	delete(d.volatile.inodes, id)
}

func isReachableInState(st diskState, target uint64) bool {
	if target == rootInodeID {
		return true
	}
	queue := []uint64{rootInodeID}
	seen := map[uint64]bool{rootInodeID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		in := st.inodes[cur]
		if in == nil || !in.isDir {
			continue
		}
		for _, childID := range in.entries {
			if childID == target {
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

	mode := perm.Perm()
	if mode == 0 {
		mode = 0o644
	}
	seq := d.nextSeqLocked()
	newID := d.nextInodeID
	d.nextInodeID++
	newIn := &diskInode{
		id:      newID,
		mode:    mode,
		modSeq:  seq,
		modeSeq: seq,
	}
	d.volatile.inodes[newID] = newIn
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
	d.recordTraceLocked(DiskEventCreate, cleaned, fmt.Sprintf("ino=%d", newID))
	d.openCount[newID]++
	return &File{
		disk:     d,
		inodeID:  newID,
		path:     cleaned,
		bootGen:  d.bootGen,
		canRead:  canRead,
		canWrite: canWrite,
		append:   flag&os.O_APPEND != 0,
	}, nil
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
	parentPath, base := splitParentBase(cleaned)
	parentID, parentIn, err := d.volatile.lookup(parentPath)
	if err != nil || !parentIn.isDir {
		return nil
	}
	targetID, ok := parentIn.entries[base]
	if !ok {
		return nil
	}
	return d.removeSubtreeLocked(parentID, parentIn, base, targetID, cleaned, map[uint64]bool{})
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
	d.recordTraceLocked(DiskEventRename, oldClean, fmt.Sprintf("-> %s (ino=%d)", newClean, srcID))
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
		name:   base,
		size:   in.size,
		mode:   in.mode,
		modSeq: in.modSeq,
		isDir:  in.isDir,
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
				name:   nm,
				size:   cin.size,
				mode:   cin.mode,
				modSeq: cin.modSeq,
				isDir:  cin.isDir,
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
	want := int64(len(p))
	if want > avail {
		want = avail
	}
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
		name:   base,
		size:   in.size,
		mode:   in.mode,
		modSeq: in.modSeq,
		isDir:  in.isDir,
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
	_ fs.FS          = diskFSAdapter{}
	_ fs.StatFS      = diskFSAdapter{}
	_ fs.ReadDirFS   = diskFSAdapter{}
	_ fs.ReadFileFS  = diskFSAdapter{}
	_ fs.ReadDirFile = (*File)(nil)
	_ io.ReaderAt    = (*File)(nil)
	_ io.WriterAt    = (*File)(nil)
	_ io.Seeker      = (*File)(nil)
)

// deterministicEpoch anchors FileInfo.ModTime to logical op sequences (never wall clock).
var deterministicEpoch = time.Unix(1_700_000_000, 0).UTC()

type diskFileInfo struct {
	name   string
	size   int64
	mode   fs.FileMode
	modSeq uint64
	isDir  bool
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
