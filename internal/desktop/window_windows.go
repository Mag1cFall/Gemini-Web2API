//go:build desktop && windows

package desktop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

// procAllowSetForegroundWindow 授予独立窗口子进程前台聚焦权限，确保托盘唤回与第二实例能把窗口带到前台
var procAllowSetForegroundWindow = windows.NewLazySystemDLL("user32.dll").NewProc("AllowSetForegroundWindow")

// procIsWindowVisible 判断窗口当前是否可见，用于隐藏期间屏蔽 Alt 与 F10 的系统菜单模式
var procIsWindowVisible = windows.NewLazySystemDLL("user32.dll").NewProc("IsWindowVisible")

var (
	ole32DLL            = windows.NewLazySystemDLL("ole32.dll")
	procOleInitialize   = ole32DLL.NewProc("OleInitialize")
	procOleUninitialize = ole32DLL.NewProc("OleUninitialize")
)

const (
	wmSysCommand = 0x0112
	scKeyMenu    = 0xF100
)

// shouldSuppressKeyMenu 报告是否应在窗口不可见时吞掉 WM_SYSCOMMAND/SC_KEYMENU，防止隐藏期间按 Alt 或 F10 进入系统菜单模式并占住鼠标捕获
func shouldSuppressKeyMenu(hwnd uintptr, msg uint32, wParam uintptr) bool {
	if msg != wmSysCommand || wParam&0xfff0 != scKeyMenu {
		return false
	}
	visible, _, _ := procIsWindowVisible.Call(hwnd)
	return visible == 0
}

// windowInit 是主进程写入窗口子进程标准输入首行的启动配置
type windowInit struct {
	Title   string           `json:"title"`
	URL     string           `json:"url"`
	DataDir string           `json:"dataDir"`
	Bounds  application.Rect `json:"bounds"`
	Maxed   bool             `json:"maxed"`
}

// windowCommand 是主进程发往窗口子进程的控制指令
type windowCommand struct {
	Cmd  string `json:"cmd"`
	Path string `json:"path,omitempty"`
}

// windowEvent 是窗口子进程经标准输出上报给主进程的事件
type windowEvent struct {
	Event     string           `json:"event"`
	Value     string           `json:"value,omitempty"`
	Error     string           `json:"error,omitempty"`
	Bounds    application.Rect `json:"bounds,omitempty"`
	Maxed     bool             `json:"maxed,omitempty"`
	Minimised bool             `json:"minimised,omitempty"`
}

// pickResult 是窗口子进程返回的目录选择结果
type pickResult struct {
	path string
	err  string
}

// windowHost 管理 Windows 上的独立窗口子进程与关联的作业对象
type windowHost struct {
	child   *windowProcess
	jobOnce sync.Once
	job     windows.Handle
}

// windowProcess 是运行中的独立窗口子进程及其标准输入控制通道
type windowProcess struct {
	cmd        *exec.Cmd
	pid        int
	showCh     chan struct{}
	pickCh     chan string
	pickMu     sync.Mutex
	pickWaiter chan pickResult
	quitCh     chan struct{}
	quitOnce   sync.Once
	done       chan struct{}
	closing    atomic.Bool
	quitting   atomic.Bool
	diagMu     sync.Mutex
	exitReason string
	stderrTail []string
}

// setExitReason 记录子进程上报的首个退出原因
func (p *windowProcess) setExitReason(reason string) {
	if reason == "" {
		return
	}
	p.diagMu.Lock()
	if p.exitReason == "" {
		p.exitReason = reason
	}
	p.diagMu.Unlock()
}

// reason 返回子进程上报的退出原因
func (p *windowProcess) reason() string {
	p.diagMu.Lock()
	defer p.diagMu.Unlock()
	return p.exitReason
}

