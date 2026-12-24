// Package app 装配配置、日志、账号、请求账本与 HTTP 服务并管理其生命周期
package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/accounts"
	"github.com/Mag1cFall/Gemini-Web2API/internal/adapter"
	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/chromeauth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"

	"github.com/gofrs/flock"
	"github.com/joho/godotenv"
	"golang.org/x/term"
)

// shutdownGrace 是停机时等待活动请求结束的最长时间
const shutdownGrace = 10 * time.Second

// dataDir 是请求账本与实例锁所在目录
const dataDir = "data"

// lockPath 是运行中的服务持有的实例锁
var lockPath = filepath.Join(dataDir, "gemini-web2api.lock")

// servedAuthPath 是运行中的服务记录实际读取的认证路径与导入账号目录的文件
var servedAuthPath = filepath.Join(dataDir, "served-auth.json")

// envPath 是管理端写回配置的文件
const envPath = ".env"

// logFilePath 是开启日志文件时写入的轮转日志
var logFilePath = filepath.Join(dataDir, "logs", "gemini-web2api.log")

// crashFilePath 是未恢复的 panic 与运行时致命错误的输出文件
var crashFilePath = filepath.Join(dataDir, "logs", "crash.log")

// dotenvKeys 是启动时从 .env 写入进程环境的变量名，启动前已有的环境变量不在其中
var dotenvKeys []string

// Main 分派首次配置、版本查询与默认服务
func Main(args []string) error {
	if err := enterDataDir(); err != nil {
		return err
	}
	loadDotenv()
	if len(args) != 0 {
		switch args[0] {
		case "setup":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			attachConsole(cancel)
			return chromeauth.RunSetup(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr, term.IsTerminal(int(os.Stdin.Fd())), servedAuthPaths())
		case "version", "--version", "-version":
			attachConsole(nil)
			fmt.Println("Gemini-Web2API " + Version())
			return nil
		}
	}
	if slices.ContainsFunc(args, func(arg string) bool { return arg == "-h" || arg == "-help" || arg == "--help" }) {
		attachConsole(nil)
	}
	return runDefault(args)
}

// servedAuthPaths 返回当前数据目录中运行的服务实际读取的认证路径与导入账号的目录，没有服务在运行时为空
func servedAuthPaths() []string {
	lock := flock.New(lockPath)
	if locked, err := lock.TryLock(); err != nil || locked {
		_ = lock.Unlock()
		return nil
	}
	var paths []string
	data, _ := os.ReadFile(servedAuthPath)
	_ = json.Unmarshal(data, &paths)
	return paths
}

// loadDotenv 把 .env 中进程环境没有的变量写入进程环境并记入 dotenvKeys
func loadDotenv() {
	values, err := godotenv.Read()
	if err != nil {
		return
	}
	for key, value := range values {
		if _, ok := os.LookupEnv(key); !ok {
			_ = os.Setenv(key, value)
			dotenvKeys = append(dotenvKeys, key)
		}
	}
}

// unloadDotenv 移除启动时从 .env 写入的变量，重启后的新进程按当前 .env 读取配置
func unloadDotenv() {
	for _, key := range dotenvKeys {
		_ = os.Unsetenv(key)
	}
}

// version 是发行构建经 -ldflags -X 写入的版本号
var version string

// Version 返回发行构建写入的版本号，未写入时返回模块版本与提交
func Version() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(devel)"
	}
	version := info.Main.Version
	if version == "" {
		version = "(devel)"
	}
	revision, modified := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if version == "(devel)" && revision != "" {
		if len(revision) > 7 {
			revision = revision[:7]
		}
		version += " " + revision
		if modified {
			version += "-dirty"
		}
	}
	return version
}

