package chromeauth

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

const (
	defaultImportLanguage = "en-US,en;q=0.9"
	maxCookieAge          = 400 * 24 * time.Hour
	storageFileName       = "storage-state.json"
)

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

// MaxImportConcurrency 是同一出口上并发导入 Chrome 账号与校验的上限
const MaxImportConcurrency = 4

// Account 描述本机 Chrome 中可发现的 Google 账号，同一 Profile 登录的每个账号各占一项
type Account struct {
	Profile     string `json:"profile"`
	GaiaID      string `json:"-"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	Importable  bool   `json:"importable"`
	// Reason 是账号不可导入的原因，不可导入且为空时表示该账号未在 Chrome 登录
	Reason string `json:"reason,omitempty"`
	// token 是 token_service 中该账号的续签材料
	token tokenRecord
	// acceptLanguage 是发现阶段解析好的 Profile Accept-Language
	acceptLanguage string
}

// PreparedImport 是已完成 OAuthMultilogin 签发 Cookie、尚未做首页与用量校验的待导入账号
type PreparedImport struct {
	State        auth.StorageState
	Path         string
	RequestProxy string
}

// tokenRecord 是 token_service 中一个账号的加密 refresh token 与 wrapped binding key
type tokenRecord struct {
	encryptedToken []byte
	bindingKey     []byte
}

const (
	// ReasonReadFailed 表示读取 Profile 的 Web Data 失败
	ReasonReadFailed = "read_failed"
	// ReasonNeedsReauth 表示 refresh token 不是 App-Bound 加密，需要在 Chrome 重新登录该账号
	ReasonNeedsReauth = "needs_reauth"
)

// ImportOptions 保存批量导入参数
type ImportOptions struct {
	Output string
	// Proxy 是写入账号的固定代理，RequestProxy 是没有固定代理时导入请求使用的代理
	Proxy        string
	RequestProxy string
	Profiles     []string
	Emails       []string
}

// pendingImport 是通过验证后写入 path 的认证状态与验证请求使用的代理；path 为空时在验证首页邮箱后写入 output/<id>/storage-state.json
type pendingImport struct {
	state        auth.StorageState
	path         string
	output       string
	requestProxy string
}

// CookieImportOptions 保存 Cookie 导入参数，Cookies 为 Cookie Header、Playwright storage-state.json、浏览器导出的 JSON 或 Netscape cookies.txt
type CookieImportOptions struct {
	Cookies string
	ID      string
	Output  string
	// Proxy 是写入账号的固定代理，RequestProxy 是没有固定代理时验证请求使用的代理
	Proxy        string
	RequestProxy string
	// AuthUser 是目标账号在浏览器多账号登录中的序号，即官网地址 /u/N 中的 N
	AuthUser int
	// ExpectedEmail 是就地更新账号时核对的原账号邮箱，空值时按原状态文件中的邮箱或账号 ID 匹配
	ExpectedEmail string
	// TargetPath 是就地更新已有账号时的原状态文件路径，非空时保留原账号 ID 并直接覆盖该路径
	TargetPath string
}

// Chrome 是一次读取的本机 Chrome 账号，多次导入共用账号发现结果与 App-Bound 主密钥
type Chrome struct {
	root     string
	accounts []Account
	// masterKey 在首次导入时读取 App-Bound v20 主密钥
	masterKey func() ([]byte, error)
}

// OpenChrome 发现 chromeRoot 中的 Google 账号
func OpenChrome(chromeRoot string) (*Chrome, error) {
	accounts, err := Discover(chromeRoot)
	if err != nil {
		return nil, err
	}
	return &Chrome{
		root: chromeRoot, accounts: accounts,
		masterKey: sync.OnceValues(func() ([]byte, error) { return retrieveV20Key(chromeRoot) }),
	}, nil
}

// Accounts 返回发现的账号
func (c *Chrome) Accounts() []Account {
	return c.accounts
}

// Refresh 使用已保存的 OAuth 续签材料，以账号绑定的 Chrome 主版本 chrome 与 Accept-Language language 重新签发 Google Cookie，并返回响应登记的 DBSC 会话
func Refresh(ctx context.Context, material auth.OAuthMaterial, chrome int, language string, proxy string) ([]gemini.Cookie, *auth.BoundSession, error) {
	cookies, bound, err := fetchGoogleCookies(ctx, browserIdentity{chrome: chrome, language: language}, material.GaiaID, material.RefreshToken, material.WrappedBindingKey, proxy)
	if err != nil {
		return nil, nil, err
	}
	return auth.GeminiCookies(toStorageCookies(cookies)), bound, nil
}

// ImportCookies 从 Cookie 文本生成账号状态，返回状态文件路径与模型数；ID 留空时在验证通过后按首页邮箱自动生成
func ImportCookies(ctx context.Context, options CookieImportOptions) (string, int, error) {
	id := ""
	if strings.TrimSpace(options.ID) != "" {
		id = AccountID(options.ID)
		if id == "" {
			return "", 0, fmt.Errorf("id 必须包含英文字母或数字")
		}
	}
	if options.AuthUser < 0 {
		return "", 0, fmt.Errorf("authuser 不能为负数")
	}
	cookies, err := parseCookies(options.Cookies)
	if err != nil {
		return "", 0, err
	}
	path := ""
	if id != "" {
		path = filepath.Join(options.Output, id, storageFileName)
	}
	metadata, requestProxy, err := importIdentity(path, auth.Metadata{
		ID: id, Proxy: options.Proxy, Source: auth.ImportSource{Browser: "cookie-header"},
		Language: defaultImportLanguage, AuthUser: options.AuthUser,
	}, options.RequestProxy)
	if err != nil {
		return "", 0, err
	}
	pending := pendingImport{state: auth.StorageState{Cookies: cookies, Metadata: metadata}, path: path, output: options.Output, requestProxy: requestProxy}
	paths, modelCount, err := validateAndWriteImport(ctx, pending)
	if err != nil {
		return "", 0, withMissingCookieHint(cookies, err)
	}
	return paths[0], modelCount, nil
}

// UpdateAccountCookies 按原账号邮箱在粘贴的 Cookie 中匹配会话（多账号 Cookie 逐个序号核对），命中后更新账号状态并保留原有代理与设置，不匹配时原文件不动；TargetPath 非空时直接覆盖原路径并保留原账号 ID
func UpdateAccountCookies(ctx context.Context, options CookieImportOptions) (string, int, error) {
	id := strings.TrimSpace(options.ID)
	path := strings.TrimSpace(options.TargetPath)
	if path == "" {
		id = AccountID(id)
		if id == "" {
			return "", 0, fmt.Errorf("id 必须包含英文字母或数字")
		}
		path = filepath.Join(options.Output, id, storageFileName)
	} else if id == "" {
		return "", 0, fmt.Errorf("id 必须包含英文字母或数字")
	}
	cookies, err := parseCookies(options.Cookies)
	if err != nil {
		return "", 0, err
	}
	metadata, requestProxy, err := importIdentity(path, auth.Metadata{
		ID: id, Proxy: options.Proxy, Source: auth.ImportSource{Browser: "cookie-header"},
		Language: defaultImportLanguage,
	}, options.RequestProxy)
	if err != nil {
		return "", 0, err
	}
	expectedEmail := strings.ToLower(strings.TrimSpace(cmp.Or(options.ExpectedEmail, metadata.Email)))
	var seenEmails []string
	for authUser := range maxCookieAuthUsers {
		sessionCookies := append([]auth.StateCookie(nil), cookies...)
		source := gemini.AccountSource{
			ID: id, Cookies: auth.GeminiCookies(sessionCookies),
			Language: metadata.Language, AuthUser: authUser, Chrome: gemini.ChromeVersion(id),
			DisableTelemetry: true,
			Save: func(updated []gemini.Cookie) error {
				sessionCookies = auth.StateCookies(updated)
				return nil
			},
		}
		client, err := newValidationClient(source, requestProxy)
		if err != nil {
			return "", 0, fmt.Errorf("验证账号 %s: %w", id, err)
		}
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = client.Init(attempt)
		foundEmail := strings.ToLower(strings.TrimSpace(client.Email()))
		matched := err == nil && foundEmail != "" && ((expectedEmail != "" && foundEmail == expectedEmail) || (expectedEmail == "" && AccountID(foundEmail) == id))
		if matched {
			if _, usageErr := client.FetchUsage(attempt); usageErr != nil && !errors.Is(usageErr, gemini.ErrUsageUnavailable) {
				err = usageErr
			}
			cancel()
			modelCount := len(client.Models())
			client.CloseIdleConnections()
			if err != nil {
				return "", 0, fmt.Errorf("验证账号 %s: %w", id, withMissingCookieHint(cookies, withImportProxyHint(requestProxy, err)))
			}
			metadata.AuthUser = authUser
			metadata.Email = foundEmail
			file, err := auth.New(path, auth.StorageState{Cookies: sessionCookies, Metadata: metadata})
			if err != nil {
				return "", 0, err
			}
			if err := file.Write(); err != nil {
				return "", 0, err
			}
			return file.Path(), modelCount, nil
		}
		cancel()
		client.CloseIdleConnections()
		if authUser > 0 && (err != nil || foundEmail == "" || slices.Contains(seenEmails, foundEmail)) {
			break
		}
		if err != nil {
			return "", 0, fmt.Errorf("验证账号 %s: %w", id, withMissingCookieHint(cookies, withImportProxyHint(requestProxy, err)))
		}
		if foundEmail != "" {
			seenEmails = append(seenEmails, foundEmail)
		}
	}
	return "", 0, fmt.Errorf("这份 Cookie 不属于 %s", cmp.Or(expectedEmail, id))
}

// PrepareAccount 为单个选中账号完成 OAuthMultilogin 签发 Cookie，不做首页校验或落盘
func (c *Chrome) PrepareAccount(ctx context.Context, options ImportOptions) (PreparedImport, error) {
	selected, err := selectAccounts(c.accounts, options.Profiles, options.Emails)
	if err != nil {
		return PreparedImport{}, err
	}
	if len(selected) != 1 {
		return PreparedImport{}, fmt.Errorf("预期选择 1 个账号，实际 %d 个", len(selected))
	}
	if _, err := c.masterKey(); err != nil {
		return PreparedImport{}, err
	}
	item, err := c.importAccount(ctx, selected[0], options)
	if err != nil {
		return PreparedImport{}, fmt.Errorf("导入 %s: %w", selected[0].Email, err)
	}
	return PreparedImport{State: item.state, Path: item.path, RequestProxy: item.requestProxy}, nil
}

// Import 用 OAuth 续签材料为选中的账号并发生成并验证协议账号状态，全部通过后写入磁盘，返回各状态文件的路径与模型数
func (c *Chrome) Import(ctx context.Context, options ImportOptions) ([]string, int, error) {
	selected, err := selectAccounts(c.accounts, options.Profiles, options.Emails)
	if err != nil {
		return nil, 0, err
	}
	if len(selected) == 0 {
		return nil, 0, fmt.Errorf("没有选择要导入的账号")
	}
	if _, err := c.masterKey(); err != nil {
		return nil, 0, err
	}
	type importedItem struct {
		pending pendingImport
		models  []string
	}
	imported, err := runBounded(ctx, len(selected), func(workCtx context.Context, index int) (importedItem, error) {
		account := selected[index]
		item, impErr := c.importAccount(workCtx, account, options)
		if impErr != nil {
			return importedItem{}, fmt.Errorf("导入 %s: %w", account.Email, impErr)
		}
		models, valErr := validatePendingItem(workCtx, &item)
		if valErr != nil {
			return importedItem{}, valErr
		}
		return importedItem{pending: item, models: models}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	pending := make([]pendingImport, len(imported))
	modelSets := make([][]string, len(imported))
	for index, item := range imported {
		pending[index] = item.pending
		modelSets[index] = item.models
	}
	return writeValidatedImports(pending, modelSets)
}

func runBounded[T any](ctx context.Context, count int, fn func(context.Context, int) (T, error)) ([]T, error) {
	results := make([]T, count)
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(err, context.Canceled)) {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}
	jobs := make(chan int, count)
	for index := range count {
		jobs <- index
	}
	close(jobs)
	var group sync.WaitGroup
	for range min(MaxImportConcurrency, count) {
		group.Go(func() {
			for index := range jobs {
				if workCtx.Err() != nil {
					return
				}
				result, err := fn(workCtx, index)
				if err != nil {
					recordErr(err)
					return
				}
				results[index] = result
			}
		})
	}
	group.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func selectAccounts(accounts []Account, profiles []string, emails []string) ([]Account, error) {
	requestedProfiles := normalizedSet(profiles)
	requestedEmails := normalizedSet(emails)
	selected := make([]Account, 0, len(accounts))
	foundProfiles := make(map[string]struct{})
	foundEmails := make(map[string]struct{})
	for _, account := range accounts {
		profile := strings.ToLower(strings.TrimSpace(account.Profile))
		email := strings.ToLower(strings.TrimSpace(account.Email))
		_, profileMatch := requestedProfiles[profile]
		_, emailMatch := requestedEmails[email]
		if !profileMatch && !emailMatch {
			continue
		}
		if !account.Importable {
			return nil, fmt.Errorf("%s %s 缺少可导入的 OAuth 认证材料", account.Profile, account.Email)
		}
		foundProfiles[profile] = struct{}{}
		if _, exists := foundEmails[email]; exists {
			continue
		}
		selected = append(selected, account)
		foundEmails[email] = struct{}{}
	}
	if missing := missingValues(requestedProfiles, foundProfiles); len(missing) != 0 {
		return nil, fmt.Errorf("找不到 Chrome Profile: %s", strings.Join(missing, ", "))
	}
	if missing := missingValues(requestedEmails, foundEmails); len(missing) != 0 {
		return nil, fmt.Errorf("找不到 Chrome 账号: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}

func normalizedSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			result[value] = struct{}{}
		}
	}
	return result
}

func missingValues(requested map[string]struct{}, found map[string]struct{}) []string {
	missing := make([]string, 0)
	for value := range requested {
		if _, ok := found[value]; !ok {
			missing = append(missing, value)
		}
	}
	sort.Strings(missing)
	return missing
}

// importIdentity 返回写入 path 的账号身份与导入请求使用的代理：账号已导入过时沿用它的停用标记、配对续签摘要与未重新填写的固定代理
func importIdentity(path string, metadata auth.Metadata, fallback string) (auth.Metadata, string, error) {
	metadata.Proxy = strings.TrimSpace(metadata.Proxy)
	if path != "" {
		metadata = auth.Inherit(path, metadata)
	}
	fixed, requestProxy, err := importProxies(metadata.Proxy, fallback)
	metadata.Proxy = fixed
	return metadata, requestProxy, err
}

// importProxies 校验导入时填写的账号代理，返回写入账号的固定代理与导入请求使用的代理：direct 为直连，未填写时使用 fallback
func importProxies(proxy string, fallback string) (string, string, error) {
	proxy = strings.TrimSpace(proxy)
	if proxy == proxypool.Direct {
		return proxy, "", nil
	}
	fixed, err := ValidateProxy(proxy)
	if err != nil {
		return "", "", err
	}
	return fixed, cmp.Or(fixed, fallback), nil
}

// withImportProxyHint 在导入遇到网络连接或超时失败时为容器内的环回代理附加排障说明
func withImportProxyHint(proxyURL string, err error) error {
	if errors.Is(err, gemini.ErrTransport) || errors.Is(err, context.DeadlineExceeded) {
		return proxypool.WithLoopbackHint(proxyURL, err)
	}
	return err
}

// ValidateProxy 校验 HTTP、HTTPS、SOCKS4 或 SOCKS5 代理 URL 并返回去掉空白的值
func ValidateProxy(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return "", fmt.Errorf("proxy 必须是 http、https、socks4、socks4a、socks5 或 socks5h URL")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks4", "socks4a", "socks5", "socks5h":
		return value, nil
	default:
		return "", fmt.Errorf("proxy 必须是 http、https、socks4、socks4a、socks5 或 socks5h URL")
	}
}

func decryptV20Token(masterKey []byte, encrypted []byte) (string, error) {
	if len(encrypted) < 3+12+16 || string(encrypted[:3]) != "v20" {
		return "", fmt.Errorf("refresh token 密文版本不是 v20")
	}
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return "", fmt.Errorf("创建 AES 解密器: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("创建 GCM 解密器: %w", err)
	}
	plaintext, err := gcm.Open(nil, encrypted[3:15], encrypted[15:], nil)
	if err != nil {
		return "", fmt.Errorf("refresh token 解密失败")
	}
	return string(plaintext), nil
}

// importAccount 为一个账号签发 Cookie 并组成待验证的认证状态
func (c *Chrome) importAccount(ctx context.Context, account Account, options ImportOptions) (pendingImport, error) {
	id := AccountID(account.Email)
	path := filepath.Join(options.Output, id, storageFileName)
	metadata, requestProxy, err := importIdentity(path, auth.Metadata{
		ID: id, Proxy: options.Proxy, Source: auth.ImportSource{Browser: "chrome", Profile: account.Profile},
	}, options.RequestProxy)
	if err != nil {
		return pendingImport{}, err
	}
	masterKey, err := c.masterKey()
	if err != nil {
		return pendingImport{}, err
	}
	token, err := decryptV20Token(masterKey, account.token.encryptedToken)
	if err != nil {
		return pendingImport{}, err
	}
	if account.acceptLanguage != "" {
		metadata.Language = account.acceptLanguage
	} else if metadata.Language, err = readProfileLanguage(c.root, account.Profile); err != nil {
		return pendingImport{}, err
	}
	cookies, bound, err := fetchGoogleCookies(ctx, browserIdentity{chrome: gemini.ChromeVersion(id), language: metadata.Language}, account.GaiaID, token, account.token.bindingKey, requestProxy)
	if err != nil {
		return pendingImport{}, withImportProxyHint(requestProxy, err)
	}
	metadata.OAuth = &auth.OAuthMaterial{GaiaID: account.GaiaID, RefreshToken: token, WrappedBindingKey: account.token.bindingKey}
	metadata.BoundSession = bound
	state := auth.StorageState{Cookies: toStorageCookies(cookies), Metadata: metadata}
	return pendingImport{state: state, path: path, requestProxy: requestProxy}, nil
}

// validationClient 是导入与发现验证账号时使用的最小客户端接口，便于离线测试替换上游
type validationClient interface {
	Init(context.Context) error
	FetchUsage(context.Context) (gemini.UsageInfo, error)
	Email() string
	Models() []gemini.Model
	CloseIdleConnections()
}

var newValidationClient = func(source gemini.AccountSource, proxyURL string) (validationClient, error) {
	return gemini.NewClient(source, proxyURL, false)
}

// validatePendingItem 以首页、模型目录与用量请求验证单个账号并返回其模型 ID 列表
func validatePendingItem(ctx context.Context, item *pendingImport) ([]string, error) {
	sourceID := cmp.Or(item.state.Metadata.ID, "cookie")
	source := gemini.AccountSource{
		ID: sourceID, Cookies: auth.GeminiCookies(item.state.Cookies),
		Language: item.state.Metadata.Language, AuthUser: item.state.Metadata.AuthUser, Chrome: gemini.ChromeVersion(sourceID),
		DisableTelemetry: true,
		Save: func(cookies []gemini.Cookie) error {
			item.state.Cookies = auth.StateCookies(cookies)
			return nil
		},
	}
	client, err := newValidationClient(source, item.requestProxy)
	if err != nil {
		return nil, fmt.Errorf("验证账号 %s: %w", sourceID, err)
	}
	accountContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = client.Init(accountContext)
	if err == nil {
		if _, usageErr := client.FetchUsage(accountContext); usageErr != nil && !errors.Is(usageErr, gemini.ErrUsageUnavailable) {
			err = usageErr
		}
	}
	cancel()
	email := client.Email()
	models := client.Models()
	client.CloseIdleConnections()
	if err != nil {
		return nil, fmt.Errorf("验证账号 %s: %w", sourceID, withImportProxyHint(item.requestProxy, err))
	}
	if trimmed := strings.ToLower(strings.TrimSpace(email)); trimmed != "" {
		item.state.Metadata.Email = trimmed
	}
	if item.state.Metadata.ID == "" {
		id := AccountID(email)
		if id == "" {
			return nil, fmt.Errorf("未从首页识别到账号邮箱，请通过 --id 指定账号名称")
		}
		item.state.Metadata.ID = id
		item.path = filepath.Join(item.output, id, storageFileName)
		item.state.Metadata = auth.Inherit(item.path, item.state.Metadata)
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids, nil
}

func writeValidatedImports(pending []pendingImport, modelSets [][]string) ([]string, int, error) {
	models := make(map[string]struct{})
	for _, set := range modelSets {
		for _, id := range set {
			models[id] = struct{}{}
		}
	}
	paths := make([]string, len(pending))
	for index, item := range pending {
		file, err := auth.New(item.path, item.state)
		if err != nil {
			return nil, 0, err
		}
		if err := file.Write(); err != nil {
			return nil, 0, err
		}
		paths[index] = file.Path()
	}
	return paths, len(models), nil
}

// validateAndWriteImport 以首页、模型目录与用量请求验证单个账号，通过后写入认证状态
func validateAndWriteImport(ctx context.Context, item pendingImport) ([]string, int, error) {
	ids, err := validatePendingItem(ctx, &item)
	if err != nil {
		return nil, 0, err
	}
	return writeValidatedImports([]pendingImport{item}, [][]string{ids})
}

// AccountID 返回邮箱对应的账号 ID
func AccountID(email string) string {
	return strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(strings.TrimSpace(email)), "-"), "-")
}

func toStorageCookies(cookies []multiloginCookie) []auth.StateCookie {
	now := time.Now()
	result := make([]auth.StateCookie, 0, len(cookies))
	for _, cookie := range cookies {
		domain := cookie.Domain
		if domain == "" && cookie.Host != "" && !strings.HasPrefix(cookie.Host, ".") {
			domain = cookie.Host
		}
		lifetime := time.Duration(0)
		if cookie.MaxAge != nil {
			lifetime = time.Duration(*cookie.MaxAge * float64(time.Second))
			if lifetime > maxCookieAge {
				lifetime = maxCookieAge
			}
		}
		path := cookie.Path
		if path == "" {
			path = "/"
		}
		result = append(result, auth.StateCookie{
			Name: cookie.Name, Value: cookie.Value, Domain: domain, Path: path,
			Expires:  float64(now.Add(lifetime).UnixNano()) / 1e9,
			HTTPOnly: cookie.IsHTTPOnly, Secure: cookie.IsSecure, SameSite: sameSiteName(cookie.SameSite),
		})
	}
	return result
}
