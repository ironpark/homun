package sim

import (
	"fmt"
	"io/fs"
	"iter"
	"slices"

	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/internal/tracesite"
)

// CrashPlan parameterizes a deterministic power-loss crash projection over the pending dirty journal.
//
// All fields are monotone integers with zero value = CrashDropAllDirty (discard all un-fsynced
// writes and directory mutations), ensuring Choice-Tape shortlex shrinking naturally converges
// to the simplest crash schedule without enum mode jumps:
//   - Keep == 0: persist 0 pending records (pure DropAllDirty).
//   - Keep > 0: persist the first min(Keep, len(journal)) pending records in sequence order.
//   - Skip > 0 (when Keep > 0): omit kept record (Skip-1)%Keep (plus any later dependent metadata
//     or post-truncate writes), modeling out-of-order persistence.
//   - Torn > 0: partially persist the first unkept data write record (persisting its new size and
//     its leading torn prefix over prior bytes, leaving the tail as old bytes or zeros).
type CrashPlan struct {
	Keep int
	Skip int
	Torn int
}

// String formats plan concisely for logs and counterexample reports.
func (p CrashPlan) String() string {
	if p.Keep == 0 && p.Skip == 0 && p.Torn == 0 {
		return "drop-all-dirty"
	}
	return fmt.Sprintf("keep=%d skip=%d torn=%d", p.Keep, p.Skip, p.Torn)
}

// CrashReport summarizes the resolved projection produced by PowerLoss or CloneAfterPowerLoss.
type CrashReport struct {
	Plan       CrashPlan
	TotalDirty int
	Kept       int
	Dropped    int
	SkippedIdx int // -1 if none
	TornIdx    int // -1 if none
	TornBytes  int
}

// String returns a human-readable summary of what survived the simulated power loss.
func (r CrashReport) String() string {
	if r.TotalDirty == 0 {
		return "clean (0 dirty)"
	}
	s := fmt.Sprintf("kept %d/%d", r.Kept, r.TotalDirty)
	if r.SkippedIdx >= 0 {
		s += fmt.Sprintf(" skip=#%d", r.SkippedIdx)
	}
	if r.TornIdx >= 0 && r.TornBytes > 0 {
		s += fmt.Sprintf(" tore=#%d(%dB)", r.TornIdx, r.TornBytes)
	}
	return s
}

func isDirJournalKind(k journalKind) bool {
	return k == jCreate || k == jMkdir || k == jRemove || k == jRename
}

func dirRecTouchesDir(rec journalRec, dirID uint64) bool {
	if !isDirJournalKind(rec.kind) {
		return false
	}
	return rec.parentID == dirID || (rec.kind == jRename && rec.dstParentID == dirID)
}

// dirRecDependsOn reports whether later directory op b depends on earlier directory op a.
func dirRecDependsOn(a, b journalRec) bool {
	if !isDirJournalKind(a.kind) || !isDirJournalKind(b.kind) {
		return false
	}
	// Ancestor directory creation or reparenting dependency.
	if (a.kind == jMkdir || (a.kind == jRename && a.targetIsDir)) &&
		(a.targetID == b.parentID || (b.kind == jRename && a.targetID == b.dstParentID)) {
		return true
	}
	// Serialize directory renames so arbitrary-depth reparenting can never form disconnected cycles.
	if a.kind == jRename && a.targetIsDir && b.kind == jRename && b.targetIsDir {
		return true
	}
	// Emptying a directory must precede removing that directory.
	if b.kind == jRemove && (a.parentID == b.targetID || (a.kind == jRename && a.dstParentID == b.targetID)) {
		return true
	}
	// Victim lifecycle: emptying/modifying a victim directory must stay ordered with its replacement.
	if b.kind == jRename && b.victimID != 0 &&
		(a.targetID == b.victimID || a.parentID == b.victimID || (a.kind == jRename && a.dstParentID == b.victimID)) {
		return true
	}
	if a.kind == jRename && a.victimID != 0 &&
		(b.targetID == a.victimID || b.parentID == a.victimID || (b.kind == jRename && b.dstParentID == a.victimID)) {
		return true
	}
	// Same target inode lifecycle dependency (create/mkdir/rename before remove/rename).
	if a.targetID != 0 && a.targetID == b.targetID {
		return true
	}
	// Shared (dirID, name) key dependency.
	type dirKey struct {
		dir  uint64
		name string
	}
	aKeys := [2]dirKey{{a.parentID, a.name}}
	aLen := 1
	if a.kind == jRename {
		aKeys[1] = dirKey{a.dstParentID, a.dstName}
		aLen = 2
	}
	bKeys := [2]dirKey{{b.parentID, b.name}}
	bLen := 1
	if b.kind == jRename {
		bKeys[1] = dirKey{b.dstParentID, b.dstName}
		bLen = 2
	}
	for i := range aLen {
		for j := range bLen {
			if aKeys[i] == bKeys[j] {
				return true
			}
		}
	}
	return false
}

