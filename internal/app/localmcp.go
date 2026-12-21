package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

const (
	localMCPAppName           = "GeminiLocal"
	localMCPCleanupWindow     = 8 * time.Second
	defaultLocalMCPListenAddr = "127.0.0.1:8018"
)

var localMCPStatePath = filepath.Join(dataDir, "local-mcp-apps.json")

type localMCPOwnedApp struct {
	AppID   string   `json:"app_id"`
	Token   string   `json:"token"`
	URL     string   `json:"url"`
	Pending []string `json:"pending_cleanup,omitempty"`
}

type localMCPPersistedState struct {
	Secret string                      `json:"secret"`
	Apps   map[string]localMCPOwnedApp `json:"apps"`
}

// localMCPController 管理进程内本机 MCP 服务、反向隧道以及各账号在 Gemini 官网的自定义应用登记
type localMCPAccount interface {
	Guest() bool
	CheckCustomMCPEligible(ctx context.Context) (bool, error)
	ListCustomApps(ctx context.Context) ([]gemini.CustomApp, error)
	ProbeCustomMCP(ctx context.Context, endpointURL string) (bool, error)
	DiscoverCustomMCPTools(ctx context.Context, endpointURL string) (string, []gemini.CustomMCPTool, error)
	RegisterCustomApp(ctx context.Context, endpointURL, displayName string) (gemini.CustomApp, error)
	RefreshCustomApps(ctx context.Context) ([]gemini.CustomApp, error)
	SetCustomMCPToolPermissions(ctx context.Context, appID string, toolNames []string, state int) ([]any, error)
	DeleteCustomApp(ctx context.Context, appID string) error
	SetLocalMCPApp(app gemini.CustomApp)
	ClearLocalMCPApp()
}

type localMCPController struct {
	rootCtx   context.Context
	pool      *balancer.AccountPool
	statePath string
	openTun   func(ctx context.Context, localAddr, proxy string, onURL func(string)) (*localmcp.Tunnel, error)
	accountFn func(accountID string) localMCPAccount

	handler atomic.Pointer[http.Handler]

	mu           sync.Mutex
	cfg          config.Config
	tracker      *localmcp.Tracker
	srv          *localmcp.Server
	serverSecret string
	listener     net.Listener
	listenTarget string
	boundAddr    string
	httpSrv      *http.Server
	tunnel       *localmcp.Tunnel
	tunnelCtx    context.Context
	tunnelCancel context.CancelFunc
	tunnelProxy  string
	tunnelMode   string
	tunnelURL    string
	tunnelErr    string
	accounts     map[string]admin.LocalMCPAccountStatus
	ownedApps    map[string]localMCPOwnedApp
	stateErr     string
	detachedGen  map[string]uint64
	opCtx        context.Context
	opCancel     context.CancelFunc
	generation   uint64
	tunnelGen    uint64
	syncLocks    sync.Map
	cleanupGroup sync.WaitGroup
}

func newLocalMCPController(ctx context.Context, pool *balancer.AccountPool) *localMCPController {
	return newLocalMCPControllerWith(ctx, pool, localMCPStatePath, localmcp.OpenTunnel)
}

func newLocalMCPControllerWith(
	ctx context.Context,
	pool *balancer.AccountPool,
	statePath string,
	openTun func(ctx context.Context, localAddr, proxy string, onURL func(string)) (*localmcp.Tunnel, error),
) *localMCPController {
	c := &localMCPController{
		rootCtx:     ctx,
		pool:        pool,
		statePath:   statePath,
		openTun:     openTun,
		tracker:     localmcp.NewTracker(),
		accounts:    make(map[string]admin.LocalMCPAccountStatus),
		ownedApps:   make(map[string]localMCPOwnedApp),
		detachedGen: make(map[string]uint64),
	}
	c.loadStateLocked()
	for accountID, owned := range c.ownedApps {
		if owned.Token != "" {
			c.tracker.SetAccountRoute(owned.Token, accountID)
		}
	}
	return c
}

func (c *localMCPController) loadStateLocked() {
	if c.statePath == "" {
		return
	}
	data, err := os.ReadFile(c.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		c.stateErr = fmt.Sprintf("读取本机工具应用记录失败（%s）：%v", c.statePath, err)
		logging.Warn(logging.SourceService, "读取本机工具应用记录失败，跳过覆盖原文件", "路径", c.statePath, "错误", err)
		return
	}
	var st localMCPPersistedState
	if err := json.Unmarshal(data, &st); err != nil {
		c.stateErr = fmt.Sprintf("解析本机工具应用记录失败（%s）：%v", c.statePath, err)
		logging.Warn(logging.SourceService, "解析本机工具应用记录失败，跳过覆盖原文件", "路径", c.statePath, "错误", err)
		return
	}
	c.stateErr = ""
	c.serverSecret = strings.TrimSpace(st.Secret)
	if st.Apps != nil {
		c.ownedApps = st.Apps
	}
}

