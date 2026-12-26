//go:build !linux

package browserchat

import (
	"context"
	"errors"
	"os/exec"
)

func remoteSupported() error {
	return errors.New("远程登录窗口仅支持 Linux，请在本机使用独立窗口")
}
func startDisplay(context.Context, string) (display, error) { return display{}, remoteSupported() }
func configureRuntime(cmd *exec.Cmd, profile string)        { cmd.Dir = profile; configureProcess(cmd) }
func configureProcess(*exec.Cmd)                            {}
func stopProcess(cmd *exec.Cmd, done <-chan struct{})       { _ = cmd.Process.Kill(); <-done }
