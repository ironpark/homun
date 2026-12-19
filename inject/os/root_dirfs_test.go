package os_test

import (
	"bytes"
	"errors"
	"io/fs"
	stdos "os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
	"time"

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

func TestInjectOS_RootFullDelegationSimHostAndNilZero(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "vfs")
	defer sim.MountDisk(mount, d)()
	hostDir := t.TempDir()

	for _, tc := range []struct {
		name string
		base string
	}{
		{name: "sim", base: mount},
		{name: "host", base: hostDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := injectos.OpenRoot(tc.base)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer r.Close()

			// Mkdir & MkdirAll.
			if err := r.Mkdir("single", 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if err := r.MkdirAll("deep/sub", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}

			// Create & Write.
			f, err := r.Create("created.txt")
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if _, err := f.WriteString("hello"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			// OpenFile with O_APPEND.
			af, err := r.OpenFile("created.txt", stdos.O_WRONLY|stdos.O_APPEND, 0)
			if err != nil {
				t.Fatalf("OpenFile(O_APPEND): %v", err)
			}
			if _, err := af.Write([]byte("-world")); err != nil {
				t.Fatal(err)
			}
			_ = af.Close()
			if got, err := r.ReadFile("created.txt"); err != nil || string(got) != "hello-world" {
				t.Fatalf("ReadFile = (%q, %v)", got, err)
			}

			// Stat, Lstat, Chmod.
			if tc.name == "host" && runtime.GOOS == "windows" {
				// Windows only honors the read-only attribute (0o444 vs 0o666), not Unix 0o600.
				if err := r.Chmod("created.txt", 0o444); err != nil {
					t.Fatalf("Chmod(0o444): %v", err)
				}
				if info, err := r.Stat("created.txt"); err != nil || info.Mode().Perm()&0o222 != 0 {
					t.Fatalf("Stat after Chmod(0o444) = (%v, %v)", info, err)
				}
				if err := r.Chmod("created.txt", 0o666); err != nil {
					t.Fatalf("Chmod(0o666): %v", err)
				}
			} else {
				if err := r.Chmod("created.txt", 0o600); err != nil {
					t.Fatalf("Chmod: %v", err)
				}
				if info, err := r.Stat("created.txt"); err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("Stat after Chmod = (%v, %v)", info, err)
				}
			}
			if info, err := r.Lstat("created.txt"); err != nil || info.Name() != "created.txt" {
				t.Fatalf("Lstat = (%v, %v)", info, err)
			}

			// OpenRoot nested & FS().
			subR, err := r.OpenRoot("deep")
			if err != nil {
				t.Fatalf("nested OpenRoot: %v", err)
			}
			if err := subR.WriteFile("sub/item.txt", []byte("nested"), 0o644); err != nil {
				t.Fatalf("subR.WriteFile: %v", err)
			}
			if data, err := fs.ReadFile(subR.FS(), "sub/item.txt"); err != nil || string(data) != "nested" {
				t.Fatalf("subR.FS().ReadFile = (%q, %v)", data, err)
			}
			_ = subR.Close()

			// Rename, Remove, RemoveAll.
			if err := r.Rename("created.txt", "renamed.txt"); err != nil {
				t.Fatalf("Rename: %v", err)
			}
			if err := r.Remove("single"); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if err := r.RemoveAll("deep"); err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}

			// Metadata & link methods: sim returns ErrUnsupported, host executes real syscalls.
			ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
			if tc.name == "sim" {
				if err := r.Lchown("renamed.txt", -1, -1); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Lchown err = %v, want ErrUnsupported", err)
				}
				if err := r.Chtimes("renamed.txt", ts, ts); !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("sim Chtimes err = %v, want ErrUnsupported", err)
				}
			} else {
				if runtime.GOOS == "windows" {
					if err := r.Chown("renamed.txt", -1, -1); !errors.Is(err, errors.ErrUnsupported) {
						t.Fatalf("windows host Chown(-1,-1) err = %v, want ErrUnsupported", err)
					}
					if err := r.Lchown("renamed.txt", -1, -1); !errors.Is(err, errors.ErrUnsupported) {
						t.Fatalf("windows host Lchown(-1,-1) err = %v, want ErrUnsupported", err)
					}
				} else {
					if err := r.Chown("renamed.txt", -1, -1); err != nil {
						t.Fatalf("host Chown(-1,-1): %v", err)
					}
					if err := r.Lchown("renamed.txt", -1, -1); err != nil {
						t.Fatalf("host Lchown(-1,-1): %v", err)
					}
				}
				if err := r.Chtimes("renamed.txt", ts, ts); err != nil {
					t.Fatalf("host Chtimes: %v", err)
				}
				if err := r.Link("renamed.txt", "hard.txt"); err != nil {
					t.Fatalf("host Link: %v", err)
				}
				if err := r.Symlink("renamed.txt", "sym.txt"); err != nil {
					if runtime.GOOS != "windows" {
						t.Fatalf("host Symlink: %v", err)
					}
				} else if target, err := r.Readlink("sym.txt"); err != nil || target != "renamed.txt" {
					t.Fatalf("host Readlink = (%q, %v), want renamed.txt", target, err)
				}
			}
		})
	}

	// Nil and zero *injectos.Root receiver checks across all methods.
	for _, r := range []*injectos.Root{nil, {}} {
		if r.Name() != "" {
			t.Fatalf("nil/zero Root.Name() = %q", r.Name())
		}
		if err := r.Close(); err != nil {
			t.Fatalf("nil/zero Root.Close() = %v", err)
		}
		if _, err := r.Open("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Open = %v", err)
		}
		if _, err := r.Create("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Create = %v", err)
		}
		if _, err := r.OpenFile("a", stdos.O_RDONLY, 0); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.OpenFile = %v", err)
		}
		if _, err := r.OpenRoot("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.OpenRoot = %v", err)
		}
		if _, err := r.ReadFile("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.ReadFile = %v", err)
		}
		if err := r.WriteFile("a", nil, 0o644); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.WriteFile = %v", err)
		}
		if err := r.Mkdir("a", 0o755); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Mkdir = %v", err)
		}
		if err := r.MkdirAll("a", 0o755); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.MkdirAll = %v", err)
		}
		if err := r.Remove("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Remove = %v", err)
		}
		if err := r.RemoveAll("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.RemoveAll = %v", err)
		}
		if err := r.Rename("a", "b"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Rename = %v", err)
		}
		if _, err := r.Stat("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Stat = %v", err)
		}
		if _, err := r.Lstat("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Lstat = %v", err)
		}
		if err := r.Chmod("a", 0o644); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Chmod = %v", err)
		}
		if _, err := r.FS().Open("a"); err == nil {
			t.Fatal("nil/zero Root.FS().Open succeeded, want error")
		}
		if err := r.Chown("a", 0, 0); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Chown = %v", err)
		}
		if err := r.Lchown("a", 0, 0); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Lchown = %v", err)
		}
		if err := r.Chtimes("a", time.Now(), time.Now()); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Chtimes = %v", err)
		}
		if err := r.Link("a", "b"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Link = %v", err)
		}
		if err := r.Symlink("a", "b"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Symlink = %v", err)
		}
		if _, err := r.Readlink("a"); !errors.Is(err, stdos.ErrInvalid) {
			t.Fatalf("nil/zero Root.Readlink = %v", err)
		}
	}
}

