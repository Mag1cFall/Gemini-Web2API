//go:build desktop && !windows

package desktop

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// TestCloseWindowRecordsStateWithoutCloseToTray 验证 closeToTray 为 false（Linux 桌面版）时，关闭窗口仍保存窗口状态且不隐藏到托盘
func TestCloseWindowRecordsStateWithoutCloseToTray(t *testing.T) {
	prev := closeToTray
	closeToTray = false
	defer func() { closeToTray = prev }()

	statePath := filepath.Join(t.TempDir(), "data", "window.json")
	page, _ := url.Parse("http://127.0.0.1:8007/?shell=desktop")
	want := windowState{X: 210, Y: 130, Width: 1100, Height: 700, Maxed: false}
	s := &shell{
		app:     application.New(application.Options{Name: "test"}),
		options: Options{Title: "test", StatePath: statePath},
		page:    page,
		webview: true,
		bounds:  application.Rect{X: want.X, Y: want.Y, Width: want.Width, Height: want.Height},
	}

	window := s.openInProcess()
	s.mu.Lock()
	s.windows.busy = true
	s.mu.Unlock()

	window.HandleWindowEvent(uint(events.Common.WindowClosing))

	got, ok := loadWindowState(statePath)
	if !ok {
		t.Fatal("closeToTray=false 关窗后未保存窗口状态")
	}
	if got != want {
		t.Fatalf("窗口状态 = %+v, want %+v", got, want)
	}
	if s.currentWindow() != nil {
		t.Fatal("closeToTray=false 关窗后不应留在托盘保持窗口引用")
	}
}
