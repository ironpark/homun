package sim_test

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"testing"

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
