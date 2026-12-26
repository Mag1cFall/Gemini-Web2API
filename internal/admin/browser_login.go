package admin

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/accounts"
	"github.com/Mag1cFall/Gemini-Web2API/internal/adapter"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// 同一实例一次只打开一个新账号的独立窗口。访问窗口需要原管理会话和操作 ID。
type browserLogins struct {
	mu      sync.Mutex
	current *loginWindow
}
type loginWindow struct {
	id, mode, target, profile, proxy string
	owner                            *adminSession
	relogin                          *accounts.BrowserRelogin
	expires                          time.Time
	ctx                              context.Context
	cancel                           context.CancelFunc
	window                           *browserchat.Window
	checking, viewing, committed     bool
}

func (h *handler) mountBrowserLogin(api *gin.RouterGroup) {
	group := api.Group("/browser-login", h.browserLoginGuard)
	group.GET("", h.browserAvailability)
	group.POST("", h.beginBrowserLogin)
	group.GET("/:id", h.browserLoginState)
	group.DELETE("/:id", h.cancelBrowserLogin)
	group.POST("/:id/finish", h.finishBrowserLogin)
	group.GET("/:id/view", h.browserLoginView)
}

func (h *handler) browserLoginGuard(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	if !loopbackRequest(c) && (!h.authenticated(c) || !strings.HasPrefix(adapter.RequestBaseURL(c), "https://")) {
		writeError(c, 403, "browser_login_secure", "远程浏览器登录需使用 HTTPS 和管理员会话")
		return
	}
	if origin := c.GetHeader("Origin"); origin != "" && !strings.HasPrefix(adapter.RequestBaseURL(c)+"/", origin+"/") {
		writeError(c, 403, "admin_cross_origin", "浏览器登录只允许同源访问")
		return
	}
	if (c.Request.Method == http.MethodPost && c.ContentType() != "application/json") || c.GetHeader("Sec-Fetch-Site") == "cross-site" {
		writeError(c, 403, "browser_login_request", "仅接受管理面板的同源操作")
		return
	}
	c.Next()
}

func (h *handler) loginOptions(c *gin.Context) (string, error) {
	mode, err := browserchat.Mode()
	if err != nil {
		return mode, err
	}
	if mode == "window" && !loopbackRequest(c) {
		return mode, errors.New("远程主机需启用独立虚拟显示和浏览器登录组件")
	}
	if mode == "remote" && !h.authenticated(c) {
		return mode, errors.New("启用远程窗口前，请先开启管理端登录并登录")
	}
	if !loopbackRequest(c) && h.Settings.APIKey() == "" {
		return mode, errors.New("请先设置 API 访问密钥")
	}
	_, err = browserchat.Executable()
	return mode, err
}
func (h *handler) browserAvailability(c *gin.Context) {
	mode, err := h.loginOptions(c)
	result := gin.H{"available": err == nil, "mode": mode}
	if err != nil {
		result["reason"] = err.Error()
	}
	s := &h.loginWindows
	s.mu.Lock()
	if w := s.current; w != nil && w.ctx.Err() == nil && w.owner == h.loginSession(c) {
		result["active"] = w.status()
	}
	s.mu.Unlock()
	c.JSON(200, result)
}
func (w *loginWindow) status() gin.H {
	state := "waiting"
	if w.checking {
		state = "checking"
	} else if w.window != nil && w.window.Closed() {
		state = "closed"
	}
	result := gin.H{"id": w.id, "state": state, "mode": w.mode, "target": w.target, "expires_at": w.expires}
	if w.relogin != nil {
		result["account_id"] = w.relogin.ID
		result["email"] = w.relogin.Email
	}
	return result
}

// 交互登录、验证和后续请求固定使用同一设置，避免从多个代理中随机选取。
func browserLoginProxy() string {
	if proxy, ok := os.LookupEnv("GEMINI_BROWSER_PROXY"); ok {
		proxy = strings.TrimSpace(proxy)
		if proxy == proxypool.Direct {
			return ""
		}
		return proxy
	}
	if runtime.GOOS == "windows" {
		return proxypool.System()
	}
	return ""
}

