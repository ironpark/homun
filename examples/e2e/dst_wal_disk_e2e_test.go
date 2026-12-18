package e2e_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// End-to-End Example 4: Crash-Consistent Disk-Backed WAL + Checkpoint KV Engine
//
// Demonstrates production zero-leak storage DST using sim.Disk:
//   - Production engine depends ONLY on tiny local kvDisk/kvFile interfaces (zero homun imports)
//   - Test adapter (~30 lines) binds *sim.Disk and *sim.File to kvDisk/kvFile
//   - Fixed engine passes sim.DiskActions + bounded-exhaustive disk.CrashStates(32) oracle
//   - 4 realistic seeded bugs are each caught, shrunk (ShrinkConverged), and strictly replayed:
//       1. bugMissingSyncDir       — Checkpoint forgets SyncDir(".") after Rename
//       2. bugRenameBeforeFsync    — Checkpoint renames ckpt.tmp before tmp.Sync()
//       3. bugIgnoreFsyncError     — Put ignores wal.Sync() EIO under FsyncClearDirty
//       4. bugTruncateBeforeSyncDir — Checkpoint truncates WAL BEFORE SyncDir(".") (caught via ArmPowerLoss)
// ============================================================================

type kvFile interface {
	io.ReadWriteCloser
	Sync() error
	Truncate(size int64) error
}

type kvDisk interface {
	OpenFile(name string, flag int, perm fs.FileMode) (kvFile, error)
	ReadFile(name string) ([]byte, error)
	Rename(oldpath, newpath string) error
	Remove(name string) error
	SyncDir(name string) error
}

// Test-side adapter binding *sim.Disk to the production kvDisk interface.
type simDiskAdapter struct{ d *sim.Disk }

func (a simDiskAdapter) OpenFile(name string, flag int, perm fs.FileMode) (kvFile, error) {
	return a.d.OpenFile(name, flag, perm)
}
func (a simDiskAdapter) ReadFile(name string) ([]byte, error) { return a.d.ReadFile(name) }
func (a simDiskAdapter) Rename(oldpath, newpath string) error { return a.d.Rename(oldpath, newpath) }
func (a simDiskAdapter) Remove(name string) error             { return a.d.Remove(name) }
func (a simDiskAdapter) SyncDir(name string) error            { return a.d.SyncDir(name) }

type diskKVBug uint8

const (
	diskBugNone diskKVBug = iota
	diskBugMissingSyncDir
	diskBugRenameBeforeFsync
	diskBugIgnoreFsyncError
	diskBugTruncateBeforeSyncDir
)

// diskKV is a minimal crash-consistent KV engine storing a CRC32-framed WAL ("wal.log")
// and an atomically-replaced CRC32-framed checkpoint ("ckpt.dat").
type diskKV struct {
	fs          kvDisk
	bug         diskKVBug
	data        map[string]string
	seq         uint64
	walPoisoned bool // set on WAL write/sync failure (Linux fsyncgate / torn tail); cleared by Checkpoint
}

func openDiskKV(d kvDisk, bug diskKVBug) (*diskKV, error) {
	kv := &diskKV{
		fs:   d,
		bug:  bug,
		data: make(map[string]string),
	}
	if err := kv.recover(); err != nil {
		return nil, err
	}
	return kv, nil
}

func encodeCheckpoint(m map[string]string) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var body bytes.Buffer
	var cnt [4]byte
	binary.LittleEndian.PutUint32(cnt[:], uint32(len(keys)))
	body.Write(cnt[:])
	for _, k := range keys {
		v := m[k]
		var lens [4]byte
		binary.LittleEndian.PutUint16(lens[0:2], uint16(len(k)))
		binary.LittleEndian.PutUint16(lens[2:4], uint16(len(v)))
		body.Write(lens[:])
		body.WriteString(k)
		body.WriteString(v)
	}
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(body.Bytes()))
	body.Write(crc[:])
	return body.Bytes()
}

