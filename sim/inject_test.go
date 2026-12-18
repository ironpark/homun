package sim

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestMountDiskValidationAndDisjointness(t *testing.T) {
	d1 := NewDisk(DiskConfig{})
	d2 := NewDisk(DiskConfig{})

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic, got none", name)
			}
		}()
		fn()
	}

	assertPanics("nil disk", func() { MountDisk("/mnt/nil", nil) })
	assertPanics("empty prefix", func() { MountDisk("", d1) })
	assertPanics("relative prefix", func() { MountDisk("rel/path", d1) })
	assertPanics("dot prefix", func() { MountDisk(".", d1) })
	assertPanics("unclean prefix", func() { MountDisk("/mnt/a/../b", d1) })

	root := t.TempDir()
	p1 := filepath.Join(root, "n0")
	p2 := filepath.Join(root, "n0", "child")
	p3 := filepath.Join(root, "n0_sibling")

	unmount1 := MountDisk(p1, d1)
	defer unmount1()

	assertPanics("duplicate mount", func() { MountDisk(p1, d2) })
	assertPanics("descendant overlap", func() { MountDisk(p2, d2) })
	assertPanics("ancestor overlap", func() { MountDisk(root, d2) })

	// Disjoint sibling sharing string prefix ("n0" vs "n0_sibling") must succeed!
	unmount3 := MountDisk(p3, d2)
	defer unmount3()

	// Verify idempotent identity-based unmount.
	unmount3()
	unmount3()
	// Re-mounting p3 after unmount must succeed.
	unmount3b := MountDisk(p3, d2)
	unmount3b()
}

func TestBindDiskAndClockPanicOnDoubleBind(t *testing.T) {
	d1 := NewDisk(DiskConfig{})
	d2 := NewDisk(DiskConfig{})

	unbind1 := BindDisk(d1)
	defer unbind1()
	if BoundDisk() != d1 {
		t.Fatalf("BoundDisk() != d1")
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Errorf("expected panic on double BindDisk")
			}
		}()
		BindDisk(d2)
	}()

	unbind1()
	unbind1() // idempotent
	if BoundDisk() != nil {
		t.Fatalf("expected nil BoundDisk after unbind")
	}

	synctest.Test(t, func(t *testing.T) {
		clk := NewClock(ClockConfig{Nodes: []NodeID{"n0", "n1"}})
		defer clk.Close()

		nc := clk.Node("n0")
		uc := BindClock(nc)
		defer uc()
		if BoundClock() != nc {
			t.Fatalf("BoundClock() mismatch")
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("expected panic on double BindClock")
				}
			}()
			BindClock(clk.Node("n1"))
		}()
		uc()
		uc()
		if BoundClock() != nil {
			t.Fatalf("expected nil BoundClock after unbind")
		}
	})
}

