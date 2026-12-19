package overlay_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(abs, "go.mod")); err != nil {
		t.Fatalf("expected root go.mod at %s: %v", abs, err)
	}
	return abs
}

func writeGoMod(t *testing.T, modDir, modName string) {
	t.Helper()
	goMod := fmt.Sprintf(`module %s

go 1.27

require github.com/ironpark/homun v0.0.0

replace github.com/ironpark/homun => %q
`, modName, filepath.ToSlash(repoRoot(t)))
	mustWrite(t, filepath.Join(modDir, "go.mod"), goMod)
}

func writeFixtureModule(t *testing.T) (modDir string, origStoreSrc []byte) {
	t.Helper()
	modDir = t.TempDir()
	writeGoMod(t, modDir, "example.com/overlaypoc")

	// Unmodified production code: imports ONLY Go stdlib (ZERO homun/sim imports).
	// Exercises:
	// - embedded *os.File field name preservation (`w.File`, `WrappedFile{File: f}`)
	// - multiline selector (`os.\nOpen(...)`) line preservation
	// - hygienic import alias when `__homun_os` is already declared in the file
	// - shadowed local `os` and `time` variables
	// - os.Stdout passthrough (including .Fd() on raw os.Stdout)
	storeSrc := `package store

import (
	"os"
	"path/filepath"
	"time"
)

const __homun_os = "collision-guard"

type WrappedFile struct {
	*os.File
}

// SaveBuggy writes a temp file, fsyncs the file, and renames it into place,
// but forgets to fsync the parent directory.
func SaveBuggy(dir, key, val string) error {
	tmp := filepath.Join(dir, key+".tmp")
	dst := filepath.Join(dir, key)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(val); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// SaveDurable writes a temp file, fsyncs it, renames it, AND fsyncs the parent directory.
func SaveDurable(dir, key, val string) error {
	if err := SaveBuggy(dir, key, val); err != nil {
		return err
	}
	d, err := os. // inline comment across newline
			Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func openWrapped(path string) (*WrappedFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &WrappedFile{File: f}, nil
}

func ReadWithEmbeddedHandle(dir, key string) (string, error) {
	wf, err := openWrapped(filepath.Join(dir, key))
	if err != nil {
		return "", err
	}
	defer wf.File.Close()
	buf := make([]byte, 64)
	n, err := wf.Read(buf)
	if err != nil && n == 0 {
		return "", err
	}
	return string(buf[:n]), nil
}

// RawStdoutPassthrough ensures raw os.Stdout remains a real *os.File.
func RawStdoutPassthrough() uintptr {
	return os.Stdout.Fd()
}

// ShadowedLocal verifies type-checked rewriting never touches shadowed local identifiers.
func ShadowedLocal() string {
	os := struct{ Open string }{Open: "local-os"}
	time := struct{ Now string }{Now: "local-time"}
	return os.Open + ":" + time.Now + ":" + __homun_os
}

// LeaseWait sleeps d and waits on a time.NewTimer(d), returning end wall time and local elapsed.
func LeaseWait(d time.Duration) (time.Time, time.Duration) {
	start := time.Now()
	time.Sleep(d)
	var tm *time.Timer = time.NewTimer(d)
	<-tm.C
	return time.Now(), time.Since(start)
}
`
	mustWrite(t, filepath.Join(modDir, "store.go"), storeSrc)

	// Second production file where "os" becomes 100% unused after rewriting os.ReadFile,
	// exercising in-place blanking (`_ "os"`) without shifting line numbers.
	readerSrc := `package store // trailing comment on package line

import "os"

func Load(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
`
	mustWrite(t, filepath.Join(modDir, "reader.go"), readerSrc)

	testSrc := `package store_test

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"example.com/overlaypoc"
	"github.com/ironpark/homun/sim"
)

func TestBuggySaveLosesDataOnPowerLoss(t *testing.T) {
	disk := sim.NewDisk(sim.DiskConfig{})
	defer sim.BindDisk(disk)()

	if err := store.SaveBuggy(".", "k1", "v1"); err != nil {
		t.Fatalf("SaveBuggy: %v", err)
	}
	if got, err := store.Load("k1"); err != nil || got != "v1" {
		t.Fatalf("pre-crash Load = %q err=%v", got, err)
	}

	disk.PowerLoss(sim.CrashPlan{})

	if _, err := store.Load("k1"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected missing-SyncDir bug to lose k1 on PowerLoss, got err=%v", err)
	}
}

func TestMultiNodeMountDiskIsolation(t *testing.T) {
	base := t.TempDir()
	n0Dir := filepath.Join(base, "n0")
	n1Dir := filepath.Join(base, "n1")
	d0 := sim.NewDisk(sim.DiskConfig{})
	d1 := sim.NewDisk(sim.DiskConfig{})
	defer sim.MountDisk(n0Dir, d0)()
	defer sim.MountDisk(n1Dir, d1)()

	if err := store.SaveDurable(n0Dir, "k", "from-n0"); err != nil {
		t.Fatalf("n0 SaveDurable: %v", err)
	}
	if err := store.SaveBuggy(n1Dir, "k", "from-n1"); err != nil {
		t.Fatalf("n1 SaveBuggy: %v", err)
	}

	// Crash both nodes independently: n0 survives, n1 loses its unsynced rename!
	d0.PowerLoss(sim.CrashPlan{})
	d1.PowerLoss(sim.CrashPlan{})

	got0, err := store.ReadWithEmbeddedHandle(n0Dir, "k")
	if err != nil || got0 != "from-n0" {
		t.Fatalf("n0 post-crash = %q err=%v, want from-n0", got0, err)
	}
	if _, err := store.Load(filepath.Join(n1Dir, "k")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("n1 post-crash expected ErrNotExist, got %v", err)
	}
}

func TestUnboundFallbackAndPassthrough(t *testing.T) {
	dir := t.TempDir()
	// Use SaveBuggy (no read-only directory Sync) for cross-platform Windows host fallback safety.
	if err := store.SaveBuggy(dir, "real", "on-disk"); err != nil {
		t.Fatalf("SaveBuggy real OS: %v", err)
	}
	got, err := store.Load(filepath.Join(dir, "real"))
	if err != nil || got != "on-disk" {
		t.Fatalf("Load real OS = %q err=%v, want on-disk", got, err)
	}
	_ = store.RawStdoutPassthrough()
}

func TestShadowedVarsUntouched(t *testing.T) {
	if got := store.ShadowedLocal(); got != "local-os:local-time:collision-guard" {
		t.Fatalf("ShadowedLocal() = %q", got)
	}
}

func TestClockInjectionDrivesUnmodifiedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0"}})
		defer clk.Close()
		defer sim.BindClock(clk.Node("n0"))()

		clk.SetRate("n0", 0.5)
		clk.JumpWall("n0", -500*time.Millisecond)

		trueStart := time.Now()
		wallStart := clk.Node("n0").Now()

		endWall, localElapsed := store.LeaseWait(100 * time.Millisecond)

		if got := time.Since(trueStart); got != 400*time.Millisecond {
			t.Fatalf("trueElapsed = %v, want 400ms", got)
		}
		if localElapsed != 200*time.Millisecond {
			t.Fatalf("localElapsed = %v, want 200ms", localElapsed)
		}
		if got := endWall.Sub(wallStart); got != 200*time.Millisecond {
			t.Fatalf("endWall - wallStart = %v, want 200ms", got)
		}
	})
}
`
	mustWrite(t, filepath.Join(modDir, "store_test.go"), testSrc)
	return modDir, []byte(storeSrc)
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestOverlayBuildAndGoTestE2E(t *testing.T) {
	modDir, origStoreSrc := writeFixtureModule(t)
	outDir := filepath.Join(t.TempDir(), "overlay")

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"."},
		BuildFlags: []string{"-race"},
		InjectOS:   true,
		InjectTime: true,
		OutDir:     outDir,
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	if len(res.Replaced) != 2 {
		t.Fatalf("expected 2 replaced production files (store.go, reader.go), got %d: %v", len(res.Replaced), res.Replaced)
	}

	for orig, repl := range res.Replaced {
		if strings.HasSuffix(orig, "_test.go") {
			t.Fatalf("overlay must never rewrite test file %s", orig)
		}
		origBytes, err := os.ReadFile(orig)
		if err != nil {
			t.Fatalf("read orig %s: %v", orig, err)
		}
		replBytes, err := os.ReadFile(repl)
		if err != nil {
			t.Fatalf("read repl %s: %v", repl, err)
		}
		if bytes.Count(origBytes, []byte("\n")) != bytes.Count(replBytes, []byte("\n")) {
			t.Fatalf("line count drifted for %s: orig=%d repl=%d\n%s",
				orig,
				bytes.Count(origBytes, []byte("\n")),
				bytes.Count(replBytes, []byte("\n")),
				string(replBytes),
			)
		}
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
	}

	afterStoreSrc, err := os.ReadFile(filepath.Join(modDir, "store.go"))
	if err != nil {
		t.Fatalf("read store.go after test: %v", err)
	}
	if !bytes.Equal(origStoreSrc, afterStoreSrc) {
		t.Fatalf("production store.go on disk was mutated!")
	}
}

