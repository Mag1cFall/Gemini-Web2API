//go:build windows

package localmcp

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func prepareCommand(cmd *exec.Cmd, command string) {
	// /S 让 cmd.exe 仅剥离最外层成对引号，保留命令内部双引号，避免 Go 默认 \" 转义破坏命令
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
		CmdLine:       `cmd.exe /S /C "` + command + `"`,
	}
}

// attachProcessTree 把刚启动的命令绑定到 Windows 作业对象，并返回终止整棵进程树与释放句柄的清理函数
func attachProcessTree(cmd *exec.Cmd) (kill func(), cleanup func(), err error) {
	if cmd.Process == nil {
		return nil, nil, errors.New("command process is nil")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("set job object limits: %w", err)
	}
	proc, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("open process %d for job object: %w", cmd.Process.Pid, err)
	}
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		// 极快命令可能在绑定前已退出，此时核对进程句柄是否已触发信号，区分正常退出与真实绑定失败
		event, waitErr := windows.WaitForSingleObject(proc, 0)
		_ = windows.CloseHandle(proc)
		_ = windows.CloseHandle(job)
		if waitErr == nil && event == windows.WAIT_OBJECT_0 {
			return func() {}, func() {}, nil
		}
		return nil, nil, fmt.Errorf("assign process %d to job object: %w", cmd.Process.Pid, err)
	}
	_ = windows.CloseHandle(proc)
	kill = func() {
		_ = windows.TerminateJobObject(job, 1)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	cleanup = func() {
		_ = windows.CloseHandle(job)
	}
	return kill, cleanup, nil
}