func TestDiskChmodAndDeterministicTemp(t *testing.T) {
	d := NewDisk(DiskConfig{})
	if err := d.WriteFile("a.txt", []byte("hi"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := d.Chmod("a.txt", 0o644); err != nil {
		t.Fatalf("Disk.Chmod: %v", err)
	}
	info, err := d.Stat("a.txt")
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("Stat after Chmod = %v err=%v, want 0644", info, err)
	}

	f, err := d.OpenFile("a.txt", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if f.Name() != "a.txt" {
		t.Fatalf("File.Name() = %q, want a.txt", f.Name())
	}
	if err := f.Chmod(0o640); err != nil {
		t.Fatalf("File.Chmod: %v", err)
	}
	_ = f.Close()

	// Deterministic CreateTemp / MkdirTemp across two identical disks.
	dA := NewDisk(DiskConfig{})
	dB := NewDisk(DiskConfig{})
	fA, err := dA.CreateTemp("", "wal-*.tmp")
	if err != nil {
		t.Fatalf("dA.CreateTemp: %v", err)
	}
	fB, err := dB.CreateTemp("", "wal-*.tmp")
	if err != nil {
		t.Fatalf("dB.CreateTemp: %v", err)
	}
	if fA.Name() != fB.Name() {
		t.Fatalf("CreateTemp not deterministic: %q vs %q", fA.Name(), fB.Name())
	}
	_ = fA.Close()
	_ = fB.Close()

	dirA, err := dA.MkdirTemp("", "sub-*")
	if err != nil {
		t.Fatalf("dA.MkdirTemp: %v", err)
	}
	dirB, err := dB.MkdirTemp("", "sub-*")
	if err != nil {
		t.Fatalf("dB.MkdirTemp: %v", err)
	}
	if dirA != dirB {
		t.Fatalf("MkdirTemp not deterministic: %q vs %q", dirA, dirB)
	}

	// Separator in pattern must fail with errPatternHasSeparator.
	if _, err := dA.CreateTemp("", "bad/pat"); !errors.Is(err, errPatternHasSeparator) {
		t.Fatalf("expected errPatternHasSeparator, got %v", err)
	}

	// Readdirnames returns sorted names.
	rootDir, err := dA.Open(".")
	if err != nil {
		t.Fatalf("Open(.): %v", err)
	}
	names, err := rootDir.Readdirnames(-1)
	if err != nil || len(names) != 2 {
		t.Fatalf("Readdirnames = %v err=%v", names, err)
	}
	_ = rootDir.Close()

	// Chmod on missing path returns fs.ErrNotExist.
	if err := dA.Chmod("missing", 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Chmod missing = %v, want ErrNotExist", err)
	}

	// Chmod durability: Create(0644) -> Chmod(0600) -> File.Sync -> SyncDir -> PowerLoss
	// must NOT revert mode to stale jCreate 0644!
	dC := NewDisk(DiskConfig{})
	cf, err := dC.OpenFile("secret.key", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := cf.Write([]byte("k")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := cf.Chmod(0o600); err != nil {
		t.Fatalf("File.Chmod: %v", err)
	}
	if err := cf.Sync(); err != nil {
		t.Fatalf("File.Sync: %v", err)
	}
	_ = cf.Close()
	if err := dC.SyncDir("."); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}
	dC.PowerLoss(CrashPlan{})
	cInfo, err := dC.Stat("secret.key")
	if err != nil || cInfo.Mode().Perm() != 0o600 {
		t.Fatalf("post-crash secret.key mode = %o err=%v, want 0600", cInfo.Mode().Perm(), err)
	}

	// Disk.Chmod + SyncAll + PowerLoss must persist mode too (including setuid/sticky bits).
	if err := dC.Chmod("secret.key", 0o640|fs.ModeSticky); err != nil {
		t.Fatalf("Disk.Chmod: %v", err)
	}
	if err := dC.SyncAll(); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	dC.PowerLoss(CrashPlan{})
	cInfo2, err := dC.Stat("secret.key")
	if err != nil || cInfo2.Mode() != (0o640|fs.ModeSticky) {
		t.Fatalf("post-SyncAll mode = %v err=%v, want 0640|sticky", cInfo2.Mode(), err)
	}

	// Regression 1: Rename followed by Chmod + File.Sync + SyncDir must NOT revert mode to stale jRename targetMode.
	dR := NewDisk(DiskConfig{})
	rf0, err := dR.OpenFile("a", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("OpenFile a: %v", err)
	}
	if err := rf0.Sync(); err != nil {
		t.Fatalf("Sync a: %v", err)
	}
	if err := dR.SyncDir("."); err != nil {
		t.Fatalf("SyncDir initial: %v", err)
	}
	if err := dR.Rename("a", "b"); err != nil {
		t.Fatalf("Rename a->b: %v", err)
	}
	if err := rf0.Chmod(0o600); err != nil {
		t.Fatalf("rf0.Chmod: %v", err)
	}
	if err := rf0.Sync(); err != nil {
		t.Fatalf("rf0.Sync: %v", err)
	}
	_ = rf0.Close()
	if err := dR.SyncDir("."); err != nil {
		t.Fatalf("SyncDir after rename: %v", err)
	}
	dR.PowerLoss(CrashPlan{})
	bInfo, err := dR.Stat("b")
	if err != nil || bInfo.Mode().Perm() != 0o600 {
		t.Fatalf("post-rename+chmod mode = %o err=%v, want 0600", bInfo.Mode().Perm(), err)
	}

	// Regression 2: Chmod(".") before child SyncDir (which bumps "." modSeq) must still persist on SyncDir(".").
	dM := NewDisk(DiskConfig{})
	if err := dM.Chmod(".", 0o700); err != nil {
		t.Fatalf("Chmod .: %v", err)
	}
	if err := dM.Mkdir("sub", 0o755); err != nil {
		t.Fatalf("Mkdir sub: %v", err)
	}
	sf, err := dM.OpenFile("sub/f", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("OpenFile sub/f: %v", err)
	}
	_ = sf.Close()
	if err := dM.SyncDir("sub"); err != nil {
		t.Fatalf("SyncDir sub: %v", err)
	}
	if err := dM.SyncDir("."); err != nil {
		t.Fatalf("SyncDir .: %v", err)
	}
	dM.PowerLoss(CrashPlan{})
	rootInfo, err := dM.Stat(".")
	if err != nil || rootInfo.Mode().Perm() != 0o700 {
		t.Fatalf("post-crash root mode = %o err=%v, want 0700", rootInfo.Mode().Perm(), err)
	}

	// ReadDir(math.MaxInt) must not integer-overflow after reading 1 entry; Readdirnames on
	// empty dir returns non-nil empty slice.
	if err := dC.Mkdir("empty", 0o755); err != nil {
		t.Fatalf("Mkdir empty: %v", err)
	}
	ef, err := dC.Open("empty")
	if err != nil {
		t.Fatalf("Open empty: %v", err)
	}
	emptyNames, err := ef.Readdirnames(-1)
	if err != nil || emptyNames == nil || len(emptyNames) != 0 {
		t.Fatalf("empty Readdirnames = %#v err=%v, want non-nil empty slice", emptyNames, err)
	}
	_ = ef.Close()

	rf, err := dC.Open(".")
	if err != nil {
		t.Fatalf("Open root: %v", err)
	}
	if _, err := rf.ReadDir(1); err != nil {
		t.Fatalf("ReadDir(1): %v", err)
	}
	rest, err := rf.ReadDir(math.MaxInt)
	if err != nil || len(rest) != 1 {
		t.Fatalf("ReadDir(math.MaxInt) = %d err=%v, want 1", len(rest), err)
	}
	_ = rf.Close()
}

func TestStrictDiskMountOverlappingScopesAndTimerZeroStop(t *testing.T) {
	restoreA := SetStrictDiskMount(true)
	restoreB := SetStrictDiskMount(true)
	if !strictDiskMode.Load() {
		t.Fatalf("expected strict mode active")
	}
	restoreA()
	if !strictDiskMode.Load() {
		t.Fatalf("strict mode must remain active while scope B is still open")
	}
	restoreB()
	if strictDiskMode.Load() {
		t.Fatalf("strict mode must turn off after all scopes restore")
	}

	synctest.Test(t, func(t *testing.T) {
		clk := NewClock(ClockConfig{Nodes: []NodeID{"n0"}})
		defer clk.Close()
		tm := clk.Node("n0").NewTimer(0)
		if !tm.Stop() {
			t.Fatalf("NewTimer(0).Stop() with unread buffered tick must return true")
		}
		if tm.Stop() {
			t.Fatalf("second Stop() must return false")
		}
	})
}
