// Package accounts 管理账号的初始化、恢复、Cookie 轮换与运行期增删
package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/chromeauth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

// Settings 是账号生命周期使用的配置
type Settings struct {
	// InitTimeout 是单个账号一次初始化的超时
	InitTimeout time.Duration
	// RetryInterval 是初始化失败后再次初始化的间隔
	RetryInterval time.Duration
	// Proxy 是以逗号分隔的代理池，未设置固定代理的账号与访客会话从中分配
	Proxy string
	// SaveHistory 表示生成请求写入官网历史记录
	SaveHistory bool
	// AuthDir 是管理端导入的账号写入的目录
	AuthDir string
	// Concurrency 是每个账号同时进行的上游请求数
	Concurrency int
}

// Manager 为每个账号运行初始化、失败恢复与 Cookie 轮换，并支持运行期增删
type Manager struct {
	ctx      context.Context
	pool     *balancer.AccountPool
	mu       sync.Mutex
	settings Settings
	accounts map[string]*managed
	order    []string
	// guest 是访客会话的生命周期
	guest *managed
	// operations 串行化同一账号的停止与重启
	operations sync.Map
	// proxies 是未设置固定代理的账号共用的代理池，proxyCheck 请求立即检测代理池
	proxies    *proxypool.Pool
	proxyCheck chan struct{}
	// guestMu 串行化访客会话的重启
	guestMu sync.Mutex
}

type managed struct {
	account auth.LoadedAccount
	renewal *chromeRenewal
	cancel  context.CancelFunc
	done    chan struct{}
}