// LoadConfig 读取 .env 与启动参数，同时返回启动后是否打开管理页
func LoadConfig(args []string) (config.Config, bool, error) {
	cfg := config.Load()
	cfg.Locked = map[string]string{}
	for key := range config.Defaults {
		if _, ok := os.LookupEnv(key); ok && !slices.Contains(dotenvKeys, key) {
			cfg.Locked[key] = "env"
		}
	}
	openUI, err := ParseFlags(args, &cfg)
	if err != nil {
		return config.Config{}, false, err
	}
	if len(cfg.AuthStatePaths) == 0 {
		return config.Config{}, false, fmt.Errorf("请通过 --auth 或 GEMINI_AUTH_STATES 提供认证状态文件")
	}
	return cfg, openUI, nil
}

// Instance 是已取得实例锁并占用端口、尚未开始服务的进程
type Instance struct {
	cfg      config.Config
	lock     *flock.Flock
	listener net.Listener
	// reserved 是被 Windows 保留而改用后续端口的配置地址，没有改用时为空
	reserved string
	started  time.Time
	desktop  bool
	// openUI 表示服务开始接受请求后用系统浏览器打开管理页
	openUI bool
	// executable 是在线更新替换的可执行文件
	executable string
	// restart 在在线更新安装完成后重启到新版本
	restart func()
	// pickPath 在桌面版弹出系统目录选择对话框，命令行模式为 nil
	pickPath func(start string) (string, error)
	// onReady 在 HTTP 服务器开始监听后以管理端地址调用，命令行模式为 nil
	onReady func(url string)
	// onCounts 在账号池创建后注册就绪与总账号数的读取函数，命令行模式为 nil
	onCounts func(func() (ready, total int))
}

// Start 配置日志与日志文件，取得数据目录的实例锁并监听端口，logWriter 为 nil 时写标准错误
func Start(cfg config.Config, logWriter io.Writer, desktop bool) (*Instance, error) {
	started := time.Now()
	logging.Setup(logging.Options{Level: cfg.LogLevel, Format: cfg.LogFormat, Writer: logWriter})
	if err := logging.SetFile(logFilePath, cfg.LogFile, cfg.LogMaxTotalMB); err != nil {
		return nil, fmt.Errorf("打开日志文件: %w", err)
	}
	if err := setCrashOutput(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录: %w", err)
	}
	lock := flock.New(lockPath)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("获取实例锁: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("同一目录已有 Gemini-Web2API 实例在运行（%s）", lockPath)
	}
	served, _ := json.Marshal(append(slices.Clone(cfg.AuthStatePaths), authDir(cfg.AuthStatePaths)))
	if err := os.WriteFile(servedAuthPath, served, 0o600); err != nil {
		_ = lock.Unlock()
		return nil, fmt.Errorf("记录认证路径: %w", err)
	}
	listener, err := net.Listen("tcp", cfg.ListenAddress)
	reserved := ""
	if errors.Is(err, portReserved) {
		if listener, err = listenAfter(cfg.ListenAddress); err == nil {
			reserved = cfg.ListenAddress
		}
	}
	if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, portInUse) {
		_ = lock.Unlock()
		return nil, fmt.Errorf("监听 %s 失败：端口已被其他程序占用，关闭占用它的程序，或用启动参数 --listen 或 .env 中的 LISTEN_ADDR 换一个端口", cfg.ListenAddress)
	}
	if err != nil {
		_ = lock.Unlock()
		return nil, fmt.Errorf("监听 %s: %w", cfg.ListenAddress, err)
	}
	return &Instance{cfg: cfg, lock: lock, listener: listener, reserved: reserved, started: started, desktop: desktop}, nil
}

// setCrashOutput 让未恢复的 panic 与运行时致命错误连同全部 goroutine 的栈追加写入崩溃文件，桌面版没有可见的标准错误
func setCrashOutput() error {
	if err := os.MkdirAll(filepath.Dir(crashFilePath), 0o700); err != nil {
		return fmt.Errorf("创建日志目录: %w", err)
	}
	crash, err := os.OpenFile(crashFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("打开崩溃文件: %w", err)
	}
	defer crash.Close()
	return debug.SetCrashOutput(crash, debug.CrashOptions{})
}

