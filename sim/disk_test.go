package sim_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

func TestDiskFSTestConformance(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{SectorSize: 64})
	if err := d.MkdirAll("a/b", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := d.WriteFile("hello.txt", []byte("hello homun"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := d.WriteFile("a/b/nested.txt", []byte("nested data"), 0o644); err != nil {
		t.Fatalf("WriteFile nested: %v", err)
	}
	if err := d.SyncAll(); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	if err := fstest.TestFS(d.AsFS(), "hello.txt", "a/b/nested.txt"); err != nil {
		t.Fatalf("fstest.TestFS failed: %v", err)
	}
}

func TestDiskPOSIXAndCrashSemantics(t *testing.T) {
	t.Run("truncate_zeros_tail_and_sparse_gap", func(t *testing.T) {
		// Regression spec: durable "ABCD" -> Truncate(1) -> WriteAt("X", 3) -> Sync -> "A\x00\x00X".
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		f, err := d.Create("wal")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("ABCD")); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := d.SyncDir("."); err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(1); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("X"), 3); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		d.PowerLoss(sim.CrashPlan{})
		got, err := d.ReadFile("wal")
		if err != nil {
			t.Fatalf("ReadFile after reboot: %v", err)
		}
		want := []byte{'A', 0, 0, 'X'}
		if !bytes.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("rename_over_existing_durability_barriers", func(t *testing.T) {
		setup := func() *sim.Disk {
			d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
			f, _ := d.Create("ckpt")
			_, _ = f.Write([]byte("OLD_DATA"))
			_ = f.Sync()
			_ = f.Close()
			_ = d.SyncDir(".")
			return d
		}

		// Case 1: Rename without SyncDir -> DropAllDirty keeps OLD_DATA.
		d1 := setup()
		tmp, _ := d1.Create("ckpt.tmp")
		_, _ = tmp.Write([]byte("NEW_DATA"))
		_ = tmp.Sync()
		_ = tmp.Close()
		if err := d1.Rename("ckpt.tmp", "ckpt"); err != nil {
			t.Fatal(err)
		}
		d1.PowerLoss(sim.CrashPlan{})
		got, err := d1.ReadFile("ckpt")
		if err != nil || string(got) != "OLD_DATA" {
			t.Fatalf("un-synced rename should revert to OLD_DATA, got %q err=%v", got, err)
		}

		// Case 2: Rename + SyncDir WITHOUT tmp.Sync() -> DropAllDirty leaves empty 0-byte ckpt!
		d2 := setup()
		tmp2, _ := d2.Create("ckpt.tmp")
		_, _ = tmp2.Write([]byte("NEW_DATA"))
		_ = tmp2.Close() // intentionally forgot tmp2.Sync()
		_ = d2.Rename("ckpt.tmp", "ckpt")
		// Also test os idiom: Open(".").Sync() flushes parent dir.
		rootDir, err := d2.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		if err := rootDir.Sync(); err != nil {
			t.Fatal(err)
		}
		_ = rootDir.Close()

		d2.PowerLoss(sim.CrashPlan{})
		got2, err := d2.ReadFile("ckpt")
		if err != nil {
			t.Fatalf("ReadFile after rename-before-fsync: %v", err)
		}
		if len(got2) != 0 {
			t.Fatalf("expected 0-byte file after rename before tmp.Sync(), got %q", got2)
		}

		// Case 3: Full barrier (tmp.Sync -> Rename -> SyncDir) survives DropAllDirty.
		d3 := setup()
		tmp3, _ := d3.Create("ckpt.tmp")
		_, _ = tmp3.Write([]byte("NEW_DATA"))
		_ = tmp3.Sync()
		_ = tmp3.Close()
		_ = d3.Rename("ckpt.tmp", "ckpt")
		_ = d3.SyncDir(".")
		d3.PowerLoss(sim.CrashPlan{})
		got3, err := d3.ReadFile("ckpt")
		if err != nil || string(got3) != "NEW_DATA" {
			t.Fatalf("full barrier should survive crash, got %q err=%v", got3, err)
		}
	})

	t.Run("open_unlinked_and_handle_invalidation", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 32})
		f, _ := d.Create("ephemeral")
		_, _ = f.Write([]byte("still-alive"))
		if err := d.Remove("ephemeral"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Stat("ephemeral"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected ErrNotExist after Remove, got %v", err)
		}
		buf := make([]byte, 11)
		if n, err := f.ReadAt(buf, 0); err != nil || n != 11 || string(buf) != "still-alive" {
			t.Fatalf("open unlinked handle should stay readable, got n=%d %q err=%v", n, buf, err)
		}
		d.PowerLoss(sim.CrashPlan{})
		if _, err := f.ReadAt(buf, 0); !errors.Is(err, sim.ErrFileClosed) || !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("expected ErrFileClosed/fs.ErrClosed after PowerLoss, got %v", err)
		}
	})

	t.Run("append_and_unsupported_flags", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 32})
		if _, err := d.OpenFile("bad", os.O_RDWR|os.O_CREATE|os.O_SYNC, 0o644); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("expected fs.ErrInvalid for unsupported O_SYNC, got %v", err)
		}
		f, err := d.OpenFile("log", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("aa")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("bb"), 0); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("expected WriteAt on O_APPEND handle to fail, got %v", err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("bb")); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		got, _ := d.ReadFile("log")
		if string(got) != "aabb" {
			t.Fatalf("expected O_APPEND write at EOF -> aabb, got %q", got)
		}
	})

	t.Run("fsync_clear_dirty_vs_keep_dirty", func(t *testing.T) {
		// Linux 4.13+ default (FsyncClearDirty): failed Sync retires dirty records so a second Sync
		// does NOT resurrect them without rewriting.
		dClear := sim.NewDisk(sim.DiskConfig{SectorSize: 32, FsyncFailMode: sim.FsyncClearDirty})
		f, _ := dClear.Create("wal")
		_ = dClear.SyncDir(".")
		_, _ = f.Write([]byte("entry1"))
		dClear.FailNextSync(0, sim.ErrIO)
		if err := f.Sync(); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO on failed Sync, got %v", err)
		}
		// Volatile read still sees "entry1", and second Sync succeeds without resurrecting durable bytes.
		if live, _ := dClear.ReadFile("wal"); string(live) != "entry1" {
			t.Fatalf("expected live volatile data readable after failed Sync, got %q", live)
		}
		if err := f.Sync(); err != nil {
			t.Fatalf("second Sync failed: %v", err)
		}
		_ = f.Close()
		dClear.PowerLoss(sim.CrashPlan{})
		if after, _ := dClear.ReadFile("wal"); len(after) != 0 {
			t.Fatalf("FsyncClearDirty: second Sync must not resurrect failed dirty records, got %q", after)
		}

		// FsyncKeepDirty: second Sync commits the retained dirty records.
		dKeep := sim.NewDisk(sim.DiskConfig{SectorSize: 32, FsyncFailMode: sim.FsyncKeepDirty})
		f2, _ := dKeep.Create("wal")
		_ = dKeep.SyncDir(".")
		_, _ = f2.Write([]byte("entry1"))
		dKeep.FailNextSync(0, sim.ErrIO)
		if err := f2.Sync(); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO, got %v", err)
		}
		if err := f2.Sync(); err != nil {
			t.Fatalf("second Sync failed: %v", err)
		}
		_ = f2.Close()
		dKeep.PowerLoss(sim.CrashPlan{})
		if after, _ := dKeep.ReadFile("wal"); string(after) != "entry1" {
			t.Fatalf("FsyncKeepDirty: expected entry1 after retry Sync, got %q", after)
		}
	})

	t.Run("capacity_overwrite_succeeds_and_short_write_enospc", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16, CapacityBytes: 32})
		f, _ := d.Create("data")
		if n, err := f.Write(bytes.Repeat([]byte("a"), 32)); err != nil || n != 32 {
			t.Fatalf("write within capacity failed: n=%d err=%v", n, err)
		}
		// Overwriting already-allocated sectors at capacity must succeed.
		if n, err := f.WriteAt([]byte("BBBB"), 4); err != nil || n != 4 {
			t.Fatalf("overwrite at capacity must succeed: n=%d err=%v", n, err)
		}
		// Extending past capacity returns short write + ErrNoSpace.
		if n, err := f.Write([]byte("cccccccc")); !errors.Is(err, sim.ErrNoSpace) || n != 0 {
			t.Fatalf("expected (0, ErrNoSpace) extending past full disk, got (%d, %v)", n, err)
		}
		// Partial sector fit: increase capacity by 1 sector (48 total) and write 24 bytes -> 16 written + ErrNoSpace.
		d.SetCapacity(48)
		if n, err := f.Write(bytes.Repeat([]byte("z"), 24)); !errors.Is(err, sim.ErrNoSpace) || n != 16 {
			t.Fatalf("expected short write (16, ErrNoSpace), got (%d, %v)", n, err)
		}
		_ = f.Close()
	})

	t.Run("clone_equals_powerloss_and_idempotent_second_crash", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		f, _ := d.Create("a")
		_, _ = f.Write([]byte("hello_world_1234567890"))
		_ = f.Close()
		_ = d.SyncDir(".")
		f2, _ := d.OpenFile("a", os.O_RDWR|os.O_APPEND, 0o644)
		_, _ = f2.Write([]byte("SECOND_WRITE_PAYLOAD"))
		_ = f2.Close()

		plan := sim.CrashPlan{Keep: 1, Torn: 1}
		statsBefore := d.Stats()
		clone, repClone := d.CloneAfterPowerLoss(plan)
		if d.Stats() != statsBefore {
			t.Fatal("CloneAfterPowerLoss must not mutate live Disk stats")
		}
		repLive := d.PowerLoss(plan)
		if repClone != repLive {
			t.Fatalf("CrashReport mismatch: clone=%+v live=%+v", repClone, repLive)
		}
		gotClone, err1 := clone.ReadFile("a")
		gotLive, err2 := d.ReadFile("a")
		if err1 != nil || err2 != nil || !bytes.Equal(gotClone, gotLive) {
			t.Fatalf("CloneAfterPowerLoss != PowerLoss: clone=(%q,%v) live=(%q,%v)", gotClone, err1, gotLive, err2)
		}
		// Second clean crash is strictly idempotent.
		d.PowerLoss(sim.CrashPlan{})
		gotSecond, err3 := d.ReadFile("a")
		if err3 != nil || !bytes.Equal(gotSecond, gotLive) {
			t.Fatalf("second clean PowerLoss not idempotent: %q vs %q (err=%v)", gotSecond, gotLive, err3)
		}
	})

	t.Run("arm_power_loss_mid_operation_and_reboot", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		f, _ := d.Create("wal")
		_, _ = f.Write([]byte("committed"))
		_ = f.Sync()
		_ = f.Close()
		_ = d.SyncDir(".")

		// Arm power loss on the 2nd mutating op (after=1).
		d.ArmPowerLoss(1, sim.CrashPlan{})
		tmp, err := d.Create("ckpt.tmp") // mutating op #0: succeeds
		if err != nil {
			t.Fatalf("op #0 should succeed: %v", err)
		}
		if _, err := tmp.Write([]byte("partial")); !errors.Is(err, sim.ErrPowerLoss) { // mutating op #1: triggers power loss
			t.Fatalf("expected ErrPowerLoss on armed op #1, got %v", err)
		}
		if !d.IsDead() {
			t.Fatal("expected disk.IsDead() == true after armed power loss")
		}
		if _, err := d.Stat("wal"); !errors.Is(err, sim.ErrPowerLoss) {
			t.Fatalf("expected ErrPowerLoss on subsequent ops until Reboot, got %v", err)
		}
		d.Reboot()
		if d.IsDead() {
			t.Fatal("expected disk alive after Reboot")
		}
		if _, err := d.Stat("ckpt.tmp"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected unsynced ckpt.tmp gone after Reboot, got %v", err)
		}
		if got, err := d.ReadFile("wal"); err != nil || string(got) != "committed" {
			t.Fatalf("expected committed wal intact after Reboot, got %q err=%v", got, err)
		}
	})

	t.Run("corrupt_byte_and_crash_states_iterator", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		f, _ := d.Create("doc")
		_, _ = f.Write([]byte("ABCDEFGH"))
		_ = f.Sync()
		_ = f.Close()
		_ = d.SyncDir(".")
		if !d.CorruptByte("doc", 2, 0x01) {
			t.Fatal("CorruptByte returned false")
		}
		d.PowerLoss(sim.CrashPlan{})
		got, _ := d.ReadFile("doc")
		if got[2] != ('C' ^ 0x01) {
			t.Fatalf("expected corrupted durable byte, got %q", got)
		}

		// Verify CrashStates enumerates DropAllDirty + prefixes + torn without mutating live disk.
		f2, _ := d.OpenFile("doc", os.O_RDWR|os.O_APPEND, 0o644)
		_, _ = f2.Write([]byte("12345678"))
		_ = f2.Close()
		seenPlans := 0
		for _, snap := range d.CrashStates(16) {
			if _, err := snap.Stat("doc"); err != nil {
				t.Fatalf("snapshot missing durable doc: %v", err)
			}
			seenPlans++
		}
		if seenPlans < 3 {
			t.Fatalf("expected at least 3 CrashStates (drop, keep1, torn), got %d", seenPlans)
		}
		if d.PendingCount() == 0 {
			t.Fatal("CrashStates must not flush or clear live disk journal")
		}
	})
}

