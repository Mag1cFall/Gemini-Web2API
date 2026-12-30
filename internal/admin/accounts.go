package admin

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/chromeauth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/gin-gonic/gin"
)

const (
	// browserSnapshotLifetime 是浏览器发现结果在服务端保留 Cookie 快照的有效期
	browserSnapshotLifetime = 10 * time.Minute
	// browserSnapshotLimit 是服务端同时保留的浏览器 Cookie 快照上限
	browserSnapshotLimit = 16
)

type browserSnapshot struct {
	cookies string
	expires time.Time
}

// browserSnapshots 在服务端短期保存浏览器读取到的 Google 域 Cookie，避免 Cookie 往返管理页
type browserSnapshots struct {
	mu      sync.Mutex
	entries map[string]browserSnapshot
}

// put 保存一份浏览器 Cookie 快照并返回随机引用令牌，同时清理已过期或超出上限的旧条目
func (store *browserSnapshots) put(cookies string, now time.Time) string {
	token := rand.Text()
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.entries == nil {
		store.entries = make(map[string]browserSnapshot)
	}
	for key, entry := range store.entries {
		if !now.Before(entry.expires) {
			delete(store.entries, key)
		}
	}
	for len(store.entries) >= browserSnapshotLimit {
		var oldestKey string
		var oldest time.Time
		for key, entry := range store.entries {
			if oldestKey == "" || entry.expires.Before(oldest) {
				oldestKey, oldest = key, entry.expires
			}
		}
		delete(store.entries, oldestKey)
	}
	store.entries[token] = browserSnapshot{cookies: cookies, expires: now.Add(browserSnapshotLifetime)}
	return token
}

// get 按引用令牌取出未过期的浏览器 Cookie 快照
func (store *browserSnapshots) get(token string, now time.Time) (string, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.entries[token]
	if !ok {
		return "", false
	}
	if !now.Before(entry.expires) {
		delete(store.entries, token)
		return "", false
	}
	return entry.cookies, true
}

// accountView 是管理端返回的账号状态与首页读取的登录邮箱
type accountView struct {
	balancer.AccountStatus
	// Email 是首页 oPEP7c 给出的登录邮箱，账号尚未初始化时为空
	Email string `json:"email,omitempty"`
	// Abuse 是最近一次初始化读取的账号异常状态，尚未读取时为空
	Abuse *gemini.AbuseStatus `json:"abuse,omitempty"`
	// FixedProxyID 是账号固定代理命中代理池条目时的唯一标识，不在代理池中时为空
	FixedProxyID string `json:"fixed_proxy_id,omitempty"`
}

// accountViews 返回全部账号的管理端状态
func (h *handler) accountViews() []accountView {
	return h.accountViewsFrom(h.Pool.Status())
}

func (h *handler) accountViewsFrom(pool balancer.PoolStatus) []accountView {
	accounts := pool.Accounts
	views := make([]accountView, len(accounts))
	for index, account := range accounts {
		views[index].AccountStatus = account
		if client := h.Pool.Client(account.AccountID); client != nil {
			views[index].Email = client.Email()
			views[index].Abuse = client.AbuseStatus()
		}
		if h.Accounts != nil && account.Source == "browser" && views[index].Email == "" {
			views[index].Email = h.Accounts.BrowserEmail(account.AccountID)
		}
		if h.Accounts != nil && account.FixedProxy != "" {
			views[index].FixedProxyID = h.Accounts.PoolProxyID(account.FixedProxy)
		}
	}
	return views
}

// account 返回单个账号的状态
func (h *handler) account(id string) (accountView, bool) {
	for _, account := range h.accountViews() {
		if account.AccountID == id {
			return account, true
		}
	}
	return accountView{}, false
}

// respondAccount 返回账号最新状态，操作失败时返回 400 与原因
func (h *handler) respondAccount(c *gin.Context, id string, err error) {
	if err != nil {
		writeError(c, http.StatusBadRequest, "account_operation_failed", err.Error())
		return
	}
	account, ok := h.account(id)
	if !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	c.JSON(http.StatusOK, gin.H{"account": account})
}

func (h *handler) updateAccount(c *gin.Context) {
	id := c.Param("id")
	if _, ok := h.account(id); !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	var input struct {
		Enabled *bool   `json:"enabled"`
		Proxy   *string `json:"proxy"`
	}
	if !bindJSON(c, &input) {
		return
	}
	var err error
	if input.Proxy != nil {
		err = h.Accounts.SetProxy(id, strings.TrimSpace(*input.Proxy))
	}
	if err == nil && input.Enabled != nil {
		err = h.Accounts.SetEnabled(id, *input.Enabled)
	}
	h.respondAccount(c, id, err)
}