// Address 返回实际监听地址
func (instance *Instance) Address() string {
	return instance.listener.Addr().String()
}

// portReserved 是 Windows 拒绝监听系统保留端口（Hyper-V、WSL2、Docker 的 WinNAT 保留端口段）时返回的 WSAEACCES
const portReserved = syscall.Errno(10013)

// portInUse 是 Windows 上监听地址已被其他程序占用时返回的 WSAEADDRINUSE
const portInUse = syscall.Errno(10048)

// listenAfter 从 address 的下一个端口起依次监听，返回第一个监听成功的监听器
func listenAfter(address string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	first, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	for next := first + 1; next <= 65535; next++ {
		if listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(next))); err == nil {
			return listener, nil
		}
	}
	return nil, fmt.Errorf("%s 之后没有可监听的端口", address)
}

// Serve 运行服务直到 ctx 结束，停机后释放端口、实例锁与崩溃文件
func (instance *Instance) Serve(ctx context.Context) error {
	defer debug.SetCrashOutput(nil, debug.CrashOptions{})
	defer instance.lock.Unlock()
	defer instance.listener.Close()
	cfg, listener, started := instance.cfg, instance.listener, instance.started
	go logging.Watch(ctx)

	store, err := requestdb.Open(filepath.Join(dataDir, "requests.db"))
	if err != nil {
		return fmt.Errorf("打开请求账本: %w", err)
	}
	defer store.Close()
	store.SetBodyCapture(cfg.RequestBodyLog)
	if err := gemini.LoadModelNames(store); err != nil {
		return fmt.Errorf("读取模型改名记录: %w", err)
	}
	go recordLogs(ctx, store)

	authDirectory := authDir(cfg.AuthStatePaths)
	if err := os.MkdirAll(authDirectory, 0o700); err != nil {
		return fmt.Errorf("创建认证目录: %w", err)
	}
	loaded, err := auth.LoadFiles(cfg.AuthStatePaths)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(loaded))
	for _, account := range loaded {
		ids = append(ids, account.ID)
	}
	logging.SetSourceWidth(ids)
	logStartup(cfg, len(loaded))

	adapter.ConfigureSessionTTL(cfg.SessionTTL)
	pool := balancer.NewAccountPool(cfg.AccountCooldown, cfg.SessionTTL)
	manager := accounts.New(ctx, pool, accounts.Settings{
		InitTimeout: cfg.InitTimeout, RetryInterval: cfg.AccountCooldown, Proxy: cfg.ProxyURL,
		SaveHistory: cfg.SaveHistory, AuthDir: authDirectory, Concurrency: cfg.PerAccountConcurrency,
	})
	pool.SetStrategy(cfg.RoutingStrategy)
	pool.SetAPIKeyAccounts(cfg.APIKeyAccounts)
	pool.SetAccountOrder(cfg.AccountOrder)
	pool.SetModelAccounts(cfg.ModelAccounts)
	adapter.SetFirstEventHedge(firstEventHedge(cfg))
	adapter.SetFirstEventTimeout(config.ParseOptionalSeconds(cfg.FirstEventTimeout))
	adapter.SetAccountSwitches(cfg.MaxAccountSwitches)
	adapter.SetQuotaSwitches(config.ParseQuotaSwitches(cfg.MaxQuotaSwitches))
	adapter.SetAccountSwitchInterval(config.ParseOptionalSeconds(cfg.AccountSwitchInterval))
	adapter.SetResponseModes(cfg.NonstreamKeepalive, cfg.FakeStream)
	adapter.SetContinueSession(cfg.ContinueSession)
	adapter.SetTaskThinking(cfg.TaskThinking)
	localMCP := newLocalMCPController(ctx, pool)
	pool.OnReady(localMCP.OnAccountReady)
	pool.OnDetach(localMCP.OnAccountDetach)
	adapter.SetLocalMCPReason(localMCP.Reason)
	adapter.SetLocalMCPCalls(localMCP.BeginRequest, localMCP.HasToolCalled, localMCP.FinishRequest)
	settings := admin.NewSettings(envPath, cfg, func(next config.Config) {
		config.SetModelMapping(next.ModelMapping)
		config.SetHiddenModels(next.HiddenModels)
		pool.SetTimings(next.AccountCooldown, next.SessionTTL)
		adapter.ConfigureSessionTTL(next.SessionTTL)
		logging.SetLevel(logging.Level(next.LogLevel))
		store.SetBodyCapture(next.RequestBodyLog)
		if err := logging.SetFile(logFilePath, next.LogFile, next.LogMaxTotalMB); err != nil {
			logging.Error(logging.SourceService, "日志文件设置失败", "错误", err)
		}
		pool.SetStrategy(next.RoutingStrategy)
		pool.SetAPIKeyAccounts(next.APIKeyAccounts)
		pool.SetAccountOrder(next.AccountOrder)
		pool.SetModelAccounts(next.ModelAccounts)
		adapter.SetFirstEventHedge(firstEventHedge(next))
		adapter.SetFirstEventTimeout(config.ParseOptionalSeconds(next.FirstEventTimeout))
		adapter.SetAccountSwitches(next.MaxAccountSwitches)
		adapter.SetQuotaSwitches(config.ParseQuotaSwitches(next.MaxQuotaSwitches))
		adapter.SetAccountSwitchInterval(config.ParseOptionalSeconds(next.AccountSwitchInterval))
		adapter.SetResponseModes(next.NonstreamKeepalive, next.FakeStream)
		adapter.SetContinueSession(next.ContinueSession)
		adapter.SetTaskThinking(next.TaskThinking)
		manager.SetSettings(accounts.Settings{
			InitTimeout: next.InitTimeout, RetryInterval: next.AccountCooldown, Proxy: next.ProxyURL,
			SaveHistory: next.SaveHistory, AuthDir: authDirectory, Concurrency: next.PerAccountConcurrency,
		})
		localMCP.Apply(next)
	})
	workDir, _ := os.Getwd()
	shuttingDown := make(chan struct{})
	updater := newSelfUpdater(Version(), instance.executable, func() string { return updateProxy(settings.Snapshot().ProxyURL) }, instance.restart)
	if instance.executable != "" {
		if err := removeReplacedExecutables(instance.executable); err != nil {
			logging.Warn(logging.SourceService, "删除在线更新留下的旧版本失败", "错误", err)
		}
	}
	if instance.desktop && runtime.GOOS == "windows" {
		go func() {
			if err := removeLegacyWebviewData(dataDir); err != nil {
				logging.Warn(logging.SourceService, "删除旧版本留下的浏览器数据目录失败", "错误", err)
			}
		}()
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: compressAdmin(NewRouter(Deps{
		Pool: pool, Store: store, APIKey: settings.APIKey,
		Admin: &admin.Deps{
			Pool: pool, Accounts: manager, Store: store, Settings: settings, Version: Version(), StartedAt: started,
			ListenAddr: listener.Addr().String(), ReservedListen: instance.reserved, DataDir: workDir, Desktop: instance.desktop, PickPath: instance.pickPath, Updates: updater, LocalMCP: localMCP, Stopping: shuttingDown,
		},
	}))}
	server.RegisterOnShutdown(func() { close(shuttingDown) })
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	cleanupContext, stopCleanup := context.WithCancel(ctx)
	defer stopCleanup()
	go adapter.CleanupTemporaryChats(cleanupContext, pool)
	adminURL := AdminURL(listener.Addr().String())
	if instance.onCounts != nil {
		instance.onCounts(func() (int, int) {
			status := pool.Status()
			return status.Available, status.Total
		})
	}
	if instance.onReady != nil {
		instance.onReady(adminURL)
	}
	if instance.reserved != "" {
		logging.Warn(logging.SourceService, "监听端口被 Windows 保留，改用其后第一个可用端口", "配置", instance.reserved, "地址", listener.Addr().String())
	}
	logging.Info(logging.SourceService, "服务已启动", "地址", "http://"+listener.Addr().String(), "管理端", adminURL)
	if instance.openUI {
		if err := openBrowser(adminURL); err != nil {
			logging.Warn(logging.SourceService, "管理页打开失败", "错误", err)
		}
	}

	initStarted := time.Now()
	manager.Start(loaded)
	if initial := settings.Snapshot(); initial.LocalMCPEnabled {
		localMCP.Apply(initial)
	}
	status := pool.Status()
	guest := balancer.StateUnavailable
	if status.Guest != nil {
		guest = status.Guest.State
	}
	logging.Info(logging.SourceService, "账号初始化完成",
		"就绪", status.Available, "需重新登录", status.AuthRequired, "不可用", status.Unavailable,
		"停用", status.Disabled, "访客会话", guest, "模型", len(pool.ModelAccounts()), "耗时", time.Since(initStarted), "启动耗时", time.Since(started))
	unavailable := "接口返回 503"
	if status.Ready() {
		unavailable = "只提供访客会话可用的模型"
	}
	switch {
	case status.Total == 0:
		logging.Warn(logging.SourceService, "没有账号", "", unavailable+"；在管理端导入账号，或运行 gemini-web2api setup")
	case status.Available == 0:
		logging.Warn(logging.SourceService, "没有可用账号", "", unavailable+"，失败的账号继续初始化")
	}

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}
	stopping := time.Now()
	logging.Info(logging.SourceService, "服务停止", "活动请求", logging.ActiveCount())
	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := server.Shutdown(shutdownContext); err != nil {
		logging.Warn(logging.SourceService, "活动请求未在等待时间内结束，强制关闭", "等待", shutdownGrace, "活动请求", logging.ActiveCount())
		_ = server.Close()
	}
	localMCP.Shutdown(shutdownContext)
	adapter.DeleteTemporaryChats(shutdownContext, pool)
	logging.Info(logging.SourceService, "服务已停止", "耗时", time.Since(stopping))
	return nil
}