func (c *localMCPController) saveStateLocked() {
	if c.statePath == "" {
		return
	}
	if c.stateErr != "" {
		logging.Warn(logging.SourceService, "跳过覆盖损坏或不可读的本机工具应用记录", "路径", c.statePath, "原因", c.stateErr)
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.statePath), 0o755); err != nil {
		logging.Warn(logging.SourceService, "保存本机工具应用记录失败", "错误", err)
		return
	}
	encoded, err := json.MarshalIndent(localMCPPersistedState{
		Secret: c.serverSecret,
		Apps:   c.ownedApps,
	}, "", "  ")
	if err != nil {
		return
	}
	tmp := c.statePath + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		logging.Warn(logging.SourceService, "保存本机工具应用记录失败", "错误", err)
		return
	}
	if err := os.Rename(tmp, c.statePath); err != nil {
		_ = os.Remove(tmp)
		logging.Warn(logging.SourceService, "保存本机工具应用记录失败", "错误", err)
	}
}

func newAccountRouteToken() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

func formatLocalTarget(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	return "http://" + addr
}

// Apply 按最新配置启用、更新或关闭本机工具与官网自定义应用
func (c *localMCPController) Apply(cfg config.Config) {
	c.mu.Lock()
	prevCfg := c.cfg
	c.cfg = cfg

	if !cfg.LocalMCPEnabled || strings.TrimSpace(cfg.LocalMCPDir) == "" {
		c.disableLocked("")
		return
	}

	if info, err := os.Stat(cfg.LocalMCPDir); err != nil || !info.IsDir() {
		c.disableLocked(fmt.Sprintf("工作目录不可用：%s", cfg.LocalMCPDir))
		return
	}

	proxy := updateProxy(cfg.ProxyURL)
	publicURL := strings.TrimRight(strings.TrimSpace(cfg.LocalMCPPublicURL), "/")
	targetMode := "ssh"
	if publicURL != "" {
		targetMode = "custom"
	}
	desiredListen := strings.TrimSpace(cfg.LocalMCPListenAddr)
	if desiredListen == "" {
		if targetMode == "custom" {
			desiredListen = defaultLocalMCPListenAddr
		} else {
			desiredListen = "127.0.0.1:0"
		}
	}

	needServerRebuild := c.srv == nil ||
		prevCfg.LocalMCPDir != cfg.LocalMCPDir ||
		prevCfg.LocalMCPMode != cfg.LocalMCPMode ||
		prevCfg.LocalMCPAllowCommand != cfg.LocalMCPAllowCommand
	toolSchemaChanged := c.srv != nil && (prevCfg.LocalMCPAllowCommand != cfg.LocalMCPAllowCommand ||
		(prevCfg.LocalMCPMode == localmcp.ModeReadOnly) != (cfg.LocalMCPMode == localmcp.ModeReadOnly))

	var oldSrv *localmcp.Server
	if needServerRebuild {
		oldSrv = c.srv
		if c.tracker == nil {
			c.tracker = localmcp.NewTracker()
		}
		srv := localmcp.New(localmcp.Config{
			Dir:          cfg.LocalMCPDir,
			Mode:         cfg.LocalMCPMode,
			AllowCommand: cfg.LocalMCPAllowCommand,
			Secret:       c.serverSecret,
			Tracker:      c.tracker,
		})
		if c.serverSecret == "" {
			c.serverSecret = srv.Secret()
			c.saveStateLocked()
		}
		h := srv.Handler()
		c.handler.Store(&h)
		c.srv = srv
	}

	needListener := c.listener == nil || c.listenTarget != desiredListen
	var oldHTTPSrv *http.Server
	var oldListener net.Listener
	if needListener {
		ln, err := net.Listen("tcp", desiredListen)
		if err != nil {
			c.tunnelErr = fmt.Sprintf("启动本机 MCP 监听失败：%v", err)
			c.mu.Unlock()
			if oldSrv != nil {
				_ = oldSrv.Close()
			}
			return
		}
		httpSrv := &http.Server{
			ReadHeaderTimeout: 10 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ptr := c.handler.Load(); ptr != nil && *ptr != nil {
					(*ptr).ServeHTTP(w, r)
					return
				}
				http.NotFound(w, r)
			}),
		}
		oldHTTPSrv, oldListener = c.httpSrv, c.listener
		c.listener = ln
		c.httpSrv = httpSrv
		c.listenTarget = desiredListen
		c.boundAddr = ln.Addr().String()
		c.tunnelErr = ""
		go func() {
			_ = httpSrv.Serve(ln)
		}()
	}

	needTunnel := needListener ||
		(targetMode == "ssh" && (c.tunnel == nil || c.tunnelMode != "ssh" || c.tunnelProxy != proxy)) ||
		(targetMode == "custom" && (c.tunnelMode != "custom" || c.tunnelURL != publicURL))

	var oldTunnel *localmcp.Tunnel
	if needTunnel {
		c.tunnelGen++
		if c.tunnelCancel != nil {
			c.tunnelCancel()
		}
		c.tunnelCtx, c.tunnelCancel = context.WithCancel(c.rootCtx)
		oldTunnel = c.tunnel
		c.tunnel = nil
		c.tunnelMode = targetMode
		c.tunnelURL = ""
		c.tunnelErr = ""
		c.tunnelProxy = proxy
		if targetMode == "custom" {
			c.tunnelURL = publicURL
		}
	}

	if needTunnel || needServerRebuild {
		c.generation++
		if c.opCancel != nil {
			c.opCancel()
		}
		c.opCtx, c.opCancel = context.WithCancel(c.rootCtx)
	}
	var staleAccountIDs []string
	if toolSchemaChanged {
		now := time.Now()
		for id, st := range c.accounts {
			if st.Registered || st.PermissionsOK || st.AppID != "" {
				st.Registered = false
				st.PermissionsOK = false
				st.AppID = ""
				st.Reason = "工具列表已变更，正在重新登记"
				st.UpdatedAt = &now
				c.accounts[id] = st
			}
			staleAccountIDs = append(staleAccountIDs, id)
		}
	}
	gen := c.generation
	tunnelGen := c.tunnelGen
	opCtx := c.opCtx
	tunnelCtx := c.tunnelCtx
	localAddr := c.boundAddr
	hasTunnelURL := c.tunnelURL != ""
	c.mu.Unlock()

	for _, id := range staleAccountIDs {
		if cli := c.lookupAccount(id); cli != nil {
			cli.ClearLocalMCPApp()
		}
	}

	if oldSrv != nil {
		_ = oldSrv.Close()
	}
	if oldTunnel != nil {
		_ = oldTunnel.Close()
	}
	if oldHTTPSrv != nil {
		_ = oldHTTPSrv.Close()
	} else if oldListener != nil {
		_ = oldListener.Close()
	}

	if targetMode == "custom" {
		if needTunnel || needServerRebuild {
			logging.Info(logging.SourceService, "本机工具使用自定义公网入口", "地址", publicURL, "本地目标", formatLocalTarget(localAddr))
			go c.syncAllAccounts(opCtx, gen, toolSchemaChanged)
		}
		return
	}
	if needTunnel {
		go c.openAndSync(tunnelCtx, tunnelGen, localAddr, proxy)
		return
	}
	if needServerRebuild && hasTunnelURL {
		go c.syncAllAccounts(opCtx, gen, toolSchemaChanged)
	}
}

