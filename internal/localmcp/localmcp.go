// Package localmcp 提供暴露本机工作区工具的 Streamable HTTP MCP 服务与纯 Go SSH 反向隧道
package localmcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 本机工具权限档取值
const (
	ModeReadOnly = "readonly"
	ModeConfirm  = "confirm"
	ModeAuto     = "auto"
)

// 本机工具调用记录状态
const (
	CallStatusOK      = "ok"
	CallStatusError   = "error"
	CallStatusDenied  = "denied"
	CallStatusTimeout = "timeout"
)

// defaultApprovalTimeout 是确认档等待用户批准的默认超时时间，小于官网 300 秒流超时
const defaultApprovalTimeout = 4 * time.Minute

// ErrApprovalNotFound 表示待批准项不存在或已结束
var ErrApprovalNotFound = errors.New("approval not found")

// Config 是本机工具的设置
type Config struct {
	// Dir 是授权访问的本机工作目录
	Dir string
	// Mode 是权限档：readonly、confirm 或 auto，空或非法值按 readonly 处理
	Mode string
	// AllowCommand 为真时在 confirm 与 auto 档暴露 run_command 工具
	AllowCommand bool
	// Secret 是服务级随机路径前缀，留空时自动生成
	Secret string
	// Routes 是预置的账号入口路径映射（accountToken -> accountID），用于重建服务时保持已登记地址不变
	Routes map[string]string
	// Tracker 是跨服务重建复用的账号路由与请求跟踪器，留空时自动创建独立实例
	Tracker *Tracker
}

// Tool 是本机 MCP 服务向官网暴露的工具摘要
type Tool struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
	ReadOnly    bool   `json:"read_only"`
}

// Approval 是一次在确认档挂起等待用户决定的写操作调用
type Approval struct {
	ID        string         `json:"id"`
	Tool      string         `json:"tool"`
	Summary   string         `json:"summary"`
	Arguments map[string]any `json:"arguments,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// Call 是一次本机工具调用的记录，供管理端界面与账本显示
type Call struct {
	ID         string    `json:"id"`
	Tool       string    `json:"tool"`
	Summary    string    `json:"summary"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	DurationMS int64     `json:"duration_ms"`
}

// CallDetail 是一次本机工具调用的完整记录，供协议适配器按官方工具块输出
type CallDetail struct {
	AccountID  string
	RequestID  string
	ID         string
	Tool       string
	Arguments  string
	Output     string
	IsError    bool
	Status     string
	Error      string
	StartedAt  time.Time
	DurationMS int64
}

type pendingApproval struct {
	info Approval
	ch   chan bool
}

// Tracker 维护跨服务重建保留的账号路由与在途请求调用记录，所有公开方法并发安全
type Tracker struct {
	mu         sync.Mutex
	routes     map[string]string
	activeReq  map[string]string
	reqAccount map[string]string
	reqCalled  map[string]bool
	reqCalls   map[string][]CallDetail
	calls      []Call
}

// NewTracker 创建独立的账号路由与请求跟踪器
func NewTracker() *Tracker {
	return &Tracker{
		routes:     make(map[string]string),
		activeReq:  make(map[string]string),
		reqAccount: make(map[string]string),
		reqCalled:  make(map[string]bool),
		reqCalls:   make(map[string][]CallDetail),
	}
}

// SetAccountRoute 为账号登记专属回调路径令牌，若该账号已有令牌则替换
func (t *Tracker) SetAccountRoute(token, accountID string) {
	if token == "" || accountID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for existing, owner := range t.routes {
		if owner == accountID && existing != token {
			delete(t.routes, existing)
		}
	}
	t.routes[token] = accountID
}

// RemoveAccountRoute 移除账号的专属回调路径与活跃请求映射
func (t *Tracker) RemoveAccountRoute(accountID string) {
	if accountID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for token, owner := range t.routes {
		if owner == accountID {
			delete(t.routes, token)
		}
	}
	if reqID, ok := t.activeReq[accountID]; ok {
		delete(t.activeReq, accountID)
		delete(t.reqAccount, reqID)
		delete(t.reqCalled, reqID)
		delete(t.reqCalls, reqID)
	}
}

// RoutesSnapshot 返回当前账号回调令牌映射的副本（token -> accountID）
func (t *Tracker) RoutesSnapshot() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]string, len(t.routes))
	for k, v := range t.routes {
		out[k] = v
	}
	return out
}

// MatchRoute 按常量时间比较匹配账号回调令牌并返回归属账号 ID
func (t *Tracker) MatchRoute(tokenSeg string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var matched string
	for token, accountID := range t.routes {
		if subtle.ConstantTimeCompare([]byte(tokenSeg), []byte(token)) == 1 {
			matched = accountID
		}
	}
	if matched == "" {
		return "", false
	}
	return matched, true
}

