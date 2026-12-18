package atomicfile_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/atomicfile"
)

func TestAtomicFileWriteAndOverwritePBT(t *testing.T) {
	rootDir := t.TempDir()

	multiKBGen := homun.Custom(func(s *homun.Source) string {
		chunk := s.Draw(gen.Bytes(16, 64))
		repeats := s.Draw(gen.IntRange(64, 256))
		return strings.Repeat(string(chunk), repeats)
	})

	contentGen := gen.OneOfGen(
		gen.Const(""),
		gen.StringUTF8Edge(0, 256),
		gen.Bytes(0, 512).Map(func(b []byte) string { return string(b) }),
		multiKBGen,
	)

	homun.Check(t, func(t *homun.T) {
		contents := t.Draw("contents", gen.SliceOf(contentGen, 1, 5))
		useHTMLHelper := t.Draw("useHTMLHelper", gen.Bool())
		nested := t.Draw("nested", gen.Bool())

		caseDir, err := os.MkdirTemp(rootDir, "case-*")
		if err != nil {
			t.Fatalf("MkdirTemp failed: %v", err)
		}
		t.Cleanup(func() {
			_ = os.RemoveAll(caseDir)
		})

		targetDir := caseDir
		if nested {
			targetDir = filepath.Join(caseDir, "sub", "leaf")
		}
		const targetName = "target.html"
		targetPath := filepath.Join(targetDir, targetName)

		for i, want := range contents {
			var writeErr error
			if useHTMLHelper {
				writeErr = atomicfile.WriteHTMLFile(targetPath, want)
			} else {
				writeErr = atomicfile.WriteFile(targetPath, ".atomic-pbt-*.tmp", want)
			}
			if writeErr != nil {
				t.Fatalf("step %d: write failed: %v", i, writeErr)
			}

			gotBytes, err := os.ReadFile(targetPath)
			if err != nil {
				t.Fatalf("step %d: ReadFile failed: %v", i, err)
			}
			if string(gotBytes) != want {
				t.Fatalf("step %d: content mismatch: got %d bytes, want %d bytes", i, len(gotBytes), len(want))
			}

			fi, err := os.Stat(targetPath)
			if err != nil {
				t.Fatalf("step %d: Stat failed: %v", i, err)
			}
			if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
				t.Fatalf("step %d: file mode = %04o, want 0600", i, fi.Mode().Perm())
			}

			entries, err := os.ReadDir(targetDir)
			if err != nil {
				t.Fatalf("step %d: ReadDir failed: %v", i, err)
			}
			if len(entries) != 1 || entries[0].Name() != targetName {
				names := make([]string, len(entries))
				for j, e := range entries {
					names[j] = e.Name()
				}
				t.Fatalf("step %d: unexpected directory entries %v (want only [%s])", i, names, targetName)
			}
		}
	}, homun.WithChecks(80), homun.WithNoCache())

	t.Run("failed_rename_cleans_temp_file", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			content := t.Draw("content", gen.OneOfGen(gen.Const(""), gen.StringUTF8Edge(0, 128)))
			caseDir, err := os.MkdirTemp(rootDir, "err-*")
			if err != nil {
				t.Fatalf("MkdirTemp failed: %v", err)
			}
			t.Cleanup(func() {
				_ = os.RemoveAll(caseDir)
			})

			// Make target a non-empty directory so os.Rename fails on all OSes.
			blockingDir := filepath.Join(caseDir, "occupied")
			if err := os.Mkdir(blockingDir, 0o700); err != nil {
				t.Fatalf("Mkdir failed: %v", err)
			}
			if err := os.WriteFile(filepath.Join(blockingDir, "keep"), []byte("x"), 0o600); err != nil {
				t.Fatalf("WriteFile failed: %v", err)
			}

			if err := atomicfile.WriteHTMLFile(blockingDir, content); err == nil {
				t.Fatalf("expected WriteHTMLFile onto non-empty directory to fail")
			}

			entries, err := os.ReadDir(caseDir)
			if err != nil {
				t.Fatalf("ReadDir failed: %v", err)
			}
			if len(entries) != 1 || entries[0].Name() != "occupied" {
				names := make([]string, len(entries))
				for j, e := range entries {
					names[j] = e.Name()
				}
				t.Fatalf("leaked temp files after failed rename: %v", names)
			}
		}, homun.WithChecks(20), homun.WithNoCache())
	})
}