// addStderr 保留最近若干行非正常启停的子进程标准错误供异常退出时记入日志
func (p *windowProcess) addStderr(line string) {
	if isBenignWindowStderr(line) {
		return
	}
	const maxLines = 6
	p.diagMu.Lock()
	if len(p.stderrTail) >= maxLines {
		copy(p.stderrTail, p.stderrTail[1:])
		p.stderrTail[maxLines-1] = strings.TrimSpace(line)
	} else {
		p.stderrTail = append(p.stderrTail, strings.TrimSpace(line))
	}
	p.diagMu.Unlock()
}

// stderrSummary 返回合并后的子进程诊断输出摘要
func (p *windowProcess) stderrSummary() string {
	p.diagMu.Lock()
	defer p.diagMu.Unlock()
	return strings.Join(p.stderrTail, " | ")
}

// requestShow 非阻塞请求窗口子进程显示并聚焦
func (p *windowProcess) requestShow() {
	select {
	case p.showCh <- struct{}{}:
	default:
	}
}

// requestQuit 通知窗口子进程退出，多次调用幂等
func (p *windowProcess) requestQuit() {
	p.quitting.Store(true)
	p.quitOnce.Do(func() { close(p.quitCh) })
}

// openWindow 在服务开始监听后启动首个独立窗口子进程
func (s *shell) openWindow() {
	s.showWindow()
}

// showWindow 在窗口子进程不存在时启动它，存在时授予前台权限并通知其显示与聚焦；旧子进程正在关闭退出时等其结束再启动新进程
func (s *shell) showWindow() {
	s.opening.Lock()
	defer s.opening.Unlock()
	if s.shuttingDown.Load() {
		return
	}
	s.mu.Lock()
	child := s.windows.child
	s.mu.Unlock()
	if child != nil && child.closing.Load() {
		select {
		case <-child.done:
		case <-time.After(5 * time.Second):
			child.requestQuit()
			if child.cmd.Process != nil {
				_ = child.cmd.Process.Kill()
			}
			<-child.done
		}
		s.mu.Lock()
		child = s.windows.child
		s.mu.Unlock()
	}
	if child == nil {
		s.startWindowLocked()
		return
	}
	allowSetForegroundWindow(child.pid)
	child.requestShow()
}

// startWindowLocked 启动新的独立窗口子进程并接管其标准输入、输出与错误管道；调用方须持有 s.opening
func (s *shell) startWindowLocked() {
	if s.shuttingDown.Load() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		logging.Error(logging.SourceService, "启动桌面窗口失败", "错误", err)
		return
	}
	s.mu.Lock()
	initCfg := windowInit{
		Title:   s.options.Title,
		URL:     pageAt(s.page, s.route),
		DataDir: s.dataDir,
		Bounds:  s.bounds,
		Maxed:   s.maxed,
	}
	s.mu.Unlock()
	initLine, err := json.Marshal(initCfg)
	if err != nil {
		logging.Error(logging.SourceService, "编码桌面窗口配置失败", "错误", err)
		return
	}

	cmd := exec.Command(exe, "--"+WindowFlag)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		logging.Error(logging.SourceService, "创建桌面窗口输入管道失败", "错误", err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		logging.Error(logging.SourceService, "创建桌面窗口输出管道失败", "错误", err)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		logging.Error(logging.SourceService, "创建桌面窗口错误管道失败", "错误", err)
		return
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		logging.Error(logging.SourceService, "启动桌面窗口进程失败", "错误", err)
		return
	}
	s.windows.assignJob(cmd.Process.Pid)
	if _, err := stdin.Write(append(initLine, '\n')); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		logging.Error(logging.SourceService, "发送桌面窗口配置失败", "错误", err)
		return
	}
	allowSetForegroundWindow(cmd.Process.Pid)

	child := &windowProcess{
		cmd:    cmd,
		pid:    cmd.Process.Pid,
		showCh: make(chan struct{}, 1),
		pickCh: make(chan string, 1),
		quitCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	s.mu.Lock()
	s.windows.child = child
	s.mu.Unlock()

	stopWrite := make(chan struct{})
	go writeWindowCommands(stdin, child.showCh, child.pickCh, child.quitCh, stopWrite)

	var loggedErr atomic.Bool
	var pipes sync.WaitGroup
	pipes.Add(2)
	go func() {
		defer pipes.Done()
		s.readWindowEvents(stdout, child, &loggedErr)
	}()
	go func() {
		defer pipes.Done()
		readWindowStderr(stderr, child, &loggedErr)
	}()
	go func() {
		pipes.Wait()
		waitErr := cmd.Wait()
		close(stopWrite)
		s.mu.Lock()
		if s.windows.child == child {
			s.windows.child = nil
		}
		s.mu.Unlock()
		logWindowExit(waitErr, child.closing.Load(), child.quitting.Load(), loggedErr.Load(), child.reason(), child.stderrSummary())
		close(child.done)
	}()
}

