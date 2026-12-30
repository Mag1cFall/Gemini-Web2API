package browserchat

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func remoteSupported() error {
	if os.Geteuid() == 0 {
		return errors.New("请使用非 root 用户运行隔离浏览器")
	}
	if _, err := exec.LookPath("Xtigervnc"); err != nil {
		return errors.New("未安装 tigervnc-standalone-server，无法开启独立虚拟显示")
	}
	return nil
}

// Chrome 的崩溃报告和桌面配置同样需要可写的 HOME。仅给无桌面运行时
// 设置最小环境，避免继承宿主服务的管理口令、代理及桌面总线。
func configureRuntime(cmd *exec.Cmd, profile string) {
	configureProcess(cmd)
	cmd.Dir = profile
	cmd.Env = []string{"HOME=" + profile, "XDG_CONFIG_HOME=" + profile + "/.config", "XDG_CACHE_HOME=" + profile + "/.cache", "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}
}

func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
func stopProcess(cmd *exec.Cmd, done <-chan struct{}) {
	if cmd.Process == nil {
		return
	}
	// 先只通知主进程关闭。给整个进程组发 SIGTERM 会提前结束存储进程，丢失刚完成的登录。
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(4 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}

// 只使用本次登录专属的 X11 显示。RFB 仅监听权限为 0600 的 Unix socket。
func startDisplay(ctx context.Context, displayPath string) (display, error) {
	if err := remoteSupported(); err != nil {
		return display{}, err
	}
	dir, err := os.MkdirTemp("", "gw-display-")
	if err != nil {
		return display{}, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = os.RemoveAll(dir)
		}
	}()
	socket := filepath.Join(dir, "rfb")
	if displayPath != "" {
		socket = displayPath
	}
	auth := filepath.Join(dir, "Xauthority")
	var nonce [18]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return display{}, err
	}
	number := strconv.Itoa(100 + int(binary.BigEndian.Uint16(nonce[:2]))%28000)
	// Xauthority FamilyWild 条目只供这个隔离显示使用，避免密钥出现在进程参数中。
	data := []byte{0xff, 0xff}
	for _, part := range [][]byte{nil, []byte(number), []byte("MIT-MAGIC-COOKIE-1"), nonce[2:]} {
		data = binary.BigEndian.AppendUint16(data, uint16(len(part)))
		data = append(data, part...)
	}
	if err = os.WriteFile(auth, data, 0600); err != nil {
		return display{}, err
	}
	env := []string{"DISPLAY=:" + number, "XAUTHORITY=" + auth, "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}
	cmd := exec.Command("Xtigervnc", ":"+number, "-auth", auth, "-nolisten", "tcp", "-geometry", "1280x800", "-depth", "24", "-rfbport", "-1", "-rfbunixpath", socket, "-rfbunixmode", "0600", "-SecurityTypes", "None", "-localhost", "-AcceptCutText=0", "-SendCutText=0", "-SendPrimary=0", "-SetPrimary=0", "-NeverShared=1", "-DisconnectClients=0", "-desktop", "Gemini Login")
	configureProcess(cmd)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return display{}, fmt.Errorf("虚拟显示启动失败: %w", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	closeScreen := func() {
		select {
		case <-done:
		default:
			stopProcess(cmd, done)
		}
		_ = os.RemoveAll(dir)
	}
	timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(60 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-timeout.Done():
			closeScreen()
			return display{}, timeout.Err()
		case <-done:
			return display{}, errors.New("虚拟显示提前退出，请检查 Xtigervnc 和 X11 依赖")
		case <-tick.C:
			if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
				if _, err = os.Stat("/tmp/.X11-unix/X" + number); err != nil {
					continue
				}
				ready = true
				return display{env: env, socket: socket, close: closeScreen}, nil
			}
		}
	}
}