// recDependsOn reports whether later journal record b depends on earlier journal record a
// such that omitting a requires omitting b to keep filesystem invariants sound.
func recDependsOn(a, b journalRec) bool {
	if dirRecDependsOn(a, b) {
		return true
	}
	// Fence writes across truncate generations on the same inode so omitting a truncate
	// does not replay post-truncate writes out of generation order.
	if a.kind == jTruncate && (b.kind == jWrite || b.kind == jTruncate) && a.inodeID == b.inodeID && b.truncGen >= a.truncGen {
		return true
	}
	return false
}

// collectDirClosure returns a boolean mask of journal entries that must be flushed together
// when syncing directory dirID (including transitive metadata dependencies).
func collectDirClosure(journal []journalRec, dirID uint64) []bool {
	selected := make([]bool, len(journal))
	for i, rec := range journal {
		if dirRecTouchesDir(rec, dirID) {
			selected[i] = true
		}
	}
	// Backward transitive closure over metadata dependencies.
	for i, rec := range slices.Backward(journal) {
		if !selected[i] {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if !selected[j] && dirRecDependsOn(journal[j], rec) {
				selected[j] = true
			}
		}
	}
	return selected
}

// collectDirForwardClosure returns a boolean mask of journal entries that must be dropped
// together when syncing directory dirID fails under FsyncClearDirty: every dir record touching
// dirID plus any later dir record that depends on a dropped record (forward transitive closure).
// Earlier records in unrelated ancestor directories are preserved.
func collectDirForwardClosure(journal []journalRec, dirID uint64) []bool {
	dropped := make([]bool, len(journal))
	for i, rec := range journal {
		if dirRecTouchesDir(rec, dirID) {
			dropped[i] = true
		}
	}
	for j := range journal {
		if dropped[j] || !isDirJournalKind(journal[j].kind) {
			continue
		}
		for prev := 0; prev < j; prev++ {
			if dropped[prev] && dirRecDependsOn(journal[prev], journal[j]) {
				dropped[j] = true
				break
			}
		}
	}
	return dropped
}

func (d *Disk) flushDirJournalLocked(dirID uint64) {
	selected := collectDirClosure(d.journal, dirID)
	for i, rec := range d.journal {
		if rec.kind == jChmod && rec.inodeID == dirID {
			selected[i] = true
		}
	}
	rem := d.journal[:0]
	for i, rec := range d.journal {
		if selected[i] {
			applyRecToState(&d.durable, rec, d.sectorSize, 0)
		} else {
			rem = append(rem, rec)
		}
	}
	clear(d.journal[len(rem):])
	d.journal = rem
}

func (d *Disk) dropDirJournalLocked(dirID uint64) {
	dropped := collectDirForwardClosure(d.journal, dirID)
	for i, rec := range d.journal {
		if rec.kind == jChmod && rec.inodeID == dirID {
			dropped[i] = true
		}
	}
	rem := d.journal[:0]
	for i, rec := range d.journal {
		if !dropped[i] {
			rem = append(rem, rec)
		}
	}
	clear(d.journal[len(rem):])
	d.journal = rem
}