func decodeCheckpoint(raw []byte) (map[string]string, error) {
	if len(raw) < 8 {
		return nil, fmt.Errorf("corrupt/empty checkpoint (len=%d)", len(raw))
	}
	payload := raw[:len(raw)-4]
	wantCRC := binary.LittleEndian.Uint32(raw[len(raw)-4:])
	if crc32.ChecksumIEEE(payload) != wantCRC {
		return nil, errors.New("checkpoint CRC mismatch")
	}
	cnt := int(binary.LittleEndian.Uint32(payload[0:4]))
	pos := 4
	out := make(map[string]string, cnt)
	for range cnt {
		if pos+4 > len(payload) {
			return nil, errors.New("truncated checkpoint entry header")
		}
		kl := int(binary.LittleEndian.Uint16(payload[pos : pos+2]))
		vl := int(binary.LittleEndian.Uint16(payload[pos+2 : pos+4]))
		pos += 4
		if pos+kl+vl > len(payload) {
			return nil, errors.New("truncated checkpoint entry body")
		}
		out[string(payload[pos:pos+kl])] = string(payload[pos+kl : pos+kl+vl])
		pos += kl + vl
	}
	return out, nil
}

func replayWALWithValidOffset(raw []byte, dst map[string]string) int64 {
	pos := 0
	for pos+13 <= len(raw) {
		klen := int(binary.LittleEndian.Uint16(raw[pos+9 : pos+11]))
		vlen := int(binary.LittleEndian.Uint16(raw[pos+11 : pos+13]))
		frameLen := 13 + klen + vlen + 4
		if pos+frameLen > len(raw) {
			break
		}
		payload := raw[pos : pos+13+klen+vlen]
		wantCRC := binary.LittleEndian.Uint32(raw[pos+13+klen+vlen : pos+frameLen])
		if crc32.ChecksumIEEE(payload) != wantCRC {
			break
		}
		op := walOp(raw[pos+8])
		key := string(raw[pos+13 : pos+13+klen])
		val := string(raw[pos+13+klen : pos+13+klen+vlen])
		if op == walOpPut {
			dst[key] = val
		}
		pos += frameLen
	}
	return int64(pos)
}