// BeginRequest 为指定账号开启一次独占的本机工具请求并返回请求标识
func (t *Tracker) BeginRequest(accountID string) string {
	if accountID == "" {
		return ""
	}
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	reqID := "lreq_" + hex.EncodeToString(raw[:])
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.activeReq[accountID]; ok {
		delete(t.reqAccount, prev)
		delete(t.reqCalled, prev)
		delete(t.reqCalls, prev)
	}
	t.activeReq[accountID] = reqID
	t.reqAccount[reqID] = accountID
	t.reqCalled[reqID] = false
	return reqID
}

// HasToolCalled 报告该本机工具请求期间是否已收到任意 tools/call 回调
func (t *Tracker) HasToolCalled(reqID string) bool {
	if reqID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reqCalled[reqID]
}

// FinishRequest 一次加锁返回该请求期间按账号路径严格归属的工具调用记录与是否收到过回调，并清理请求状态
func (t *Tracker) FinishRequest(reqID string) ([]CallDetail, bool) {
	if reqID == "" {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	called := t.reqCalled[reqID]
	calls := t.reqCalls[reqID]
	delete(t.reqCalls, reqID)
	delete(t.reqCalled, reqID)
	if accountID, ok := t.reqAccount[reqID]; ok {
		delete(t.reqAccount, reqID)
		if t.activeReq[accountID] == reqID {
			delete(t.activeReq, accountID)
		}
	}
	if len(calls) == 0 {
		return nil, called
	}
	return calls, called
}

// TakeRequestCalls 返回该请求期间按账号路径严格归属的全部工具调用并清理请求状态
func (t *Tracker) TakeRequestCalls(reqID string) []CallDetail {
	calls, _ := t.FinishRequest(reqID)
	return calls
}

func (t *Tracker) markToolCalled(accountID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	reqID := t.activeReq[accountID]
	if reqID != "" {
		t.reqCalled[reqID] = true
	}
	return reqID
}

func (t *Tracker) recordCall(detail CallDetail, summary string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, Call{
		ID: detail.ID, Tool: detail.Tool, Summary: summary,
		Status: detail.Status, Error: detail.Error, StartedAt: detail.StartedAt, DurationMS: detail.DurationMS,
	})
	if len(t.calls) > maxCallHistory {
		t.calls = append([]Call(nil), t.calls[len(t.calls)-maxCallHistory:]...)
	}
	if detail.RequestID == "" {
		return
	}
	if _, active := t.reqCalled[detail.RequestID]; active {
		t.reqCalls[detail.RequestID] = append(t.reqCalls[detail.RequestID], detail)
	}
}

// Calls 返回最近的工具调用记录副本，按开始时间从旧到新排列
func (t *Tracker) Calls() []Call {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := make([]Call, len(t.calls))
	copy(result, t.calls)
	return result
}

// Server 是暴露本机工具的 MCP 服务，所有公开方法并发安全
type Server struct {
	cfg     Config
	secret  string
	tracker *Tracker

	mu              sync.Mutex
	approvalTimeout time.Duration
	closed          bool
	pending         map[string]*pendingApproval
	order           []string
}

// New 创建暴露本机工具的 MCP 服务，未传入 Secret 时生成随机路径前缀，未传入 Tracker 时创建独立跟踪器
func New(cfg Config) *Server {
	cfg.Mode = normalizeMode(cfg.Mode)
	secret := strings.TrimSpace(cfg.Secret)
	if secret == "" {
		var raw [24]byte
		_, _ = rand.Read(raw[:])
		secret = hex.EncodeToString(raw[:])
	}
	tracker := cfg.Tracker
	if tracker == nil {
		tracker = NewTracker()
	}
	for token, accountID := range cfg.Routes {
		if token != "" && accountID != "" {
			tracker.SetAccountRoute(token, accountID)
		}
	}
	return &Server{
		cfg:             cfg,
		secret:          secret,
		tracker:         tracker,
		approvalTimeout: defaultApprovalTimeout,
		pending:         make(map[string]*pendingApproval),
	}
}

func normalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeConfirm:
		return ModeConfirm
	case ModeAuto:
		return ModeAuto
	default:
		return ModeReadOnly
	}
}

// Secret 返回本次服务的密钥路径前缀
func (s *Server) Secret() string {
	return s.secret
}

// SetAccountRoute 为账号登记专属回调路径令牌，若该账号已有令牌则替换
func (s *Server) SetAccountRoute(token, accountID string) {
	s.tracker.SetAccountRoute(token, accountID)
}