func (c *localMCPController) disableLocked(errMsg string) {
	cleanup := c.detachLocked()
	c.tunnelErr = errMsg
	c.mu.Unlock()
	if cleanup != nil {
		c.cleanupGroup.Add(1)
		go func() {
			defer c.cleanupGroup.Done()
			ctx, cancel := context.WithTimeout(context.Background(), localMCPCleanupWindow)
			defer cancel()
			cleanup(ctx)
		}()
	}
}

// Shutdown 停机时从官网删除全部已登记的自定义应用并关闭隧道与本机服务
func (c *localMCPController) Shutdown(ctx context.Context) {
	c.mu.Lock()
	c.cfg.LocalMCPEnabled = false
	cleanup := c.detachLocked()
	c.mu.Unlock()

	if cleanup != nil {
		cleanup(ctx)
	}
	c.cleanupGroup.Wait()
}

// OnAccountReady 在新账号就绪后自动检查并同步官网自定义应用
func (c *localMCPController) OnAccountReady(accountID string) {
	c.mu.Lock()
	if !c.cfg.LocalMCPEnabled || c.tunnelURL == "" || c.opCtx == nil {
		c.mu.Unlock()
		return
	}
	gen, opCtx := c.generation, c.opCtx
	c.mu.Unlock()
	c.syncAccount(opCtx, gen, accountID, false)
}

