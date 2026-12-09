package admin

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

// windowsDrivesRoot 是 Windows 逻辑盘符列表的虚拟路径标识
const windowsDrivesRoot = "__drives__"

// nearestDir 从 raw 向上查找最近的已存在目录，空路径回退到当前目录
func nearestDir(raw string) string {
	path := strings.TrimSpace(raw)
	if path == "" {
		path = "."
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "."
	}
	for current := absolute; ; {
		if info, err := os.Stat(current); err == nil && info.IsDir() {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			if cwd, err := os.Getwd(); err == nil {
				return cwd
			}
			return "."
		}
		current = parent
	}
}

// windowsDrives 返回本机存在的 Windows 盘符根目录列表
func windowsDrives() []string {
	var drives []string
	for letter := 'A'; letter <= 'Z'; letter++ {
		root := string(letter) + `:\`
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			drives = append(drives, root)
		}
	}
	return drives
}

// directories 列出 path 下的子目录供设置页选择认证目录，path 为空时取数据目录；不存在的路径回退到最近的已存在父目录
func (h *handler) directories(c *gin.Context) {
	raw := strings.TrimSpace(c.Query("path"))
	if runtime.GOOS == "windows" && raw == windowsDrivesRoot {
		c.JSON(http.StatusOK, gin.H{"path": "", "parent": "", "directories": windowsDrives()})
		return
	}
	absolute := nearestDir(raw)
	entries, err := os.ReadDir(absolute)
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	names := []string{}
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	parent := filepath.Dir(absolute)
	if parent == absolute {
		if runtime.GOOS == "windows" {
			parent = windowsDrivesRoot
		} else {
			parent = ""
		}
	}
	c.JSON(http.StatusOK, gin.H{"path": absolute, "parent": parent, "directories": names})
}

// pickPath 在桌面版打开系统目录选择对话框，非桌面版返回 404 由前端回退到页内选择器
func (h *handler) pickPath(c *gin.Context) {
	if h.PickPath == nil {
		writeError(c, http.StatusNotFound, "not_found", "当前运行模式不支持系统目录对话框")
		return
	}
	picked, err := h.PickPath(nearestDir(c.Query("path")))
	if err != nil {
		writeError(c, http.StatusInternalServerError, "pick_path_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"path": picked})
}
