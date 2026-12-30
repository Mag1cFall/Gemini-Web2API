package balancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

// SourceGuest 是访客会话的来源
const SourceGuest = "guest"

// 账号状态
const (
	StateInitializing = "initializing"
	StateReady        = "ready"
	StateCooldown     = "cooldown"
	StateAuthRequired = "auth_required"
	StateUnavailable  = "unavailable"
	StateDisabled     = "disabled"
)

// AccountInfo 是账号的来源与出口
type AccountInfo struct {
	// Source 为 chrome（Chrome Profile 导入，可续签）、cookie（Cookie Header 导入）或 guest（未登录的访客会话）
	Source string
	// Profile 为 Chrome 导入时的 Profile 目录名
	Profile string
	// Proxy 为账号实际使用的代理 URL
	Proxy string
	// ProxySource 为代理来源：fixed（账号固定代理）、direct（直连）、pool（代理池）或 system（系统代理）
	ProxySource string
	// Path 为认证状态文件路径
	Path string
}

type cooldown struct {
	until  time.Time
	setAt  time.Time
	gen    uint64
	reason string
	// cause 是触发冷却的上游错误
	cause string
	// exit 表示冷却由同一出口上其他账号或代理检测的人机验证拦截连带，prior 是被它覆盖的账号自身冷却
	exit  bool
	prior *cooldown
}

type accountEntry struct {
	Client      *gemini.Client
	AccountID   string
	Info        AccountInfo
	State       string
	LastError   string
	LastErrorAt time.Time
	// lastErrorBackground 表示 LastError 由后台轮换写入，轮换成功后清除，不覆盖生成失败错误
	lastErrorBackground bool
	LastUsed            time.Time
	ReadyAt             time.Time
	Cooldown            cooldown
	ModelCooldowns      map[string]cooldown
	// modelAvoidUntil 仅供新会话选号参考，不影响已有会话或写入持久冷却记录。
	modelAvoidUntil  map[string]time.Time
	ConsecutiveFails int
	// localBusy 记录该账号是否有在途的本机工具独占请求，跨 Client 替换保持有效
	localBusy bool
	// registered 是账号的登记序号
	registered int
	// usageFetchedAt 与 dispatches 记录自上次用量刷新以来的派发次数，用于 least-used 在刷新间隔内分散请求
	usageFetchedAt time.Time
	dispatches     int
}