// logStartup 输出版本、监听、账号与安全配置
func logStartup(cfg config.Config, accountCount int) {
	logging.Info(logging.SourceService, "Gemini-Web2API 启动", "版本", Version(), "Go", strings.TrimPrefix(runtime.Version(), "go"), "系统", runtime.GOOS+"/"+runtime.GOARCH)
	proxies := config.SplitList(cfg.ProxyURL)
	for index, proxy := range proxies {
		proxies[index] = proxypool.Redact(proxy)
	}
	proxy := strings.Join(proxies, ",")
	if proxy == "" {
		proxy = cmp.Or(proxypool.Redact(proxypool.System()), "无")
	}
	key := "未设置"
	if cfg.ProxyAPIKey != "" {
		key = "已设置"
	}
	logging.Info(logging.SourceService, "配置",
		"监听", cfg.ListenAddress, "认证", strings.Join(cfg.AuthStatePaths, ","), "账号", accountCount,
		"代理", proxy, "API key", key, "历史记录", cfg.SaveHistory, "日志", cfg.LogLevel)
	for _, invalid := range cfg.Invalid {
		logging.Warn(logging.SourceService, "配置取值无效，按默认值启动", "项", invalid.Key, "取值", invalid.Value, "原因", invalid.Reason)
	}
	if cfg.ProxyAPIKey == "" && !adapter.LoopbackHost(cfg.ListenAddress) {
		logging.Warn(logging.SourceService, "监听地址不是本机回环且未设置 PROXY_API_KEY，能访问该地址的任何人都可以调用", "监听", cfg.ListenAddress)
	}
}