func (d *Disk) flushInodeDataJournalLocked(liveIn *diskInode) {
	rem := d.journal[:0]
	flushed := false
	for _, rec := range d.journal {
		if (rec.kind == jWrite || rec.kind == jTruncate || rec.kind == jChmod) && rec.inodeID == liveIn.id {
			applyRecToState(&d.durable, rec, d.sectorSize, 0)
			flushed = true
		} else {
			rem = append(rem, rec)
		}
	}
	clear(d.journal[len(rem):])
	d.journal = rem
	// Preserve custom file mode (including 0o000 / 0o600 / special bits) and ensure even a
	// 0-byte created file synced before SyncDir has a durable inode shell with its real mode.
	if durIn, exists := d.durable.inodes[liveIn.id]; exists {
		durIn.mode = liveIn.mode
		if liveIn.modSeq > durIn.modSeq {
			durIn.modSeq = liveIn.modSeq
		}
		if liveIn.modeSeq > durIn.modeSeq {
			durIn.modeSeq = liveIn.modeSeq
		}
	} else if !flushed {
		d.durable.inodes[liveIn.id] = &diskInode{
			id:      liveIn.id,
			mode:    liveIn.mode,
			modSeq:  liveIn.modSeq,
			modeSeq: liveIn.modeSeq,
		}
	}
}

func (d *Disk) dropInodeDataJournalLocked(inodeID uint64) {
	rem := d.journal[:0]
	for _, rec := range d.journal {
		if (rec.kind == jWrite || rec.kind == jTruncate || rec.kind == jChmod) && rec.inodeID == inodeID {
			continue
		}
		rem = append(rem, rec)
	}
	clear(d.journal[len(rem):])
	d.journal = rem
}

// applyRecToState applies one journal record onto st. If tornBytes > 0 for jWrite,
// only the leading tornBytes of rec.data are written while rec.newSize is still applied
// (leaving trailing bytes as prior sector content or zeros).
func applyRecToState(st *diskState, rec journalRec, sectorSize int, tornBytes int) {
	ensureInode := func(id uint64, isDir bool, mode fs.FileMode) *diskInode {
		in := st.inodes[id]
		if in == nil {
			if mode == 0 {
				if isDir {
					mode = fs.ModeDir | 0o755
				} else {
					mode = 0o644
				}
			}
			in = &diskInode{
				id:    id,
				isDir: isDir,
				mode:  mode,
			}
			if isDir {
				in.entries = make(map[string]uint64)
			}
			st.inodes[id] = in
		}
		return in
	}

	switch rec.kind {
	case jWrite:
		in := ensureInode(rec.inodeID, false, 0o644)
		data := rec.data
		if tornBytes > 0 && tornBytes < len(data) {
			data = data[:tornBytes]
		}
		writeBytesToInode(in, rec.off, data, rec.newSize, sectorSize, rec.seq)
		if rec.truncGen > in.truncGen {
			in.truncGen = rec.truncGen
		}
	case jTruncate:
		in := ensureInode(rec.inodeID, false, 0o644)
		applyTruncateToInode(in, rec.newSize, sectorSize, rec.seq)
		if rec.truncGen > in.truncGen {
			in.truncGen = rec.truncGen
		}
	case jChmod:
		in := ensureInode(rec.inodeID, rec.targetIsDir, rec.targetMode)
		if rec.seq >= in.modeSeq {
			in.mode = rec.targetMode
			in.modeSeq = rec.seq
			if rec.seq > in.modSeq {
				in.modSeq = rec.seq
			}
		}
	case jCreate:
		parent := st.inodes[rec.parentID]
		if parent == nil || !parent.isDir {
			return
		}
		in := ensureInode(rec.targetID, false, rec.targetMode)
		if rec.targetMode != 0 && (in.modeSeq == 0 || rec.seq >= in.modeSeq) {
			in.mode = rec.targetMode
			in.modeSeq = rec.seq
			if rec.seq > in.modSeq {
				in.modSeq = rec.seq
			}
		}
		if parent.entries == nil {
			parent.entries = make(map[string]uint64)
		}
		parent.entries[rec.name] = rec.targetID
		parent.modSeq = rec.seq
	case jMkdir:
		parent := st.inodes[rec.parentID]
		if parent == nil || !parent.isDir {
			return
		}
		in := ensureInode(rec.targetID, true, rec.targetMode)
		if rec.targetMode != 0 && (in.modeSeq == 0 || rec.seq >= in.modeSeq) {
			in.mode = rec.targetMode
			in.modeSeq = rec.seq
			if rec.seq > in.modSeq {
				in.modSeq = rec.seq
			}
		}
		if parent.entries == nil {
			parent.entries = make(map[string]uint64)
		}
		parent.entries[rec.name] = rec.targetID
		parent.modSeq = rec.seq
	case jRemove:
		parent := st.inodes[rec.parentID]
		if parent == nil || !parent.isDir {
			return
		}
		delete(parent.entries, rec.name)
		parent.modSeq = rec.seq
	case jRename:
		srcParent := st.inodes[rec.parentID]
		dstParent := st.inodes[rec.dstParentID]
		if srcParent == nil || !srcParent.isDir || dstParent == nil || !dstParent.isDir {
			return
		}
		// Require the source entry to still refer to rec.targetID in st so a follow-up rename
		// after an earlier FsyncClearDirty drop cannot duplicate-link or resurrect dropped files.
		if curID, ok := srcParent.entries[rec.name]; !ok || curID != rec.targetID {
			return
		}
		// For directory renames, refuse moves into targetID's own subtree (prevents cycles).
		if rec.targetIsDir && isInSubtree(st, rec.targetID, rec.dstParentID) {
			return
		}
		in := ensureInode(rec.targetID, rec.targetIsDir, rec.targetMode)
		if rec.targetMode != 0 && in.modeSeq == 0 {
			in.mode = rec.targetMode
		}
		delete(srcParent.entries, rec.name)
		if dstParent.entries == nil {
			dstParent.entries = make(map[string]uint64)
		}
		dstParent.entries[rec.dstName] = rec.targetID
		srcParent.modSeq = rec.seq
		dstParent.modSeq = rec.seq
	}
}

