package os_test

import (
	"errors"
	"io/fs"
	stdos "os"
	"path/filepath"
	"testing"
	"testing/fstest"

	injectos "github.com/ironpark/homun/inject/os"
	"github.com/ironpark/homun/sim"
)

func TestInjectOS_TruncateSameFileOpenRootOpenInRoot(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "vfs")
	unmount := sim.MountDisk(mount, d)
	defer unmount()

	// Also verify host OS fallback side-by-side on a separate temp dir.
	hostDir := t.TempDir()

	for _, tc := range []struct {
		name string
		base string
	}{
		{name: "sim", base: mount},
		{name: "host", base: hostDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := filepath.Join(tc.base, "sub")
			if err := injectos.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			fPath := filepath.Join(sub, "hello.txt")
			if err := injectos.WriteFile(fPath, []byte("hello world"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Truncate.
			if err := injectos.Truncate(fPath, 5); err != nil {
				t.Fatal(err)
			}
			got, err := injectos.ReadFile(fPath)
			if err != nil || string(got) != "hello" {
				t.Fatalf("after Truncate(5): got %q err=%v", got, err)
			}

			// SameFile across rename (warm Windows lazy file-ID lookup before rename).
			fi1, err := injectos.Stat(fPath)
			if err != nil {
				t.Fatal(err)
			}
			if !injectos.SameFile(fi1, fi1) {
				t.Fatal("expected SameFile(fi1, fi1) == true")
			}
			moved := filepath.Join(sub, "moved.txt")
			if err := injectos.Rename(fPath, moved); err != nil {
				t.Fatal(err)
			}
			fi2, err := injectos.Stat(moved)
			if err != nil {
				t.Fatal(err)
			}
			if !injectos.SameFile(fi1, fi2) {
				t.Fatal("expected SameFile(before, after rename) == true")
			}

			// OpenRoot & OpenInRoot.
			r, err := injectos.OpenRoot(sub)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := r.WriteFile("inside.txt", []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Open("../escape.txt"); err == nil {
				t.Fatal("Open(../escape.txt) succeeded, want error")
			}
			if got, err := r.ReadFile("inside.txt"); err != nil || string(got) != "ok" {
				t.Fatalf("root.ReadFile got %q err=%v", got, err)
			}

			f, err := injectos.OpenInRoot(sub, "inside.txt")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if fi, err := f.Stat(); err != nil || fi.Size() != 2 {
				t.Fatalf("OpenInRoot file Stat fi=%v err=%v", fi, err)
			}
			if tc.name == "sim" {
				if err := r.Chown("inside.txt", 0, 0); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Root.Chown err=%v, want ErrUnsupported", err)
				}
				if _, err := r.Readlink("inside.txt"); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Root.Readlink err=%v, want ErrUnsupported", err)
				}
				if err := r.Symlink("a", "b"); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Root.Symlink err=%v, want ErrUnsupported", err)
				}
				if err := r.Link("inside.txt", "hard"); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Root.Link err=%v, want ErrUnsupported", err)
				}
			}
		})
	}
}

