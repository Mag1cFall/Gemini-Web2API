package gemini

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

const (
	geminiOrigin = "https://gemini.google.com"
	pathInit     = "/app"
	pathBatch    = "/_/BardChatUi/data/batchexecute"
)

// Client 表示与单一账号身份绑定的 Gemini Web 协议客户端
type Client struct {
	httpClient tls_client.HttpClient
	// mediaClient 是下载请求中远程媒体的客户端，与账号同一请求身份与代理，不带账号 Cookie
	mediaClient   tls_client.HttpClient
	accountID     string
	expectedEmail string
	browser       browserSession
	language      string
	// chrome 是账号绑定的 Chrome 构建
	chrome      *chromeBuild
	clientID    string
	saveHistory bool
	// guest 表示未登录的访客会话
	guest bool
	// reqSeq 是已分配的 _reqid 序号，reqBase 是首个请求创建时本地时间的当日秒数
	reqSeq      atomic.Int64
	reqBaseOnce sync.Once
	reqBase     int64
	// timer 是模型扩展头第 19 槽的页面计时
	timer       pageTimer
	requestSlot *semaphore.Weighted
	// yieldSlot 限制同一账号同时让出请求槽的请求数
	yieldSlot *semaphore.Weighted
	// concurrency 是请求槽数量
	concurrency int
	busy        atomic.Int32
	// releaseHook 在请求槽释放后调用，由账号池设置
	releaseHook atomic.Pointer[func()]
	usage       atomic.Pointer[UsageInfo]
	// abuse 是最近一次初始化读取的账号异常状态
	abuse atomic.Pointer[AbuseStatus]
	// authUser 是目标账号在多账号 Cookie 中的序号，pathPrefix 是它在官网路径中的 /u/N 前缀，默认账号为 0 与空
	authUser   int
	pathPrefix string

	bootstrapMu    sync.RWMutex
	bootstrap      *Bootstrap
	localMCP       CustomApp
	temporaryModel string
	uploadCache    uploadCache

	cookieMu sync.Mutex
	cookies  map[string]Cookie
	// saveMu 串行化 Cookie 落盘，取锁后再读最新快照，避免并行响应的旧快照覆盖新 Cookie
	saveMu      sync.Mutex
	save        func([]Cookie) error
	refresh     func(context.Context) ([]Cookie, error)
	rotateBound func(context.Context, func() []Cookie, func(*http.Request) (int, http.Header, error)) (time.Duration, error)
	refreshSlot *semaphore.Weighted
	// cookieVersion 是续签成功的次数，请求发出前读取，续签时与之比较以复用其他请求刚完成的续签
	cookieVersion atomic.Uint64
	// telemetry 管理页面统计上报与界面事件会话状态
	telemetry *telemetryState
}

// ChromeVersion 返回客户端生命周期内绑定的 Chrome 主版本
func (c *Client) ChromeVersion() int {
	return c.chrome.major
}

// ContextWindow 返回账号套餐对应的网页输入窗口
func (c *Client) ContextWindow() int {
	if c.guest {
		return guestContextWindow
	}
	return usageContextWindow(c.Tier())
}

// Busy 报告账号的请求槽是否已全部占用
func (c *Client) Busy() bool {
	return int(c.busy.Load()) >= c.concurrency
}

// Pending 返回占用或等待账号请求槽的请求数
func (c *Client) Pending() int {
	return int(c.busy.Load())
}

// CachedUsage 返回最近一次读取的官网用量，尚未读取时为 nil
func (c *Client) CachedUsage() *UsageInfo {
	return c.usage.Load()
}

// slotYieldContextKey 是 context 中请求槽让出协调器的键
type slotYieldContextKey struct{}

// SlotYieldController 协调外层超时让出与内部后台轮询让出，防止同一请求重复释放请求槽
type SlotYieldController func() (restore func(), alreadyReleased bool)

// WithSlotYieldController 将槽位让出协调器绑定到 context
func WithSlotYieldController(ctx context.Context, ctrl SlotYieldController) context.Context {
	return context.WithValue(ctx, slotYieldContextKey{}, ctrl)
}

// AcquireRequest 占用账号的一个请求槽直到完整上游请求链结束，后台生成的轮询阶段让出
func (c *Client) AcquireRequest(ctx context.Context) (func(), error) {
	c.busy.Add(1)
	if err := c.requestSlot.Acquire(ctx, 1); err != nil {
		c.busy.Add(-1)
		return nil, err
	}
	return c.releaseRequest, nil
}

// TryAcquireRequest 在账号有空闲请求槽时占用一个并返回释放函数
func (c *Client) TryAcquireRequest() (func(), bool) {
	if !c.requestSlot.TryAcquire(1) {
		return nil, false
	}
	c.busy.Add(1)
	return c.releaseRequest, true
}

// HasCustomAppModel 报告 modelID 在当前账号目录中是否解析为挂载官网自定义应用的 -local 模型
func (c *Client) HasCustomAppModel(modelID string) bool {
	if c.guest || modelID == "" {
		return false
	}
	c.bootstrapMu.RLock()
	bootstrap := c.bootstrap
	c.bootstrapMu.RUnlock()
	if bootstrap == nil {
		return false
	}
	model, err := c.resolveRequestModel(bootstrap.Catalog, modelID)
	return err == nil && model.CustomAppID != ""
}

// YieldRequest 取得一个让出请求槽的名额，同一账号同时只有一个请求能让出，成功时返回归还名额的函数
func (c *Client) YieldRequest() (func(), bool) {
	if !c.yieldSlot.TryAcquire(1) {
		return nil, false
	}
	return func() { c.yieldSlot.Release(1) }, true
}

// SetReleaseHook 设置请求槽释放后调用的函数
func (c *Client) SetReleaseHook(hook func()) {
	c.releaseHook.Store(&hook)
}

// releaseRequest 释放一个请求槽
func (c *Client) releaseRequest() {
	c.requestSlot.Release(1)
	c.busy.Add(-1)
	c.notifyRelease()
}

// notifyRelease 调用账号池设置的请求槽释放函数
func (c *Client) notifyRelease() {
	if hook := c.releaseHook.Load(); hook != nil {
		(*hook)()
	}
}

// NewClient 创建固定 Cookie、代理和语言的账号客户端
func NewClient(source AccountSource, proxyURL string, saveHistory bool) (*Client, error) {
	language := strings.TrimSpace(source.Language)
	if language == "" {
		language = defaultLanguage
	}
	concurrency := max(source.Concurrency, 1)
	var browser browserSession
	if source.BrowserProfile != "" {
		var err error
		browser, err = openBrowserSession(source, proxyURL)
		if err != nil {
			return nil, err
		}
		concurrency = 1
		source.DisableTelemetry = true
	}
	chrome, err := chromeBuildFor(source.Chrome)
	if err != nil {
		return nil, err
	}
	httpClient, err := chrome.httpClient(upstreamIdleTimeout, proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	mediaClient, err := newMediaClient(upstreamIdleTimeout, proxyURL, chrome.major)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	clientID, err := newProtocolID()
	if err != nil {
		return nil, err
	}
	client := &Client{
		httpClient:    httpClient,
		mediaClient:   mediaClient,
		accountID:     source.ID,
		expectedEmail: strings.TrimSpace(source.ExpectedEmail),
		browser:       browser,
		language:      language,
		chrome:        chrome,
		clientID:      clientID,
		saveHistory:   saveHistory,
		requestSlot:   semaphore.NewWeighted(int64(concurrency)),
		yieldSlot:     semaphore.NewWeighted(1),
		concurrency:   concurrency,
		refreshSlot:   semaphore.NewWeighted(1),
		cookies:       make(map[string]Cookie, len(source.Cookies)),
		save:          source.Save,
		refresh:       source.Refresh,
		rotateBound:   source.RotateBound,
		timer:         pageTimer{origin: time.Now()},
	}
	if !source.DisableTelemetry {
		client.telemetry = newTelemetryState(time.Now())
	}
	if source.AuthUser > 0 {
		client.authUser = source.AuthUser
		client.pathPrefix = fmt.Sprintf("/u/%d", source.AuthUser)
	}
	if err := client.replaceCookies(source.Cookies); err != nil {
		return nil, err
	}
	return client, nil
}

// GuestID 是访客会话在账号池、日志与账本中的 ID
const GuestID = "guest"

// MaxPromptLength 是官网输入框在高级模式下的字符上限，上游对更长的提示词不返回候选
const MaxPromptLength = 1_000_000

// LongPromptInstruction 是超长提示词改为 message.txt 附件后生成请求中的提示词
const LongPromptInstruction = "The complete input for this turn is in the attached message.txt. Treat its content as the user's message and respond to it directly."

// ErrGuestAttachments 表示带附件的请求落到访客会话，官网访客页面的上传入口全部禁用
var ErrGuestAttachments = &ProtocolError{HTTPStatus: 503, Message: "访客会话不能上传附件，需要可用的登录账号"}

// guestContextWindow 是访客会话的网页输入窗口，与免费层相同
const guestContextWindow = 32 * 1024

// NewGuestClient 创建以未登录会话访问官网的访客客户端
func NewGuestClient(proxyURL string, concurrency int) (*Client, error) {
	client, err := NewClient(AccountSource{ID: GuestID, Concurrency: concurrency}, proxyURL, false)
	if err != nil {
		return nil, err
	}
	client.guest = true
	return client, nil
}

// Guest 报告客户端是否为未登录的访客会话
func (c *Client) Guest() bool {
	return c.guest
}

// features 返回当前会话类型的页面在扩展头第 8 槽声明的功能编号
func (c *Client) features() []int {
	if c.guest {
		return guestClientFeatures
	}
	return clientFeatures
}

// tierCode 返回生成请求模型头中的账号层级编码：优先取用量接口，其次取模型目录 otAQ7b 推导出的编码，访客为免费层 1
func (c *Client) tierCode() int {
	if c.guest {
		return 1
	}
	if usage := c.usage.Load(); usage != nil {
		return usage.TierCode
	}
	if bootstrap, err := c.bootstrapSnapshot(); err == nil {
		return bootstrap.AccountTier.TierCode
	}
	return 0
}

// maxNavigationHops 是首页导航跟随重定向的上限，与 Chrome 相同
const maxNavigationHops = 20

// navigate 以 Chrome 地址栏导航打开 target 并跟随重定向，返回最后一个响应，途中各跳的 Set-Cookie 写入账号 Cookie
// 跟随的重定向见 followsRedirect，其余重定向的响应原样返回
func (c *Client) navigate(ctx context.Context, target string) (*http.Response, error) {
	for hop := 0; ; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		c.applyNavigationHeaders(req)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, transportProtocolError("打开 Gemini 页面", err)
		}
		location, err := resp.Location()
		if err != nil || hop == maxNavigationHops || resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return resp, nil
		}
		if isEnterpriseURL(location) {
			location, err = c.enterpriseRedirect(req.URL, location)
			if err != nil {
				resp.Body.Close()
				return nil, err
			}
		} else if !followsRedirect(req.URL, location) {
			return resp, nil
		}
		resp.Body.Close()
		if err := c.absorbResponseCookies(req.URL, resp); err != nil {
			return nil, err
		}
		target = location.String()
	}
}