// authDir 返回管理端导入账号的目录，取第一个认证路径中的目录
func authDir(paths []string) string {
	for _, path := range paths {
		info, err := os.Stat(path)
		if err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(path, "storage-state.json")); err != nil {
				return path
			}
		}
	}
	return "auth"
}

// firstEventHedge 把配置中的首事件备用请求方式换成适配层设置
func firstEventHedge(cfg config.Config) adapter.FirstEventHedge {
	seconds, _ := strconv.Atoi(cfg.FirstEventHedge)
	return adapter.FirstEventHedge{Auto: cfg.FirstEventHedge == "auto", After: time.Duration(seconds) * time.Second, Models: cfg.FirstEventHedgeModels}
}

// flagKeys 是启动参数覆盖的配置项
var flagKeys = map[string]string{"auth": "GEMINI_AUTH_STATES", "listen": "LISTEN_ADDR", "task-thinking": "TASK_THINKING"}

// ParseFlags 用命令行参数覆盖最常用的启动配置，返回是否打开管理页（显式 --open-ui 优先于 OPEN_UI，未设置时无参启动打开）
func ParseFlags(args []string, cfg *config.Config) (bool, error) {
	flags := flag.NewFlagSet("gemini-web2api", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	authDefault := strings.Join(cfg.AuthStatePaths, ",")
	if authDefault == "" {
		authDefault = "auth"
	}
	authPaths := flags.String("auth", authDefault, "认证文件、目录或逗号分隔的多个路径")
	listenAddress := flags.String("listen", cfg.ListenAddress, "服务监听地址")
	openDefault := len(args) == 0
	if cfg.OpenUI != nil {
		openDefault = *cfg.OpenUI
	}
	openUI := flags.Bool("open-ui", openDefault, "启动后打开管理页")
	taskThinking := flags.Bool("task-thinking", cfg.TaskThinking, "在 -task 模型上允许显式指定的 Chat 思考强度")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, usage(flags))
		return false, err
	} else if err != nil {
		return false, fmt.Errorf("%w\n%s", flagError(err, args), usage(flags))
	}
	if flags.NArg() != 0 {
		return false, fmt.Errorf("%w\n%s", fmt.Errorf("未知参数 %q", flags.Arg(0)), usage(flags))
	}
	flags.Visit(func(set *flag.Flag) {
		if key := flagKeys[set.Name]; key != "" {
			cfg.Locked[key] = "flag"
		}
	})

	cfg.AuthStatePaths = config.SplitList(*authPaths)
	cfg.ListenAddress = strings.TrimSpace(*listenAddress)
	cfg.TaskThinking = *taskThinking
	if cfg.ListenAddress == "" {
		return false, fmt.Errorf("监听地址不能为空")
	}
	return *openUI, nil
}

