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

	// RemoveAll(".") must fail with EINVAL and preserve contents.
	if err := root.RemoveAll("."); !errors.Is(err, syscall.EINVAL) && err == nil {
		t.Fatalf("RemoveAll('.') err=%v, want error", err)
	} else if err == nil {
		t.Fatal("RemoveAll('.') succeeded, want EINVAL")
	} else if err.Error() == "" || !errors.Is(err, fs.ErrInvalid) && err.(*fs.PathError).Err.Error() != "invalid argument" {
		t.Fatalf("RemoveAll('.') unexpected err=%v", err)
	}
	if _, err := root.Stat("file.txt"); err != nil {
		t.Fatalf("RemoveAll('.') deleted contents: %v", err)
	}

	// Renaming a directory into its own descendant must fail.
	if err := root.Rename("sub", "sub/nested"); err == nil {
		t.Fatal("Rename dir into own descendant succeeded, want error")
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
}