// Status 返回当前本机工具运行状态、公网入口、本地转发目标、各账号登记结果、待批准项与最近调用
func (c *localMCPController) Status() admin.LocalMCPStatus {
	c.mu.Lock()
	var exp *time.Time
	if c.tunnel != nil {
		if t := c.tunnel.ExpiresAt(); !t.IsZero() {
			copyT := t
			exp = &copyT
		}
	}
	var localTarget string
	if c.tunnelMode == "custom" {
		localTarget = formatLocalTarget(c.boundAddr)
	}
	tunnelErr := c.tunnelErr
	if tunnelErr == "" {
		tunnelErr = c.stateErr
	}
	status := admin.LocalMCPStatus{
		Enabled:         c.cfg.LocalMCPEnabled,
		Dir:             c.cfg.LocalMCPDir,
		Mode:            c.cfg.LocalMCPMode,
		AllowCommand:    c.cfg.LocalMCPAllowCommand,
		PublicURL:       c.cfg.LocalMCPPublicURL,
		LocalTarget:     localTarget,
		TunnelMode:      c.tunnelMode,
		TunnelURL:       c.tunnelURL,
		TunnelError:     tunnelErr,
		TunnelExpiresAt: exp,
		AppName:         localMCPAppName,
		Models:          []string{},
		Tools:           []localmcp.Tool{},
		Accounts:        make([]admin.LocalMCPAccountStatus, 0, len(c.accounts)),
		Pending:         []localmcp.Approval{},
		Calls:           []localmcp.Call{},
	}
	srv := c.srv
	tracker := c.tracker
	modelSet := make(map[string]struct{})
	for _, item := range c.accounts {
		status.Accounts = append(status.Accounts, item)
		if !item.Registered {
			continue
		}
		if cli := c.pool.Client(item.AccountID); cli != nil {
			for _, m := range cli.Models() {
				if m.CustomAppID != "" {
					modelSet[m.ID] = struct{}{}
				}
			}
		}
	}
	c.mu.Unlock()

	for id := range modelSet {
		status.Models = append(status.Models, id)
	}
	sort.Strings(status.Models)
	sort.Slice(status.Accounts, func(i, j int) bool {
		return status.Accounts[i].AccountID < status.Accounts[j].AccountID
	})
	if srv != nil {
		if tools := srv.Tools(); len(tools) > 0 {
			status.Tools = tools
		}
		if pending := srv.Pending(); len(pending) > 0 {
			status.Pending = pending
		}
	}
	if tracker != nil {
		if calls := tracker.Calls(); len(calls) > 0 {
			slices.Reverse(calls)
			status.Calls = calls
		}
	}
	return status
}

// BeginRequest 为指定账号开启一次独占的本机工具请求并返回请求标识
func (c *localMCPController) BeginRequest(accountID string) string {
	c.mu.Lock()
	srv := c.srv
	tracker := c.tracker
	c.mu.Unlock()
	if srv == nil || tracker == nil {
		return ""
	}
	return tracker.BeginRequest(accountID)
}

// HasToolCalled 报告请求期间是否已执行过任意本机工具回调
func (c *localMCPController) HasToolCalled(reqID string) bool {
	c.mu.Lock()
	tracker := c.tracker
	c.mu.Unlock()
	if tracker == nil {
		return false
	}
	return tracker.HasToolCalled(reqID)
}

// FinishRequest 一次加锁返回并清理指定请求期间按账号路径严格归属的工具调用记录与是否收到过回调
func (c *localMCPController) FinishRequest(reqID string) ([]gemini.MCPToolCall, bool) {
	c.mu.Lock()
	tracker := c.tracker
	c.mu.Unlock()
	if tracker == nil {
		return nil, false
	}
	details, called := tracker.FinishRequest(reqID)
	if len(details) == 0 {
		return nil, called
	}
	out := make([]gemini.MCPToolCall, 0, len(details))
	for _, d := range details {
		out = append(out, gemini.MCPToolCall{
			ID: d.ID, ServerLabel: localMCPAppName, Name: d.Tool,
			Arguments: d.Arguments, Output: d.Output, IsError: d.IsError, DurationMS: d.DurationMS,
		})
	}
	return out, called
}

// TakeRequestCalls 返回并清理指定请求期间按账号路径严格归属的工具调用记录
func (c *localMCPController) TakeRequestCalls(reqID string) []gemini.MCPToolCall {
	calls, _ := c.FinishRequest(reqID)
	return calls
}

// Resolve 批准或拒绝确认档中等待处理的写工具调用
func (c *localMCPController) Resolve(id string, allow bool) error {
	c.mu.Lock()
	srv := c.srv
	c.mu.Unlock()
	if srv == nil {
		return localmcp.ErrApprovalNotFound
	}
	return srv.Resolve(id, allow)
}

func (c *localMCPController) lookupAccount(accountID string) localMCPAccount {
	if c.accountFn != nil {
		return c.accountFn(accountID)
	}
	cli := c.pool.Client(accountID)
	if cli == nil {
		return nil
	}
	return cli
}