type diffDiskOp struct {
	Kind   int
	Name   string
	Name2  string
	Offset int64
	Data   []byte
	Size   int64
}

func TestDiskDifferentialVsRealOS(t *testing.T) {
	// Differential oracle: verify sim.Disk volatile plane matches real OS filesystem
	// semantics in t.TempDir() across randomized file/dir operation sequences.
	names := []string{"a", "b", "c", "d/x", "d/y"}
	opGen := homun.Custom(func(s *homun.Source) diffDiskOp {
		kind := s.Draw(gen.IntRange(0, 6))
		n1 := names[s.Draw(gen.IntRange(0, len(names)-1))]
		n2 := names[s.Draw(gen.IntRange(0, len(names)-1))]
		off := int64(s.Draw(gen.IntRange(0, 40)))
		data := []byte(s.Draw(gen.StringAlphaNum(0, 12)))
		sz := int64(s.Draw(gen.IntRange(0, 40)))
		return diffDiskOp{Kind: kind, Name: n1, Name2: n2, Offset: off, Data: data, Size: sz}
	})

	type fsSummary struct {
		Files map[string]string
		Dirs  []string
		OpOK  []bool
	}

	runOnOS := func(ops []diffDiskOp) (fsSummary, error) {
		dir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(dir, "d"), 0o755)
		opOK := make([]bool, len(ops))
		for i, op := range ops {
			p1 := filepath.Join(dir, filepath.FromSlash(op.Name))
			p2 := filepath.Join(dir, filepath.FromSlash(op.Name2))
			var opErr error
			switch op.Kind {
			case 0: // Create + Write
				var f *os.File
				if f, opErr = os.Create(p1); opErr == nil {
					_, opErr = f.Write(op.Data)
					_ = f.Close()
				}
			case 1: // OpenFile(RDWR|CREATE) + WriteAt
				var f *os.File
				if f, opErr = os.OpenFile(p1, os.O_RDWR|os.O_CREATE, 0o644); opErr == nil {
					_, opErr = f.WriteAt(op.Data, op.Offset)
					_ = f.Close()
				}
			case 2: // OpenFile(RDWR|CREATE|APPEND) + Write
				var f *os.File
				if f, opErr = os.OpenFile(p1, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644); opErr == nil {
					_, opErr = f.Write(op.Data)
					_ = f.Close()
				}
			case 3: // Truncate existing
				var f *os.File
				if f, opErr = os.OpenFile(p1, os.O_RDWR, 0o644); opErr == nil {
					opErr = f.Truncate(op.Size)
					_ = f.Close()
				}
			case 4: // Remove
				opErr = os.Remove(p1)
			case 5: // Rename
				opErr = os.Rename(p1, p2)
			case 6: // WriteFile
				opErr = os.WriteFile(p1, op.Data, 0o644)
			}
			opOK[i] = opErr == nil
		}
		out := fsSummary{Files: make(map[string]string), OpOK: opOK}
		for _, nm := range names {
			if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(nm))); err == nil {
				out.Files[nm] = string(b)
			}
		}
		if ents, err := os.ReadDir(dir); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					out.Dirs = append(out.Dirs, e.Name())
				}
			}
			slices.Sort(out.Dirs)
		}
		return out, nil
	}

	runOnSim := func(ops []diffDiskOp) (fsSummary, error) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d.MkdirAll("d", 0o755)
		opOK := make([]bool, len(ops))
		for i, op := range ops {
			var opErr error
			switch op.Kind {
			case 0:
				var f *sim.File
				if f, opErr = d.Create(op.Name); opErr == nil {
					_, opErr = f.Write(op.Data)
					_ = f.Close()
				}
			case 1:
				var f *sim.File
				if f, opErr = d.OpenFile(op.Name, os.O_RDWR|os.O_CREATE, 0o644); opErr == nil {
					_, opErr = f.WriteAt(op.Data, op.Offset)
					_ = f.Close()
				}
			case 2:
				var f *sim.File
				if f, opErr = d.OpenFile(op.Name, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644); opErr == nil {
					_, opErr = f.Write(op.Data)
					_ = f.Close()
				}
			case 3:
				var f *sim.File
				if f, opErr = d.OpenFile(op.Name, os.O_RDWR, 0o644); opErr == nil {
					opErr = f.Truncate(op.Size)
					_ = f.Close()
				}
			case 4:
				opErr = d.Remove(op.Name)
			case 5:
				opErr = d.Rename(op.Name, op.Name2)
			case 6:
				opErr = d.WriteFile(op.Name, op.Data, 0o644)
			}
			opOK[i] = opErr == nil
		}
		out := fsSummary{Files: make(map[string]string), OpOK: opOK}
		for _, nm := range names {
			if b, err := d.ReadFile(nm); err == nil {
				out.Files[nm] = string(b)
			}
		}
		if ents, err := d.ReadDir("."); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					out.Dirs = append(out.Dirs, e.Name())
				}
			}
			slices.Sort(out.Dirs)
		}
		return out, nil
	}

	homun.CheckDiff(t, homun.DiffSpec[[]diffDiskOp, fsSummary]{
		Gen:       gen.SliceOf(opGen, 0, 20),
		Reference: runOnOS,
		Candidate: runOnSim,
		Equal: func(a, b fsSummary) bool {
			if !slices.Equal(a.Dirs, b.Dirs) || !slices.Equal(a.OpOK, b.OpOK) || len(a.Files) != len(b.Files) {
				return false
			}
			for k, v := range a.Files {
				if bv, ok := b.Files[k]; !ok || bv != v {
					return false
				}
			}
			return true
		},
	}, homun.WithChecks(60), homun.WithSeed(42), homun.WithNoCache())
}

