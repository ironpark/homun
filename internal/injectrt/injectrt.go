// Package injectrt provides an internal stdlib-only runtime bridge connecting sim's
// user-facing MountDisk/BindDisk/BindClock/BindRand/BindTransport/WithNode bindings with
// the inject/os, inject/time, inject/math/rand*, and inject/net shims.
package injectrt

import (
	"sync"
	"sync/atomic"
)

// DiskHooks holds the disk resolution callbacks registered by package sim at init time.
type DiskHooks struct {
	// ResolvePath resolves rawPath against mounted disks (longest-prefix match), the active
	// goroutine's NodeEnv.Disk, or the bound fallback disk. Returns:
	//   - disk: *sim.Disk (typed as any to keep injectrt independent of sim) or nil for host OS
	//   - diskPath: cleaned slash-separated path relative to disk root
	//   - mountPrefix: matched mount prefix (empty when using NodeEnv, BoundDisk, or host OS)
	//   - err: non-nil for mount traversal escape or strict-unmounted rejection
	ResolvePath func(rawPath string) (disk any, diskPath string, mountPrefix string, err error)

	// ResolveRename resolves oldpath and newpath atomically under one mount-table snapshot.
	// Returns non-nil err (*os.LinkError) when endpoints span different disks or mount vs host.
	ResolveRename func(oldpath, newpath string) (disk any, oldDiskPath, newDiskPath string, err error)
}

// ClockHooks holds the clock resolution callback registered by package sim at init time.
type ClockHooks struct {
	// CurrentClock returns the active *sim.NodeClock (typed as any), or nil when unbound.
	CurrentClock func() any
}

// RandHooks holds the deterministic PRNG resolution callback registered by package sim at init time.
type RandHooks struct {
	// CurrentRand returns the active *sim.Rand (typed as any), or nil when unbound.
	CurrentRand func() any
}

// NetHooks holds the simulated network transport resolution callback registered by package sim at init time.
type NetHooks struct {
	// CurrentNet returns the active *sim.NodeTransport (typed as any), or nil when unbound.
	CurrentNet func() any
}

// CmpKind identifies the operand representation recorded by overlay CmpLog instrumentation.
type CmpKind uint8

const (
	CmpSigned CmpKind = iota
	CmpUnsigned
	CmpString
)

// CmpOp identifies the comparison operator observed by overlay CmpLog instrumentation.
type CmpOp uint8

const (
	CmpOpEq CmpOp = iota
	CmpOpNe
	CmpOpLt
	CmpOpLe
	CmpOpGt
	CmpOpGe
)

// CmpLogEntry is a single comparison operand observation captured during a property iteration.
type CmpLogEntry struct {
	SiteID uint32
	Kind   CmpKind
	Op     CmpOp
	A      uint64 // Signed int64 values are bit-cast via uint64(int64(v)).
	B      uint64
	StrA   string // Populated when Kind == CmpString (capped at 64 bytes).
	StrB   string
}

// OverlayCovHooks exposes overlay-level coverage and CmpLog hooks registered by inject/cov to root homun.
type OverlayCovHooks struct {
	// Active reports whether at least one overlay-instrumented package has enabled coverage.
	Active func() bool
	// Snapshot visits all non-zero block (siteID, count) counter slots without allocations.
	Snapshot func(visit func(siteID uint32, count uint32))
	// SnapshotEdges visits all non-zero directed edge (edgeID, count) counter slots without allocations.
	SnapshotEdges func(visit func(edgeID uint32, count uint32))
	// BeginIter resets per-iteration edge transition state and enables per-iteration CmpLog capture.
	BeginIter func()
	// DrainCmpLog disables CmpLog capture and returns the comparison entries recorded since BeginIter.
	DrainCmpLog func() []CmpLogEntry
}

var (
	diskHooks       atomic.Pointer[DiskHooks]
	clockHooks      atomic.Pointer[ClockHooks]
	randHooks       atomic.Pointer[RandHooks]
	netHooks        atomic.Pointer[NetHooks]
	overlayCovHooks atomic.Pointer[OverlayCovHooks]
)

// RegisterDiskHooks installs disk resolution hooks (called by sim init).
func RegisterDiskHooks(h *DiskHooks) {
	diskHooks.Store(h)
}

// GetDiskHooks returns the registered DiskHooks, or nil if sim has not been initialized.
func GetDiskHooks() *DiskHooks {
	return diskHooks.Load()
}

// RegisterClockHooks installs clock resolution hooks (called by sim init).
func RegisterClockHooks(h *ClockHooks) {
	clockHooks.Store(h)
}

// GetClockHooks returns the registered ClockHooks, or nil if sim has not been initialized.
func GetClockHooks() *ClockHooks {
	return clockHooks.Load()
}

// RegisterRandHooks installs PRNG resolution hooks (called by sim init).
func RegisterRandHooks(h *RandHooks) {
	randHooks.Store(h)
}

// GetRandHooks returns the registered RandHooks, or nil if sim has not been initialized.
func GetRandHooks() *RandHooks {
	return randHooks.Load()
}

// RegisterNetHooks installs network transport resolution hooks (called by sim init).
func RegisterNetHooks(h *NetHooks) {
	netHooks.Store(h)
}

// GetNetHooks returns the registered NetHooks, or nil if sim has not been initialized.
func GetNetHooks() *NetHooks {
	return netHooks.Load()
}

// RegisterOverlayCovHooks installs overlay coverage hooks (called by inject/cov init).
func RegisterOverlayCovHooks(h *OverlayCovHooks) {
	overlayCovHooks.Store(h)
}