// isInSubtree reports whether candidateID equals rootID or is reachable from rootID in st.
func isInSubtree(st *diskState, rootID, candidateID uint64) bool {
	if rootID == candidateID {
		return true
	}
	found := false
	walkReachableInodes(st, rootID, func(id uint64) bool {
		if id == candidateID {
			found = true
			return false
		}
		return true
	})
	return found
}

func gcUnreachableInodes(st *diskState) {
	reachable := make(map[uint64]struct{}, len(st.inodes))
	walkReachableInodes(st, rootInodeID, func(id uint64) bool {
		reachable[id] = struct{}{}
		return true
	})
	for id := range st.inodes {
		if _, ok := reachable[id]; !ok {
			delete(st.inodes, id)
		}
	}
}

func walkReachableInodes(st *diskState, startID uint64, visit func(id uint64) bool) {
	visited := collections.NewSet[uint64](8)
	visited.Add(startID)
	var queue collections.Queue[uint64]
	queue.Push(startID)
	for {
		cur, ok := queue.Pop()
		if !ok {
			return
		}
		if !visit(cur) {
			return
		}
		in := st.inodes[cur]
		if in == nil || !in.isDir {
			continue
		}
		for _, childID := range in.entries {
			if visited.Add(childID) {
				queue.Push(childID)
			}
		}
	}
}

