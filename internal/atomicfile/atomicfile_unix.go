//go:build unix

package atomicfile

import (
	"fmt"
	"os"
	"syscall"
)

func verifySafeDir(dir string, isSystemTemp bool) error {
	var (
		fi  os.FileInfo
		err error
	)
	if isSystemTemp {
		fi, err = os.Stat(dir)
	} else {
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if !isSystemTemp && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("atomicfile: refusing to write into symlink directory %s", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("atomicfile: target parent %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		euid := os.Geteuid()
		if int(st.Uid) == euid {
			return nil
		}
		if isSystemTemp && st.Uid == 0 && fi.Mode()&os.ModeSticky != 0 {
			return nil
		}
		return fmt.Errorf("atomicfile: directory %s is owned by uid %d (expected %d)", dir, st.Uid, euid)
	}
	return nil
}