func TestOverlayRejectsUnsupportedBypassAndBoundaryEscapes(t *testing.T) {
	cases := []struct {
		name       string
		prodSrc    string
		testSrc    string
		injectOS   bool
		injectTime bool
		wantErrSub string
	}{
		{
			name: "unsupported os.Chown",
			prodSrc: `package bad
import "os"
func F(p string) error { return os.Chown(p, 0, 0) }
`,
			injectOS:   true,
			wantErrSub: "os.Chown is unsupported",
		},
		{
			name: "unsupported filepath.Glob",
			prodSrc: `package bad
import "path/filepath"
func F() ([]string, error) { return filepath.Glob("*") }
`,
			injectOS:   true,
			wantErrSub: "path/filepath.Glob is unsupported",
		},
		{
			name: "unsupported os.Pipe",
			prodSrc: `package bad
import "os"
func F() error { _, _, err := os.Pipe(); return err }
`,
			injectOS:   true,
			wantErrSub: "os.Pipe is unsupported",
		},
		{
			name: "dot import rejected",
			prodSrc: `package bad
import . "os"
func F(p string) ([]byte, error) { return ReadFile(p) }
`,
			injectOS:   true,
			wantErrSub: `dot import of "os" is unsupported`,
		},
		{
			name: "dot import of bypass package rejected",
			prodSrc: `package bad
import . "path/filepath"
func F() error { return Walk(".", nil) }
`,
			injectOS:   true,
			wantErrSub: `dot import of "path/filepath" is unsupported`,
		},
		{
			name: "net/http.Dir bypass rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
func F() http.FileSystem { return http.Dir("/tmp") }
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: net/http.Dir bypasses sim.Disk and is unsupported under -inject=os",
		},
		{
			name: "net/http.ServeFile bypass rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
func F(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, "a.txt") }
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: net/http.ServeFile bypasses sim.Disk and is unsupported under -inject=os",
		},
		{
			name: "net/http.ListenAndServeTLS bypass rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
func F() error { return http.ListenAndServeTLS(":443", "cert.pem", "key.pem", nil) }
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: net/http.ListenAndServeTLS bypasses sim.Disk and is unsupported under -inject=os",
		},
		{
			name: "net/http.ServeTLS bypass rejected under -inject=os",
			prodSrc: `package bad
import (
	"net"
	"net/http"
)
func F(ln net.Listener) error { return http.ServeTLS(ln, nil, "cert.pem", "key.pem") }
`,
			injectOS:   true,
			wantErrSub: "bad.go:6: net/http.ServeTLS bypasses sim.Disk and is unsupported under -inject=os",
		},
		{
			name: "(*net/http.Server).ServeTLS method call rejected under -inject=os",
			prodSrc: `package bad
import (
	"net"
	"net/http"
)
func F(srv *http.Server, ln net.Listener) error { return srv.ServeTLS(ln, "cert.pem", "key.pem") }
`,
			injectOS:   true,
			wantErrSub: "bad.go:6: (*net/http.Server).ServeTLS bypasses sim.Disk by reading cert/key files from the host OS",
		},
		{
			name: "(*net/http.Server).ServeTLS method expression rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
var F = (*http.Server).ServeTLS
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: (*net/http.Server).ServeTLS bypasses sim.Disk by reading cert/key files from the host OS",
		},
		{
			name: "(*net/http.Server).ListenAndServeTLS method call rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
func F(srv *http.Server) error { return srv.ListenAndServeTLS("cert.pem", "key.pem") }
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServeTLS bypasses sim.Disk by reading cert/key files from the host OS",
		},
		{
			name: "(*net/http.Server).ListenAndServeTLS method expression rejected under -inject=os",
			prodSrc: `package bad
import "net/http"
var F = (*http.Server).ListenAndServeTLS
`,
			injectOS:   true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServeTLS bypasses sim.Disk by reading cert/key files from the host OS",
		},
		{
			name: "dot import of net/http rejected under -inject=os",
			prodSrc: `package bad
import . "net/http"
func F() FileSystem { return Dir("/tmp") }
`,
			injectOS:   true,
			wantErrSub: `dot import of "net/http" is unsupported`,
		},
		{
			name: "type assertion on *os.File rejected",
			prodSrc: `package bad
import "os"
func Probe(w any) bool { _, ok := w.(*os.File); return ok }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "type alias assertion on *os.File rejected",
			prodSrc: `package bad
import "os"
type F = *os.File
func Probe(w any) bool { _, ok := w.(F); return ok }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "inline interface assertion mentioning *os.File rejected",
			prodSrc: `package bad
import "os"
func Probe(w any) bool { _, ok := w.(interface{ File() (*os.File, error) }); return ok }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "named interface assertion mentioning *os.File rejected",
			prodSrc: `package bad
import "os"
type Filer interface{ File() (*os.File, error) }
func Probe(w any) bool { _, ok := w.(Filer); return ok }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "constrained generic type assertion mentioning *os.File rejected",
			prodSrc: `package bad
import "os"
func Probe[T *os.File | int](w any) bool { _, ok := w.(T); return ok }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "type switch on *os.File rejected",
			prodSrc: `package bad
import "os"
func Probe(w any) bool {
	switch w.(type) {
	case *os.File:
		return true
	}
	return false
}
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.File is unsupported",
		},
		{
			name: "unsupported File.Fd on rewritten file caught by re-typecheck",
			prodSrc: `package bad
import "os"
func F(p string) uintptr {
	f, _ := os.Open(p)
	return f.Fd()
}
`,
			injectOS:   true,
			wantErrSub: "f.Fd undefined",
		},
		{
			name: "cross-package *os.File boundary escape caught by re-typecheck",
			prodSrc: `package bad
import "os"
func OpenRaw(p string) (*os.File, error) { return os.Open(p) }
`,
			testSrc: `package bad_test
import (
	"os"
	"testing"
	"example.com/badmod"
)
func TestEscape(t *testing.T) {
	var f *os.File
	f, _ = bad.OpenRaw("x")
	_ = f
}
`,
			injectOS:   true,
			wantErrSub: "type-check after instrumentation failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/badmod")
			mustWrite(t, filepath.Join(modDir, "bad.go"), tc.prodSrc)
			if tc.testSrc != "" {
				mustWrite(t, filepath.Join(modDir, "bad_test.go"), tc.testSrc)
			}

			_, err := overlay.Build(overlay.Options{
				Dir:        modDir,
				Packages:   []string{"."},
				InjectOS:   tc.injectOS,
				InjectTime: tc.injectTime,
				OutDir:     filepath.Join(t.TempDir(), "out"),
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
		})
	}
}