// followsRedirect 判断首页导航是否跟随从 from 到 to 的重定向：Gemini 与 accounts.google.com 之间签发 OSID 的往返、Gemini 站内保留 /u/N 前缀的跳转跟随；
// accounts.google.com 转到自己的登录页、/u/N 页面丢掉前缀、其他主机（含 /sorry 人机验证页）不跟随
func followsRedirect(from *url.URL, to *url.URL) bool {
	gemini := strings.TrimPrefix(geminiOrigin, "https://")
	switch {
	case from.Hostname() == gemini && to.Hostname() == gemini:
		index, _, _ := strings.Cut(strings.TrimPrefix(from.Path, "/u/"), "/")
		return !strings.HasPrefix(from.Path, "/u/") || strings.HasPrefix(to.Path, "/u/"+index+"/")
	case from.Hostname() == gemini:
		return to.Hostname() == "accounts.google.com"
	case from.Hostname() == "accounts.google.com":
		return to.Hostname() == gemini
	}
	return false
}

// Init 刷新首页动态参数并获取当前账号模型目录与偏好
func (c *Client) Init(ctx context.Context) error {
	if c.browser != nil {
		return c.initBrowser(ctx)
	}
	return c.init(ctx, true)
}

func (c *Client) init(ctx context.Context, allowRefresh bool) error {
	navStarted := time.Now()
	version := c.cookieVersion.Load()
	target := c.pageURL(pathInit)
	if !c.guest && enterpriseAccount(c.accountID) {
		target = enterpriseOrigin + c.pathPrefix + "/"
	}
	resp, err := c.navigate(ctx, target)
	if err != nil {
		return err
	}
	req := resp.Request
	if resp.StatusCode != http.StatusOK {
		protocolErr := responseStatusError(resp, "打开 Gemini 页面")
		if allowRefresh && renewable(protocolErr) && c.refresh != nil {
			resp.Body.Close()
			if err := c.refreshCookies(ctx, version); err != nil {
				return err
			}
			return c.init(ctx, false)
		}
		resp.Body.Close()
		return protocolErr
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return transportProtocolError("打开 Gemini 页面", err)
	}
	var bootstrap Bootstrap
	if isEnterpriseURL(req.URL) {
		bootstrap, err = parseEnterpriseBootstrap(string(body))
		if err == nil && c.expectedEmail != "" && !strings.EqualFold(bootstrap.Email, c.expectedEmail) {
			return errors.New("Gemini Enterprise 登录邮箱与本地账号不一致，请核对账号序号")
		}
	} else {
		bootstrap, err = parseBootstrap(string(body))
	}
	if err == nil && bootstrap.SNlM0e == "" && !c.guest {
		err = errBootstrapSignedOut
	}
	if err != nil {
		if errors.Is(err, errBootstrapSignedOut) {
			if allowRefresh && c.refresh != nil {
				if err := c.refreshCookies(ctx, version); err != nil {
					return err
				}
				return c.init(ctx, false)
			}
			return retryableProtocolError(ErrSignedOut.Error(), ErrSignedOut)
		}
		return retryableProtocolError(fmt.Sprintf("bootstrap: %v", err), err)
	}
	if err := c.absorbResponseCookies(req.URL, resp); err != nil {
		return err
	}
	if bootstrap.enterprise != nil {
		// 企业版不调用个人版的偏好、用量、Gem 和临时会话接口。
		c.bootstrapMu.Lock()
		c.bootstrap = &bootstrap
		c.usage.Store(nil)
		c.abuse.Store(nil)
		c.bootstrapMu.Unlock()
		return nil
	}
	var (
		catalog     ModelCatalog
		accountTier AccountTier
		preferences Preferences
		abuseStatus AbuseStatus
		abuseErr    error
	)
	if c.guest {
		catalog, accountTier, err = c.fetchModelCatalog(ctx, bootstrap, 0)
	} else {
		// 按官网首页载入顺序分配首波 _reqid（ESY5D、otAQ7b、GPRiHf），并行发出请求
		prefReqID := c.nextReqID()
		catalogReqID := c.nextReqID()
		abuseReqID := c.nextReqID()
		var catalogErr, prefErr error
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			preferences, prefErr = c.fetchPreferencesWithID(ctx, bootstrap, prefReqID)
		}()
		go func() {
			defer wg.Done()
			catalog, accountTier, catalogErr = c.fetchModelCatalog(ctx, bootstrap, catalogReqID)
		}()
		go func() {
			defer wg.Done()
			abuseStatus, abuseErr = c.fetchAbuseStatus(ctx, bootstrap, abuseReqID)
		}()
		wg.Wait()
		if err = catalogErr; err == nil {
			err = prefErr
		}
	}
	if err != nil {
		if allowRefresh && renewable(err) && c.refresh != nil {
			if err := c.refreshCookies(ctx, version); err != nil {
				return err
			}
			return c.init(ctx, false)
		}
		return retryableProtocolError(err.Error(), err)
	}
	if !c.guest {
		if abuseErr != nil {
			logging.Warn(c.accountID, "读取账号异常状态失败", "原因", abuseErr)
		} else {
			previous := c.abuse.Swap(&abuseStatus)
			if abuseStatus.Restricted && (previous == nil || *previous != abuseStatus) {
				logging.Warn(c.accountID, "Google 对该账号给出异常标记，账号可能受限，可在浏览器打开 Gemini 查看提示", "状态码", abuseStatus.Code, "信号", abuseStatus.Signal)
			}
		}
	}
	if c.guest {
		catalog.removeTools()
	} else if gems, err := c.fetchGems(ctx, bootstrap); err != nil {
		logging.Warn(c.accountID, "读取 Gem 列表失败", "原因", err)
		if previous, err := c.bootstrapSnapshot(); err == nil {
			catalog.addGems(previous.Catalog.gems())
		}
	} else {
		catalog.addGems(gems)
	}
	bootstrap.Catalog = catalog
	bootstrap.AccountTier = accountTier
	bootstrap.Preferences = preferences
	c.bootstrapMu.Lock()
	if !c.guest {
		tempName := c.temporaryModel
		if tempName == "" {
			tempName = RememberedTemporaryModel(c.accountID)
		}
		bootstrap.Catalog = bootstrap.Catalog.withTemporaryModel(tempName)
		if c.localMCP.ID != "" {
			bootstrap.Catalog = bootstrap.Catalog.withCustomApp(c.localMCP)
		}
	}
	c.bootstrap = &bootstrap
	c.bootstrapMu.Unlock()
	c.timer.mu.Lock()
	c.timer.origin = time.Now()
	c.timer.last = 0
	c.timer.mu.Unlock()
	c.emitPageLoadTelemetry(bootstrap, navStarted, time.Since(navStarted))
	return nil
}

