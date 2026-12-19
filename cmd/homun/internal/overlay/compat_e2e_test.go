package overlay_test

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

// TestOverlayStdlibCompatE2E exercises unmodified Go stdlib code using:
//   - time.NewTicker, time.AfterFunc
//   - sync.Cond, sync.Map, sync.Pool
//   - os.OpenRoot, os.DirFS, os.Truncate, os.SameFile, os.CopyFS, path/filepath.WalkDir
//
// under:
//  1. -inject=all (verifies all shims cooperate end-to-end under -race and route writes strictly
//     to sim.Disk with exact DirFS/Truncate contents and 2x-rate NodeClock bubble elapsed time),
//  2. -inject=sched -inject-granularity=atomic (verifies time.AfterFunc(d, nil), function-value
//     aliases, and atomic.Pointer.Load() callbacks compile cleanly and stay tracked).
func TestOverlayStdlibCompatE2E(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/compat")

	mustWrite(t, filepath.Join(modDir, "svc", "svc.go"), `package svc

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing/fstest"
	"time"
)

type Job struct {
	ID string
}

var jobPool = sync.Pool{New: func() any { return &Job{} }}

func RunFSWorkflow(rootDir string) (walked []string, dirRead string, same bool, err error) {
	if err := os.MkdirAll(filepath.Join(rootDir, "src"), 0o755); err != nil {
		return nil, "", false, err
	}
	if err := os.WriteFile(filepath.Join(rootDir, "src", "item.txt"), []byte("hello world"), 0o644); err != nil {
		return nil, "", false, err
	}
	if err := os.Truncate(filepath.Join(rootDir, "src", "item.txt"), 5); err != nil {
		return nil, "", false, err
	}
	fi1, err := os.Stat(filepath.Join(rootDir, "src", "item.txt"))
	if err != nil {
		return nil, "", false, err
	}
	fi2, err := os.Stat(filepath.Join(rootDir, "src", "item.txt"))
	if err != nil {
		return nil, "", false, err
	}
	same = os.SameFile(fi1, fi2)

	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, "", false, err
	}
	defer r.Close()
	if err := r.WriteFile("src/rooted.txt", []byte("ok"), 0o644); err != nil {
		return nil, "", false, err
	}

	if err := os.CopyFS(filepath.Join(rootDir, "copied"), fstest.MapFS{
		"a.txt": {Data: []byte("alpha"), Mode: 0o644},
	}); err != nil {
		return nil, "", false, err
	}

	dirFS := os.DirFS(rootDir)
	b, err := fs.ReadFile(dirFS, "src/item.txt")
	if err != nil {
		return nil, "", false, err
	}
	dirRead = string(b)

	err = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, rerr := filepath.Rel(rootDir, p)
			if rerr != nil {
				return rerr
			}
			walked = append(walked, filepath.ToSlash(rel))
		}
		return nil
	})
	return walked, dirRead, same, err
}

func RunSyncAndTimeWorkflow() (gotStart time.Time, gotTick time.Time, gotAfterSleep time.Time, gotRange []string) {
	gotStart = time.Now()

	tk := time.NewTicker(100 * time.Millisecond)
	defer tk.Stop()
	time.Sleep(100 * time.Millisecond)
	gotAfterSleep = time.Now()
	gotTick = <-tk.C

	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	ready := false
	var wg sync.WaitGroup
	var m sync.Map

	wg.Add(1)
	go func() {
		defer wg.Done()
		j := jobPool.Get().(*Job)
		j.ID = "k1"
		m.Store(j.ID, 1)
		m.Store("k2", 2)
		jobPool.Put(j)
		mu.Lock()
		ready = true
		cond.Signal()
		mu.Unlock()
	}()

	mu.Lock()
	for !ready {
		cond.Wait()
	}
	mu.Unlock()
	wg.Wait()

	m.Range(func(k, _ any) bool {
		gotRange = append(gotRange, k.(string))
		return true
	})

	done := make(chan struct{})
	tm := time.AfterFunc(50*time.Millisecond, func() {
		close(done)
	})
	defer tm.Stop()
	<-done
	return gotStart, gotTick, gotAfterSleep, gotRange
}
`)

	mustWrite(t, filepath.Join(modDir, "svc", "svc_test.go"), `package svc_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"example.com/compat/svc"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func TestCompatAll(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		disk := sim.NewDisk(sim.DiskConfig{})
		mount := filepath.Join(t.TempDir(), "app")
		defer sim.MountDisk(mount, disk)()

		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			walked, dirRead, same, err := svc.RunFSWorkflow(mount)
			if err != nil {
				t.Fatalf("RunFSWorkflow: %v", err)
			}
			if !same {
				t.Fatalf("expected os.SameFile == true on sim.Disk")
			}
			if dirRead != "hello" {
				t.Fatalf("DirFS read after Truncate(5) = %q, want %q", dirRead, "hello")
			}
			for path, want := range map[string]string{
				"src/item.txt":   "hello",
				"src/rooted.txt": "ok",
				"copied/a.txt":   "alpha",
			} {
				got, rerr := disk.ReadFile(path)
				if rerr != nil || string(got) != want {
					t.Fatalf("sim.Disk %s = %q (err=%v), want %q", path, got, rerr, want)
				}
			}
			if _, serr := os.Stat(mount); !errors.Is(serr, fs.ErrNotExist) {
				t.Fatalf("expected mount %s absent on host OS, err=%v", mount, serr)
			}
			wantWalk := []string{"copied/a.txt", "src/item.txt", "src/rooted.txt"}
			if !reflect.DeepEqual(walked, wantWalk) {
				t.Fatalf("walked = %v, want %v", walked, wantWalk)
			}

			base := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:          []sim.NodeID{"n0"},
				BaseTime:       base,
				InitialOffsets: map[sim.NodeID]time.Duration{"n0": time.Hour},
				InitialRates:   map[sim.NodeID]float64{"n0": 2.0},
			})
			defer clk.Close()
			nc := clk.Node("n0")
			// svc_test.go is an external _test package so time.Now() here is the un-overlaid
			// true synctest bubble clock: Sleep(100ms) + AfterFunc(50ms) at 2.0x rate = 75ms true.
			env := &sim.NodeEnv{ID: "n0", Clock: nc}
			sim.WithNode(env, func() {
				trueStart := time.Now()
				gotStart, gotTick, gotAfterSleep, gotRange := svc.RunSyncAndTimeWorkflow()
				trueElapsed := time.Since(trueStart)
				if wantStart := base.Add(time.Hour); !gotStart.Equal(wantStart) {
					t.Fatalf("expected injected clock %v (got %v), stdlib fallback suspected", wantStart, gotStart)
				}
				if gotTick.Sub(gotStart) != 100*time.Millisecond {
					t.Fatalf("expected ticker delta 100ms (got %v)", gotTick.Sub(gotStart))
				}
				if gotAfterSleep.Sub(gotStart) != 100*time.Millisecond {
					t.Fatalf("expected node Sleep(100ms) delta 100ms (got %v)", gotAfterSleep.Sub(gotStart))
				}
				if trueElapsed != 75*time.Millisecond {
					t.Fatalf("expected 2x rate true elapsed 75ms (50ms sleep + 25ms AfterFunc), got %v", trueElapsed)
				}
				wantRange := []string{"k1", "k2"}
				if !reflect.DeepEqual(gotRange, wantRange) {
					t.Fatalf("sync.Map Range order = %v, want %v", gotRange, wantRange)
				}
			})
		})
	}, homun.WithChecks(3), homun.WithWorkers(1))
}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"./svc"},
		TestPkgs:    []string{"./svc"},
		InjectOS:    true,
		InjectTime:  true,
		InjectSched: true,
		InjectNet:   true,
		InjectRand:  true,
		OutDir:      filepath.Join(t.TempDir(), "overlay_all"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=all): %v", err)
	}
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./svc")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -inject=all failed: %v\n%s", err, out)
	}
}

func TestOverlayTimeAfterFuncTrackedUnderSchedOnly(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/afterfuncsched")

	mustWrite(t, filepath.Join(modDir, "cb", "cb.go"), `package cb

import (
	"sync"
	"sync/atomic"
	"time"
)

func RunAfterFunc() int {
	// Nil callback must be safe to register and stop (matches Go 1.27 stdlib).
	nilTm := time.AfterFunc(time.Minute, nil)
	if !nilTm.Stop() {
		return -1
	}

	var mu sync.Mutex
	val := 0
	done := make(chan struct{})
	var fnPtr atomic.Pointer[func()]
	cb := func() {
		mu.Lock()
		val = 42
		mu.Unlock()
		close(done)
	}
	fnPtr.Store(&cb)
	// Function-value alias + atomic.Pointer.Load() callback must compile and stay tracked.
	af := time.AfterFunc
	tm := af(10*time.Millisecond, *fnPtr.Load())
	defer tm.Stop()
	<-done
	mu.Lock()
	defer mu.Unlock()
	return val
}
`)
	mustWrite(t, filepath.Join(modDir, "cb", "cb_test.go"), `package cb_test

import (
	"context"
	"testing"

	"example.com/afterfuncsched/cb"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestAfterFuncTracked(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		sched.Run(t, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			if got := cb.RunAfterFunc(); got != 42 {
				t.Fatalf("got %d, want 42", got)
			}
		})
	}, homun.WithChecks(3), homun.WithWorkers(1))
}
`)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"./cb"},
		TestPkgs:    []string{"./cb"},
		InjectSched: true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "overlay_sched"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=sched -inject-granularity=atomic): %v", err)
	}
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./cb")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -inject=sched -inject-granularity=atomic failed: %v\n%s", err, out)
	}
}
