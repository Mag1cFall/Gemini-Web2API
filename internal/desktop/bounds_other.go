//go:build !windows

package desktop

// windowBoundsVisible 在非 Windows 平台上接受已校验最小宽高的保存矩形
func windowBoundsVisible(_, _, _, _ int) bool {
	return true
}