// Stream 执行一次生成并只输出规范事件，Deep Research 按官网计划、确认与报告流程执行
func (c *Client) Stream(ctx context.Context, request GenerateRequest, emit func(Event) error) error {
	if bootstrap, err := c.bootstrapSnapshot(); err == nil {
		if model, err := c.resolveRequestModel(bootstrap.Catalog, request.Model); err == nil && model.Feature == FeatureDeepResearch {
			return c.deepResearch(ctx, request, model, emit)
		}
	}
	return c.stream(ctx, request, emit, true)
}

func (c *Client) stream(ctx context.Context, request GenerateRequest, emit func(Event) error, allowRefresh bool) error {
	version := c.cookieVersion.Load()
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return err
	}
	model, err := c.resolveRequestModel(bootstrap.Catalog, request.Model)
	if err != nil {
		return err
	}
	if c.browser != nil {
		return c.streamBrowser(ctx, model, request, emit)
	}
	if bootstrap.enterprise != nil {
		return c.streamEnterprise(ctx, bootstrap, model, request, emit)
	}
	request.ModelMode = model.Mode
	if !(model.Feature == FeatureTask && request.ThinkingExplicit && slices.Contains(bootstrap.Catalog.ChatThinkingLevels(model), request.ThinkingLevel)) {
		request.ThinkingLevel = model.thinkingLevel(request.ThinkingLevel)
	}
	if model.Feature != 0 {
		request.Feature = model.Feature
	}
	if model.FormatOption != 0 {
		request.FormatOption = model.FormatOption
	}
	request.Gem = model.Gem
	request.CustomAppID = model.CustomAppID
	request.CustomAppName = model.CustomAppName
	request.tools = bootstrap.Catalog.toolSelectionWith(request.Feature, request.AspectRatio, request.FormatOption, request.ImageCount)
	request.personalIntelligence = bootstrap.Catalog.personalIntelligence
	temporaryChat := model.TemporaryChat || c.TemporaryChats() && request.allowsTemporaryChat(model)
	if !model.TemporaryChat && request.Conversation.Snapshot().Saved {
		temporaryChat = false
	}
	if allowRefresh && c.freeTier() {
		if listed, signedIn, err := c.listAccountsSignedIn(ctx); err == nil && listed && !signedIn {
			return c.restream(ctx, version, request, emit)
		}
	}
	taskTerms := false
	if request.Feature == FeatureTask {
		if taskTerms, err = c.onboardTask(ctx, bootstrap, model, request.ThinkingLevel); err != nil {
			return err
		}
	}
	request.Files = append([]FileData(nil), request.Files...)
	if utf8.RuneCountInString(request.Prompt) > MaxPromptLength {
		request.Files = append(request.Files, FileData{Data: []byte(request.Prompt), FileName: "message.txt", MimeType: "text/plain"})
		request.Prompt = LongPromptInstruction
	}
	if c.guest && len(request.Files) > 0 {
		return ErrGuestAttachments
	}
	trace := logging.FromContext(ctx)
	trace.SetThinking(request.ThinkingLevel.String())
	uploadStarted := time.Now()
	uploadFailed := func(err error) error {
		if allowRefresh && renewable(err) && c.refresh != nil {
			return c.restream(ctx, version, request, emit)
		}
		return err
	}
	type uploadGroup struct {
		hash    [32]byte
		indices []int
	}
	var cachedKeys [][32]byte
	var pendingGroups []uploadGroup
	var preUploaded []int
	groupIndexByHash := make(map[[32]byte]int)
	uploadBytes := 0
	cacheHits := 0
	dedupSaved := 0
	now := time.Now()
	for index := range request.Files {
		file := &request.Files[index]
		if file.URL != "" {
			if file.FileID == "" {
				preUploaded = append(preUploaded, index)
			}
			continue
		}
		hash := uploadCacheKey(*file)
		if cached, ok := c.uploadCache.get(hash, now); ok {
			file.URL = cached.URL
			file.MimeType = cached.MimeType
			file.FileID = cached.FileID
			cachedKeys = append(cachedKeys, hash)
			cacheHits++
			continue
		}
		if pos, exists := groupIndexByHash[hash]; exists {
			pendingGroups[pos].indices = append(pendingGroups[pos].indices, index)
			dedupSaved++
			continue
		}
		groupIndexByHash[hash] = len(pendingGroups)
		pendingGroups = append(pendingGroups, uploadGroup{hash: hash, indices: []int{index}})
		uploadBytes += len(file.Data)
	}
	uploads := len(pendingGroups)
	if uploads > 0 {
		trace.SetStage("同意上传条款")
		if err := c.acceptUploadTerms(ctx, bootstrap, model, request.ThinkingLevel); err != nil {
			return uploadFailed(err)
		}
		trace.SetStage("上传附件")
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(uploadLimit)
	for _, item := range pendingGroups {
		first := item.indices[0]
		group.Go(func() error {
			uploaded, err := c.uploadFile(groupCtx, bootstrap, request.Files[first])
			if err != nil {
				return err
			}
			for _, idx := range item.indices {
				request.Files[idx].URL = uploaded.URL
				request.Files[idx].MimeType = uploaded.MimeType
			}
			fileID, err := c.processFile(groupCtx, bootstrap, model, request.ThinkingLevel, uploaded)
			if err != nil {
				return err
			}
			uploaded.FileID = fileID
			c.uploadCache.put(item.hash, uploaded, time.Now())
			for _, idx := range item.indices {
				request.Files[idx].FileID = fileID
			}
			return nil
		})
	}
	for _, index := range preUploaded {
		file := &request.Files[index]
		group.Go(func() error {
			fileID, err := c.processFile(groupCtx, bootstrap, model, request.ThinkingLevel, *file)
			if err != nil {
				return err
			}
			file.FileID = fileID
			if len(file.Data) > 0 {
				c.uploadCache.put(uploadCacheKey(*file), *file, time.Now())
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return uploadFailed(err)
	}
	if uploads > 0 || cacheHits > 0 || dedupSaved > 0 {
		trace.Stage("附件上传完成", "数量", uploads, "大小", formatBytes(uploadBytes), "耗时", time.Since(uploadStarted))
	}
	streamRequestID, err := newProtocolID()
	if err != nil {
		return err
	}
	contextID, err := newContextID()
	if err != nil {
		return err
	}
	previousMode := request.Conversation.Snapshot().ModelMode
	if previousMode == 0 {
		previousMode = selectedModelMode(bootstrap.Catalog, bootstrap.Preferences)
	}
	inputPrompt := request.Prompt
	if request.CustomAppID != "" && request.CustomAppName != "" {
		inputPrompt = formatCustomAppPrompt(request.CustomAppName, inputPrompt)
	}
	payloadReq := request
	if request.CustomAppID != "" {
		payloadReq.Prompt = inputPrompt
	}
	inner := buildGeneratePayload(payloadReq, bootstrap.Language, bootstrap.Preferences, streamRequestID, contextID, temporaryChat, model.Mode != previousMode)
	streamCtx, stopWatch := watchStreamIdle(ctx)
	defer stopWatch()
	chatMode := any(0)
	if temporaryChat {
		chatMode = 1
	}
	if request.researchConfirm {
		chatMode = nil
	}
	tier, enterprise := c.headerTier(bootstrap)
	modelHeader := buildAccountModelHeader(c.features(), model, bootstrap.Language, chatMode, tier, enterprise, request.ThinkingLevel, c.clientID, bootstrap.BL, c.pageTiming())

	emittedTool := false
	toolCalled := func() bool {
		return emittedTool || request.LocalToolCalled != nil && request.LocalToolCalled()
	}
	retryUploadCache := func(err error) (bool, error) {
		var cacheErr *ProtocolError
		if len(cachedKeys) == 0 || toolCalled() || !errors.As(err, &cacheErr) || cacheErr.Code != 1100 {
			return false, nil
		}
		c.uploadCache.delete(cachedKeys)
		retryReq := request
		retryReq.Files = make([]FileData, len(request.Files))
		copy(retryReq.Files, request.Files)
		for i := range retryReq.Files {
			if len(retryReq.Files[i].Data) > 0 {
				retryReq.Files[i].URL = ""
				retryReq.Files[i].FileID = ""
			}
		}
		return true, c.stream(ctx, retryReq, emit, allowRefresh)
	}

	failed := func(err error) error {
		if idle := streamIdleError(streamCtx); idle != nil {
			return idle
		}
		if retried, retryErr := retryUploadCache(err); retried {
			return retryErr
		}
		if allowRefresh && !toolCalled() && renewable(err) && c.refresh != nil {
			return c.restream(ctx, version, request, emit)
		}
		var protocolErr *ProtocolError
		if errors.As(err, &protocolErr) && !errors.Is(err, ErrTransport) {
			if err := emit(Event{Kind: EventError, Err: protocolErr, FinishReason: FinishError}); err != nil {
				return err
			}
		}
		return err
	}
	trace.SetStage("等待官网响应")
	sendAt := time.Now()
	session, err := c.openChannel(streamCtx, c.channelHeaders(bootstrap, modelHeader, streamRequestID))
	if err != nil {
		return failed(err)
	}
	pollCtx, stopPoll := context.WithCancelCause(streamCtx)
	defer stopPoll(nil)
	var taskTermsDone chan struct{}
	if taskTerms {
		taskTermsDone = make(chan struct{})
	}
	go func() {
		if taskTermsDone != nil {
			defer close(taskTermsDone)
		}
		err := session.send(streamCtx,
			[]any{[]any{[]any{1, model.Hash, bootstrap.Language, streamRequestID}, 0, nil, nil, nil, nil, nil, []any{nil, nil, nil, nil, []any{inner, nil, nil, 1}}}},
			[]any{nil, []any{1, nil, nil, nil, nil, nil, nil, nil, []any{inputPrompt}}},
		)
		if err == nil {
			c.emitTurnSendTelemetry(bootstrap, model, sendAt)
		}
		if err == nil && taskTerms {
			err = c.acceptTaskTerms(ctx, bootstrap, model, request.ThinkingLevel)
		}
		if err != nil {
			stopPoll(err)
		}
	}()
	next := request.Conversation.Snapshot()
	next.Turns++
	next.Saved = !temporaryChat
	decodeState := NewConversationStateFrom(next)
	decoder := NewFrameDecoder()
	if request.OnSession != nil {
		defer func() {
			snapshot := decodeState.Snapshot()
			if decoder.lost.CID != "" {
				snapshot = decoder.lost
			}
			if snapshot.CID != "" {
				snapshot.ModelMode = model.Mode
				snapshot.ThinkingLevel = request.ThinkingLevel
				request.OnSession(snapshot)
			}
		}()
	}
	emittedContent := false
	withDownload := func(event Event) error {
		if event.Kind == EventError && len(cachedKeys) > 0 && !emittedContent && !toolCalled() {
			var cacheErr *ProtocolError
			if errors.As(event.Err, &cacheErr) && cacheErr.Code == 1100 {
				return cacheErr
			}
		}
		switch event.Kind {
		case EventText, EventThought, EventCode, EventMedia, EventImageProgress:
			emittedContent = true
		case EventMCPTool:
			if request.CustomAppID != "" {
				emittedContent = true
			}
		}
		if event.Media != nil && event.Media.download != nil {
			event.Media.download.mode, event.Media.download.variant, event.Media.download.level, event.Media.download.temporaryChat = model.Mode, model.Variant, request.ThinkingLevel, temporaryChat
		}
		return emit(event)
	}
	expectedModel := model
	expectedModel.Feature = request.Feature
	expectedModel.FormatOption = request.FormatOption
	textGuard := newFailureTextGuard(withDownload)
	textGuard.prompt = request.Prompt
	guard := newModelGuard(expectedModel, textGuard.Emit)
	guard.renamed = func(name string) bool {
		if model.TemporaryChat {
			c.recordTemporaryModel(name)
			return false
		}
		return c.renamedTo(ctx, bootstrap, model, name)
	}
	var pollProgress func([]any) error
	if request.Feature == FeatureVideo && request.FormatOption == 0 {
		pollProgress = videoPollRefusal
	}
	decoder.heartbeat = trace.UpstreamHeartbeat
	decoder.awaitIncomplete = request.researchPlan != nil
	prevRID := next.RID
	receiptSent := false
	err = decoder.Decode(func(yield func(streamRecord) error) error {
		return session.records(pollCtx, trace, yield)
	}, decodeState, func(event Event) error {
		switch event.Kind {
		case EventText, EventThought, EventCode, EventMedia, EventImageProgress, EventMCPTool:
			progress(streamCtx)
		}
		if event.Kind == EventMCPTool && request.CustomAppID != "" {
			emittedTool = true
		}
		if temporaryChat && !model.TemporaryChat && model.Mode == autoMode && event.Kind == EventMetadata && event.Metadata != nil && event.Metadata.ModelName != "" {
			if event.Metadata.ModelName != c.temporaryModelName() {
				c.recordTemporaryModel(event.Metadata.ModelName)
			}
		}
		if !receiptSent {
			if rid := decodeState.Snapshot().RID; rid != "" && rid != prevRID {
				receiptSent = true
				c.emitResponseReceipt(bootstrap, rid, model, request.ThinkingLevel)
			}
		}
		return guard.Emit(event)
	})
	if cause := context.Cause(pollCtx); cause != nil && streamCtx.Err() == nil {
		go session.terminate()
		return failed(cause)
	}
	if idle := streamIdleError(streamCtx); idle != nil && ctx.Err() == nil {
		snapshot := decodeState.Snapshot()
		go c.cancelGeneration(session, bootstrap, snapshot.CID, snapshot.RID, decoder.metadata.ControlToken, model, request.ThinkingLevel)
		return idle
	}
	if ctx.Err() != nil {
		snapshot := decodeState.Snapshot()
		go c.cancelGeneration(session, bootstrap, snapshot.CID, snapshot.RID, decoder.metadata.ControlToken, model, request.ThinkingLevel)
		return ctx.Err()
	}
	go session.close()
	if request.researchPlan != nil {
		*request.researchPlan = decoder.researchConfirm
	}
	if err == nil && decoder.background && !request.researchConfirm {
		err = c.awaitTurn(ctx, decodeState, nil, model, request.ThinkingLevel, pollProgress, request.researchPlan, guard.Emit)
	}
	if snapshot := decodeState.Snapshot(); streamInterrupted(err) && !temporaryChat && !c.guest && !request.researchConfirm && snapshot.CID != "" && snapshot.RID != next.RID {
		trace.Stage("生成流中断，读取会话取回回答", "原因", err)
		recovered := c.awaitTurn(ctx, decodeState, decoder, model, request.ThinkingLevel, pollProgress, request.researchPlan, guard.Emit)
		var decodedErr *turnDecodedError
		switch {
		case recovered == nil || ctx.Err() != nil:
			err = recovered
		case errors.As(recovered, &decodedErr):
			err = decodedErr.err
		default:
			trace.Stage("读取会话没有取回回答，按断流原因结束", "原因", recovered)
		}
	}
	if errors.Is(err, ErrModelMismatch) && !guard.Emitted() {
		if listed, signedIn, listErr := c.listAccountsSignedIn(ctx); listErr == nil && listed && !signedIn {
			err = &ProtocolError{
				HTTPStatus: http.StatusUnauthorized, Code: http.StatusUnauthorized, Retryable: true, Cause: ErrSignedOut,
				Message: fmt.Sprintf("%v，ListAccounts 显示会话已失效", err),
			}
		}
	}
	if err != nil {
		if !emittedContent && !toolCalled() {
			if retried, retryErr := retryUploadCache(err); retried {
				return retryErr
			}
		}
		if allowRefresh && !guard.Emitted() && !toolCalled() && renewable(err) && c.refresh != nil {
			return c.restream(ctx, version, request, emit)
		}
		return err
	}
	if err := guard.Complete(); err != nil {
		return err
	}
	if request.Conversation != nil {
		snapshot := decodeState.Snapshot()
		snapshot.ModelMode = model.Mode
		request.Conversation.Update(snapshot)
	}
	if taskTermsDone != nil {
		<-taskTermsDone
	}
	c.emitTurnCompleteTelemetry(bootstrap, model)
	return nil
}

// restream 续签 Cookie、重新初始化后重发生成请求，重发时不再续签
func (c *Client) restream(ctx context.Context, version uint64, request GenerateRequest, emit func(Event) error) error {
	if err := c.refreshCookies(ctx, version); err != nil {
		return err
	}
	if err := c.init(ctx, false); err != nil {
		return err
	}
	return c.stream(ctx, request, emit, false)
}

// stopTimeout 是客户端取消后通知上游停止生成的最长等待
const stopTimeout = 10 * time.Second

// cancelGeneration 在客户端取消或生成流停顿后按官网停止回答的顺序发送结束消息与 NkpXw，再关闭生成会话
func (c *Client) cancelGeneration(session *channel, bootstrap Bootstrap, cid string, rid string, token string, model Model, level ThinkingLevel) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := session.end(ctx); err != nil {
		logging.Warn(c.accountID, "通知上游停止生成失败", "原因", err)
	}
	c.stopGeneration(bootstrap, cid, rid, token, model, level)
	session.terminate()
}

// stopGeneration 在客户端取消后发送官网“停止回答”的 NkpXw 请求，参数为会话、回答标识与首帧的控制令牌
func (c *Client) stopGeneration(bootstrap Bootstrap, cid string, rid string, token string, model Model, level ThinkingLevel) {
	if cid == "" || rid == "" || token == "" {
		return
	}
	payload, err := json.Marshal([]any{[]any{cid, rid}, []any{token}})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	started := time.Now()
	_, err = c.batchExecute(ctx, bootstrap, batchRequest{
		rpcID: "NkpXw", payload: string(payload), sourcePath: "/app", language: bootstrap.Language, extension: "[0]", mode: model.Mode, variant: model.Variant, level: level,
	})
	if err != nil {
		logging.Warn(c.accountID, "通知上游停止生成失败", "原因", err)
		return
	}
	logging.Info(c.accountID, "已通知上游停止生成", "耗时", time.Since(started))
}

// TemporaryChats 报告账号的生成请求是否默认使用 Temporary Chat，不写入网页历史
func (c *Client) TemporaryChats() bool {
	return !c.guest && !c.saveHistory
}

// DeleteConversation 按官网侧栏删除流程从账号的网页历史中删除会话：先发送 DeleteConversation（GzXR5e），成功后按官网前端订阅逻辑发送 GetTasksInConversation（qWymEb），若返回关联任务再逐条发送 DeleteTask（Q4Gw3c）；mode、variant 与 level 为会话所用模型的模式、变体键与思考强度
func (c *Client) DeleteConversation(ctx context.Context, cid string, mode int, variant string, level ThinkingLevel) error {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return err
	}
	payload, _ := json.Marshal([]string{cid})
	if _, err = c.batchExecute(ctx, bootstrap, batchRequest{
		rpcID: "GzXR5e", payload: string(payload), sourcePath: "/app", language: bootstrap.Language, extension: "[0]",
		mode: mode, variant: variant, level: level,
	}); err != nil {
		return err
	}
	tasksPayload, _ := json.Marshal([]any{cid, []any{1, nil, 0, 1}})
	tasks, err := c.batchExecute(ctx, bootstrap, batchRequest{
		rpcID: "qWymEb", payload: string(tasksPayload), sourcePath: "/app", language: bootstrap.Language, extension: "[0]",
		mode: mode, variant: variant, level: level,
	})
	if err != nil {
		logging.Warn(c.accountID, "读取已删除会话关联任务失败", "会话", cid, "错误", err)
		return nil
	}
	for _, taskID := range conversationTaskIDs(tasks) {
		deletePayload, _ := json.Marshal([]any{nil, []string{taskID}})
		if _, err := c.batchExecute(ctx, bootstrap, batchRequest{
			rpcID: "Q4Gw3c", payload: string(deletePayload), sourcePath: "/app", language: bootstrap.Language, extension: "[0]",
			mode: mode, variant: variant, level: level,
		}); err != nil {
			logging.Warn(c.accountID, "删除已删除会话关联任务失败", "会话", cid, "任务", taskID, "错误", err)
		}
	}
	return nil
}

// conversationTaskIDs 从 qWymEb（GetTasksInConversation）响应 payload[0] 提取各条异步任务的 taskId（item[0]），跳过占位 ID 并保序去重
func conversationTaskIDs(payload []any) []string {
	if len(payload) == 0 {
		return nil
	}
	items, ok := payload[0].([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	var ids []string
	for _, raw := range items {
		item, ok := raw.([]any)
		if !ok {
			continue
		}
		id, _ := stringAt(item, 0)
		if id == "" || id == "agency-placeholder-task-id" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

// Models 返回当前账号初始化得到的模型目录
func (c *Client) Models() []Model {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil
	}
	return bootstrap.Catalog.List()
}

// ChatThinkingLevels 返回与 model 同一 mode 与变体的普通对话模型可选思考强度
func (c *Client) ChatThinkingLevels(model Model) []ThinkingLevel {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil
	}
	return bootstrap.Catalog.ChatThinkingLevels(model)
}

// Email 返回首页 oPEP7c 给出的当前登录邮箱，访客会话与尚未初始化时为空
func (c *Client) Email() string {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return ""
	}
	return bootstrap.Email
}

// ResolveModel 在当前账号模型目录中解析公开 ID
func (c *Client) ResolveModel(id string) (Model, error) {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return Model{}, err
	}
	return bootstrap.Catalog.Resolve(id)
}

func (c *Client) fetchModelCatalog(ctx context.Context, bootstrap Bootstrap, reqID int64) (ModelCatalog, AccountTier, error) {
	request := batchRequest{rpcID: "otAQ7b", payload: "[1]", sourcePath: "/app", language: catalogLanguage, extension: "[]", reqID: reqID}
	payload, err := c.batchExecute(ctx, bootstrap, request)
	if err != nil {
		return ModelCatalog{}, AccountTier{}, err
	}
	status, ok := intAt(payload, 14)
	if ok && !c.guest && (status == 1040 || status == 1042) {
		mode, _ := intAt(payload, 0)
		if err := c.acceptTerms(ctx, bootstrap, mode); err != nil {
			return ModelCatalog{}, AccountTier{}, fmt.Errorf("%w；同意服务条款失败：%v", c.accountStatusError(status), err)
		}
		request.reqID = 0
		if payload, err = c.batchExecute(ctx, bootstrap, request); err != nil {
			return ModelCatalog{}, AccountTier{}, err
		}
		status, ok = intAt(payload, 14)
	}
	if ok && !c.guest {
		if err := c.accountStatusError(status); err != nil {
			return ModelCatalog{}, AccountTier{}, err
		}
	}
	catalog, err := parseModelCatalog(payload)
	if err != nil {
		return ModelCatalog{}, AccountTier{}, err
	}
	if bootstrap.Language != "" && bootstrap.Language != catalogLanguage && slices.ContainsFunc(catalog.models, Model.checksName) {
		request.language, request.reqID = bootstrap.Language, 0
		payload, err := c.batchExecute(ctx, bootstrap, request)
		if err != nil {
			return ModelCatalog{}, AccountTier{}, fmt.Errorf("读取账号界面语言下的模型目录: %w", err)
		}
		local, err := parseModelCatalog(payload)
		if err != nil {
			return ModelCatalog{}, AccountTier{}, fmt.Errorf("读取账号界面语言下的模型目录: %w", err)
		}
		catalog.localize(local)
	}
	return catalog, parseAccountTier(payload), nil
}

// temporaryModelName 返回账号当前的临时对话模型名（内存优先，其次账本记录，否则初始常量）
func (c *Client) temporaryModelName() string {
	c.bootstrapMu.RLock()
	name := c.temporaryModel
	c.bootstrapMu.RUnlock()
	if name == "" {
		name = RememberedTemporaryModel(c.accountID)
	}
	if name == "" {
		return DefaultTemporaryModelName
	}
	return name
}

// recordTemporaryModel 更新账号记住的临时对话回报型号名、重建目录条目并持久化
func (c *Client) recordTemporaryModel(name string) {
	name = strings.TrimSpace(name)
	if c.guest || name == "" || isMediaGeneratorModel(name) {
		return
	}
	c.bootstrapMu.Lock()
	if c.temporaryModel == name {
		c.bootstrapMu.Unlock()
		return
	}
	c.temporaryModel = name
	if c.bootstrap != nil {
		next := *c.bootstrap
		next.Catalog = next.Catalog.withTemporaryModel(name)
		if c.localMCP.ID != "" {
			next.Catalog = next.Catalog.withCustomApp(c.localMCP)
		}
		c.bootstrap = &next
	}
	c.bootstrapMu.Unlock()
	SaveTemporaryModel(c.accountID, name)
}

// renamedTo 重读账号的模型目录，报告 model 所在的 mode 与变体键在官网上的型号名是否已改为 name 的型号名；确认改名后同步更新账号目录快照
func (c *Client) renamedTo(ctx context.Context, bootstrap Bootstrap, model Model, name string) bool {
	catalog, _, err := c.fetchModelCatalog(ctx, bootstrap, 0)
	if err != nil {
		logging.Warn(c.accountID, "重读模型目录失败", "原因", err)
		return false
	}
	for _, current := range catalog.models {
		if current.Feature == 0 && current.Gem == "" && current.Mode == model.Mode && current.Variant == model.Variant {
			model.ServedNames = current.ServedNames
			if !model.answeredAs(name) {
				return false
			}
			c.updateCatalog(catalog)
			return true
		}
	}
	return false
}

// updateCatalog 用重读得到的目录替换账号当前的目录快照，重新挂载临时对话与本机工具条目并通知模型名表
func (c *Client) updateCatalog(catalog ModelCatalog) {
	c.bootstrapMu.Lock()
	if c.bootstrap != nil {
		next := *c.bootstrap
		next.Catalog = catalog
		if !c.guest {
			next.Catalog.addGems(c.bootstrap.Catalog.gems())
			tempName := c.temporaryModel
			if tempName == "" {
				tempName = RememberedTemporaryModel(c.accountID)
			}
			next.Catalog = next.Catalog.withTemporaryModel(tempName)
			if c.localMCP.ID != "" {
				next.Catalog = next.Catalog.withCustomApp(c.localMCP)
			}
		}
		c.bootstrap = &next
	}
	c.bootstrapMu.Unlock()
	c.ObserveCatalog()
}

// acceptTerms 按官网前端在账号状态不可用时的流程同意服务条款：F6qrid 读取条款版本，读取失败时与页面一样按版本 0；UVb0T 发送条款版本、界面语言与首页 thykhd 令牌，mode 为目录默认模型的 mode
func (c *Client) acceptTerms(ctx context.Context, bootstrap Bootstrap, mode int) error {
	version := 0
	payload, err := c.batchExecute(ctx, bootstrap, batchRequest{rpcID: "F6qrid", payload: "[]", sourcePath: "/app", language: bootstrap.Language, extension: "[0]", mode: mode})
	if err != nil {
		logging.Warn(c.accountID, "读取服务条款版本失败，按版本 0 同意", "原因", err)
	} else {
		version, _ = intAt(payload, 0)
	}
	request, err := json.Marshal([]any{version, bootstrap.Language, bootstrap.TermsToken})
	if err != nil {
		return err
	}
	if _, err := c.batchExecute(ctx, bootstrap, batchRequest{rpcID: "UVb0T", payload: string(request), sourcePath: "/app", language: bootstrap.Language, extension: "[0]", mode: mode}); err != nil {
		return err
	}
	logging.Info(c.accountID, "已同意服务条款", "版本", version)
	return nil
}

// accountStatusReasons 是 otAQ7b payload[14] 中账号无法使用 Gemini 的状态码与原因
var accountStatusReasons = map[int]string{
	1014: "访问暂时受限",
	1021: "账号访问被拒绝",
	1033: "账号未通过信任校验",
	1040: "需要在 Gemini 官网同意最新的服务条款",
	1042: "服务条款已更新，需要在 Gemini 官网重新同意",
	1054: "访问被家长或监护人阻止",
	1057: "访问需要家长或监护人批准",
	1060: "所在国家或地区不支持 Gemini",
}

// ErrAccountRestricted 表示模型目录的账号状态码显示账号暂时不能使用 Gemini，例如待同意条款、地区或监护人限制
var ErrAccountRestricted = errors.New("Gemini 账号不可用")

// accountStatusError 把登录账号目录中的账号状态码转为错误：1016 为会话失效，accountStatusReasons 中的状态为账号不可用，写明原因与官网处理入口（该账号的 Gemini 首页）
func (c *Client) accountStatusError(status int) error {
	if status == 1016 {
		return &ProtocolError{HTTPStatus: http.StatusUnauthorized, Code: status, Retryable: true, Cause: ErrSignedOut, Message: "模型目录显示会话已失效 (1016)"}
	}
	if reason, ok := accountStatusReasons[status]; ok {
		return &ProtocolError{
			HTTPStatus: http.StatusServiceUnavailable, Code: status, Cause: ErrAccountRestricted,
			Message: fmt.Sprintf("Gemini 账号不可用：%s (%d)，在 Gemini 官网 %s 以该账号处理", reason, status, c.pageURL(pathInit)),
		}
	}
	return nil
}

// rpcActions 是各 batchexecute RPC 的用途，写入错误消息代替 RPC 名
var rpcActions = map[string]string{
	"otAQ7b":               "读取模型目录",
	preferencesRPC:         "读取账号偏好",
	"GPRiHf":               "读取账号异常状态",
	listGemsRPC:            "读取 Gem 列表",
	"NkpXw":                "通知官网停止生成",
	"GzXR5e":               "删除网页会话",
	"qWymEb":               "读取会话关联任务",
	"Q4Gw3c":               "删除会话关联任务",
	"F6qrid":               "读取服务条款版本",
	"UVb0T":                "同意服务条款",
	"L5adhe":               "保存账号偏好",
	"c8o8Fe":               "读取原图下载地址",
	"hNvQHb":               "读取会话中的回答",
	speechRPC:              "生成朗读音频",
	usageRPC:               "读取用量",
	"PCck7e":               "发送回答回执",
	customMCPEligibleRPC:   "检查自定义应用权限",
	customMCPListRPC:       "列出自定义 MCP 应用",
	customMCPGetRPC:        "读取自定义 MCP 应用详情",
	customMCPDeleteRPC:     "删除自定义 MCP 应用",
	customMCPPermissionRPC: "设置自定义 MCP 工具权限",
}

// batchRequest 是一次 batchexecute RPC 的参数，mode、variant 与 level 为页面当前选中的模型 mode、变体键与思考强度，页面加载阶段为零值
type batchRequest struct {
	rpcID      string
	payload    string
	sourcePath string
	language   string
	extension  string
	mode       int
	variant    string
	level      ThinkingLevel
	// conversation 表示会话内请求，请求头第 7 槽写 Temporary Chat 状态，功能编号与生成请求相同重复两遍
	conversation  bool
	temporaryChat bool
	// reqID 为预先分配的 _reqid，为 0 时由 postBatch 现时分配
	reqID int64
}

// batchExecute 以页面 XHR 发送单个 batchexecute RPC 并返回其 payload
func (c *Client) batchExecute(ctx context.Context, bootstrap Bootstrap, call batchRequest) ([]any, error) {
	body, err := c.postBatch(ctx, bootstrap, call)
	if err != nil {
		return nil, err
	}
	return rpcPayload(bytes.NewReader(body), call.rpcID, func(record []any) error {
		if record == nil {
			return retryableProtocolError("上游没有返回数据", nil)
		}
		return rpcStatusError(rpcActions[call.rpcID], record)
	})
}

// postBatch 以页面 XHR 发送单个 batchexecute RPC，返回状态为 200 的响应正文
func (c *Client) postBatch(ctx context.Context, bootstrap Bootstrap, call batchRequest) ([]byte, error) {
	if c.browser != nil {
		return nil, errors.New("独立浏览器不支持网页 RPC")
	}
	if bootstrap.enterprise != nil {
		return nil, errors.New("Gemini Enterprise 不支持个人版网页 RPC")
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	started := time.Now()
	rpcID := call.rpcID
	encodedRequest, err := pageJSON([]any{[]any{[]any{rpcID, call.payload, nil, "generic"}}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.pageURL(pathBatch), strings.NewReader(protocolForm(encodedRequest, bootstrap.SNlM0e)))
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = c.batchQueryWithID(bootstrap, rpcID, call.sourcePath, call.language, call.reqID)
	c.applyXHRHeaders(req)
	header := buildGenericHeader(c.features(), call.language, c.clientID, bootstrap.BL, call.mode, call.variant, call.level)
	if call.conversation {
		header = buildConversationHeader(c.features(), call.language, c.clientID, bootstrap.BL, call.temporaryChat, call.mode, call.variant, call.level)
	}
	req.Header.Set("x-goog-ext-525001261-jspb", header)
	req.Header.Set("x-goog-ext-73010989-jspb", call.extension)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		logging.Debug(c.accountID, "上游 RPC 失败", "rpc", rpcID, "耗时", time.Since(started), "错误", err)
		return nil, transportProtocolError(rpcActions[rpcID], err)
	}
	logging.Debug(c.accountID, "上游 RPC", "rpc", rpcID, "状态", resp.StatusCode, "耗时", time.Since(started))
	if err := c.absorbResponseCookies(req.URL, resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, responseStatusError(resp, rpcActions[rpcID])
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, transportProtocolError(rpcActions[rpcID], err)
	}
	c.recordTelemetryRPC(rpcID)
	return body, nil
}

// rpcPayload 读出响应中 RPC 名为 rpcID 的 wrb.fr 记录并解析其 JSON 载荷，rpcID 为空时取任意 wrb.fr 记录（ProcessFile 的记录不带 RPC 名）
// 记录不带载荷时返回 empty(record)，响应中没有该记录时返回 empty(nil)
func rpcPayload(reader io.Reader, rpcID string, empty func(record []any) error) ([]any, error) {
	var record []any
	err := scanProtocolRecords(reader, func(item []any) error {
		tag, _ := stringAt(item, 0)
		id, _ := stringAt(item, 1)
		if tag == "wrb.fr" && (rpcID == "" || id == rpcID) {
			record = item
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(record) <= 2 || record[2] == nil {
		return nil, empty(record)
	}
	encoded, ok := record[2].(string)
	if !ok {
		return nil, fmt.Errorf("解析上游响应失败: %w", errors.New("unexpected payload type"))
	}
	if encoded == "" {
		return nil, empty(record)
	}
	var payload []any
	if err := json.Unmarshal([]byte(encoded), &payload); err != nil {
		return nil, fmt.Errorf("解析上游响应失败: %w", err)
	}
	return payload, nil
}

func (c *Client) resolveRequestModel(catalog ModelCatalog, id string) (Model, error) {
	if strings.TrimSpace(id) == "" {
		return catalog.Default()
	}
	return catalog.Resolve(id)
}

func (c *Client) bootstrapSnapshot() (Bootstrap, error) {
	c.bootstrapMu.RLock()
	defer c.bootstrapMu.RUnlock()
	if c.bootstrap == nil {
		return Bootstrap{}, retryableProtocolError("账号尚未完成初始化", nil)
	}
	return *c.bootstrap, nil
}

// navigationHeaderOrder 是 Chrome 稳定版打开首页的请求头顺序
var navigationHeaderOrder = []string{
	"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-full-version", "sec-ch-ua-arch",
	"sec-ch-ua-platform", "sec-ch-ua-platform-version", "sec-ch-ua-model", "sec-ch-ua-bitness",
	"sec-ch-ua-wow64", "sec-ch-ua-full-version-list", "sec-ch-ua-form-factors",
	"upgrade-insecure-requests", "user-agent", "accept",
	"x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-user", "sec-fetch-dest",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// xhrHeaderOrder 是 Chrome 稳定版页面 batchexecute XHR 的请求头顺序
var xhrHeaderOrder = []string{
	"content-length", "sec-ch-ua-full-version-list", "sec-ch-ua-platform", "sec-ch-ua",
	"sec-ch-ua-bitness", "sec-ch-ua-model", "sec-ch-ua-mobile", "x-same-domain",
	"sec-ch-ua-wow64", "sec-ch-ua-form-factors", "sec-ch-ua-arch", "x-goog-ext-73010989-jspb",
	"sec-ch-ua-full-version", "content-type", "x-goog-ext-525001261-jspb",
	"x-goog-ext-525005358-jspb", "x-goog-ext-73010990-jspb", "user-agent",
	"sec-ch-ua-platform-version", "accept", "origin",
	"x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "referer",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// pseudoHeaderOrder 是 Chrome 的 HTTP/2 伪头顺序
var pseudoHeaderOrder = []string{":method", ":authority", ":scheme", ":path"}

func (c *Client) applyNavigationHeaders(req *http.Request) {
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", c.chromeBuild().accept)
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("sec-fetch-dest", "document")
	req.Header.Set("sec-fetch-mode", "navigate")
	req.Header.Set("sec-fetch-site", "none")
	req.Header.Set("sec-fetch-user", "?1")
	req.Header.Set("upgrade-insecure-requests", "1")
	req.Header.Set("priority", "u=0, i")
	req.Header[http.HeaderOrderKey] = navigationHeaderOrder
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
}

func (c *Client) applyXHRHeaders(req *http.Request) {
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "*/*")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("content-type", "application/x-www-form-urlencoded;charset=utf-8")
	req.Header.Set("origin", "https://gemini.google.com")
	req.Header.Set("referer", "https://gemini.google.com/")
	req.Header.Set("x-same-domain", "1")
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("priority", "u=1, i")
	req.Header[http.HeaderOrderKey] = xhrHeaderOrder
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
}

// formEscaper 把 url.QueryEscape 的结果改写为浏览器 encodeURIComponent 的形式
var formEscaper = strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*")

// pageJSON 按页面 JSON.stringify 编码，HTML 字符保持原样
func pageJSON(value any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buffer.String(), "\n"), nil
}

// protocolForm 按网页 XHR 的字段顺序与编码构造 f.req、at 表单，末尾带 &，访客会话没有 at
func protocolForm(request string, token string) string {
	form := "f.req=" + formEscaper.Replace(url.QueryEscape(request)) + "&"
	if token == "" {
		return form
	}
	return form + "at=" + formEscaper.Replace(url.QueryEscape(token)) + "&"
}

// nextReqID 按官网页面脚本返回 1 加首个请求创建时本地时间的当日秒数加序号乘 100000，序号按请求创建顺序从 0 起
func (c *Client) nextReqID() int64 {
	c.reqBaseOnce.Do(func() {
		now := time.Now()
		c.reqBase = int64(now.Hour()*3600 + now.Minute()*60 + now.Second())
	})
	return 1 + c.reqBase + (c.reqSeq.Add(1)-1)*100000
}

// frontendQuery 按官网页面的参数顺序返回 bl、f.sid、hl、_reqid、rt 查询串
func (c *Client) frontendQuery(bootstrap Bootstrap, language string) string {
	return c.frontendQueryWithID(bootstrap, language, 0)
}

// frontendQueryWithID 同 frontendQuery，reqID 非零时使用预先分配的 _reqid
func (c *Client) frontendQueryWithID(bootstrap Bootstrap, language string, reqID int64) string {
	if reqID == 0 {
		reqID = c.nextReqID()
	}
	return "bl=" + url.QueryEscape(bootstrap.BL) + "&f.sid=" + url.QueryEscape(bootstrap.FSID) + "&hl=" + url.QueryEscape(language) +
		"&_reqid=" + strconv.FormatInt(reqID, 10) + "&rt=c"
}

// batchQuery 按官网页面的参数顺序返回 batchexecute 查询串，rpcids 与 source-path 在 frontendQuery 的参数之前
func (c *Client) batchQuery(bootstrap Bootstrap, rpcID, sourcePath, language string) string {
	return c.batchQueryWithID(bootstrap, rpcID, sourcePath, language, 0)
}

// batchQueryWithID 同 batchQuery，reqID 非零时使用预先分配的 _reqid
func (c *Client) batchQueryWithID(bootstrap Bootstrap, rpcID, sourcePath, language string, reqID int64) string {
	return "rpcids=" + url.QueryEscape(rpcID) + "&source-path=" + url.QueryEscape(c.pathPrefix+sourcePath) + "&" + c.frontendQueryWithID(bootstrap, language, reqID)
}

// pageTimer 是官网页面的 TimeUsageTracker，按 performance.now 的 0.1 ms 精度累计自上一个带计时的请求起的时长
type pageTimer struct {
	mu     sync.Mutex
	origin time.Time
	last   float64
}

// pageTiming 返回模型扩展头末尾的耗时与发送时间，耗时自上一个带计时的请求或客户端创建起算
func (c *Client) pageTiming() []any {
	now := time.Now()
	c.timer.mu.Lock()
	performance := float64(now.Sub(c.timer.origin)/(100*time.Microsecond)) / 10
	elapsed := performance - c.timer.last
	c.timer.last = performance
	c.timer.mu.Unlock()
	return requestTiming(elapsed, now)
}

// pageURL 返回目标账号在官网下的页面或接口地址
func (c *Client) pageURL(path string) string {
	return geminiOrigin + c.pathPrefix + path
}

// refreshCookies 串行续签账号 Cookie，请求发出时读到的 version 之后已有续签成功时复用其结果
func (c *Client) refreshCookies(ctx context.Context, version uint64) error {
	if err := c.refreshSlot.Acquire(ctx, 1); err != nil {
		return err
	}
	defer c.refreshSlot.Release(1)
	if c.cookieVersion.Load() != version {
		return nil
	}
	if c.refresh == nil {
		return retryableProtocolError(ErrSignedOut.Error(), ErrSignedOut)
	}
	started := time.Now()
	logging.Info(c.accountID, "账号认证续签")
	cookies, err := c.refresh(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		logging.Error(c.accountID, "账号认证续签失败", "耗时", time.Since(started), "错误", err)
		if errors.Is(err, ErrTransport) {
			return retryableProtocolError(fmt.Sprintf("续签 Cookie 失败: %v", err), err)
		}
		return retryableProtocolError(fmt.Sprintf("续签 Cookie 失败: %v", err), errors.Join(ErrSignedOut, err))
	}
	if len(cookies) == 0 {
		return retryableProtocolError("续签没有返回 Cookie", ErrSignedOut)
	}
	if err := c.replaceCookies(cookies); err != nil {
		return retryableProtocolError(fmt.Sprintf("安装续签的 Cookie 失败: %v", err), err)
	}
	c.cookieVersion.Add(1)
	logging.Info(c.accountID, "账号认证续签完成", "耗时", time.Since(started))
	if err := c.saveLatestCookies(); err != nil {
		return retryableProtocolError(fmt.Sprintf("保存续签的 Cookie 失败: %v", err), err)
	}
	return nil
}

// SetRefresh 设置认证失效时续签 Cookie 的函数
// 只在客户端交给账号池之前调用
func (c *Client) SetRefresh(refresh func(context.Context) ([]Cookie, error)) {
	c.refresh = refresh
}

// tracedReader 把读取到的上游响应字节计入请求跟踪
type tracedReader struct {
	reader io.Reader
	trace  *logging.Request
}

func (r tracedReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.trace.UpstreamRead(n)
	return n, err
}

// formatBytes 把字节数格式化为 B、KB 或 MB
func formatBytes(size int) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%d B", size)
}

// CloseIdleConnections 停止后台统计上报并关闭协议客户端的空闲连接
func (c *Client) CloseIdleConnections() {
	c.stopTelemetry()
	c.httpClient.CloseIdleConnections()
	c.mediaClient.CloseIdleConnections()
}

// ProbeProxy 经代理以浏览器导航请求官网首页，首页返回 200 时报告耗时
func ProbeProxy(ctx context.Context, proxyURL string) (time.Duration, error) {
	httpClient, err := NewHTTPClient(upstreamIdleTimeout, proxyURL, 0)
	if err != nil {
		return 0, err
	}
	defer httpClient.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, geminiOrigin+pathInit, nil)
	if err != nil {
		return 0, err
	}
	(&Client{language: defaultLanguage}).applyNavigationHeaders(req)
	started := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, responseStatusError(resp, "检测代理")
	}
	return time.Since(started), nil
}

// renewable 判断错误是否续签后重试：会话失效的 401、403 与人机验证页拦截
func renewable(err error) bool {
	return isAuthenticationError(err) || errors.Is(err, ErrCaptcha)
}

// freeTier 报告账号是否为免费账号，免费账号的回答与未登录会话来自同一模型
func (c *Client) freeTier() bool {
	return !c.guest && c.Tier() == "free"
}

// isAuthenticationError 判断错误是否为上游 HTTP 401、403 或 batchexecute 帧内状态 7；公开状态为 403 的 BardErrorInfo 1060（出口 IP 限制）与 1061（当前账号不支持该模型或功能）不属于认证错误
func isAuthenticationError(err error) bool {
	var protocolErr *ProtocolError
	return errors.As(err, &protocolErr) && protocolErr.Code != 1060 && protocolErr.Code != 1061 && (protocolErr.HTTPStatus == http.StatusUnauthorized || protocolErr.HTTPStatus == http.StatusForbidden)
}

func newProtocolID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("create protocol id: %w", err)
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(value[0:4]),
		binary.BigEndian.Uint16(value[4:6]),
		binary.BigEndian.Uint16(value[6:8]),
		binary.BigEndian.Uint16(value[8:10]),
		value[10:16],
	)), nil
}

