//go:build windows

package desktop

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	boundsUser32        = windows.NewLazySystemDLL("user32.dll")
	procMonitorFromRect = boundsUser32.NewProc("MonitorFromRect")
)

// windowBoundsVisible 报告给定窗口矩形是否与至少一台当前已连接的显示器相交
func windowBoundsVisible(x, y, width, height int) bool {
	rect := struct{ Left, Top, Right, Bottom int32 }{
		Left:   int32(x),
		Top:    int32(y),
		Right:  int32(x + width),
		Bottom: int32(y + height),
	}
	// MONITOR_DEFAULTTONULL = 0：矩形不与任何显示器相交时返回 0
	handle, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&rect)), 0)
	return handle != 0
}
