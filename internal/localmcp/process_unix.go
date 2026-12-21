//go:build !windows

package localmcp

import (
	"os/exec"
	"syscall"
)

func prepareCommand(cmd *exec.Cmd, _ string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachProcessTree(cmd *exec.Cmd) (kill func(), cleanup func(), err error) {
	kill = func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	return kill, func() {}, nil
}
