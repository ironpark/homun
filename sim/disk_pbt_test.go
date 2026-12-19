package sim_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

type diskModel struct {
	files        map[string][]byte
	dirs         map[string]bool
	durableFiles map[string][]byte
	durableDirs  map[string]bool
}

func newDiskModel() diskModel {
	return diskModel{
		files:        make(map[string][]byte),
		dirs:         map[string]bool{".": true},
		durableFiles: make(map[string][]byte),
		durableDirs:  map[string]bool{".": true},
	}
}

func cloneFileMap(src map[string][]byte) map[string][]byte {
	dst := make(map[string][]byte, len(src))
	for k, v := range src {
		if v == nil {
			dst[k] = []byte{}
		} else {
			dst[k] = slices.Clone(v)
		}
	}
	return dst
}

func cloneDirMap(src map[string]bool) map[string]bool {
	return maps.Clone(src)
}

func splitParent(p string) string {
	dir := path.Dir(p)
	if dir == "" {
		return "."
	}
	return dir
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func expectedFSPaths(files map[string][]byte, dirs map[string]bool) []string {
	out := make([]string, 0, len(files)+len(dirs))
	for p := range files {
		out = append(out, p)
	}
	for p := range dirs {
		if p != "." {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func dirHasChildren(files map[string][]byte, dirs map[string]bool, dir string) bool {
	prefix := dir + "/"
	for p := range files {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	for p := range dirs {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func verifyDiskMatchesModel(d *sim.Disk, files map[string][]byte, dirs map[string]bool) error {
	wantPaths := sortedKeys(files)
	gotPaths := d.FilePaths()
	if !slices.Equal(gotPaths, wantPaths) {
		return fmt.Errorf("FilePaths() = %v, want %v", gotPaths, wantPaths)
	}

	// Verify every file via ReadFile and Stat.
	for _, p := range wantPaths {
		wantData := files[p]
		gotData, err := d.ReadFile(p)
		if err != nil {
			return fmt.Errorf("ReadFile(%q): unexpected error %v", p, err)
		}
		if !bytes.Equal(gotData, wantData) {
			return fmt.Errorf("ReadFile(%q) = %x (len %d), want %x (len %d)", p, gotData, len(gotData), wantData, len(wantData))
		}
		info, err := d.Stat(p)
		if err != nil {
			return fmt.Errorf("Stat(%q): unexpected error %v", p, err)
		}
		if info.IsDir() {
			return fmt.Errorf("Stat(%q): IsDir()=true, want false", p)
		}
		if info.Size() != int64(len(wantData)) {
			return fmt.Errorf("Stat(%q): Size()=%d, want %d", p, info.Size(), len(wantData))
		}
		if info.Name() != path.Base(p) {
			return fmt.Errorf("Stat(%q): Name()=%q, want %q", p, info.Name(), path.Base(p))
		}
	}

	// Verify every directory via Stat and ReadDir.
	wantDirs := sortedKeys(dirs)
	for _, dir := range wantDirs {
		info, err := d.Stat(dir)
		if err != nil {
			return fmt.Errorf("Stat(dir %q): unexpected error %v", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("Stat(dir %q): IsDir()=false, want true", dir)
		}

		expected := make(map[string]bool) // child base -> isDir
		for f := range files {
			if splitParent(f) == dir {
				expected[path.Base(f)] = false
			}
		}
		for sub := range dirs {
			if sub != "." && splitParent(sub) == dir {
				expected[path.Base(sub)] = true
			}
		}
		wantNames := sortedKeys(expected)

		entries, err := d.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("ReadDir(%q): unexpected error %v", dir, err)
		}
		if len(entries) != len(wantNames) {
			return fmt.Errorf("ReadDir(%q): len=%d, want %d (%v)", dir, len(entries), len(wantNames), wantNames)
		}
		for i, ent := range entries {
			if ent.Name() != wantNames[i] {
				return fmt.Errorf("ReadDir(%q)[%d].Name()=%q, want %q", dir, i, ent.Name(), wantNames[i])
			}
			wantIsDir := expected[ent.Name()]
			if ent.IsDir() != wantIsDir {
				return fmt.Errorf("ReadDir(%q)[%q].IsDir()=%v, want %v", dir, ent.Name(), ent.IsDir(), wantIsDir)
			}
			if !wantIsDir {
				childPath := ent.Name()
				if dir != "." {
					childPath = dir + "/" + ent.Name()
				}
				eInfo, err := ent.Info()
				if err != nil {
					return fmt.Errorf("ReadDir(%q)[%q].Info(): %v", dir, ent.Name(), err)
				}
				if eInfo.Size() != int64(len(files[childPath])) {
					return fmt.Errorf("ReadDir(%q)[%q].Size()=%d, want %d", dir, ent.Name(), eInfo.Size(), len(files[childPath]))
				}
			}
		}
	}
	return nil
}

func TestDiskStatefulPOSIXAndCrashConsistencyPBT(t *testing.T) {
	segGen := gen.OneOf("a", "b", "c", "d")
	pathGen := homun.Custom(func(s *homun.Source) string {
		depth := s.Draw(gen.IntRange(1, 3))
		parts := make([]string, depth)
		for i := range depth {
			parts[i] = s.Draw(segGen)
		}
		return strings.Join(parts, "/")
	})

	type writeFileArgs struct {
		Path string
		Data []byte
	}
	writeFileGen := homun.Custom(func(s *homun.Source) writeFileArgs {
		return writeFileArgs{
			Path: s.Draw(pathGen),
			Data: s.Draw(gen.Bytes(0, 72)),
		}
	})

	type openEditArgs struct {
		Path       string
		WriteAtOff int64
		WriteAtBuf []byte
		SeekWhence int
		SeekOff    int64
		WriteBuf   []byte
		DoTrunc    bool
		TruncSize  int64
	}
	openEditGen := homun.Custom(func(s *homun.Source) openEditArgs {
		return openEditArgs{
			Path:       s.Draw(pathGen),
			WriteAtOff: s.Draw(gen.IntRange[int64](0, 80)),
			WriteAtBuf: s.Draw(gen.Bytes(0, 48)),
			SeekWhence: s.Draw(gen.OneOf(io.SeekStart, io.SeekCurrent, io.SeekEnd)),
			SeekOff:    s.Draw(gen.IntRange[int64](-12, 64)),
			WriteBuf:   s.Draw(gen.Bytes(0, 40)),
			DoTrunc:    s.Draw(gen.Bool()),
			TruncSize:  s.Draw(gen.IntRange[int64](0, 80)),
		}
	})
	type openEditRes struct {
		openErr    error
		writeAtN   int
		writeAtErr error
		seekPos    int64
		seekErr    error
		writeN     int
		writeErr   error
		truncErr   error
		statSize   int64
		statErr    error
		closeErr   error
	}

	type renameArgs struct {
		Old string
		New string
	}
	renameGen := homun.Custom(func(s *homun.Source) renameArgs {
		return renameArgs{
			Old: s.Draw(pathGen),
			New: s.Draw(pathGen),
		}
	})

	writeFileRule := stateful.Rule("WriteFile", 4,
		func(_ diskModel) homun.Gen[writeFileArgs] { return writeFileGen },
		func(d *sim.Disk, a writeFileArgs) error {
			return d.WriteFile(a.Path, a.Data, 0o644)
		},
		func(m *diskModel, a writeFileArgs, err error) error {
			if m.dirs[a.Path] {
				if !errors.Is(err, fs.ErrInvalid) {
					return fmt.Errorf("WriteFile on dir %q = %v, want fs.ErrInvalid", a.Path, err)
				}
				return nil
			}
			if !m.dirs[splitParent(a.Path)] {
				if !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("WriteFile missing parent %q = %v, want fs.ErrNotExist", a.Path, err)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("WriteFile(%q): unexpected error %v", a.Path, err)
			}
			m.files[a.Path] = slices.Clone(a.Data)
			return nil
		},
		stateful.RuleOpts[diskModel, writeFileArgs]{
			CloneArgs: func(a writeFileArgs) writeFileArgs {
				a.Data = slices.Clone(a.Data)
				return a
			},
		},
	)

	openEditRule := stateful.Rule("OpenEdit", 4,
		func(_ diskModel) homun.Gen[openEditArgs] { return openEditGen },
		func(d *sim.Disk, a openEditArgs) openEditRes {
			var res openEditRes
			f, err := d.OpenFile(a.Path, os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				res.openErr = err
				return res
			}
			res.writeAtN, res.writeAtErr = f.WriteAt(a.WriteAtBuf, a.WriteAtOff)
			res.seekPos, res.seekErr = f.Seek(a.SeekOff, a.SeekWhence)
			res.writeN, res.writeErr = f.Write(a.WriteBuf)
			if a.DoTrunc {
				res.truncErr = f.Truncate(a.TruncSize)
			}
			info, statErr := f.Stat()
			res.statErr = statErr
			if statErr == nil {
				res.statSize = info.Size()
			}
			res.closeErr = f.Close()
			return res
		},
		func(m *diskModel, a openEditArgs, res openEditRes) error {
			if m.dirs[a.Path] {
				if !errors.Is(res.openErr, fs.ErrInvalid) {
					return fmt.Errorf("OpenFile(RDWR|CREATE) on dir %q = %v, want fs.ErrInvalid", a.Path, res.openErr)
				}
				return nil
			}
			_, exists := m.files[a.Path]
			if !exists && !m.dirs[splitParent(a.Path)] {
				if !errors.Is(res.openErr, fs.ErrNotExist) {
					return fmt.Errorf("OpenFile missing parent %q = %v, want fs.ErrNotExist", a.Path, res.openErr)
				}
				return nil
			}
			if res.openErr != nil {
				return fmt.Errorf("OpenFile(%q): unexpected error %v", a.Path, res.openErr)
			}

			buf := slices.Clone(m.files[a.Path])
			curOff := int64(0)

			// WriteAt does not advance cursor; 0-byte WriteAt does not extend size.
			if res.writeAtErr != nil || res.writeAtN != len(a.WriteAtBuf) {
				return fmt.Errorf("WriteAt(%q, off=%d, len=%d) = (%d, %v)", a.Path, a.WriteAtOff, len(a.WriteAtBuf), res.writeAtN, res.writeAtErr)
			}
			if len(a.WriteAtBuf) > 0 {
				end := int(a.WriteAtOff) + len(a.WriteAtBuf)
				if end > len(buf) {
					grown := make([]byte, end)
					copy(grown, buf)
					buf = grown
				}
				copy(buf[a.WriteAtOff:], a.WriteAtBuf)
			}

			// Seek
			var base int64
			switch a.SeekWhence {
			case io.SeekStart:
				base = 0
			case io.SeekCurrent:
				base = curOff
			case io.SeekEnd:
				base = int64(len(buf))
			}
			if base+a.SeekOff < 0 {
				if !errors.Is(res.seekErr, fs.ErrInvalid) {
					return fmt.Errorf("Seek(%q, off=%d, whence=%d) = (%d, %v), want fs.ErrInvalid", a.Path, a.SeekOff, a.SeekWhence, res.seekPos, res.seekErr)
				}
			} else {
				if res.seekErr != nil || res.seekPos != base+a.SeekOff {
					return fmt.Errorf("Seek(%q, off=%d, whence=%d) = (%d, %v), want (%d, nil)", a.Path, a.SeekOff, a.SeekWhence, res.seekPos, res.seekErr, base+a.SeekOff)
				}
				curOff = base + a.SeekOff
			}

			// Write at cursor
			if res.writeErr != nil || res.writeN != len(a.WriteBuf) {
				return fmt.Errorf("Write(%q, len=%d) = (%d, %v)", a.Path, len(a.WriteBuf), res.writeN, res.writeErr)
			}
			if len(a.WriteBuf) > 0 {
				end := int(curOff) + len(a.WriteBuf)
				if end > len(buf) {
					grown := make([]byte, end)
					copy(grown, buf)
					buf = grown
				}
				copy(buf[curOff:], a.WriteBuf)
				curOff += int64(len(a.WriteBuf))
			}

			// Optional Truncate
			if a.DoTrunc {
				if res.truncErr != nil {
					return fmt.Errorf("Truncate(%q, %d): %v", a.Path, a.TruncSize, res.truncErr)
				}
				ts := int(a.TruncSize)
				if ts < len(buf) {
					buf = buf[:ts]
				} else if ts > len(buf) {
					grown := make([]byte, ts)
					copy(grown, buf)
					buf = grown
				}
			}

			if res.statErr != nil || res.statSize != int64(len(buf)) {
				return fmt.Errorf("File.Stat(%q) = (size=%d, err=%v), want size=%d", a.Path, res.statSize, res.statErr, len(buf))
			}
			if res.closeErr != nil {
				return fmt.Errorf("Close(%q): %v", a.Path, res.closeErr)
			}

			if buf == nil {
				buf = []byte{}
			}
			m.files[a.Path] = buf
			return nil
		},
		stateful.RuleOpts[diskModel, openEditArgs]{
			CloneArgs: func(a openEditArgs) openEditArgs {
				a.WriteAtBuf = slices.Clone(a.WriteAtBuf)
				a.WriteBuf = slices.Clone(a.WriteBuf)
				return a
			},
		},
	)

	mkdirAllRule := stateful.StaticRule("MkdirAll", 3, pathGen,
		func(d *sim.Disk, p string) error {
			return d.MkdirAll(p, 0o755)
		},
		func(m *diskModel, p string, err error) error {
			parts := strings.Split(p, "/")
			cur := ""
			var toAdd []string
			for _, part := range parts {
				if cur == "" {
					cur = part
				} else {
					cur += "/" + part
				}
				if _, isFile := m.files[cur]; isFile {
					if !errors.Is(err, fs.ErrExist) {
						return fmt.Errorf("MkdirAll(%q) hit file %q: err=%v, want fs.ErrExist", p, cur, err)
					}
					return nil
				}
				if !m.dirs[cur] {
					toAdd = append(toAdd, cur)
				}
			}
			if err != nil {
				return fmt.Errorf("MkdirAll(%q): unexpected error %v", p, err)
			}
			for _, dPath := range toAdd {
				m.dirs[dPath] = true
			}
			return nil
		},
	)

	renameRule := stateful.StaticRule("Rename", 3, renameGen,
		func(d *sim.Disk, a renameArgs) error {
			return d.Rename(a.Old, a.New)
		},
		func(m *diskModel, a renameArgs, err error) error {
			_, srcIsFile := m.files[a.Old]
			srcIsDir := m.dirs[a.Old]
			if !srcIsFile && !srcIsDir {
				var le *os.LinkError
				if !errors.As(err, &le) || !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("Rename(%q, %q) missing src = %v, want *os.LinkError(ErrNotExist)", a.Old, a.New, err)
				}
				return nil
			}
			if a.Old == a.New {
				if err != nil {
					return fmt.Errorf("Rename(%q, %q) self-rename = %v, want nil", a.Old, a.New, err)
				}
				return nil
			}
			if !m.dirs[splitParent(a.New)] {
				var le *os.LinkError
				if !errors.As(err, &le) || !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("Rename(%q, %q) missing dst parent = %v, want *os.LinkError(ErrNotExist)", a.Old, a.New, err)
				}
				return nil
			}
			if srcIsDir && strings.HasPrefix(a.New, a.Old+"/") {
				var le *os.LinkError
				if !errors.As(err, &le) || !errors.Is(err, fs.ErrInvalid) {
					return fmt.Errorf("Rename(%q, %q) into descendant = %v, want *os.LinkError(ErrInvalid)", a.Old, a.New, err)
				}
				return nil
			}
			_, dstIsFile := m.files[a.New]
			dstIsDir := m.dirs[a.New]
			if dstIsFile || dstIsDir {
				if srcIsDir != dstIsDir {
					var le *os.LinkError
					if !errors.As(err, &le) || !errors.Is(err, fs.ErrInvalid) {
						return fmt.Errorf("Rename(%q, %q) type mismatch = %v, want *os.LinkError(ErrInvalid)", a.Old, a.New, err)
					}
					return nil
				}
				if dstIsDir && dirHasChildren(m.files, m.dirs, a.New) {
					var le *os.LinkError
					if !errors.As(err, &le) || !errors.Is(err, fs.ErrExist) {
						return fmt.Errorf("Rename(%q, %q) non-empty dst dir = %v, want *os.LinkError(ErrExist)", a.Old, a.New, err)
					}
					return nil
				}
			}
			if err != nil {
				return fmt.Errorf("Rename(%q, %q): unexpected error %v", a.Old, a.New, err)
			}
			if srcIsFile {
				m.files[a.New] = m.files[a.Old]
				delete(m.files, a.Old)
				return nil
			}
			// Move directory subtree from a.Old to a.New.
			prefix := a.Old + "/"
			newFiles := make(map[string][]byte, len(m.files))
			for p, data := range m.files {
				if rest, ok := strings.CutPrefix(p, prefix); ok {
					newFiles[a.New+"/"+rest] = data
				} else {
					newFiles[p] = data
				}
			}
			newDirs := make(map[string]bool, len(m.dirs))
			for p := range m.dirs {
				if p == a.Old {
					newDirs[a.New] = true
				} else if rest, ok := strings.CutPrefix(p, prefix); ok {
					newDirs[a.New+"/"+rest] = true
				} else {
					newDirs[p] = true
				}
			}
			m.files = newFiles
			m.dirs = newDirs
			return nil
		},
	)

	removeRule := stateful.StaticRule("Remove", 2, pathGen,
		func(d *sim.Disk, p string) error {
			return d.Remove(p)
		},
		func(m *diskModel, p string, err error) error {
			_, isFile := m.files[p]
			isDir := m.dirs[p]
			if !isFile && !isDir {
				if !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("Remove(%q) missing = %v, want fs.ErrNotExist", p, err)
				}
				return nil
			}
			if isDir && dirHasChildren(m.files, m.dirs, p) {
				if !errors.Is(err, fs.ErrExist) {
					return fmt.Errorf("Remove(%q) non-empty dir = %v, want fs.ErrExist", p, err)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Remove(%q): unexpected error %v", p, err)
			}
			delete(m.files, p)
			delete(m.dirs, p)
			return nil
		},
	)

	removeAllRule := stateful.StaticRule("RemoveAll", 2, pathGen,
		func(d *sim.Disk, p string) error {
			return d.RemoveAll(p)
		},
		func(m *diskModel, p string, err error) error {
			for anc := splitParent(p); anc != "."; anc = splitParent(anc) {
				if _, isFile := m.files[anc]; isFile {
					if !errors.Is(err, syscall.ENOTDIR) {
						return fmt.Errorf("RemoveAll(%q) under file %q = %v, want syscall.ENOTDIR", p, anc, err)
					}
					return nil
				}
			}
			if err != nil {
				return fmt.Errorf("RemoveAll(%q): unexpected error %v", p, err)
			}
			delete(m.files, p)
			delete(m.dirs, p)
			prefix := p + "/"
			for f := range m.files {
				if strings.HasPrefix(f, prefix) {
					delete(m.files, f)
				}
			}
			for dir := range m.dirs {
				if strings.HasPrefix(dir, prefix) {
					delete(m.dirs, dir)
				}
			}
			return nil
		},
	)

	syncAllRule := stateful.StaticRule("SyncAll", 2, gen.Const(struct{}{}),
		func(d *sim.Disk, _ struct{}) error {
			return d.SyncAll()
		},
		func(m *diskModel, _ struct{}, err error) error {
			if err != nil {
				return fmt.Errorf("SyncAll(): unexpected error %v", err)
			}
			m.durableFiles = cloneFileMap(m.files)
			m.durableDirs = cloneDirMap(m.dirs)
			return nil
		},
	)

	powerLossRule := stateful.StaticRule("PowerLoss", 2, gen.Const(struct{}{}),
		func(d *sim.Disk, _ struct{}) int {
			d.PowerLoss(sim.CrashPlan{})
			return d.PendingCount()
		},
		func(m *diskModel, _ struct{}, pending int) error {
			if pending != 0 {
				return fmt.Errorf("PendingCount() = %d after PowerLoss, want 0", pending)
			}
			m.files = cloneFileMap(m.durableFiles)
			m.dirs = cloneDirMap(m.durableDirs)
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*sim.Disk, diskModel]{
		MaxSteps: 25,
		NewSUT: func() *sim.Disk {
			return sim.NewDisk(sim.DiskConfig{SectorSize: 32})
		},
		NewModel: newDiskModel,
		Actions: []stateful.ActionSpec[*sim.Disk, diskModel]{
			writeFileRule,
			openEditRule,
			mkdirAllRule,
			renameRule,
			removeRule,
			removeAllRule,
			syncAllRule,
			powerLossRule,
		},
		CheckInvariant: func(d *sim.Disk, m diskModel) error {
			if err := verifyDiskMatchesModel(d, m.files, m.dirs); err != nil {
				return fmt.Errorf("live state mismatch: %w", err)
			}
			if err := fstest.TestFS(d.AsFS(), expectedFSPaths(m.files, m.dirs)...); err != nil {
				return fmt.Errorf("live fstest.TestFS failed: %w", err)
			}
			crashClone, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
			if err := verifyDiskMatchesModel(crashClone, m.durableFiles, m.durableDirs); err != nil {
				return fmt.Errorf("durable crash projection mismatch: %w", err)
			}
			return nil
		},
		Final: func(t *homun.T, d *sim.Disk, m diskModel) {
			expected := expectedFSPaths(m.files, m.dirs)
			if err := fstest.TestFS(d.AsFS(), expected...); err != nil {
				t.Fatalf("final live fstest.TestFS failed: %v", err)
			}
			if err := d.SyncAll(); err != nil {
				t.Fatalf("final SyncAll failed: %v", err)
			}
			if d.PendingCount() != 0 {
				t.Fatalf("PendingCount() = %d after SyncAll, want 0", d.PendingCount())
			}
			d.PowerLoss(sim.CrashPlan{})
			if err := verifyDiskMatchesModel(d, m.files, m.dirs); err != nil {
				t.Fatalf("post-SyncAll PowerLoss mismatch: %v", err)
			}
			if err := fstest.TestFS(d.AsFS(), expected...); err != nil {
				t.Fatalf("post-SyncAll PowerLoss fstest.TestFS failed: %v", err)
			}
		},
	}, homun.WithChecks(60), homun.WithNoCache())
}

func allDiskEntries(d *sim.Disk) ([]string, error) {
	var out []string
	err := fs.WalkDir(d.AsFS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != "." {
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

func testDiskFS(d *sim.Disk) error {
	entries, err := allDiskEntries(d)
	if err != nil {
		return err
	}
	return fstest.TestFS(d.AsFS(), entries...)
}

func compareDiskContents(a, b *sim.Disk) error {
	ap := a.FilePaths()
	bp := b.FilePaths()
	if !slices.Equal(ap, bp) {
		return fmt.Errorf("FilePaths mismatch: %v vs %v", ap, bp)
	}
	for _, p := range ap {
		ad, err := a.ReadFile(p)
		if err != nil {
			return fmt.Errorf("a.ReadFile(%q): %v", p, err)
		}
		bd, err := b.ReadFile(p)
		if err != nil {
			return fmt.Errorf("b.ReadFile(%q): %v", p, err)
		}
		if !bytes.Equal(ad, bd) {
			return fmt.Errorf("content mismatch for %q: %x vs %x", p, ad, bd)
		}
		ai, err := a.Stat(p)
		if err != nil {
			return err
		}
		bi, err := b.Stat(p)
		if err != nil {
			return err
		}
		if ai.Mode() != bi.Mode() {
			return fmt.Errorf("mode mismatch for %q: %v vs %v", p, ai.Mode(), bi.Mode())
		}
	}
	return nil
}

func TestDiskPartialCrashPlanAndCrashStatesPBT(t *testing.T) {
	names := []string{"a", "b", "sub/a", "sub/b"}
	homun.Check(t, func(ht *homun.T) {
		d := sim.NewDisk(sim.DiskConfig{SectorSize: 32})
		_ = d.MkdirAll("sub", 0o755)
		_ = d.SyncAll()

		nOps := ht.Draw("nOps", gen.IntRange(2, 10))
		for range nOps {
			op := ht.Draw("op", gen.IntRange(0, 6))
			target := names[ht.Draw("target", gen.IntRange(0, len(names)-1))]
			switch op {
			case 0: // WriteFile
				data := ht.Draw("data", gen.Bytes(1, 80))
				_ = d.WriteFile(target, data, 0o644)
			case 1: // Append/WriteAt
				f, err := d.OpenFile(target, os.O_RDWR|os.O_CREATE, 0o644)
				if err == nil {
					off := ht.Draw("off", gen.IntRange[int64](0, 48))
					data := ht.Draw("wdata", gen.Bytes(1, 48))
					_, _ = f.WriteAt(data, off)
					if ht.Draw("fsync", gen.Bool()) {
						_ = f.Sync()
					}
					_ = f.Close()
				}
			case 2: // Truncate
				sz := ht.Draw("sz", gen.IntRange[int64](0, 64))
				_ = d.Truncate(target, sz)
			case 3: // Chmod
				mode := fs.FileMode(ht.Draw("mode", gen.OneOf(0o600, 0o644, 0o755)))
				_ = d.Chmod(target, mode)
			case 4: // Rename
				dst := names[ht.Draw("dst", gen.IntRange(0, len(names)-1))]
				_ = d.Rename(target, dst)
			case 5: // Remove
				_ = d.Remove(target)
			case 6: // SyncDir
				dir := "."
				if strings.HasPrefix(target, "sub/") {
					dir = "sub"
				}
				_ = d.SyncDir(dir)
			}
		}

		// 1. Bounded-exhaustive d.CrashStates(32): every snapshot must pass fstest.TestFS
		//    and match CloneAfterPowerLoss(plan) bit-for-bit.
		count := 0
		for plan, snap := range d.CrashStates(32) {
			count++
			if snap.PendingCount() != 0 {
				ht.Fatalf("CrashStates(%v) snapshot has PendingCount=%d, want 0", plan, snap.PendingCount())
			}
			if err := testDiskFS(snap); err != nil {
				ht.Fatalf("CrashStates(%v) fstest.TestFS failed: %v", plan, err)
			}
			clone, _ := d.CloneAfterPowerLoss(plan)
			if err := compareDiskContents(snap, clone); err != nil {
				ht.Fatalf("CrashStates(%v) vs CloneAfterPowerLoss mismatch: %v", plan, err)
			}
		}
		if count == 0 || count > 32 {
			ht.Fatalf("CrashStates(32) yielded %d states, want in [1, 32]", count)
		}

		// 2. Arbitrary partial CrashPlan{Keep, Skip, Torn}: CloneAfterPowerLoss must pass
		//    fstest.TestFS and match in-place PowerLoss(plan) bit-for-bit.
		pending := d.PendingCount()
		plan := sim.CrashPlan{
			Keep: ht.Draw("keep", gen.IntRange(0, pending+2)),
			Skip: ht.Draw("skip", gen.IntRange(0, pending+2)),
			Torn: ht.Draw("torn", gen.IntRange(0, 4)),
		}
		clone, rep := d.CloneAfterPowerLoss(plan)
		if rep.TotalDirty != pending || rep.Kept+rep.Dropped != rep.TotalDirty {
			ht.Fatalf("inconsistent CrashReport %+v for pending=%d", rep, pending)
		}
		if err := testDiskFS(clone); err != nil {
			ht.Fatalf("CloneAfterPowerLoss(%v) fstest.TestFS failed: %v", plan, err)
		}

		liveRep := d.PowerLoss(plan)
		if liveRep != rep {
			ht.Fatalf("PowerLoss report %+v != CloneAfterPowerLoss report %+v", liveRep, rep)
		}
		if err := compareDiskContents(d, clone); err != nil {
			ht.Fatalf("PowerLoss(%v) vs CloneAfterPowerLoss mismatch: %v", plan, err)
		}
		if err := testDiskFS(d); err != nil {
			ht.Fatalf("post-PowerLoss(%v) fstest.TestFS failed: %v", plan, err)
		}
	}, homun.WithChecks(60), homun.WithNoCache())
}

func TestDiskGranularSyncChmodAndArmPowerLossRebootPBT(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		initData := ht.Draw("initData", gen.Bytes(1, 64))
		newData := ht.Draw("newData", gen.Bytes(1, 64))
		modeA := fs.FileMode(ht.Draw("modeA", gen.OneOf(0o600, 0o640, 0o755)))
		modeB := fs.FileMode(ht.Draw("modeB", gen.OneOf(0o600, 0o644, 0o700)))
		afterN := ht.Draw("afterN", gen.IntRange(0, 3))
		armPlan := sim.CrashPlan{
			Keep: ht.Draw("armKeep", gen.IntRange(0, 3)),
			Skip: ht.Draw("armSkip", gen.IntRange(0, 2)),
			Torn: ht.Draw("armTorn", gen.IntRange(0, 2)),
		}

		d := sim.NewDisk(sim.DiskConfig{SectorSize: 32})
		if err := d.Mkdir("dir", 0o755); err != nil {
			ht.Fatal(err)
		}
		if err := d.SyncDir("."); err != nil {
			ht.Fatal(err)
		}

		// 1. File.Sync() without SyncDir() on a newly created file does NOT persist the
		//    directory entry across CrashPlan{}.
		fNew, err := d.OpenFile("dir/unlinked_entry.bin", os.O_RDWR|os.O_CREATE, 0o644)
		if err != nil {
			ht.Fatal(err)
		}
		if _, err := fNew.Write(initData); err != nil {
			ht.Fatal(err)
		}
		if err := d.Chmod("dir/unlinked_entry.bin", modeA); err != nil {
			ht.Fatal(err)
		}
		if err := fNew.Sync(); err != nil {
			ht.Fatal(err)
		}
		_ = fNew.Close()

		cloneBeforeDirSync, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
		if _, err := cloneBeforeDirSync.Stat("dir/unlinked_entry.bin"); !errors.Is(err, fs.ErrNotExist) {
			ht.Fatalf("newly created file survived without SyncDir: err=%v", err)
		}

		// After SyncDir("dir"), both the entry, synced data, and chmod mode survive!
		if err := d.SyncDir("dir"); err != nil {
			ht.Fatal(err)
		}
		cloneAfterDirSync, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
		got, err := cloneAfterDirSync.ReadFile("dir/unlinked_entry.bin")
		if err != nil || !bytes.Equal(got, initData) {
			ht.Fatalf("after SyncDir: data mismatch got=%x err=%v", got, err)
		}
		if info, err := cloneAfterDirSync.Stat("dir/unlinked_entry.bin"); err != nil || info.Mode().Perm() != modeA {
			ht.Fatalf("after SyncDir: mode=%v err=%v, want %v", info.Mode(), err, modeA)
		}

		// 2. Updating data + Chmod on an already-durable file: unsynced reverts, File.Sync persists.
		if err := d.WriteFile("dir/unlinked_entry.bin", newData, 0o644); err != nil {
			ht.Fatal(err)
		}
		if err := d.Chmod("dir/unlinked_entry.bin", modeB); err != nil {
			ht.Fatal(err)
		}
		// Unsynced -> CrashPlan{} reverts to initData & modeA.
		cloneUnsynced, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
		if got, err := cloneUnsynced.ReadFile("dir/unlinked_entry.bin"); err != nil || !bytes.Equal(got, initData) {
			ht.Fatalf("unsynced overwrite leaked to durable plane: got=%x err=%v", got, err)
		}
		if info, err := cloneUnsynced.Stat("dir/unlinked_entry.bin"); err != nil || info.Mode().Perm() != modeA {
			ht.Fatalf("unsynced Chmod leaked to durable plane: mode=%v want %v", info.Mode(), modeA)
		}
		// Sync the file handle -> persists both newData & modeB without needing SyncDir.
		fSync, err := d.Open("dir/unlinked_entry.bin")
		if err != nil {
			ht.Fatal(err)
		}
		if err := fSync.Sync(); err != nil {
			ht.Fatal(err)
		}
		_ = fSync.Close()
		cloneSynced, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
		if got, err := cloneSynced.ReadFile("dir/unlinked_entry.bin"); err != nil || !bytes.Equal(got, newData) {
			ht.Fatalf("File.Sync did not persist newData: got=%x err=%v", got, err)
		}
		if info, err := cloneSynced.Stat("dir/unlinked_entry.bin"); err != nil || info.Mode().Perm() != modeB {
			ht.Fatalf("File.Sync did not persist Chmod mode: mode=%v want %v", info.Mode(), modeB)
		}

		// 3. ArmPowerLoss + Reboot lifecycle.
		bootBefore := d.BootGen()
		d.ArmPowerLoss(afterN, armPlan)
		triggered := false
		for i := range afterN + 4 {
			err := d.WriteFile(fmt.Sprintf("dir/arm_%d.bin", i), newData, 0o644)
			if errors.Is(err, sim.ErrPowerLoss) {
				triggered = true
				break
			}
			if err != nil {
				ht.Fatalf("unexpected error before armed power loss: %v", err)
			}
		}
		if !triggered || !d.IsDead() {
			ht.Fatalf("ArmPowerLoss(after=%d) did not trigger dead state (triggered=%v dead=%v)", afterN, triggered, d.IsDead())
		}
		// Operations while dead must fail with ErrPowerLoss.
		if _, err := d.Stat("dir/unlinked_entry.bin"); !errors.Is(err, sim.ErrPowerLoss) {
			ht.Fatalf("Stat while dead err = %v, want ErrPowerLoss", err)
		}
		// CrashStates on a dead disk yields the single captured armed crash image.
		deadSnapCount := 0
		var deadSnap *sim.Disk
		for _, snap := range d.CrashStates(32) {
			deadSnapCount++
			deadSnap = snap
		}
		if deadSnapCount != 1 {
			ht.Fatalf("CrashStates on dead disk yielded %d states, want 1", deadSnapCount)
		}
		// Reboot installs the exact captured image and restores disk liveness.
		d.Reboot()
		if d.IsDead() || d.PendingCount() != 0 || d.BootGen() <= bootBefore {
			ht.Fatalf("post-Reboot invariants failed: dead=%v pending=%d bootGen=%d (prev %d)",
				d.IsDead(), d.PendingCount(), d.BootGen(), bootBefore)
		}
		if err := compareDiskContents(d, deadSnap); err != nil {
			ht.Fatalf("Reboot state != armed CrashStates snapshot: %v", err)
		}
		if err := testDiskFS(d); err != nil {
			ht.Fatalf("post-Reboot fstest.TestFS failed: %v", err)
		}
		// Post-reboot durable writes work normally.
		if err := d.WriteFile("dir/post_reboot.txt", []byte("recovered"), 0o644); err != nil {
			ht.Fatalf("post-Reboot WriteFile failed: %v", err)
		}
		if err := d.SyncAll(); err != nil {
			ht.Fatalf("post-Reboot SyncAll failed: %v", err)
		}
	}, homun.WithChecks(40), homun.WithNoCache())
}