// operate 占用账号的操作锁，返回释放函数
func (m *Manager) operate(accountID string) func() {
	lock, _ := m.operations.LoadOrStore(accountID, &sync.Mutex{})
	mutex := lock.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// New 创建账号管理器，ctx 结束时全部账号停止
func New(ctx context.Context, pool *balancer.AccountPool, settings Settings) *Manager {
	manager := &Manager{
		ctx: ctx, pool: pool, settings: settings, accounts: make(map[string]*managed),
		proxies: proxypool.New(config.SplitList(settings.Proxy)), proxyCheck: make(chan struct{}, 1),
	}
	pool.OnTransportError(manager.requestProxyCheck)
	pool.OnCaptcha(manager.handleCaptcha)
	return manager
}

// Settings 返回当前账号配置
func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// Start 登记并启动全部账号与访客会话，返回后首轮初始化全部结束
func (m *Manager) Start(accounts []auth.LoadedAccount) {
	for _, account := range accounts {
		m.proxies.SetFixed(account.ID, fixedProxy(account))
	}
	var wait sync.WaitGroup
	for _, account := range accounts {
		wait.Add(1)
		m.launch(account, nil, wait.Done)
	}
	wait.Add(1)
	m.launchGuest(nil, wait.Done)
	wait.Wait()
	go m.watchProxies()
}

// guestReloadInterval 是访客会话重读首页与模型目录的间隔，与账号的默认轮换间隔相同
const guestReloadInterval = 10 * time.Minute

// chromeWaitInterval 是等待本机 Chrome 更新被拒续签材料时的轮询间隔
var chromeWaitInterval = guestReloadInterval

// launchGuest 创建访客客户端并启动其生命周期，firstDone 在首轮初始化结束时调用；previous 不为 nil 时它在新客户端首轮初始化结束前继续处理请求
func (m *Manager) launchGuest(previous *managed, firstDone func()) {
	settings := m.Settings()
	proxy, source := m.poolProxy(gemini.GuestID)
	info := balancer.AccountInfo{Source: balancer.SourceGuest, Proxy: proxy, ProxySource: source}
	if previous == nil {
		m.pool.Register(gemini.GuestID, info, false)
	} else {
		m.pool.SetInfo(gemini.GuestID, info)
	}
	client, err := gemini.NewGuestClient(proxy, settings.Concurrency)
	if err != nil {
		m.handover(gemini.GuestID, nil, previous)
		m.pool.MarkFailed(gemini.GuestID, err)
		logging.Error(gemini.GuestID, "访客会话创建失败", "错误", err)
		firstDone()
		return
	}
	if previous == nil {
		m.pool.SetClient(gemini.GuestID, client)
	}
	ctx, cancel := context.WithCancel(m.ctx)
	entry := &managed{cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	m.guest = entry
	m.mu.Unlock()
	go func() {
		defer close(entry.done)
		m.runGuest(ctx, proxy, client, previous, firstDone)
	}()
}

// withAccountProxyHint 在容器内经环回代理遇到网络连接或超时失败时附加宿主机代理排障说明
func withAccountProxyHint(proxyURL string, err error) error {
	if errors.Is(err, gemini.ErrTransport) || errors.Is(err, context.DeadlineExceeded) {
		return proxypool.WithLoopbackHint(proxyURL, err)
	}
	return err
}

// runGuest 初始化访客会话直到成功，之后定期重读首页与模型目录，重读失败时保留原有参数；首轮初始化结束时换下 previous
func (m *Manager) runGuest(ctx context.Context, proxy string, client *gemini.Client, previous *managed, firstDone func()) {
	first := sync.OnceFunc(firstDone)
	defer first()
	for {
		settings := m.Settings()
		started := time.Now()
		initContext, cancel := context.WithTimeout(ctx, settings.InitTimeout)
		err := client.Init(initContext)
		cancel()
		if ctx.Err() != nil {
			return
		}
		m.handover(gemini.GuestID, client, previous)
		previous = nil
		if err == nil {
			client.ObserveCatalog()
			m.pool.MarkReady(gemini.GuestID)
			logging.Info(gemini.GuestID, "访客会话就绪", "模型", len(client.Models()), "耗时", time.Since(started))
			break
		}
		err = withAccountProxyHint(proxy, err)
		retry := retryInterval(settings.RetryInterval, err)
		if m.pool.MarkFailed(gemini.GuestID, err) {
			logging.Warn(gemini.GuestID, "访客会话初始化失败", "耗时", time.Since(started), "下次重试", retry, "错误", err)
		}
		first()
		if !sleep(ctx, retry) {
			return
		}
	}
	first()
	for sleep(ctx, rotationWait(guestReloadInterval)) {
		if !m.waitCaptchaCooldown(ctx, gemini.GuestID) {
			return
		}
		before := catalogOf(client)
		initContext, cancel := context.WithTimeout(ctx, m.Settings().InitTimeout)
		err := client.Init(initContext)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			err = withAccountProxyHint(proxy, err)
			if errors.Is(err, gemini.ErrCaptcha) {
				m.pool.ReportFailure(gemini.GuestID, "", err)
				if !m.waitCaptchaCooldown(ctx, gemini.GuestID) {
					return
				}
				continue
			}
			m.pool.RecordError(gemini.GuestID, err)
			logging.Warn(gemini.GuestID, "访客会话重读失败", "下次", guestReloadInterval, "错误", err)
			continue
		}
		client.ObserveCatalog()
		logCatalogChange(gemini.GuestID, before, catalogOf(client))
	}
}

// handover 在替换启动时让账号池改用 client，再停止 previous 的生命周期；previous 为 nil 时不做任何事
func (m *Manager) handover(accountID string, client *gemini.Client, previous *managed) {
	if previous == nil {
		return
	}
	if client != nil {
		m.pool.SetClient(accountID, client)
	}
	if previous.cancel != nil {
		previous.cancel()
		<-previous.done
	}
}

// chromeVersionFor 返回账号当前应使用的 Chrome 主版本，由测试替换以模拟跨版本切换日
var chromeVersionFor = gemini.ChromeVersion

// launch 创建账号客户端并启动其生命周期，firstDone 在首轮初始化结束或账号停用时调用；有认证文件的账号以文件当前的 Cookie、续签材料与设置启动；previous 不为 nil 时它在新客户端首轮初始化结束前继续处理请求
func (m *Manager) launch(account auth.LoadedAccount, previous *managed, firstDone func()) {
	account = account.File.Account()
	account.Source.Chrome = chromeVersionFor(account.ID)
	proxy, source := m.accountProxy(account)
	account.ProxyURL = proxy
	info := balancer.AccountInfo{Source: "cookie", Profile: account.Profile, Proxy: proxy, ProxySource: source}
	if account.OAuth != nil {
		info.Source = "chrome"
	}
	info.Path = account.File.Path()
	if previous == nil {
		m.pool.Register(account.ID, info, account.Disabled)
	} else {
		m.pool.SetInfo(account.ID, info)
	}
	m.mu.Lock()
	if _, exists := m.accounts[account.ID]; !exists {
		m.order = append(m.order, account.ID)
	}
	entry := &managed{account: account}
	m.accounts[account.ID] = entry
	settings := m.settings
	m.mu.Unlock()
	if account.Disabled {
		firstDone()
		return
	}

	if account.OAuth != nil {
		renewal := newChromeRenewal(account)
		entry.renewal = renewal
		account.Source.Refresh = renewal.refresh
		account.Source.RotateBound = renewal.rotateBound
	}
	account.Source.Concurrency = settings.Concurrency
	client, err := gemini.NewClient(account.Source, account.ProxyURL, settings.SaveHistory)
	if err != nil {
		m.handover(account.ID, nil, previous)
		m.pool.MarkFailed(account.ID, err)
		logging.Error(account.ID, "账号创建失败", "错误", err)
		firstDone()
		return
	}
	if previous == nil {
		m.pool.SetClient(account.ID, client)
	}
	ctx, cancel := context.WithCancel(m.ctx)
	entry.cancel, entry.done = cancel, make(chan struct{})
	go func() {
		defer close(entry.done)
		m.run(ctx, account, client, previous, firstDone)
	}()
}

// networkRetryInterval 是连接失败或初始化超时后重新初始化的间隔上限
const networkRetryInterval = 10 * time.Second

// retryInterval 返回初始化失败后的重试间隔：连接失败与超时不超过 networkRetryInterval，人机验证拦截为出口停用时长，其余错误为配置值
func retryInterval(configured time.Duration, err error) time.Duration {
	switch {
	case errors.Is(err, gemini.ErrTransport) || errors.Is(err, context.DeadlineExceeded):
		return min(configured, networkRetryInterval)
	case errors.Is(err, gemini.ErrCaptcha):
		return balancer.CaptchaCooldown
	}
	return configured
}

// run 初始化账号直到成功，之后按轮换页给出的间隔轮换 Cookie 直到 ctx 结束；首轮初始化结束时换下 previous
func (m *Manager) run(ctx context.Context, account auth.LoadedAccount, client *gemini.Client, previous *managed, firstDone func()) {
	first := sync.OnceFunc(firstDone)
	defer first()
	for {
		if m.state(account.ID) == balancer.StateAuthRequired && m.waitingForChrome(account.ID) {
			if !sleep(ctx, rotationWait(chromeWaitInterval)) {
				return
			}
			continue
		}
		settings := m.Settings()
		started := time.Now()
		err := initialize(ctx, client, settings.InitTimeout)
		if ctx.Err() != nil {
			return
		}
		m.handover(account.ID, client, previous)
		previous = nil
		if err == nil {
			client.ObserveCatalog()
			m.pool.MarkReady(account.ID)
			logReady(account, client, time.Since(started))
			break
		}
		err = withAccountProxyHint(account.ProxyURL, err)
		retry := retryInterval(settings.RetryInterval, err)
		if gemini.IsAuthenticationError(err) {
			if m.waitingForChrome(account.ID) {
				retry = rotationWait(chromeWaitInterval)
			} else if account.OAuth == nil {
				retry = max(retry, time.Hour)
			}
		}
		if m.pool.MarkFailed(account.ID, err) {
			logging.Error(account.ID, "账号初始化失败", "耗时", time.Since(started), "下次重试", retry, "错误", err)
		} else {
			logging.Debug(account.ID, "账号初始化失败", "错误", err)
		}
		first()
		if !sleep(ctx, retry) {
			return
		}
	}
	first()

	rotator := gemini.NewCookieRotator(client)
	for {
		if !m.waitCaptchaCooldown(ctx, account.ID) {
			return
		}
		if m.state(account.ID) == balancer.StateAuthRequired && m.waitingForChrome(account.ID) {
			if !sleep(ctx, rotationWait(chromeWaitInterval)) {
				return
			}
			continue
		}
		started := time.Now()
		before := catalogOf(client)
		next, err := rotator.Rotate(ctx)
		if ctx.Err() != nil {
			return
		}
		state := m.state(account.ID)
		switch {
		case err == nil:
			client.ObserveCatalog()
			logCatalogChange(account.ID, before, catalogOf(client))
			if state == balancer.StateAuthRequired || state == balancer.StateUnavailable {
				m.pool.MarkReady(account.ID)
				logging.Info(account.ID, "账号恢复就绪", "耗时", time.Since(started))
			} else {
				m.pool.ClearBackgroundError(account.ID)
			}
			logging.Debug(account.ID, "Cookie 轮换完成", "耗时", time.Since(started), "下次", next)
			if target := chromeVersionFor(account.ID); target != client.ChromeVersion() {
				logging.Info(account.ID, "Chrome 版本池前进，替换账号客户端", "旧版本", client.ChromeVersion(), "新版本", target)
				go m.replaceClient(account.ID, client)
				return
			}
		case rotationTooSoon(err):
			logging.Debug(account.ID, "Cookie 轮换过早", "下次", next)
		case gemini.IsAuthenticationError(err):
			if account.OAuth == nil {
				next = max(next, time.Hour)
			}
			if m.pool.MarkFailed(account.ID, err) {
				logging.Warn(account.ID, "账号会话失效", "下次检查", next, "错误", err)
			}
		case errors.Is(err, gemini.ErrAccountRestricted):
			if m.pool.MarkFailed(account.ID, err) {
				logging.Warn(account.ID, "账号不可用", "下次检查", next, "错误", err)
			}
		case errors.Is(err, gemini.ErrCaptcha):
			m.pool.ReportFailure(account.ID, "", err)
			continue
		default:
			m.pool.RecordError(account.ID, err)
			logging.Warn(account.ID, "Cookie 轮换失败", "下次", next, "错误", err)
		}
		if !sleep(ctx, rotationWait(next)) {
			return
		}
	}
}

// replaceClient 在账号的 Chrome 主版本前进后整体替换客户端，新客户端首轮初始化结束前旧客户端继续处理请求
func (m *Manager) replaceClient(accountID string, previous *gemini.Client) {
	if m.ctx.Err() != nil {
		return
	}
	defer m.operate(accountID)()
	if m.ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	if entry == nil || entry.account.Disabled || m.pool.Client(accountID) != previous {
		return
	}
	_ = m.await(func(firstDone func()) { m.launch(entry.account, entry, firstDone) })
}

// rotationJitter 是周期轮换的随机错峰上限，避免同一出口的多个账号同时发出轮换与重读请求
const rotationJitter = 30 * time.Second

// rotationWait 在长周期轮换间隔上加随机错峰，短间隔与设备绑定主动刷新保持原值
func rotationWait(next time.Duration) time.Duration {
	if next < guestReloadInterval {
		return next
	}
	return next + rand.N(rotationJitter)
}

// waitCaptchaCooldown 在账号处于人机验证冷却期间暂停后台请求，冷却结束、被手动清除或 ctx 取消时返回
func (m *Manager) waitCaptchaCooldown(ctx context.Context, accountID string) bool {
	for {
		until := m.pool.CaptchaCooldownUntil(accountID)
		wait := time.Until(until)
		if until.IsZero() || wait <= 0 {
			return true
		}
		changed := m.pool.Changed()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// waitingForChrome 报告账号是否因保存的 Chrome 续签材料被拒而等待本机 Chrome 更新材料
func (m *Manager) waitingForChrome(accountID string) bool {
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	return entry != nil && entry.renewal != nil && entry.renewal.waitingForChrome()
}

// initialize 读取首页参数、模型目录、偏好与用量；官网不提供该账号用量数据时（例如 Google Workspace 账号）照常就绪
func initialize(ctx context.Context, client *gemini.Client, timeout time.Duration) error {
	initContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := client.Init(initContext); err != nil {
		return err
	}
	if _, err := client.FetchUsage(initContext); err != nil && !errors.Is(err, gemini.ErrUsageUnavailable) {
		return err
	}
	return nil
}

// rotationTooSoon 判断轮换失败是否为距上次轮换过近的 429，排除人机验证拦截
func rotationTooSoon(err error) bool {
	var protocolErr *gemini.ProtocolError
	return !errors.Is(err, gemini.ErrCaptcha) && errors.As(err, &protocolErr) && protocolErr.Code == 429
}

func logReady(account auth.LoadedAccount, client *gemini.Client, duration time.Duration) {
	fields := []any{"模型", len(client.Models()), "窗口", client.ContextWindow()}
	if tier := client.Tier(); tier != "" {
		fields = append([]any{"层级", tier}, fields...)
	}
	if email := client.Email(); email != "" {
		fields = append([]any{"邮箱", email}, fields...)
	}
	if account.ProxyURL != "" {
		fields = append(fields, "代理", proxypool.Redact(account.ProxyURL))
	}
	fields = append(fields, "耗时", duration)
	logging.Info(account.ID, "账号就绪", fields...)
}

// accountCatalog 是账号的层级与模型 ID，用于发现定期重读后的变化
type accountCatalog struct {
	tier   string
	models []string
}

func catalogOf(client *gemini.Client) accountCatalog {
	catalog := accountCatalog{tier: client.Tier()}
	for _, model := range client.Models() {
		catalog.models = append(catalog.models, model.ID)
	}
	return catalog
}

// logCatalogChange 在账号层级变化时写一条警告，模型目录变化时写一行日志列出增减的模型
func logCatalogChange(accountID string, before, after accountCatalog) {
	if before.tier != after.tier {
		logging.Warn(accountID, "账号订阅层级变化", "层级", before.tier+" → "+after.tier)
	}
	var fields []any
	if added := missingFrom(after.models, before.models); len(added) > 0 {
		fields = append(fields, "新增", strings.Join(added, ","))
	}
	if removed := missingFrom(before.models, after.models); len(removed) > 0 {
		fields = append(fields, "移除", strings.Join(removed, ","))
	}
	if len(fields) > 0 {
		logging.Info(accountID, "账号模型目录变化", fields...)
	}
}

// missingFrom 返回 ids 中不在 others 里的 ID
func missingFrom(ids, others []string) []string {
	var missing []string
	for _, id := range ids {
		if !slices.Contains(others, id) {
			missing = append(missing, id)
		}
	}
	return missing
}

func (m *Manager) state(accountID string) string {
	for _, account := range m.pool.Status().Accounts {
		if account.AccountID == accountID {
			return account.State
		}
	}
	return ""
}

// stop 停止账号的生命周期协程并等待其退出
func (m *Manager) stop(accountID string) (*managed, error) {
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	if entry == nil {
		return nil, fmt.Errorf("账号 %q 不存在", accountID)
	}
	if entry.cancel != nil {
		entry.cancel()
		<-entry.done
		entry.cancel = nil
	}
	return entry, nil
}

// Remove 停止并删除账号与其认证状态文件
func (m *Manager) Remove(accountID string) error {
	defer m.operate(accountID)()
	entry, err := m.stop(accountID)
	if err != nil {
		return err
	}
	m.pool.Remove(accountID)
	m.proxies.Release(accountID)
	m.mu.Lock()
	delete(m.accounts, accountID)
	for index, id := range m.order {
		if id == accountID {
			m.order = append(m.order[:index], m.order[index+1:]...)
			break
		}
	}
	m.mu.Unlock()
	entry.account.File.Detach()
	path := entry.account.File.Path()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删除认证状态 %s: %w", path, err)
	}
	_ = os.Remove(filepath.Dir(path))
	logging.Info(accountID, "账号已删除")
	return nil
}

// SetEnabled 启用或停用账号并写回认证状态
func (m *Manager) SetEnabled(accountID string, enabled bool) error {
	defer m.operate(accountID)()
	entry, err := m.stop(accountID)
	if err != nil {
		return err
	}
	if err := entry.account.File.SetDisabled(!enabled); err != nil {
		return err
	}
	entry.account.Disabled = !enabled
	if !enabled {
		m.pool.SetDisabled(accountID, true)
		logging.Info(accountID, "账号已停用")
		return nil
	}
	m.pool.SetDisabled(accountID, false)
	logging.Info(accountID, "账号已启用")
	return m.restart(entry.account)
}

// SetProxy 修改账号固定代理并重新初始化账号，空值表示从代理池分配，direct 表示直连，pool: 前缀按代理池条目唯一标识解析为真实地址
func (m *Manager) SetProxy(accountID string, proxy string) error {
	resolved, err := m.ResolveProxy(proxy)
	if err != nil {
		return err
	}
	proxy = resolved
	if proxy != "" && proxy != proxypool.Direct {
		if _, err := chromeauth.ValidateProxy(proxy); err != nil {
			return err
		}
	}
	defer m.operate(accountID)()
	entry, err := m.stop(accountID)
	if err != nil {
		return err
	}
	if err := entry.account.File.SetProxy(proxy); err != nil {
		return err
	}
	entry.account.ProxyURL, _ = m.accountProxy(entry.account)
	logging.Info(accountID, "账号代理已更新", "代理", cmp.Or(proxypool.Redact(entry.account.ProxyURL), "直连"))
	return m.restart(entry.account)
}

// TemporaryClient 以停用账号当前的认证状态新建并初始化一个不进入账号池的客户端，账号保持停用
func (m *Manager) TemporaryClient(ctx context.Context, accountID string) (*gemini.Client, error) {
	m.mu.Lock()
	entry := m.accounts[accountID]
	settings := m.settings
	m.mu.Unlock()
	if entry == nil {
		return nil, fmt.Errorf("账号 %q 不存在", accountID)
	}
	account := entry.account.File.Account()
	account.Source.Chrome = chromeVersionFor(account.ID)
	proxy := fixedProxy(account)
	switch proxy {
	case "":
		proxy = m.importProxy()
	case proxypool.Direct:
		proxy = ""
	}
	account.ProxyURL = proxy
	if account.OAuth != nil {
		account.Source.Refresh = newChromeRenewal(account).refresh
	}
	account.Source.Concurrency = settings.Concurrency
	client, err := gemini.NewClient(account.Source, proxy, settings.SaveHistory)
	if err != nil {
		return nil, err
	}
	if err := initialize(ctx, client, settings.InitTimeout); err != nil {
		client.CloseIdleConnections()
		return nil, withAccountProxyHint(proxy, err)
	}
	return client, nil
}

// Verify 重新初始化账号并返回结果
func (m *Manager) Verify(accountID string) error {
	defer m.operate(accountID)()
	entry, err := m.stop(accountID)
	if err != nil {
		return err
	}
	if entry.account.Disabled {
		return fmt.Errorf("账号 %q 已停用", accountID)
	}
	logging.Info(accountID, "账号重新验证")
	if err := m.restart(entry.account); err != nil {
		return err
	}
	for _, account := range m.pool.Status().Accounts {
		if account.AccountID == accountID && account.State != balancer.StateReady && account.State != balancer.StateCooldown {
			return errors.New(account.LastError)
		}
	}
	return nil
}

// SetSettings 修改账号配置并并行以新设置替换受影响账号的客户端，新客户端首轮初始化结束前旧客户端照常处理请求：代理池变化时为分到的代理有变化的账号与访客会话，历史记录变化时为全部账号，并发设置变化时为全部账号与访客会话
func (m *Manager) SetSettings(settings Settings) {
	m.mu.Lock()
	previous := m.settings
	m.settings = settings
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	if previous.Proxy != settings.Proxy {
		m.proxies.SetProxies(config.SplitList(settings.Proxy))
		m.requestProxyCheck()
	}
	var wait sync.WaitGroup
	for _, id := range ids {
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer m.operate(id)()
			m.mu.Lock()
			entry := m.accounts[id]
			m.mu.Unlock()
			if entry == nil || entry.account.Disabled {
				return
			}
			account := entry.account
			proxyChanged := usesGlobalProxy(account) && m.proxies.Assign(id) != account.ProxyURL
			if proxyChanged || previous.SaveHistory != settings.SaveHistory || previous.Concurrency != settings.Concurrency {
				_ = m.await(func(firstDone func()) { m.launch(account, entry, firstDone) })
			}
		}()
	}
	if previous.Proxy != settings.Proxy || previous.Concurrency != settings.Concurrency {
		wait.Add(1)
		go func() {
			defer wait.Done()
			m.relaunchGuest()
		}()
	}
	wait.Wait()
}

// usesGlobalProxy 报告账号没有固定代理、从代理池分配
func usesGlobalProxy(account auth.LoadedAccount) bool {
	return fixedProxy(account) == ""
}

// restart 以新客户端重新启动账号并等待首轮初始化结束
func (m *Manager) restart(account auth.LoadedAccount) error {
	return m.await(func(firstDone func()) { m.launch(account, nil, firstDone) })
}

// await 调用 launch 并等待它的首轮初始化结束或服务停止
func (m *Manager) await(launch func(firstDone func())) error {
	done := make(chan struct{})
	launch(sync.OnceFunc(func() { close(done) }))
	select {
	case <-done:
		return nil
	case <-m.ctx.Done():
		return m.ctx.Err()
	}
}

// IDs 返回按登记顺序排列的账号 ID
func (m *Manager) IDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.order...)
}

