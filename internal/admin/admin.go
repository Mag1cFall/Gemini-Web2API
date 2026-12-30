// Package admin 提供管理端接口：状态与事件流、账号、模型、请求、日志、用量与设置
package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/accounts"
	"github.com/Mag1cFall/Gemini-Web2API/internal/adapter"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/pricing"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/gin-gonic/gin"
)

// Deps 是管理端使用的运行期组件与进程信息
type Deps struct {
	Pool       *balancer.AccountPool
	Accounts   *accounts.Manager
	Store      *requestdb.Store
	Settings   *Settings
	Version    string
	StartedAt  time.Time
	ListenAddr string
	// ReservedListen 是被 Windows 保留而改用 ListenAddr 的配置地址，没有改用时为空
	ReservedListen string
	Desktop        bool
	DataDir        string
	// PickPath 在桌面版弹出系统目录选择对话框，非桌面版为 nil
	PickPath func(start string) (string, error)
	Updates  UpdateService
	LocalMCP LocalMCPService
	// Stopping 在服务开始停机时关闭，已打开的事件流随之结束
	Stopping <-chan struct{}
}

type handler struct {
	Deps
	sessions     sessionStore
	attempts     loginAttempts
	pairing      pairingTokens
	loginWindows browserLogins
	snapshots    browserSnapshots
	tasks        accountTasks
	eventsMu     sync.Mutex
	snapAt       time.Time
	snap         eventSnapshot
}

// eventSnapshot 保存单次 SSE 快照刷新中 6 项状态的序列化字节与变更序号，多连接在同一秒内复用
type eventSnapshot struct {
	version uint64
	items   [6]eventSnapshotItem
}

type eventSnapshotItem struct {
	kind string
	data []byte
}

// Mount 在 /api 下注册管理端接口
func Mount(router *gin.Engine, deps Deps) {
	h := &handler{Deps: deps}
	deps.Settings.changed = h.sessions.clear
	router.POST("/api/pairing/accounts", h.pairingAccount)
	api := router.Group("/api", h.guard)
	api.GET("/auth/session", h.session)
	api.POST("/auth/login", h.login)
	api.POST("/auth/logout", h.logout)
	h.mountBrowserLogin(api)
	api.GET("/status", func(c *gin.Context) { c.JSON(http.StatusOK, h.status()) })
	api.GET("/events", h.events)
	api.GET("/accounts", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"accounts": h.accountViews()}) })
	api.PUT("/accounts/:id", h.updateAccount)
	api.DELETE("/accounts/:id", h.deleteAccount)
	api.POST("/accounts/:id/verify", h.verifyAccount)
	api.POST("/accounts/:id/cookie", h.updateAccountCookie)
	api.POST("/accounts/:id/usage", h.refreshUsage)
	api.GET("/accounts/import/chrome", h.chromeProfiles)
	api.POST("/accounts/import/chrome", h.importChrome)
	api.GET("/accounts/import/browser/addresses", h.browserAddresses)
	api.POST("/accounts/import/browser/discover", h.discoverBrowser)
	api.POST("/accounts/import/browser", h.importBrowser)
	api.POST("/accounts/import/cookie/discover", h.discoverCookie)
	api.POST("/accounts/import/cookie", h.importCookie)
	api.GET("/accounts/tasks", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"tasks": h.tasks.list()}) })
	api.DELETE("/accounts/tasks/:id", h.removeTask)
	api.POST("/warmup", h.warmup)
	api.POST("/pairing", h.createPairing)
	api.GET("/accounts/usage", func(c *gin.Context) {
		refresh, _ := strconv.ParseBool(c.Query("refresh"))
		c.JSON(http.StatusOK, h.Pool.Usage(c.Request.Context(), refresh))
	})
	api.GET("/models", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"models": h.models()}) })
	api.GET("/routes", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"routes": publicRoutes(router)}) })
	api.GET("/hedge", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"models": h.hedgeStats()}) })
	api.GET("/directories", h.directories)
	api.POST("/paths/pick", h.pickPath)
	api.GET("/cooldowns", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"cooldowns": h.cooldowns()}) })
	api.DELETE("/accounts/:id/cooldowns/:scope", h.clearCooldown)
	api.GET("/requests", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"requests": logging.ActiveRequests(), "recent": logging.RecentRequests()})
	})
	api.POST("/requests/:id/cancel", h.cancelRequest)
	api.GET("/requests/:id/body", requestdb.BodyHandler(deps.Store))
	api.GET("/logs", requestdb.LogsHandler(deps.Store))
	api.DELETE("/logs", func(c *gin.Context) {
		through, err := strconv.ParseInt(c.Query("through"), 10, 64)
		if err != nil {
			writeError(c, http.StatusBadRequest, "invalid_request", "through 必须是整数")
			return
		}
		logging.ClearThrough(through)
		if err := deps.Store.ClearLogs(c.Request.Context(), through); err != nil {
			writeError(c, http.StatusInternalServerError, "logs_clear_failed", err.Error())
			return
		}
		c.Status(http.StatusNoContent)
	})
	api.GET("/usage", requestdb.UsageHandler(deps.Store))
	api.GET("/usage/records", requestdb.RecordsHandler(deps.Store))
	api.GET("/usage/records.csv", requestdb.ExportHandler(deps.Store))
	api.GET("/config", func(c *gin.Context) { c.JSON(http.StatusOK, h.Settings.View()) })
	api.PUT("/config", h.updateConfig)
	api.GET("/proxies", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"proxies": h.Accounts.ProxyStatus()}) })
	api.POST("/proxies/check", h.checkProxies)
	api.GET("/update", h.updateStatus)
	api.POST("/update", h.applyUpdate)
	api.GET("/local-mcp", h.localMCPStatus)
	api.POST("/local-mcp/approvals/:id", h.resolveLocalMCPApproval)
}

