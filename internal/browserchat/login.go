// Package browserchat 管理本服务独占的浏览器配置。交互登录阶段只打开浏览器，
// 验证只检查用户指定站点的 Gemini 页面，其他页面不运行脚本。
package browserchat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	Personal      = "personal"
	Enterprise    = "enterprise"
	LoginLifetime = 10 * time.Minute
)

func ValidTarget(s string) bool { return s == Personal || s == Enterprise }

func Executable() (string, error) {
	if sock := workerSocket(); sock != "" {
		if info, err := os.Stat(sock); err == nil && filepath.IsAbs(sock) && info.Mode()&os.ModeSocket != 0 {
			return sock, nil
		}
		return "", errors.New("独立浏览器服务尚未就绪")
	}
	if override := os.Getenv("GEMINI_BROWSER_EXECUTABLE"); override != "" {
		if filepath.IsAbs(override) {
			if p, err := exec.LookPath(override); err == nil {
				return p, nil
			}
		}
		return "", errors.New("GEMINI_BROWSER_EXECUTABLE 必须指向可执行的浏览器绝对路径")
	}
	names := []string{"chromium", "google-chrome-stable", "google-chrome", "chromium-browser"}
	switch runtime.GOOS {
	case "windows":
		names = nil
		for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
			if !filepath.IsAbs(root) {
				continue
			}
			for _, rel := range []string{"Google/Chrome/Application/chrome.exe", "Microsoft/Edge/Application/msedge.exe"} {
				names = append(names, filepath.Join(root, rel))
			}
		}
	case "darwin":
		names = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"}
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil && filepath.IsAbs(p) {
			return p, nil
		}
	}
	return "", errors.New("服务端未找到 Chrome 或 Chromium，请安装浏览器或配置 GEMINI_BROWSER_EXECUTABLE")
}

// 远程模式仅在管理员明确启用的 Linux 主机上使用独立显示，绝不连接宿主桌面。
func Mode() (string, error) {
	if workerSocket() != "" {
		_, err := Executable()
		return "remote", err
	}
	if os.Getenv("GEMINI_BROWSER_LOGIN_REMOTE") == "true" {
		if err := remoteSupported(); err != nil {
			return "remote", err
		}
		return "remote", nil
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return "window", errors.New("服务器没有桌面，请安装浏览器版镜像并开启独立远程登录窗口")
	}
	return "window", nil
}

// 新账号用不可由调用方指定的目录，取消登录不会删除任何已有账号。
func NewProfile(root string) (string, error) {
	base, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", err
	}
	folder := filepath.Join(base, "browser-"+hex.EncodeToString(nonce[:]))
	if err = os.Mkdir(folder, 0700); err != nil {
		return "", err
	}
	profile := filepath.Join(folder, "profile")
	if err = os.Mkdir(profile, 0700); err != nil {
		_ = os.Remove(folder)
		return "", err
	}
	return profile, nil
}