func TestDiskActionsSmokeAndTrace(t *testing.T) {
	type sut struct{ d *sim.Disk }
	type mdl struct{ powerLosses int }

	cfg := sim.DefaultDiskFaultConfig()
	cfg.SyncAllWeight = 1
	cfg.CorruptByteWeight = 1
	cfg.FailNextReadWeight = 1

	actions := append([]stateful.ActionSpec[*sut, mdl]{
		stateful.StaticRule(
			"WriteFile",
			4,
			gen.StringAlphaNum(1, 16),
			func(s *sut, payload string) string {
				if s.d.IsDead() {
					s.d.Reboot()
				}
				f, err := s.d.OpenFile("wal", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
				if err != nil {
					return err.Error()
				}
				_, werr := f.Write([]byte(payload))
				_ = f.Close()
				if werr != nil {
					return werr.Error()
				}
				return "ok"
			},
			func(_ *mdl, _ string, _ string) error { return nil },
		),
	}, sim.DiskActions(sim.DiskActionHooks[*sut, mdl]{
		Disk: func(s *sut) *sim.Disk { return s.d },
		OnPowerLoss: func(s *sut, plan sim.CrashPlan) string {
			if s.d.IsDead() {
				s.d.Reboot()
				return "rebooted-after-armed"
			}
			return s.d.PowerLoss(plan).String()
		},
		OnModelEvent: func(m *mdl, ev sim.DiskActionEvent) error {
			if ev.Kind == sim.DiskActionPowerLoss {
				m.powerLosses++
			}
			return nil
		},
	}, cfg)...)

	var sawTrace bool
	homun.Check(t, stateful.Property(stateful.Config[*sut, mdl]{
		NewSUT:   func() *sut { return &sut{d: sim.NewDisk(sim.DiskConfig{SectorSize: 16})} },
		NewModel: func() mdl { return mdl{} },
		Actions:  actions,
		MaxSteps: 25,
		CheckInvariant: func(s *sut, _ mdl) error {
			if tr := s.d.FormatTrace(); strings.Contains(tr, "boot=") {
				sawTrace = true
			}
			return nil
		},
	}), homun.WithChecks(30), homun.WithSeed(7), homun.WithNoCache())

	if !sawTrace {
		t.Fatal("expected non-empty sim.Disk FormatTrace output during DiskActions run")
	}
	if got := (sim.CrashPlan{}).String(); got != "drop-all-dirty" {
		t.Fatalf("CrashPlan{}.String() = %q, want drop-all-dirty", got)
	}
	if got := (sim.CrashPlan{Keep: 2, Skip: 1, Torn: 3}).String(); got != "keep=2 skip=1 torn=3" {
		t.Fatalf("CrashPlan.String() = %q", got)
	}
}

func TestDiskReviewRegressions(t *testing.T) {
	t.Run("fsync_clear_dirty_dir_forward_closure", func(t *testing.T) {
		// Case A: chained dir rename + failed SyncDir("a") must also drop dependent b->c rename
		// so a/sub and c/sub never alias the same directory inode after SyncDir("c") + PowerLoss.
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16, FsyncFailMode: sim.FsyncClearDirty})
		for _, dir := range []string{"a", "b", "c", "a/sub"} {
			if err := d.Mkdir(dir, 0o755); err != nil {
				t.Fatalf("Mkdir(%s): %v", dir, err)
			}
		}
		if err := d.SyncAll(); err != nil {
			t.Fatal(err)
		}
		if err := d.Rename("a/sub", "b/sub"); err != nil {
			t.Fatal(err)
		}
		if err := d.Rename("b/sub", "c/sub"); err != nil {
			t.Fatal(err)
		}
		d.FailNextSync(0, sim.ErrIO)
		if err := d.SyncDir("a"); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO from SyncDir(a), got %v", err)
		}
		if err := d.SyncDir("c"); err != nil {
			t.Fatalf("SyncDir(c): %v", err)
		}
		d.PowerLoss(sim.CrashPlan{})
		if _, err := d.Stat("a/sub"); err != nil {
			t.Fatalf("expected durable a/sub intact: %v", err)
		}
		if _, err := d.Stat("c/sub"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected c/sub absent (no duplicate-linked inode), got %v", err)
		}

		// Case B: failed SyncDir("a") must NOT drop unrelated ancestor Mkdir("a") in root.
		d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16, FsyncFailMode: sim.FsyncClearDirty})
		if err := d2.Mkdir("a", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := d2.WriteFile("a/f", []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		d2.FailNextSync(0, sim.ErrIO)
		if err := d2.SyncDir("a"); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO from SyncDir(a), got %v", err)
		}
		if err := d2.SyncDir("."); err != nil {
			t.Fatalf("SyncDir(.): %v", err)
		}
		d2.PowerLoss(sim.CrashPlan{})
		if _, err := d2.Stat("a"); err != nil {
			t.Fatalf("expected ancestor dir a preserved by SyncDir(.), got %v", err)
		}
	})

	t.Run("dir_metadata_dependencies_cycles_remove_victim", func(t *testing.T) {
		// 1. Directory rename chain must not allow cycle creation on Skip=1 or SyncDir(".").
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		for _, dir := range []string{"a", "b", "a/sub"} {
			_ = d.Mkdir(dir, 0o755)
		}
		_ = d.SyncAll()
		if err := d.Rename("a/sub", "b/sub"); err != nil {
			t.Fatal(err)
		}
		if err := d.Rename("a", "b/sub/a"); err != nil {
			t.Fatal(err)
		}
		snap, _ := d.CloneAfterPowerLoss(sim.CrashPlan{Keep: 2, Skip: 1})
		if _, err := snap.Stat("a/sub"); err != nil {
			t.Fatalf("Skip=1 must not drop a/sub into disconnected cycle: %v", err)
		}
		_ = d.SyncDir(".")
		d.PowerLoss(sim.CrashPlan{})
		if _, err := d.Stat("b/sub/a"); err != nil {
			t.Fatalf("SyncDir(.) must pull in prerequisite dir rename so b/sub/a survives: %v", err)
		}

		// 2. Emptying dir before Remove must stay ordered on Skip=1 and SyncDir(".").
		d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d2.Mkdir("d", 0o755)
		_ = d2.Mkdir("other", 0o755)
		_ = d2.WriteFile("d/f", []byte("keep"), 0o644)
		_ = d2.SyncAll()
		_ = d2.Rename("d/f", "other/f")
		_ = d2.Remove("d")
		snap2, _ := d2.CloneAfterPowerLoss(sim.CrashPlan{Keep: 2, Skip: 1})
		if b, err := snap2.ReadFile("d/f"); err != nil || string(b) != "keep" {
			t.Fatalf("Skip=1 destroyed d/f: data=%q err=%v", b, err)
		}

		// 3. Emptying victim dir before Rename-over-dir must stay ordered on Skip=1.
		d3 := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d3.Mkdir("d1", 0o755)
		_ = d3.Mkdir("d2", 0o755)
		_ = d3.WriteFile("d2/f", []byte("keep2"), 0o644)
		_ = d3.SyncAll()
		_ = d3.Remove("d2/f")
		_ = d3.Rename("d1", "d2")
		snap3, _ := d3.CloneAfterPowerLoss(sim.CrashPlan{Keep: 2, Skip: 1})
		if b, err := snap3.ReadFile("d2/f"); err != nil || string(b) != "keep2" {
			t.Fatalf("Skip=1 replaced non-empty victim dir and destroyed d2/f: data=%q err=%v", b, err)
		}
	})

	t.Run("asfs_nil_interface_and_double_slash_paths", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		f, err := d.AsFS().Open("does-not-exist")
		if err == nil {
			t.Fatal("expected error opening missing file")
		}
		if f != nil {
			t.Fatalf("AsFS().Open returned typed-nil interface %T on error", f)
		}

		if err := d.MkdirAll("//a", 0o755); err != nil {
			t.Fatalf("MkdirAll(//a): %v", err)
		}
		if _, err := d.Stat("/a"); err != nil {
			t.Fatalf("Stat(/a): %v", err)
		}
		if _, err := d.Stat("//a"); err != nil {
			t.Fatalf("Stat(//a): %v", err)
		}
		ents, err := d.ReadDir(".")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if e.Name() == "" {
				t.Fatal("found empty-string entry in root directory")
			}
		}
	})

	t.Run("torn_respects_truncate_fence_and_skip_and_newsize_no_leak", func(t *testing.T) {
		// 1. Torn write must not bypass an unkept jTruncate fence.
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d.WriteFile("f", []byte("AAAAAAAAAA"), 0o644)
		_ = d.SyncAll()
		f, _ := d.OpenFile("f", os.O_RDWR, 0o644)
		_ = f.Truncate(0)
		_, _ = f.WriteAt([]byte("BBBB"), 0)
		_ = f.Close()
		snap, rep := d.CloneAfterPowerLoss(sim.CrashPlan{Keep: 0, Torn: 1})
		if rep.TornIdx >= 0 {
			t.Fatalf("expected torn write blocked by unkept truncate, got %s", rep)
		}
		if got, _ := snap.ReadFile("f"); string(got) != "AAAAAAAAAA" {
			t.Fatalf("got %q, want AAAAAAAAAA", got)
		}

		// 2. Torn scan starts at keep and never re-applies a skipped [0, keep) record.
		d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d2.WriteFile("f", []byte(""), 0o644)
		_ = d2.SyncAll()
		f2, _ := d2.OpenFile("f", os.O_RDWR, 0o644)
		_, _ = f2.WriteAt([]byte("AAAA"), 0)
		_ = f2.Truncate(0)
		_ = f2.Close()
		snap2, rep2 := d2.CloneAfterPowerLoss(sim.CrashPlan{Keep: 2, Skip: 1, Torn: 1})
		if rep2.TornIdx >= 0 {
			t.Fatalf("expected no torn re-application of skipped record, got %s", rep2)
		}
		if got, _ := snap2.ReadFile("f"); len(got) != 0 {
			t.Fatalf("expected empty file, got %q", got)
		}

		// 3. Skipped extending write must not leak its volatile size into a later smaller write.
		d3 := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d3.WriteFile("f", []byte(""), 0o644)
		_ = d3.SyncAll()
		f3, _ := d3.OpenFile("f", os.O_RDWR, 0o644)
		_, _ = f3.WriteAt([]byte("XXXX"), 100)
		_, _ = f3.WriteAt([]byte("A"), 0)
		_ = f3.Close()
		snap3, _ := d3.CloneAfterPowerLoss(sim.CrashPlan{Keep: 2, Skip: 1})
		if got, _ := snap3.ReadFile("f"); string(got) != "A" {
			t.Fatalf("expected size 1 (\"A\"), got len=%d %q", len(got), got)
		}
	})

	t.Run("powerloss_on_dead_disk_preserves_armed_crash_and_stats", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d.WriteFile("a", []byte("durable"), 0o644)
		_ = d.SyncAll()
		_ = d.WriteFile("b", []byte("dirty"), 0o644)
		d.ArmPowerLoss(0, sim.CrashPlan{})
		if err := d.WriteFile("c", []byte("fail"), 0o644); !errors.Is(err, sim.ErrPowerLoss) {
			t.Fatalf("expected ErrPowerLoss, got %v", err)
		}
		if err := d.MkdirAll("/", 0o755); !errors.Is(err, sim.ErrPowerLoss) {
			t.Fatalf("expected MkdirAll(/) to fail with ErrPowerLoss on dead disk, got %v", err)
		}
		stBefore := d.Stats()
		rep := d.PowerLoss(sim.CrashPlan{Keep: 99})
		stAfter := d.Stats()
		if stAfter.PowerLosses != stBefore.PowerLosses || stAfter.DroppedDirtyOps != stBefore.DroppedDirtyOps {
			t.Fatalf("PowerLoss on dead disk double-counted stats: before=%+v after=%+v", stBefore, stAfter)
		}
		if rep.Plan != (sim.CrashPlan{}) {
			t.Fatalf("expected armed CrashPlan{}, got %+v", rep.Plan)
		}
		if _, err := d.Stat("b"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected armed drop-all-dirty to drop b, got %v", err)
		}
	})

	t.Run("custom_mode_readdir_invalidation_close_race_and_fault_edge_cases", func(t *testing.T) {
		// 1. File.Sync() before SyncDir() preserves custom 0o600 permissions.
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16, MaxFiles: 3})
		f, err := d.OpenFile("secret", os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("key"))
		_ = f.Sync()
		_ = f.Close()
		_ = d.SyncDir(".")
		d.PowerLoss(sim.CrashPlan{})
		fi, err := d.Stat("secret")
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
		}

		// 2. MaxFiles enforcement (root + secret + f2 = 3 inodes; f3 fails with ErrNoSpace).
		if err := d.WriteFile("f2", []byte("x"), 0o644); err != nil {
			t.Fatalf("f2: %v", err)
		}
		if err := d.WriteFile("f3", []byte("y"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace from MaxFiles, got %v", err)
		}

		// 3. Cached File.ReadDir still checks bootGen after PowerLoss.
		dirH, err := d.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dirH.ReadDir(1); err != nil {
			t.Fatalf("first ReadDir(1): %v", err)
		}
		d.PowerLoss(sim.CrashPlan{})
		if _, err := dirH.ReadDir(1); !errors.Is(err, sim.ErrFileClosed) {
			t.Fatalf("expected ErrFileClosed on cached ReadDir after PowerLoss, got %v", err)
		}

		// 4. FailNextWrite tornBytes >= len(p) does NOT increment TornWrites; torn < len(p) DOES.
		d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		wf, _ := d2.OpenFile("w", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
		_, _ = wf.Write([]byte("1234"))
		_, _ = wf.Seek(0, io.SeekStart)
		d2.FailNextWrite(0, 0, sim.ErrIO)
		if n, err := wf.Write([]byte("abcd")); n != 0 || !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected 0, ErrIO; got %d, %v", n, err)
		}
		if pos, _ := wf.Seek(0, io.SeekCurrent); pos != 0 {
			t.Fatalf("failed 0-byte append shifted cursor to %d, want 0", pos)
		}
		d2.FailNextWrite(0, 100, sim.ErrIO)
		_, _ = wf.Write([]byte("abcd"))
		if d2.Stats().TornWrites != 0 {
			t.Fatalf("full write should not increment TornWrites, got %d", d2.Stats().TornWrites)
		}
		d2.FailNextWrite(0, 2, sim.ErrIO)
		_, _ = wf.Write([]byte("abcd"))
		if d2.Stats().TornWrites != 1 {
			t.Fatalf("partial torn write should increment TornWrites to 1, got %d", d2.Stats().TornWrites)
		}
		_ = wf.Close()

		// 5. FailNextRead and SetReadOnly.
		d2.FailNextRead(0, sim.ErrIO)
		if _, err := d2.ReadFile("w"); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO from FailNextRead, got %v", err)
		}
		d2.SetReadOnly(true)
		if err := d2.WriteFile("ro", []byte("x"), 0o644); !errors.Is(err, sim.ErrReadOnly) {
			t.Fatalf("expected ErrReadOnly, got %v", err)
		}
		d2.SetReadOnly(false)

		// 6. Concurrent Close vs ReadAt/WriteAt/Truncate/Sync/Stat under -race.
		cf, _ := d2.OpenFile("race", os.O_RDWR|os.O_CREATE, 0o644)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4)
			_, _ = cf.WriteAt([]byte("xy"), 0)
			_, _ = cf.ReadAt(buf, 0)
			_ = cf.Truncate(1)
			_ = cf.Sync()
			_, _ = cf.Stat()
		}()
		go func() {
			defer wg.Done()
			_ = cf.Close()
		}()
		wg.Wait()
	})

	t.Run("disk_actions_literal_zero_bounds_enospc_zero_and_panics", func(t *testing.T) {
		// Literal zero bounds (MaxKeep=0, MaxSkip=0, MaxTorn=0) must always produce DropAllDirty.
		type sut struct{ d *sim.Disk }
		var sawNonZeroPlan bool
		cfg := sim.DiskFaultConfig{
			PowerLossWeight: 1,
			SetENOSPCWeight: 1,
			MaxFreeSectors:  0, // modes: 0=unlimited, 1=0 free sectors
			MaxKeep:         0,
			MaxSkip:         0,
			MaxTorn:         0,
		}
		actions := sim.DiskActions(sim.DiskActionHooks[*sut, struct{}]{
			Disk: func(s *sut) *sim.Disk { return s.d },
			OnModelEvent: func(_ *struct{}, ev sim.DiskActionEvent) error {
				if ev.Kind == sim.DiskActionPowerLoss && ev.Plan != (sim.CrashPlan{}) {
					sawNonZeroPlan = true
				}
				return nil
			},
		}, cfg)
		homun.Check(t, stateful.Property(stateful.Config[*sut, struct{}]{
			NewSUT:   func() *sut { return &sut{d: sim.NewDisk(sim.DiskConfig{SectorSize: 16})} },
			NewModel: func() struct{} { return struct{}{} },
			Actions:  actions,
			MaxSteps: 10,
			CheckInvariant: func(s *sut, _ struct{}) error {
				// When SetENOSPC(free=0sec) runs on an empty disk, Capacity() is 1 (< SectorSize)
				// so any allocation must fail with ErrNoSpace.
				if s.d.UsedBytes() == 0 && s.d.Capacity() > 0 {
					if err := s.d.WriteFile("enospc_probe", []byte("x"), 0o644); !errors.Is(err, sim.ErrNoSpace) {
						return fmt.Errorf("expected ErrNoSpace at free=0sec on empty disk (cap=%d), got %v", s.d.Capacity(), err)
					}
					_ = s.d.Remove("enospc_probe")
				}
				return nil
			},
		}), homun.WithChecks(20), homun.WithSeed(3), homun.WithNoCache())
		if sawNonZeroPlan {
			t.Fatal("expected literal MaxKeep=0/MaxSkip=0/MaxTorn=0 to emit only DropAllDirty plans")
		}

		// Invalid config panics.
		assertPanics := func(name string, fn func()) {
			t.Helper()
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic", name)
				}
			}()
			fn()
		}
		assertPanics("nil Disk hook", func() {
			sim.DiskActions(sim.DiskActionHooks[*sut, struct{}]{}, sim.DefaultDiskFaultConfig())
		})
		assertPanics("negative weight", func() {
			bad := sim.DefaultDiskFaultConfig()
			bad.PowerLossWeight = -1
			sim.DiskActions(sim.DiskActionHooks[*sut, struct{}]{Disk: func(s *sut) *sim.Disk { return s.d }}, bad)
		})
		assertPanics("negative bound", func() {
			bad := sim.DefaultDiskFaultConfig()
			bad.MaxKeep = -1
			sim.DiskActions(sim.DiskActionHooks[*sut, struct{}]{Disk: func(s *sut) *sim.Disk { return s.d }}, bad)
		})
	})

	t.Run("post_fsync_clear_dirty_rename_preserves_tree_invariants", func(t *testing.T) {
		// Case 1: Rename("a/sub","b/sub") dropped by FsyncClearDirty, then Rename("b/sub","c/sub")
		// synced -> must NOT create duplicate-linked inode (a/sub + c/sub) or allow live self-loop.
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16, FsyncFailMode: sim.FsyncClearDirty})
		for _, dir := range []string{"a", "b", "c", "a/sub"} {
			_ = d.Mkdir(dir, 0o755)
		}
		_ = d.SyncAll()
		_ = d.Rename("a/sub", "b/sub")
		d.FailNextSync(0, sim.ErrIO)
		if err := d.SyncDir("a"); !errors.Is(err, sim.ErrIO) {
			t.Fatalf("expected ErrIO, got %v", err)
		}
		if err := d.Rename("b/sub", "c/sub"); err != nil {
			t.Fatalf("Rename(b/sub, c/sub): %v", err)
		}
		_ = d.SyncDir("c")
		d.PowerLoss(sim.CrashPlan{})
		if _, err := d.Stat("a/sub"); err != nil {
			t.Fatalf("expected durable a/sub intact: %v", err)
		}
		if _, err := d.Stat("c/sub"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected c/sub absent (no duplicate-linked inode), got %v", err)
		}

		// Case 2: Rename("a/sub","b/sub") dropped by FsyncClearDirty, then Rename("a","b/sub/a")
		// synced -> must NOT create disconnected cycle a -> sub -> a in durable plane.
		d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16, FsyncFailMode: sim.FsyncClearDirty})
		for _, dir := range []string{"a", "b", "a/sub"} {
			_ = d2.Mkdir(dir, 0o755)
		}
		_ = d2.SyncAll()
		_ = d2.Rename("a/sub", "b/sub")
		d2.FailNextSync(0, sim.ErrIO)
		_ = d2.SyncDir("a")
		if err := d2.Rename("a", "b/sub/a"); err != nil {
			t.Fatalf("Rename(a, b/sub/a): %v", err)
		}
		_ = d2.SyncDir(".")
		d2.PowerLoss(sim.CrashPlan{})
		if _, err := d2.Stat("a/sub"); err != nil {
			t.Fatalf("expected durable a/sub preserved (no disconnected cycle): %v", err)
		}
	})

	t.Run("dead_disk_clone_and_crash_states_match_powerloss_plus_torn_overflow_and_arm_trace", func(t *testing.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
		_ = d.WriteFile("f", []byte("durable"), 0o644)
		_ = d.SyncAll()
		_ = d.WriteFile("dirty", []byte("0123456789abcdefghij"), 0o644)

		// Huge CrashPlan.Torn must not overflow int in computeTornBytes.
		snapBig, repBig := d.CloneAfterPowerLoss(sim.CrashPlan{Keep: 1, Torn: math.MaxInt})
		if repBig.TornBytes != 16 {
			t.Fatalf("huge Torn clamped to %d bytes, want 16", repBig.TornBytes)
		}
		if b, err := snapBig.ReadFile("dirty"); err != nil || len(b) != 20 {
			t.Fatalf("snapBig dirty: len=%d err=%v", len(b), err)
		}

		// ArmPowerLoss records trace event, and while dead, CloneAfterPowerLoss and CrashStates
		// must match PowerLoss exactly.
		d.ArmPowerLoss(0, sim.CrashPlan{})
		if !strings.Contains(d.FormatTrace(), "arm_power_loss") {
			t.Fatalf("expected arm_power_loss trace entry, got:\n%s", d.FormatTrace())
		}
		if err := d.WriteFile("trigger", []byte("x"), 0o644); !errors.Is(err, sim.ErrPowerLoss) {
			t.Fatalf("expected ErrPowerLoss, got %v", err)
		}
		cloneDead, repDead := d.CloneAfterPowerLoss(sim.CrashPlan{Keep: 99})
		if repDead.Plan != (sim.CrashPlan{}) {
			t.Fatalf("CloneAfterPowerLoss on dead disk returned plan %+v, want DropAllDirty", repDead.Plan)
		}
		if _, err := cloneDead.Stat("dirty"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected CloneAfterPowerLoss on dead disk to drop dirty, got %v", err)
		}
		csCount := 0
		for plan, snap := range d.CrashStates(32) {
			csCount++
			if plan != (sim.CrashPlan{}) {
				t.Fatalf("CrashStates on dead disk yielded plan %+v, want DropAllDirty", plan)
			}
			if _, err := snap.Stat("dirty"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("CrashStates on dead disk kept dirty: %v", err)
			}
		}
		if csCount != 1 {
			t.Fatalf("expected CrashStates on dead disk to yield 1 state, got %d", csCount)
		}
	})
}