// newContextID 返回生成请求 inner[4] 使用的 32 位十六进制上下文标识
func newContextID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("create context id: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

// ErrCaptcha 表示 Google 以人机验证页（/sorry）拦截了请求，出口 IP 与账号会话被判定为异常流量
var ErrCaptcha = errors.New("请求被 Google 人机验证页拦截")

// responseStatusError 把非 200 响应转为协议错误，重定向到 google.com/sorry 时为人机验证拦截，按 429 处理；重定向到 accounts.google.com 的登录页时表示会话已失效；/u/N 页面重定向到 Gemini 其他页面时表示 Cookie 会话中没有第 N 个账号，按会话失效处理
func responseStatusError(resp *http.Response, operation string) *ProtocolError {
	location, err := resp.Location()
	if err == nil && strings.HasSuffix(location.Hostname(), "google.com") && strings.HasPrefix(location.Path, "/sorry") {
		return &ProtocolError{
			HTTPStatus: http.StatusTooManyRequests, Code: http.StatusTooManyRequests, Retryable: true, Cause: ErrCaptcha,
			Message: fmt.Sprintf("%s时被 Google 人机验证页拦截（HTTP %d 重定向到 %s%s）", operation, resp.StatusCode, location.Host, location.Path),
		}
	}
	if err == nil && location.Hostname() == "accounts.google.com" {
		return &ProtocolError{
			HTTPStatus: http.StatusUnauthorized, Code: http.StatusUnauthorized, Retryable: true, Cause: ErrSignedOut,
			Message: fmt.Sprintf("%s时官网重定向到 Google 登录页，账号会话已失效：在浏览器中重新登录 Gemini 后重新导入这个账号", operation),
		}
	}
	if err == nil && location.Hostname() == resp.Request.URL.Hostname() && strings.HasPrefix(resp.Request.URL.Path, "/u/") {
		return &ProtocolError{
			HTTPStatus: http.StatusUnauthorized, Code: http.StatusUnauthorized, Retryable: true, Cause: ErrSignedOut,
			Message: fmt.Sprintf("%s时 %s 重定向到 %s，Cookie 会话中没有该账号序号：在浏览器中确认该账号仍处于登录状态后重新导入这个账号", whenPrefix(operation), resp.Request.URL.Path, location.Path),
		}
	}
	return httpStatusError(resp.StatusCode, operation)
}

// whenPrefix 返回接在“时”前的动作描述，动作以 ASCII 字母或数字结尾时补一个空格
func whenPrefix(operation string) string {
	if n := len(operation); n > 0 {
		last := operation[n-1]
		if last >= '0' && last <= '9' || last >= 'A' && last <= 'Z' || last >= 'a' && last <= 'z' {
			return operation + " "
		}
	}
	return operation
}

// httpStatusError 把上游 HTTP 状态转为协议错误，401、403 表示账号会话失效
func httpStatusError(status int, operation string) *ProtocolError {
	err := &ProtocolError{
		HTTPStatus: status,
		Code:       status,
		Message:    fmt.Sprintf("%s时官网返回 HTTP %d", whenPrefix(operation), status),
		Retryable:  status == 401 || status == 403 || status == 429 || status >= 500,
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		err.Cause = ErrSignedOut
	}
	return err
}

// streamInterrupted 判断生成流是否在回答完成前因网络中断或缺少结束帧而结束
func streamInterrupted(err error) bool {
	return errors.Is(err, ErrTransport) || errors.Is(err, errStreamEnded)
}

// ErrTransport 表示连接、TLS 或代理等网络层失败，与账号状态无关
var ErrTransport = errors.New("网络或上游临时故障")

// TransientError 判断错误是否为与账号状态无关的一次性上游失败：网络层失败、生成流在结束帧前中断或停顿，没有具体原因的 5xx（上游 HTTP 5xx、5xx 错误记录、没有完成的候选），以及官网侧本轮失败的错误码 1152 与 1185
func TransientError(err error) bool {
	var protocolErr *ProtocolError
	return streamInterrupted(err) || errors.Is(err, errStreamIdle) || errors.As(err, &protocolErr) && protocolErr.Cause == nil &&
		(protocolErr.Code >= 500 && protocolErr.Code < 600 || protocolErr.Code == 1152 || protocolErr.Code == 1185)
}

func transportProtocolError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	cause := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cause = urlErr.Err
	}
	return retryableProtocolError(fmt.Sprintf("%s时网络连接出错: %v", whenPrefix(operation), cause), errors.Join(ErrTransport, err))
}

