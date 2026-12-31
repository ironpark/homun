package homun

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/homun/internal/tape"
)

const (
	maxFrontierFileBytes    = 64 * 1024 // 64 KiB cap per frontier token file
	maxFrontierFilesPerProp = 64
	frontierFileExt         = ".frontier"
)

func frontierPropSubdir(propID string) string {
	cwd, _ := os.Getwd()
	sum := sha256.Sum256([]byte(cwd + "\x00" + propID))
	return sanitizePropPrefix(propID) + "_" + hex.EncodeToString(sum[:6])
}

func loadFrontierTokens(baseDir, propID string, maxDraws int) []tape.ReplayData {
	if baseDir == "" || propID == "" {
		return nil
	}
	baseRoot, propRoot, err := openConfinedPropRoot(baseDir, frontierPropSubdir(propID), false)
	if err != nil {
		return nil
	}
	defer baseRoot.Close()
	defer propRoot.Close()

	dirFile, err := propRoot.Open(".")
	if err != nil {
		return nil
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return nil
	}

	var names []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, frontierFileExt) && !strings.HasPrefix(name, ".tmp-") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) > maxFrontierFilesPerProp {
		names = names[:maxFrontierFilesPerProp]
	}

	wantHash := tape.PropHash(propID)
	out := make([]tape.ReplayData, 0, len(names))
	for _, name := range names {
		fi, err := propRoot.Lstat(name)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > maxFrontierFileBytes {
			continue
		}
		b, err := readRootFileBounded(propRoot, name, maxFrontierFileBytes)
		if err != nil {
			continue
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			continue
		}
		rd, err := tape.DecodeReplay(tok, maxDraws)
		if err != nil || rd.PropHash != wantHash {
			continue
		}
		out = append(out, rd)
	}
	return out
}

func saveFrontierTokens(baseDir, propID string, tokens []string) int {
	if baseDir == "" || propID == "" || len(tokens) == 0 {
		return 0
	}
	baseRoot, propRoot, err := openConfinedPropRoot(baseDir, frontierPropSubdir(propID), true)
	if err != nil {
		return 0
	}
	defer baseRoot.Close()
	defer propRoot.Close()

	saved := 0
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" || len(tok) > maxFrontierFileBytes {
			continue
		}
		sum := sha256.Sum256([]byte(tok))
		name := hex.EncodeToString(sum[:8]) + frontierFileExt
		if _, err := propRoot.Lstat(name); err == nil {
			continue
		}
		if writeRootFileAtomic(propRoot, name, tok+"\n") == nil {
			saved++
		}
	}

	enforceFrontierCap(propRoot, maxFrontierFilesPerProp)
	return saved
}

func writeRootFileAtomic(root *os.Root, name, content string) error {
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmpName := ".tmp-" + hex.EncodeToString(nonce[:]) + frontierFileExt
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	return nil
}

func enforceFrontierCap(propRoot *os.Root, maxFiles int) {
	dirFile, err := propRoot.Open(".")
	if err != nil {
		return
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return
	}

	type frontierFile struct {
		name    string
		modTime time.Time
	}
	var files []frontierFile
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, frontierFileExt) || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		fi, err := propRoot.Lstat(name)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		files = append(files, frontierFile{name: name, modTime: fi.ModTime()})
	}
	if len(files) <= maxFiles {
		return
	}
	slices.SortFunc(files, func(a, b frontierFile) int {
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	excess := len(files) - maxFiles
	for i := range excess {
		_ = propRoot.Remove(files[i].name)
	}
}