func TestInjectOS_DirFSAndMountRootNameRemap(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "appfs")
	if err := d.MkdirAll("dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteFile("dir/a.txt", []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	unmount := sim.MountDisk(mount, d)
	defer unmount()

	// Mount root Stat/Lstat must report basename ("appfs"), not ".".
	st, err := injectos.Stat(mount)
	if err != nil {
		t.Fatal(err)
	}
	if st.Name() != "appfs" {
		t.Fatalf("mount root Stat().Name() = %q, want %q", st.Name(), "appfs")
	}

	// DirFS resolves dynamically at call time, returns *injectos.File from Open,
	// and reports Name() == "." for Stat(".") (matching stdlib os.DirFS).
	fsys := injectos.DirFS(mount)
	dotInfo, err := fs.Stat(fsys, ".")
	if err != nil || dotInfo.Name() != "." {
		t.Fatalf("DirFS.Stat('.') = (%v, %v), want Name()=='.'", dotInfo, err)
	}
	r, err := injectos.OpenRoot(mount)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name() != mount {
		r.Close()
		t.Fatalf("OpenRoot().Name() = %q, want %q", r.Name(), mount)
	}
	rf, err := r.Open("dir/a.txt")
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	if want := mount + string(filepath.Separator) + "dir/a.txt"; rf.Name() != want {
		rf.Close()
		r.Close()
		t.Fatalf("Root.Open().Name() = %q, want %q", rf.Name(), want)
	}
	rf.Close()
	r.Close()
	f, err := fsys.Open("dir/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.(*injectos.File); !ok {
		f.Close()
		t.Fatalf("DirFS.Open returned %T, want *injectos.File", f)
	}
	f.Close()

	rl, ok := fsys.(fs.ReadLinkFS)
	if !ok {
		t.Fatal("DirFS does not implement fs.ReadLinkFS")
	}
	if _, err := rl.ReadLink("dir/a.txt"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("sim DirFS.ReadLink err=%v, want ErrUnsupported", err)
	}
	if err := fstest.TestFS(fsys, "dir/a.txt"); err != nil {
		t.Fatalf("fstest.TestFS(DirFS): %v", err)
	}
}

// unmountOnOpenFS unmounts a disk during CopyFS traversal to prove destination root pinning.
type unmountOnOpenFS struct {
	base    fs.FS
	unmount func()
	fired   bool
}

func (u *unmountOnOpenFS) Open(name string) (fs.File, error) {
	if !u.fired && name == "b.txt" {
		u.fired = true
		u.unmount()
	}
	return u.base.Open(name)
}

func TestInjectOS_CopyFSPinnedAndSymlinkUnsupported(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "dst")
	unmount := sim.MountDisk(mount, d)
	unmounted := false
	safeUnmount := func() {
		if !unmounted {
			unmounted = true
			unmount()
		}
	}
	defer safeUnmount()

	src := fstest.MapFS{
		"a.txt":     {Data: []byte("aaa"), Mode: 0o644},
		"sub/b.txt": {Data: []byte("bbb"), Mode: 0o755},
	}
	if err := injectos.CopyFS(filepath.Join(mount, "copy1"), src); err != nil {
		t.Fatalf("CopyFS: %v", err)
	}
	got, err := d.ReadFile("copy1/sub/b.txt")
	if err != nil || string(got) != "bbb" {
		t.Fatalf("copy1/sub/b.txt got %q err=%v", got, err)
	}
	// Copying again must fail with fs.ErrExist (O_EXCL semantics).
	if err := injectos.CopyFS(filepath.Join(mount, "copy1"), src); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second CopyFS err=%v, want fs.ErrExist", err)
	}
	// Symlink entries must return errors.ErrUnsupported on sim.Disk.
	withSym := fstest.MapFS{
		"lnk": {Data: []byte("target"), Mode: fs.ModeSymlink | 0o777},
	}
	if err := injectos.CopyFS(filepath.Join(mount, "copy_sym"), withSym); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("CopyFS symlink err=%v, want ErrUnsupported", err)
	}

	// Pinning test: unmount mid-traversal; "b.txt" must still land on sim.Disk, NOT host OS.
	dstDir := filepath.Join(mount, "pinned")
	pinSrc := &unmountOnOpenFS{
		base: fstest.MapFS{
			"a.txt": {Data: []byte("1"), Mode: 0o644},
			"b.txt": {Data: []byte("2"), Mode: 0o644},
		},
		unmount: safeUnmount,
	}
	if err := injectos.CopyFS(dstDir, pinSrc); err != nil {
		t.Fatalf("pinned CopyFS: %v", err)
	}
	if got, err := d.ReadFile("pinned/b.txt"); err != nil || string(got) != "2" {
		t.Fatalf("pinned/b.txt missing from sim.Disk: got %q err=%v", got, err)
	}
	if _, err := stdos.Stat(filepath.Join(dstDir, "b.txt")); !errors.Is(err, stdos.ErrNotExist) {
		t.Fatalf("pinned CopyFS leaked write to host OS: err=%v", err)
	}
}