func (h *handler) beginBrowserLogin(c *gin.Context) {
	var input struct {
		Target    string `json:"target"`
		AccountID string `json:"account_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if !bindJSON(c, &input) {
		return
	}
	if (input.AccountID == "" && !browserchat.ValidTarget(input.Target)) || (input.AccountID != "" && (input.Target != "" || !browserchat.ValidProfileID(input.AccountID))) {
		writeError(c, 400, "browser_login_target", "请选择企业版或个人版")
		return
	}
	mode, err := h.loginOptions(c)
	if err != nil {
		writeError(c, 409, "browser_login_unavailable", err.Error())
		return
	}
	s := &h.loginWindows
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		writeError(c, 409, "browser_login_busy", "已有登录窗口，请先完成、取消或等待其到期")
		return
	}
	var relogin *accounts.BrowserRelogin
	var profile string
	proxy := browserLoginProxy()
	if input.AccountID != "" {
		relogin, err = h.Accounts.BeginBrowserRelogin(input.AccountID)
		if err != nil {
			writeError(c, 409, "browser_login_account", err.Error())
			return
		}
		profile, input.Target, proxy = relogin.Profile, relogin.Target, relogin.Proxy
	} else {
		profile, err = browserchat.NewProfile(h.Accounts.Settings().AuthDir)
		if err != nil {
			writeError(c, 500, "browser_profile", "无法创建独立浏览器目录")
			return
		}
	}
	owner := h.loginSession(c)
	parent := context.Background()
	if owner != nil {
		parent = owner.ctx
	}
	expires := time.Now().Add(browserchat.LoginLifetime)
	ctx, cancel := context.WithDeadline(parent, expires)
	w := &loginWindow{id: rand.Text(), mode: mode, target: input.Target, profile: profile, owner: owner, ctx: ctx, cancel: cancel, expires: expires}
	w.proxy, w.relogin = proxy, relogin
	w.window, err = browserchat.Open(ctx, profile, w.target, mode, w.proxy)
	if err != nil {
		cancel()
		_ = browserchat.Discard(profile)
		writeError(c, 502, "browser_login_start", err.Error())
		return
	}
	s.current = w
	go func() {
		select {
		case <-h.Stopping:
			cancel()
		case <-ctx.Done():
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !w.checking {
			s.clear(w)
		}
	}()
	c.JSON(201, w.status())
}

// 调用时持有 s.mu。已成功登记的目录归账号管理器所有。
func (s *browserLogins) clear(w *loginWindow) {
	if s.current != w {
		return
	}
	w.cancel()
	w.window.Close()
	if !w.committed {
		_ = browserchat.Discard(w.profile)
	}
	s.current = nil
}
func (h *handler) ownedWindow(c *gin.Context) *loginWindow {
	w := h.loginWindows.current
	if w == nil || w.id != c.Param("id") || w.ctx.Err() != nil || w.owner != h.loginSession(c) || (w.owner == nil && !loopbackRequest(c)) {
		writeError(c, 404, "browser_login_missing", "登录窗口不存在或已过期")
		return nil
	}
	return w
}
func (h *handler) browserLoginState(c *gin.Context) {
	s := &h.loginWindows
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := h.ownedWindow(c); w != nil {
		c.JSON(200, w.status())
	}
}
func (h *handler) cancelBrowserLogin(c *gin.Context) {
	s := &h.loginWindows
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := h.ownedWindow(c); w != nil {
		w.cancel()
		if !w.checking {
			s.clear(w)
		}
		c.Status(204)
	}
}
func (h *handler) finishBrowserLogin(c *gin.Context) {
	s := &h.loginWindows
	s.mu.Lock()
	w := h.ownedWindow(c)
	if w == nil {
		s.mu.Unlock()
		return
	}
	if w.checking || (w.mode == "window" && !w.window.Closed()) {
		s.mu.Unlock()
		writeError(c, 409, "browser_login_in_progress", "请先完成 Google 登录并关闭独立浏览器窗口")
		return
	}
	w.checking = true
	s.mu.Unlock()
	check, cancel := context.WithTimeout(w.ctx, 65*time.Second)
	defer cancel()
	stop := context.AfterFunc(c.Request.Context(), cancel)
	defer stop()
	executable, err := browserchat.Executable()
	var identity browserchat.Identity
	if err == nil {
		runtime := browserchat.Runtime{Executable: executable, Profile: w.profile, Target: w.target, Proxy: w.proxy}
		if w.relogin != nil {
			runtime.ExpectedEmail = w.relogin.Email
			runtime.PreviousProfile = w.relogin.PreviousProfile
		}
		identity, err = w.window.Verify(check, runtime)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.checking = false
	if w.ctx.Err() != nil {
		s.clear(w)
		writeError(c, 410, "browser_login_expired", "登录已取消或超时，请重新开始")
		return
	}
	if errors.Is(err, browserchat.ErrBrowserMismatch) {
		writeError(c, 409, "browser_login_mismatch", "请切换到原 Google 账号及其原工作区后重新验证，原账号已保留")
		return
	}
	if err != nil || check.Err() != nil || identity.Email == "" || identity.Enterprise != (w.target == browserchat.Enterprise) || len(identity.Models) == 0 {
		// The original window and its profile stay with the same administrator until
		// success, cancellation or expiry. A failed attempt must not discard the login.
		msg := "暂时无法确认账号和模型，请等 Gemini 对话框加载完毕后重试"
		if errors.Is(err, browserchat.ErrMultiplePages) {
			msg = "请只保留一个要添加的 Gemini 对话标签页，再点击验证"
		} else if errors.Is(err, browserchat.ErrLoginRequired) {
			msg = "当前窗口还没有可验证的 Gemini 对话页，请完成登录并打开所选版本的对话页后重试"
		} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, browserchat.ErrPagePending) {
			msg = "暂未识别到账号或模型，请等对话框和模型选择器加载完成后重试"
		}
		if w.window.Closed() {
			msg = "窗口已关闭，暂时无法恢复登录。可重试验证，或取消后重新登录"
		}
		writeError(c, 409, "browser_login_unverified", msg)
		return
	}
	if w.relogin != nil && !strings.EqualFold(identity.Email, w.relogin.Email) {
		writeError(c, 409, "browser_login_mismatch", "登录邮箱与原账号不一致。请在当前窗口切换到原 Google 账号后重试")
		return
	}
	// Release Chromium's profile before the account manager starts its first request.
	w.window.Close()
	if w.ctx.Err() != nil {
		s.clear(w)
		writeError(c, 410, "browser_login_expired", "登录已取消或超时，请重新开始")
		return
	}
	var id string
	if w.relogin != nil {
		id = w.relogin.ID
		// 重新连接时可能需要等待独立浏览器交接，允许管理员中途取消。
		w.checking = true
		s.mu.Unlock()
		err = h.Accounts.FinishBrowserRelogin(check, w.relogin, identity)
		s.mu.Lock()
		w.checking = false
		if err != nil {
			if w.ctx.Err() != nil {
				s.clear(w)
				writeError(c, 410, "browser_login_expired", "登录已取消或超时，原账号已保留")
				return
			}
			writeError(c, 409, "browser_login_restore", err.Error())
			return
		}
	} else {
		id, err = h.Accounts.ImportBrowser(w.profile, w.target, identity.Email, w.proxy, identity.AuthUser)
		if err != nil {
			writeError(c, 500, "browser_login_store", "保存浏览器账号失败，请检查认证目录权限后重试")
			return
		}
	}
	w.committed = true
	s.clear(w)
	c.JSON(201, gin.H{"account_id": id, "email": identity.Email})
}

// noVNC 只与此服务创建的本地独立显示通信。没有任意目标地址、桌面或通用代理接口。
func (h *handler) browserLoginView(c *gin.Context) {
	if c.GetHeader("Origin") == "" {
		writeError(c, 403, "browser_login_origin", "缺少同源标识")
		return
	}
	s := &h.loginWindows
	s.mu.Lock()
	w := h.ownedWindow(c)
	if w == nil {
		s.mu.Unlock()
		return
	}
	if w.mode != "remote" || w.owner == nil || w.viewing || w.window.Closed() {
		s.mu.Unlock()
		writeError(c, 409, "browser_window_busy", "远程窗口已关闭或正在使用")
		return
	}
	w.viewing = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); w.viewing = false; s.mu.Unlock() }()
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	conn, err := w.window.Connect(ctx)
	if err != nil {
		writeError(c, 502, "browser_display", "无法连接独立显示")
		return
	}
	defer conn.Close()
	ws, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{Subprotocols: []string{"binary"}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	stream := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer ws.CloseNow()
	go func() {
		select {
		case <-w.window.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	relayDisplay(ctx, stream, conn)
}

func relayDisplay(ctx context.Context, view, screen net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = screen.Close(); _ = view.SetDeadline(time.Now()) })
	defer stop()
	done := make(chan struct{})
	go func() { _, _ = io.Copy(screen, view); cancel(); close(done) }()
	_, _ = io.Copy(view, screen)
	cancel()
	<-done
}
