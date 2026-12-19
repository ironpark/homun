// Package injectrt provides an internal stdlib-only runtime bridge connecting sim's
// user-facing MountDisk/BindDisk/BindClock/BindRand/BindTransport/WithNode bindings with
// the inject/os, inject/time, inject/math/rand*, and inject/net shims.
package injectrt

import "sync/atomic"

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

var (
	diskHooks  atomic.Pointer[DiskHooks]
	clockHooks atomic.Pointer[ClockHooks]
	randHooks  atomic.Pointer[RandHooks]
	netHooks   atomic.Pointer[NetHooks]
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