func ValidProfile(profile string) bool {
	folder := filepath.Dir(profile)
	id := filepath.Base(folder)
	suffix, ok := strings.CutPrefix(id, "browser-")
	if !ok || len(suffix) != 32 || filepath.Base(profile) != "profile" || !filepath.IsAbs(profile) {
		return false
	}
	if _, err := hex.DecodeString(suffix); err != nil {
		return false
	}
	for _, p := range []string{folder, profile} {
		if stat, err := os.Lstat(p); err != nil || !stat.IsDir() || stat.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// 账号重新验证和请求可能来自不同的 Client，按配置目录串行化两者。
type profileLock struct {
	ref  int
	busy chan struct{}
}

var profileLocks = struct {
	sync.Mutex
	items map[string]*profileLock
}{items: make(map[string]*profileLock)}

func lockProfile(ctx context.Context, profile string) (func(), error) {
	profileLocks.Lock()
	lock := profileLocks.items[profile]
	if lock == nil {
		lock = &profileLock{busy: make(chan struct{}, 1)}
		profileLocks.items[profile] = lock
	}
	lock.ref++
	profileLocks.Unlock()
	put := func() {
		profileLocks.Lock()
		defer profileLocks.Unlock()
		lock.ref--
		if lock.ref == 0 {
			delete(profileLocks.items, profile)
		}
	}
	select {
	case lock.busy <- struct{}{}:
		return func() { <-lock.busy; put() }, nil
	case <-ctx.Done():
		put()
		return nil, ctx.Err()
	}
}

// Profile 只由 NewProfile 生成，清理限定在随机目录下的 profile 内。
func Discard(profile string) error {
	release, err := lockProfile(context.Background(), profile)
	if err != nil {
		return err
	}
	defer release()
	return discardLocked(profile)
}

func discardLocked(profile string) error {
	if !ValidProfile(profile) {
		return errors.New("拒绝清理非专属浏览器目录")
	}
	if workerSocket() != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := workerCall(ctx, workerRequest{Op: "discard", ID: browserID(profile)}, nil); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(profile); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(profile)) // 只删除空父目录，绝不删除其他账号文件
	return nil
}

type display struct {
	env    []string
	socket string
	close  func()
}

// Keep the browser's writable home stable when the virtual X server is replaced.
func displayEnvironment(d display, profile string) []string {
	env := make([]string, 0, len(d.env)+2)
	for _, item := range d.env {
		if !strings.HasPrefix(item, "HOME=") {
			env = append(env, item)
		}
	}
	return append(env, "HOME="+profile, "XDG_CONFIG_HOME="+filepath.Join(profile, ".config"), "XDG_CACHE_HOME="+filepath.Join(profile, ".cache"))
}

type Window struct {
	workerCancel context.CancelFunc
	pipe         *pagePipe
	command      *exec.Cmd
	screen       display
	done         chan struct{}
	once         sync.Once
}

func Open(ctx context.Context, profile, target, mode, proxy string) (*Window, error) {
	if workerSocket() != "" {
		if mode != "remote" || !ValidTarget(target) || !ValidProfile(profile) {
			return nil, errors.New("无效的独立浏览器配置")
		}
		if _, err := runtimeProxy(proxy); err != nil {
			return nil, err
		}
		return workerWindow(ctx, profile, target, proxy)
	}
	return openLocal(ctx, profile, target, mode, proxy, "", true)
}
func openLocal(ctx context.Context, profile, target, mode, proxy, displayPath string, interactive bool) (*Window, error) {
	if !ValidProfile(profile) || !ValidTarget(target) {
		return nil, errors.New("无效的独立浏览器配置")
	}
	executable, err := Executable()
	if err != nil {
		return nil, err
	}
	network, err := runtimeProxy(proxy)
	if err != nil {
		return nil, errors.New("浏览器仅支持无需认证的 HTTP 或 SOCKS5 代理，请核对 GEMINI_BROWSER_PROXY")
	}
	var screen display
	if mode == "remote" {
		screen, err = startDisplay(ctx, displayPath)
		if err != nil {
			return nil, err
		}
	} else {
		screen = display{close: func() {}}
	}
	// 使用浏览器原生登录界面。远程窗口仅使用本进程持有的管道，登录时不连接页面。
	args := []string{"--user-data-dir=" + profile, "--restore-last-session", "--no-first-run", "--no-default-browser-check", "--disable-background-mode", "--disable-sync", "--disable-extensions", "--disable-save-password-bubble", network, "--new-window"}
	if mode == "remote" {
		args = append(args, "--remote-debugging-pipe", "--ozone-platform=x11", "--window-position=0,0", "--window-size=1280,800", "--disable-dev-shm-usage")
	}
	if !interactive {
		args = append(args, "about:blank")
	} else if target == Enterprise {
		args = append(args, "https://enterprise.gemini.google.com/")
	} else {
		args = append(args, "https://gemini.google.com/app")
	}
	cmd := exec.Command(executable, args...)
	var pipe *pagePipe
	if mode == "remote" {
		cmd.Env = displayEnvironment(screen, profile)
		var releaseChild func()
		pipe, releaseChild, err = newPagePipe(cmd)
		if err != nil {
			screen.close()
			return nil, err
		}
		defer releaseChild()
	}
	cmd.Dir = profile
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		if pipe != nil {
			pipe.close()
		}
		screen.close()
		return nil, fmt.Errorf("启动独立浏览器失败: %w", err)
	}
	w := &Window{pipe: pipe, command: cmd, screen: screen, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		if pipe != nil {
			pipe.close()
		}
		close(w.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			w.Close()
		case <-w.done:
		}
	}()
	return w, nil
}

func (w *Window) Closed() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}
func (w *Window) Done() <-chan struct{} { return w.done }
func (w *Window) Connect(ctx context.Context) (net.Conn, error) {
	if w.Closed() || w.screen.socket == "" {
		return nil, errors.New("登录窗口已关闭")
	}
	return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", w.screen.socket)
}
func (w *Window) Close() {
	w.once.Do(func() {
		if w.workerCancel != nil {
			w.workerCancel()
			<-w.done
			return
		}
		if !w.Closed() && w.pipe != nil {
			w.pipe.shutdown()
			select {
			case <-w.done:
			case <-time.After(3 * time.Second):
			}
		}
		if !w.Closed() {
			stopProcess(w.command, w.done)
		}
		w.screen.close()
	})
}