// NotFound 以管理端错误体返回未知的 /api 路径
func NotFound(c *gin.Context) {
	writeError(c, http.StatusNotFound, "not_found", "未知的管理端接口 "+c.Request.Method+" "+c.Request.URL.Path)
}

// accountCounts 是各状态的账号数
type accountCounts struct {
	Total        int `json:"total"`
	Available    int `json:"available"`
	CoolingDown  int `json:"cooling_down"`
	Initializing int `json:"initializing"`
	AuthRequired int `json:"auth_required"`
	Unavailable  int `json:"unavailable"`
	Disabled     int `json:"disabled"`
}

// serviceStatus 是服务运行状态
type serviceStatus struct {
	Version        string        `json:"version"`
	Ready          bool          `json:"ready"`
	StartedAt      time.Time     `json:"started_at"`
	ListenAddr     string        `json:"listen_addr"`
	ReservedListen string        `json:"reserved_listen,omitempty"`
	BaseURL        string        `json:"base_url"`
	APIKeyRequired bool          `json:"api_key_required"`
	ActiveRequests int           `json:"active_requests"`
	Accounts       accountCounts `json:"accounts"`
	// Guest 是访客会话的状态
	Guest   *balancer.AccountStatus `json:"guest,omitempty"`
	Desktop bool                    `json:"desktop"`
	DataDir string                  `json:"data_dir"`
}

func (h *handler) status() serviceStatus {
	return h.statusFrom(h.Pool.Status())
}

func (h *handler) statusFrom(pool balancer.PoolStatus) serviceStatus {
	return serviceStatus{
		Version: h.Version, Ready: pool.Ready(), StartedAt: h.StartedAt, ListenAddr: h.ListenAddr, ReservedListen: h.ReservedListen,
		BaseURL: BaseURL(h.ListenAddr), APIKeyRequired: h.Settings.APIKey() != "", ActiveRequests: logging.ActiveCount(),
		Accounts: accountCounts{
			Total: pool.Total, Available: pool.Available, CoolingDown: pool.CoolingDown, Initializing: pool.Initializing,
			AuthRequired: pool.AuthRequired, Unavailable: pool.Unavailable, Disabled: pool.Disabled,
		},
		Guest:   pool.Guest,
		Desktop: h.Desktop, DataDir: h.DataDir,
	}
}

// BaseURL 返回客户端接入地址，监听全部地址时用本机回环地址
func BaseURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://" + listen
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// modelInfo 是管理端模型页的模型
type modelInfo struct {
	ID               string   `json:"id"`
	DisplayName      string   `json:"display_name"`
	Description      string   `json:"description"`
	Default          bool     `json:"default"`
	AliasOf          string   `json:"alias_of,omitempty"`
	Tool             string   `json:"tool,omitempty"`
	Capabilities     []string `json:"capabilities"`
	ThinkingLevels   []string `json:"thinking_levels"`
	MinContextWindow int      `json:"min_context_window"`
	MaxContextWindow int      `json:"max_context_window"`
	Accounts         []string `json:"accounts"`
	CoolingAccounts  []string `json:"cooling_accounts"`
	// Price 为按 Gemini API 单价估算费用所用的当前单价，没有对应单价的模型没有该字段
	Price *pricing.Price `json:"price,omitempty"`
	// Hidden 表示该模型当前在设置中关闭、不在公开 API 中开放
	Hidden bool `json:"hidden"`
	// PredefinedGem 表示该条目是官网 CNgdBe 类型 3 的 Google 预置 Gem
	PredefinedGem bool `json:"predefined_gem,omitempty"`
}

