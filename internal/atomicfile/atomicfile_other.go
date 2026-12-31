//go:build !unix

package atomicfile

import (
	"fmt"
	"os"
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
	return nil
}