// updateAccountCookie 用粘贴的新 Cookie 就地更新指定账号的登录凭据，按原账号邮箱在多账号 Cookie 中核对会话并沿用原代理与停用状态
func (h *handler) updateAccountCookie(c *gin.Context) {
	id := c.Param("id")
	acc, ok := h.account(id)
	if !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	var input struct {
		Cookies string `json:"cookies"`
	}
	if !bindJSON(c, &input) {
		return
	}
	cookies := strings.TrimSpace(input.Cookies)
	if cookies == "" {
		writeError(c, http.StatusBadRequest, "invalid_request", "cookies 不能为空")
		return
	}
	_, err := h.Accounts.UpdateAccountCookie(c.Request.Context(), id, acc.Email, cookies)
	h.respondAccount(c, id, err)
}

func (h *handler) deleteAccount(c *gin.Context) {
	id := c.Param("id")
	if _, ok := h.account(id); !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	if err := h.Accounts.Remove(id); err != nil {
		writeError(c, http.StatusInternalServerError, "account_operation_failed", err.Error())
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *handler) verifyAccount(c *gin.Context) {
	id := c.Param("id")
	if _, ok := h.account(id); !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	h.respondAccount(c, id, h.Accounts.Verify(id))
}

// refreshUsage 重新读取一个账号的官网用量，账号停用或尚未登录时返回 409
func (h *handler) refreshUsage(c *gin.Context) {
	id := c.Param("id")
	if _, ok := h.account(id); !ok {
		writeError(c, http.StatusNotFound, "account_not_found", "账号不存在")
		return
	}
	client := h.Pool.Client(id)
	if client == nil {
		writeError(c, http.StatusConflict, "account_not_ready", "账号未就绪")
		return
	}
	usage, err := client.FetchUsage(c.Request.Context())
	if err != nil {
		if errors.Is(err, gemini.ErrUsageUnavailable) {
			c.JSON(http.StatusOK, gin.H{"usage": nil})
			return
		}
		writeError(c, http.StatusBadGateway, "usage_failed", logging.SanitizeError(err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"usage": usage})
}

// chromeProfile 是本机 Chrome 中可导入的账号
type chromeProfile struct {
	ID          string `json:"id"`
	Profile     string `json:"profile"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Importable  bool   `json:"importable"`
	Imported    bool   `json:"imported"`
	Reason      string `json:"reason,omitempty"`
}

func (h *handler) chromeProfiles(c *gin.Context) {
	if !chromeauth.Supported {
		c.JSON(http.StatusOK, gin.H{"supported": false, "profiles": []chromeProfile{}})
		return
	}
	discovered, err := h.Accounts.ChromeAccounts()
	if err != nil {
		writeError(c, http.StatusInternalServerError, "chrome_unavailable", err.Error())
		return
	}
	profiles := make([]chromeProfile, 0, len(discovered))
	for _, account := range discovered {
		profiles = append(profiles, chromeProfile{
			ID: chromeauth.AccountID(account.Email), Profile: account.Profile, DisplayName: account.DisplayName,
			Email: account.Email, Importable: account.Importable, Imported: account.Imported, Reason: account.Reason,
		})
	}
	c.JSON(http.StatusOK, gin.H{"supported": true, "profiles": profiles})
}

// importChrome 在后台任务中并发导入选中的本机 Chrome 账号，返回 202 与任务
func (h *handler) importChrome(c *gin.Context) {
	var input struct {
		Emails []string `json:"emails"`
		Proxy  string   `json:"proxy"`
	}
	if !bindJSON(c, &input) {
		return
	}
	if len(input.Emails) == 0 {
		writeError(c, http.StatusBadRequest, "invalid_request", "emails 不能为空")
		return
	}
	importAccount := h.Accounts.ChromeImporter(strings.TrimSpace(input.Proxy))
	task := h.tasks.startConcurrent(c.Request.Context(), "chrome", input.Emails, chromeauth.MaxImportConcurrency, func(ctx context.Context, index int) error {
		return importAccount(ctx, input.Emails[index])
	})
	c.JSON(http.StatusAccepted, gin.H{"task": task})
}

// browserAddresses 扫描本机开启远程调试端口的浏览器地址
func (h *handler) browserAddresses(c *gin.Context) {
	addresses, err := h.Accounts.DebugBrowsers(c.Request.Context())
	if err != nil {
		writeError(c, http.StatusInternalServerError, "browser_scan_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"addresses": nonNil(addresses)})
}

// discoverBrowser 经远程调试地址读取浏览器 Google 域 Cookie 并识别已登录账号，仅返回账号、浏览器信息与短期引用令牌
func (h *handler) discoverBrowser(c *gin.Context) {
	var input struct {
		Address string `json:"address"`
		Proxy   string `json:"proxy"`
	}
	if !bindJSON(c, &input) {
		return
	}
	address := strings.TrimSpace(input.Address)
	if address == "" {
		writeError(c, http.StatusBadRequest, "invalid_request", "address 不能为空")
		return
	}
	result, err := h.Accounts.DiscoverBrowser(c.Request.Context(), address, strings.TrimSpace(input.Proxy))
	if err != nil {
		writeError(c, http.StatusBadRequest, "browser_discover_failed", err.Error())
		return
	}
	token := h.snapshots.put(result.Cookies, time.Now())
	c.JSON(http.StatusOK, gin.H{
		"token":        token,
		"product":      result.Product,
		"device_bound": result.DeviceBound,
		"accounts":     result.Accounts,
	})
}

// cookieImportAccount 是浏览器导入与 Cookie 导入共用的目标账号项
type cookieImportAccount struct {
	Email    string `json:"email"`
	AuthUser int    `json:"auth_user"`
}

// startCookieImportTask 启动批量 Cookie 导入任务并返回 202，浏览器导入与 Cookie 导入共用该入口
func (h *handler) startCookieImportTask(c *gin.Context, kind string, cookies string, proxy string, accounts []cookieImportAccount) {
	labels := make([]string, len(accounts))
	for index, account := range accounts {
		labels[index] = account.Email
	}
	proxy = strings.TrimSpace(proxy)
	task := h.tasks.start(c.Request.Context(), kind, labels, func(ctx context.Context, index int) error {
		account := accounts[index]
		_, err := h.Accounts.ImportCookie(ctx, cookies, account.Email, proxy, account.AuthUser)
		return err
	})
	c.JSON(http.StatusAccepted, gin.H{"task": task})
}

// importBrowser 在后台任务中逐个导入从远程调试浏览器选中的账号，凭短期引用令牌取回服务端快照或按调试地址直接读取，返回 202 与任务
func (h *handler) importBrowser(c *gin.Context) {
	var input struct {
		Token    string                `json:"token"`
		Address  string                `json:"address"`
		Proxy    string                `json:"proxy"`
		Accounts []cookieImportAccount `json:"accounts"`
	}
	if !bindJSON(c, &input) {
		return
	}
	if len(input.Accounts) == 0 {
		writeError(c, http.StatusBadRequest, "invalid_request", "accounts 不能为空")
		return
	}
	var cookies string
	token := strings.TrimSpace(input.Token)
	switch {
	case token != "":
		var ok bool
		cookies, ok = h.snapshots.get(token, time.Now())
		if !ok {
			writeError(c, http.StatusBadRequest, "browser_snapshot_expired", "浏览器读取结果已过期，请重新读取账号")
			return
		}
	case strings.TrimSpace(input.Address) != "":
		browser, err := chromeauth.ReadBrowserCookies(c.Request.Context(), strings.TrimSpace(input.Address))
		if err != nil {
			writeError(c, http.StatusBadRequest, "browser_discover_failed", err.Error())
			return
		}
		cookies = browser.Cookies
	default:
		writeError(c, http.StatusBadRequest, "invalid_request", "token 或 address 不能为空")
		return
	}
	h.startCookieImportTask(c, "browser", cookies, input.Proxy, input.Accounts)
}

// discoverCookie 识别 Cookie 中各会话登录的账号
func (h *handler) discoverCookie(c *gin.Context) {
	var input struct {
		Cookies string `json:"cookies"`
		Proxy   string `json:"proxy"`
	}
	if !bindJSON(c, &input) {
		return
	}
	found, err := h.Accounts.DiscoverCookie(c.Request.Context(), input.Cookies, strings.TrimSpace(input.Proxy))
	if err != nil {
		writeError(c, http.StatusBadRequest, "cookie_discover_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"accounts": found, "device_bound": chromeauth.HasDeviceBoundCookie(input.Cookies)})
}

// importCookie 在后台任务中逐个导入 Cookie 中选中会话的账号，账号 ID 取自邮箱，返回 202 与任务
func (h *handler) importCookie(c *gin.Context) {
	var input struct {
		Cookies  string                `json:"cookies"`
		Proxy    string                `json:"proxy"`
		Accounts []cookieImportAccount `json:"accounts"`
	}
	if !bindJSON(c, &input) {
		return
	}
	if len(input.Accounts) == 0 {
		writeError(c, http.StatusBadRequest, "invalid_request", "accounts 不能为空")
		return
	}
	h.startCookieImportTask(c, "cookie", input.Cookies, input.Proxy, input.Accounts)
}
