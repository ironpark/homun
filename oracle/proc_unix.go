//go:build unix

package oracle

import (
	"os/exec"
	"syscall"
)

type procTree struct{}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachProcessTree(_ *exec.Cmd) procTree {
	return procTree{}
}

func (p *procTree) kill(cmd *exec.Cmd) {
	killProcessTree(cmd)
}

func (p *procTree) close() {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
}