type failRootStatFS struct {
	err error
}

func (f failRootStatFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: f.err}
}

func TestInjectOS_FileStatRemapDirFSJoinCopyFSAndRootAlive(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	if err := d.WriteFile("a.txt", []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.SyncAll()
	mount := filepath.Join(t.TempDir(), "appfs")
	unmount := sim.MountDisk(mount, d)
	defer unmount()

	// File.Stat() on a mounted root handle must report basename ("appfs"), not ".".
	mf, err := injectos.Open(mount)
	if err != nil {
		t.Fatal(err)
	}
	info, err := mf.Stat()
	mf.Close()
	if err != nil || info.Name() != "appfs" {
		t.Fatalf("File.Stat() on mount root = (%v, %v), want Name()=%q", info, err, "appfs")
	}

	// CopyFS must not create dstDir when "." fails.
	errSentinel := errors.New("root stat boom")
	noCreate := filepath.Join(mount, "never-created")
	if err := injectos.CopyFS(noCreate, failRootStatFS{err: errSentinel}); !errors.Is(err, errSentinel) {
		t.Fatalf("CopyFS(failRootStatFS) err=%v, want %v", err, errSentinel)
	}
	if _, err := d.Stat("never-created"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CopyFS created destination dir on failing '.': err=%v", err)
	}

	// Root unsupported ops must check closed/dead/rebooted state first.
	r, err := injectos.OpenRoot(mount)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Readlink("a.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Root.Readlink err=%v, want fs.ErrClosed", err)
	}
	if err := r.Chown("a.txt", 0, 0); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Root.Chown err=%v, want fs.ErrClosed", err)
	}
	if err := r.Link("a.txt", "b.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Root.Link err=%v, want fs.ErrClosed", err)
	}
	if err := r.Symlink("a.txt", "b.txt"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Root.Symlink err=%v, want fs.ErrClosed", err)
	}

	r2, err := injectos.OpenRoot(mount)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	d.PowerLoss(sim.CrashPlan{})
	if _, err := r2.Readlink("a.txt"); !errors.Is(err, sim.ErrFileClosed) {
		t.Fatalf("rebooted Root.Readlink err=%v, want sim.ErrFileClosed", err)
	}
	if err := r2.Chown("a.txt", 0, 0); !errors.Is(err, sim.ErrFileClosed) {
		t.Fatalf("rebooted Root.Chown err=%v, want sim.ErrFileClosed", err)
	}
	var le *stdos.LinkError
	if err := r2.Symlink("a.txt", "b.txt"); !errors.As(err, &le) || !errors.Is(err, sim.ErrFileClosed) {
		t.Fatalf("rebooted Root.Symlink err=%v, want *os.LinkError wrapping sim.ErrFileClosed", err)
	}

	// DirFS join must not double separator on "/" and must preserve "./" on ".".
	unbind := sim.BindDisk(d)
	defer unbind()
	fSlash, err := injectos.DirFS("/").Open("a.txt")
	if err != nil {
		t.Fatalf("DirFS(/).Open(a.txt): %v", err)
	}
	if got := fSlash.(*injectos.File).Name(); got != "/a.txt" {
		fSlash.Close()
		t.Fatalf("DirFS(/).Open(a.txt).Name() = %q, want %q", got, "/a.txt")
	}
	fSlash.Close()

	fDot, err := injectos.DirFS(".").Open("a.txt")
	if err != nil {
		t.Fatalf("DirFS(.).Open(a.txt): %v", err)
	}
	wantDot := "." + string(filepath.Separator) + "a.txt"
	if got := fDot.(*injectos.File).Name(); got != wantDot {
		fDot.Close()
		t.Fatalf("DirFS(.).Open(a.txt).Name() = %q, want %q", got, wantDot)
	}
	fDot.Close()
}