// ChromeAccounts 列出本机 Chrome 中可导入的账号，并标出已导入的账号
func (m *Manager) ChromeAccounts() ([]ChromeAccount, error) {
	root, err := chromeauth.DefaultChromeRoot()
	if err != nil {
		return nil, err
	}
	discovered, err := chromeauth.Discover(root)
	if err != nil {
		return nil, err
	}
	imported := make(map[string]bool)
	for _, id := range m.IDs() {
		imported[id] = true
	}
	result := make([]ChromeAccount, 0, len(discovered))
	for _, account := range discovered {
		result = append(result, ChromeAccount{Account: account, Imported: imported[chromeauth.AccountID(account.Email)]})
	}
	return result, nil
}

// ChromeAccount 是本机 Chrome 中的一个 Google 账号及其导入状态
type ChromeAccount struct {
	chromeauth.Account
	Imported bool `json:"imported"`
}

// ChromeImporter 返回按邮箱从本机 Chrome 导入账号并启动的函数，各次导入共用一次账号发现与主密钥读取
func (m *Manager) ChromeImporter(proxy string) func(ctx context.Context, email string) error {
	open := sync.OnceValues(func() (*chromeauth.Chrome, error) {
		root, err := chromeauth.DefaultChromeRoot()
		if err != nil {
			return nil, err
		}
		return chromeauth.OpenChrome(root)
	})
	return func(ctx context.Context, email string) error {
		resolvedProxy, err := m.ResolveProxy(proxy)
		if err != nil {
			return err
		}
		chrome, err := open()
		if err != nil {
			return err
		}
		paths, _, err := chrome.Import(ctx, chromeauth.ImportOptions{Output: m.Settings().AuthDir, Proxy: resolvedProxy, RequestProxy: m.importProxy(), Emails: []string{email}})
		if err != nil {
			return err
		}
		_, err = m.addFile(paths[0])
		return err
	}
}

