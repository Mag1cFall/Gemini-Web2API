// Package procscan 以各平台原生系统调用枚举本机进程的命令行参数
package procscan

// Entry 是一个本机进程的命令行参数
type Entry struct {
	Args []string
}