func TestOverlayInjectDepsInstrumentsTransitiveSameModulePackage(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/depsmod")

	mustWrite(t, filepath.Join(modDir, "storage", "storage.go"), `package storage
import "os"
func Put(p, v string) error { return os.WriteFile(p, []byte(v), 0o644) }
`)
	mustWrite(t, filepath.Join(modDir, "app", "app.go"), `package app
import "example.com/depsmod/storage"
func Save(p, v string) error { return storage.Put(p, v) }
`)
	mustWrite(t, filepath.Join(modDir, "app", "app_test.go"), `package app_test
import (
	"testing"
	"example.com/depsmod/app"
	"github.com/ironpark/homun/sim"
)
func TestApp(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	defer sim.BindDisk(d)()
	if err := app.Save("k", "val"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := d.ReadFile("k")
	if err != nil || string(got) != "val" {
		t.Fatalf("d.ReadFile = %q err=%v", got, err)
	}
}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"./app"},
		InjectOS:   true,
		InjectDeps: true,
		OutDir:     filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build with InjectDeps: %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected storage.go to be instrumented (1 file), got %d: %v", len(res.Replaced), res.Replaced)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+res.OverlayFile, "./app")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay ./app failed: %v\n%s", err, string(out))
	}
}

func TestOverlayInjectDepsTestOnlyDepAndReTypecheckError(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/testdepmod")

	// storage is imported ONLY by integ_test.go (no non-test files in ./integ).
	mustWrite(t, filepath.Join(modDir, "storage", "storage.go"), `package storage
import "os"
func Put(p, v string) error { return os.WriteFile(p, []byte(v), 0o644) }
`)
	mustWrite(t, filepath.Join(modDir, "integ", "integ_test.go"), `package integ_test
import (
	"testing"
	"example.com/testdepmod/storage"
	"github.com/ironpark/homun/sim"
)
func TestInteg(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	defer sim.BindDisk(d)()
	if err := storage.Put("k", "from-test-only-dep"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := d.ReadFile("k")
	if err != nil || string(got) != "from-test-only-dep" {
		t.Fatalf("d.ReadFile = %q err=%v", got, err)
	}
}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"./integ"},
		TestPkgs:   []string{"./integ"},
		InjectOS:   true,
		InjectDeps: true,
		OutDir:     filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build test-only dep: %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected storage.go to be instrumented via test-only dep, got %d: %v", len(res.Replaced), res.Replaced)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+res.OverlayFile, "./integ")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay ./integ failed: %v\n%s", err, string(out))
	}

	// Now introduce an unsupported f.Fd() inside storage (whose exported signature is unchanged)
	// and verify re-typecheck catches the error inside the dependency!
	mustWrite(t, filepath.Join(modDir, "storage", "storage.go"), `package storage
import "os"
func Put(p, v string) error {
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	_ = f.Fd()
	return f.Close()
}
`)
	_, err = overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"./integ"},
		TestPkgs:   []string{"./integ"},
		InjectOS:   true,
		InjectDeps: true,
		OutDir:     filepath.Join(t.TempDir(), "out2"),
	})
	if err == nil || !strings.Contains(err.Error(), "f.Fd undefined") {
		t.Fatalf("expected re-typecheck to catch f.Fd error in dependency, got: %v", err)
	}
}