func TestInjectOS_SameFileEdgeCases(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "mntroot")
	defer sim.MountDisk(mount, d)()

	// injectos.Stat(mount) returns renamedFileInfo wrapping sim's root FileInfo.
	renamedFI, err := injectos.Stat(mount)
	if err != nil {
		t.Fatal(err)
	}
	rawSimFI, err := d.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if !injectos.SameFile(renamedFI, rawSimFI) || !injectos.SameFile(rawSimFI, renamedFI) || !injectos.SameFile(renamedFI, renamedFI) {
		t.Fatalf("SameFile failed to unwrap renamedFileInfo")
	}

	// Cross-backend (sim vs host) -> false.
	hostDir := t.TempDir()
	hostFI, err := stdos.Stat(hostDir)
	if err != nil {
		t.Fatal(err)
	}
	if injectos.SameFile(renamedFI, hostFI) || injectos.SameFile(hostFI, renamedFI) {
		t.Fatalf("SameFile(sim, host) = true, want false")
	}

	// Nil arguments -> false without panic.
	if injectos.SameFile(nil, renamedFI) || injectos.SameFile(renamedFI, nil) || injectos.SameFile(nil, nil) {
		t.Fatalf("SameFile with nil = true, want false")
	}
}

func TestInjectOS_DirFSEdgeCasesHostSymlinkDeadDiskAndRemap(t *testing.T) {
	// 1. DirFS("") fails on every operation.
	empty := injectos.DirFS("")
	if _, err := empty.Open("a"); err == nil {
		t.Fatal("DirFS('').Open succeeded")
	}
	if _, err := fs.Stat(empty, "a"); err == nil {
		t.Fatal("DirFS('').Stat succeeded")
	}
	if _, err := empty.(fs.ReadLinkFS).Lstat("a"); err == nil {
		t.Fatal("DirFS('').Lstat succeeded")
	}
	if _, err := empty.(fs.ReadLinkFS).ReadLink("a"); err == nil {
		t.Fatal("DirFS('').ReadLink succeeded")
	}
	if _, err := fs.ReadFile(empty, "a"); err == nil {
		t.Fatal("DirFS('').ReadFile succeeded")
	}
	if _, err := fs.ReadDir(empty, "."); err == nil {
		t.Fatal("DirFS('').ReadDir succeeded")
	}

	// 2. Invalid paths on DirFS return fs.ErrInvalid.
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "mnt")
	defer sim.MountDisk(mount, d)()
	simFS := injectos.DirFS(mount)
	for _, bad := range []string{"../escape", "/abs", ""} {
		if _, err := simFS.Open(bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.Open(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := fs.Stat(simFS, bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.Stat(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := simFS.(fs.ReadLinkFS).Lstat(bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.Lstat(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := simFS.(fs.ReadLinkFS).ReadLink(bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.ReadLink(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := fs.ReadFile(simFS, bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.ReadFile(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := fs.ReadDir(simFS, bad); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("DirFS.ReadDir(%q) = %v, want ErrInvalid", bad, err)
		}
	}

	// 3. Error path remapping: error Path is relative to DirFS, not full mount path.
	var pe *fs.PathError
	if _, err := fs.ReadFile(simFS, "sub/missing.txt"); !errors.As(err, &pe) || pe.Path != "sub/missing.txt" {
		t.Fatalf("DirFS.ReadFile(missing) err = %v, want Path='sub/missing.txt'", err)
	}
	if _, err := fs.ReadDir(simFS, "sub/missing"); !errors.As(err, &pe) || pe.Path != "sub/missing" {
		t.Fatalf("DirFS.ReadDir(missing) err = %v, want Path='sub/missing'", err)
	}

	// 4. Dead disk causes DirFS ops (including ReadLink) to return sim.ErrPowerLoss.
	d.ArmPowerLoss(0, sim.CrashPlan{})
	_ = d.WriteFile("trigger", []byte("x"), 0o644)
	if _, err := simFS.(fs.ReadLinkFS).ReadLink("a"); !errors.Is(err, sim.ErrPowerLoss) {
		t.Fatalf("dead disk DirFS.ReadLink err = %v, want ErrPowerLoss", err)
	}
	if _, err := simFS.Open("a"); !errors.Is(err, sim.ErrPowerLoss) {
		t.Fatalf("dead disk DirFS.Open err = %v, want ErrPowerLoss", err)
	}
	d.Reboot()

	// 5. Unbound host symlink Lstat / ReadLink.
	hostDir := t.TempDir()
	if err := stdos.WriteFile(filepath.Join(hostDir, "real.txt"), []byte("target-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := stdos.Symlink("real.txt", filepath.Join(hostDir, "link.txt")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable on windows: %v", err)
		}
		t.Fatal(err)
	}
	hostFS := injectos.DirFS(hostDir).(fs.ReadLinkFS)
	li, err := hostFS.Lstat("link.txt")
	if err != nil || li.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("host DirFS.Lstat(symlink) = (%v, %v), want ModeSymlink", li, err)
	}
	target, err := hostFS.ReadLink("link.txt")
	if err != nil || target != "real.txt" {
		t.Fatalf("host DirFS.ReadLink(symlink) = (%q, %v), want real.txt", target, err)
	}
}

type customRootModeFS struct {
	rootMode fs.FileMode
}

type customFileInfo struct {
	name string
	mode fs.FileMode
}

func (c customFileInfo) Name() string       { return c.name }
func (c customFileInfo) Size() int64        { return 0 }
func (c customFileInfo) Mode() fs.FileMode  { return c.mode }
func (c customFileInfo) ModTime() time.Time { return time.Time{} }
func (c customFileInfo) IsDir() bool        { return c.mode.IsDir() }
func (c customFileInfo) Sys() any           { return nil }

type customFile struct {
	info customFileInfo
}

func (f customFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f customFile) Read([]byte) (int, error)   { return 0, nil }
func (f customFile) Close() error               { return nil }

func (c customRootModeFS) Open(name string) (fs.File, error) {
	return customFile{info: customFileInfo{name: name, mode: c.rootMode}}, nil
}

func TestInjectOS_CopyFSHostFallbackEdgeModesExecBitsAndFaults(t *testing.T) {
	// 1. Host fallback.
	hostDst := filepath.Join(t.TempDir(), "copied")
	src := fstest.MapFS{
		"run.sh":   {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"note.txt": {Data: []byte("plain"), Mode: 0o644},
	}
	if err := injectos.CopyFS(hostDst, src); err != nil {
		t.Fatalf("host CopyFS: %v", err)
	}
	if got, err := stdos.ReadFile(filepath.Join(hostDst, "note.txt")); err != nil || string(got) != "plain" {
		t.Fatalf("host CopyFS note.txt = (%q, %v)", got, err)
	}

	// 2. Exec bit preservation on sim.Disk.
	d := sim.NewDisk(sim.DiskConfig{})
	mount := filepath.Join(t.TempDir(), "vfs")
	defer sim.MountDisk(mount, d)()

	if err := injectos.CopyFS(filepath.Join(mount, "exec_test"), src); err != nil {
		t.Fatalf("sim CopyFS exec_test: %v", err)
	}
	execInfo, err := d.Stat("exec_test/run.sh")
	if err != nil || execInfo.Mode().Perm()&0o111 != 0o111 {
		t.Fatalf("CopyFS exec bit lost: mode=%v err=%v", execInfo.Mode(), err)
	}
	plainInfo, err := d.Stat("exec_test/note.txt")
	if err != nil || plainInfo.Mode().Perm()&0o111 != 0 {
		t.Fatalf("CopyFS set exec bit on non-exec file: mode=%v err=%v", plainInfo.Mode(), err)
	}

	// 3. Root "." as symlink -> ErrUnsupported (and ErrPowerLoss when dead); root "." as regular file -> ErrInvalid.
	if err := injectos.CopyFS(filepath.Join(mount, "sym_root"), customRootModeFS{rootMode: fs.ModeSymlink | 0o777}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("CopyFS symlink root err = %v, want ErrUnsupported", err)
	}
	if err := injectos.CopyFS(filepath.Join(mount, "file_root"), customRootModeFS{rootMode: 0o644}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("CopyFS regular-file root err = %v, want ErrInvalid", err)
	}

	// 4. Non-regular entry (ModeNamedPipe) -> fs.ErrInvalid.
	pipeFS := fstest.MapFS{
		"fifo": {Mode: fs.ModeNamedPipe | 0o644},
	}
	if err := injectos.CopyFS(filepath.Join(mount, "pipe_dst"), pipeFS); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("CopyFS named pipe err = %v, want fs.ErrInvalid", err)
	}

	// 5. Mid-copy ArmPowerLoss -> sim.ErrPowerLoss.
	d.ArmPowerLoss(2, sim.CrashPlan{})
	if err := injectos.CopyFS(filepath.Join(mount, "arm_dst"), src); !errors.Is(err, sim.ErrPowerLoss) {
		t.Fatalf("CopyFS mid-copy ArmPowerLoss err = %v, want ErrPowerLoss", err)
	}
	d.Reboot()

	// 6. Mid-copy ErrNoSpace (CapacityBytes too small for payload).
	dSmall := sim.NewDisk(sim.DiskConfig{CapacityBytes: 4096})
	mountSmall := filepath.Join(t.TempDir(), "small")
	defer sim.MountDisk(mountSmall, dSmall)()
	bigSrc := fstest.MapFS{
		"a.bin": {Data: bytes.Repeat([]byte("A"), 4096), Mode: 0o644},
		"b.bin": {Data: bytes.Repeat([]byte("B"), 4096), Mode: 0o644},
	}
	if err := injectos.CopyFS(filepath.Join(mountSmall, "full"), bigSrc); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("CopyFS mid-copy ErrNoSpace err = %v, want sim.ErrNoSpace", err)
	}
}
