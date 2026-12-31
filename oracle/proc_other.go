//go:build !unix && !windows

package oracle

import "os/exec"

type procTree struct{}

func configureProcessGroup(_ *exec.Cmd) {}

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
	_ = cmd.Process.Kill()
}
