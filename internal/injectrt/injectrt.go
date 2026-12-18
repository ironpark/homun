// Package injectrt provides an internal stdlib-only runtime bridge connecting sim's
// user-facing MountDisk/BindDisk/BindClock bindings with the inject/os and inject/time shims.
package injectrt

import "sync/atomic"

// DiskHooks holds the disk resolution callbacks registered by package sim at init time.
type DiskHooks struct {
	// ResolvePath resolves rawPath against mounted disks (longest-prefix match) or the bound
	// fallback disk. Returns:
	//   - disk: *sim.Disk (typed as any to keep injectrt independent of sim) or nil for host OS
	//   - diskPath: cleaned slash-separated path relative to disk root
	//   - mountPrefix: matched mount prefix (empty when using BoundDisk or host OS)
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

var (
	diskHooks  atomic.Pointer[DiskHooks]
	clockHooks atomic.Pointer[ClockHooks]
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
