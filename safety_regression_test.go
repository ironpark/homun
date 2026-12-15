package homun

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSaveCorpusEntryRejectsSymlinkEscape(t *testing.T) {
	// Regression (Astra M4): saveCorpusEntry must confine writes inside os.Root(baseDir)
	// and refuse to write into a symlinked property subdirectory.
	baseDir := t.TempDir()
	outsideDir := t.TempDir()

	const propID = "TestSymlinkEscapeProp"
	_, propSubdir := resolveCorpusBaseAndSubdir(config{corpusDir: baseDir}, propID)
	linkPath := filepath.Join(baseDir, propSubdir)
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Skipf("symlink unsupported in this environment: %v", err)
	}

	// Ensure CI is unset for this test so saveCorpusEntry executes its write path.
	t.Setenv("CI", "")
	cfg := config{
		corpusDir:  baseDir,
		saveCorpus: true,
	}
	saved, err := saveCorpusEntry(cfg, propID, "v1:deadbeef:1:0123456789abcdef:00")
	if err == nil {
		t.Fatalf("expected saveCorpusEntry to reject symlinked property dir, but succeeded writing %s", saved)
	}
	entries, rErr := os.ReadDir(outsideDir)
	if rErr != nil {
		t.Fatalf("readdir outsideDir: %v", rErr)
	}
	if len(entries) != 0 {
		t.Fatalf("saveCorpusEntry escaped via symlink and created %d file(s) in outsideDir", len(entries))
	}
}

func TestCleanupGoexitDrainsEarlierCleanups(t *testing.T) {
	// Regression (Astra S1): if a later-registered cleanup calls runtime.Goexit(),
	// earlier-registered cleanups must still execute in LIFO order.
	var firstRan atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run("cleanup_goexit_drain", func(ht *T) {
			ht.Cleanup(func() {
				firstRan.Store(true)
			})
			ht.Cleanup(func() {
				runtime.Goexit()
			})
		}, WithChecks(1), WithSeed(1))
	}()
	<-done
	if !firstRan.Load() {
		t.Fatal("earlier registered Cleanup did not run when a later Cleanup called runtime.Goexit()")
	}
}

func TestStrictCorpusFailsOnEmptyReplayFile(t *testing.T) {
	// Regression (Astra M7): HOMUN_CORPUS_STRICT=1 must fail on unverifiable/empty .replay
	// files in the executed property's corpus directory (previously logged only as a warning).
	if os.Getenv("HOMUN_STRICT_EMPTY_SUBPROC") == "1" {
		corpusDir := os.Getenv("HOMUN_STRICT_EMPTY_DIR")
		Check(t, func(ht *T) {
			_ = ht.src.DrawUint64(10)
		}, WithCorpusDir(corpusDir), WithPropID("StrictEmptyProp"), WithChecks(5), WithSeed(1), WithNoCache())
		return
	}

	corpusDir := t.TempDir()
	_, propSubdir := resolveCorpusBaseAndSubdir(config{corpusDir: corpusDir}, "StrictEmptyProp")
	propDir := filepath.Join(corpusDir, propSubdir)
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatalf("mkdir propDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "empty.replay"), []byte("   \n"), 0o644); err != nil {
		t.Fatalf("write empty.replay: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestStrictCorpusFailsOnEmptyReplayFile$", "-test.v")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOMUN_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOMUN_STRICT_EMPTY_SUBPROC=1",
		"HOMUN_STRICT_EMPTY_DIR="+corpusDir,
		"HOMUN_CORPUS_STRICT=1",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected HOMUN_CORPUS_STRICT=1 to fail on empty.replay, but passed:\n%s", string(out))
	}
	if !strings.Contains(string(out), "empty corpus file") {
		t.Fatalf("expected empty corpus file diagnostic in strict failure, got:\n%s", string(out))
	}
}