// flagError 把 flag 包的参数解析错误换成服务文案
func flagError(err error, args []string) error {
	if name, ok := strings.CutPrefix(err.Error(), "flag provided but not defined: "); ok {
		return fmt.Errorf("未知参数 %q", name)
	}
	if name, ok := strings.CutPrefix(err.Error(), "flag needs an argument: "); ok {
		return fmt.Errorf("缺少参数 %q 的取值", name)
	}
	return fmt.Errorf("启动参数 %q 无效", strings.Join(args, " "))
}

// usage 返回启动参数的用法说明
func usage(flags *flag.FlagSet) string {
	lines := []string{"首次配置: gemini-web2api setup", "查看版本: gemini-web2api version", "日常启动: gemini-web2api [参数]"}
	flags.VisitAll(func(item *flag.Flag) { lines = append(lines, fmt.Sprintf("--%s：%s", item.Name, item.Usage)) })
	return strings.Join(lines, "\n")
}

// recordLogs 把 WARN 以上的日志写入账本，订阅因跟不上被关闭时重新订阅，直到 ctx 结束
func recordLogs(ctx context.Context, store *requestdb.Store) {
	for {
		_, events, cancel := logging.Subscribe(0)
		for open := true; open; {
			select {
			case <-ctx.Done():
				cancel()
				return
			case event, ok := <-events:
				open = ok
				if ok && (event.Level == "WARN" || event.Level == "ERROR") {
					store.RecordLog(event)
				}
			}
		}
	}
}
