//go:build darwin

package chromeauth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultChromeRoot 返回本机 Chrome User Data 目录
func DefaultChromeRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("获取用户主目录: %w", err)
	}
	home = strings.TrimSpace(home)
	if home == "" {
		return "", fmt.Errorf("用户主目录为空")
	}
	return filepath.Join(home, "Library", "Application Support", "Google", "Chrome"), nil
}

// Discover 只读列出本机 Chrome Google 账号
func Discover(chromeRoot string) ([]Account, error) {
	return discoverAccounts(chromeRoot, "v10", false)
}