// writeWindowCommands 串行把控制指令写入窗口子进程的标准输入并在退出时关闭写端
func writeWindowCommands(stdin io.WriteCloser, showCh <-chan struct{}, pickCh <-chan string, quitCh, stopCh <-chan struct{}) {
	defer stdin.Close()
	showLine := []byte(`{"cmd":"show"}` + "\n")
	quitLine := []byte(`{"cmd":"quit"}` + "\n")
	for {
		select {
		case <-quitCh:
			_, _ = stdin.Write(quitLine)
			return
		case <-stopCh:
			return
		case <-showCh:
			if _, err := stdin.Write(showLine); err != nil {
				return
			}
		case start := <-pickCh:
			line, err := json.Marshal(windowCommand{Cmd: "pick", Path: start})
			if err != nil {
				continue
			}
			if _, err := stdin.Write(append(line, '\n')); err != nil {
				return
			}
		}
	}
}

// readWindowEvents 持续读取窗口子进程标准输出上的 JSON 事件并同步到主进程
func (s *shell) readWindowEvents(stdout io.Reader, child *windowProcess, loggedErr *atomic.Bool) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var ev windowEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "message":
			s.handle(ev.Value)
		case "state":
			s.recordWindowState(ev.Bounds, ev.Maxed, ev.Minimised)
		case "closing":
			s.recordWindowState(ev.Bounds, ev.Maxed, ev.Minimised)
			child.closing.Store(true)
		case "exit":
			child.setExitReason(ev.Value)
		case "error":
			loggedErr.Store(true)
			logging.Error(logging.SourceService, "桌面窗口错误", "错误", ev.Value)
		case "warn":
			logging.Warn(logging.SourceService, "桌面窗口警告", "内容", ev.Value)
		case "picked":
			child.pickMu.Lock()
			waiter := child.pickWaiter
			child.pickWaiter = nil
			child.pickMu.Unlock()
			if waiter != nil {
				waiter <- pickResult{path: ev.Value, err: ev.Error}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		logging.Warn(logging.SourceService, "读取桌面窗口事件流出错", "错误", err)
	}
}

// readWindowStderr 把窗口子进程的标准错误转写到父进程标准错误，提取 [WebView2 Error] 记入服务日志并缓存其余诊断行
func readWindowStderr(stderr io.Reader, child *windowProcess, loggedErr *atomic.Bool) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = fmt.Fprintln(os.Stderr, line)
		if _, text, ok := strings.Cut(line, "[WebView2 Error] "); ok {
			loggedErr.Store(true)
			logging.Error(logging.SourceService, "桌面窗口错误", "错误", strings.TrimSpace(text))
			continue
		}
		child.addStderr(line)
	}
	if err := scanner.Err(); err != nil {
		logging.Warn(logging.SourceService, "读取桌面窗口错误流出错", "错误", err)
	}
}

// closeWindow 通知当前窗口子进程退出并等待其结束，超时后强制终止；主进程退出与在线更新重启前调用
func (s *shell) closeWindow() {
	s.opening.Lock()
	defer s.opening.Unlock()
	s.mu.Lock()
	child := s.windows.child
	s.mu.Unlock()
	if child == nil {
		return
	}
	child.requestQuit()
	select {
	case <-child.done:
	case <-time.After(3 * time.Second):
		if child.cmd.Process != nil {
			_ = child.cmd.Process.Kill()
		}
		<-child.done
	}
}

