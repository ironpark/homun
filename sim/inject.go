package sim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ironpark/homun/internal/goregistry"
	"github.com/ironpark/homun/internal/injectrt"
)

var (
	// ErrUnmountedPath is returned when strict disk mount mode is enabled via SetStrictDiskMount(true)
	// and an injected os call targets a path that matches neither a MountDisk prefix nor BindDisk.
	ErrUnmountedPath = errors.New("sim: path does not match any mounted or bound disk")

	// ErrCrossDevice is wrapped in *os.LinkError when an injected os.Rename spans two different
	// mounted Disks or crosses between a mounted Disk and the host OS filesystem.
	ErrCrossDevice = errors.New("sim: invalid cross-device link")

	// ErrMountEscape is returned when a path tries to traverse outside a mounted Disk root.
	ErrMountEscape = errors.New("sim: path escapes mounted disk root")
)

type diskMount struct {
	id     uint64
	prefix string // cleaned absolute path (e.g. "/mnt/n0" or "/")
	disk   *Disk
}

type diskBinding struct {
	id   uint64
	disk *Disk
}

type clockBinding struct {
	id    uint64
	clock *NodeClock
}

type transportBinding struct {
	id        uint64
	transport *NodeTransport
}

var (
	injectMu       sync.RWMutex
	nextBindingID  uint64
	diskMounts     []diskMount
	hasDiskMounts  atomic.Bool
	strictScopes   map[uint64]bool
	strictDiskMode atomic.Bool

	activeDisk      atomic.Pointer[diskBinding]
	activeClock     atomic.Pointer[clockBinding]
	activeTransport atomic.Pointer[transportBinding]
)

func init() {
	injectrt.RegisterBubbleIDFunc(func() uint64 {
		return goregistry.CurrentInfo().BubbleID
	})
	injectrt.RegisterDiskHooks(&injectrt.DiskHooks{
		ResolvePath:   resolveInjectDiskPath,
		ResolveRename: resolveInjectDiskRename,
	})
	injectrt.RegisterClockHooks(&injectrt.ClockHooks{
		CurrentClock: func() any {
			if env := CurrentNode(); env != nil && env.Clock != nil {
				return env.Clock
			}
			nc := BoundClock()
			if nc == nil {
				return nil
			}
			return nc
		},
	})
	injectrt.RegisterRandHooks(&injectrt.RandHooks{
		CurrentRand: func() any {
			if env := CurrentNode(); env != nil && env.Rand != nil {
				return env.Rand
			}
			r := BoundRand()
			if r == nil {
				return nil
			}
			return r
		},
	})
	injectrt.RegisterNetHooks(&injectrt.NetHooks{
		CurrentNet: func() any {
			if env := CurrentNode(); env != nil && env.Transport != nil {
				return env.Transport
			}
			nt := BoundTransport()
			if nt == nil {
				return nil
			}
			return nt
		},
	})
}

// MountDisk mounts d at the absolute, clean directory prefix for code instrumented by
// `homun test -inject=os` and returns an idempotent unmount function (intended for `defer`).
//
// Calls targeting absPrefix itself or any descendant path under absPrefix strip the prefix
// and execute against d, enabling multi-node clusters and parallel workers with isolated
// directories (e.g. t.TempDir()) to share one test binary without global disk collisions.
//
// Panics if d is nil, absPrefix is not an absolute clean path, or absPrefix overlaps an
// already active mount root (mounts must be pairwise disjoint).
func MountDisk(absPrefix string, d *Disk) (unmount func()) {
	if d == nil {
		panic("sim.MountDisk: disk must not be nil")
	}
	if absPrefix == "" || !filepath.IsAbs(absPrefix) || filepath.Clean(absPrefix) != absPrefix {
		panic(fmt.Sprintf("sim.MountDisk: prefix %q must be an absolute, filepath.Clean path", absPrefix))
	}
	absPrefix = stripWindowsDevicePrefix(absPrefix)

	injectMu.Lock()
	for _, existing := range diskMounts {
		if mountsOverlap(existing.prefix, absPrefix) {
			injectMu.Unlock()
			panic(fmt.Sprintf("sim.MountDisk: prefix %q overlaps existing mount %q", absPrefix, existing.prefix))
		}
	}
	nextBindingID++
	id := nextBindingID
	diskMounts = append(diskMounts, diskMount{
		id:     id,
		prefix: absPrefix,
		disk:   d,
	})
	hasDiskMounts.Store(true)
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			injectMu.Lock()
			for i, m := range diskMounts {
				if m.id == id {
					diskMounts = append(diskMounts[:i], diskMounts[i+1:]...)
					break
				}
			}
			hasDiskMounts.Store(len(diskMounts) > 0)
			injectMu.Unlock()
		})
	}
}

