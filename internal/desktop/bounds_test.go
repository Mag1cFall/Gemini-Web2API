package desktop

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowStatePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "window.json")
	if _, ok := loadWindowState(path); ok {
		t.Fatal("missing state file should not load")
	}

	want := windowState{X: 120, Y: 80, Width: 1120, Height: 740, Maxed: true}
	if err := saveWindowState(path, want); err != nil {
		t.Fatalf("saveWindowState: %v", err)
	}
	got, ok := loadWindowState(path)
	if !ok {
		t.Fatal("loadWindowState returned false for valid state")
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// 尺寸小于窗口最小宽高时拒绝写盘与恢复
	smallPath := filepath.Join(t.TempDir(), "small.json")
	if err := saveWindowState(smallPath, windowState{X: 100, Y: 100, Width: 640, Height: 480}); err != nil {
		t.Fatalf("saveWindowState small: %v", err)
	}
	if _, err := os.Stat(smallPath); !os.IsNotExist(err) {
		t.Fatalf("small bounds should not create file, stat err=%v", err)
	}
	if err := os.WriteFile(smallPath, []byte(`{"x":100,"y":100,"width":640,"height":480}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadWindowState(smallPath); ok {
		t.Fatal("small bounds should be rejected on load")
	}
	if err := os.WriteFile(smallPath, []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadWindowState(smallPath); ok {
		t.Fatal("corrupted json should be rejected on load")
	}
}

// TestWindowStateMaximisedWithoutNormalBounds 验证首次运行直接最大化退出时（无普通尺寸）仍落盘并恢复最大化状态
func TestWindowStateMaximisedWithoutNormalBounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "window.json")
	if err := saveWindowState(path, windowState{Maxed: true}); err != nil {
		t.Fatalf("saveWindowState: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected window state file to exist when Maxed=true without normal bounds: %v", err)
	}
	got, ok := loadWindowState(path)
	if !ok {
		t.Fatal("loadWindowState returned false for Maxed=true without normal bounds")
	}
	if !got.Maxed || got.Width != 0 || got.Height != 0 || got.X != 0 || got.Y != 0 {
		t.Fatalf("got %+v, want {0 0 0 0 true}", got)
	}

	// 普通矩形小于最小尺寸但 Maxed=true 时，清零无效矩形但保留最大化状态
	invalidRectMaxed := filepath.Join(t.TempDir(), "maxed-small.json")
	if err := saveWindowState(invalidRectMaxed, windowState{X: 10, Y: 10, Width: 300, Height: 200, Maxed: true}); err != nil {
		t.Fatalf("saveWindowState invalid rect maxed: %v", err)
	}
	got, ok = loadWindowState(invalidRectMaxed)
	if !ok || !got.Maxed || got.Width != 0 || got.Height != 0 {
		t.Fatalf("got (%+v, %v), want maxed with cleared rect", got, ok)
	}
}
