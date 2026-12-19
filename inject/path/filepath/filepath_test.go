package filepath_test

import (
	"errors"
	"io/fs"
	stdos "os"
	stdfp "path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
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

func TestInjectFilepath_WalkSkipSingleFileReadDirErrorAndMissingRoot(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{})
	mount := stdfp.Join(t.TempDir(), "mnt")
	for _, dir := range []string{"a/b", "c"} {
		if err := d.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a/1.txt", "a/2.txt", "a/b/3.txt", "c/4.txt", "z.txt"} {
		if err := d.WriteFile(f, []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	defer sim.MountDisk(mount, d)()

	// 1. Walk SkipDir on file (skips siblings in parent dir) and on dir (skips subtree).
	var walkSkipped []string
	err := injectfp.Walk(mount, func(p string, info fs.FileInfo, cbErr error) error {
		if cbErr != nil {
			return cbErr
		}
		rel, _ := stdfp.Rel(mount, p)
		rel = stdfp.ToSlash(rel)
		walkSkipped = append(walkSkipped, rel)
		if rel == "a/1.txt" || rel == "c" {
			return stdfp.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk SkipDir: %v", err)
	}
	if want := []string{".", "a", "a/1.txt", "c", "z.txt"}; !slices.Equal(walkSkipped, want) {
		t.Fatalf("Walk SkipDir = %v, want %v", walkSkipped, want)
	}

	// 2. Walk SkipDir on root stops immediately and returns nil.
	var rootSkip []string
	err = injectfp.Walk(mount, func(p string, info fs.FileInfo, cbErr error) error {
		rel, _ := stdfp.Rel(mount, p)
		rootSkip = append(rootSkip, stdfp.ToSlash(rel))
		return stdfp.SkipDir
	})
	if err != nil || !slices.Equal(rootSkip, []string{"."}) {
		t.Fatalf("Walk SkipDir on root = (%v, %v), want ([.], nil)", rootSkip, err)
	}

	// 3. Walk SkipAll stops immediately and returns nil.
	var walkStop []string
	err = injectfp.Walk(mount, func(p string, info fs.FileInfo, cbErr error) error {
		rel, _ := stdfp.Rel(mount, p)
		rel = stdfp.ToSlash(rel)
		walkStop = append(walkStop, rel)
		if rel == "a/1.txt" {
			return stdfp.SkipAll
		}
		return nil
	})
	if err != nil || !slices.Equal(walkStop, []string{".", "a", "a/1.txt"}) {
		t.Fatalf("Walk SkipAll = (%v, %v), want ([. a a/1.txt], nil)", walkStop, err)
	}

	// 4. Single-file root for both Walk and WalkDir.
	singleFile := stdfp.Join(mount, "z.txt")
	var sfWalkDir, sfWalk []string
	if err := injectfp.WalkDir(singleFile, func(p string, entry fs.DirEntry, cbErr error) error {
		if cbErr != nil {
			return cbErr
		}
		if entry.IsDir() || entry.Name() != "z.txt" {
			t.Fatalf("WalkDir single file unexpected entry: %+v", entry)
		}
		sfWalkDir = append(sfWalkDir, p)
		return nil
	}); err != nil || !slices.Equal(sfWalkDir, []string{singleFile}) {
		t.Fatalf("WalkDir(singleFile) = (%v, %v)", sfWalkDir, err)
	}
	if err := injectfp.Walk(singleFile, func(p string, info fs.FileInfo, cbErr error) error {
		if cbErr != nil {
			return cbErr
		}
		if info.IsDir() || info.Name() != "z.txt" {
			t.Fatalf("Walk single file unexpected info: %+v", info)
		}
		sfWalk = append(sfWalk, p)
		return nil
	}); err != nil || !slices.Equal(sfWalk, []string{singleFile}) {
		t.Fatalf("Walk(singleFile) = (%v, %v)", sfWalk, err)
	}

	// 5. Missing root on Walk surfaces ErrNotExist.
	var walkMissingErr error
	err = injectfp.Walk(stdfp.Join(mount, "does-not-exist"), func(p string, info fs.FileInfo, cbErr error) error {
		walkMissingErr = cbErr
		return cbErr
	})
	if !errors.Is(err, stdos.ErrNotExist) || !errors.Is(walkMissingErr, stdos.ErrNotExist) {
		t.Fatalf("Walk(missing) err=%v cbErr=%v, want ErrNotExist", err, walkMissingErr)
	}

	// 6. ReadDir error callback via ArmPowerLoss on BOTH WalkDir and Walk.
	// Sync disk first so files remain present after Reboot.
	if err := d.SyncAll(); err != nil {
		t.Fatal(err)
	}
	// Trigger dead disk during WalkDir right after entering dir "a" (before ReadDir("a") runs).
	var walkDirReadErr error
	err = injectfp.WalkDir(mount, func(p string, entry fs.DirEntry, cbErr error) error {
		if cbErr != nil {
			walkDirReadErr = cbErr
			return cbErr
		}
		rel, _ := stdfp.Rel(mount, p)
		if stdfp.ToSlash(rel) == "a" {
			d.ArmPowerLoss(0, sim.CrashPlan{})
			_ = d.WriteFile("kill", []byte("x"), 0o644)
		}
		return nil
	})
	if !errors.Is(err, sim.ErrPowerLoss) || !errors.Is(walkDirReadErr, sim.ErrPowerLoss) {
		t.Fatalf("WalkDir ReadDir error = (%v, %v), want ErrPowerLoss", err, walkDirReadErr)
	}
	d.Reboot()

	// For Walk, trigger dead disk when visiting "a/2.txt" so ReadDir("c") fails and passes
	// ErrPowerLoss to the callback!
	var walkReadErr error
	err = injectfp.Walk(mount, func(p string, info fs.FileInfo, cbErr error) error {
		if cbErr != nil {
			walkReadErr = cbErr
			return cbErr
		}
		rel, _ := stdfp.Rel(mount, p)
		if stdfp.ToSlash(rel) == "a/2.txt" {
			d.ArmPowerLoss(0, sim.CrashPlan{})
			_ = d.WriteFile("kill", []byte("x"), 0o644)
		}
		return nil
	})
	if !errors.Is(err, sim.ErrPowerLoss) || !errors.Is(walkReadErr, sim.ErrPowerLoss) {
		t.Fatalf("Walk ReadDir/Lstat error = (%v, %v), want ErrPowerLoss", err, walkReadErr)
	}
	d.Reboot()
}

func TestInjectFilepath_DifferentialPBTvsStdlibOnHostTempDir(t *testing.T) {
	sentinelErr := errors.New("stop-sentinel")
	names := []string{"a", "b", "c", "d"}

	homun.Check(t, func(ht *homun.T) {
		dir := t.TempDir()
		nFiles := ht.Draw("nFiles", gen.IntRange(1, 10))
		for range nFiles {
			depth := ht.Draw("depth", gen.IntRange(1, 3))
			parts := make([]string, depth)
			for i := range depth {
				parts[i] = names[ht.Draw("seg", gen.IntRange(0, len(names)-1))]
			}
			isDir := ht.Draw("isDir", gen.Bool())
			full := stdfp.Join(append([]string{dir}, parts...)...)
			if isDir {
				_ = stdos.MkdirAll(full, 0o755)
			} else {
				_ = stdos.MkdirAll(stdfp.Dir(full), 0o755)
				if info, err := stdos.Stat(full); err != nil || !info.IsDir() {
					_ = stdos.WriteFile(full, []byte("x"), 0o644)
				}
			}
		}

		// Choose deterministic per-step return action: 0=nil, 1=SkipDir, 2=SkipAll, 3=sentinelErr.
		actions := ht.Draw("actions", gen.SliceOf(gen.IntRange(0, 3), 1, 12))
		actionAt := func(step int) error {
			if step >= len(actions) {
				return nil
			}
			switch actions[step] {
			case 1:
				return stdfp.SkipDir
			case 2:
				return stdfp.SkipAll
			case 3:
				return sentinelErr
			default:
				return nil
			}
		}

		// Differential WalkDir vs stdfilepath.WalkDir.
		var stdWD, injWD []string
		step := 0
		stdWDErr := stdfp.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := stdfp.Rel(dir, p)
			stdWD = append(stdWD, stdfp.ToSlash(rel)+":"+d.Name())
			act := actionAt(step)
			step++
			return act
		})
		step = 0
		injWDErr := injectfp.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := stdfp.Rel(dir, p)
			injWD = append(injWD, stdfp.ToSlash(rel)+":"+d.Name())
			act := actionAt(step)
			step++
			return act
		})
		if !slices.Equal(stdWD, injWD) || !errors.Is(injWDErr, stdWDErr) {
			ht.Fatalf("WalkDir mismatch:\nstd=(%v, %v)\ninj=(%v, %v)", stdWD, stdWDErr, injWD, injWDErr)
		}

		// Differential Walk vs stdfilepath.Walk.
		var stdW, injW []string
		step = 0
		stdWErr := stdfp.Walk(dir, func(p string, info fs.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := stdfp.Rel(dir, p)
			stdW = append(stdW, stdfp.ToSlash(rel)+":"+info.Name())
			act := actionAt(step)
			step++
			return act
		})
		step = 0
		injWErr := injectfp.Walk(dir, func(p string, info fs.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := stdfp.Rel(dir, p)
			injW = append(injW, stdfp.ToSlash(rel)+":"+info.Name())
			act := actionAt(step)
			step++
			return act
		})
		if !slices.Equal(stdW, injW) || !errors.Is(injWErr, stdWErr) {
			ht.Fatalf("Walk mismatch:\nstd=(%v, %v)\ninj=(%v, %v)", stdW, stdWErr, injW, injWErr)
		}
	}, homun.WithChecks(40), homun.WithSeed(7), homun.WithNoCache())
}
