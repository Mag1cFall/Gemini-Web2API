package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
)

const (
	// minWindowWidth 与 minWindowHeight 是窗口允许恢复的最小尺寸，与主窗口 MinWidth、MinHeight 一致
	minWindowWidth  = 960
	minWindowHeight = 600
)

// windowState 是落盘保存的桌面窗口位置、大小与最大化状态
type windowState struct {
	X      int  `json:"x"`
	Y      int  `json:"y"`
	Width  int  `json:"width"`
	Height int  `json:"height"`
	Maxed  bool `json:"maxed"`
}

// hasNormalBounds 报告普通窗口尺寸是否达到最小宽高
func (s windowState) hasNormalBounds() bool {
	return s.Width >= minWindowWidth && s.Height >= minWindowHeight
}

// validBounds 报告普通窗口尺寸是否达到最小宽高且坐标位于可见屏幕区域内
func (s windowState) validBounds() bool {
	return s.hasNormalBounds() && windowBoundsVisible(s.X, s.Y, s.Width, s.Height)
}

// loadWindowState 从 path 读取上次保存的窗口状态；文件不存在、损坏或既无有效普通尺寸也未最大化时返回 false，仅最大化有效时清空普通尺寸
func loadWindowState(path string) (windowState, bool) {
	if path == "" {
		return windowState{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return windowState{}, false
	}
	var state windowState
	if err := json.Unmarshal(data, &state); err != nil {
		return windowState{}, false
	}
	if !state.validBounds() {
		if !state.Maxed {
			return windowState{}, false
		}
		state.X, state.Y, state.Width, state.Height = 0, 0, 0, 0
	}
	return state, true
}

// saveWindowState 以原子替换的方式把窗口状态写入 path，既无有效普通尺寸也未最大化时不写盘
func saveWindowState(path string, state windowState) error {
	if path == "" {
		return nil
	}
	if !state.hasNormalBounds() {
		if !state.Maxed {
			return nil
		}
		state.X, state.Y, state.Width, state.Height = 0, 0, 0, 0
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".window-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
