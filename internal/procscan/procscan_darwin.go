//go:build darwin

package procscan

import (
	"bytes"
	"context"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// List 通过 kern.proc.all 与 kern.procargs2 返回当前系统全部进程的命令行参数
func List(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(kprocs))
	for i := range kprocs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries = append(entries, Entry{
			Args: readDarwinCmdline(int32(kprocs[i].Proc.P_pid)),
		})
	}
	return entries, nil
}

// readDarwinCmdline 通过 kern.procargs2 读取指定进程的命令行参数，保留参数数组内的空串且不越界读入环境变量
func readDarwinCmdline(pid int32) []string {
	raw, err := unix.SysctlRaw("kern.procargs2", int(pid))
	if err != nil || len(raw) < 4 {
		return nil
	}
	nargs := int(binary.LittleEndian.Uint32(raw[:4]))
	if nargs <= 0 {
		return nil
	}
	chunks := bytes.Split(raw[4:], []byte{0})
	if len(chunks) <= 1 {
		return nil
	}
	// 跳过 exec_path 与其后的 NUL 对齐填充字节
	i := 1
	for ; i < len(chunks) && len(chunks[i]) == 0; i++ {
	}
	if nargs > len(chunks)-i {
		nargs = len(chunks) - i
	}
	args := make([]string, 0, nargs)
	for ; nargs > 0; nargs-- {
		args = append(args, string(chunks[i]))
		i++
	}
	return args
}