// CookieAccount 是 Cookie 中一个已登录的账号、按邮箱生成的账号 ID 及其导入状态
type CookieAccount struct {
	chromeauth.CookieAccount
	ID       string `json:"id"`
	Imported bool   `json:"imported"`
}

// DiscoverCookie 识别 Cookie 中各会话登录的账号，并标出已导入的账号
func (m *Manager) DiscoverCookie(ctx context.Context, cookies string, proxy string) ([]CookieAccount, error) {
	resolvedProxy, err := m.ResolveProxy(proxy)
	if err != nil {
		return nil, err
	}
	found, err := chromeauth.DiscoverCookieAccounts(ctx, cookies, resolvedProxy, m.importProxy())
	if err != nil {
		return nil, err
	}
	ids := m.IDs()
	result := make([]CookieAccount, len(found))
	for index, account := range found {
		id := chromeauth.AccountID(account.Email)
		result[index] = CookieAccount{CookieAccount: account, ID: id, Imported: slices.Contains(ids, id)}
	}
	return result, nil
}

// BrowserDiscovery 是经远程调试地址从浏览器读取的产品名、Google 域 Cookie 与已登录账号；Cookies 仅留在服务端，不随接口返回前端
type BrowserDiscovery struct {
	Product     string          `json:"product"`
	Cookies     string          `json:"-"`
	DeviceBound bool            `json:"device_bound"`
	Accounts    []CookieAccount `json:"accounts"`
}