// OnAccountDetach 在账号删除或停用前清理本实例登记的官网自定义应用、待清理应用、路由与状态
func (c *localMCPController) OnAccountDetach(accountID string, client *gemini.Client) {
	var acc localMCPAccount
	if client != nil {
		acc = client
	}
	c.onAccountDetach(accountID, acc)
}

func (c *localMCPController) onAccountDetach(accountID string, client localMCPAccount) {
	// 先递增失效代数，通知并发中的 syncAccount 立即放弃挂载并清理新创建应用
	c.mu.Lock()
	c.detachedGen[accountID]++
	c.mu.Unlock()

	unlock := c.lockAccount(accountID)
	defer unlock()

	c.mu.Lock()
	delete(c.accounts, accountID)
	owned := c.ownedApps[accountID]
	tracker := c.tracker
	srv := c.srv
	c.mu.Unlock()
	if tracker != nil {
		tracker.RemoveAccountRoute(accountID)
	}
	if srv != nil {
		srv.RemoveAccountRoute(accountID)
	}
	if client != nil {
		client.ClearLocalMCPApp()
	}
	ids := collectOwnedAppIDs(owned)
	if client == nil || len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), localMCPCleanupWindow)
	defer cancel()
	var remaining []string
	for _, appID := range ids {
		if err := client.DeleteCustomApp(ctx, appID); err != nil {
			logging.Warn(accountID, "账号退出管理时删除官网自定义应用失败", "应用ID", appID, "错误", err)
			remaining = append(remaining, appID)
			continue
		}
		logging.Info(accountID, "已从官网删除本机工具自定义应用", "应用ID", appID)
	}
	c.mu.Lock()
	c.applyDeletedAppsLocked(accountID, owned, remaining)
	c.saveStateLocked()
	c.mu.Unlock()
}

func collectOwnedAppIDs(owned localMCPOwnedApp) []string {
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(owned.AppID)
	for _, id := range owned.Pending {
		add(id)
	}
	return ids
}

func appendUniqueID(list []string, id string) []string {
	if id == "" || slices.Contains(list, id) {
		return list
	}
	return append(list, id)
}

func (c *localMCPController) applyDeletedAppsLocked(accountID string, snap localMCPOwnedApp, remaining []string) {
	cur, ok := c.ownedApps[accountID]
	if !ok {
		return
	}
	snapDeleted := make(map[string]bool)
	for _, id := range collectOwnedAppIDs(snap) {
		snapDeleted[id] = true
	}
	for _, id := range remaining {
		delete(snapDeleted, id)
	}
	if snapDeleted[cur.AppID] {
		cur.AppID = ""
	}
	filtered := cur.Pending[:0]
	for _, id := range cur.Pending {
		if !snapDeleted[id] {
			filtered = append(filtered, id)
		}
	}
	cur.Pending = filtered
	if cur.AppID == "" && len(cur.Pending) == 0 {
		delete(c.ownedApps, accountID)
		return
	}
	c.ownedApps[accountID] = cur
}

// Reason 返回请求 -local 模型不可用时的公开 HTTP 状态码与通用原因说明（不含逐账号明细与范围外账号信息）
func (c *localMCPController) Reason() (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cfg.LocalMCPEnabled {
		return http.StatusBadRequest, "本机工具未开启，请在管理端「本机工具」页打开并选择工作目录"
	}
	if c.tunnelErr != "" {
		return http.StatusServiceUnavailable, "本机工具隧道不可用：" + c.tunnelErr
	}
	if c.tunnelURL == "" {
		return http.StatusServiceUnavailable, "本机工具公网隧道正在建立，请稍后重试"
	}
	return http.StatusServiceUnavailable, "当前请求的可用账号范围内没有已登记本机工具的账号，请在管理端「本机工具」页查看各账号状态"
}

