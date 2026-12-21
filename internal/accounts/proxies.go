package accounts

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

// proxyCheckInterval 是定时检测代理池的间隔
const proxyCheckInterval = 5 * time.Minute

// accountProxy 返回账号实际使用的代理与来源：固定代理优先，direct 表示直连，否则从代理池分配
func (m *Manager) accountProxy(account auth.LoadedAccount) (string, string) {
	switch fixed := fixedProxy(account); fixed {
	case "":
		m.proxies.SetFixed(account.ID, "")
		return m.poolProxy(account.ID)
	case proxypool.Direct:
		m.proxies.Release(account.ID)
		return "", "direct"
	default:
		m.proxies.SetFixed(account.ID, fixed)
		return fixed, "fixed"
	}
}

// poolProxy 返回代理池为 id 分配的代理与来源，代理池为空时返回系统代理
func (m *Manager) poolProxy(id string) (string, string) {
	if m.proxies.Empty() {
		return proxypool.System(), "system"
	}
	return m.proxies.Assign(id), "pool"
}

// fixedProxy 返回账号状态中的固定代理
func fixedProxy(account auth.LoadedAccount) string {
	return strings.TrimSpace(account.File.Metadata().Proxy)
}

// importProxy 返回导入时没有指定账号代理的请求使用的代理
func (m *Manager) importProxy() string {
	return m.proxies.Pick()
}

// requestProxyCheck 请求立即检测代理池，已有待处理的请求时忽略
func (m *Manager) requestProxyCheck() {
	select {
	case m.proxyCheck <- struct{}{}:
	default:
	}
}

// watchProxies 启动后立即检测代理池，之后按间隔或收到请求时检测，直到服务停止
func (m *Manager) watchProxies() {
	ticker := time.NewTicker(proxyCheckInterval)
	defer ticker.Stop()
	for {
		m.CheckProxies(m.ctx)
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		case <-m.proxyCheck:
		}
	}
}

// CheckProxies 检测未处于人机验证停用期的代理池，把绑定在不可用代理上的账号与访客会话改绑到可用代理并重新初始化，返回检测后的状态；探测本身遇到人机验证拦截时停用该代理并冷却仍经该出口的账号
func (m *Manager) CheckProxies(ctx context.Context) []proxypool.Status {
	var blocked []string
	var mu sync.Mutex
	moved := m.proxies.Check(ctx, func(probeCtx context.Context, proxyURL string) (time.Duration, error) {
		latency, err := gemini.ProbeProxy(probeCtx, proxyURL)
		m.handleProbeCaptcha(proxyURL, err, func(url string) {
			mu.Lock()
			blocked = append(blocked, url)
			mu.Unlock()
		})
		return latency, err
	})
	statuses := m.proxies.Status()
	m.applyProxyCheckEffects(statuses, moved, blocked)
	return statuses
}

// CheckProxy 单独检测代理池中的一个代理并查询出口 IP，代理不可用或遇人机验证拦截时改绑受影响账号，返回该代理状态、完整代理列表与是否命中代理池
func (m *Manager) CheckProxy(ctx context.Context, target string) (proxypool.Status, []proxypool.Status, bool) {
	var blocked []string
	status, moved, ok := m.proxies.CheckOne(ctx, target, func(probeCtx context.Context, proxyURL string) (time.Duration, string, error) {
		latency, exitIP, err := gemini.ProbeProxyWithIP(probeCtx, proxyURL)
		m.handleProbeCaptcha(proxyURL, err, func(url string) {
			blocked = append(blocked, url)
		})
		return latency, exitIP, err
	})
	if !ok {
		return proxypool.Status{}, nil, false
	}
	m.applyProxyCheckEffects([]proxypool.Status{status}, moved, blocked)
	return status, m.proxies.Status(), true
}

// handleProbeCaptcha 在代理探测遇到人机验证拦截时停用该代理并记录待冷却出口
func (m *Manager) handleProbeCaptcha(proxyURL string, err error, record func(string)) {
	if !errors.Is(err, gemini.ErrCaptcha) {
		return
	}
	until := time.Now().Add(balancer.CaptchaCooldown)
	m.proxies.Block(proxyURL, until)
	logging.Warn(logging.SourceService, "代理探测被人机验证拦截，暂停使用", "出口", proxypool.Redact(proxyURL), "恢复时间", until)
	record(proxyURL)
}