// DebugBrowsers 返回本机开启远程调试端口的浏览器地址列表
func (m *Manager) DebugBrowsers(ctx context.Context) ([]string, error) {
	return chromeauth.DebugAddresses(ctx)
}

// DiscoverBrowser 经远程调试地址读取浏览器 Cookie 并识别其中登录的账号
func (m *Manager) DiscoverBrowser(ctx context.Context, address string, proxy string) (BrowserDiscovery, error) {
	browser, err := chromeauth.ReadBrowserCookies(ctx, address)
	if err != nil {
		return BrowserDiscovery{Product: browser.Product}, err
	}
	found, err := m.DiscoverCookie(ctx, browser.Cookies, proxy)
	if err != nil {
		return BrowserDiscovery{Product: browser.Product}, err
	}
	return BrowserDiscovery{
		Product:     browser.Product,
		Cookies:     browser.Cookies,
		DeviceBound: chromeauth.HasDeviceBoundCookie(browser.Cookies),
		Accounts:    found,
	}, nil
}

// ImportCookie 从 Cookie Header、浏览器导出的 JSON 或 Netscape cookies.txt 导入账号并启动
func (m *Manager) ImportCookie(ctx context.Context, cookies string, id string, proxy string, authUser int) (string, error) {
	resolvedProxy, err := m.ResolveProxy(proxy)
	if err != nil {
		return "", err
	}
	path, _, err := chromeauth.ImportCookies(ctx, chromeauth.CookieImportOptions{Cookies: cookies, ID: id, Output: m.Settings().AuthDir, Proxy: resolvedProxy, RequestProxy: m.importProxy(), AuthUser: authUser})
	if err != nil {
		return "", err
	}
	return m.addFile(path)
}