// SetStrictDiskMount controls whether injected os calls targeting paths that match neither
// a MountDisk prefix nor BindDisk fail with ErrUnmountedPath instead of falling back to the
// host OS filesystem.
//
// Active strict=true scopes are tracked by identity so overlapping calls remain strict until
// every enabling scope has been restored. Passing strict=false is a no-op and returns a no-op
// restore function (strict mode stays active while any strict=true scope remains open).
// Returns an idempotent restore function.
func SetStrictDiskMount(strict bool) (restore func()) {
	injectMu.Lock()
	nextBindingID++
	id := nextBindingID
	if strict {
		if strictScopes == nil {
			strictScopes = make(map[uint64]bool)
		}
		strictScopes[id] = true
		strictDiskMode.Store(true)
	}
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			if !strict {
				return
			}
			injectMu.Lock()
			delete(strictScopes, id)
			strictDiskMode.Store(len(strictScopes) > 0)
			injectMu.Unlock()
		})
	}
}

// BindDisk binds d as the default fallback simulated filesystem for code instrumented by
// `homun test -inject=os` (used when no MountDisk prefix matches, such as relative paths)
// and returns an idempotent unbind function (intended for `defer`).
//
// Panics if d is nil or if another Disk is already bound (use MountDisk with distinct
// absolute prefixes for multi-node or parallel tests).
func BindDisk(d *Disk) (unbind func()) {
	if d == nil {
		panic("sim.BindDisk: disk must not be nil")
	}
	injectMu.Lock()
	nextBindingID++
	b := &diskBinding{id: nextBindingID, disk: d}
	if !activeDisk.CompareAndSwap(nil, b) {
		injectMu.Unlock()
		panic("sim.BindDisk: a Disk is already bound (unbind first or use sim.MountDisk for multi-node/parallel tests)")
	}
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeDisk.CompareAndSwap(b, nil)
		})
	}
}

// BoundDisk returns the currently bound fallback *Disk, or nil if unbound.
func BoundDisk() *Disk {
	if b := activeDisk.Load(); b != nil {
		return b.disk
	}
	return nil
}

// BindClock binds nc as the active simulated virtual clock for code instrumented by
// `homun test -inject=time` and returns an idempotent unbind function (intended for `defer`).
//
// Stage 1 BindClock is process-wide and intended for sequential single-node tests; panics if
// nc is nil or if another NodeClock is already bound. Note that because NodeClock.Now strips
// Go's hidden monotonic reading via .Round(0), injected time.Since/Until and t1.Sub(t0)
// compute wall-clock deltas and observe JumpWall adjustments.
func BindClock(nc *NodeClock) (unbind func()) {
	if nc == nil {
		panic("sim.BindClock: clock must not be nil")
	}
	injectMu.Lock()
	nextBindingID++
	b := &clockBinding{id: nextBindingID, clock: nc}
	if !activeClock.CompareAndSwap(nil, b) {
		injectMu.Unlock()
		panic("sim.BindClock: a NodeClock is already bound (unbind first; BindClock is single-node sequential)")
	}
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeClock.CompareAndSwap(b, nil)
		})
	}
}

// BoundClock returns the currently bound simulated *NodeClock, or nil if unbound.
func BoundClock() *NodeClock {
	if b := activeClock.Load(); b != nil {
		return b.clock
	}
	return nil
}

// BindTransport binds nt as the process-wide fallback simulated network transport for code
// instrumented by `homun test -inject=net` (used when the calling goroutine has no
// NodeEnv.Transport bound) and returns an idempotent unbind function (intended for `defer`).
//
// Panics if nt is nil (or uninitialized) or if another *NodeTransport is already bound
// (use sim.WithNode for multi-node or parallel tests).
func BindTransport(nt *NodeTransport) (unbind func()) {
	if nt == nil || nt.tr == nil {
		panic("sim.BindTransport: transport must not be nil")
	}
	injectMu.Lock()
	nextBindingID++
	b := &transportBinding{id: nextBindingID, transport: nt}
	if !activeTransport.CompareAndSwap(nil, b) {
		injectMu.Unlock()
		panic("sim.BindTransport: a NodeTransport is already bound (unbind first or use sim.WithNode for multi-node/parallel tests)")
	}
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeTransport.CompareAndSwap(b, nil)
		})
	}
}

// BoundTransport returns the currently bound fallback *NodeTransport, or nil if unbound.
func BoundTransport() *NodeTransport {
	if b := activeTransport.Load(); b != nil {
		return b.transport
	}
	return nil
}

func mountsOverlap(a, b string) bool {
	return pathWithinPrefix(a, b) || pathWithinPrefix(b, a)
}

