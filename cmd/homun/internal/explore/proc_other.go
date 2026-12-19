//go:build !unix

package explore

import (
	"errors"
	"os/exec"
	"time"
)

func configureCmdProcGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = 3 * time.Second
}

func terminateCmdGroup(cmd *exec.Cmd, _ <-chan struct{}, _ time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func killProcessGroupImmediate(_ int) {}

func signalExitCode(sigName string) int {
	switch sigName {
	case "terminated":
		return 143
	default:
		return 130
	}
}

func processExitStatus(err error) (exitCode int, signaled bool) {
	if err == nil {
		return 0, false
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return -1, false
	}
	return exitErr.ExitCode(), false
}