// UpdateAccountCookie 按原账号邮箱在粘贴的新 Cookie 中匹配会话后就地更新该账号凭据，直接写入原认证文件并保留原账号 ID，不匹配时原凭据不动
func (m *Manager) UpdateAccountCookie(ctx context.Context, id string, expectedEmail string, cookies string) (string, error) {
	var targetPath string
	var previousFile *auth.File
	m.mu.Lock()
	if entry := m.accounts[id]; entry != nil && entry.account.File != nil {
		previousFile = entry.account.File
		targetPath = previousFile.Path()
	}
	m.mu.Unlock()
	path, _, err := chromeauth.UpdateAccountCookies(ctx, chromeauth.CookieImportOptions{
		Cookies: cookies, ID: id, ExpectedEmail: expectedEmail, Output: m.Settings().AuthDir, TargetPath: targetPath, RequestProxy: m.importProxy(),
	})
	if err != nil {
		return "", err
	}
	if previousFile != nil {
		previousFile.Detach()
	}
	return m.addFile(path)
}

// ImportState 校验 setup --remote 上传的认证状态，写入认证目录后新增或更新账号
func (m *Manager) ImportState(data []byte) (string, error) {
	var state auth.StorageState
	if err := json.Unmarshal(data, &state); err != nil {
		return "", fmt.Errorf("认证状态无效: %w", err)
	}
	state.Metadata.ID = chromeauth.AccountID(state.Metadata.ID)
	path := filepath.Join(m.Settings().AuthDir, state.Metadata.ID, "storage-state.json")
	state.Metadata = auth.Inherit(path, state.Metadata)
	file, err := auth.New(path, state)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	existing := m.accounts[state.Metadata.ID]
	m.mu.Unlock()
	if existing != nil && existing.account.File != nil {
		existing.account.File.Detach()
	}
	if err := file.Write(); err != nil {
		return "", err
	}
	return m.addFile(file.Path())
}