func (c *localMCPController) detachLocked() func(context.Context) {
	c.generation++
	c.tunnelGen++
	if c.opCancel != nil {
		c.opCancel()
		c.opCancel = nil
		c.opCtx = nil
	}
	if c.tunnelCancel != nil {
		c.tunnelCancel()
		c.tunnelCancel = nil
		c.tunnelCtx = nil
	}
	srv := c.srv
	tun := c.tunnel
	httpSrv := c.httpSrv
	listener := c.listener
	oldApps := maps.Clone(c.ownedApps)

	c.srv = nil
	c.tunnel = nil
	c.httpSrv = nil
	c.listener = nil
	c.listenTarget = ""
	c.boundAddr = ""
	c.tunnelProxy = ""
	c.tunnelMode = ""
	c.tunnelURL = ""
	c.tunnelErr = ""
	c.accounts = make(map[string]admin.LocalMCPAccountStatus)
	c.handler.Store(nil)

	for accountID := range oldApps {
		if client := c.pool.Client(accountID); client != nil {
			client.ClearLocalMCPApp()
		}
	}
	if srv == nil && tun == nil && httpSrv == nil && listener == nil && len(oldApps) == 0 {
		return nil
	}
	return func(ctx context.Context) {
		var wg sync.WaitGroup
		failed := make(map[string][]string)
		var delMu sync.Mutex
		for accountID, owned := range oldApps {
			client := c.pool.Client(accountID)
			ids := collectOwnedAppIDs(owned)
			if client == nil || len(ids) == 0 {
				continue
			}
			wg.Add(1)
			go func(id string, appIDs []string, cli *gemini.Client) {
				defer wg.Done()
				var left []string
				for _, app := range appIDs {
					if err := cli.DeleteCustomApp(ctx, app); err != nil {
						logging.Warn(id, "关闭本机工具时删除官网自定义应用失败", "应用ID", app, "错误", err)
						left = append(left, app)
						continue
					}
					logging.Info(id, "已从官网删除本机工具自定义应用", "应用ID", app)
				}
				delMu.Lock()
				failed[id] = left
				delMu.Unlock()
			}(accountID, ids, client)
		}
		if tun != nil {
			_ = tun.Close()
		}
		if httpSrv != nil {
			_ = httpSrv.Close()
		} else if listener != nil {
			_ = listener.Close()
		}
		if srv != nil {
			_ = srv.Close()
		}
		wg.Wait()
		if len(failed) > 0 {
			c.mu.Lock()
			for id, remaining := range failed {
				c.applyDeletedAppsLocked(id, oldApps[id], remaining)
			}
			c.saveStateLocked()
			c.mu.Unlock()
		}
	}
}

func (c *localMCPController) openAndSync(tunnelCtx context.Context, tunnelGen uint64, localAddr, proxy string) {
	onURL := func(rawURL string) {
		c.mu.Lock()
		if c.tunnelGen != tunnelGen {
			c.mu.Unlock()
			return
		}
		prev := c.tunnelURL
		changed := prev != rawURL
		c.tunnelURL = rawURL
		c.tunnelErr = ""
		curSyncGen := c.generation
		opCtx := c.opCtx
		c.mu.Unlock()
		if changed {
			logging.Info(logging.SourceService, "本机工具公网隧道已建立", "地址", rawURL)
			// 预建轮换时同步等待各账号切换到新应用后，隧道层再关闭旧连接
			c.syncAllAccounts(opCtx, curSyncGen, false)
		}
	}
	tun, err := c.openTun(tunnelCtx, localAddr, proxy, onURL)
	if err != nil {
		c.mu.Lock()
		if c.tunnelGen == tunnelGen {
			c.tunnelErr = err.Error()
		}
		c.mu.Unlock()
		if tunnelCtx.Err() == nil {
			logging.Warn(logging.SourceService, "建立本机工具公网隧道失败", "错误", err)
		}
		return
	}
	c.mu.Lock()
	if c.tunnelGen != tunnelGen {
		c.mu.Unlock()
		_ = tun.Close()
		return
	}
	c.tunnel = tun
	c.mu.Unlock()
}

func (c *localMCPController) syncAllAccounts(opCtx context.Context, gen uint64, forceRegister bool) {
	status := c.pool.Status()
	var wg sync.WaitGroup
	for _, account := range status.Accounts {
		if account.State != balancer.StateReady && account.State != balancer.StateCooldown {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			c.syncAccount(opCtx, gen, id, forceRegister)
		}(account.AccountID)
	}
	wg.Wait()
}

