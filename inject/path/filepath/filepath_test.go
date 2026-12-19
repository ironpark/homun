package filepath_test

import (
	"errors"
	"io/fs"
	stdos "os"
	stdfp "path/filepath"
	"reflect"
	"testing"

	injectfp "github.com/ironpark/homun/inject/path/filepath"
	"github.com/ironpark/homun/sim"
)

func TestInjectFilepath_WalkDirAndWalk(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := stdfp.Join(t.TempDir(), "mount")
	for _, p := range []string{"a/b", "c"} {
		if err := d.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"a/1.txt", "a/2.txt", "a/b/3.txt", "c/4.txt", "z.txt"} {
		if err := d.WriteFile(p, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	unmount := sim.MountDisk(mount, d)
	defer unmount()

	// WalkDir visits in lexical order and remaps mount-root name away from ".".
	var gotDir []string
	var rootName string
	err := injectfp.WalkDir(mount, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == mount {
			rootName = entry.Name()
		}
		rel, rerr := stdfp.Rel(mount, p)
		if rerr != nil {
			return rerr
		}
		gotDir = append(gotDir, stdfp.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if rootName == "." || rootName != "mount" {
		t.Fatalf("mount root entry.Name() = %q, want %q", rootName, "mount")
	}
	want := []string{".", "a", "a/1.txt", "a/2.txt", "a/b", "a/b/3.txt", "c", "c/4.txt", "z.txt"}
	if !reflect.DeepEqual(gotDir, want) {
		t.Fatalf("WalkDir order = %v, want %v", gotDir, want)
	}

	// SkipDir on a directory skips its subtree; SkipDir on a file skips remaining siblings.
	var skipped []string
	err = injectfp.WalkDir(mount, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := stdfp.Rel(mount, p)
		rel = stdfp.ToSlash(rel)
		skipped = append(skipped, rel)
		if rel == "a/1.txt" {
			return stdfp.SkipDir
		}
		if rel == "c" {
			return stdfp.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir SkipDir: %v", err)
	}
	wantSkipped := []string{".", "a", "a/1.txt", "c", "z.txt"}
	if !reflect.DeepEqual(skipped, wantSkipped) {
		t.Fatalf("WalkDir SkipDir = %v, want %v", skipped, wantSkipped)
	}

	// SkipAll stops immediately and returns nil.
	var stopped []string
	err = injectfp.WalkDir(mount, func(p string, entry fs.DirEntry, err error) error {
		rel, _ := stdfp.Rel(mount, p)
		rel = stdfp.ToSlash(rel)
		stopped = append(stopped, rel)
		if rel == "a" {
			return stdfp.SkipAll
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir SkipAll: %v", err)
	}
	if !reflect.DeepEqual(stopped, []string{".", "a"}) {
		t.Fatalf("WalkDir SkipAll = %v, want [. a]", stopped)
	}

	// Walk matches WalkDir order, calls ReadDir before fn (so in-callback creations are NOT
	// visited in the same walk), and tolerates a file deleted inside the callback.
	var gotWalk []string
	err = injectfp.Walk(mount, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			if errors.Is(err, stdos.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, _ := stdfp.Rel(mount, p)
		rel = stdfp.ToSlash(rel)
		gotWalk = append(gotWalk, rel)
		if rel == "a" {
			if werr := d.WriteFile("a/late.txt", []byte("late"), 0o644); werr != nil {
				return werr
			}
		}
		if rel == "a/2.txt" {
			if rerr := d.Remove("a/b/3.txt"); rerr != nil {
				return rerr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	// a/late.txt was created after ReadDir("a") ran, so it is NOT visited; a/b/3.txt was removed
	// before Lstat so its error callback is skipped cleanly.
	wantWalk := []string{".", "a", "a/1.txt", "a/2.txt", "a/b", "c", "c/4.txt", "z.txt"}
	if !reflect.DeepEqual(gotWalk, wantWalk) {
		t.Fatalf("Walk = %v, want %v", gotWalk, wantWalk)
	}

	// Non-existent root surfaces error to callback.
	var sawErr error
	err = injectfp.WalkDir(stdfp.Join(mount, "missing"), func(p string, d fs.DirEntry, cbErr error) error {
		sawErr = cbErr
		return cbErr
	})
	if !errors.Is(err, stdos.ErrNotExist) || !errors.Is(sawErr, stdos.ErrNotExist) {
		t.Fatalf("missing root err=%v sawErr=%v, want ErrNotExist", err, sawErr)
	}
}