// modelTools 是官网工具条目在模型页的工具名
var modelTools = map[gemini.Feature]string{
	gemini.FeatureImage: "image", gemini.FeatureVideo: "video", gemini.FeatureMusic: "music", gemini.FeatureCanvas: "canvas",
	gemini.FeatureDeepResearch: "deep_research", gemini.FeatureLearning: "guided_learning", gemini.FeatureTask: "task",
}

func (h *handler) models() []modelInfo {
	return h.modelsFrom(h.Pool.Status())
}

func (h *handler) modelsFrom(pool balancer.PoolStatus) []modelInfo {
	cooling := make(map[string][]string)
	now := time.Now()
	for _, account := range pool.Accounts {
		for _, cooldown := range account.ModelCooldowns {
			if now.Before(cooldown.Until) {
				key := gemini.CanonicalModelID(cooldown.Model)
				cooling[key] = append(cooling[key], account.AccountID)
			}
		}
	}
	catalog := adapter.AllCatalog(h.Pool)
	models := make([]modelInfo, 0, len(catalog))
	for _, model := range catalog {
		levels := make([]string, 0, len(model.ThinkingLevels))
		for _, level := range model.ThinkingLevels {
			levels = append(levels, level.String())
		}
		target := model.ID
		if model.AliasOf != "" {
			target = model.AliasOf
		}
		info := modelInfo{
			ID: model.ID, DisplayName: model.DisplayName, Description: model.Description, Default: model.Default,
			AliasOf: model.AliasOf, Tool: modelTools[model.Feature], Capabilities: nonNil(model.Capabilities), ThinkingLevels: levels,
			MinContextWindow: model.MinInputTokenLimit, MaxContextWindow: model.MaxInputTokenLimit,
			Accounts: nonNil(model.Accounts), CoolingAccounts: nonNil(cooling[gemini.CanonicalModelID(target)]),
			Hidden: model.Hidden, PredefinedGem: model.PredefinedGem,
		}
		if price, ok := pricing.Lookup(target, now); ok {
			info.Price = &price
		}
		models = append(models, info)
	}
	return models
}

// cooldown 是一个账号或账号内一个模型的冷却
type cooldown struct {
	AccountID string    `json:"account_id"`
	Model     string    `json:"model"`
	Until     time.Time `json:"until"`
	Reason    string    `json:"reason"`
}

func (h *handler) cooldowns() []cooldown {
	return h.cooldownsFrom(h.Pool.Status())
}

func (h *handler) cooldownsFrom(pool balancer.PoolStatus) []cooldown {
	result := []cooldown{}
	for _, account := range pool.Accounts {
		if account.CooldownUntil != nil {
			result = append(result, cooldown{AccountID: account.AccountID, Until: *account.CooldownUntil, Reason: account.CooldownReason})
		}
		for _, model := range account.ModelCooldowns {
			result = append(result, cooldown{AccountID: account.AccountID, Model: model.Model, Until: model.Until, Reason: model.Reason})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Until.Before(result[j].Until) })
	return result
}

// clearCooldown 清除账号的一项冷却，scope 为模型 ID，* 表示账号级冷却
func (h *handler) clearCooldown(c *gin.Context) {
	accountID, model := c.Param("id"), c.Param("scope")
	if model == "*" {
		model = ""
	}
	if err := h.Pool.ClearCooldown(accountID, model); err != nil {
		writeError(c, http.StatusNotFound, "account_not_found", err.Error())
		return
	}
	logging.Info(accountID, "冷却已手动清除", "范围", c.Param("scope"))
	c.Status(http.StatusNoContent)
}

func (h *handler) cancelRequest(c *gin.Context) {
	if !logging.CancelRequest(c.Param("id")) {
		writeError(c, http.StatusNotFound, "request_not_found", "请求不存在或已结束")
		return
	}
	c.Status(http.StatusNoContent)
}

// eventPing 是事件流空闲时的保活间隔
const eventPing = 15 * time.Second

// eventSnapshotTTL 是多条 SSE 连接共用同一次状态快照的最短间隔
const eventSnapshotTTL = 500 * time.Millisecond