func TestDiskRemoveAllNonDirAndMissing(t *testing.T) {
	d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
	if err := d.WriteFile("f", []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for _, p := range []string{"f/child", "f/a/b"} {
		err := d.RemoveAll(p)
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("RemoveAll(%q) err = %v, want syscall.ENOTDIR", p, err)
		}
	}
	if err := d.RemoveAll("missing/child"); err != nil {
		t.Fatalf("RemoveAll(\"missing/child\") err = %v, want nil", err)
	}
	if got, err := d.ReadFile("f"); err != nil || string(got) != "file" {
		t.Fatalf("file f altered: got %q err=%v", got, err)
	}
}

func TestDiskFailNextWriteWithENOSPCStats(t *testing.T) {
	// CapacityBytes (8) < SectorSize (16) so allocating the first sector fails with ErrNoSpace (0 bytes written).
	d := sim.NewDisk(sim.DiskConfig{SectorSize: 16, CapacityBytes: 8})
	f, err := d.OpenFile("w", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer f.Close()

	d.FailNextWrite(0, 4, sim.ErrIO)
	n, err := f.Write([]byte("abcdefgh"))
	if n != 0 || !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("Write = (%d, %v), want (0, ErrNoSpace)", n, err)
	}
	st := d.Stats()
	if st.InjectedErrors != 1 {
		t.Fatalf("InjectedErrors = %d, want 1 (no double-count)", st.InjectedErrors)
	}
	if st.TornWrites != 0 {
		t.Fatalf("TornWrites = %d, want 0 when ErrNoSpace rejects all bytes", st.TornWrites)
	}

	// With sufficient capacity, FailNextWrite torn write still counts TornWrites == 1.
	d2 := sim.NewDisk(sim.DiskConfig{SectorSize: 16, CapacityBytes: 64})
	f2, err := d2.OpenFile("w", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("OpenFile d2: %v", err)
	}
	defer f2.Close()

	d2.FailNextWrite(0, 4, sim.ErrIO)
	n, err = f2.Write([]byte("abcdefgh"))
	if n != 4 || !errors.Is(err, sim.ErrIO) {
		t.Fatalf("d2 Write = (%d, %v), want (4, ErrIO)", n, err)
	}
	st2 := d2.Stats()
	if st2.InjectedErrors != 1 || st2.TornWrites != 1 {
		t.Fatalf("d2 stats = %+v, want InjectedErrors=1 TornWrites=1", st2)
	}
}