func pathWithinPrefix(target, prefix string) bool {
	rel, err := filepath.Rel(prefix, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// stripWindowsDevicePrefix normalizes Windows extended-length/device path prefixes
// (\\?\C:\..., \\.\C:\..., \\?\UNC\server\share\...) so filepath.VolumeName and
// filepath.Rel match mounted prefixes consistently.
func stripWindowsDevicePrefix(p string) string {
	if len(p) >= 8 && strings.HasPrefix(p, `\\?\`) && strings.EqualFold(p[4:8], `UNC\`) {
		return `\\` + p[8:]
	}
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return p[4:]
	}
	return p
}

// matchMountLocked matches rawPath against currently mounted prefixes.
// Requires rawPath to be absolute (relative paths never match MountDisk).
// Returns (mountID, disk, diskRelSlashPath, mountPrefix, matched, err).
func matchMountLocked(rawPath string) (uint64, *Disk, string, string, bool, error) {
	rawPath = stripWindowsDevicePrefix(rawPath)
	if !filepath.IsAbs(rawPath) {
		return 0, nil, "", "", false, nil
	}
	// Walk rawPath component-by-component before collapsing ".." so redundant slashes,
	// "." segments, and Windows slash/case variants cannot enter a mount and silently
	// traverse out to another mount or the host OS.
	if err := checkMountTraversalLocked(rawPath); err != nil {
		return 0, nil, "", "", false, err
	}

	cleaned := filepath.Clean(rawPath)
	var best *diskMount
	for i := range diskMounts {
		m := &diskMounts[i]
		if pathWithinPrefix(cleaned, m.prefix) {
			if best == nil || len(m.prefix) > len(best.prefix) {
				best = m
			}
		}
	}
	if best == nil {
		return 0, nil, "", "", false, nil
	}
	rel, err := filepath.Rel(best.prefix, cleaned)
	if err != nil {
		return 0, nil, "", "", false, err
	}
	return best.id, best.disk, filepath.ToSlash(rel), best.prefix, true, nil
}

// checkMountTraversalLocked simulates component-by-component traversal of an absolute rawPath
// and returns ErrMountEscape if any ".." component leaves a mounted prefix that was entered.
func checkMountTraversalLocked(rawPath string) error {
	rawPath = stripWindowsDevicePrefix(rawPath)
	vol := filepath.VolumeName(rawPath)
	rest := rawPath[len(vol):]
	// Normalize both '/' and os.PathSeparator into '/' for splitting.
	if filepath.Separator != '/' {
		rest = strings.ReplaceAll(rest, string(filepath.Separator), "/")
	}
	cur := vol + string(filepath.Separator)
	var activeMount *diskMount
	findMount := func(p string) *diskMount {
		var best *diskMount
		for i := range diskMounts {
			m := &diskMounts[i]
			if pathWithinPrefix(p, m.prefix) {
				if best == nil || len(m.prefix) > len(best.prefix) {
					best = m
				}
			}
		}
		return best
	}
	activeMount = findMount(cur)

	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			next := filepath.Dir(cur)
			if activeMount != nil && !pathWithinPrefix(next, activeMount.prefix) {
				return ErrMountEscape
			}
			cur = next
			activeMount = findMount(cur)
			continue
		}
		cur = filepath.Join(cur, seg)
		if activeMount == nil {
			activeMount = findMount(cur)
		}
	}
	return nil
}

func resolveInjectDiskPath(rawPath string) (any, string, string, error) {
	if hasDiskMounts.Load() {
		injectMu.RLock()
		_, d, diskPath, prefix, matched, err := matchMountLocked(rawPath)
		injectMu.RUnlock()
		if err != nil {
			return nil, "", "", err
		}
		if matched {
			return d, diskPath, prefix, nil
		}
	}
	if env := CurrentNode(); env != nil && env.Disk != nil {
		return env.Disk, filepath.ToSlash(rawPath), "", nil
	}
	if d := BoundDisk(); d != nil {
		return d, filepath.ToSlash(rawPath), "", nil
	}
	if strictDiskMode.Load() {
		return nil, "", "", ErrUnmountedPath
	}
	return nil, "", "", nil
}

func resolveInjectDiskRename(oldpath, newpath string) (any, string, string, error) {
	if hasDiskMounts.Load() {
		injectMu.RLock()
		idOld, dOld, pOld, _, mOld, errOld := matchMountLocked(oldpath)
		idNew, _, pNew, _, mNew, errNew := matchMountLocked(newpath)
		injectMu.RUnlock()
		if errOld != nil {
			return nil, "", "", &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errOld}
		}
		if errNew != nil {
			return nil, "", "", &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errNew}
		}
		if mOld || mNew {
			if !mOld || !mNew || idOld != idNew {
				return nil, "", "", &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: ErrCrossDevice}
			}
			return dOld, pOld, pNew, nil
		}
	}
	if env := CurrentNode(); env != nil && env.Disk != nil {
		return env.Disk, filepath.ToSlash(oldpath), filepath.ToSlash(newpath), nil
	}
	if d := BoundDisk(); d != nil {
		return d, filepath.ToSlash(oldpath), filepath.ToSlash(newpath), nil
	}
	if strictDiskMode.Load() {
		return nil, "", "", &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: ErrUnmountedPath}
	}
	return nil, "", "", nil
}
