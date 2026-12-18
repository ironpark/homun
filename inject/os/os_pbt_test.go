package os_test

import (
	"bytes"
	"errors"
	"io/fs"
	stdos "os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	injectos "github.com/ironpark/homun/inject/os"
	"github.com/ironpark/homun/sim"
)

func diskSnapshot(t *homun.T, d *sim.Disk) map[string][]byte {
	t.Helper()
	snap := make(map[string][]byte)
	for _, p := range d.FilePaths() {
		b, err := d.ReadFile(p)
		if err != nil {
			t.Fatalf("diskSnapshot ReadFile(%q): %v", p, err)
		}
		snap[p] = b
	}
	return snap
}

func assertDiskSnapshotEqual(t *homun.T, label string, d *sim.Disk, want map[string][]byte) {
	t.Helper()
	got := diskSnapshot(t, d)
	if len(got) != len(want) {
		t.Fatalf("%s: file count=%d, want %d (got=%v want=%v)", label, len(got), len(want), d.FilePaths(), want)
	}
	for p, wb := range want {
		gb, ok := got[p]
		if !ok || !bytes.Equal(gb, wb) {
			t.Fatalf("%s: file %q = %q (ok=%v), want %q", label, p, gb, ok, wb)
		}
	}
}

func assertPanics(t *homun.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic, got none", label)
		}
	}()
	fn()
}