// handleWindowAction 在 Windows 上由窗口子进程本地执行，主进程不直接持有窗口
func (s *shell) handleWindowAction(string) {}

// setBusy 在 Windows 上由窗口子进程本地维护，主进程不直接持有窗口
func (s *shell) setBusy(bool) {}

// pickPath 在 Windows 上优先交由当前窗口子进程打开依附于主窗口的系统目录选择对话框，无窗口时由主进程直接打开
func (s *shell) pickPath(start string) (string, error) {
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	s.mu.Lock()
	child := s.windows.child
	s.mu.Unlock()
	if child == nil || child.closing.Load() || child.quitting.Load() {
		dialog := s.app.Dialog.OpenFile().
			CanChooseDirectories(true).
			CanChooseFiles(false).
			CanCreateDirectories(true)
		if start != "" {
			dialog.SetDirectory(start)
		}
		return dialog.PromptForSingleSelection()
	}
	res := make(chan pickResult, 1)
	child.pickMu.Lock()
	child.pickWaiter = res
	child.pickMu.Unlock()
	select {
	case child.pickCh <- start:
	case <-child.done:
		return "", nil
	}
	select {
	case result := <-res:
		if result.err != "" {
			return "", errors.New(result.err)
		}
		return result.path, nil
	case <-child.done:
		return "", nil
	}
}

// assignJob 把窗口子进程加入带 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE 的作业对象，确保主进程异常终止时不残留孤儿窗口进程
func (h *windowHost) assignJob(pid int) {
	h.jobOnce.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			_ = windows.CloseHandle(job)
			return
		}
		h.job = job
	})
	if h.job == 0 {
		return
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	_ = windows.AssignProcessToJobObject(h.job, proc)
	_ = windows.CloseHandle(proc)
}

// allowSetForegroundWindow 授予目标进程把窗口置顶到前台的权限
func allowSetForegroundWindow(pid int) {
	_, _, _ = procAllowSetForegroundWindow.Call(uintptr(uint32(pid)))
}

// runWindowWindowsOptions 在窗口子进程的 Windows 配置上拦截隐藏窗口的 SC_KEYMENU
func runWindowWindowsOptions(dataDir string) application.WindowsOptions {
	options := windowWindowsOptions(dataDir)
	options.WndProcInterceptor = func(hwnd uintptr, msg uint32, wParam, lParam uintptr) (uintptr, bool) {
		if shouldSuppressKeyMenu(hwnd, msg, wParam) {
			return 0, true
		}
		return 0, false
	}
	return options
}

// windowThreadWaitMS 是等待界面线程退出的最长时间（毫秒）
const windowThreadWaitMS = 5000

// windowQuitTimeout 是通知 Wails 退出后等待 app.Run 返回的最长时间，超时且 app.Run 仍未返回时才强制结束进程
const windowQuitTimeout = 6 * time.Second

// runWindowUIThread 在独立的已锁定系统线程上运行 fn 并等待该线程结束，确保 WebView2 的线程局部对象（TSFBridgeImpl）在 ExitProcess/LdrShutdownProcess 销毁 CoreMessaging 之前经 DLL_THREAD_DETACH 正常释放
func runWindowUIThread(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	type outcome struct {
		err     error
		threadH windows.Handle
	}
	done := make(chan outcome, 1)
	go func() {
		// 不调用 UnlockOSThread，使 goroutine 退出时 Go 终止该系统线程并触发 DLL_THREAD_DETACH
		runtime.LockOSThread()
		threadH, _ := windows.OpenThread(windows.SYNCHRONIZE, false, windows.GetCurrentThreadId())
		hr, _, _ := procOleInitialize.Call(0)
		oleInit := int32(hr) >= 0
		err := fn()
		if oleInit {
			_, _, _ = procOleUninitialize.Call()
		}
		done <- outcome{err: err, threadH: threadH}
	}()
	res := <-done
	if res.threadH != 0 {
		wait, waitErr := windows.WaitForSingleObject(res.threadH, windowThreadWaitMS)
		_ = windows.CloseHandle(res.threadH)
		if waitErr != nil || wait != windows.WAIT_OBJECT_0 {
			log.Print(fmt.Sprintf("等待窗口界面线程退出未完成: wait=%d err=%v", wait, waitErr))
		}
	}
	return res.err
}

