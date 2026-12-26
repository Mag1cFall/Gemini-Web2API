package accounts

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

func isProfileID(id string) bool {
	suffix, ok := strings.CutPrefix(id, "browser-")
	if !ok || len(suffix) != 32 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

// ImportBrowser 将已验证的浏览器配置登记为本地独立账号。登录期间无状态文件，
// 服务重启不会把未完成的登录加入账号池。
func (m *Manager) ImportBrowser(profile, target, email, proxy string, authUser int) (string, error) {
	root, err := filepath.Abs(m.Settings().AuthDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(profile)
	id := filepath.Base(dir)
	if filepath.Dir(dir) != root || !browserchat.ValidProfile(profile) || !browserchat.ValidTarget(target) || !isProfileID(id) || email == "" {
		return "", errors.New("登录窗口与服务认证目录不匹配")
	}
	path := filepath.Join(dir, "storage-state.json")
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return "", errors.New("该浏览器账号已登记")
	}
	if m.ctx.Err() != nil {
		return "", m.ctx.Err()
	}
	if proxy == "" {
		proxy = proxypool.Direct
	}
	file, err := auth.New(path, auth.StorageState{Metadata: auth.Metadata{
		ID: id, Email: email, AuthUser: authUser, Proxy: proxy, Source: auth.ImportSource{Browser: "browser"}, BrowserTarget: target,
	}})
	if err != nil {
		return "", err
	}
	if err = file.Write(); err != nil {
		return "", err
	}
	// 提交完成后由账号管理器接管目录。首次初始化异步进行，失败原因在账号页可见。
	m.launch(file.Account(), nil, func() {})
	return id, nil
}

// BrowserRelogin 是管理窗口打开时的账号快照。后续操作只允许更新这个账号。
type BrowserRelogin struct {
	ID, Email, Target, Proxy, Profile, PreviousProfile string
	previous                                           *managed
}

// BrowserEmail 在首次初始化失败、停用或登录过期时仍能显示原账号身份。
func (m *Manager) BrowserEmail(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.accounts[id]; entry != nil && entry.account.Source.BrowserProfile != "" {
		return entry.account.Source.ExpectedEmail
	}
	return ""
}

func (m *Manager) BeginBrowserRelogin(id string) (*BrowserRelogin, error) {
	if !browserchat.ValidProfileID(id) {
		return nil, errors.New("请选择独立浏览器账号")
	}
	defer m.operate(id)()
	m.mu.Lock()
	entry := m.accounts[id]
	m.mu.Unlock()
	if entry == nil || entry.account.File == nil || entry.account.Source.BrowserProfile == "" {
		return nil, errors.New("找不到原浏览器账号，请刷新列表")
	}
	account := entry.account
	dir := filepath.Dir(account.File.Path())
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || filepath.Base(dir) != id || account.Source.ExpectedEmail == "" || !browserchat.ValidTarget(account.Source.BrowserTarget) {
		return nil, errors.New("浏览器账号信息无效")
	}
	// 未提交的目录没有状态文件，取消或服务重启时不会多出第二条记录。
	profile, err := browserchat.NewProfile(dir)
	if err != nil {
		return nil, errors.New("无法为重新登录创建独立窗口")
	}
	return &BrowserRelogin{ID: id, Email: account.Source.ExpectedEmail, Target: account.Source.BrowserTarget, Proxy: account.ProxyURL, Profile: profile, PreviousProfile: account.Source.BrowserProfile, previous: entry}, nil
}

// FinishBrowserRelogin 在切换前再次经正式的浏览器连接检查邮箱、登录状态和模型。
// 旧客户端、原账号文件始终保留到新会话可用且状态文件写入成功。
func (m *Manager) FinishBrowserRelogin(ctx context.Context, login *BrowserRelogin, identity browserchat.Identity) error {
	if login == nil || login.previous == nil || !strings.EqualFold(login.Email, identity.Email) || identity.Enterprise != (login.Target == browserchat.Enterprise) || len(identity.Models) == 0 {
		return errors.New("登录的 Google 账号与原账号不一致")
	}
	id := login.ID
	defer m.operate(id)()
	m.mu.Lock()
	previous := m.accounts[id]
	m.mu.Unlock()
	if previous == nil || previous != login.previous || previous.account.ProxyURL != login.Proxy {
		return errors.New("原账号已变更，请取消本次操作并重新登录")
	}
	old := previous.account
	meta := old.File.Metadata()
	path := old.File.Path()
	if !strings.EqualFold(meta.Email, identity.Email) || meta.BrowserTarget != login.Target || filepath.Dir(filepath.Dir(login.Profile)) != filepath.Dir(path) || !browserchat.ValidProfile(login.Profile) || old.Source.BrowserProfile == login.Profile {
		return errors.New("无法确认原账号的登录目录")
	}
	meta.BrowserProfileID = filepath.Base(filepath.Dir(login.Profile))
	meta.AuthUser = identity.AuthUser
	file, err := auth.New(path, auth.StorageState{Metadata: meta})
	if err != nil {
		return errors.New("新浏览器配置无效，请取消后重新登录")
	}
	account := file.Account()
	settings := m.Settings()
	client, err := gemini.NewClient(account.Source, login.Proxy, settings.SaveHistory)
	if err != nil {
		return errors.New("无法初始化新的浏览器会话")
	}
	committed := false
	defer func() {
		if !committed || account.Disabled {
			client.CloseIdleConnections()
		}
	}()
	timeout := settings.InitTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	if err = m.initialize(ctx, client, login.Proxy, timeout); err != nil || !strings.EqualFold(client.Email(), meta.Email) || (client.Tier() == "enterprise") != identity.Enterprise {
		return errors.New("新登录尚未就绪，原账号已保留。请重试验证或取消后重新登录")
	}
	if ctx.Err() != nil || m.ctx.Err() != nil {
		return errors.New("登录已取消，原账号未更改")
	}
	if err = file.Write(); err != nil {
		return errors.New("无法保存新会话，原账号已保留")
	}
	committed = true
	old.File.Detach()
	m.register(account, previous)
	if account.Disabled {
		m.handover(id, nil, previous)
	} else {
		m.handover(id, client, previous)
		client.ObserveCatalog()
		m.pool.MarkReady(id)
	}
	// 旧会话可能仍在处理请求，由浏览器服务的配置锁保护清理。清理失败不能回滚已生效的账号。
	if err = browserchat.Discard(old.Source.BrowserProfile); err != nil {
		logging.Info(id, "旧浏览器配置清理未完成")
	}
	logging.Info(id, "浏览器账号重新登录成功")
	return nil
}