func TestOverlaySkipsCgoPackageWithWarning(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/cgomod")
	mustWrite(t, filepath.Join(modDir, "cg", "c.go"), `package cg
/*
#include <stdlib.h>
*/
import "C"
import "os"
func FromC(p string) ([]byte, error) { _ = C.int(0); return os.ReadFile(p) }
`)
	mustWrite(t, filepath.Join(modDir, "cg", "pure.go"), `package cg
import "os"
func Pure(p string) ([]byte, error) { return os.ReadFile(p) }
`)

	res, err := overlay.Build(overlay.Options{
		Dir:      modDir,
		Packages: []string{"./cg"},
		InjectOS: true,
		OutDir:   filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		// On environments where CGO_ENABLED=0 or no C compiler is installed, skip gracefully.
		if strings.Contains(err.Error(), "cgo") || strings.Contains(err.Error(), "C compiler") {
			t.Skipf("cgo unavailable in test environment: %v", err)
		}
		t.Fatalf("overlay.Build cgo: %v", err)
	}
	if len(res.Replaced) != 0 {
		t.Fatalf("expected whole cgo package to be skipped (0 replaced), got %v", res.Replaced)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "skipping cgo package") {
		t.Fatalf("expected cgo skip warning, got %v", res.Warnings)
	}
}

func TestOverlayScopedInjectPkgWithInjectDepsAndDotTestModule(t *testing.T) {
	// 1. Scoped -inject-pkg=./wal with -inject-deps and TestPkgs=./... must NOT instrument unrelated ./other.
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.test") // Also tests real module ending in ".test"!

	mustWrite(t, filepath.Join(modDir, "wal", "wal.go"), `package wal
import "os"
func Write(p, v string) error { return os.WriteFile(p, []byte(v), 0o644) }
`)
	// Unrelated package uses unsupported os.Chown; must NOT be instrumented when -inject-pkg=./wal!
	mustWrite(t, filepath.Join(modDir, "other", "other.go"), `package other
import "os"
func Chown() error { return os.Chown(".", 0, 0) }
`)
	mustWrite(t, filepath.Join(modDir, "main.go"), `package main
import "os"
func Read(p string) ([]byte, error) { return os.ReadFile(p) }
func main() {}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"./wal"},
		TestPkgs:   []string{"./..."},
		InjectOS:   true,
		InjectDeps: true,
		OutDir:     filepath.Join(t.TempDir(), "out1"),
	})
	if err != nil {
		t.Fatalf("scoped -inject-pkg=./wal with -inject-deps failed: %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected only wal.go to be instrumented, got %v", res.Replaced)
	}

	// 2. Module named `example.test` with package main at root must NOT be misclassified as a synthetic .test binary!
	res2, err := overlay.Build(overlay.Options{
		Dir:      modDir,
		Packages: []string{"."},
		InjectOS: true,
		OutDir:   filepath.Join(t.TempDir(), "out2"),
	})
	if err != nil {
		t.Fatalf("module example.test root package build failed: %v", err)
	}
	if len(res2.Replaced) != 1 {
		t.Fatalf("expected main.go in module example.test to be instrumented, got %v", res2.Replaced)
	}
}

func TestOverlayAllowsHTTPServeFileFSUnderInjectOS(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/httpfsmod")

	mustWrite(t, filepath.Join(modDir, "handler.go"), `package httpfsmod

import (
	"net/http"
	"os"
)

func ServeStatic(w http.ResponseWriter, r *http.Request, name string) {
	http.ServeFileFS(w, r, os.DirFS("."), name)
}
`)
	mustWrite(t, filepath.Join(modDir, "handler_test.go"), `package httpfsmod_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"example.com/httpfsmod"
	"github.com/ironpark/homun/sim"
)

func TestServeFileFSUsesSimDisk(t *testing.T) {
	disk := sim.NewDisk(sim.DiskConfig{})
	if err := disk.WriteFile("hello.txt", []byte("from-sim-disk"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	defer sim.BindDisk(disk)()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/hello.txt", nil)
	httpfsmod.ServeStatic(rec, req, "hello.txt")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "from-sim-disk" {
		t.Fatalf("body = %q, want %q", got, "from-sim-disk")
	}
}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:      modDir,
		Packages: []string{"."},
		InjectOS: true,
		OutDir:   filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=os) with http.ServeFileFS failed: %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected handler.go to be instrumented, got %v", res.Replaced)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
	}
}

func TestOverlayInjectOSHTTPMethodsIoutilAndAllowlist(t *testing.T) {
	rejectCases := []struct {
		name       string
		src        string
		wantErrSub string
	}{
		{
			name: "http_server_ServeTLS_method_value",
			src: `package p
import "net/http"
func F(srv *http.Server) any { fn := srv.ServeTLS; return fn }
`,
			wantErrSub: "ServeTLS",
		},
		{
			name: "http_server_ListenAndServeTLS_method_value",
			src: `package p
import "net/http"
func F(srv *http.Server) any { fn := srv.ListenAndServeTLS; return fn }
`,
			wantErrSub: "ListenAndServeTLS",
		},
		{
			name: "embedded_http_server_ServeTLS",
			src: `package p
import (
	"net"
	"net/http"
)
type MySrv struct { *http.Server }
func F(s *MySrv, ln net.Listener) error { return s.ServeTLS(ln, "c.pem", "k.pem") }
`,
			wantErrSub: "ServeTLS",
		},
		{
			name: "aliased_http_server_ServeTLS",
			src: `package p
import (
	"net"
	"net/http"
)
type S = http.Server
func F(s *S, ln net.Listener) error { return s.ServeTLS(ln, "c.pem", "k.pem") }
`,
			wantErrSub: "ServeTLS",
		},
		{
			name: "addressable_value_http_server_ServeTLS",
			src: `package p
import (
	"net"
	"net/http"
)
func F(ln net.Listener) error {
	var s http.Server
	return s.ServeTLS(ln, "c.pem", "k.pem")
}
`,
			wantErrSub: "ServeTLS",
		},
		{
			name: "io_ioutil_ReadFile_bypass",
			src: `package p
import "io/ioutil"
func F(name string) ([]byte, error) { return ioutil.ReadFile(name) }
`,
			wantErrSub: "io/ioutil",
		},
		{
			name: "io_ioutil_dot_import",
			src: `package p
import . "io/ioutil"
func F(name string) ([]byte, error) { return ReadFile(name) }
`,
			wantErrSub: "io/ioutil",
		},
		{
			name: "filepath_EvalSymlinks_unsupported",
			src: `package p
import "path/filepath"
func F(p string) (string, error) { return filepath.EvalSymlinks(p) }
`,
			wantErrSub: "EvalSymlinks",
		},
	}

	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/osbypass")
			mustWrite(t, filepath.Join(modDir, "p.go"), tc.src)

			_, err := overlay.Build(overlay.Options{
				Dir:      modDir,
				Packages: []string{"."},
				InjectOS: true,
				OutDir:   filepath.Join(t.TempDir(), "out"),
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
		})
	}

	// Positive allowlist: srv.Serve(ln) and custom user ServeTLS method MUST be allowed.
	t.Run("allow_http_Serve_and_custom_ServeTLS", func(t *testing.T) {
		modDir := t.TempDir()
		writeGoMod(t, modDir, "example.com/osallow")
		mustWrite(t, filepath.Join(modDir, "allow.go"), `package allow

import (
	"net"
	"net/http"
	"os"
)

type CustomServer struct{}

func (c *CustomServer) ServeTLS(ln net.Listener, cert, key string) error { return nil }

func Run(srv *http.Server, ln net.Listener, custom *CustomServer) error {
	_ = os.WriteFile("ok.txt", []byte("1"), 0o644)
	if err := custom.ServeTLS(ln, "c", "k"); err != nil {
		return err
	}
	return srv.Serve(ln)
}
`)
		res, err := overlay.Build(overlay.Options{
			Dir:      modDir,
			Packages: []string{"."},
			InjectOS: true,
			OutDir:   filepath.Join(t.TempDir(), "out"),
		})
		if err != nil {
			t.Fatalf("expected allowlisted srv.Serve and custom ServeTLS to succeed, got: %v", err)
		}
		if len(res.Replaced) != 1 {
			t.Fatalf("expected allow.go to be rewritten, got %v", res.Replaced)
		}
	})
}

