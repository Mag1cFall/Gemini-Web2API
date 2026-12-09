//go:build desktop

package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"

	"github.com/Mag1cFall/Gemini-Web2API/internal/desktop"
)

// appName 是桌面版的应用名与数据目录名
const appName = "Gemini-Web2API"

// enterDataDir 让桌面版切换到数据目录，.env、auth 与 data 都在其中：Windows 便携版为可执行文件所在目录，其他系统为用户配置目录下的 Gemini-Web2API
func enterDataDir() error {
	directory, err := desktopDataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("创建数据目录 %s: %w", directory, err)
	}
	return os.Chdir(directory)
}

// desktopDataDir 返回桌面版的数据目录
func desktopDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		executable, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("定位可执行文件: %w", err)
		}
		return filepath.Dir(executable), nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("定位用户配置目录: %w", err)
	}
	return filepath.Join(base, appName), nil
}

// runDefault 以桌面窗口与托盘运行服务，Windows 的 WebView2 数据写入 %LocalAppData%\Gemini-Web2API\WebView2；带 --desktop-window 启动时只运行独立管理窗口子进程
func runDefault(args []string) error {
	if len(args) > 0 && args[0] == "--"+desktop.WindowFlag {
		return desktop.RunWindow()
	}
	hidden := slices.Contains(args, "--"+desktop.HiddenFlag)
	args = slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == "--"+desktop.HiddenFlag })
	cfg, _, err := LoadConfig(args)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位可执行文件: %w", err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("定位用户缓存目录: %w", err)
	}
	var counts atomic.Pointer[func() (int, int)]
	return desktop.Run(desktop.Options{
		Title:     appName,
		DataDir:   filepath.Join(cache, appName, "WebView2"),
		StatePath: filepath.Join(dataDir, "window.json"),
		Hidden:    hidden,
		AccountCounts: func() (int, int) {
			if fn := counts.Load(); fn != nil {
				return (*fn)()
			}
			return 0, 0
		},
		Serve: func(ctx context.Context, ready func(string)) error {
			instance, err := Start(cfg, nil, true)
			if err != nil {
				return err
			}
			instance.executable, instance.restart, instance.pickPath, instance.onReady = executable, desktopRestart, desktop.PickPath, ready
			instance.onCounts = func(fn func() (int, int)) { counts.Store(&fn) }
			return instance.Serve(ctx)
		},
	})
}