// GetOverlayCovHooks returns the registered OverlayCovHooks, or nil if inject/cov has not been imported.
func GetOverlayCovHooks() *OverlayCovHooks {
	return overlayCovHooks.Load()
}

type bubbleTeardownEntry struct {
	id uint64
	fn func()
}

var (
	bubbleIDFn           atomic.Pointer[func() uint64]
	bubbleTeardownMu     sync.Mutex
	bubbleTeardownNextID uint64
	managedBubbles       = make(map[uint64]int)
	bubbleTeardowns      = make(map[uint64][]bubbleTeardownEntry)
)

// BeginSyncTestBubble marks bubbleID as actively managed by homun.SyncTest so that
// RegisterBubbleTeardown accepts hooks for it. Calls are reference-counted per bubbleID.
func BeginSyncTestBubble(bubbleID uint64) {
	if bubbleID == 0 {
		return
	}
	bubbleTeardownMu.Lock()
	managedBubbles[bubbleID]++
	bubbleTeardownMu.Unlock()
}

// EndSyncTestBubble releases one active homun.SyncTest management count for bubbleID.
func EndSyncTestBubble(bubbleID uint64) {
	if bubbleID == 0 {
		return
	}
	bubbleTeardownMu.Lock()
	if n := managedBubbles[bubbleID]; n <= 1 {
		delete(managedBubbles, bubbleID)
	} else {
		managedBubbles[bubbleID] = n - 1
	}
	bubbleTeardownMu.Unlock()
}

// RegisterBubbleIDFunc installs a provider that returns the calling goroutine's synctest
// bubble ID (0 when outside a bubble). Called by sim init so root homun.SyncTest can query
// bubble IDs without importing internal/goregistry directly.
func RegisterBubbleIDFunc(fn func() uint64) {
	if fn == nil {
		bubbleIDFn.Store(nil)
		return
	}
	bubbleIDFn.Store(&fn)
}

// CurrentBubbleID returns the calling goroutine's synctest bubble ID if a provider has been
// registered, or 0 otherwise.
func CurrentBubbleID() uint64 {
	if p := bubbleIDFn.Load(); p != nil && *p != nil {
		return (*p)()
	}
	return 0
}

// RegisterBubbleTeardown registers fn to run deterministically (in LIFO order) when the
// homun.SyncTest bubble identified by bubbleID exits cleanly, before synctest.Test verifies
// bubble quiescence. Returns an idempotent unregister function (intended to be called on
// explicit Close to prevent map retention). If bubbleID == 0, fn == nil, or bubbleID is not
// actively managed by homun.SyncTest (BeginSyncTestBubble), returns a no-op without storing fn.
func RegisterBubbleTeardown(bubbleID uint64, fn func()) func() {
	if bubbleID == 0 || fn == nil {
		return func() {}
	}
	bubbleTeardownMu.Lock()
	if managedBubbles[bubbleID] <= 0 {
		bubbleTeardownMu.Unlock()
		return func() {}
	}
	bubbleTeardownNextID++
	id := bubbleTeardownNextID
	bubbleTeardowns[bubbleID] = append(bubbleTeardowns[bubbleID], bubbleTeardownEntry{id: id, fn: fn})
	bubbleTeardownMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			bubbleTeardownMu.Lock()
			list := bubbleTeardowns[bubbleID]
			for i := len(list) - 1; i >= 0; i-- {
				if list[i].id == id {
					list = append(list[:i], list[i+1:]...)
					break
				}
			}
			if len(list) == 0 {
				delete(bubbleTeardowns, bubbleID)
			} else {
				bubbleTeardowns[bubbleID] = list
			}
			bubbleTeardownMu.Unlock()
		})
	}
}

// DiscardBubbleTeardowns drops any registered teardown hooks for bubbleID without invoking
// them and releases bubbleID's active SyncTest management count (used when a synctest bubble
// deadlocks and its bubbled channels cannot be touched from outside the bubble).
func DiscardBubbleTeardowns(bubbleID uint64) {
	if bubbleID == 0 {
		return
	}
	bubbleTeardownMu.Lock()
	delete(bubbleTeardowns, bubbleID)
	if n := managedBubbles[bubbleID]; n <= 1 {
		delete(managedBubbles, bubbleID)
	} else {
		managedBubbles[bubbleID] = n - 1
	}
	bubbleTeardownMu.Unlock()
}

// RunBubbleTeardowns pops and runs all teardown hooks registered for bubbleID in LIFO order
// and releases bubbleID's active SyncTest management count. Every registered hook runs even
// if an earlier hook panics; if any hook panics, the first panic value is re-panicked after
// all remaining hooks complete.
func RunBubbleTeardowns(bubbleID uint64) {
	if bubbleID == 0 {
		return
	}
	defer EndSyncTestBubble(bubbleID)

	var (
		hasPanic   bool
		firstPanic any
	)
	for {
		bubbleTeardownMu.Lock()
		list := bubbleTeardowns[bubbleID]
		if len(list) == 0 {
			delete(bubbleTeardowns, bubbleID)
			bubbleTeardownMu.Unlock()
			break
		}
		delete(bubbleTeardowns, bubbleID)
		bubbleTeardownMu.Unlock()

		for i := len(list) - 1; i >= 0; i-- {
			func(f func()) {
				defer func() {
					if r := recover(); r != nil && !hasPanic {
						hasPanic = true
						firstPanic = r
					}
				}()
				f()
			}(list[i].fn)
		}
	}
	if hasPanic {
		panic(firstPanic)
	}
}