func TestOverlayTypeAssertionAndSwitchGuards(t *testing.T) {
	cases := []struct {
		name        string
		src         string
		injectOS    bool
		injectTime  bool
		injectSched bool
		wantErrSub  string
	}{
		{
			name: "assert_os_Root",
			src: `package p
import "os"
func F(x any) *os.Root { return x.(*os.Root) }
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.Root",
		},
		{
			name: "switch_os_Root",
			src: `package p
import "os"
func F(x any) bool {
	switch x.(type) {
	case *os.Root:
		return true
	}
	return false
}
`,
			injectOS:   true,
			wantErrSub: "type assertion/switch on os.Root",
		},
		{
			name: "assert_time_Timer",
			src: `package p
import "time"
func F(x any) *time.Timer { return x.(*time.Timer) }
`,
			injectTime: true,
			wantErrSub: "type assertion/switch on time.Timer",
		},
		{
			name: "switch_time_Ticker",
			src: `package p
import "time"
func F(x any) bool {
	switch x.(type) {
	case *time.Ticker:
		return true
	}
	return false
}
`,
			injectTime: true,
			wantErrSub: "type assertion/switch on time.Ticker",
		},
		{
			name: "assert_sync_Mutex",
			src: `package p
import "sync"
func F(x any) *sync.Mutex { return x.(*sync.Mutex) }
`,
			injectSched: true,
			wantErrSub:  "type assertion/switch on sync.Mutex",
		},
		{
			name: "switch_sync_WaitGroup",
			src: `package p
import "sync"
func F(x any) bool {
	switch x.(type) {
	case sync.WaitGroup:
		return true
	}
	return false
}
`,
			injectSched: true,
			wantErrSub:  "type assertion/switch on sync.WaitGroup",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/typeassertguard")
			mustWrite(t, filepath.Join(modDir, "p.go"), tc.src)

			_, err := overlay.Build(overlay.Options{
				Dir:         modDir,
				Packages:    []string{"."},
				InjectOS:    tc.injectOS,
				InjectTime:  tc.injectTime,
				InjectSched: tc.injectSched,
				OutDir:      filepath.Join(t.TempDir(), "out"),
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
		})
	}
}
