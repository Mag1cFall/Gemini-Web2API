//go:build linux

package procscan

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
)

// List 遍历 /proc 返回当前系统全部进程的命令行参数
func List(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(dirs))
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(dir.Name())
		if err != nil || pid <= 0 {
			continue
		}
		entries = append(entries, Entry{
			Args: readLinuxCmdline(filepath.Join("/proc", dir.Name(), "cmdline")),
		})
	}
	return entries, nil
}

// readLinuxCmdline 读取 /proc/<pid>/cmdline 并按 NUL 字节拆分为参数切片
func readLinuxCmdline(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	data = bytes.TrimRight(data, "\x00")
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	args := make([]string, len(parts))
	for i, part := range parts {
		args[i] = string(part)
	}
	return args
}
