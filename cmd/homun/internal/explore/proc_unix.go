//go:build unix

package explore

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func configureCmdProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
}

// terminateCmdGroup sends SIGTERM to the child's process group and escalates to SIGKILL
// if done is not closed within grace. Signaling is guarded by mu and reaped so we never
// signal a recycled PGID after Wait() returns.
func terminateCmdGroup(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration, mu *sync.Mutex, reaped *bool) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	signalIfAlive := func(sig syscall.Signal) bool {
		mu.Lock()
		defer mu.Unlock()
		if *reaped {
			return false
		}
		_ = syscall.Kill(-pgid, sig)
		return true
	}
	if !signalIfAlive(syscall.SIGTERM) {
		return
	}
	if grace <= 0 {
		signalIfAlive(syscall.SIGKILL)
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		signalIfAlive(syscall.SIGKILL)
	}
}

func killProcessGroupImmediate(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func signalExitCode(sigName string) int {
	switch sigName {
	case "interrupt":
		return 130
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
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal()), true
	}
	return exitErr.ExitCode(), false
}