// RunWindow 作为 Windows 独立窗口子进程运行：从标准输入首行读取配置并创建 WebviewWindow，关闭窗口或父进程退出时上报退出原因并结束本进程
func RunWindow() error {
	log.SetOutput(os.Stderr)
	var outMu sync.Mutex
	send := func(ev windowEvent) {
		data, err := json.Marshal(ev)
		if err != nil {
			return
		}
		outMu.Lock()
		_, _ = os.Stdout.Write(append(data, '\n'))
		outMu.Unlock()
	}
	var exitOnce sync.Once
	sendExit := func(reason string) {
		exitOnce.Do(func() { send(windowEvent{Event: "exit", Value: reason}) })
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	if !scanner.Scan() {
		sendExit("stdin_eof_init")
		return nil
	}
	var initCfg windowInit
	if err := json.Unmarshal(scanner.Bytes(), &initCfg); err != nil {
		sendExit("invalid_init")
		return nil
	}

	return runWindowUIThread(func() error {
		return runWindowLoop(initCfg, scanner, send, sendExit)
	})
}

// runWindowLoop 在当前锁定的系统线程上初始化 Wails、WebviewWindow 与消息循环
func runWindowLoop(initCfg windowInit, scanner *bufio.Scanner, send func(windowEvent), sendExit func(string)) error {

	var (
		mu           sync.Mutex
		window       *application.WebviewWindow
		webviewReady bool
		pendingShow  bool
		busy         bool
		closing      bool
		forceQuit    bool
		quitReason   string
		exiting      bool
	)

	app := application.New(application.Options{
		Name:                        initCfg.Title,
		Icon:                        icon,
		DisableDefaultSignalHandler: true,
		Windows:                     runWindowWindowsOptions(initCfg.DataDir),
		RawMessageHandler: func(_ application.Window, message string, _ *application.OriginInfo) {
			if action, ok := strings.CutPrefix(message, windowPrefix); ok && windowActions[action] != nil {
				mu.Lock()
				w := window
				mu.Unlock()
				if w != nil {
					windowActions[action](w)
				}
				return
			}
			if value, ok := strings.CutPrefix(message, busyPrefix); ok {
				mu.Lock()
				busy = value == "1"
				w, release := window, !busy && closing && !exiting
				mu.Unlock()
				if release && w != nil {
					w.Close()
				}
				return
			}
			send(windowEvent{Event: "message", Value: message})
		},
		ErrorHandler:   func(err error) { send(windowEvent{Event: "error", Value: err.Error()}) },
		WarningHandler: func(message string) { send(windowEvent{Event: "warn", Value: message}) },
	})

	w := newWebviewWindow(app, initCfg.Title, initCfg.URL, initCfg.Bounds, initCfg.Maxed)
	mu.Lock()
	window = w
	mu.Unlock()

	markWebviewReady := func(*application.WindowEvent) {
		mu.Lock()
		if webviewReady {
			mu.Unlock()
			return
		}
		webviewReady = true
		showNow := pendingShow && !exiting
		pendingShow = false
		target := window
		mu.Unlock()
		if showNow && target != nil {
			go func() {
				target.Show()
				target.UnMinimise()
				target.Focus()
			}()
		}
	}
	w.OnWindowEvent(events.Windows.WindowShow, markWebviewReady)
	w.OnWindowEvent(events.Windows.WebViewNavigationCompleted, markWebviewReady)

	var (
		loopDone   atomic.Bool
		forceTimer atomic.Pointer[time.Timer]
	)
	defer func() {
		loopDone.Store(true)
		if timer := forceTimer.Swap(nil); timer != nil {
			timer.Stop()
		}
	}()
	// scheduleForceExit 在通知 Wails 退出后兜底结束仍未返回的进程；app.Run 返回后立即取消，避免打断 runWindowUIThread 等待线程销毁
	scheduleForceExit := func() {
		var timer *time.Timer
		timer = time.AfterFunc(windowQuitTimeout, func() {
			if !loopDone.Load() {
				os.Exit(0)
			}
		})
		if prev := forceTimer.Swap(timer); prev != nil {
			prev.Stop()
		}
	}

	scheduleAppQuit := func() {
		go func() {
			time.Sleep(100 * time.Millisecond)
			scheduleForceExit()
			app.Quit()
		}()
	}

	w.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		maxed, minimised, bounds := w.IsMaximised(), w.IsMinimised(), w.Bounds()
		mu.Lock()
		keep := !forceQuit && busy
		reason := "window_closed"
		if forceQuit && quitReason != "" {
			reason = quitReason
		}
		if keep {
			closing = true
		} else {
			busy, closing, exiting = false, false, true
		}
		mu.Unlock()
		if keep {
			send(windowEvent{Event: "state", Bounds: bounds, Maxed: maxed, Minimised: minimised})
			event.Cancel()
			w.Hide()
			return
		}
		send(windowEvent{Event: "closing", Bounds: bounds, Maxed: maxed, Minimised: minimised})
		sendExit(reason)
		scheduleAppQuit()
	})

	quitApp := func(reason string) {
		mu.Lock()
		if exiting {
			mu.Unlock()
			return
		}
		forceQuit = true
		quitReason = reason
		ready := webviewReady
		target := window
		mu.Unlock()
		if !ready {
			sendExit(reason + "_before_ready")
			scheduleForceExit()
			app.Quit()
			return
		}
		if target != nil {
			maxed, minimised, bounds := target.IsMaximised(), target.IsMinimised(), target.Bounds()
			send(windowEvent{Event: "state", Bounds: bounds, Maxed: maxed, Minimised: minimised})
			sendExit(reason)
			scheduleForceExit()
			target.Close()
			return
		}
		sendExit(reason)
		scheduleForceExit()
		app.Quit()
	}

	go func() {
		for scanner.Scan() {
			var cmd windowCommand
			if err := json.Unmarshal(scanner.Bytes(), &cmd); err != nil {
				continue
			}
			switch cmd.Cmd {
			case "show":
				mu.Lock()
				gone := exiting
				ready := webviewReady
				if !gone {
					closing = false
					if !ready {
						pendingShow = true
					}
				}
				target := window
				mu.Unlock()
				if ready && !gone && target != nil {
					target.Show()
					target.UnMinimise()
					target.Focus()
				}
			case "pick":
				path := cmd.Path
				mu.Lock()
				target := window
				gone := exiting
				mu.Unlock()
				if gone {
					send(windowEvent{Event: "picked"})
					continue
				}
				go func() {
					dialog := app.Dialog.OpenFile().
						CanChooseDirectories(true).
						CanChooseFiles(false).
						CanCreateDirectories(true)
					if path != "" {
						dialog.SetDirectory(path)
					}
					if target != nil {
						dialog.AttachToWindow(target)
					}
					picked, err := dialog.PromptForSingleSelection()
					if err != nil {
						send(windowEvent{Event: "picked", Error: err.Error()})
						return
					}
					send(windowEvent{Event: "picked", Value: picked})
				}()
			case "quit":
				quitApp("parent_quit")
				return
			}
		}
		quitApp("stdin_eof")
	}()

	err := app.Run()
	if err != nil {
		send(windowEvent{Event: "error", Value: err.Error()})
		return err
	}
	sendExit("run_return")
	return nil
}