// addFile 读取认证状态文件，账号已存在时以新文件替换该账号的客户端并在新客户端首轮初始化结束前由旧客户端处理请求，否则新增
func (m *Manager) addFile(path string) (string, error) {
	file, err := auth.Load(path)
	if err != nil {
		return "", err
	}
	account := file.Account()
	m.mu.Lock()
	_, exists := m.accounts[account.ID]
	m.mu.Unlock()
	if exists {
		defer m.operate(account.ID)()
		m.mu.Lock()
		previous := m.accounts[account.ID]
		m.mu.Unlock()
		if previous != nil && previous.account.File != nil && previous.account.File != account.File {
			previous.account.File.Detach()
		}
		logging.Info(account.ID, "账号认证已更新")
		return account.ID, m.await(func(firstDone func()) { m.launch(account, previous, firstDone) })
	}
	logging.Info(account.ID, "账号已导入")
	return account.ID, m.restart(account)
}

// SetPairingRenewal 更新账号的远程配对续签凭据摘要并写回
func (m *Manager) SetPairingRenewal(accountID string, digest string) error {
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	if entry == nil {
		return fmt.Errorf("账号 %q 不存在", accountID)
	}
	return entry.account.File.SetPairingRenewal(digest)
}

// PairingRenewal 返回账号保存的远程配对续签凭据摘要，账号不存在或没有远程配对时为空
func (m *Manager) PairingRenewal(accountID string) string {
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	if entry == nil {
		return ""
	}
	return entry.account.File.Metadata().PairingRenewal
}

func sleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