// loadEventSnapshot 返回当前管理端 6 项状态的 JSON 快照，500ms 内多条 SSE 连接复用同一份结果，单次仅读取一次账号池状态
func (h *handler) loadEventSnapshot() eventSnapshot {
	now := time.Now()
	h.eventsMu.Lock()
	defer h.eventsMu.Unlock()
	if h.snap.version > 0 && now.Sub(h.snapAt) < eventSnapshotTTL {
		return h.snap
	}
	pool := h.Pool.Status()
	sources := [6]struct {
		kind string
		data any
	}{
		{"status", h.statusFrom(pool)},
		{"accounts", h.accountViewsFrom(pool)},
		{"models", h.modelsFrom(pool)},
		{"cooldowns", h.cooldownsFrom(pool)},
		{"requests", logging.ActiveRequests()},
		{"recent", logging.RecentRequests()},
	}
	changed := h.snap.version == 0
	var next eventSnapshot
	for index, item := range sources {
		encoded, _ := json.Marshal(item.data)
		if h.snap.version > 0 && bytes.Equal(encoded, h.snap.items[index].data) {
			next.items[index] = h.snap.items[index]
			continue
		}
		changed = true
		next.items[index] = eventSnapshotItem{kind: item.kind, data: encoded}
	}
	next.version = h.snap.version
	if changed {
		next.version++
	}
	h.snap = next
	h.snapAt = now
	return h.snap
}

// events 以 SSE 先用一条 logs 事件回放历史日志再推送状态快照，之后推送快照的变化与逐条的新日志
func (h *handler) events(c *gin.Context) {
	history, logs, cancel := logging.Subscribe(2000)
	defer cancel()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	lastSent := time.Now()
	var frame bytes.Buffer
	send := func(kind string, data any) bool {
		payload, _ := json.Marshal(struct {
			Type string `json:"type"`
			Data any    `json:"data"`
		}{kind, data})
		frame.Reset()
		frame.WriteString("data: ")
		frame.Write(payload)
		frame.WriteString("\n\n")
		if _, err := c.Writer.Write(frame.Bytes()); err != nil {
			return false
		}
		lastSent = time.Now()
		return true
	}
	var lastVersion uint64
	var sent [6][]byte
	push := func() bool {
		snap := h.loadEventSnapshot()
		if snap.version == lastVersion {
			return true
		}
		for index, item := range snap.items {
			if bytes.Equal(item.data, sent[index]) {
				continue
			}
			sent[index] = item.data
			if !send(item.kind, json.RawMessage(item.data)) {
				return false
			}
		}
		lastVersion = snap.version
		return true
	}
	if !send("logs", nonNil(history)) {
		return
	}
	if !push() {
		return
	}
	c.Writer.Flush()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-h.Stopping:
			return
		case event, ok := <-logs:
			if !ok || !send("log", event) {
				return
			}
		case <-ticker.C:
			if !push() {
				return
			}
			if time.Since(lastSent) >= eventPing {
				if _, err := c.Writer.Write([]byte(": ping\n\n")); err != nil {
					return
				}
				lastSent = time.Now()
			}
		}
		c.Writer.Flush()
	}
}

func (h *handler) updateConfig(c *gin.Context) {
	var update ConfigUpdate
	if !bindJSON(c, &update) {
		return
	}
	if err := h.Settings.Update(update); err != nil {
		var invalid *validationError
		if errors.As(err, &invalid) {
			writeError(c, http.StatusBadRequest, "invalid_config", invalid.Error())
			return
		}
		writeError(c, http.StatusInternalServerError, "config_write_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, h.Settings.View())
}

// route 是一个公开接口的方法与 gin 路径
type route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// publicRoutes 列出 router 上注册的全部公开接口，不含管理端与就绪检查
func publicRoutes(router *gin.Engine) []route {
	routes := []route{}
	for _, item := range router.Routes() {
		if strings.HasPrefix(item.Path, "/api/") || item.Path == "/readyz" {
			continue
		}
		routes = append(routes, route{Method: item.Method, Path: item.Path})
	}
	return routes
}

// writeError 以管理端错误体结束请求
func writeError(c *gin.Context, status int, code string, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}

// bindJSON 解析 JSON 请求体，失败时返回 400
func bindJSON(c *gin.Context, target any) bool {
	if err := json.NewDecoder(c.Request.Body).Decode(target); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "请求体不是有效的 JSON: "+err.Error())
		return false
	}
	return true
}

func nonNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}