// applyProxyCheckEffects 记录不可用代理、改绑受影响账号并冷却被人机验证拦截的出口
func (m *Manager) applyProxyCheckEffects(statuses []proxypool.Status, moved []string, blocked []string) {
	for _, status := range statuses {
		if !status.Healthy {
			logging.Warn(logging.SourceService, "代理不可用", "代理", status.URL, "原因", status.Error)
		}
	}
	m.moveAccounts(moved)
	for _, proxyURL := range blocked {
		m.pool.CoolExit(proxyURL, time.Now().Add(balancer.CaptchaCooldown), "")
	}
}

// moveAccounts 并行为账号与访客会话重新分配代理池中的代理，代理有变化的以新代理重新初始化
func (m *Manager) moveAccounts(ids []string) {
	var wait sync.WaitGroup
	for _, id := range ids {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if id == gemini.GuestID {
				m.relaunchGuest()
				return
			}
			m.rebind(id)
		}()
	}
	wait.Wait()
}

// probeExit 经代理以新连接打开一次官网首页，返回耗时；被人机验证拦截时错误为 gemini.ErrCaptcha
var probeExit = gemini.ProbeProxy

// handleCaptcha 在账号被人机验证页拦截后停用它的出口 balancer.CaptchaCooldown：经代理的出口先以新连接探测一次，探测通过（如每个连接换出口 IP 的轮换代理）时解除同出口其他账号的冷却，只有该账号暂停；出口来自代理池且还有其他可用代理时，绑定该出口的账号与访客会话改用其他代理，仍经该出口的账号冷却到同一时刻
func (m *Manager) handleCaptcha(accountID string, proxy string, pooled bool) {
	if proxy != "" {
		if _, err := probeExit(m.ctx, proxy); err == nil {
			m.pool.ReleaseExit(proxy, accountID)
			logging.Warn(accountID, "账号被人机验证拦截，经同一代理重新连接的探测通过，只暂停该账号", "出口", proxypool.Redact(proxy))
			return
		}
	}
	until := time.Now().Add(balancer.CaptchaCooldown)
	logging.Warn(accountID, "出口被人机验证拦截，暂停使用", "出口", cmp.Or(proxypool.Redact(proxy), "直连"), "恢复时间", until)
	if pooled {
		if moved := m.proxies.Block(proxy, until); len(moved) > 0 {
			m.moveAccounts(moved)
		}
	}
	m.pool.CoolExit(proxy, until, accountID)
}

// ProxyStatus 返回代理池中每个代理的状态
func (m *Manager) ProxyStatus() []proxypool.Status {
	return m.proxies.Status()
}

// ResolveProxy 把代理池条目唯一标识换为真实代理地址，非池内标识原样返回
func (m *Manager) ResolveProxy(value string) (string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, proxypool.IDPrefix) {
		return value, nil
	}
	resolved, ok := m.proxies.Resolve(value)
	if !ok {
		return "", errors.New("代理不在代理池中")
	}
	return resolved, nil
}

// PoolProxyID 返回池内与原始代理地址匹配的唯一标识，不在池中时返回空字符串
func (m *Manager) PoolProxyID(rawURL string) string {
	return m.proxies.IDFor(rawURL)
}

// rebind 为从代理池分配代理的账号重新分配，代理有变化时以新代理重新初始化
func (m *Manager) rebind(accountID string) {
	defer m.operate(accountID)()
	m.mu.Lock()
	entry := m.accounts[accountID]
	m.mu.Unlock()
	if entry == nil || entry.account.Disabled || !usesGlobalProxy(entry.account) {
		return
	}
	previous := entry.account.ProxyURL
	if m.proxies.Assign(accountID) == previous {
		return
	}
	stopped, err := m.stop(accountID)
	if err != nil {
		return
	}
	stopped.account.ProxyURL, _ = m.accountProxy(stopped.account)
	logging.Info(accountID, "账号代理切换", "原代理", cmp.Or(proxypool.Redact(previous), "直连"), "新代理", cmp.Or(proxypool.Redact(stopped.account.ProxyURL), "直连"))
	_ = m.restart(stopped.account)
}

// relaunchGuest 以重新分配的代理与当前设置替换访客客户端并等待首轮初始化结束，期间原访客客户端照常处理请求
func (m *Manager) relaunchGuest() {
	m.guestMu.Lock()
	defer m.guestMu.Unlock()
	m.mu.Lock()
	previous := m.guest
	m.mu.Unlock()
	_ = m.await(func(firstDone func()) { m.launchGuest(previous, firstDone) })
}
