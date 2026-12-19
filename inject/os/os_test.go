package os_test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	stdos "os"
	"path/filepath"
	"testing"

	injectos "github.com/ironpark/homun/inject/os"
	"github.com/ironpark/homun/sim"
)

func TestInjectOSUnboundFallback(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "a", "b")
	if err := injectos.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := injectos.Mkdir(filepath.Join(dir, "single"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	p1 := filepath.Join(sub, "f1.txt")
	if err := injectos.WriteFile(p1, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := injectos.ReadFile(p1)
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile = %q err=%v", got, err)
	}
	if err := injectos.Chmod(p1, 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if _, err := injectos.Lstat(p1); err != nil {
		t.Fatalf("Lstat: %v", err)
	}

	tf, err := injectos.CreateTemp(sub, "tmp-*.dat")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	if _, err := tf.WriteString("abcd"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if _, err := tf.WriteAt([]byte("XY"), 1); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := tf.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := tf.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := tf.Read(buf); err != nil || string(buf) != "aXYd" {
		t.Fatalf("Read = %q err=%v", buf, err)
	}
	at := make([]byte, 2)
	if _, err := tf.ReadAt(at, 1); err != nil || string(at) != "XY" {
		t.Fatalf("ReadAt = %q err=%v", at, err)
	}
	if err := tf.Truncate(2); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if info, err := tf.Stat(); err != nil || info.Size() != 2 {
		t.Fatalf("Stat = %v err=%v", info, err)
	}
	tmpPath := tf.Name()
	if err := tf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	p3 := filepath.Join(sub, "renamed.dat")
	if err := injectos.Rename(tmpPath, p3); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := injectos.Stat(p3); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	td, err := injectos.MkdirTemp(sub, "dir-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := injectos.Remove(td); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if entries, err := injectos.ReadDir(sub); err != nil || len(entries) != 2 {
		t.Fatalf("ReadDir = %d err=%v", len(entries), err)
	}
	df, err := injectos.Open(sub)
	if err != nil {
		t.Fatalf("Open dir: %v", err)
	}
	names, err := df.Readdirnames(-1)
	if err != nil || len(names) != 2 {
		t.Fatalf("Readdirnames = %v err=%v", names, err)
	}
	_ = df.Close()

	if err := injectos.RemoveAll(filepath.Join(dir, "a")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := injectos.Stat(p1); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}

	// Nil receiver safety.
	var nf *injectos.File
	if nf.Name() != "" {
		t.Fatalf("nil Name() should be empty")
	}
	if _, err := nf.Read(nil); !errors.Is(err, stdos.ErrInvalid) {
		t.Fatalf("nil Read = %v, want os.ErrInvalid", err)
	}
	if err := nf.Close(); !errors.Is(err, stdos.ErrInvalid) {
		t.Fatalf("nil Close = %v, want os.ErrInvalid", err)
	}
}

func TestInjectOSMultiNodeMountIsolationAndStrictMode(t *testing.T) {
	base := t.TempDir()
	m0 := filepath.Join(base, "n0")
	m1 := filepath.Join(base, "n1")
	m0Sib := filepath.Join(base, "n0_extra")

	d0 := sim.NewDisk(sim.DiskConfig{})
	d1 := sim.NewDisk(sim.DiskConfig{})

	defer sim.MountDisk(m0, d0)()
	defer sim.MountDisk(m1, d1)()

	// Write independent data into each node mount.
	p0 := filepath.Join(m0, "state.dat")
	p1 := filepath.Join(m1, "state.dat")
	if err := injectos.WriteFile(p0, []byte("node-zero"), 0o644); err != nil {
		t.Fatalf("WriteFile n0: %v", err)
	}
	if err := injectos.WriteFile(p1, []byte("node-one"), 0o644); err != nil {
		t.Fatalf("WriteFile n1: %v", err)
	}

	// Verify isolation and raw path preservation.
	f0, err := injectos.Open(p0)
	if err != nil {
		t.Fatalf("Open n0: %v", err)
	}
	if f0.Name() != p0 {
		t.Fatalf("File.Name() = %q, want raw path %q", f0.Name(), p0)
	}
	_ = f0.Close()

	got0, err := d0.ReadFile("state.dat")
	if err != nil || !bytes.Equal(got0, []byte("node-zero")) {
		t.Fatalf("d0.ReadFile = %q err=%v", got0, err)
	}
	got1, err := d1.ReadFile("state.dat")
	if err != nil || !bytes.Equal(got1, []byte("node-one")) {
		t.Fatalf("d1.ReadFile = %q err=%v", got1, err)
	}

	// Same-mount Rename succeeds; cross-mount Rename fails with *os.LinkError wrapping ErrCrossDevice.
	p0b := filepath.Join(m0, "state2.dat")
	if err := injectos.Rename(p0, p0b); err != nil {
		t.Fatalf("same-mount Rename: %v", err)
	}
	err = injectos.Rename(p0b, filepath.Join(m1, "stolen.dat"))
	var le *stdos.LinkError
	if !errors.As(err, &le) || !errors.Is(err, sim.ErrCrossDevice) {
		t.Fatalf("cross-mount Rename = %T %v, want *os.LinkError(ErrCrossDevice)", err, err)
	}

	// Mount traversal escape via ".." (including redundant slashes and "." segments) must fail with ErrMountEscape.
	sep := string(filepath.Separator)
	for _, escapePath := range []string{
		m0 + sep + ".." + sep + "n1" + sep + "state.dat",
		filepath.Dir(m0) + sep + sep + filepath.Base(m0) + sep + ".." + sep + "n1" + sep + "state.dat",
		filepath.Dir(m0) + sep + "." + sep + filepath.Base(m0) + sep + ".." + sep + "host.dat",
	} {
		if _, err := injectos.ReadFile(escapePath); !errors.Is(err, sim.ErrMountEscape) {
			t.Fatalf("traversal escape %q = %v, want ErrMountEscape", escapePath, err)
		}
	}

	// Two distinct mount roots sharing the same *Disk must still reject cross-mount Rename.
	mShared := filepath.Join(base, "n0_alias")
	unmountShared := sim.MountDisk(mShared, d0)
	err = injectos.Rename(p0b, filepath.Join(mShared, "moved.dat"))
	unmountShared()
	if !errors.As(err, &le) || !errors.Is(err, sim.ErrCrossDevice) {
		t.Fatalf("cross-mount Rename on shared *Disk = %T %v, want *os.LinkError(ErrCrossDevice)", err, err)
	}

	// Strict mode rejects unmatched paths (including sibling sharing prefix "n0_extra").
	restoreStrict := sim.SetStrictDiskMount(true)
	defer restoreStrict()
	if _, err := injectos.Stat(filepath.Join(m0Sib, "x")); !errors.Is(err, sim.ErrUnmountedPath) {
		t.Fatalf("strict unmatched path = %v, want ErrUnmountedPath", err)
	}
	if err := injectos.Rename(filepath.Join(m0Sib, "a"), filepath.Join(m0Sib, "b")); !errors.Is(err, sim.ErrUnmountedPath) {
		t.Fatalf("strict unmatched Rename = %v, want ErrUnmountedPath", err)
	}
	restoreStrict()

	// CreateTemp inside a mounted root returns a full mounted raw path.
	tf, err := injectos.CreateTemp(m0, "wal-*.log")
	if err != nil {
		t.Fatalf("CreateTemp mounted: %v", err)
	}
	if filepath.Dir(tf.Name()) != m0 {
		t.Fatalf("CreateTemp Name() = %q, expected parent %q", tf.Name(), m0)
	}
	_ = tf.Close()
}

func TestInjectOSBoundDiskCrashDurability(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	defer sim.BindDisk(d)()

	if err := injectos.MkdirAll("data/wal", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := injectos.OpenFile("data/wal/tmp", stdos.O_CREATE|stdos.O_RDWR|stdos.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := f.Write([]byte("durable")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	_ = f.Close()
	if err := injectos.Rename("data/wal/tmp", "data/wal/state"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	for _, dir := range []string{"data/wal", "data", "."} {
		df, err := injectos.Open(dir)
		if err != nil {
			t.Fatalf("Open(%q): %v", dir, err)
		}
		if err := df.Sync(); err != nil {
			t.Fatalf("Sync(%q): %v", dir, err)
		}
		_ = df.Close()
	}
	if err := injectos.WriteFile("data/wal/ephemeral", []byte("lost"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	d.PowerLoss(sim.CrashPlan{})

	got, err := injectos.ReadFile("data/wal/state")
	if err != nil || string(got) != "durable" {
		t.Fatalf("post-crash state = %q err=%v", got, err)
	}
	if _, err := injectos.ReadFile("data/wal/ephemeral"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected ephemeral to vanish on PowerLoss, got %v", err)
	}
}

func TestInjectOSTempInvalidPatternPreservesPath(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "vfs")
	defer sim.MountDisk(mount, d)()

	mountSub := filepath.Join(mount, "sub")
	if err := injectos.MkdirAll(mountSub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if _, err := injectos.CreateTemp(mountSub, "a/b"); err == nil {
		t.Fatal("CreateTemp(mountSub, \"a/b\") succeeded, want error")
	} else {
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Path != "a/b" {
			t.Fatalf("CreateTemp err = %T %v, want *fs.PathError with Path=\"a/b\"", err, err)
		}
	}

	if _, err := injectos.MkdirTemp(mountSub, "a/b"); err == nil {
		t.Fatal("MkdirTemp(mountSub, \"a/b\") succeeded, want error")
	} else {
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Path != "a/b" {
			t.Fatalf("MkdirTemp err = %T %v, want *fs.PathError with Path=\"a/b\"", err, err)
		}
	}
}