func TestInjectOSMountResolutionAndIsolationPBT(t *testing.T) {
	hostBase := t.TempDir()

	segGen := gen.OneOf("a", "b", "c", "node", "vol", "mnt")
	relFileGen := homun.Custom(func(s *homun.Source) string {
		depth := s.Draw(gen.IntRange(1, 2))
		parts := make([]string, depth)
		for i := range depth {
			parts[i] = s.Draw(gen.OneOf("f", "g", "wal", "data", "cfg"))
		}
		return strings.Join(parts, "/") + ".dat"
	})

	homun.Check(t, func(t *homun.T) {
		numMounts := t.Draw("num_mounts", gen.IntRange(2, 3))
		layout := t.Draw("layout", gen.IntRange(0, 2))
		s0 := t.Draw("s0", segGen)
		s1 := t.Draw("s1", segGen)
		s2 := t.Draw("s2", segGen)

		// Construct 2-3 pairwise-disjoint clean absolute prefixes including tricky
		// string-prefix-sharing siblings (e.g. "/.../a" vs "/.../a_sub") and shared-parent subdirs.
		var prefixes []string
		switch layout {
		case 0:
			prefixes = []string{
				filepath.Join(hostBase, s0),
				filepath.Join(hostBase, s0+"_sub"),
				filepath.Join(hostBase, s0+"2"),
			}
		case 1:
			prefixes = []string{
				filepath.Join(hostBase, s0, "x_"+s1),
				filepath.Join(hostBase, s0, "y_"+s2),
				filepath.Join(hostBase, s0+"_other", s1),
			}
		default:
			prefixes = []string{
				filepath.Join(hostBase, "p0_"+s0),
				filepath.Join(hostBase, "p1_"+s1, "deep_"+s2),
				filepath.Join(hostBase, "p1_"+s1+"_sib"),
			}
		}
		prefixes = prefixes[:numMounts]

		disks := make([]*sim.Disk, numMounts)
		unmounts := make([]func(), numMounts)
		for i := range numMounts {
			disks[i] = sim.NewDisk(sim.DiskConfig{SectorSize: 32})
			unmounts[i] = sim.MountDisk(prefixes[i], disks[i])
			defer unmounts[i]()
		}

		// Overlapping ancestor/descendant mounts must panic without corrupting the mount table.
		assertPanics(t, "descendant overlap mount", func() {
			sim.MountDisk(filepath.Join(prefixes[0], "nested"), sim.NewDisk(sim.DiskConfig{}))
		})
		assertPanics(t, "ancestor overlap mount", func() {
			sim.MountDisk(filepath.Dir(prefixes[0]), sim.NewDisk(sim.DiskConfig{}))
		})

		restoreStrict := sim.SetStrictDiskMount(true)
		defer restoreStrict()

		sharedRel := t.Draw("shared_rel", relFileGen)
		payloads := make([][]byte, numMounts)
		uniqueRels := make([]string, numMounts)
		for i := range numMounts {
			payloads[i] = t.Draw("payload", gen.Bytes(1, 48))
			uniqueRels[i] = path.Join("u", string(rune('a'+i))+"_only.bin")
		}

		// 1. Routing & isolation: write sharedRel and uniqueRels[i] into every mount.
		for i := range numMounts {
			sharedFull := filepath.Join(prefixes[i], filepath.FromSlash(sharedRel))
			if dir := filepath.Dir(sharedFull); dir != prefixes[i] {
				if err := injectos.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("MkdirAll(%q): %v", dir, err)
				}
			}
			if err := injectos.WriteFile(sharedFull, payloads[i], 0o644); err != nil {
				t.Fatalf("WriteFile(%q): %v", sharedFull, err)
			}

			uniqueFull := filepath.Join(prefixes[i], filepath.FromSlash(uniqueRels[i]))
			if err := injectos.MkdirAll(filepath.Dir(uniqueFull), 0o755); err != nil {
				t.Fatalf("MkdirAll(%q): %v", filepath.Dir(uniqueFull), err)
			}
			if err := injectos.WriteFile(uniqueFull, payloads[i], 0o644); err != nil {
				t.Fatalf("WriteFile(%q): %v", uniqueFull, err)
			}

			// File.Name() preserves raw mounted path.
			f, err := injectos.Open(sharedFull)
			if err != nil {
				t.Fatalf("Open(%q): %v", sharedFull, err)
			}
			if f.Name() != sharedFull {
				_ = f.Close()
				t.Fatalf("Open(%q).Name() = %q, want raw path", sharedFull, f.Name())
			}
			_ = f.Close()

			// In-mount ".." that stays inside mount root must route to the same disk.
			inMountDotDot := prefixes[i] + string(filepath.Separator) + "sub" + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.FromSlash(sharedRel)
			gotInMount, err := injectos.ReadFile(inMountDotDot)
			if err != nil || !bytes.Equal(gotInMount, payloads[i]) {
				t.Fatalf("in-mount ReadFile(%q) = %x err=%v, want %x", inMountDotDot, gotInMount, err, payloads[i])
			}
		}

		// Verify exact landing on expected *sim.Disk and zero leakage across siblings.
		for i := range numMounts {
			gotShared, err := disks[i].ReadFile(sharedRel)
			if err != nil || !bytes.Equal(gotShared, payloads[i]) {
				t.Fatalf("disks[%d].ReadFile(%q) = %x err=%v, want %x", i, sharedRel, gotShared, err, payloads[i])
			}
			gotUnique, err := disks[i].ReadFile(uniqueRels[i])
			if err != nil || !bytes.Equal(gotUnique, payloads[i]) {
				t.Fatalf("disks[%d].ReadFile(%q) = %x err=%v, want %x", i, uniqueRels[i], gotUnique, err, payloads[i])
			}
			for j := range numMounts {
				if i == j {
					continue
				}
				if _, err := disks[j].Stat(uniqueRels[i]); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("cross-disk leak: disks[%d] unexpectedly has %q (err=%v)", j, uniqueRels[i], err)
				}
			}
		}

		// Same-mount Rename succeeds and stays isolated to mount 0.
		sameSrc := filepath.Join(prefixes[0], filepath.FromSlash(uniqueRels[0]))
		sameDstRel := path.Join("u", "moved_local.bin")
		sameDst := filepath.Join(prefixes[0], filepath.FromSlash(sameDstRel))
		if err := injectos.Rename(sameSrc, sameDst); err != nil {
			t.Fatalf("same-mount Rename(%q, %q): %v", sameSrc, sameDst, err)
		}
		if _, err := disks[0].Stat(uniqueRels[0]); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("same-mount Rename left old file behind: %v", err)
		}
		if got, err := disks[0].ReadFile(sameDstRel); err != nil || !bytes.Equal(got, payloads[0]) {
			t.Fatalf("same-mount Rename dst content mismatch: got=%x err=%v", got, err)
		}
		uniqueRels[0] = sameDstRel

		// 2. Traversal escape (".." climbing above mount root) must fail with ErrMountEscape.
		sep := string(filepath.Separator)
		for i := range numMounts {
			other := (i + 1) % numMounts
			escapePaths := []string{
				prefixes[i] + sep + ".." + sep + "escape.txt",
				prefixes[i] + sep + "nested" + sep + ".." + sep + ".." + sep + filepath.Base(prefixes[other]) + sep + filepath.FromSlash(sharedRel),
				filepath.Dir(prefixes[i]) + sep + "." + sep + filepath.Base(prefixes[i]) + sep + ".." + sep + "host.txt",
			}
			for _, ep := range escapePaths {
				if _, err := injectos.ReadFile(ep); !errors.Is(err, sim.ErrMountEscape) {
					t.Fatalf("ReadFile escape %q = %v, want ErrMountEscape", ep, err)
				}
				if err := injectos.WriteFile(ep, []byte("evil"), 0o644); !errors.Is(err, sim.ErrMountEscape) {
					t.Fatalf("WriteFile escape %q = %v, want ErrMountEscape", ep, err)
				}
				if _, err := injectos.Stat(ep); !errors.Is(err, sim.ErrMountEscape) {
					t.Fatalf("Stat escape %q = %v, want ErrMountEscape", ep, err)
				}
				if err := injectos.Rename(filepath.Join(prefixes[i], filepath.FromSlash(sharedRel)), ep); !errors.Is(err, sim.ErrMountEscape) {
					t.Fatalf("Rename escape dst %q = %v, want ErrMountEscape", ep, err)
				}
			}
		}

		// 3. Strict unmounted paths fail cleanly with ErrUnmountedPath without touching host FS.
		unmountedPaths := []string{
			filepath.Join(prefixes[0]+"_unmounted", "x.txt"),
			filepath.Join(filepath.Dir(prefixes[0]), "outside_strict.txt"),
			filepath.Join(hostBase, "unmounted_dir", "file.txt"),
		}
		for _, up := range unmountedPaths {
			if _, err := injectos.Stat(up); !errors.Is(err, sim.ErrUnmountedPath) {
				t.Fatalf("strict Stat(%q) = %v, want ErrUnmountedPath", up, err)
			}
			if err := injectos.WriteFile(up, []byte("blocked"), 0o644); !errors.Is(err, sim.ErrUnmountedPath) {
				t.Fatalf("strict WriteFile(%q) = %v, want ErrUnmountedPath", up, err)
			}
			if err := injectos.MkdirAll(up, 0o755); !errors.Is(err, sim.ErrUnmountedPath) {
				t.Fatalf("strict MkdirAll(%q) = %v, want ErrUnmountedPath", up, err)
			}
			if err := injectos.Remove(up); !errors.Is(err, sim.ErrUnmountedPath) {
				t.Fatalf("strict Remove(%q) = %v, want ErrUnmountedPath", up, err)
			}
		}
		if err := injectos.Rename(unmountedPaths[0], unmountedPaths[1]); !errors.Is(err, sim.ErrUnmountedPath) {
			t.Fatalf("strict unmounted Rename = %v, want ErrUnmountedPath", err)
		}

		// 4. Cross-mount Rename returns *os.LinkError wrapping ErrCrossDevice and preserves both disks.
		srcIdx := t.Draw("src_idx", gen.IntRange(0, numMounts-1))
		dstIdx := (srcIdx + 1) % numMounts
		snapSrc := diskSnapshot(t, disks[srcIdx])
		snapDst := diskSnapshot(t, disks[dstIdx])

		crossSrc := filepath.Join(prefixes[srcIdx], filepath.FromSlash(sharedRel))
		crossDstExisting := filepath.Join(prefixes[dstIdx], filepath.FromSlash(sharedRel))
		crossDstNew := filepath.Join(prefixes[dstIdx], "cross_new.dat")

		for _, dst := range []string{crossDstExisting, crossDstNew, unmountedPaths[0]} {
			err := injectos.Rename(crossSrc, dst)
			var le *stdos.LinkError
			if !errors.As(err, &le) || !errors.Is(err, sim.ErrCrossDevice) {
				t.Fatalf("cross-mount Rename(%q, %q) = %T %v, want *os.LinkError(ErrCrossDevice)", crossSrc, dst, err, err)
			}
			if le.Op != "rename" || le.Old != crossSrc || le.New != dst {
				t.Fatalf("cross-mount LinkError fields = %+v, want op=rename old=%q new=%q", le, crossSrc, dst)
			}
		}
		assertDiskSnapshotEqual(t, "src disk after cross-mount rename", disks[srcIdx], snapSrc)
		assertDiskSnapshotEqual(t, "dst disk after cross-mount rename", disks[dstIdx], snapDst)

		// 5. Unmount in random order (and verify idempotent double-unmount) with zero leaks.
		indices := make([]int, numMounts)
		for i := range numMounts {
			indices[i] = i
		}
		order := t.Draw("unmount_order", gen.Permutation(indices))
		for _, idx := range order {
			unmounts[idx]()
			unmounts[idx]() // idempotent
		}

		// Every previously mounted prefix must now be unmounted (strict mode -> ErrUnmountedPath).
		for _, pfx := range prefixes {
			if _, err := injectos.Stat(filepath.Join(pfx, filepath.FromSlash(sharedRel))); !errors.Is(err, sim.ErrUnmountedPath) {
				t.Fatalf("leaked mount after unmount for %q: Stat err=%v, want ErrUnmountedPath", pfx, err)
			}
		}

		// Re-mounting the exact same prefixes must succeed without overlap panic (proves zero table leak).
		reUnmounts := make([]func(), numMounts)
		for i, pfx := range prefixes {
			reUnmounts[i] = sim.MountDisk(pfx, sim.NewDisk(sim.DiskConfig{}))
		}
		for _, u := range slices.Backward(reUnmounts) {
			u()
		}

		restoreStrict()
		restoreStrict() // idempotent

		// Host temp directory must remain untouched and reachable via unbound fallback.
		entries, err := stdos.ReadDir(hostBase)
		if err != nil {
			t.Fatalf("stdos.ReadDir(hostBase): %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("simulated ops leaked files onto host FS: %v", entries)
		}
		if info, err := injectos.Stat(hostBase); err != nil || !info.IsDir() {
			t.Fatalf("unbound fallback Stat(hostBase) = %v err=%v", info, err)
		}
	}, homun.WithChecks(60), homun.WithWorkers(1), homun.WithNoCache())
}