// projectState is the single pure recovery projection shared identically by PowerLoss,
// ArmPowerLoss/Reboot, CloneAfterPowerLoss, and CrashStates.
// It never mutates durable or journal, and always produces a self-consistent filesystem
// with unreachable inodes garbage-collected.
func projectState(durable diskState, journal []journalRec, sectorSize int, plan CrashPlan) (diskState, CrashReport) {
	st := durable.clone()
	n := len(journal)
	rep := CrashReport{
		Plan:       plan,
		TotalDirty: n,
		SkippedIdx: -1,
		TornIdx:    -1,
	}
	if n == 0 {
		gcUnreachableInodes(&st)
		return st, rep
	}

	keep := min(max(plan.Keep, 0), n)
	selected := make([]bool, n)
	for i := range keep {
		selected[i] = true
	}

	// Out-of-order omission: omit one kept record plus any later records depending on it.
	if plan.Skip > 0 && keep > 0 {
		skipIdx := (plan.Skip - 1) % keep
		rep.SkippedIdx = skipIdx
		selected[skipIdx] = false
		omitted := make([]bool, n)
		omitted[skipIdx] = true
		for j := skipIdx + 1; j < keep; j++ {
			if !selected[j] {
				continue
			}
			for prev := skipIdx; prev < j; prev++ {
				if omitted[prev] && recDependsOn(journal[prev], journal[j]) {
					selected[j] = false
					omitted[j] = true
					break
				}
			}
		}
	}

	keptCount := 0
	for i, rec := range journal {
		if selected[i] {
			applyRecToState(&st, rec, sectorSize, 0)
			keptCount++
		}
	}

	// Torn write: partially apply the first eligible unkept data write at or after keep,
	// skipping writes that depend on an earlier unselected record (e.g. truncate fence).
	if plan.Torn > 0 {
		for i := keep; i < n; i++ {
			rec := journal[i]
			if selected[i] || rec.kind != jWrite || len(rec.data) <= 1 {
				continue
			}
			blocked := false
			for prev := 0; prev < i; prev++ {
				if !selected[prev] && recDependsOn(journal[prev], rec) {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			tornBytes := computeTornBytes(len(rec.data), sectorSize, plan.Torn)
			if tornBytes > 0 && tornBytes < len(rec.data) {
				applyRecToState(&st, rec, sectorSize, tornBytes)
				rep.TornIdx = i
				rep.TornBytes = tornBytes
			}
			break
		}
	}

	gcUnreachableInodes(&st)
	if rep.TornIdx >= 0 {
		if _, alive := st.inodes[journal[rep.TornIdx].inodeID]; !alive {
			rep.TornIdx = -1
			rep.TornBytes = 0
		}
	}
	rep.Kept = keptCount
	rep.Dropped = n - keptCount
	return st, rep
}

func computeTornBytes(writeLen, sectorSize, torn int) int {
	if writeLen <= 1 || torn <= 0 {
		return 0
	}
	if writeLen > sectorSize {
		// Sector-aligned torn prefix for multi-sector writes (guarded against int overflow).
		maxUnits := (writeLen - 1) / sectorSize
		if torn >= maxUnits {
			return maxUnits * sectorSize
		}
		return torn * sectorSize
	}
	// Sub-sector byte prefix for small frames (e.g. WAL records smaller than SectorSize).
	if torn >= writeLen {
		return writeLen - 1
	}
	return torn
}

// PowerLoss immediately crashes and reboots the disk according to plan:
//   - Projects durable + selected pending journal records via the single pure recovery rule.
//   - Replaces both durable and volatile planes with the recovered image and clears the journal.
//   - If an armed mid-operation power loss already captured a pending crash image, installs that
//     captured image directly (ignoring plan) without double-counting PowerLoss stats.
//   - Increments bootGen so all previously opened *File handles immediately fail with ErrFileClosed.
//   - Clears armed/one-shot faults (sticky ReadOnly and CapacityBytes persist across reboot).
func (d *Disk) PowerLoss(plan CrashPlan) CrashReport {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.dead && d.pendingCrash != nil {
		// An armed mid-operation power loss already captured the crash image and recorded
		// its PowerLoss stats; install that exact pending image without double-counting.
		rep := d.pendingReport
		d.installArmedCrashLocked()
		return rep
	}

	projected, rep := projectState(d.durable, d.journal, d.sectorSize, plan)
	d.installRecoveredLocked(projected, rep)
	return rep
}

func (d *Disk) installArmedCrashLocked() {
	st := *d.pendingCrash
	d.durable = st.clone()
	d.volatile = st
	d.journal = nil
	clear(d.openCount)
	d.bootGen++
	d.dead = false
	d.pendingCrash = nil
	d.pendingReport = CrashReport{}
	d.armedCrash = nil
	d.failWrite = nil
	d.failSync = nil
	d.failRead = nil
	d.recordTraceLocked(DiskEventReboot, ".", fmt.Sprintf("boot=%d", d.bootGen))
}

func (d *Disk) installRecoveredLocked(projected diskState, rep CrashReport) {
	d.durable = projected.clone()
	d.volatile = projected
	d.journal = nil
	clear(d.openCount)
	d.bootGen++
	d.dead = false
	d.pendingCrash = nil
	d.armedCrash = nil
	d.failWrite = nil
	d.failSync = nil
	d.failRead = nil
	d.stats.PowerLosses++
	d.stats.DroppedDirtyOps += rep.Dropped
	if rep.TornBytes > 0 {
		d.stats.TornWrites++
	}
	d.recordTraceLocked(DiskEventPowerLoss, ".", rep.String())
}

// ArmPowerLoss schedules an intra-operation power loss after `after` mutating disk operations
// (`after == 0` triggers on the very next mutating call). When triggered, Disk snapshots the
// crash image according to plan and fails all subsequent operations with ErrPowerLoss until
// Reboot() is called. Re-arming replaces any previously armed power loss.
func (d *Disk) ArmPowerLoss(after int, plan CrashPlan) {
	if after < 0 {
		panic("sim.Disk.ArmPowerLoss: after must not be negative")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.armedCrash = &armedPowerLoss{remaining: after, plan: plan}
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("arm_power_loss(after=%d, %s)", after, plan))
}

// Reboot remounts the disk after an armed power loss (installing the captured crash image,
// incrementing bootGen, and clearing dead/one-shot fault state). If the disk is not dead,
// Reboot performs a clean crash-drop of un-fsynced dirty records (PowerLoss(CrashPlan{})).
func (d *Disk) Reboot() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.dead && d.pendingCrash != nil {
		d.installArmedCrashLocked()
		return
	}
	projected, rep := projectState(d.durable, d.journal, d.sectorSize, CrashPlan{})
	d.installRecoveredLocked(projected, rep)
}

// CloneAfterPowerLoss returns a brand-new, fully isolated Disk representing the exact post-crash
// image produced by plan without mutating the live Disk, consuming faults, or recording stats/traces.
// The returned clone intentionally clears Clock (clock = nil) so recovery inspection on clones is
// fully isolated from the live simulation's virtual clock and safe to inspect after bubble exit.
func (d *Disk) CloneAfterPowerLoss(plan CrashPlan) (*Disk, CrashReport) {
	d.mu.Lock()
	var (
		projected diskState
		rep       CrashReport
	)
	if d.dead && d.pendingCrash != nil {
		// Match PowerLoss/Reboot exactly when an armed power loss has already captured the image.
		projected = d.pendingCrash.clone()
		rep = d.pendingReport
	} else {
		projected, rep = projectState(d.durable, d.journal, d.sectorSize, plan)
	}
	clone := newIsolatedDiskClone(projected, d.sectorSize, d.maxFiles, d.maxTraceEvents, d.fsyncFailMode, d.opSeq, d.nextInodeID, d.capacityBytes)
	d.mu.Unlock()
	return clone, rep
}

func newIsolatedDiskClone(projected diskState, sec, maxFiles, maxTrace int, fsyncMode FsyncFailMode, opSeq, nextIno uint64, capBytes int64) *Disk {
	return &Disk{
		diskID:         nextDiskID.Add(1),
		sectorSize:     sec,
		maxFiles:       maxFiles,
		traceSites:     tracesite.New(),
		maxTraceEvents: maxTrace,
		fsyncFailMode:  fsyncMode,
		// Clones intentionally omit clock so oracle/recovery reads never invoke a live bubble clock.
		clock:         nil,
		bootGen:       1,
		opSeq:         opSeq,
		nextInodeID:   nextIno,
		durable:       projected.clone(),
		volatile:      projected,
		openCount:     make(map[uint64]int),
		capacityBytes: capBytes,
	}
}

// CrashStates returns a Go 1.27 iterator yielding bounded-exhaustive post-crash snapshots of the
// current pending journal without mutating the live Disk or consuming Choice-Tape draws.
// Ideal for verifying crash-consistency inside stateful.Config.CheckInvariant.
//
// Yields:
//  1. CrashPlan{} (DropAllDirty)
//  2. Every prefix CrashPlan{Keep: k} for k = 1..len(journal)
//  3. Torn writes CrashPlan{Keep: k, Torn: 1} at unkept data write boundaries
//
// Stops after maxStates snapshots (defaults to 64 when maxStates <= 0).
func (d *Disk) CrashStates(maxStates int) iter.Seq2[CrashPlan, *Disk] {
	if maxStates <= 0 {
		maxStates = 64
	}
	// Snapshot durable + journal once so iterating is completely isolated from live mutations.
	d.mu.Lock()
	var (
		armedSnap   *diskState
		armedPlan   CrashPlan
		durableSnap diskState
		journalSnap []journalRec
	)
	if d.dead && d.pendingCrash != nil {
		cp := d.pendingCrash.clone()
		armedSnap = &cp
		armedPlan = d.pendingReport.Plan
	} else {
		durableSnap = d.durable.clone()
		journalSnap = make([]journalRec, len(d.journal))
		copy(journalSnap, d.journal)
	}
	sec := d.sectorSize
	maxFiles := d.maxFiles
	maxTrace := d.maxTraceEvents
	fsyncMode := d.fsyncFailMode
	nextIno := d.nextInodeID
	opSeq := d.opSeq
	capBytes := d.capacityBytes
	d.mu.Unlock()

	wrapState := func(projected diskState) *Disk {
		return newIsolatedDiskClone(projected, sec, maxFiles, maxTrace, fsyncMode, opSeq, nextIno, capBytes)
	}

	if armedSnap != nil {
		return func(yield func(CrashPlan, *Disk) bool) {
			yield(armedPlan, wrapState(armedSnap.clone()))
		}
	}

	buildClone := func(plan CrashPlan) *Disk {
		projected, _ := projectState(durableSnap, journalSnap, sec, plan)
		return wrapState(projected)
	}

	return func(yield func(CrashPlan, *Disk) bool) {
		emitted := 0
		emit := func(plan CrashPlan) bool {
			if emitted >= maxStates {
				return false
			}
			emitted++
			return yield(plan, buildClone(plan))
		}
		// 1. DropAllDirty (k = 0).
		if !emit(CrashPlan{}) {
			return
		}
		// 2. Prefix states k = 1..len(journal).
		for k := 1; k <= len(journalSnap); k++ {
			if !emit(CrashPlan{Keep: k}) {
				return
			}
		}
		// 3. Torn writes at each unkept jWrite boundary.
		for k := 0; k < len(journalSnap); k++ {
			if journalSnap[k].kind == jWrite && len(journalSnap[k].data) > 1 {
				if !emit(CrashPlan{Keep: k, Torn: 1}) {
					return
				}
			}
		}
	}
}

// SetReadOnly toggles sticky read-only mode on the disk.
func (d *Disk) SetReadOnly(ro bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.readOnly == ro {
		return
	}
	d.readOnly = ro
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("readonly=%v", ro))
}