func (kv *diskKV) recover() error {
	kv.data = make(map[string]string)
	kv.walPoisoned = false
	if ckptRaw, err := kv.fs.ReadFile("ckpt.dat"); err == nil {
		m, derr := decodeCheckpoint(ckptRaw)
		if derr != nil {
			return derr
		}
		kv.data = m
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if walRaw, err := kv.fs.ReadFile("wal.log"); err == nil {
		validLen := replayWALWithValidOffset(walRaw, kv.data)
		if validLen < int64(len(walRaw)) {
			// Torn WAL tail detected: must compact/reset WAL before appending new frames.
			kv.walPoisoned = true
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (kv *diskKV) Put(key, val string) error {
	if kv.walPoisoned {
		if err := kv.Checkpoint(); err != nil {
			return err
		}
	}
	f, err := kv.fs.OpenFile("wal.log", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	kv.seq++
	frame := encodeWALFrame(kv.seq, walOpPut, key, val)
	if _, err := f.Write(frame); err != nil {
		_ = f.Close()
		kv.walPoisoned = true
		return err
	}
	syncErr := f.Sync()
	_ = f.Close()
	if syncErr != nil && kv.bug != diskBugIgnoreFsyncError {
		kv.walPoisoned = true
		return syncErr
	}
	if err := kv.fs.SyncDir("."); err != nil {
		kv.walPoisoned = true
		return err
	}
	kv.data[key] = val
	return nil
}

func (kv *diskKV) Checkpoint() error {
	tmp, err := kv.fs.OpenFile("ckpt.tmp", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := tmp.Write(encodeCheckpoint(kv.data)); err != nil {
		_ = tmp.Close()
		return err
	}
	if kv.bug != diskBugRenameBeforeFsync {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := kv.fs.Rename("ckpt.tmp", "ckpt.dat"); err != nil {
		return err
	}

	resetWAL := func() error {
		if kv.walPoisoned {
			// A previous WAL write/sync or SyncDir failed (FsyncClearDirty may have cleared
			// dirty data pages or the wal.log dirent). Recreate wal.log fresh and sync both
			// inode and parent dir now that ckpt.dat is durable.
			_ = kv.fs.Remove("wal.log")
			w, err := kv.fs.OpenFile("wal.log", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			serr := w.Sync()
			_ = w.Close()
			if serr != nil {
				return serr
			}
			if err := kv.fs.SyncDir("."); err != nil {
				return err
			}
			kv.walPoisoned = false
			return nil
		}
		w, err := kv.fs.OpenFile("wal.log", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			kv.walPoisoned = true
			return err
		}
		serr := w.Sync()
		_ = w.Close()
		if serr != nil {
			kv.walPoisoned = true
			return serr
		}
		if kv.bug != diskBugMissingSyncDir && kv.bug != diskBugTruncateBeforeSyncDir {
			if err := kv.fs.SyncDir("."); err != nil {
				kv.walPoisoned = true
				return err
			}
		}
		return nil
	}

	if kv.bug == diskBugTruncateBeforeSyncDir {
		// Buggy order: truncates durable WAL BEFORE SyncDir makes renamed ckpt.dat durable!
		if err := resetWAL(); err != nil {
			return err
		}
		return kv.fs.SyncDir(".")
	}

	if kv.bug != diskBugMissingSyncDir {
		if err := kv.fs.SyncDir("."); err != nil {
			kv.walPoisoned = true
			return err
		}
	}
	return resetWAL()
}

type diskKVHarness struct {
	disk *sim.Disk
	kv   *diskKV
	bug  diskKVBug
}

func newDiskKVHarness(bug diskKVBug) *diskKVHarness {
	d := sim.NewDisk(sim.DiskConfig{
		SectorSize:    16,
		FsyncFailMode: sim.FsyncClearDirty,
	})
	kv, err := openDiskKV(simDiskAdapter{d: d}, bug)
	if err != nil {
		panic(err)
	}
	return &diskKVHarness{disk: d, kv: kv, bug: bug}
}

func (h *diskKVHarness) rebootAndRecover(plan sim.CrashPlan) (string, error) {
	var desc string
	if h.disk.IsDead() {
		h.disk.Reboot()
		desc = "reboot-armed"
	} else {
		desc = h.disk.PowerLoss(plan).String()
	}
	kv, err := openDiskKV(simDiskAdapter{d: h.disk}, h.bug)
	if err != nil {
		return desc, err
	}
	h.kv = kv
	return desc, nil
}

// diskKVModel tracks both definitely-committed writes (`committed`) and any in-flight/unacked
// writes that may have partially persisted (`possible`) so prefix/torn recovery never causes
// false positives on unacked writes while strictly forbidding any lost committed write.
type diskKVModel struct {
	committed map[string]string
	possible  map[string]map[string]bool // key -> set of allowed values (committed + attempted)
}

func newDiskKVModel() diskKVModel {
	return diskKVModel{
		committed: make(map[string]string),
		possible:  make(map[string]map[string]bool),
	}
}

func (m *diskKVModel) recordAttempt(k, v string, ok bool) {
	if m.possible[k] == nil {
		m.possible[k] = make(map[string]bool)
		if old, exists := m.committed[k]; exists {
			m.possible[k][old] = true
		}
	}
	m.possible[k][v] = true
	if ok {
		m.committed[k] = v
		// Once Put succeeded and synced, earlier values are superseded; keep committed value.
		m.possible[k] = map[string]bool{v: true}
	}
}

func (m diskKVModel) verifyRecovered(actual map[string]string) error {
	// Every committed key must exist and have a valid value (either committed or a subsequent attempted value).
	for k, want := range m.committed {
		got, exists := actual[k]
		if !exists {
			return fmt.Errorf("lost committed key %q (want %q)", k, want)
		}
		allowed := m.possible[k]
		if got != want && !allowed[got] {
			return fmt.Errorf("key %q corrupted: got %q, want %q", k, got, want)
		}
	}
	// Any extra key present must have been attempted.
	for k, got := range actual {
		if _, isCommitted := m.committed[k]; isCommitted {
			continue
		}
		if !m.possible[k][got] {
			return fmt.Errorf("unexpected phantom key %q=%q", k, got)
		}
	}
	return nil
}

func buildDiskKVStatefulConfig(bug diskKVBug, faultCfg sim.DiskFaultConfig, checkCrashStates bool) stateful.Config[*diskKVHarness, diskKVModel] {
	type putArg struct{ K, V string }
	putGen := homun.Custom(func(s *homun.Source) putArg {
		return putArg{
			K: s.Draw(gen.OneOf("k1", "k2", "k3")),
			V: s.Draw(gen.OneOf("v1", "v2", "v3")),
		}
	})

	type putRes struct {
		OK         bool
		RecoverErr string
	}
	type ckptRes struct {
		OK         bool
		RecoverErr string
	}

	actions := []stateful.ActionSpec[*diskKVHarness, diskKVModel]{
		stateful.StaticRule(
			"Put",
			5,
			putGen,
			func(h *diskKVHarness, arg putArg) putRes {
				err := h.kv.Put(arg.K, arg.V)
				if errors.Is(err, sim.ErrPowerLoss) {
					_, rerr := h.rebootAndRecover(sim.CrashPlan{})
					if rerr != nil {
						return putRes{RecoverErr: rerr.Error()}
					}
					return putRes{OK: false}
				}
				return putRes{OK: err == nil}
			},
			func(m *diskKVModel, arg putArg, res putRes) error {
				if res.RecoverErr != "" {
					return fmt.Errorf("recovery failed after Put power loss: %s", res.RecoverErr)
				}
				m.recordAttempt(arg.K, arg.V, res.OK)
				return nil
			},
			stateful.RuleOpts[diskKVModel, putArg]{
				Format: func(arg putArg) string { return fmt.Sprintf("Put(%q, %q)", arg.K, arg.V) },
			},
		),
		stateful.StaticRule(
			"Checkpoint",
			3,
			gen.Const(struct{}{}),
			func(h *diskKVHarness, _ struct{}) ckptRes {
				err := h.kv.Checkpoint()
				if errors.Is(err, sim.ErrPowerLoss) {
					_, rerr := h.rebootAndRecover(sim.CrashPlan{})
					if rerr != nil {
						return ckptRes{RecoverErr: rerr.Error()}
					}
					return ckptRes{OK: false}
				}
				return ckptRes{OK: err == nil}
			},
			func(_ *diskKVModel, _ struct{}, res ckptRes) error {
				if res.RecoverErr != "" {
					return fmt.Errorf("recovery failed after Checkpoint power loss: %s", res.RecoverErr)
				}
				return nil
			},
			stateful.RuleOpts[diskKVModel, struct{}]{
				Format: func(struct{}) string { return "Checkpoint()" },
			},
		),
	}

	diskRules := sim.DiskActions(sim.DiskActionHooks[*diskKVHarness, diskKVModel]{
		Disk: func(h *diskKVHarness) *sim.Disk { return h.disk },
		OnPowerLoss: func(h *diskKVHarness, plan sim.CrashPlan) string {
			desc, err := h.rebootAndRecover(plan)
			if err != nil {
				return "RECOVER_ERR:" + err.Error()
			}
			return desc
		},
		OnModelEvent: func(m *diskKVModel, ev sim.DiskActionEvent) error {
			if ev.Kind == sim.DiskActionPowerLoss && strings.HasPrefix(ev.Detail, "RECOVER_ERR:") {
				return errors.New(ev.Detail)
			}
			return nil
		},
	}, faultCfg)
	actions = append(actions, diskRules...)

	return stateful.Config[*diskKVHarness, diskKVModel]{
		NewSUT:   func() *diskKVHarness { return newDiskKVHarness(bug) },
		NewModel: newDiskKVModel,
		Actions:  actions,
		MaxSteps: 20,
		CheckInvariant: func(h *diskKVHarness, m diskKVModel) error {
			if err := m.verifyRecovered(h.kv.data); err != nil {
				return fmt.Errorf("live state violation: %w", err)
			}
			if checkCrashStates && !h.disk.IsDead() {
				for plan, snap := range h.disk.CrashStates(32) {
					recKV, err := openDiskKV(simDiskAdapter{d: snap}, h.bug)
					if err != nil {
						return fmt.Errorf("crash-state oracle (%s) recovery error: %w", plan, err)
					}
					if err := m.verifyRecovered(recKV.data); err != nil {
						return fmt.Errorf("crash-state oracle (%s) violation: %w", plan, err)
					}
				}
			}
			return nil
		},
	}
}

func TestE2E_DiskKV_FixedPassesDSTAndCrashOracle(t *testing.T) {
	faultCfg := sim.DefaultDiskFaultConfig()
	homun.Check(t, stateful.Property(buildDiskKVStatefulConfig(diskBugNone, faultCfg, true)),
		homun.WithChecks(120),
		homun.WithSeed(101),
		homun.WithNoCache(),
	)
}

func TestE2E_DiskKV_SeededBugsConvergeAndReplay(t *testing.T) {
	cases := []struct {
		name          string
		bug           diskKVBug
		faultCfg      func() sim.DiskFaultConfig
		oracle        bool
		seed          uint64
		wantErrSubstr string
	}{
		{
			name: "missing_syncdir_after_rename",
			bug:  diskBugMissingSyncDir,
			faultCfg: func() sim.DiskFaultConfig {
				return sim.DiskFaultConfig{PowerLossWeight: 3, MaxKeep: 0, MaxSkip: 0, MaxTorn: 0}
			},
			oracle:        false,
			seed:          11,
			wantErrSubstr: "lost committed key",
		},
		{
			name: "rename_before_fsync_tmp",
			bug:  diskBugRenameBeforeFsync,
			faultCfg: func() sim.DiskFaultConfig {
				return sim.DiskFaultConfig{PowerLossWeight: 3, MaxKeep: 0, MaxSkip: 0, MaxTorn: 0}
			},
			oracle:        false,
			seed:          13,
			wantErrSubstr: "corrupt/empty checkpoint",
		},
		{
			name: "ignored_fsync_error_clear_dirty",
			bug:  diskBugIgnoreFsyncError,
			faultCfg: func() sim.DiskFaultConfig {
				return sim.DiskFaultConfig{
					FailNextSyncWeight: 3,
					PowerLossWeight:    3,
					MaxCountdown:       2,
				}
			},
			oracle:        false,
			seed:          17,
			wantErrSubstr: "lost committed key",
		},
		{
			name: "intra_op_truncate_before_syncdir",
			bug:  diskBugTruncateBeforeSyncDir,
			faultCfg: func() sim.DiskFaultConfig {
				return sim.DiskFaultConfig{
					ArmPowerLossWeight: 4,
					MaxCountdown:       6,
					MaxKeep:            0,
					MaxSkip:            0,
					MaxTorn:            0,
				}
			},
			oracle:        false,
			seed:          19,
			wantErrSubstr: "lost committed key",
		},
	}

	// Subprocess helper mode for strict homun.Replay verification of buggy cases.
	if bugName := os.Getenv("HOMUN_E2E_DISK_REPLAY_BUG"); bugName != "" {
		tok := os.Getenv("HOMUN_E2E_DISK_REPLAY_TOK")
		for _, tc := range cases {
			if tc.name == bugName {
				propID := "e2e_disk_kv_" + tc.name
				prop := stateful.Property(buildDiskKVStatefulConfig(tc.bug, tc.faultCfg(), tc.oracle))
				homun.Replay(t, tok, prop, homun.WithPropID(propID))
				return
			}
		}
		t.Fatalf("unknown HOMUN_E2E_DISK_REPLAY_BUG=%q", bugName)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			propID := "e2e_disk_kv_" + tc.name
			prop := stateful.Property(buildDiskKVStatefulConfig(tc.bug, tc.faultCfg(), tc.oracle))
			res := homun.Run(propID, prop,
				homun.WithChecks(150),
				homun.WithSeed(tc.seed),
				homun.WithMaxShrinks(400),
			)
			if res.Passed {
				t.Fatalf("expected seeded bug %s to fail, but passed!", tc.name)
			}
			if res.ShrinkStatus != "converged" {
				t.Fatalf("expected ShrinkStatus=converged for %s, got %q\n%s", tc.name, res.ShrinkStatus, res.FailureReport)
			}
			if res.Replay == "" {
				t.Fatalf("expected non-empty Replay token for %s", tc.name)
			}

			if !strings.Contains(res.FailureReport, tc.wantErrSubstr) {
				t.Fatalf("expected failure report for %s to contain %q, got:\n%s", tc.name, tc.wantErrSubstr, res.FailureReport)
			}

			// 1. Strict Replay of the exact shrunk token MUST reproduce the exact failure class on the buggy engine.
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2E_DiskKV_SeededBugsConvergeAndReplay$")
			cmd.Env = sanitizedDSTSubprocessEnv(
				"HOMUN_E2E_DISK_REPLAY_BUG="+tc.name,
				"HOMUN_E2E_DISK_REPLAY_TOK="+res.Replay,
				"CI=true",
			)
			outBytes, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected strict Replay of %s to reproduce failure for %s, but passed:\n%s", res.Replay, tc.name, string(outBytes))
			}
			if !strings.Contains(string(outBytes), tc.wantErrSubstr) {
				t.Fatalf("expected strict Replay for %s to contain %q, got:\n%s", tc.name, tc.wantErrSubstr, string(outBytes))
			}

			// 2. Strict Replay of the exact SAME token MUST PASS on the fixed engine.
			fixedProp := stateful.Property(buildDiskKVStatefulConfig(diskBugNone, tc.faultCfg(), tc.oracle))
			homun.Replay(t, res.Replay, fixedProp, homun.WithPropID(propID))

			t.Logf("[%s] converged in %d shrink evals (replay=%s)", tc.name, res.ShrinkRuns, res.Replay)
		})
	}
}
