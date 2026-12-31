package atomicfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWriteFileSafety(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "out.txt")

	// Normal write and overwrite succeed with 0600 permissions.
	if err := WriteFile(target, ".tmp-*", "first"); err != nil {
		t.Fatalf("first WriteFile failed: %v", err)
	}
	if err := WriteFile(target, ".tmp-*", "second"); err != nil {
		t.Fatalf("overwrite WriteFile failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if string(got) != "second" {
		t.Fatalf("got %q, want %q", string(got), "second")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatalf("Stat failed: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("got perm %o, want 600", fi.Mode().Perm())
		}
	}

	// Non-regular target (existing directory) must be rejected.
	dirTarget := filepath.Join(dir, "existing-dir")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}
	if err := WriteFile(dirTarget, ".tmp-*", "nope"); err == nil {
		t.Fatal("expected WriteFile to reject directory target")
	}

	// Symlink target file and symlink parent dir must be rejected.
	realFile := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(realFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile realFile failed: %v", err)
	}
	symFile := filepath.Join(dir, "sym.txt")
	if err := os.Symlink(realFile, symFile); err == nil {
		if err := WriteFile(symFile, ".tmp-*", "evil"); err == nil {
			t.Fatal("expected WriteFile to reject symlink target file")
		}
		if b, _ := os.ReadFile(realFile); string(b) != "keep" {
			t.Fatalf("symlink target was modified: %q", string(b))
		}
	} else if runtime.GOOS != "windows" {
		t.Fatalf("Symlink file failed: %v", err)
	}

	realParent := filepath.Join(dir, "real-parent")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatalf("Mkdir realParent failed: %v", err)
	}
	symParent := filepath.Join(dir, "sym-parent")
	if err := os.Symlink(realParent, symParent); err == nil {
		if err := WriteFile(filepath.Join(symParent, "out.txt"), ".tmp-*", "evil"); err == nil {
			t.Fatal("expected WriteFile to reject symlink parent directory")
		}
	} else if runtime.GOOS != "windows" {
		t.Fatalf("Symlink dir failed: %v", err)
	}

	// Writing directly into os.TempDir() succeeds (sticky system temp dir allowed).
	tmpName := filepath.Join(os.TempDir(), "homun-atomicfile-test-"+filepath.Base(dir)+".txt")
	t.Cleanup(func() { _ = os.Remove(tmpName) })
	if err := WriteFile(tmpName, ".homun-test-*", "ok"); err != nil {
		t.Fatalf("WriteFile in os.TempDir() failed: %v", err)
	}
}