// IsReadOnly reports whether the disk is currently in read-only mode.
func (d *Disk) IsReadOnly() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.readOnly
}

// SetCapacity dynamically adjusts the disk's byte capacity (0 = unlimited).
func (d *Disk) SetCapacity(bytes int64) {
	if bytes < 0 {
		panic("sim.Disk.SetCapacity: bytes must not be negative")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.capacityBytes == bytes {
		return
	}
	d.capacityBytes = bytes
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("capacity=%d", bytes))
}

// Capacity returns the current capacity limit in bytes (0 = unlimited).
func (d *Disk) Capacity() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.capacityBytes
}

// UsedBytes returns the total bytes currently occupied by distinct live allocated sectors.
func (d *Disk) UsedBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.liveAllocatedBytesLocked()
}

// FailNextWrite arms a one-shot write error on the (afterN+1)-th subsequent Write/WriteAt call
// (`afterN == 0` fails the very next write). If tornBytes > 0, up to tornBytes of the write are
// still committed to volatile+journal before returning err. Re-arming replaces any previous write fault.
func (d *Disk) FailNextWrite(afterN int, tornBytes int, err error) {
	if afterN < 0 {
		panic("sim.Disk.FailNextWrite: afterN must not be negative")
	}
	if tornBytes < 0 {
		panic("sim.Disk.FailNextWrite: tornBytes must not be negative")
	}
	if err == nil {
		err = ErrIO
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failWrite = &oneShotFault{remaining: afterN, tornBytes: tornBytes, err: err}
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("fail_write(after=%d torn=%d)", afterN, tornBytes))
}

