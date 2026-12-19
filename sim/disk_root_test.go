package sim_test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/ironpark/homun/sim"
)

func TestDiskRoot_InodePinningAndBootGenInvalidation(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	if err := d.MkdirAll("live/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("live/sub/data.txt", []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := d.OpenRoot("live")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if root.Name() != "live" {
		t.Fatalf("Name() = %q, want %q", root.Name(), "live")
	}

	// Open a handle before closing the root; it must survive root.Close().
	surviving, err := root.Open("sub/data.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer surviving.Close()

	// Rename "live" -> "archived" and recreate a fresh "live" directory with different content.
	if err := d.Rename("live", "archived"); err != nil {
		t.Fatal(err)
	}
	if err := d.Mkdir("live", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("live/sub.txt", []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pinned root must still read/write the original directory inode ("archived").
	got, err := root.ReadFile("sub/data.txt")
	if err != nil {
		t.Fatalf("pinned root.ReadFile failed: %v", err)
	}
	if string(got) != "original" {
		t.Fatalf("pinned root read %q, want %q", got, "original")
	}
	if err := root.WriteFile("marker.txt", []byte("moved"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadFile("archived/marker.txt"); err != nil || string(got) != "moved" {
		t.Fatalf("expected write under archived inode, got %q err=%v", got, err)
	}
	if _, err := d.Stat("live/marker.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("recreated live dir should not see marker.txt, err=%v", err)
	}

	// Nested OpenRoot inherits inode pinning too.
	subRoot, err := root.OpenRoot("sub")
	if err != nil {
		t.Fatal(err)
	}
	defer subRoot.Close()
	if got, err := subRoot.ReadFile("data.txt"); err != nil || string(got) != "original" {
		t.Fatalf("nested root read %q err=%v", got, err)
	}

	// Root.Close is idempotent and leaves previously opened files usable.
	if err := root.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := root.Stat("sub/data.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed root Stat err=%v, want fs.ErrClosed", err)
	}
	buf := make([]byte, len("original"))
	if n, err := surviving.ReadAt(buf, 0); err != nil || string(buf[:n]) != "original" {
		t.Fatalf("surviving handle ReadAt got %q n=%d err=%v", buf[:n], n, err)
	}

	// PowerLoss/Reboot increments BootGen and invalidates subRoot.
	d.PowerLoss(sim.CrashPlan{})
	d.Reboot()
	if _, err := subRoot.Stat("data.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("rebooted subRoot Stat err=%v, want fs.ErrClosed", err)
	}
}

func TestDiskRoot_PathValidationAndEdgeCases(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	if err := d.MkdirAll("jail/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("jail/file.txt", []byte("abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("jail/x", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := d.OpenRoot("jail/file.txt"); err == nil {
		t.Fatal("OpenRoot on regular file must fail")
	}

	root, err := d.OpenRoot("jail")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Empty path, absolute path, escape.
	for _, bad := range []string{"", "/etc/passwd", "../jail/file.txt", "sub/../../jail/file.txt"} {
		if _, err := root.Open(bad); err == nil {
			t.Errorf("Open(%q) succeeded, want error", bad)
		}
	}

	// Component-wise lookup: missing/../x must fail with ErrNotExist even though x exists.
	if _, err := root.Stat("missing/../x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(missing/../x) err=%v, want fs.ErrNotExist", err)
	}

	// Trailing slash on regular file must fail.
	if _, err := root.Stat("file.txt/"); err == nil {
		t.Fatal("Stat(file.txt/) succeeded, want error")
	}

	// High permission bits must be rejected.
	if _, err := root.OpenFile("badmode", os.O_CREATE|os.O_WRONLY, 0o644|fs.ModeSetuid); err == nil {
		t.Fatal("OpenFile with high perm bit succeeded, want error")
	}
	if err := root.Mkdir("badmkdir", 0o755|fs.ModeSticky); err == nil {
		t.Fatal("Mkdir with high perm bit succeeded, want error")
	}
	if err := root.MkdirAll("bad/dir", 0o755|fs.ModeSetgid); err == nil {
		t.Fatal("MkdirAll with high perm bit succeeded, want error")
	}

	// RemoveAll(".") must fail with syscall.EINVAL and preserve contents.
	if err := root.RemoveAll("."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("RemoveAll('.') err=%v, want syscall.EINVAL", err)
	}
	if _, err := root.Stat("file.txt"); err != nil {
		t.Fatalf("RemoveAll('.') deleted contents: %v", err)
	}

	// Trailing "." / ".." / NUL / trailing slash parity checks.
	if _, err := root.Stat("file.txt/."); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Stat(file.txt/.) err=%v, want ENOTDIR", err)
	}
	if _, err := root.OpenFile("newfile/.", os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		t.Fatal("OpenFile(newfile/.) succeeded, want error")
	}
	if err := root.Remove("sub/."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Remove(sub/.) err=%v, want EINVAL", err)
	}
	if err := root.RemoveAll("sub/."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("RemoveAll(sub/.) err=%v, want EINVAL", err)
	}
	if err := root.RemoveAll("sub/nested/.."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("RemoveAll(sub/nested/..) err=%v, want EINVAL", err)
	}
	if err := root.Rename("file.txt", "newfile/"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Rename(file, newfile/) err=%v, want ENOTDIR", err)
	}
	if _, err := root.Open("bad\x00name"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Open(NUL) err=%v, want ErrInvalid", err)
	}
	if err := d.WriteFile("jail/rmslash.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := root.RemoveAll("rmslash.txt/"); err != nil {
		t.Fatalf("RemoveAll(file/) failed: %v", err)
	}

	// simRootFS.Open must return untyped nil fs.File on error.
	if f, err := root.FS().Open("does-not-exist"); err == nil || f != nil {
		t.Fatalf("Root.FS().Open(missing) = (%v, %v), want (nil, err)", f, err)
	}

	// Zero-byte Root.ReadFile must propagate read errors (FailNextRead).
	if err := d.WriteFile("jail/empty.txt", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	d.FailNextRead(0, sim.ErrIO)
	if _, err := root.ReadFile("empty.txt"); !errors.Is(err, sim.ErrIO) {
		t.Fatalf("Root.ReadFile(empty) with FailNextRead err=%v, want ErrIO", err)
	}

	// Nil and zero *Root must return errors instead of panicking.
	if _, err := (*sim.Root)(nil).Open("file.txt"); err == nil {
		t.Fatal("nil Root.Open succeeded, want error")
	}
	if err := (&sim.Root{}).Close(); err != nil {
		t.Fatalf("zero Root.Close err=%v, want nil", err)
	}

	// Renaming a directory into its own descendant (direct or deep) must fail.
	if err := root.Rename("sub", "sub/nested"); err == nil {
		t.Fatal("Rename dir into own descendant succeeded, want error")
	}
	if err := root.MkdirAll("tree/a/b/c", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename("tree/a", "tree/a/b/c/loop"); err == nil {
		t.Fatal("Rename dir into deep descendant succeeded, want error")
	}
	if info, err := root.Stat("tree/a/b/.."); err != nil || info.Name() != "a" {
		t.Fatalf("Stat(tree/a/b/..) = (%v, %v), want Name()=%q", info, err, "a")
	}
	if err := root.Mkdir("missing/.", 0o755); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Mkdir(missing/.) err=%v, want fs.ErrNotExist", err)
	}
	if err := d.Truncate("jail/file.txt/.", 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Truncate(file.txt/.) err=%v, want ENOTDIR", err)
	}

	// Root.FS implements fs.ReadLinkFS (Lstat works, ReadLink returns ErrUnsupported).
	fsys := root.FS()
	rl, ok := fsys.(fs.ReadLinkFS)
	if !ok {
		t.Fatal("Root.FS() does not implement fs.ReadLinkFS")
	}
	info, err := rl.Lstat("file.txt")
	if err != nil || info.Name() != "file.txt" {
		t.Fatalf("ReadLinkFS.Lstat info=%v err=%v", info, err)
	}
	if _, err := rl.ReadLink("file.txt"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("ReadLinkFS.ReadLink err=%v, want ErrUnsupported", err)
	}

	// Truncate shrinks and extends without corrupting contents.
	if err := d.Truncate("jail/file.txt", 3); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadFile("jail/file.txt"); err != nil || string(got) != "abc" {
		t.Fatalf("after Truncate(3): got %q err=%v", got, err)
	}
	if err := d.Truncate("jail/file.txt", 5); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadFile("jail/file.txt"); err != nil || len(got) != 5 || string(got[:3]) != "abc" || got[3] != 0 || got[4] != 0 {
		t.Fatalf("after Truncate(5): got %q err=%v", got, err)
	}
	if err := d.Truncate("jail/file.txt", -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Truncate(-1) err=%v, want ErrInvalid", err)
	}
	if err := d.Truncate("jail", 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Truncate(dir) err=%v, want ErrInvalid", err)
	}
}

func TestDisk_SameFile(t *testing.T) {
	d1 := sim.NewDisk(sim.DiskConfig{})
	d2 := sim.NewDisk(sim.DiskConfig{})
	for _, d := range []*sim.Disk{d1, d2} {
		if err := d.WriteFile("a.txt", []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := d.WriteFile("b.txt", []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	a1, err := d1.Stat("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := d1.Rename("a.txt", "a_renamed.txt"); err != nil {
		t.Fatal(err)
	}
	a1Renamed, err := d1.Stat("a_renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	b1, err := d1.Stat("b.txt")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := d2.Stat("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !sim.SameFile(a1, a1Renamed) {
		t.Fatal("renamed file must match original inode via SameFile")
	}
	if sim.SameFile(a1, b1) {
		t.Fatal("distinct files on same disk must not match SameFile")
	}
	if sim.SameFile(a1, a2) {
		t.Fatal("files with same inode number on distinct disks must not match SameFile")
	}
	// File.Stat() must match Disk.Stat().
	f, err := d1.Open("a_renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !sim.SameFile(a1, fInfo) {
		t.Fatal("File.Stat must match Disk.Stat via SameFile")
	}
	// Cloned disks (CloneAfterPowerLoss / CrashStates) must have non-zero isolated diskIDs.
	d1.SyncAll()
	clone, _ := d1.CloneAfterPowerLoss(sim.CrashPlan{})
	ca1, err := clone.Stat("a_renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	ca2, err := clone.Stat("a_renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !sim.SameFile(ca1, ca2) {
		t.Fatal("SameFile must return true for same inode within a cloned disk")
	}
	if sim.SameFile(a1Renamed, ca1) {
		t.Fatal("SameFile must return false across live disk and cloned disk")
	}
}

func TestDiskRoot_UnlinkedPinnedRootGCAndMaxFilesRecovery(t *testing.T) {
	// MaxFiles = 5: root(1) + pinnedDir(2) + orphan.txt(3) + sub(4) + deep.txt(5).
	// CapacityBytes = 16384 (4 sectors of 4096B): verifies BOTH MaxFiles and CapacityBytes recover!
	d := sim.NewDisk(sim.DiskConfig{
		MaxFiles:      5,
		CapacityBytes: 4 * 4096,
	})
	if err := d.Mkdir("orphan_dir", 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := d.OpenRoot("orphan_dir")
	if err != nil {
		t.Fatal(err)
	}
	// Unlink "orphan_dir" while r still pins its directory inode.
	if err := d.Remove("orphan_dir"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Stat("orphan_dir"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected unlinked dir to be absent from root, err=%v", err)
	}

	// Creating, closing, and re-reading files inside an unlinked pinned *Root must NOT GC them prematurely.
	if err := r.WriteFile("orphan.txt", []byte("still-alive"), 0o644); err != nil {
		t.Fatalf("r.WriteFile on unlinked root: %v", err)
	}
	got, err := r.ReadFile("orphan.txt")
	if err != nil || string(got) != "still-alive" {
		t.Fatalf("r.ReadFile(orphan.txt) = (%q, %v), want (%q, nil)", got, err, "still-alive")
	}

	if err := r.Mkdir("sub", 0o755); err != nil {
		t.Fatalf("r.Mkdir on unlinked root: %v", err)
	}
	if err := r.WriteFile("sub/deep.txt", []byte("nested-payload"), 0o644); err != nil {
		t.Fatalf("r.WriteFile(sub/deep.txt): %v", err)
	}
	if got, err := r.ReadFile("sub/deep.txt"); err != nil || string(got) != "nested-payload" {
		t.Fatalf("r.ReadFile(sub/deep.txt) = (%q, %v), want (%q, nil)", got, err, "nested-payload")
	}

	// Disk is now at MaxFiles (5/5 inodes): creating another file must fail with ErrNoSpace.
	if err := d.WriteFile("overflow.txt", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace at MaxFiles=5, got %v", err)
	}

	// Removing orphan.txt inside the unlinked root immediately frees 1 inode slot.
	if err := r.Remove("orphan.txt"); err != nil {
		t.Fatalf("r.Remove(orphan.txt): %v", err)
	}
	if err := r.WriteFile("reused.txt", []byte("reused"), 0o644); err != nil {
		t.Fatalf("expected freed inode slot after r.Remove, got %v", err)
	}
	if got, err := r.ReadFile("reused.txt"); err != nil || string(got) != "reused" {
		t.Fatalf("r.ReadFile(reused.txt) = (%q, %v), want (%q, nil)", got, err, "reused")
	}

	// Open a nested *Root on "sub" and an open *File on "reused.txt" BEFORE closing outer r!
	subRoot, err := r.OpenRoot("sub")
	if err != nil {
		t.Fatalf("r.OpenRoot(sub): %v", err)
	}
	heldFile, err := r.Open("reused.txt")
	if err != nil {
		t.Fatalf("r.Open(reused.txt): %v", err)
	}

	// Closing outer r reclaims orphan_dir (1 slot freed), while preserving sub + sub/deep.txt
	// (reachable from open subRoot) and heldFile (openCount > 0)!
	if err := r.Close(); err != nil {
		t.Fatalf("r.Close: %v", err)
	}
	if got, err := subRoot.ReadFile("deep.txt"); err != nil || string(got) != "nested-payload" {
		t.Fatalf("subRoot.ReadFile after outer Close = (%q, %v), want (%q, nil)", got, err, "nested-payload")
	}
	buf := make([]byte, len("reused"))
	if n, err := heldFile.ReadAt(buf, 0); err != nil || string(buf[:n]) != "reused" {
		t.Fatalf("heldFile.ReadAt after outer Close = (%q, %v), want (%q, nil)", buf[:n], err, "reused")
	}

	// Closing heldFile and subRoot must reclaim all remaining unlinked inodes (back to 1/5 = root only).
	if err := heldFile.Close(); err != nil {
		t.Fatalf("heldFile.Close: %v", err)
	}
	if err := subRoot.Close(); err != nil {
		t.Fatalf("subRoot.Close: %v", err)
	}

	// Verify full MaxFiles recovery: we can now create 4 fresh files (inodes 2..5).
	for i := range 4 {
		name := string(rune('a'+i)) + ".txt"
		if err := d.WriteFile(name, []byte("ok"), 0o644); err != nil {
			t.Fatalf("after unlinked root GC, WriteFile(%q) failed: %v", name, err)
		}
	}
	if err := d.WriteFile("fifth.txt", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace on 5th file (6th inode), got %v", err)
	}

	// Genuine CapacityBytes exhaustion & recovery on an unlinked pinned *Root:
	// Fill all 4 full 4096-byte sectors inside an unlinked root, assert sim.ErrNoSpace,
	// then close the unlinked root and prove UsedBytes() == 0 and a fresh 4-sector write succeeds.
	dCap := sim.NewDisk(sim.DiskConfig{
		CapacityBytes: 4 * 4096,
	})
	if err := dCap.Mkdir("unlinked_cap", 0o755); err != nil {
		t.Fatal(err)
	}
	rCap, err := dCap.OpenRoot("unlinked_cap")
	if err != nil {
		t.Fatal(err)
	}
	if err := dCap.Remove("unlinked_cap"); err != nil {
		t.Fatal(err)
	}
	twoSectors := bytes.Repeat([]byte("A"), 2*4096)
	if err := rCap.WriteFile("part1.bin", twoSectors, 0o644); err != nil {
		t.Fatalf("rCap.WriteFile(part1.bin): %v", err)
	}
	if err := rCap.WriteFile("part2.bin", twoSectors, 0o644); err != nil {
		t.Fatalf("rCap.WriteFile(part2.bin): %v", err)
	}
	if got := dCap.UsedBytes(); got != 4*4096 {
		t.Fatalf("UsedBytes() after filling 4 sectors = %d, want %d", got, 4*4096)
	}
	// Disk is now completely full (4/4 sectors): writing even 1 more byte must fail with ErrNoSpace.
	if err := dCap.WriteFile("overflow_cap.bin", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected sim.ErrNoSpace when 4 sectors exhausted, got %v", err)
	}
	// Remove the empty overflow file created before write failed so we check pure unlinked GC.
	_ = dCap.Remove("overflow_cap.bin")

	// Closing the unlinked root must reclaim all 4 sectors -> UsedBytes() == 0.
	if err := rCap.Close(); err != nil {
		t.Fatalf("rCap.Close: %v", err)
	}
	if got := dCap.UsedBytes(); got != 0 {
		t.Fatalf("UsedBytes() after closing unlinked root = %d, want 0", got)
	}
	fourSectors := bytes.Repeat([]byte("B"), 4*4096)
	if err := dCap.WriteFile("fresh4.bin", fourSectors, 0o644); err != nil {
		t.Fatalf("fresh 4-sector write after unlinked root GC failed: %v", err)
	}
	if got := dCap.UsedBytes(); got != 4*4096 {
		t.Fatalf("UsedBytes() after fresh 4-sector write = %d, want %d", got, 4*4096)
	}
}

func TestDiskRoot_CloseLinkedDirAndDeepUnlinkedSubtreeGC(t *testing.T) {
	// MaxFiles = 6: root(1) + live(2) + a(3) + b(4) + f1(5) + f2(6).
	d := sim.NewDisk(sim.DiskConfig{MaxFiles: 6})
	if err := d.MkdirAll("live/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("live/a/f1.txt", []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("live/a/b/f2.txt", []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Closing a *Root on a still-linked directory must preserve the directory and its subtree.
	rLive, err := d.OpenRoot("live")
	if err != nil {
		t.Fatal(err)
	}
	if err := rLive.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadFile("live/a/b/f2.txt"); err != nil || string(got) != "two" {
		t.Fatalf("still-linked subtree lost after root.Close: got %q err=%v", got, err)
	}

	// Unlink an empty dir pinned by rOuter, populate nested subtrees under it, pin inner subtree
	// with rInner, close rOuter, and verify unpinned branch is reclaimed while rInner survives!
	d2 := sim.NewDisk(sim.DiskConfig{MaxFiles: 6})
	if err := d2.Mkdir("tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	rOuter, err := d2.OpenRoot("tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := d2.Remove("tmp"); err != nil {
		t.Fatal(err)
	}
	if err := rOuter.MkdirAll("keep/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rOuter.WriteFile("keep/sub/ok.txt", []byte("alive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rOuter.WriteFile("drop.txt", []byte("gone"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 6/6 inodes used: root, tmp, keep, sub, ok.txt, drop.txt.
	if err := d2.WriteFile("full.txt", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace at 6/6 inodes, got %v", err)
	}
	rInner, err := rOuter.OpenRoot("keep")
	if err != nil {
		t.Fatal(err)
	}
	// Closing rOuter reclaims tmp + drop.txt (2 slots), keeping keep + sub + ok.txt!
	if err := rOuter.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := rInner.ReadFile("sub/ok.txt"); err != nil || string(got) != "alive" {
		t.Fatalf("rInner.ReadFile = (%q, %v), want (alive, nil)", got, err)
	}
	// Exactly 2 inode slots were freed.
	for _, nm := range []string{"slot1.txt", "slot2.txt"} {
		if err := d2.WriteFile(nm, []byte("ok"), 0o644); err != nil {
			t.Fatalf("expected freed slot for %s: %v", nm, err)
		}
	}
	if err := d2.WriteFile("slot3.txt", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace after filling 2 freed slots, got %v", err)
	}
	// Closing rInner reclaims keep + sub + ok.txt (3 more slots).
	if err := rInner.Close(); err != nil {
		t.Fatal(err)
	}
	for _, nm := range []string{"slot3.txt", "slot4.txt", "slot5.txt"} {
		if err := d2.WriteFile(nm, []byte("ok"), 0o644); err != nil {
			t.Fatalf("expected freed slot for %s after rInner.Close: %v", nm, err)
		}
	}
}

func TestDiskRoot_TestFSChmodReadDirFaultsAndFlagMatrix(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	if err := d.MkdirAll("box/sub/empty", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("box/alpha.txt", []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("box/sub/beta.txt", []byte("beta"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := d.OpenRoot("box")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. fstest.TestFS on sim.Root.FS().
	if err := fstest.TestFS(root.FS(), "alpha.txt", "sub", "sub/beta.txt", "sub/empty"); err != nil {
		t.Fatalf("fstest.TestFS(root.FS()) failed: %v", err)
	}

	// 2. Direct Root.ReadDir tests.
	entries, err := root.ReadDir(".")
	if err != nil {
		t.Fatalf("root.ReadDir('.'): %v", err)
	}
	if len(entries) != 2 || entries[0].Name() != "alpha.txt" || entries[0].IsDir() || entries[1].Name() != "sub" || !entries[1].IsDir() {
		t.Fatalf("unexpected root.ReadDir('.') entries: %+v", entries)
	}
	if _, err := root.ReadDir("alpha.txt"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("root.ReadDir(file) err = %v, want ENOTDIR", err)
	}
	if _, err := root.ReadDir("../box"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("root.ReadDir(escape) err = %v, want ErrInvalid", err)
	}
	if _, err := (*sim.Root)(nil).ReadDir("."); err == nil {
		t.Fatal("nil Root.ReadDir succeeded, want error")
	}

	// 3. Direct Root.Chmod tests.
	if err := root.Chmod("alpha.txt", 0o750); err != nil {
		t.Fatalf("root.Chmod(file): %v", err)
	}
	info, err := root.Stat("alpha.txt")
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("after Chmod(0o750): mode=%v err=%v", info.Mode(), err)
	}
	if err := root.Chmod("sub", 0o700); err != nil {
		t.Fatalf("root.Chmod(dir): %v", err)
	}
	dinfo, err := root.Stat("sub")
	if err != nil || !dinfo.IsDir() || dinfo.Mode().Perm() != 0o700 {
		t.Fatalf("after dir Chmod(0o700): mode=%v err=%v", dinfo.Mode(), err)
	}
	if err := root.Chmod("missing", 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("root.Chmod(missing) err = %v, want ErrNotExist", err)
	}
	if err := (*sim.Root)(nil).Chmod("alpha.txt", 0o644); err == nil {
		t.Fatal("nil Root.Chmod succeeded, want error")
	}

	// 4. Root.ReadFile on directory returns fs.ErrInvalid.
	if _, err := root.ReadFile("sub"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("root.ReadFile(dir) err = %v, want fs.ErrInvalid", err)
	}

	// 5. Root.OpenFile flag matrix.
	// O_CREATE|O_EXCL: fails on existing, succeeds on new.
	if _, err := root.OpenFile("alpha.txt", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("O_CREATE|O_EXCL on existing err = %v, want fs.ErrExist", err)
	}
	fExcl, err := root.OpenFile("excl.txt", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("O_CREATE|O_EXCL on new: %v", err)
	}
	if _, err := fExcl.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	_ = fExcl.Close()

	// O_APPEND: appends even after Seek(0, SeekStart).
	fApp, err := root.OpenFile("excl.txt", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("O_APPEND open: %v", err)
	}
	_, _ = fApp.Seek(0, io.SeekStart)
	if _, err := fApp.Write([]byte("-world")); err != nil {
		t.Fatal(err)
	}
	_ = fApp.Close()
	if got, err := root.ReadFile("excl.txt"); err != nil || string(got) != "hello-world" {
		t.Fatalf("after O_APPEND: got %q err=%v", got, err)
	}

	// O_TRUNC: truncates existing file to 0.
	fTrunc, err := root.OpenFile("excl.txt", os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("O_TRUNC open: %v", err)
	}
	_ = fTrunc.Close()
	if got, err := root.ReadFile("excl.txt"); err != nil || len(got) != 0 {
		t.Fatalf("after O_TRUNC: got %q err=%v", got, err)
	}

	// O_WRONLY on dir -> fs.ErrInvalid; unsupported O_SYNC -> fs.ErrInvalid; O_WRONLY|O_RDWR -> fs.ErrInvalid.
	if _, err := root.OpenFile("sub", os.O_WRONLY, 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("OpenFile(dir, O_WRONLY) err = %v, want fs.ErrInvalid", err)
	}
	if _, err := root.OpenFile("alpha.txt", os.O_WRONLY|os.O_SYNC, 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("OpenFile(O_SYNC) err = %v, want fs.ErrInvalid", err)
	}
	if _, err := root.OpenFile("alpha.txt", os.O_WRONLY|os.O_RDWR, 0); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("OpenFile(O_WRONLY|O_RDWR) err = %v, want fs.ErrInvalid", err)
	}

	// Root.Create creates and truncates.
	fCr, err := root.Create("created.txt")
	if err != nil {
		t.Fatalf("root.Create: %v", err)
	}
	_, _ = fCr.Write([]byte("abc"))
	_ = fCr.Close()
	fCr2, err := root.Create("created.txt")
	if err != nil {
		t.Fatalf("second root.Create: %v", err)
	}
	_ = fCr2.Close()
	if got, err := root.ReadFile("created.txt"); err != nil || len(got) != 0 {
		t.Fatalf("root.Create did not truncate: got %q err=%v", got, err)
	}

	// 6. Root under SetReadOnly / ArmPowerLoss / PowerLoss.
	d.SetReadOnly(true)
	if got, err := root.ReadFile("alpha.txt"); err != nil || string(got) != "alpha" {
		t.Fatalf("read under ReadOnly failed: %q %v", got, err)
	}
	if _, err := root.OpenFile("ro.txt", os.O_CREATE|os.O_WRONLY, 0o644); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("OpenFile(CREATE) under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.Mkdir("rodir", 0o755); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("Mkdir under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.MkdirAll("rodir/sub", 0o755); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("MkdirAll under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.Remove("alpha.txt"); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("Remove under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.RemoveAll("sub"); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("RemoveAll under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.Rename("alpha.txt", "alpha2.txt"); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("Rename under ReadOnly err = %v, want ErrReadOnly", err)
	}
	if err := root.Chmod("alpha.txt", 0o600); !errors.Is(err, sim.ErrReadOnly) {
		t.Fatalf("Chmod under ReadOnly err = %v, want ErrReadOnly", err)
	}
	d.SetReadOnly(false)

	// SyncAll so "box" survives power loss, then ArmPowerLoss on next mutation!
	if err := d.SyncAll(); err != nil {
		t.Fatal(err)
	}
	d.ArmPowerLoss(0, sim.CrashPlan{})
	if err := root.Chmod("alpha.txt", 0o600); !errors.Is(err, sim.ErrPowerLoss) {
		t.Fatalf("Chmod on armed power loss err = %v, want ErrPowerLoss", err)
	}
	if !d.IsDead() {
		t.Fatal("expected disk to be dead after armed power loss fired")
	}
	if _, err := root.Stat("alpha.txt"); !errors.Is(err, sim.ErrPowerLoss) {
		t.Fatalf("Stat on dead disk err = %v, want ErrPowerLoss", err)
	}
	d.Reboot()
	if _, err := root.Stat("alpha.txt"); !errors.Is(err, sim.ErrFileClosed) {
		t.Fatalf("Stat on root after Reboot err = %v, want ErrFileClosed", err)
	}
}

func TestDiskRoot_RenameAndRemoveEdgeMatrix(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	if err := d.MkdirAll("r/d1/child", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.MkdirAll("r/d_empty", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("r/f1.txt", []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("r/f2.txt", []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("r/d1/child/leaf.txt", []byte("leaf"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := d.OpenRoot("r")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Rename matrix:
	// 1. Self-rename is a no-op.
	if err := root.Rename("f1.txt", "f1.txt"); err != nil {
		t.Fatalf("self-rename: %v", err)
	}
	// 2. File -> existing file overwrites.
	if err := root.Rename("f1.txt", "f2.txt"); err != nil {
		t.Fatalf("file->file rename: %v", err)
	}
	if got, err := root.ReadFile("f2.txt"); err != nil || string(got) != "one" {
		t.Fatalf("after overwrite rename: got %q err=%v", got, err)
	}
	if _, err := root.Stat("f1.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old name f1.txt still exists: %v", err)
	}
	// 3. File -> dir fails with fs.ErrInvalid; dir -> file fails with fs.ErrInvalid.
	var le *os.LinkError
	if err := root.Rename("f2.txt", "d_empty"); !errors.As(err, &le) || !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("file->dir rename err = %v, want *LinkError(ErrInvalid)", err)
	}
	if err := root.Rename("d_empty", "f2.txt"); !errors.As(err, &le) || !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("dir->file rename err = %v, want *LinkError(ErrInvalid)", err)
	}
	// 4. Dir -> non-empty dir fails with fs.ErrExist.
	if err := root.Rename("d_empty", "d1"); !errors.As(err, &le) || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("dir->non-empty dir rename err = %v, want *LinkError(ErrExist)", err)
	}
	// 5. Dir -> empty dir succeeds and preserves subtree.
	if err := root.Rename("d1", "d_empty"); err != nil {
		t.Fatalf("dir->empty dir rename: %v", err)
	}
	if got, err := root.ReadFile("d_empty/child/leaf.txt"); err != nil || string(got) != "leaf" {
		t.Fatalf("moved dir leaf = %q err=%v", got, err)
	}
	// 6. Missing source, missing dst parent, "." / "..", nil root.
	if err := root.Rename("nope", "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing src rename err = %v", err)
	}
	if err := root.Rename("f2.txt", "no_parent/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing dst parent rename err = %v", err)
	}
	if err := root.Rename(".", "x"); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("rename '.' err = %v, want EINVAL", err)
	}
	if err := root.Rename("f2.txt", "."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("rename to '.' err = %v, want EINVAL", err)
	}
	if err := (*sim.Root)(nil).Rename("a", "b"); !errors.As(err, &le) {
		t.Fatalf("nil Root.Rename err = %v, want *os.LinkError", err)
	}

	// Remove / RemoveAll edge cases:
	if err := root.Remove("d_empty"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Remove non-empty dir err = %v, want fs.ErrExist", err)
	}
	if err := root.Remove("no_such_file"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Remove missing err = %v, want fs.ErrNotExist", err)
	}
	if err := root.Remove("."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Remove('.') err = %v, want EINVAL", err)
	}
	if err := root.Remove("d_empty/.."); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Remove('d_empty/..') err = %v, want EINVAL", err)
	}
	if err := root.RemoveAll("no_such_tree"); err != nil {
		t.Fatalf("RemoveAll(missing) err = %v, want nil", err)
	}
	if err := root.RemoveAll("f2.txt/child"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("RemoveAll(under file) err = %v, want ENOTDIR", err)
	}
	if err := root.RemoveAll("d_empty"); err != nil {
		t.Fatalf("RemoveAll(d_empty): %v", err)
	}
	if _, err := root.Stat("d_empty"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("d_empty still exists after RemoveAll: %v", err)
	}
	if err := root.Remove("f2.txt"); err != nil {
		t.Fatalf("Remove(f2.txt): %v", err)
	}
}