// ModelCooldown 是单个模型的冷却
type ModelCooldown struct {
	Model  string    `json:"model"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

// AccountStatus 是账号的调度状态、层级、冷却与最近错误
type AccountStatus struct {
	AccountID        string            `json:"account_id"`
	State            string            `json:"state"`
	Enabled          bool              `json:"enabled"`
	Source           string            `json:"source,omitempty"`
	Profile          string            `json:"profile,omitempty"`
	Proxy            string            `json:"proxy,omitempty"`
	ProxySource      string            `json:"proxy_source,omitempty"`
	FixedProxy       string            `json:"fixed_proxy,omitempty"`
	Tier             string            `json:"tier,omitempty"`
	ContextWindow    int               `json:"context_window,omitempty"`
	Models           []string          `json:"models"`
	Pending          int               `json:"pending"`
	LastUsed         *time.Time        `json:"last_used,omitempty"`
	ReadyAt          *time.Time        `json:"ready_at,omitempty"`
	CooldownUntil    *time.Time        `json:"cooldown_until,omitempty"`
	CooldownReason   string            `json:"cooldown_reason,omitempty"`
	ModelCooldowns   []ModelCooldown   `json:"model_cooldowns,omitempty"`
	ConsecutiveFails int               `json:"consecutive_failures"`
	LastError        string            `json:"last_error,omitempty"`
	LastErrorAt      *time.Time        `json:"last_error_at,omitempty"`
	Usage            *gemini.UsageInfo `json:"usage,omitempty"`
}

// PoolStatus 汇总账号池状态
type PoolStatus struct {
	Total        int             `json:"total"`
	Available    int             `json:"available"`
	CoolingDown  int             `json:"cooling_down"`
	Initializing int             `json:"initializing"`
	AuthRequired int             `json:"auth_required"`
	Unavailable  int             `json:"unavailable"`
	Disabled     int             `json:"disabled"`
	Accounts     []AccountStatus `json:"accounts"`
	// Guest 是访客会话的状态，不计入账号数
	Guest *AccountStatus `json:"guest,omitempty"`
}

// Ready 报告是否有就绪的账号或访客会话可以接收请求
func (s PoolStatus) Ready() bool {
	return s.Available > 0 || s.Guest != nil && s.Guest.State == StateReady
}

// AccountUsageStatus 表示单个账号的官网用量
type AccountUsageStatus struct {
	AccountID string            `json:"account_id"`
	State     string            `json:"state"`
	Usage     *gemini.UsageInfo `json:"usage,omitempty"`
	Error     string            `json:"error,omitempty"`
}

// PoolUsageStatus 汇总账号池官网用量
type PoolUsageStatus struct {
	Accounts []AccountUsageStatus `json:"accounts"`
}

type sessionBinding struct {
	AccountID string
	ExpiresAt time.Time
}

// 调度策略
const (
	// RoundRobin 在账号间轮流分配
	RoundRobin = "round-robin"
	// FillFirst 优先使用排在前面且有空闲请求槽的账号
	FillFirst = "fill-first"
	// LeastUsed 优先使用官网用量比例最低的账号
	LeastUsed = "least-used"
)

// leastUsedBand 是 least-used 把用量差距视为同档的阈值
const leastUsedBand = 0.05

// leastUsedDispatchWeight 是两次官网用量刷新之间每次派发叠加的临时用量权重，避免刷新空窗期内请求集中到同一账号
const leastUsedDispatchWeight = 0.01

// AccountPool 在健康账号之间调度请求并维护账号状态、冷却与显式会话粘性
type AccountPool struct {
	strategy      string
	entries       []*accountEntry
	sessions      map[string]sessionBinding
	index         uint64
	cooldown      time.Duration
	cooldownGen   uint64
	sessionTTL    time.Duration
	lastSessionGC time.Time
	mu            sync.Mutex
	// transport 是账号遇到连接、TLS 或代理错误时调用的函数
	transport func()
	// onReady 是账号进入就绪状态后调用的函数
	onReady func(accountID string)
	// onDetach 是账号退出管理（删除或停用）前调用的函数
	onDetach func(accountID string, client *gemini.Client)
	// captcha 是账号被人机验证页拦截时调用的函数
	captcha func(accountID string, proxy string, pooled bool)
	// changed 在账号状态、冷却或请求槽变化时关闭并替换，唤醒等待账号的请求
	changed chan struct{}
	// queues 为按排队键分组、按到达顺序排列的等待请求唤醒通道
	queues map[string][]chan struct{}
	// restored 为上次运行保存、账号尚未就绪的冷却，账号就绪时恢复
	restored map[string][]Cooldown
	// saveCooldowns 为冷却变化后保存全部冷却的函数
	saveCooldowns func([]Cooldown)
	// persistMu 串行化从取冷却快照到保存完成的过程
	persistMu sync.Mutex
	// apiKeyAccounts 为各 API key 可用的账号 ID，未列出的 key 可用全部账号
	apiKeyAccounts map[string][]string
	// modelAccounts 为各模型可用的账号 ID，未列出的模型可用全部账号
	modelAccounts map[string][]string
	// order 为 fill-first 依次使用的账号 ID
	order []string
	// registered 是已登记的账号数，作为下一个账号的登记序号
	registered int
}

// Cooldown 是一个账号或其某个模型的冷却，Model 为空表示整个账号
type Cooldown struct {
	Account string
	Model   string
	Until   time.Time
	Reason  string
}

// NewAccountPool 创建账号池，轮询从随机位置开始
func NewAccountPool(cooldown time.Duration, sessionTTL time.Duration) *AccountPool {
	return &AccountPool{
		sessions:   make(map[string]sessionBinding),
		cooldown:   cooldown,
		sessionTTL: sessionTTL,
		index:      rand.Uint64(),
		changed:    make(chan struct{}),
		queues:     make(map[string][]chan struct{}),
		restored:   make(map[string][]Cooldown),
	}
}

// RestoreCooldowns 恢复上次运行保存的冷却，账号尚未就绪时在就绪时恢复
func (p *AccountPool) RestoreCooldowns(cooldowns []Cooldown) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, value := range cooldowns {
		if entry := p.entry(value.Account); entry != nil && entry.State == StateReady {
			p.restoreLocked(entry, value)
			continue
		}
		p.restored[value.Account] = append(p.restored[value.Account], value)
	}
}

// OnCooldownChange 登记冷却变化后保存全部冷却的函数
func (p *AccountPool) OnCooldownChange(save func([]Cooldown)) {
	p.mu.Lock()
	p.saveCooldowns = save
	p.mu.Unlock()
}

// Cooldowns 返回尚未结束的账号与模型冷却，含尚未就绪账号待恢复的冷却
func (p *AccountPool) Cooldowns() []Cooldown {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldownsLocked(time.Now())
}

func (p *AccountPool) cooldownsLocked(now time.Time) []Cooldown {
	var cooldowns []Cooldown
	for _, values := range p.restored {
		for _, value := range values {
			if now.Before(value.Until) {
				cooldowns = append(cooldowns, value)
			}
		}
	}
	for _, entry := range p.entries {
		if now.Before(entry.Cooldown.until) {
			cooldowns = append(cooldowns, Cooldown{Account: entry.AccountID, Until: entry.Cooldown.until, Reason: entry.Cooldown.reason})
		}
		for model, value := range entry.activeModelCooldowns(now) {
			cooldowns = append(cooldowns, Cooldown{Account: entry.AccountID, Model: model, Until: value.until, Reason: value.reason})
		}
	}
	return cooldowns
}

// persistCooldowns 在冷却变化后把全部冷却交给 OnCooldownChange 登记的函数
func (p *AccountPool) persistCooldowns() {
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	p.mu.Lock()
	save, cooldowns := p.saveCooldowns, p.cooldownsLocked(time.Now())
	p.mu.Unlock()
	if save != nil {
		save(cooldowns)
	}
}

// newCooldownLocked 统一标记本进程内每次真正写入的冷却。
func (p *AccountPool) newCooldownLocked(now, until time.Time, reason, cause string) cooldown {
	p.cooldownGen++
	return cooldown{until: until, setAt: now, gen: p.cooldownGen, reason: reason, cause: cause}
}

func (p *AccountPool) restoreLocked(entry *accountEntry, value Cooldown) {
	cd := p.newCooldownLocked(time.Now(), value.Until, value.Reason, "")
	if value.Model == "" {
		entry.Cooldown = cd
		return
	}
	if existing, ok := entry.modelCooldown(value.Model); !ok || value.Until.After(existing.until) {
		entry.setModelCooldown(value.Model, cd)
	}
}

// SetStrategy 修改无会话请求的调度策略
func (p *AccountPool) SetStrategy(strategy string) {
	p.mu.Lock()
	p.strategy = strategy
	p.mu.Unlock()
}

// SetTimings 修改失败冷却时长与显式会话存活时长
func (p *AccountPool) SetTimings(cooldown time.Duration, sessionTTL time.Duration) {
	p.mu.Lock()
	p.cooldown, p.sessionTTL = cooldown, sessionTTL
	p.mu.Unlock()
}

// Register 登记账号，disabled 为 true 时登记为停用，否则为初始化中
func (p *AccountPool) Register(accountID string, info AccountInfo, disabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := StateInitializing
	if disabled {
		state = StateDisabled
	}
	if entry := p.entry(accountID); entry != nil {
		entry.Info, entry.State = info, state
		return
	}
	p.entries = append(p.entries, &accountEntry{AccountID: accountID, Info: info, State: state, ModelCooldowns: make(map[string]cooldown), registered: p.registered})
	p.registered++
	p.sortLocked()
}

// Add 添加一个已经完成协议初始化的账号
func (p *AccountPool) Add(client *gemini.Client, accountID string) {
	p.Register(accountID, AccountInfo{}, false)
	p.SetClient(accountID, client)
	p.MarkReady(accountID)
}

// SetClient 设置账号的协议客户端
func (p *AccountPool) SetClient(accountID string, client *gemini.Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.entry(accountID); entry != nil {
		entry.Client = client
		client.SetReleaseHook(p.notify)
		p.notifyLocked()
	}
}

// MarkReady 把账号标为就绪并清除错误与冷却
func (p *AccountPool) MarkReady(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entry(accountID)
	if entry == nil || entry.State == StateDisabled {
		return
	}
	entry.State, entry.ReadyAt = StateReady, time.Now()
	entry.LastError, entry.LastErrorAt, entry.lastErrorBackground = "", time.Time{}, false
	entry.Cooldown, entry.ConsecutiveFails = cooldown{}, 0
	for _, value := range p.restored[accountID] {
		p.restoreLocked(entry, value)
	}
	delete(p.restored, accountID)
	p.notifyLocked()
	onReady := p.onReady
	if onReady != nil && !entry.guest() {
		go onReady(accountID)
	}
}

// OnReady 登记非访客账号就绪后异步调用的函数
func (p *AccountPool) OnReady(fn func(accountID string)) {
	p.mu.Lock()
	p.onReady = fn
	p.mu.Unlock()
}

// OnDetach 设置账号被删除或停用前调用的函数，便于清理账号关联的外部资源
func (p *AccountPool) OnDetach(fn func(accountID string, client *gemini.Client)) {
	p.mu.Lock()
	p.onDetach = fn
	p.mu.Unlock()
}

// MarkFailed 把账号标为不可用或待认证并记录原因，返回状态是否变化
func (p *AccountPool) MarkFailed(accountID string, err error) bool {
	cooled := false
	defer func() {
		if cooled {
			p.persistCooldowns()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entry(accountID)
	if entry == nil || entry.State == StateDisabled {
		return false
	}
	state := StateUnavailable
	if gemini.IsAuthenticationError(err) {
		state = StateAuthRequired
	}
	p.reportTransport(err)
	if errors.Is(err, gemini.ErrCaptcha) {
		if p.captcha != nil {
			cooled = p.coolExitLocked(entry.Info.Proxy, time.Now().Add(CaptchaCooldown), entry.AccountID)
		}
		p.reportCaptcha(entry)
	}
	changed := entry.State != state || entry.LastError != errorText(err)
	entry.State = state
	entry.LastError, entry.LastErrorAt, entry.lastErrorBackground = errorText(err), time.Now(), false
	p.notifyLocked()
	return changed
}

// RecordError 记录账号最近一次后台操作错误，不改变调度状态
func (p *AccountPool) RecordError(accountID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.entry(accountID); entry != nil && entry.State != StateDisabled {
		entry.LastError, entry.LastErrorAt, entry.lastErrorBackground = errorText(err), time.Now(), true
	}
	p.reportTransport(err)
}

// ClearBackgroundError 清除后台轮换写入的最近错误，保留生成失败写入的错误
func (p *AccountPool) ClearBackgroundError(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.entry(accountID); entry != nil && entry.State != StateDisabled && entry.lastErrorBackground {
		entry.LastError, entry.LastErrorAt, entry.lastErrorBackground = "", time.Time{}, false
		p.notifyLocked()
	}
}

// OnTransportError 设置账号遇到连接、TLS 或代理错误时调用的函数
func (p *AccountPool) OnTransportError(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transport = fn
}

// reportTransport 在 err 为连接、TLS 或代理错误时调用 OnTransportError 设置的函数，调用方持有 p.mu
func (p *AccountPool) reportTransport(err error) {
	if p.transport != nil && errors.Is(err, gemini.ErrTransport) {
		p.transport()
	}
}

// SetDisabled 停用或启用账号，启用后账号回到初始化中
func (p *AccountPool) SetDisabled(accountID string, disabled bool) {
	p.mu.Lock()
	entry := p.entry(accountID)
	if entry == nil {
		p.mu.Unlock()
		return
	}
	var detach func(string, *gemini.Client)
	var client *gemini.Client
	if disabled {
		entry.State = StateDisabled
		detach, client = p.onDetach, entry.Client
	} else if entry.State == StateDisabled {
		entry.State = StateInitializing
	}
	p.notifyLocked()
	p.mu.Unlock()
	if detach != nil {
		detach(accountID, client)
	}
}

// SetInfo 更新账号的来源、代理与认证文件信息，不改变账号状态
func (p *AccountPool) SetInfo(accountID string, info AccountInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.entry(accountID); entry != nil {
		entry.Info = info
	}
}

// Remove 删除账号并解除其会话绑定
func (p *AccountPool) Remove(accountID string) {
	p.mu.Lock()
	var detach func(string, *gemini.Client)
	var client *gemini.Client
	for index, entry := range p.entries {
		if entry.AccountID == accountID {
			detach, client = p.onDetach, entry.Client
			p.entries = append(p.entries[:index], p.entries[index+1:]...)
			break
		}
	}
	for key, binding := range p.sessions {
		if binding.AccountID == accountID {
			delete(p.sessions, key)
		}
	}
	p.notifyLocked()
	p.mu.Unlock()
	if detach != nil {
		detach(accountID, client)
	}
}

// Client 返回账号的协议客户端
func (p *AccountPool) Client(accountID string) *gemini.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry := p.entry(accountID); entry != nil {
		return entry.Client
	}
	return nil
}

// AcquireForModel 选择可调度该模型的账号并占用一个请求槽，返回客户端、账号与释放函数；同一排队键的请求按到达顺序排队，队首在任一账号空出、就绪或状态变化后重新选择，没有可调度账号时客户端为空
func (p *AccountPool) AcquireForModel(ctx context.Context, sessionKey string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), error) {
	client, accountID, release, _, err := p.AcquireForGeneration(ctx, sessionKey, modelID, excludedAccountIDs)
	return client, accountID, release, err
}

// AcquireForConversation uses the account recorded in the conversation snapshot,
// even when the routing cache lost its binding. Busy accounts wait in their own
// queue. When this account cannot be used, return nil without selecting another.
func (p *AccountPool) AcquireForConversation(ctx context.Context, accountID string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), error) {
	client, id, release, _, err := p.AcquireForConversationGeneration(ctx, accountID, modelID, excludedAccountIDs)
	return client, id, release, err
}

// LocalBusy 报告指定账号当前是否有在途的本机工具独占请求
func (p *AccountPool) LocalBusy(accountID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entry(accountID)
	return entry != nil && entry.localBusy
}

// AcquireForGeneration 同 AcquireForModel，但对 -local 本机工具模型额外在账号条目上独占本机工具名额并返回 localExclusive=true
func (p *AccountPool) AcquireForGeneration(ctx context.Context, sessionKey string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), bool, error) {
	return p.acquireForGeneration(ctx, sessionKey, "", modelID, excludedAccountIDs)
}

// AcquireForConversationGeneration 同 AcquireForConversation，但对 -local 本机工具模型额外在账号条目上独占本机工具名额并返回 localExclusive=true
func (p *AccountPool) AcquireForConversationGeneration(ctx context.Context, accountID string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), bool, error) {
	if accountID == "" {
		return nil, "", nil, false, nil
	}
	return p.acquireForGeneration(ctx, "", accountID, modelID, excludedAccountIDs)
}

func (p *AccountPool) acquireForGeneration(ctx context.Context, sessionKey string, requiredAccount string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), bool, error) {
	baseExclusions := excludedAccountIDs
	excludedAccountIDs = p.scopeExcluded(ctx, modelID, baseExclusions)
	key, wake := p.joinQueue(sessionKey, requiredAccount, modelID, excludedAccountIDs)
	defer p.leaveQueue(key, wake)
	accountID := requiredAccount
	for {
		if err := ctx.Err(); err != nil {
			return nil, accountID, nil, false, err
		}
		if p.queueHead(key, wake) {
			if requiredAccount != "" {
				// The account can be revoked or its routing permissions changed while queued.
				excludedAccountIDs = p.scopeExcluded(ctx, modelID, baseExclusions)
			}
			client, id, release, localExclusive, busy := p.tryAcquireForGeneration(sessionKey, requiredAccount, modelID, excludedAccountIDs)
			accountID = id
			if !busy {
				return client, accountID, release, localExclusive, nil
			}
		}
		var recovered <-chan time.Time
		if until := p.nextRecovery(modelID, excludedAccountIDs); !until.IsZero() {
			recovered = time.After(time.Until(until))
		}
		select {
		case <-ctx.Done():
			return nil, accountID, nil, false, ctx.Err()
		case <-wake:
		case <-recovered:
		}
	}
}

// tryAcquireForGeneration 在池锁内选择账号并原子占用请求槽与本机工具独占名额，防止 Client 替换丢独占与失败回滚自唤醒
func (p *AccountPool) tryAcquireForGeneration(sessionKey string, requiredAccount string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string, func(), bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	p.cleanupSessions(now)

	var entry *accountEntry
	if requiredAccount != "" {
		bound := p.entry(requiredAccount)
		_, excluded := excludedAccountIDs[requiredAccount]
		if bound == nil || excluded || !p.schedulable(bound, now, modelID) {
			return nil, requiredAccount, nil, false, false
		}
		entry = bound
	} else if sessionKey != "" {
		if binding, ok := p.sessions[sessionKey]; ok && now.Before(binding.ExpiresAt) {
			bound := p.entry(binding.AccountID)
			_, excluded := excludedAccountIDs[binding.AccountID]
			if bound == nil || excluded || !p.schedulable(bound, now, modelID) {
				return nil, binding.AccountID, nil, false, false
			}
			entry = bound
		}
	}
	if entry == nil {
		entry = p.nextAvailable(now, modelID, excludedAccountIDs)
		if entry == nil {
			return nil, "", nil, false, false
		}
	}

	client := entry.Client
	if client.HasCustomAppModel(modelID) {
		if entry.localBusy {
			return nil, entry.AccountID, nil, false, true
		}
		releaseReq, ok := client.TryAcquireRequest()
		if !ok {
			return nil, entry.AccountID, nil, false, true
		}
		entry.localBusy = true
		entry.LastUsed = now
		noteDispatch(entry)
		if sessionKey != "" {
			p.sessions[sessionKey] = sessionBinding{AccountID: entry.AccountID, ExpiresAt: now.Add(p.sessionTTL)}
		}
		accountID := entry.AccountID
		release := func() {
			p.mu.Lock()
			if cur := p.entry(accountID); cur != nil {
				cur.localBusy = false
			}
			p.mu.Unlock()
			// 解锁后再释放请求槽并触发 notifyRelease，避免持池锁调用回调且保证唤醒时 localBusy 已清零
			releaseReq()
		}
		return client, accountID, release, true, false
	}

	releaseReq, ok := client.TryAcquireRequest()
	if !ok {
		return nil, entry.AccountID, nil, false, true
	}
	entry.LastUsed = now
	noteDispatch(entry)
	if sessionKey != "" {
		p.sessions[sessionKey] = sessionBinding{AccountID: entry.AccountID, ExpiresAt: now.Add(p.sessionTTL)}
	}
	return client, entry.AccountID, releaseReq, false, false
}

// nextRecovery 返回未排除、支持该模型的就绪账号中最早结束冷却的时间，没有冷却中的账号时为零值
func (p *AccountPool) nextRecovery(modelID string, excludedAccountIDs map[string]struct{}) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var earliest time.Time
	for _, entry := range p.entries {
		if _, skip := excludedAccountIDs[entry.AccountID]; skip || entry.Client == nil || entry.State != StateReady || !entry.supportsModel(modelID) {
			continue
		}
		if until := p.blockedUntil(entry, now, modelID); !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return earliest
}

// joinQueue 把请求排到排队键的队尾，返回排队键与唤醒通道；排队键为模型、会话绑定的账号与排除的账号
func (p *AccountPool) joinQueue(sessionKey string, requiredAccount string, modelID string, excludedAccountIDs map[string]struct{}) (string, chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bound := requiredAccount
	if binding, ok := p.sessions[sessionKey]; bound == "" && ok && sessionKey != "" && time.Now().Before(binding.ExpiresAt) {
		bound = binding.AccountID
	}
	key := modelID + "\x00" + bound + "\x00" + strings.Join(slices.Sorted(maps.Keys(excludedAccountIDs)), ",")
	wake := make(chan struct{}, 1)
	p.queues[key] = append(p.queues[key], wake)
	return key, wake
}

// leaveQueue 移除排队请求，它位于队首时唤醒下一个请求
func (p *AccountPool) leaveQueue(key string, wake chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	waiters := p.queues[key]
	index := slices.Index(waiters, wake)
	waiters = slices.Delete(waiters, index, index+1)
	if len(waiters) == 0 {
		delete(p.queues, key)
		return
	}
	p.queues[key] = waiters
	if index == 0 {
		signal(waiters[0])
	}
}

// queueHead 报告排队请求是否位于队首
func (p *AccountPool) queueHead(key string, wake chan struct{}) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queues[key][0] == wake
}

// signal 不阻塞地唤醒排队请求
func signal(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// notify 唤醒等待账号的请求
func (p *AccountPool) notify() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notifyLocked()
}

// notifyLocked 唤醒等待账号变化的调用方与每个排队键的队首，调用方持有 p.mu
func (p *AccountPool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
	for wake := range p.queueHeadsLocked() {
		signal(wake)
	}
}

// queueHeadsLocked 先遍历有原账号的队列；各队列仍只唤醒队首。
func (p *AccountPool) queueHeadsLocked() iter.Seq[chan struct{}] {
	return func(yield func(chan struct{}) bool) {
		for _, pinned := range [...]bool{true, false} {
			for key, waiters := range p.queues {
				_, tail, _ := strings.Cut(key, "\x00")
				bound, _, _ := strings.Cut(tail, "\x00")
				if (bound != "") == pinned && !yield(waiters[0]) {
					return
				}
			}
		}
	}
}

// NextForModelExcluding 选择会话绑定的账号或未排除的同能力账号，会话绑定的账号被排除或不可调度时客户端为空并返回该账号
func (p *AccountPool) NextForModelExcluding(sessionKey string, modelID string, excludedAccountIDs map[string]struct{}) (*gemini.Client, string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	p.cleanupSessions(now)

	if sessionKey != "" {
		if binding, ok := p.sessions[sessionKey]; ok && now.Before(binding.ExpiresAt) {
			entry := p.entry(binding.AccountID)
			_, excluded := excludedAccountIDs[binding.AccountID]
			if entry != nil && !excluded && p.schedulable(entry, now, modelID) {
				entry.LastUsed = now
				noteDispatch(entry)
				p.sessions[sessionKey] = sessionBinding{AccountID: entry.AccountID, ExpiresAt: now.Add(p.sessionTTL)}
				return entry.Client, entry.AccountID
			}
			return nil, binding.AccountID
		}
	}

	entry := p.nextAvailable(now, modelID, excludedAccountIDs)
	if entry == nil {
		return nil, ""
	}

	entry.LastUsed = now
	noteDispatch(entry)
	if sessionKey != "" {
		p.sessions[sessionKey] = sessionBinding{AccountID: entry.AccountID, ExpiresAt: now.Add(p.sessionTTL)}
	}
	return entry.Client, entry.AccountID
}

// RetryAfter 返回请求 API key 与目标模型可用账号中该模型最早结束冷却的时间，有未冷却的登录账号或没有冷却中的账号时为零值
func (p *AccountPool) RetryAfter(ctx context.Context, modelID string) time.Time {
	excluded := p.scopeExcluded(ctx, modelID, nil)
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var earliest time.Time
	for _, entry := range p.entries {
		if _, skip := excluded[entry.AccountID]; skip || entry.Client == nil || entry.State != StateReady || !entry.supportsModel(modelID) {
			continue
		}
		until := p.blockedUntil(entry, now, modelID)
		if until.IsZero() {
			if entry.guest() {
				continue
			}
			return time.Time{}
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}

// CooldownDuration 返回账号池当前配置的默认冷却时长
func (p *AccountPool) CooldownDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldown
}

// ReportSuccess 清除账号与该模型的失败状态
func (p *AccountPool) ReportSuccess(accountID string, modelID string) {
	p.ReportSuccessAt(accountID, modelID, time.Now())
}

// ReportSuccessAt 仅清除该次尝试启动时已存在的冷却。
func (p *AccountPool) ReportSuccessAt(accountID string, modelID string, startedAt time.Time) {
	cleared := false
	defer func() {
		if cleared {
			p.persistCooldowns()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()

	if entry := p.entry(accountID); entry != nil && entry.State != StateDisabled {
		newer := startedAt.Before(entry.Cooldown.setAt)
		if !newer && !entry.Cooldown.until.IsZero() {
			entry.Cooldown = cooldown{}
			cleared = true
		}
		key := entry.cooldownModelKey(modelID)
		for model, cd := range entry.ModelCooldowns {
			if startedAt.Before(cd.setAt) {
				newer = true
			} else if modelID != "" && (model == key || entry.cooldownModelKey(model) == key) {
				delete(entry.ModelCooldowns, model)
				cleared = true
			}
		}
		if !newer {
			entry.ConsecutiveFails = 0
		}
		if cleared {
			p.notifyLocked()
		}
	}
}

// ReportFailure 按错误类型把账号或该模型移入冷却，会话失效时把账号标为待认证，网络层失败只记录错误
func (p *AccountPool) ReportFailure(accountID string, modelID string, err error) {
	p.ReportFailureContext(context.Background(), accountID, modelID, err)
}

// ReportFailureContext 同 ReportFailure，ctx 带请求跟踪时把冷却与失败原因并入该请求卡片的时间线而不单独输出日志行
func (p *AccountPool) ReportFailureContext(ctx context.Context, accountID string, modelID string, err error) {
	cooled := false
	defer func() {
		if cooled {
			p.persistCooldowns()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.notifyLocked()

	entry := p.entry(accountID)
	if entry == nil || entry.State == StateDisabled {
		return
	}
	warn := func(message string, fields ...any) {
		if trace := logging.FromContext(ctx); trace != nil {
			trace.Progress("WARN", accountID, message, fields...)
			return
		}
		logging.Warn(accountID, message, fields...)
	}
	now := time.Now()
	entry.LastError, entry.LastErrorAt, entry.lastErrorBackground = errorText(err), now, false
	if gemini.IsHighDemandModelMismatch(err) {
		if entry.modelAvoidUntil == nil {
			entry.modelAvoidUntil = make(map[string]time.Time)
		}
		for model, until := range entry.modelAvoidUntil {
			if !now.Before(until) {
				delete(entry.modelAvoidUntil, model)
			}
		}
		entry.modelAvoidUntil[modelID] = now.Add(5 * time.Second)
		warn("上游高峰分流，仅短暂降低新会话选号优先级", "模型", modelID)
		return
	}
	if errors.Is(err, gemini.ErrTransport) {
		warn("网络错误，账号不冷却", "原因", err)
		p.reportTransport(err)
		return
	}
	if gemini.TransientError(err) {
		warn("上游临时失败，账号不冷却", "原因", err)
		return
	}
	if gemini.IsAuthenticationError(err) {
		entry.ConsecutiveFails++
		entry.State = StateAuthRequired
		warn("账号需重新登录", "原因", err)
		return
	}
	modelScope, reason := failureScope(err)
	if modelScope && modelID != "" {
		modelID = entry.cooldownModelKey(modelID)
	}
	if errors.Is(err, gemini.ErrImageQuota) && modelID != gemini.ImageModelID && modelID != gemini.GIFModelID {
		modelID = gemini.ImageModelID
	}
	existing := entry.Cooldown
	if modelScope && modelID != "" {
		existing, _ = entry.modelCooldown(modelID)
	}
	cooling := now.Before(existing.until)
	if !cooling {
		entry.ConsecutiveFails++
	}
	fails := max(entry.ConsecutiveFails, 1)
	until := now.Add(p.cooldown)
	switch reason {
	case "rate_limited":
		until = now.Add(rateLimitBackoff(min(p.cooldown, rateLimitCooldown), fails))
	case "ip_restricted":
		until = now.Add(ipRestrictedBackoff(p.cooldown, fails))
	case "captcha":
		until = now.Add(CaptchaCooldown)
	}
	if reset := usageReset(entry.Client, err); !reset.IsZero() {
		until = reset
	}
	until = until.Round(0)
	if cooling && !until.After(existing.until) {
		return
	}
	value := p.newCooldownLocked(now, until, reason, entry.LastError)
	cooled = true
	if modelScope && modelID != "" {
		key := entry.setModelCooldown(modelID, value)
		warn("模型冷却", "模型", key, "至", until, "原因", reasonTexts[reason])
		return
	}
	entry.Cooldown = value
	warn("账号冷却", "至", until, "原因", reasonTexts[reason])
	if reason == "captcha" {
		if p.captcha != nil {
			p.coolExitLocked(entry.Info.Proxy, until, entry.AccountID)
		}
		p.reportCaptcha(entry)
	}
}

// reasonTexts 是冷却原因代码在日志与账号不可用原因中的说明，与管理端的原因文案一致
var reasonTexts = map[string]string{
	"usage_limit":    "用量上限",
	"rate_limited":   "频率限制",
	"ip_restricted":  "出口 IP 受限",
	"captcha":        "人机验证",
	"model_mismatch": "模型降级",
	"upstream_error": "上游错误",
}

// CaptchaCooldown 是出口被人机验证页拦截后停用该出口的时长
const CaptchaCooldown = 2 * time.Hour

// OnCaptcha 设置账号被人机验证页拦截时调用的函数，参数为账号 ID、出口代理（直连为空）与出口是否来自代理池
func (p *AccountPool) OnCaptcha(fn func(accountID string, proxy string, pooled bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.captcha = fn
}

// reportCaptcha 在后台调用 OnCaptcha 设置的函数，调用方持有 p.mu
func (p *AccountPool) reportCaptcha(entry *accountEntry) {
	if p.captcha != nil {
		go p.captcha(entry.AccountID, entry.Info.Proxy, entry.Info.ProxySource == "pool")
	}
}

// CoolExit 让经同一出口的账号与访客会话冷却到 until，原因为人机验证拦截，proxy 为出口代理 URL，直连为空，accountID 为被拦截的账号，代理检测发现时为空
func (p *AccountPool) CoolExit(proxy string, until time.Time, accountID string) {
	p.mu.Lock()
	cooled := p.coolExitLocked(proxy, until, accountID)
	p.notifyLocked()
	p.mu.Unlock()
	if cooled {
		p.persistCooldowns()
	}
}

// ReleaseExit 解除经 proxy 出口的账号与访客会话（accountID 除外）由出口连带的人机验证冷却，恢复被覆盖且未到期的账号自身冷却
func (p *AccountPool) ReleaseExit(proxy string, accountID string) {
	p.mu.Lock()
	released := false
	now := time.Now()
	for _, entry := range p.entries {
		if entry.Info.Proxy == proxy && entry.AccountID != accountID && entry.Cooldown.exit {
			prior := entry.Cooldown.prior
			entry.Cooldown = cooldown{}
			if prior != nil && now.Before(prior.until) {
				entry.Cooldown = *prior
			}
			released = true
		}
	}
	p.notifyLocked()
	p.mu.Unlock()
	if released {
		p.persistCooldowns()
	}
}

// coolExitLocked 让经 proxy 出口的账号与访客会话冷却到 until，已处于同一人机验证冷却窗口时不重复写入；accountID 之外的账号记为出口连带冷却并保留被覆盖的自身冷却，调用方持有 p.mu
func (p *AccountPool) coolExitLocked(proxy string, until time.Time, accountID string) bool {
	cooled := false
	now := time.Now()
	until = until.Round(0)
	for _, entry := range p.entries {
		if entry.Info.Proxy != proxy || !until.After(entry.Cooldown.until) {
			continue
		}
		if entry.Cooldown.reason == "captcha" && until.Sub(entry.Cooldown.until) < time.Minute {
			continue
		}
		next := p.newCooldownLocked(now, until, "captcha", "")
		next.exit = entry.AccountID != accountID
		if next.exit && now.Before(entry.Cooldown.until) {
			prior := entry.Cooldown
			if prior.exit {
				prior = cooldown{}
				if entry.Cooldown.prior != nil {
					prior = *entry.Cooldown.prior
				}
			}
			if now.Before(prior.until) {
				next.prior = &prior
			}
		}
		entry.Cooldown = next
		cooled = true
		logging.Warn(entry.AccountID, "账号冷却", "至", until, "原因", reasonTexts["captcha"])
	}
	return cooled
}

// CaptchaCooldownUntil 返回账号因人机验证拦截冷却的截止时间，未处于人机验证冷却时为零值
func (p *AccountPool) CaptchaCooldownUntil(accountID string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entry(accountID)
	if entry == nil || entry.Cooldown.reason != "captcha" || !time.Now().Before(entry.Cooldown.until) {
		return time.Time{}
	}
	return entry.Cooldown.until
}

// rateLimitCooldown 是上游频率限制的首次冷却时长
const rateLimitCooldown = time.Minute

// rateLimitMaxCooldown 是连续频率限制的冷却时长上限
const rateLimitMaxCooldown = 10 * time.Minute

// rateLimitBackoff 返回账号连续第 fails 次失败时的冷却时长，从 base 起逐次翻倍
func rateLimitBackoff(base time.Duration, fails int) time.Duration {
	return min(base<<min(fails-1, 4), rateLimitMaxCooldown)
}

// ipRestrictedSteps 是出口 IP 连续暂时受限时第二次起的冷却时长
var ipRestrictedSteps = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// ipRestrictedBackoff 返回出口 IP 连续第 fails 次暂时受限时的冷却时长：首次为 base，之后依次为 5、15、30、60 分钟，每次不短于 base
func ipRestrictedBackoff(base time.Duration, fails int) time.Duration {
	if fails <= 1 {
		return base
	}
	return max(base, ipRestrictedSteps[min(fails-2, len(ipRestrictedSteps)-1)])
}

// failureScope 返回错误是否只影响当前模型与冷却原因 code
func failureScope(err error) (bool, string) {
	var protocolErr *gemini.ProtocolError
	if errors.As(err, &protocolErr) {
		switch protocolErr.Code {
		case 1033:
			return false, "upstream_error"
		case 1037:
			return true, "usage_limit"
		case 1061:
			return true, "upstream_error"
		case 1095:
			return false, "rate_limited"
		case 1060:
			return false, "ip_restricted"
		}
	}
	switch {
	case errors.Is(err, gemini.ErrCaptcha):
		return false, "captcha"
	case errors.Is(err, gemini.ErrModelMismatch):
		return true, "model_mismatch"
	case errors.Is(err, gemini.ErrVideoQuota), errors.Is(err, gemini.ErrImageQuota):
		return true, "usage_limit"
	case errors.As(err, &protocolErr) && protocolErr.HTTPStatus == 429:
		return true, "rate_limited"
	}
	return false, "upstream_error"
}

// usageReset 返回用量上限与模型降级对应的冷却截止时刻：视频与生图额度错误、带重置时刻的模型降级提示优先使用回答给出的重置时刻，其余用量上限与模型降级取官网已用满窗口的重置时刻
func usageReset(client *gemini.Client, err error) time.Time {
	if gemini.IsHighDemandModelMismatch(err) {
		return time.Time{}
	}
	if reset := gemini.VideoQuotaReset(err); reset.After(time.Now()) {
		return reset
	}
	if reset := gemini.ImageQuotaReset(err); reset.After(time.Now()) {
		return reset
	}
	if reset := gemini.ModelMismatchReset(err); reset.After(time.Now()) {
		return reset
	}
	var protocolErr *gemini.ProtocolError
	limited := errors.As(err, &protocolErr) && protocolErr.Code == 1037 || errors.Is(err, gemini.ErrModelMismatch)
	if !limited {
		return time.Time{}
	}
	return usageExhausted(client, time.Now())
}

// BindSession 将成功响应标识绑定到产生它的账号
func (p *AccountPool) BindSession(sessionKey string, accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if sessionKey == "" {
		return
	}
	now := time.Now()
	if entry := p.entry(accountID); entry == nil || entry.Client == nil {
		return
	}
	p.sessions[sessionKey] = sessionBinding{AccountID: accountID, ExpiresAt: now.Add(p.sessionTTL)}
}

// ClearSession 结束显式会话的账号粘性
func (p *AccountPool) ClearSession(sessionKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, sessionKey)
}

// ClearSessionIfBound does not remove a newer binding made by another request.
func (p *AccountPool) ClearSessionIfBound(sessionKey, accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if binding, ok := p.sessions[sessionKey]; ok && binding.AccountID == accountID {
		delete(p.sessions, sessionKey)
	}
}

// Size 返回当前可接收请求的账号与访客会话数量
func (p *AccountPool) Size() int {
	status := p.Status()
	if status.Guest != nil && status.Guest.State == StateReady {
		return status.Available + 1
	}
	return status.Available
}

// CatalogAccount 是一个已就绪或已读取模型目录的账号，Ready 表示已就绪
type CatalogAccount struct {
	ID     string
	Client *gemini.Client
	Ready  bool
	// Guest 表示访客会话，只在没有可用账号时处理请求
	Guest bool
}

// CatalogAccounts 返回已就绪或已读取模型目录的账号，用于汇总模型目录
func (p *AccountPool) CatalogAccounts() []CatalogAccount {
	p.mu.Lock()
	defer p.mu.Unlock()

	accounts := make([]CatalogAccount, 0, len(p.entries))
	for _, entry := range p.entries {
		if entry.Client == nil || entry.State != StateReady && len(entry.Client.Models()) == 0 {
			continue
		}
		accounts = append(accounts, CatalogAccount{ID: entry.AccountID, Client: entry.Client, Ready: entry.State == StateReady, Guest: entry.guest()})
	}
	return accounts
}

// OtherAccounts 返回除 accountID 以外全部账号与访客会话的 ID，用于只在该账号上选号
func (p *AccountPool) OtherAccounts(accountID string) map[string]struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	others := make(map[string]struct{}, len(p.entries))
	for _, entry := range p.entries {
		if entry.AccountID != accountID {
			others[entry.AccountID] = struct{}{}
		}
	}
	return others
}

// CatalogAccountsFor 返回请求 API key 与指定账号可用范围内已就绪或已读取模型目录的账号
func (p *AccountPool) CatalogAccountsFor(ctx context.Context) []CatalogAccount {
	excluded := p.scopeExcluded(ctx, "", nil)
	return slices.DeleteFunc(p.CatalogAccounts(), func(account CatalogAccount) bool {
		_, out := excluded[account.ID]
		return out
	})
}

// ModelAccounts 返回每个模型当前可调度的账号数，模型绑定了账号时只计绑定的账号
func (p *AccountPool) ModelAccounts() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	counts := make(map[string]int)
	for _, entry := range p.entries {
		if entry.Client == nil || entry.State != StateReady {
			continue
		}
		for _, model := range entry.Client.Models() {
			if scope, bound := p.modelBinding(model.ID); bound && !slices.Contains(scope, entry.AccountID) {
				continue
			}
			if p.blockedUntil(entry, now, model.ID).IsZero() {
				counts[model.ID]++
			}
		}
	}
	return counts
}

// ModelAvailability 是目标模型在账号池中的调度情况
type ModelAvailability struct {
	// Scoped 表示在请求 API key 与目标模型绑定范围内的账号数
	Scoped int
	// Catalog 表示至少一个账号已就绪或已读取模型目录
	Catalog bool
	// Known 表示至少一个账号的模型目录含该模型
	Known bool
	// Ready 表示有可调度该模型的账号
	Ready bool
	// Reasons 为不可调度时支持该模型的各账号的原因
	Reasons []string
	// Causes 为不可调度时支持该模型的账号的公开原因，英文，不含账号 ID，去重
	Causes []string
	// Pending 为尚未读取模型目录、不需要重新登录的未停用账号的状态
	Pending []string
	// PendingStates 为 Pending 各账号的状态，与 Pending 一一对应
	PendingStates []string
}

// ModelAvailability 按请求 API key 与目标模型可用账号的模型目录返回该模型的调度情况
func (p *AccountPool) ModelAvailability(ctx context.Context, modelID string) ModelAvailability {
	excluded := p.scopeExcluded(ctx, modelID, nil)
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	var availability ModelAvailability
	for _, entry := range p.entries {
		if _, skip := excluded[entry.AccountID]; skip {
			continue
		}
		availability.Scoped++
		if entry.Client == nil || entry.State != StateReady && len(entry.Client.Models()) == 0 {
			if entry.State != StateDisabled && entry.State != StateAuthRequired {
				availability.Pending = append(availability.Pending, p.unavailableReason(entry, now, modelID))
				availability.PendingStates = append(availability.PendingStates, entry.State)
			}
			continue
		}
		availability.Catalog = true
		if !entry.supportsModel(modelID) {
			continue
		}
		availability.Known = true
		if p.schedulable(entry, now, modelID) {
			availability.Ready = true
			continue
		}
		availability.Reasons = append(availability.Reasons, p.unavailableReason(entry, now, modelID))
		if cause := p.publicReason(entry, now, modelID); !slices.Contains(availability.Causes, cause) {
			availability.Causes = append(availability.Causes, cause)
		}
	}
	if availability.Ready {
		availability.Reasons, availability.Causes = nil, nil
	}
	return availability
}

// publicReasonTexts 是冷却原因代码在公开错误中的英文说明
var publicReasonTexts = map[string]string{
	"usage_limit":    "usage limit reached",
	"rate_limited":   "rate limited",
	"ip_restricted":  "egress IP restricted",
	"captcha":        "captcha challenge",
	"model_mismatch": "model downgraded",
	"upstream_error": "upstream error",
}

// publicStateTexts 是账号状态在公开错误中的英文说明
var publicStateTexts = map[string]string{
	StateInitializing: "initializing",
	StateCooldown:     "cooling down",
	StateAuthRequired: "needs sign-in",
	StateUnavailable:  "unavailable",
	StateDisabled:     "disabled",
}

// publicReason 返回账号不能调度该模型的公开原因：冷却原因的英文说明加上游原因原文，或账号状态的英文说明；不含账号 ID 与时刻，调用方持有 p.mu
func (p *AccountPool) publicReason(e *accountEntry, now time.Time, modelID string) string {
	if until := p.blockedUntil(e, now, modelID); e.State == StateReady && !until.IsZero() {
		value := e.Cooldown
		if model, ok := e.modelCooldown(modelID); ok && !model.until.Before(value.until) {
			value = model
		}
		if until.After(value.until) {
			value = cooldown{until: until, reason: "usage_limit"}
		}
		reason := cmp.Or(publicReasonTexts[value.reason], "cooling down")
		if value.cause != "" {
			reason += ": " + value.cause
		}
		return reason
	}
	return cmp.Or(publicStateTexts[e.State], e.State)
}

// AccountReason 返回账号不能调度该模型的原因：不在请求 API key 或该模型的绑定账号中、冷却截止时间或账号状态
func (p *AccountPool) AccountReason(ctx context.Context, accountID string, modelID string) string {
	key, _ := ctx.Value(apiKeyContextKey{}).(string)
	p.mu.Lock()
	defer p.mu.Unlock()
	if scope, bound := p.apiKeyAccounts[key]; key != "" && bound && !slices.Contains(scope, accountID) {
		return accountID + " 不在当前 API key 的绑定账号中"
	}
	if scope, bound := p.modelBinding(modelID); bound && !slices.Contains(scope, accountID) {
		return accountID + " 不在模型 " + modelID + " 的绑定账号中"
	}
	if entry := p.entry(accountID); entry != nil {
		return p.unavailableReason(entry, time.Now(), modelID)
	}
	return accountID + " 已移除"
}

// PublicAccountReason 返回账号不能调度该模型的公开原因：不在请求 API key 或该模型的绑定账号中、冷却原因或账号状态，英文，不含账号 ID 与时刻
func (p *AccountPool) PublicAccountReason(ctx context.Context, accountID string, modelID string) string {
	key, _ := ctx.Value(apiKeyContextKey{}).(string)
	p.mu.Lock()
	defer p.mu.Unlock()
	if scope, bound := p.apiKeyAccounts[key]; key != "" && bound && !slices.Contains(scope, accountID) {
		return "not one of the accounts bound to this API key"
	}
	if scope, bound := p.modelBinding(modelID); bound && !slices.Contains(scope, accountID) {
		return "not one of the accounts bound to model " + modelID
	}
	if entry := p.entry(accountID); entry != nil {
		return p.publicReason(entry, time.Now(), modelID)
	}
	return "removed"
}

// unavailableReason 返回账号不能调度该模型的原因，调用方持有 p.mu
func (p *AccountPool) unavailableReason(e *accountEntry, now time.Time, modelID string) string {
	if until := p.blockedUntil(e, now, modelID); e.State == StateReady && !until.IsZero() {
		value := e.Cooldown
		if model, ok := e.modelCooldown(modelID); ok && !model.until.Before(value.until) {
			value = model
		}
		if until.After(value.until) {
			value = cooldown{until: until, reason: "usage_limit"}
		}
		reason := fmt.Sprintf("%s 冷却至 %s（%s", e.AccountID, until.Local().Format(time.TimeOnly), reasonTexts[value.reason])
		if value.cause != "" {
			reason += "：" + value.cause
		}
		return reason + "）"
	}
	return e.AccountID + " " + string(e.State)
}

// Changed 返回账号状态下一次变化或请求槽释放时关闭的通道
func (p *AccountPool) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

// Status 返回账号池状态快照
func (p *AccountPool) Status() PoolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	status := PoolStatus{Accounts: make([]AccountStatus, 0, len(p.entries))}
	for _, entry := range p.entries {
		account := entry.status(now)
		if entry.guest() {
			status.Guest = &account
			continue
		}
		status.Total++
		switch account.State {
		case StateReady:
			status.Available++
		case StateCooldown:
			status.CoolingDown++
		case StateInitializing:
			status.Initializing++
		case StateAuthRequired:
			status.AuthRequired++
		case StateDisabled:
			status.Disabled++
		default:
			status.Unavailable++
		}
		status.Accounts = append(status.Accounts, account)
	}
	return status
}

// Usage 返回各账号最近读取的官网用量，refresh 为 true 时并发重新读取
func (p *AccountPool) Usage(ctx context.Context, refresh bool) PoolUsageStatus {
	p.mu.Lock()
	now := time.Now()
	accounts := make([]AccountUsageStatus, 0, len(p.entries))
	clients := make([]*gemini.Client, 0, len(p.entries))
	for _, entry := range p.entries {
		if entry.guest() {
			continue
		}
		account := AccountUsageStatus{AccountID: entry.AccountID, State: entry.status(now).State}
		var client *gemini.Client
		if entry.Client != nil && entry.State != StateDisabled {
			client = entry.Client
			account.Usage = entry.Client.CachedUsage()
		}
		accounts, clients = append(accounts, account), append(clients, client)
	}
	p.mu.Unlock()
	if !refresh {
		return PoolUsageStatus{Accounts: accounts}
	}

	var wait sync.WaitGroup
	for index, client := range clients {
		if client == nil {
			continue
		}
		wait.Add(1)
		go func(index int, client *gemini.Client) {
			defer wait.Done()
			usage, err := client.FetchUsage(ctx)
			if err != nil {
				if errors.Is(err, gemini.ErrUsageUnavailable) {
					accounts[index].Usage = nil
					return
				}
				accounts[index].Error = logging.SanitizeError(err.Error())
				return
			}
			accounts[index].Usage = &usage
		}(index, client)
	}
	wait.Wait()
	return PoolUsageStatus{Accounts: accounts}
}

func (e *accountEntry) status(now time.Time) AccountStatus {
	status := AccountStatus{
		AccountID: e.AccountID, State: e.State, Enabled: e.State != StateDisabled, Source: e.Info.Source, Profile: e.Info.Profile,
		Proxy: proxypool.Redact(e.Info.Proxy), ProxySource: e.Info.ProxySource, Models: []string{}, ConsecutiveFails: e.ConsecutiveFails, LastError: e.LastError,
		LastUsed: timePointer(e.LastUsed), ReadyAt: timePointer(e.ReadyAt), LastErrorAt: timePointer(e.LastErrorAt),
	}
	switch e.Info.ProxySource {
	case "fixed":
		status.FixedProxy = e.Info.Proxy
	case "direct":
		status.FixedProxy = proxypool.Direct
	}
	if e.State == StateReady && now.Before(e.Cooldown.until) {
		status.State = StateCooldown
		status.CooldownUntil, status.CooldownReason = timePointer(e.Cooldown.until), e.Cooldown.reason
	}
	for model, value := range e.activeModelCooldowns(now) {
		status.ModelCooldowns = append(status.ModelCooldowns, ModelCooldown{Model: model, Until: value.until, Reason: value.reason})
	}
	sort.Slice(status.ModelCooldowns, func(i, j int) bool { return status.ModelCooldowns[i].Model < status.ModelCooldowns[j].Model })
	if e.Client != nil {
		status.Pending = e.Client.Pending()
		if e.State != StateInitializing && e.State != StateDisabled {
			for _, model := range e.Client.Models() {
				status.Models = append(status.Models, model.ID)
			}
			status.ContextWindow = e.Client.ContextWindow()
		}
		status.Tier = e.Client.Tier()
		if usage := e.Client.CachedUsage(); usage != nil {
			status.Tier, status.Usage = usage.Tier, usage
		}
	}
	return status
}

// schedulable 报告账号此刻能否接收目标模型的请求
func (p *AccountPool) schedulable(e *accountEntry, now time.Time, modelID string) bool {
	return e.Client != nil && e.State == StateReady && p.blockedUntil(e, now, modelID).IsZero() && e.supportsModel(modelID)
}

// blockedUntil 返回账号或目标模型冷却的结束时间，账号已读取的用量有用满的窗口且该模型不是访客会话也提供的模型时不早于窗口重置时间，没有冷却时为零值；调用方持有 p.mu
func (p *AccountPool) blockedUntil(e *accountEntry, now time.Time, modelID string) time.Time {
	var until time.Time
	if now.Before(e.Cooldown.until) {
		until = e.Cooldown.until
	}
	if value, ok := e.modelCooldown(modelID); ok && now.Before(value.until) && value.until.After(until) {
		until = value.until
	}
	if reset := usageExhausted(e.Client, now); reset.After(until) && !e.guest() && !p.quotaFree(e, modelID) {
		until = reset
	}
	return until
}

// cooldownModelKey 返回 modelID 在账号目录中的当前 ID，无目录或未找到时按改名记录规范化
func (e *accountEntry) cooldownModelKey(modelID string) string {
	if modelID == "" {
		return ""
	}
	if e.Client != nil {
		if model, err := e.Client.ResolveModel(modelID); err == nil {
			return model.ID
		}
	}
	return gemini.CanonicalModelID(modelID)
}

// modelCooldown 返回 modelID 对应的当前冷却（含按旧 ID 记录的项），多项命中时取最晚截止时刻
func (e *accountEntry) modelCooldown(modelID string) (cooldown, bool) {
	if modelID == "" || len(e.ModelCooldowns) == 0 {
		return cooldown{}, false
	}
	key := e.cooldownModelKey(modelID)
	var latest cooldown
	found := false
	for stored, value := range e.ModelCooldowns {
		if stored != key && e.cooldownModelKey(stored) != key {
			continue
		}
		if !found || value.until.After(latest.until) {
			latest, found = value, true
		}
	}
	return latest, found
}

// deleteModelCooldown 删除 modelID 对应的冷却项（含按旧 ID 记录的项），返回是否有项被删除
func (e *accountEntry) deleteModelCooldown(modelID string) bool {
	if modelID == "" || len(e.ModelCooldowns) == 0 {
		return false
	}
	key := e.cooldownModelKey(modelID)
	deleted := false
	for stored := range e.ModelCooldowns {
		if stored == key || e.cooldownModelKey(stored) == key {
			delete(e.ModelCooldowns, stored)
			deleted = true
		}
	}
	return deleted
}

// setModelCooldown 以 modelID 解析出的当前 ID 写入冷却并清除同模型的旧键
func (e *accountEntry) setModelCooldown(modelID string, value cooldown) string {
	key := e.cooldownModelKey(modelID)
	e.deleteModelCooldown(key)
	e.ModelCooldowns[key] = value
	return key
}

// activeModelCooldowns 返回未过期的模型冷却，按账号目录当前 ID 归并并保留最晚截止时刻
func (e *accountEntry) activeModelCooldowns(now time.Time) map[string]cooldown {
	if len(e.ModelCooldowns) == 0 {
		return nil
	}
	merged := make(map[string]cooldown, len(e.ModelCooldowns))
	for model, value := range e.ModelCooldowns {
		if !now.Before(value.until) {
			continue
		}
		key := e.cooldownModelKey(model)
		if existing, ok := merged[key]; !ok || value.until.After(existing.until) {
			merged[key] = value
		}
	}
	return merged
}

// quotaFree 报告账号解析出的该模型与访客会话解析出的模型相同，用量用满后官网改由这类模型回答；调用方持有 p.mu
func (p *AccountPool) quotaFree(e *accountEntry, modelID string) bool {
	model, err := e.Client.ResolveModel(modelID)
	if err != nil {
		return false
	}
	for _, entry := range p.entries {
		if entry.guest() && entry.Client != nil {
			served, err := entry.Client.ResolveModel(modelID)
			return err == nil && served.ID == model.ID
		}
	}
	return false
}

// usageExhausted 返回账号已读取的用量中已用满的五小时或周窗口的最晚重置时间，没有用满的窗口时为零值
func usageExhausted(client *gemini.Client, now time.Time) time.Time {
	if client == nil {
		return time.Time{}
	}
	usage := client.CachedUsage()
	if usage == nil {
		return time.Time{}
	}
	var reset time.Time
	for _, window := range []*gemini.UsageWindow{usage.Current, usage.Weekly} {
		if window != nil && window.UsedRatio >= 1 && window.ResetAt.After(now) && window.ResetAt.After(reset) {
			reset = window.ResetAt
		}
	}
	return reset
}

func timePointer(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	copy := value
	return &copy
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return logging.SanitizeError(err.Error())
}

// nextAvailable 优先在账号中选择，没有可调度的账号时使用访客会话
func (p *AccountPool) nextAvailable(now time.Time, modelID string, excludedAccountIDs map[string]struct{}) *accountEntry {
	if entry := p.nextFrom(now, modelID, excludedAccountIDs, false); entry != nil {
		return entry
	}
	return p.nextFrom(now, modelID, excludedAccountIDs, true)
}

// nextFrom 在账号或访客会话中选择：先取请求槽空闲的账号，都不空闲时取全部账号，其中上下文窗口最大的按调度策略选择
func (p *AccountPool) nextFrom(now time.Time, modelID string, excludedAccountIDs map[string]struct{}, guest bool) *accountEntry {
	eligible := func(entry *accountEntry) bool {
		_, excluded := excludedAccountIDs[entry.AccountID]
		return !excluded && entry.guest() == guest && p.schedulable(entry, now, modelID)
	}
	start := p.index
	if p.strategy == FillFirst {
		start = 0
	}
	for _, pass := range []int{0, 1, 2} {
		available := func(entry *accountEntry) bool {
			if !eligible(entry) {
				return false
			}
			isLocal := entry.Client.HasCustomAppModel(modelID)
			switch pass {
			case 0:
				return !entry.Client.Busy() && (!isLocal || !entry.localBusy)
			case 1:
				return isLocal && !entry.localBusy
			default:
				return true
			}
		}
		maxContextWindow := -1
		preferredWindow := -1
		for _, entry := range p.entries {
			if available(entry) {
				window := entry.Client.ContextWindow()
				maxContextWindow = max(maxContextWindow, window)
				if !now.Before(entry.modelAvoidUntil[modelID]) {
					preferredWindow = max(preferredWindow, window)
				}
			}
		}
		if maxContextWindow < 0 {
			continue
		}
		// 只在同等上下文容量的候选中避开高峰账号，不降级上下文或改变硬冷却。
		candidate := func(entry *accountEntry) bool {
			return available(entry) && (preferredWindow != maxContextWindow ||
				!now.Before(entry.modelAvoidUntil[modelID]))
		}
		if p.strategy == LeastUsed {
			if entry, idx := p.pickLeastUsed(now, start, candidate, maxContextWindow); entry != nil {
				p.index = idx + 1
				return entry
			}
			continue
		}
		for offset := uint64(0); offset < uint64(len(p.entries)); offset++ {
			idx := (start + offset) % uint64(len(p.entries))
			entry := p.entries[idx]
			if candidate(entry) && entry.Client.ContextWindow() == maxContextWindow {
				p.index = idx + 1
				return entry
			}
		}
	}
	return nil
}

// pickLeastUsed 从满足条件的候选中按有效五小时用量从低到高选号：同在 leastUsedBand 内再按周用量比较，仍相近时按轮询顺序分散；无用量数据的账号按同批均值参与比较
func (p *AccountPool) pickLeastUsed(now time.Time, start uint64, candidate func(*accountEntry) bool, maxContextWindow int) (*accountEntry, uint64) {
	type scored struct {
		idx      int
		entry    *accountEntry
		cur      float64
		hasCur   bool
		week     float64
		hasWeek  bool
		effCur   float64
		baseWeek float64
	}
	var items []scored
	var curSum, weekSum float64
	var curCount, weekCount int
	for idx, entry := range p.entries {
		if !candidate(entry) || entry.Client.ContextWindow() != maxContextWindow {
			continue
		}
		syncUsageDispatches(entry)
		item := scored{idx: idx, entry: entry}
		if usage := entry.Client.CachedUsage(); usage != nil {
			item.cur, item.hasCur = windowRatio(usage.Current, now)
			item.week, item.hasWeek = windowRatio(usage.Weekly, now)
			if item.hasCur {
				curSum += item.cur
				curCount++
			}
			if item.hasWeek {
				weekSum += item.week
				weekCount++
			}
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil, 0
	}
	if len(items) == 1 {
		return items[0].entry, uint64(items[0].idx)
	}
	avgCur, avgWeek := 0.0, 0.0
	if curCount > 0 {
		avgCur = curSum / float64(curCount)
	}
	if weekCount > 0 {
		avgWeek = weekSum / float64(weekCount)
	}
	minEffCur := 0.0
	for i := range items {
		baseCur := avgCur
		if items[i].hasCur {
			baseCur = items[i].cur
		}
		items[i].effCur = baseCur + float64(items[i].entry.dispatches)*leastUsedDispatchWeight
		items[i].baseWeek = avgWeek
		if items[i].hasWeek {
			items[i].baseWeek = items[i].week
		}
		if i == 0 || items[i].effCur < minEffCur {
			minEffCur = items[i].effCur
		}
	}
	inCurBand := make([]bool, len(items))
	minWeek := 0.0
	firstWeek := true
	for i := range items {
		if items[i].effCur <= minEffCur+leastUsedBand {
			inCurBand[i] = true
			if firstWeek || items[i].baseWeek < minWeek {
				minWeek = items[i].baseWeek
				firstWeek = false
			}
		}
	}
	finalists := make(map[int]*accountEntry, len(items))
	for i := range items {
		if inCurBand[i] && items[i].baseWeek <= minWeek+leastUsedBand {
			finalists[items[i].idx] = items[i].entry
		}
	}
	n := uint64(len(p.entries))
	for offset := uint64(0); offset < n; offset++ {
		idx := (start + offset) % n
		if entry, ok := finalists[int(idx)]; ok {
			return entry, idx
		}
	}
	return nil, 0
}

// syncUsageDispatches 在官网用量已刷新后清零本周期的临时派发计数
func syncUsageDispatches(e *accountEntry) {
	if e.Client == nil {
		return
	}
	if usage := e.Client.CachedUsage(); usage != nil && !usage.FetchedAt.Equal(e.usageFetchedAt) {
		e.usageFetchedAt = usage.FetchedAt
		e.dispatches = 0
	}
}

// noteDispatch 在账号空闲可接收本次请求时记录一次派发，避免刷新空窗期内请求集中到同一账号
func noteDispatch(e *accountEntry) {
	syncUsageDispatches(e)
	if e.Client != nil && !e.Client.Busy() {
		e.dispatches++
	}
}

// windowRatio 返回窗口当前有效已用比例，已过重置时刻视为 0
func windowRatio(window *gemini.UsageWindow, now time.Time) (float64, bool) {
	if window == nil {
		return 0, false
	}
	if !window.ResetAt.IsZero() && !window.ResetAt.After(now) {
		return 0, true
	}
	return max(window.UsedRatio, 0), true
}

// guest 报告条目是否为访客会话
func (e *accountEntry) guest() bool {
	return e.Info.Source == SourceGuest
}

func (e *accountEntry) supportsModel(modelID string) bool {
	if modelID == "" {
		return true
	}
	if e.Client == nil {
		return false
	}
	model, err := e.Client.ResolveModel(modelID)
	return err == nil && !config.IsModelHidden(model.ID, model.PredefinedGem)
}

func (p *AccountPool) entry(accountID string) *accountEntry {
	for _, entry := range p.entries {
		if entry.AccountID == accountID {
			return entry
		}
	}
	return nil
}

func (p *AccountPool) cleanupSessions(now time.Time) {
	if !p.lastSessionGC.IsZero() && now.Sub(p.lastSessionGC) < time.Minute {
		return
	}
	for key, binding := range p.sessions {
		if !now.Before(binding.ExpiresAt) {
			delete(p.sessions, key)
		}
	}
	p.lastSessionGC = now
}