// RemoveAccountRoute 移除账号的专属回调路径与活跃请求映射
func (s *Server) RemoveAccountRoute(accountID string) {
	s.tracker.RemoveAccountRoute(accountID)
}

// RoutesSnapshot 返回当前账号回调令牌映射的副本（token -> accountID）
func (s *Server) RoutesSnapshot() map[string]string {
	return s.tracker.RoutesSnapshot()
}

// BeginRequest 为指定账号开启一次独占的本机工具请求并返回请求标识
func (s *Server) BeginRequest(accountID string) string {
	return s.tracker.BeginRequest(accountID)
}

// HasToolCalled 报告该本机工具请求期间是否已收到任意 tools/call 回调
func (s *Server) HasToolCalled(reqID string) bool {
	return s.tracker.HasToolCalled(reqID)
}

// FinishRequest 一次加锁返回该请求期间按账号路径严格归属的工具调用记录与是否收到过回调，并清理请求状态
func (s *Server) FinishRequest(reqID string) ([]CallDetail, bool) {
	return s.tracker.FinishRequest(reqID)
}

// TakeRequestCalls 返回该请求期间按账号路径严格归属的全部工具调用并清理请求状态
func (s *Server) TakeRequestCalls(reqID string) []CallDetail {
	return s.tracker.TakeRequestCalls(reqID)
}

// Handler 返回 Streamable HTTP 的 MCP 端点处理器，由调用方挂到 /<Secret> 下或直接作为根处理器使用；路径密钥不匹配或访问 /.well-known/* 返回 404
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// Tools 返回当前权限档与设置下可见的工具摘要列表
func (s *Server) Tools() []Tool {
	return s.visibleTools()
}

// Pending 返回当前等待用户批准的调用列表，按到达先后排序
func (s *Server) Pending() []Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]Approval, 0, len(s.order))
	for _, id := range s.order {
		if item, ok := s.pending[id]; ok {
			result = append(result, item.info)
		}
	}
	return result
}

// Resolve 批准或拒绝指定 ID 的待批准调用，不存在或已处理时返回 ErrApprovalNotFound
func (s *Server) Resolve(id string, allow bool) error {
	s.mu.Lock()
	item, ok := s.pending[id]
	if !ok {
		s.mu.Unlock()
		return ErrApprovalNotFound
	}
	delete(s.pending, id)
	s.removeOrderLocked(id)
	s.mu.Unlock()

	select {
	case item.ch <- allow:
	default:
	}
	return nil
}

// Calls 返回最近的工具调用记录副本，按开始时间从旧到新排列
func (s *Server) Calls() []Call {
	return s.tracker.Calls()
}

// Close 关闭服务并拒绝全部尚未处理的待批准调用
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	items := make([]*pendingApproval, 0, len(s.pending))
	for _, item := range s.pending {
		items = append(items, item)
	}
	clear(s.pending)
	s.order = nil
	s.mu.Unlock()

	for _, item := range items {
		select {
		case item.ch <- false:
		default:
		}
	}
	return nil
}

func (s *Server) removeOrderLocked(id string) {
	for i, existing := range s.order {
		if existing == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

// Tunnel 是将公网 HTTPS 流量经纯 Go SSH 反向隧道转发到本机端口的入口
type Tunnel struct {
	mu        sync.RWMutex
	url       string
	provider  string
	expiresAt time.Time
	cancel    context.CancelFunc
	done      chan struct{}
}

// OpenTunnel 建立到 localAddr 的公网 HTTPS 反向隧道，经 proxy（为空时直连）连接；到期前预建新隧道并切换，断开后自动重连
func OpenTunnel(ctx context.Context, localAddr, proxy string, onURL func(url string)) (*Tunnel, error) {
	return openTunnel(ctx, localAddr, proxy, onURL)
}

// URL 返回隧道当前的公网 HTTPS 地址，尚未就绪或已关闭时返回空字符串
func (t *Tunnel) URL() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.url
}

// Provider 返回当前隧道提供方名称
func (t *Tunnel) Provider() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.provider
}

// ExpiresAt 返回当前隧道的预期到期时间，零值表示提供方未声明固定寿命
func (t *Tunnel) ExpiresAt() time.Time {
	if t == nil {
		return time.Time{}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.expiresAt
}

// Close 断开反向隧道并停止后台重连
func (t *Tunnel) Close() error {
	if t == nil {
		return nil
	}
	if t.cancel != nil {
		t.cancel()
	}
	if t.done != nil {
		<-t.done
	}
	return nil
}