func (c *localMCPController) lockAccount(accountID string) func() {
	raw, _ := c.syncLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := raw.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (c *localMCPController) syncAccount(opCtx context.Context, gen uint64, accountID string, forceRegister bool) {
	unlock := c.lockAccount(accountID)
	defer unlock()

	client := c.lookupAccount(accountID)
	if client == nil || client.Guest() {
		return
	}

	c.mu.Lock()
	if c.generation != gen || !c.cfg.LocalMCPEnabled || c.srv == nil || c.tunnelURL == "" {
		c.mu.Unlock()
		return
	}
	detachGen := c.detachedGen[accountID]
	srv := c.srv
	owned := c.ownedApps[accountID]
	token := owned.Token
	if token == "" || forceRegister {
		token = newAccountRouteToken()
	}
	srv.SetAccountRoute(token, accountID)
	endpointURL := strings.TrimRight(c.tunnelURL, "/") + "/" + srv.Secret() + "/" + token
	tools := srv.Tools()
	prevAppID := owned.AppID
	pendingIDs := slices.Clone(owned.Pending)
	c.mu.Unlock()

	isStale := func() bool {
		c.mu.Lock()
		stale := c.generation != gen || !c.cfg.LocalMCPEnabled || c.detachedGen[accountID] != detachGen
		c.mu.Unlock()
		if stale {
			return true
		}
		return c.lookupAccount(accountID) != client
	}

	record := func(eligible, registered, permissionsOK bool, appID, reason string) {
		if c.lookupAccount(accountID) != client {
			return
		}
		now := time.Now()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.generation != gen || c.detachedGen[accountID] != detachGen {
			return
		}
		c.accounts[accountID] = admin.LocalMCPAccountStatus{
			AccountID:     accountID,
			Eligible:      eligible,
			Registered:    registered,
			PermissionsOK: permissionsOK,
			AppID:         appID,
			Reason:        reason,
			UpdatedAt:     &now,
		}
		if registered && appID != "" {
			cur := c.ownedApps[accountID]
			cur.AppID = appID
			cur.Token = token
			cur.URL = endpointURL
			c.ownedApps[accountID] = cur
			c.saveStateLocked()
		}
	}

	cleanupApp := func(appID string) {
		cleanCtx, cancel := context.WithTimeout(context.Background(), localMCPCleanupWindow)
		defer cancel()
		if err := client.DeleteCustomApp(cleanCtx, appID); err != nil {
			logging.Warn(accountID, "清理失效的官网自定义 MCP 应用失败", "应用ID", appID, "错误", err)
			c.mu.Lock()
			cur := c.ownedApps[accountID]
			cur.Pending = appendUniqueID(cur.Pending, appID)
			c.ownedApps[accountID] = cur
			c.saveStateLocked()
			c.mu.Unlock()
			return
		}
		c.mu.Lock()
		cur := c.ownedApps[accountID]
		if cur.AppID == appID {
			cur.AppID = ""
		}
		cur.Pending = slices.DeleteFunc(cur.Pending, func(id string) bool { return id == appID })
		if cur.AppID == "" && len(cur.Pending) == 0 {
			delete(c.ownedApps, accountID)
		} else {
			c.ownedApps[accountID] = cur
		}
		c.saveStateLocked()
		c.mu.Unlock()
	}

	if isStale() {
		return
	}
	if forceRegister && prevAppID != "" {
		// 强制重建时先将旧应用移入待清理列表并落盘，避免新登记失败后重试误复用旧工具列表
		c.mu.Lock()
		cur := c.ownedApps[accountID]
		cur.Pending = appendUniqueID(cur.Pending, prevAppID)
		if cur.AppID == prevAppID {
			cur.AppID = ""
		}
		c.ownedApps[accountID] = cur
		pendingIDs = slices.Clone(cur.Pending)
		c.saveStateLocked()
		c.mu.Unlock()
		client.ClearLocalMCPApp()
	}

	eligible, err := client.CheckCustomMCPEligible(opCtx)
	if err != nil {
		if opCtx.Err() != nil || isStale() {
			return
		}
		client.ClearLocalMCPApp()
		record(false, false, false, "", logging.SanitizeError(err.Error()))
		logging.Warn(accountID, "检查官网自定义应用资格失败", "错误", err)
		return
	}
	if !eligible {
		if isStale() {
			return
		}
		client.ClearLocalMCPApp()
		reason := "官网未对该账号开放自定义应用（需个人账号、美区/支持地区、18 岁以上且开启活动记录）"
		record(false, false, false, "", reason)
		logging.Info(accountID, "跳过本机工具登记", "原因", reason)
		return
	}

	var activeApp gemini.CustomApp
	existing, listErr := client.ListCustomApps(opCtx)
	if listErr != nil {
		if opCtx.Err() != nil || isStale() {
			return
		}
		client.ClearLocalMCPApp()
		record(true, false, false, "", logging.SanitizeError(listErr.Error()))
		logging.Warn(accountID, "读取官网自定义应用列表失败", "错误", listErr)
		return
	}
	if prevAppID != "" && !forceRegister {
		for _, item := range existing {
			if item.ID == prevAppID && item.URL == endpointURL && item.State == 1 && !item.OAuth {
				activeApp = item
				break
			}
		}
	}

	createdApp := false
	if activeApp.ID == "" {
		requiresOAuth, err := client.ProbeCustomMCP(opCtx, endpointURL)
		if err != nil {
			if opCtx.Err() != nil || isStale() {
				return
			}
			client.ClearLocalMCPApp()
			record(true, false, false, "", logging.SanitizeError(err.Error()))
			logging.Warn(accountID, "官网探测本机 MCP 失败", "错误", err)
			return
		}
		if requiresOAuth {
			if isStale() {
				return
			}
			client.ClearLocalMCPApp()
			record(true, false, false, "", gemini.ErrCustomMCPOAuthRequired.Error())
			logging.Warn(accountID, "官网要求对该 MCP 端点执行 OAuth 关联，跳过登记")
			return
		}
		if _, _, err := client.DiscoverCustomMCPTools(opCtx, endpointURL); err != nil {
			if opCtx.Err() != nil || isStale() {
				return
			}
			client.ClearLocalMCPApp()
			record(true, false, false, "", logging.SanitizeError(err.Error()))
			logging.Warn(accountID, "官网发现本机 MCP 工具失败", "错误", err)
			return
		}
		if isStale() {
			return
		}
		registeredApp, err := client.RegisterCustomApp(opCtx, endpointURL, localMCPAppName)
		if err != nil {
			if opCtx.Err() != nil || isStale() {
				return
			}
			client.ClearLocalMCPApp()
			record(true, false, false, "", logging.SanitizeError(err.Error()))
			logging.Warn(accountID, "官网登记本机 MCP 应用失败", "错误", err)
			return
		}
		if registeredApp.OAuth || registeredApp.State != 1 {
			cleanupApp(registeredApp.ID)
			if isStale() {
				return
			}
			client.ClearLocalMCPApp()
			record(true, false, false, "", "Gemini 网页没有启用为这个账号登记的本机工具，关闭再打开本机工具会重新登记")
			logging.Warn(accountID, "官网登记后的应用未处于激活态", "应用ID", registeredApp.ID, "state", registeredApp.State, "sub", registeredApp.SubState)
			return
		}
		activeApp = registeredApp
		createdApp = true
		if isStale() {
			cleanupApp(activeApp.ID)
			return
		}
		// 替换当前应用前把旧应用 ID 写入待清理列表并落盘，确保权限失败或删除失败时不丢失旧应用记录
		c.mu.Lock()
		cur := c.ownedApps[accountID]
		if prevAppID != "" && prevAppID != activeApp.ID {
			cur.Pending = appendUniqueID(cur.Pending, prevAppID)
		}
		cur.Pending = slices.DeleteFunc(cur.Pending, func(id string) bool { return id == activeApp.ID })
		cur.AppID = activeApp.ID
		cur.Token = token
		cur.URL = endpointURL
		c.ownedApps[accountID] = cur
		pendingIDs = slices.Clone(cur.Pending)
		c.saveStateLocked()
		c.mu.Unlock()
		_, _ = client.RefreshCustomApps(opCtx)
	}

	// srv.Tools() 已按权限档过滤可见工具；全部显式设为 ALWAYS_ALLOW 并逐个核验回读结果
	allNames := make([]string, 0, len(tools))
	for _, tool := range tools {
		allNames = append(allNames, tool.Name)
	}
	if len(allNames) > 0 {
		resp, err := client.SetCustomMCPToolPermissions(opCtx, activeApp.ID, allNames, gemini.ToolPermissionAlwaysAllow)
		if err != nil {
			if isStale() {
				if createdApp {
					cleanupApp(activeApp.ID)
				}
				return
			}
			if opCtx.Err() != nil {
				return
			}
			client.ClearLocalMCPApp()
			reason := "设置工具权限失败：" + logging.SanitizeError(err.Error())
			record(true, true, false, activeApp.ID, reason)
			logging.Warn(accountID, "设置官网自定义应用工具始终允许失败", "应用ID", activeApp.ID, "错误", err)
			return
		}
		logging.Debug(accountID, "官网自定义应用工具权限已写入", "应用ID", activeApp.ID, "工具", strings.Join(allNames, ","), "响应", fmt.Sprintf("%v", resp))
	}

	if isStale() {
		if createdApp {
			cleanupApp(activeApp.ID)
		}
		return
	}

	client.SetLocalMCPApp(activeApp)
	record(true, true, true, activeApp.ID, "")
	logging.Info(accountID, "已登记官网自定义 MCP 应用", "应用", activeApp.Name, "ID", activeApp.ID, "工具", len(tools))

	// 只在删除成功后移除待清理记录，失败的 ID 留在 Pending 中供下次同步、停用或删除时重试
	for _, oldID := range pendingIDs {
		if oldID == "" || oldID == activeApp.ID {
			continue
		}
		if err := client.DeleteCustomApp(opCtx, oldID); err != nil {
			logging.Warn(accountID, "清理旧的官网自定义 MCP 应用失败", "应用ID", oldID, "错误", err)
			continue
		}
		c.mu.Lock()
		cur := c.ownedApps[accountID]
		cur.Pending = slices.DeleteFunc(cur.Pending, func(id string) bool { return id == oldID })
		c.ownedApps[accountID] = cur
		c.saveStateLocked()
		c.mu.Unlock()
	}
}