// FailNextSync arms a one-shot error on the (afterN+1)-th subsequent Sync/SyncDir/SyncAll call.
// Re-arming replaces any previous sync fault.
func (d *Disk) FailNextSync(afterN int, err error) {
	if afterN < 0 {
		panic("sim.Disk.FailNextSync: afterN must not be negative")
	}
	if err == nil {
		err = ErrIO
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failSync = &oneShotFault{remaining: afterN, err: err}
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("fail_sync(after=%d)", afterN))
}

// FailNextRead arms a one-shot error on the (afterN+1)-th subsequent Read/ReadAt call.
// Re-arming replaces any previous read fault.
func (d *Disk) FailNextRead(afterN int, err error) {
	if afterN < 0 {
		panic("sim.Disk.FailNextRead: afterN must not be negative")
	}
	if err == nil {
		err = ErrIO
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failRead = &oneShotFault{remaining: afterN, err: err}
	d.recordTraceLocked(DiskEventFault, ".", fmt.Sprintf("fail_read(after=%d)", afterN))
}

func (d *Disk) consumeSyncFaultLocked(op, p string) error {
	if d.failSync == nil {
		return nil
	}
	if d.failSync.remaining == 0 {
		ferr := d.failSync.err
		d.failSync = nil
		d.stats.InjectedErrors++
		d.recordTraceLocked(DiskEventError, p, fmt.Sprintf("%s: %v", op, ferr))
		return &fs.PathError{Op: op, Path: p, Err: ferr}
	}
	d.failSync.remaining--
	return nil
}

// CorruptByte XORs the byte at offset in the named file with xorMask on both the durable plane
// (if present) and volatile plane, modeling silent storage bit-rot. Returns false if the file
// does not exist, is a directory, xorMask == 0, or offset is out of bounds.
func (d *Disk) CorruptByte(name string, offset int64, xorMask byte) bool {
	if xorMask == 0 || offset < 0 {
		return false
	}
	cleaned, err := cleanDiskPath(name)
	if err != nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dead {
		return false
	}
	id, vin, err := d.volatile.lookup(cleaned)
	if err != nil || vin.isDir || offset >= vin.size {
		return false
	}
	corruptInodeByte := func(in *diskInode) {
		if in == nil || offset >= in.size {
			return
		}
		secSize := int64(d.sectorSize)
		secIdx := offset / secSize
		secOff := int(offset % secSize)
		buf := make([]byte, d.sectorSize)
		if old, ok := in.sectors[secIdx]; ok {
			copy(buf, old)
		}
		buf[secOff] ^= xorMask
		if in.sectors == nil {
			in.sectors = make(map[int64][]byte)
		}
		in.sectors[secIdx] = buf
	}
	corruptInodeByte(vin)
	if din := d.durable.inodes[id]; din != nil {
		corruptInodeByte(din)
	}
	d.stats.Corruptions++
	d.recordTraceLocked(DiskEventCorrupt, cleaned, fmt.Sprintf("off=%d xor=0x%02x", offset, xorMask))
	return true
}

func (d *Disk) hasActiveFaults() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.readOnly || d.capacityBytes != 0 || d.armedCrash != nil ||
		d.failWrite != nil || d.failSync != nil || d.failRead != nil
}

// ClearFaults clears sticky read-only mode, dynamic capacity limits (back to unlimited),
// armed power losses, and all pending one-shot read/write/sync faults.
func (d *Disk) ClearFaults() {
	d.mu.Lock()
	defer d.mu.Unlock()
	changed := d.readOnly || d.capacityBytes != 0 || d.armedCrash != nil ||
		d.failWrite != nil || d.failSync != nil || d.failRead != nil
	d.readOnly = false
	d.capacityBytes = 0
	d.armedCrash = nil
	d.failWrite = nil
	d.failSync = nil
	d.failRead = nil
	if changed {
		d.recordTraceLocked(DiskEventFault, ".", "clear")
	}
}