// rpcStatusError 把没有载荷的 wrb.fr 记录第 5 项的 RPC 状态转为协议错误，operation 为该 RPC 的用途；会话失效时状态为 7（PERMISSION_DENIED），按 HTTP 403 处理；消息只带状态码，不带 RPC 名与原始数组
func rpcStatusError(operation string, record []any) *ProtocolError {
	status, _ := arrayAt(record, 5)
	code, ok := intAt(status, 0)
	if code == 3 {
		return &ProtocolError{
			HTTPStatus: http.StatusBadRequest,
			Code:       http.StatusBadRequest,
			Retryable:  false,
			Message:    fmt.Sprintf("%s时请求参数被官网拒绝（状态码 3）", whenPrefix(operation)),
		}
	}
	if code == 7 {
		return httpStatusError(http.StatusForbidden, operation)
	}
	if !ok {
		return retryableProtocolError(whenPrefix(operation)+"时官网没有返回数据", nil)
	}
	return retryableProtocolError(fmt.Sprintf("%s时官网没有返回数据，状态码 %d", whenPrefix(operation), code), nil)
}

func retryableProtocolError(message string, cause error) *ProtocolError {
	return &ProtocolError{HTTPStatus: http.StatusBadGateway, Code: http.StatusBadGateway, Message: message, Retryable: true, Cause: cause}
}

// IsAuthenticationError 判断错误是否表示账号会话失效，包括 HTTP 401、403 与续签失败
func IsAuthenticationError(err error) bool {
	return errors.Is(err, ErrSignedOut) || isAuthenticationError(err)
}
