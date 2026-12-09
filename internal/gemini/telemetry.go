package gemini

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

const (
	clearcutLogURL            = "https://play.google.com/log"
	ccmCollectURL             = "https://www.google.com/ccm/collect"
	gaFirstPartyCollectURL    = "https://www.google.com/g/collect"
	gaAnalyticsCollectURL     = "https://analytics.google.com/g/collect"
	measurementConversionURL  = "https://www.google.com/measurement/conversion"
	clearcutSourceBardVE      = 2060
	clearcutSourceOGB         = 373
	clearcutSourceBoqLatency  = 1957
	clearcutSourceBardStreamz = 2392
	clearcutOGBProductID      = 122505695
	telemetryRequestTimeout   = 10 * time.Second
	telemetryQueueCap         = 16
	gaContainerCCM            = "45He6c71v9113054662za200zd9113054662xeaxf1"
	gaContainerWC             = "45je6c71v9134258191z89113054662za20gzb9113054662zd9113054662xf1"
	gaContainerBF             = "45je6c71v9229664005z89113054662za20gzb9113054662zd9113054662xf1"
	gaContainerBFConv         = "45je6c71v9229664005z89113054662za20gzb9113054662zd9113054662xecxf1"
	gaTagIDWC                 = "G-WC57KJ50ZZ"
	gaTagIDBF                 = "G-BF8Q35BMLM"
)

// clearcutFetchHeaderOrder 是 Chrome 稳定版对 play.google.com/log 发出 gzip fetch/xhr 上报的请求头顺序，依据官网 NetLog 现场
var clearcutFetchHeaderOrder = []string{
	"content-length", "sec-ch-ua-full-version-list", "sec-ch-ua-platform",
	"authorization", "content-encoding", "sec-ch-ua",
	"sec-ch-ua-bitness", "sec-ch-ua-model", "sec-ch-ua-mobile",
	"sec-ch-ua-form-factors", "sec-ch-ua-wow64", "sec-ch-ua-arch",
	"sec-ch-ua-full-version", "content-type", "user-agent", "x-goog-authuser",
	"sec-ch-ua-platform-version", "accept", "origin",
	"x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "referer",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// clearcutPingHeaderOrder 是 Chrome 稳定版以 sendBeacon 对 play.google.com/log 发出明文上报的请求头顺序，依据官网 NetLog 现场
var clearcutPingHeaderOrder = []string{
	"content-length", "sec-ch-ua-full-version-list", "sec-ch-ua-platform", "sec-ch-ua",
	"sec-ch-ua-bitness", "sec-ch-ua-model", "sec-ch-ua-mobile", "sec-ch-ua-form-factors",
	"sec-ch-ua-wow64", "sec-ch-ua-arch", "sec-ch-ua-full-version", "user-agent", "content-type",
	"sec-ch-ua-platform-version", "accept", "origin",
	"x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "referer",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// gaCollectHeaderOrder 是 Chrome 稳定版对第一方 GA4、CCM 与 Conversion 端点发出上报的请求头顺序，依据官网 NetLog 现场
var gaCollectHeaderOrder = []string{
	"content-length", "pragma", "cache-control",
	"sec-ch-ua-full-version-list", "sec-ch-ua-platform", "sec-ch-ua",
	"sec-ch-ua-bitness", "sec-ch-ua-model", "sec-ch-ua-mobile", "sec-ch-ua-form-factors",
	"sec-ch-ua-wow64", "sec-ch-ua-arch", "sec-ch-ua-full-version", "user-agent", "content-type",
	"sec-ch-ua-platform-version", "accept", "origin",
	"x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "referer",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// bardVEFeatureFlags 是 logSource 2060 会话节点 343537 与 203402 中固定声明的前端能力清单
var bardVEFeatureFlags = []string{
	"labs", "dailyBriefHeartbeats", "immersive_explorations",
	"library", "sharing", "shopping", "unavailable", "usage", "yourDay",
}

// streamzRPCMethodMap 把客户端实际调用的 batchexecute RPC 编号映射到 logSource 2392 的服务方法名
var streamzRPCMethodMap = map[string]string{
	"ESY5D":  "/BardFrontendService.ReadUserPreferences",
	"otAQ7b": "/BardFrontendService.GetUserStatus",
	"GPRiHf": "/BardFrontendService.GetAbuseStatus",
	"CNgdBe": "/BardFrontendService.ListBots",
	"jSf9Qc": "/BardFrontendService.CheckQuota",
	"L5adhe": "/BardFrontendService.UpdateUserPreferences",
}

// noCookieDoer 表示支持按同传输与代理但不附带 Cookie jar 发出请求的 HTTP 客户端
type noCookieDoer interface {
	DoNoCookie(*http.Request) (*http.Response, error)
}

// telemetryState 保存单个账号客户端的统计上报会话状态、单调序号与实测 RPC 计数，以单协程有界 FIFO 队列异步发送，空闲时不驻留协程
type telemetryState struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []func(context.Context)
	running bool
	closed  bool
	cancel  context.CancelFunc

	// cid、auid、sessionID 在客户端生命周期内保持，对应浏览器 profile 的 _ga 与 _gcl_au 标识
	cid       string
	auid      string
	sessionID string

	// 以下字段在每次打开首页（Init）时重置，对应单次页面会话
	navAt       time.Time
	navID       int64
	initReadyMs float64
	veSessionUs int64
	veUUID      string
	veSeq       int64
	veRootSeq   int64
	boq1957Seq  int64
	streamzSeq  int64
	gaWCSeq     int64
	gaBFSeq     int64
	lastGAWCAt  time.Time
	lastGABFAt  time.Time
	rpcCounts   map[string]int
}

func newTelemetryState(now time.Time) *telemetryState {
	unix := now.Unix()
	state := &telemetryState{
		cid:       fmt.Sprintf("%d.%d", rand.Int32N(2147483646)+1, unix),
		auid:      fmt.Sprintf("%d.%d", rand.Int32N(2147483646)+1, unix),
		sessionID: strconv.FormatInt(unix, 10),
		rpcCounts: make(map[string]int),
	}
	state.cond = sync.NewCond(&state.mu)
	return state
}

// recordTelemetryRPC 记录实际成功的 batchexecute RPC，供 logSource 2392 冲刷 server_response_received_count
func (c *Client) recordTelemetryRPC(rpcID string) {
	if c.telemetry == nil || c.guest {
		return
	}
	method, ok := streamzRPCMethodMap[rpcID]
	if !ok {
		return
	}
	c.telemetry.mu.Lock()
	c.telemetry.rpcCounts[method]++
	c.telemetry.mu.Unlock()
}

// launchTelemetry 把上报任务排入每客户端单协程有界 FIFO 队列异步执行，永不阻塞调用方，队列已满或客户端已关闭时静默放弃
func (c *Client) launchTelemetry(fn func(context.Context)) {
	if c.telemetry == nil || c.guest {
		return
	}
	c.telemetry.mu.Lock()
	if c.telemetry.closed || len(c.telemetry.queue) >= telemetryQueueCap {
		c.telemetry.mu.Unlock()
		return
	}
	c.telemetry.queue = append(c.telemetry.queue, fn)
	if !c.telemetry.running {
		c.telemetry.running = true
		go c.runTelemetryWorker()
	}
	c.telemetry.mu.Unlock()
}

// runTelemetryWorker 按入队顺序逐条执行统计上报任务，队列排空或关闭后立即退出
func (c *Client) runTelemetryWorker() {
	for {
		c.telemetry.mu.Lock()
		if c.telemetry.closed || len(c.telemetry.queue) == 0 {
			c.telemetry.running = false
			c.telemetry.cancel = nil
			c.telemetry.cond.Broadcast()
			c.telemetry.mu.Unlock()
			return
		}
		fn := c.telemetry.queue[0]
		c.telemetry.queue[0] = nil
		c.telemetry.queue = c.telemetry.queue[1:]
		ctx, cancel := context.WithTimeout(context.Background(), telemetryRequestTimeout)
		c.telemetry.cancel = cancel
		c.telemetry.mu.Unlock()

		fn(ctx)
		cancel()
	}
}

// stopTelemetry 取消在途上报、清空待发队列并等待后台协程退出，供关闭临时或失效客户端时调用
func (c *Client) stopTelemetry() {
	if c.telemetry == nil {
		return
	}
	c.telemetry.mu.Lock()
	c.telemetry.closed = true
	c.telemetry.queue = nil
	if c.telemetry.cancel != nil {
		c.telemetry.cancel()
	}
	for c.telemetry.running {
		c.telemetry.cond.Wait()
	}
	c.telemetry.mu.Unlock()
}

// waitTelemetry 等待当前已排队的异步上报全部完成，供测试与对照工具使用
func (c *Client) waitTelemetry(ctx context.Context) error {
	if c.telemetry == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		c.telemetry.mu.Lock()
		for c.telemetry.running || len(c.telemetry.queue) > 0 {
			c.telemetry.cond.Wait()
		}
		c.telemetry.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// emitPageLoadTelemetry 在 Init 完成后异步发送首页加载期的 Clearcut 2060（Batch 1、2）、373（OGB）、CCM 与第一方 GA4 上报
func (c *Client) emitPageLoadTelemetry(bootstrap Bootstrap, navStarted time.Time, initElapsed time.Duration) {
	if c.telemetry == nil || c.guest || bootstrap.Telemetry.ExperimentToken == "" {
		return
	}
	now := time.Now()
	uuid := newTelemetryUUID()

	c.launchTelemetry(func(ctx context.Context) {
		c.telemetry.mu.Lock()
		c.telemetry.navAt = navStarted
		c.telemetry.navID = navStarted.UnixMilli() + 400
		c.telemetry.initReadyMs = float64(initElapsed.Microseconds()) / 1000.0
		if c.telemetry.initReadyMs < 100 {
			c.telemetry.initReadyMs = 100
		}
		c.telemetry.veSessionUs = now.UnixMicro()
		c.telemetry.veUUID = uuid
		c.telemetry.veSeq = 0
		c.telemetry.veRootSeq = 0
		c.telemetry.boq1957Seq = 0
		c.telemetry.streamzSeq = 0
		c.telemetry.gaWCSeq = 0
		c.telemetry.gaBFSeq = 0
		c.telemetry.lastGAWCAt = navStarted
		c.telemetry.lastGABFAt = navStarted
		c.telemetry.mu.Unlock()

		c.sendClearcut2060PageLoad(ctx, bootstrap, now, navStarted)
		if bootstrap.Telemetry.OGEventID != "" {
			c.sendClearcut373OGB(ctx, bootstrap, navStarted)
		}
		c.sendCCMPageView(ctx, navStarted)
		if bootstrap.Telemetry.HashedUID != "" {
			c.sendGAWCPageLoad(ctx, bootstrap)
		}
		c.sendGABFPageView(ctx)
	})
}

// emitTurnSendTelemetry 在生成请求发送后异步发出第一方 GA4/Conversion、Clearcut 1957 与 Clearcut 2060 发送/回答容器批
func (c *Client) emitTurnSendTelemetry(bootstrap Bootstrap, model Model, sendAt time.Time) {
	if c.telemetry == nil || c.guest || bootstrap.Telemetry.ExperimentToken == "" {
		return
	}
	c.launchTelemetry(func(ctx context.Context) {
		if bootstrap.Telemetry.HashedUID != "" {
			c.sendGAWCSendEvents(ctx, bootstrap)
		}
		c.sendGABFSendEvent(ctx)
		c.sendMeasurementConversion(ctx)
		if bootstrap.Telemetry.WizBundleKey != "" {
			c.sendClearcut1957(ctx, bootstrap, sendAt)
		}
		c.sendClearcut2060Turn(ctx, bootstrap, model, sendAt)
	})
}

// emitResponseReceipt 在收到生成流首帧的响应 ID r_<RID> 后异步发送 PCck7e 回执 RPC
func (c *Client) emitResponseReceipt(bootstrap Bootstrap, rid string, model Model, level ThinkingLevel) {
	if c.telemetry == nil || c.guest || rid == "" || bootstrap.Telemetry.ExperimentToken == "" {
		return
	}
	c.launchTelemetry(func(ctx context.Context) {
		payload, err := json.Marshal([]string{rid})
		if err != nil {
			return
		}
		if _, err := c.batchExecute(ctx, bootstrap, batchRequest{
			rpcID:      "PCck7e",
			payload:    string(payload),
			sourcePath: "/app",
			language:   bootstrap.Language,
			extension:  "[0]",
			mode:       model.Mode,
			variant:    model.Variant,
			level:      level,
		}); err != nil {
			logging.Debug(c.accountID, "发送 PCck7e 回执失败", "原因", err)
		}
	})
}

// emitTurnCompleteTelemetry 在单轮回答完成后异步发出 current_conversation_mode 与 Clearcut 2392 指标冲刷
func (c *Client) emitTurnCompleteTelemetry(bootstrap Bootstrap, model Model) {
	if c.telemetry == nil || c.guest || bootstrap.Telemetry.ExperimentToken == "" {
		return
	}
	c.launchTelemetry(func(ctx context.Context) {
		if bootstrap.Telemetry.HashedUID != "" {
			c.sendGAWCConversationMode(ctx, bootstrap, model.Mode)
		}
		c.sendClearcut2392Streamz(ctx, bootstrap)
	})
}

// clearcutAuthValue 按官网 Clearcut 公式以 SAPISID、__Secure-1PAPISID、__Secure-3PAPISID 计算无时间戳前缀的哈希授权串
func (c *Client) clearcutAuthValue() string {
	c.cookieMu.Lock()
	sapisid := c.cookies[cookieKey(Cookie{Domain: ".google.com", Path: "/", Name: "SAPISID"})].Value
	s1p := c.cookies[cookieKey(Cookie{Domain: ".google.com", Path: "/", Name: "__Secure-1PAPISID"})].Value
	s3p := c.cookies[cookieKey(Cookie{Domain: ".google.com", Path: "/", Name: "__Secure-3PAPISID"})].Value
	c.cookieMu.Unlock()
	if sapisid == "" {
		return ""
	}
	if s1p == "" {
		s1p = sapisid
	}
	if s3p == "" {
		s3p = sapisid
	}
	hash := func(val string) string {
		sum := sha1.Sum([]byte(val + " " + geminiOrigin))
		return hex.EncodeToString(sum[:])
	}
	return "SAPISIDHASH " + hash(sapisid) + " SAPISID1PHASH " + hash(s1p) + " SAPISID3PHASH " + hash(s3p)
}

// clearcutTZOffsetSeconds 返回与页面 JavaScript Date.getTimezoneOffset()*60 一致的时区偏移秒数（UTC+8 为 -28800）
func clearcutTZOffsetSeconds(now time.Time) int {
	_, east := now.Zone()
	return -east
}

// clearcutBrowserInfo 按当前账号绑定的 Chrome 构建生成 Clearcut clientInfo 中的浏览器版本元组
func (c *Client) clearcutBrowserInfo() []any {
	b := c.chromeBuild()
	brands := parseBrandList(b.brands)
	return []any{brands, 0, "Windows", "10.0.0", "x86", "", b.version}
}

// clearcutClientInfo 构造 Clearcut LogRequest 顶层的 clientInfo 数组
func (c *Client) clearcutClientInfo(lang string, appVersion any, withBrowser bool, transportType int) []any {
	var browser any
	if withBrowser {
		browser = c.clearcutBrowserInfo()
	}
	inner := []any{nil, nil, nil, nil, lang, nil, appVersion, nil, browser, []any{transportType, 0}}
	return []any{1, nil, nil, nil, nil, nil, nil, nil, nil, nil, inner}
}

// clearcutProductTail 构造 Clearcut LogRequest 尾部携带产品 ID（S6lZl 或 OGB 122505695）的槽位
func clearcutProductTail(productID int64) []any {
	tail := make([]any, 14)
	idSlot := make([]any, 13)
	idSlot[12] = productID
	tail[13] = []any{[]any{nil, idSlot}, 9}
	return tail
}

// nextVESeq 分配当前页面会话内单调递增的 Clearcut 2060 序号
func (t *telemetryState) nextVESeq() (int64, int64, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.veSeq++
	return t.veSeq, t.veSessionUs, t.veUUID
}

// make2060Event 构造单条 Clearcut 2060 LogEvent
func make2060Event(tsMs int64, tz int, expToken string, seq int64, veJSON string) []any {
	ev := make([]any, 24)
	ev[0] = tsMs
	ev[7] = "[2,null,null,null,[1,null,null,null,1]]"
	ev[14] = tz
	ev[15] = []any{nil, []string{expToken}}
	ev[20] = seq
	ev[23] = veJSON
	return ev
}

// sendClearcut2060PageLoad 发送首页加载期的两个 Clearcut 2060 批次（Batch 1：343537/283462/359378；Batch 2：343537/359378）
func (c *Client) sendClearcut2060PageLoad(ctx context.Context, bootstrap Bootstrap, now time.Time, navStarted time.Time) {
	tz := clearcutTZOffsetSeconds(now)
	navMs := navStarted.UnixMilli()
	t1 := now.UnixMilli()
	t2 := t1 + 60
	t3 := t2 + 100

	seq1, sessUs, uuid := c.telemetry.nextVESeq()
	seq2, _, _ := c.telemetry.nextVESeq()
	seq3, _, _ := c.telemetry.nextVESeq()
	c.telemetry.mu.Lock()
	c.telemetry.veRootSeq = seq2
	c.telemetry.mu.Unlock()

	delta0 := max(t3-navMs, 100)
	ve1, _ := pageJSON([]any{
		[]any{[]any{sessUs, 0, 0}, seq1}, nil, nil,
		[]any{343537, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{t1}},
			"214": []any{nil, nil, nil, nil, nil, []any{uuid, 1, navMs, 1, 1, 0, 5, bardVEFeatureFlags, 1, nil, 1, nil, 1}, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, nil, 1}},
		}}},
		nil, nil, nil, nil, []any{},
	})
	ve2, _ := pageJSON([]any{
		[]any{[]any{sessUs, 0, 0}, seq2},
		[]any{[]any{283462, map[string]any{"618": []any{[]any{t2}}, "882": []any{[]any{nil, nil, nil, nil, nil, nil, nil, 1}}}}},
		nil, []any{283462}, nil, nil, nil, nil,
		[]any{[]any{[]any{sessUs, 0, 0}, seq2}},
	})
	ve3, _ := pageJSON([]any{
		[]any{[]any{sessUs, 0, 0}, seq3}, nil, nil,
		[]any{359378, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{t3}},
			"214": []any{nil, nil, nil, nil, nil, nil, []any{uuid, 0, t3, delta0, 1, 1}},
		}}},
		nil, nil, nil, nil, []any{},
	})

	events1 := []any{
		make2060Event(t1, tz, bootstrap.Telemetry.ExperimentToken, seq1, ve1),
		make2060Event(t2, tz, bootstrap.Telemetry.ExperimentToken, seq2, ve2),
		make2060Event(t3, tz, bootstrap.Telemetry.ExperimentToken, seq3, ve3),
	}
	payload1 := append([]any{c.clearcutClientInfo(bootstrap.Language, bootstrap.BL, true, 4), clearcutSourceBardVE, events1, t3 + 120}, clearcutProductTail(bootstrap.Telemetry.ProductID)...)
	c.postClearcutFetch(ctx, payload1)

	t4 := t3 + 5
	t5 := t4 + 290
	seq4, _, _ := c.telemetry.nextVESeq()
	seq5, _, _ := c.telemetry.nextVESeq()
	ve4, _ := pageJSON([]any{
		[]any{[]any{sessUs, 0, 0}, seq4}, nil, nil,
		[]any{343537, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{t4}},
			"214": []any{nil, nil, nil, nil, nil, []any{uuid, 1, t4, 1, 2, 1, 5, bardVEFeatureFlags, 1, nil, 1, nil, 1}, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, nil, 1}},
		}}},
		nil, nil, nil, nil, []any{},
	})
	ve5, _ := pageJSON([]any{
		[]any{[]any{sessUs, 0, 0}, seq5}, nil, nil,
		[]any{359378, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{t5}},
			"214": []any{nil, nil, nil, nil, nil, nil, []any{uuid, 1, t5, t5 - t4, 1, 1}},
		}}},
		nil, nil, nil, nil, []any{},
	})
	events2 := []any{
		make2060Event(t4, tz, bootstrap.Telemetry.ExperimentToken, seq4, ve4),
		make2060Event(t5, tz, bootstrap.Telemetry.ExperimentToken, seq5, ve5),
	}
	payload2 := append([]any{c.clearcutClientInfo(bootstrap.Language, bootstrap.BL, true, 4), clearcutSourceBardVE, events2, t5 + 30}, clearcutProductTail(bootstrap.Telemetry.ProductID)...)
	c.postClearcutFetch(ctx, payload2)
}

// sendClearcut2060Turn 发送提示词提交与回答容器挂载的 Clearcut 2060 批次（含输入交互 356556、提交交互 173899 与当前模型 hash）
func (c *Client) sendClearcut2060Turn(ctx context.Context, bootstrap Bootstrap, model Model, sendAt time.Time) {
	now := time.Now()
	tz := clearcutTZOffsetSeconds(now)
	tSend := sendAt.UnixMilli()
	tMount := max(now.UnixMilli(), tSend+500)

	c.telemetry.mu.Lock()
	rootSeq := c.telemetry.veRootSeq
	navAt := c.telemetry.navAt
	c.telemetry.mu.Unlock()
	if rootSeq == 0 {
		rootSeq = 2
	}

	rootNode := []any{283462, map[string]any{"882": []any{[]any{nil, nil, nil, nil, nil, nil, nil, 1}}}}
	chatNode := []any{173898, map[string]any{"273": []any{1}}}
	streamNode := []any{268632, map[string]any{"273": []any{1}}}
	composerNode := []any{303810}
	modelExt882 := make([]any, 35)
	modelExt882[0] = []any{nil, nil, nil, nil, nil, nil, nil, 1}
	modelExt882[8] = []any{0, bootstrap.Language, 0, ""}
	modelExt882[22] = []any{model.Hash}
	modelExt882[34] = []any{0}

	var events []any
	addEv := func(ts int64, veObj any) int64 {
		seq, _, _ := c.telemetry.nextVESeq()
		// 注入当前事件自身序号到顶层 veObj[0][1]
		if arr, ok := veObj.([]any); ok && len(arr) > 0 {
			if idPair, ok := arr[0].([]any); ok && len(idPair) > 1 {
				idPair[1] = seq
			}
		}
		veJSON, _ := pageJSON(veObj)
		events = append(events, make2060Event(ts, tz, bootstrap.Telemetry.ExperimentToken, seq, veJSON))
		return seq
	}

	c.telemetry.mu.Lock()
	sessUs := c.telemetry.veSessionUs
	uuid := c.telemetry.veUUID
	c.telemetry.mu.Unlock()
	if sessUs == 0 {
		sessUs = sendAt.UnixMicro()
		uuid = newTelemetryUUID()
	}

	// 1. 343537 会话态更新
	addEv(tSend-200, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)}, nil, nil,
		[]any{343537, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{tSend - 200}},
			"214": []any{nil, nil, nil, nil, nil, []any{uuid, 1, tSend - 200, 1, 2, 2, 5, bardVEFeatureFlags, 1, nil, 1, nil, 1}, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, nil, 1}},
		}}},
		nil, nil, nil, nil, []any{},
	})

	// 2. 主界面树挂载（聊天区 173898 + 输入框容器 303810 + 输入 356556）
	chatGraftSeq := addEv(tSend-150, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)},
		[]any{
			[]any{173898, nil, nil, []any{1}, map[string]any{"273": []any{1}, "618": []any{[]any{tSend - 150}}}},
			[]any{303810, nil, nil, []any{2, 3, 6, 7, 8}, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{300142, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{303812, nil, nil, []any{4, 5}, nil, 1, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{255324, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{214149, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{308515, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{356556, map[string]any{"618": []any{[]any{tSend - 150}}}},
			[]any{175863, map[string]any{"618": []any{[]any{tSend - 150}}}},
		},
		[]any{[]any{sessUs, 0, 0}, rootSeq},
		[]any{283462, 0, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{rootNode}},
		3, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, rootSeq}},
	})

	// 3. 对话流容器 268632 挂载
	streamGraftSeq := addEv(tSend-100, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)},
		[]any{
			[]any{268632, map[string]any{"273": []any{1}, "618": []any{[]any{tSend - 100}}}},
			[]any{311406, map[string]any{"618": []any{[]any{tSend - 100}}}},
		},
		[]any{[]any{sessUs, 0, 0}, chatGraftSeq},
		[]any{173898, 0, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{rootNode, chatNode}},
		3, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, chatGraftSeq}},
	})

	// 4. 发送按钮 173899 挂载（含模型 hash）
	submitGraftSeq := addEv(tSend-10, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)},
		[]any{[]any{173899, map[string]any{"618": []any{[]any{tSend - 10}}, "882": modelExt882}}},
		[]any{[]any{sessUs, 0, 0}, chatGraftSeq},
		[]any{303810, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{rootNode, chatNode, composerNode}},
		3, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, chatGraftSeq}},
	})

	// 5. 输入框编辑/回车交互 356556 (type 16)
	addEv(tSend, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)}, nil, nil,
		[]any{356556, nil, 16, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			[]any{rootNode, chatNode, composerNode, []any{356556}, []any{356556}},
			[]any{map[string]any{"126": []any{[]any{tSend}}}},
		},
		nil, nil, nil, nil, []any{},
	})

	// 6. 提交提示词交互 173899 (type 5，带当前模型 hash 与语言)
	addEv(tSend+5, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)}, nil,
		[]any{[]any{sessUs, 0, 0}, submitGraftSeq},
		[]any{173899, 0, 5, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			[]any{rootNode, chatNode, composerNode, []any{173899, map[string]any{"882": modelExt882}}},
			[]any{map[string]any{"126": []any{[]any{tSend + 5}}}},
		},
		nil, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, submitGraftSeq}},
	})

	// 7. 页面计时摘要 203402
	elapsedDur := max(sendAt.Sub(navAt), 500*time.Millisecond)
	addEv(tSend+6, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)}, nil, nil,
		[]any{203402, nil, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{map[string]any{
			"126": []any{[]any{tSend + 6}},
			"214": []any{
				[]any{2,
					[]any{navAt.Unix(), int64(navAt.Nanosecond())},
					[]any{int64(elapsedDur / time.Second), int64(elapsedDur % time.Second)},
					[]any{
						[]any{32, 1, []any{}, nil, nil, "/app"},
						[]any{1, 3, []any{int64(elapsedDur / time.Second), int64(elapsedDur % time.Second)}},
					},
					nil, nil, nil, nil, 0, 5, 1, nil, 1, nil, 1,
					nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, 5, bardVEFeatureFlags,
				},
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{1, nil, nil, nil, 1},
			},
		}}},
		nil, nil, nil, nil, []any{},
	})

	// 8. 回答轮容器挂载（268632 -> 275422, 273008, 173924, 173900/283401）与停止按钮 188689
	turnContainer := func(graft any) {
		addEv(tMount, []any{
			[]any{[]any{sessUs, 0, 0}, int64(0)}, graft,
			[]any{[]any{sessUs, 0, 0}, streamGraftSeq},
			[]any{268632, 0, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{rootNode, chatNode, streamNode}},
			3, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, streamGraftSeq}},
		})
	}
	turnContainer([]any{[]any{275422, map[string]any{"273": []any{1}, "618": []any{[]any{tMount}}}}})
	turnContainer([]any{[]any{273008, map[string]any{"618": []any{[]any{tMount}}, "882": []any{[]any{"", "", nil, nil, nil, nil, nil, 1, 1, nil, nil, nil, 0}}}}})
	turnContainer([]any{[]any{173924, map[string]any{"618": []any{[]any{tMount}}, "882": []any{[]any{"", "", nil, nil, nil, nil, nil, 1, 1, nil, nil, nil, 0}}}}})
	turnContainer([]any{
		[]any{173900, nil, nil, []any{1}, map[string]any{"273": []any{1}, "618": []any{[]any{tMount}}}},
		[]any{283401, nil, nil, nil, nil, 1, map[string]any{"273": []any{1}, "618": []any{[]any{tMount}}}},
	})
	addEv(tMount, []any{
		[]any{[]any{sessUs, 0, 0}, int64(0)},
		[]any{[]any{188689, map[string]any{"618": []any{[]any{tMount}}, "882": modelExt882}}},
		[]any{[]any{sessUs, 0, 0}, chatGraftSeq},
		[]any{303810, 1, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{rootNode, chatNode, composerNode}},
		3, nil, nil, nil, []any{[]any{[]any{sessUs, 0, 0}, chatGraftSeq}},
	})

	payload := append([]any{c.clearcutClientInfo(bootstrap.Language, bootstrap.BL, true, 4), clearcutSourceBardVE, events, tMount + 100}, clearcutProductTail(bootstrap.Telemetry.ProductID)...)
	c.postClearcutFetch(ctx, payload)
}

// sendClearcut373OGB 发送顶栏 OneGoogleBar 加载期 3 条生命周期事件 [1, 179, 130]
func (c *Client) sendClearcut373OGB(ctx context.Context, bootstrap Bootstrap, navStarted time.Time) {
	now := time.Now()
	tz := clearcutTZOffsetSeconds(now)
	ogSession := "og-" + newTelemetryUUID()
	expJSON, _ := pageJSON([]any{nil, nil, bootstrap.Telemetry.OGExpIDs})
	baseElapsed := max(now.Sub(navStarted).Milliseconds(), 300)

	makeOGEvent := func(code int, seq int, offsetMs int64) []any {
		ts := now.UnixMilli() + offsetMs
		inner := make([]any, 63)
		inner[0] = code
		inner[1] = 40400
		inner[2] = 658
		inner[4] = bootstrap.Telemetry.OGBuild
		inner[5] = bootstrap.Telemetry.OGEventID
		inner[9] = bootstrap.Language
		inner[10] = bootstrap.Telemetry.OGCountry
		inner[11] = 1
		inner[12] = 8
		inner[13] = baseElapsed + offsetMs
		inner[15] = 1
		inner[16] = 0
		inner[18] = ogSession
		inner[38] = seq
		inner[51] = 0
		inner[55] = 0
		inner[57] = []any{2, 5, "tp", 15}
		inner[62] = 1
		innerJSON, _ := pageJSON(inner)

		ev := make([]any, 21)
		ev[0] = ts
		ev[7] = innerJSON
		ev[14] = tz
		ev[15] = []any{nil, nil, nil, expJSON}
		ev[20] = seq
		return ev
	}

	events := []any{
		makeOGEvent(1, 1, 0),
		makeOGEvent(179, 2, 6),
		makeOGEvent(130, 3, 580),
	}
	payload := append([]any{c.clearcutClientInfo(bootstrap.Language, nil, true, 1), clearcutSourceOGB, events, now.UnixMilli() + 650}, clearcutProductTail(clearcutOGBProductID)...)
	c.postClearcutFetch(ctx, payload)
}

// sendClearcut1957 以 sendBeacon 形态发送 Boq WIZ 交互延迟上报（logSource 1957）
func (c *Client) sendClearcut1957(ctx context.Context, bootstrap Bootstrap, sendAt time.Time) {
	now := time.Now()
	tz := clearcutTZOffsetSeconds(now)
	c.telemetry.mu.Lock()
	c.telemetry.boq1957Seq++
	seq := c.telemetry.boq1957Seq
	c.telemetry.mu.Unlock()

	elapsed := max(now.Sub(sendAt), 200*time.Millisecond)
	var durTuple []any
	if elapsed >= time.Second {
		durTuple = []any{int64(elapsed / time.Second), int64(elapsed % time.Second)}
	} else {
		durTuple = []any{nil, int64(elapsed % time.Second)}
	}
	traceID := strconv.FormatUint(rand.Uint64(), 10)
	inner := []any{
		nil, nil, nil, nil,
		[]any{nil, nil, nil, nil, "gemini-web-uiserver", nil, nil, 3, nil, bootstrap.Telemetry.WizBundleKey, 1},
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		[]any{248461, durTuple, traceID, 6, 7, []any{
			[]any{345625, []any{nil, 3600000}, []any{nil, 12600000}, 1},
			[]any{345626, []any{nil, 16200000}, nil, 6},
		}},
		nil, nil, []any{nil, nil, 2},
	}
	innerJSON, _ := pageJSON(inner)

	ev := make([]any, 21)
	ev[0] = now.UnixMilli()
	ev[7] = innerJSON
	ev[14] = tz
	ev[15] = []any{nil, []string{bootstrap.Telemetry.ExperimentToken}}
	ev[20] = seq

	payload := append([]any{c.clearcutClientInfo(bootstrap.Language, bootstrap.BL, false, 3), clearcutSourceBoqLatency, []any{ev}, now.UnixMilli() + 2}, clearcutProductTail(bootstrap.Telemetry.ProductID)...)
	c.postClearcutPing(ctx, payload)
}

// sendClearcut2392Streamz 以 sendBeacon 形态冲刷 BardChatUi Client Streamz 实测 RPC 计数与初始化耗时（logSource 2392）
func (c *Client) sendClearcut2392Streamz(ctx context.Context, bootstrap Bootstrap) {
	now := time.Now()
	tz := clearcutTZOffsetSeconds(now)

	c.telemetry.mu.Lock()
	c.telemetry.streamzSeq++
	seq := c.telemetry.streamzSeq
	readyMs := c.telemetry.initReadyMs
	counts := c.telemetry.rpcCounts
	c.telemetry.rpcCounts = make(map[string]int)
	c.telemetry.mu.Unlock()

	if readyMs <= 0 {
		readyMs = 1200
	}
	var metrics []any
	if len(counts) > 0 {
		methods := make([]string, 0, len(counts))
		for m := range counts {
			methods = append(methods, m)
		}
		sort.Strings(methods)
		rows := make([]any, 0, len(methods))
		for _, m := range methods {
			rows = append(rows, []any{
				[]any{[]any{m}, []any{"OK"}, []any{"prod"}, []any{nil, 0}},
				[]any{counts[m]},
			})
		}
		metrics = append(metrics, []any{
			"/client_streamz/bard_chat_ui/server_response_received_count",
			nil,
			[]string{"method_name", "response_status", "environment", "bard_error_code"},
			rows,
		})
	}
	metrics = append(metrics,
		[]any{"/client_streamz/bard_chat_ui/side_nav/loading_latency", nil, []string{"request_source"}, []any{[]any{[]any{[]any{"SOURCE_BARD_WEB"}}, []any{nil, readyMs * 0.45}}}},
		[]any{"/client_streamz/bard_chat_ui/input_area/ready_latency", nil, []string{"request_source"}, []any{[]any{[]any{[]any{"SOURCE_BARD_WEB"}}, []any{nil, readyMs * 0.90}}}},
		[]any{"/client_streamz/bard_chat_ui/home_page/ready_latency", nil, []string{"request_source"}, []any{[]any{[]any{[]any{"SOURCE_BARD_WEB"}}, []any{nil, readyMs}}}},
		[]any{"/client_streamz/bard_chat_ui/zero_state/zss_suppressed", nil, []string{"suppressed"}, []any{[]any{[]any{[]any{nil, nil, 1}}, []any{1}}}},
	)
	streamzJSON, _ := pageJSON([]any{metrics})

	ev := make([]any, 21)
	ev[0] = now.UnixMilli()
	ev[7] = streamzJSON
	ev[14] = tz
	ev[20] = seq

	payload := []any{c.clearcutClientInfo(bootstrap.Language, bootstrap.BL, true, 3), clearcutSourceBardStreamz, []any{ev}, now.UnixMilli()}
	c.postClearcutPing(ctx, payload)
}

// postClearcutFetch 按官网 fetch/xhr gzip JSON 形态向 play.google.com/log 发出 Clearcut 请求并吸收响应 Cookie
func (c *Client) postClearcutFetch(ctx context.Context, payload []any) {
	auth := c.clearcutAuthValue()
	if auth == "" {
		return
	}
	rawJSON, err := pageJSON(payload)
	if err != nil {
		return
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte(rawJSON)); err != nil {
		return
	}
	if err := gz.Close(); err != nil {
		return
	}
	target := clearcutLogURL + "?format=json&hasfast=true&authuser=" + strconv.Itoa(c.authUser)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(compressed.Bytes()))
	if err != nil {
		return
	}
	req.ContentLength = int64(compressed.Len())
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "*/*")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("authorization", auth)
	req.Header.Set("content-encoding", "gzip")
	req.Header.Set("content-type", "application/binary")
	req.Header.Set("origin", geminiOrigin)
	req.Header.Set("referer", geminiOrigin+"/")
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-site")
	req.Header.Set("x-goog-authuser", strconv.Itoa(c.authUser))
	req.Header.Set("priority", "u=1, i")
	req.Header[http.HeaderOrderKey] = clearcutFetchHeaderOrder
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
	c.doTelemetryRequest(req, true)
}

// postClearcutPing 按官网 sendBeacon 明文 JSON 形态向 play.google.com/log 发出 Clearcut 请求并吸收响应 Cookie
func (c *Client) postClearcutPing(ctx context.Context, payload []any) {
	auth := c.clearcutAuthValue()
	if auth == "" {
		return
	}
	rawJSON, err := pageJSON(payload)
	if err != nil {
		return
	}
	target := clearcutLogURL + "?format=json&hasfast=true&authuser=" + strconv.Itoa(c.authUser) + "&auth=" + strings.ReplaceAll(auth, " ", "+")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(rawJSON))
	if err != nil {
		return
	}
	req.ContentLength = int64(len(rawJSON))
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "*/*")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("content-type", "text/plain;charset=UTF-8")
	req.Header.Set("origin", geminiOrigin)
	req.Header.Set("referer", geminiOrigin+"/")
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "no-cors")
	req.Header.Set("sec-fetch-site", "same-site")
	req.Header.Set("priority", "u=4, i")
	req.Header[http.HeaderOrderKey] = clearcutPingHeaderOrder
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
	c.doTelemetryRequest(req, true)
}

// sendCCMPageView 发送首页打开时的第一方 CCM page_view 上报
func (c *Client) sendCCMPageView(ctx context.Context, navStarted time.Time) {
	now := time.Now()
	c.telemetry.mu.Lock()
	auid := c.telemetry.auid
	c.telemetry.mu.Unlock()

	tfd := max(now.Sub(navStarted).Milliseconds(), 100)
	rnd := fmt.Sprintf("%d.%d", rand.Int32N(2147483646)+1, now.Unix())
	query := buildOrderedQuery([][2]string{
		{"rcb", strconv.Itoa(rand.IntN(16) + 3)},
		{"frm", "0"},
		{"apvc", "1"},
		{"ae", "g"},
		{"auid", auid},
		{"dt", "Google Gemini"},
		{"en", "page_view"},
		{"dl", geminiOrigin + pathInit},
		{"scrsrc", "www.googletagmanager.com"},
		{"rnd", rnd},
		{"navt", "n"},
		{"npa", "0"},
		{"ep.ads_data_redaction", "0"},
		{"gtm", gaContainerCCM},
		{"gcd", "13l3l3l3l1l1"},
		{"dma", "0"},
		{"tft", strconv.FormatInt(now.UnixMilli(), 10)},
		{"tfd", strconv.FormatInt(tfd, 10)},
		{"fmt", "8"},
	})
	c.postGACollect(ctx, ccmCollectURL+"?"+query, "", true)
}

// sendGAWCPageLoad 发送首页打开时的 G-WC57KJ50ZZ（173898 + page_view，第一方无 Cookie）上报
func (c *Client) sendGAWCPageLoad(ctx context.Context, bootstrap Bootstrap) {
	now := time.Now()
	seq, navID, cid, sid, tfd, _ := c.nextGAWCState(now)
	ua := ChromeUserAgent(c.chromeBuild().major)

	query := c.gaWCBaseQuery(navID, cid, sid, seq, tfd, nil)
	line1 := buildOrderedQuery([][2]string{
		{"en", "173898"},
		{"ep.page_locale", "default"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.hashed_uid", bootstrap.Telemetry.HashedUID},
		{"ep.event_type", "IMPRESSION"},
		{"_et", "120"},
	})
	line2 := buildOrderedQuery([][2]string{
		{"en", "page_view"},
		{"ep.page_locale", "default"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.hashed_uid", bootstrap.Telemetry.HashedUID},
		{"ep.user_onboarding_status", "available"},
		{"ep.percent_scrolled", "0"},
		{"ep.scroll_increment", "0"},
		{"ep.scroll_instance", "1"},
		{"_et", "80"},
		{"up.signed_in", "yes"},
		{"up.is_u18", "no"},
	})
	c.postGACollect(ctx, gaFirstPartyCollectURL+"?"+query, line1+"\r\n"+line2, false)
}

// sendGAWCSendEvents 发送提示词提交时的 G-WC57KJ50ZZ 356556 与 173899 上报
func (c *Client) sendGAWCSendEvents(ctx context.Context, bootstrap Bootstrap) {
	ua := ChromeUserAgent(c.chromeBuild().major)

	now1 := time.Now()
	seq1, navID, cid, sid, tfd1, et1 := c.nextGAWCState(now1)
	q1 := c.gaWCBaseQuery(navID, cid, sid, seq1, tfd1, [][2]string{
		{"en", "356556"},
		{"ep.page_locale", "default"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.hashed_uid", bootstrap.Telemetry.HashedUID},
		{"ep.user_onboarding_status", "available"},
		{"ep.event_type", "INTERACTION"},
		{"_et", strconv.FormatInt(et1, 10)},
	})
	c.postGACollect(ctx, gaFirstPartyCollectURL+"?"+q1, "", false)

	now2 := time.Now()
	seq2, navID2, cid2, sid2, tfd2, et2 := c.nextGAWCState(now2)
	q2 := c.gaWCBaseQuery(navID2, cid2, sid2, seq2, tfd2, [][2]string{
		{"en", "173899"},
		{"_c", "1"},
		{"ep.page_locale", "default"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.hashed_uid", bootstrap.Telemetry.HashedUID},
		{"ep.user_onboarding_status", "available"},
		{"ep.user_selected_feature_mode", "feature_mode_unspecified"},
		{"ep.event_type", "INTERACTION"},
		{"_et", strconv.FormatInt(max(et2, 1), 10)},
	})
	c.postGACollect(ctx, gaFirstPartyCollectURL+"?"+q2, "", false)
}

// sendGAWCConversationMode 发送单轮回答完成后的 G-WC57KJ50ZZ current_conversation_mode 上报
func (c *Client) sendGAWCConversationMode(ctx context.Context, bootstrap Bootstrap, mode int) {
	now := time.Now()
	seq, navID, cid, sid, tfd, et := c.nextGAWCState(now)
	ua := ChromeUserAgent(c.chromeBuild().major)
	q := c.gaWCBaseQuery(navID, cid, sid, seq, tfd, [][2]string{
		{"en", "current_conversation_mode"},
		{"ep.page_locale", "default"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.hashed_uid", bootstrap.Telemetry.HashedUID},
		{"ep.user_onboarding_status", "available"},
		{"epn.conversation_mode", strconv.Itoa(mode)},
		{"ep.user_selected_feature_mode", "feature_mode_unspecified"},
		{"ep.event_type", "INTERACTION"},
		{"_et", strconv.FormatInt(et, 10)},
	})
	c.postGACollect(ctx, gaFirstPartyCollectURL+"?"+q, "", false)
}

// sendGABFPageView 发送首页打开时的 analytics.google.com G-BF8Q35BMLM page_view 上报
func (c *Client) sendGABFPageView(ctx context.Context) {
	now := time.Now()
	seq, navID, cid, sid, tfd, _ := c.nextGABFState(now)
	ua := ChromeUserAgent(c.chromeBuild().major)
	q := c.gaBFBaseQuery(navID, cid, sid, seq, tfd, false, [][2]string{
		{"en", "page_view"},
		{"ep.user_onboarding_status", "available"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.percent_scrolled", "0"},
		{"ep.scroll_increment", "0"},
		{"ep.scroll_instance", "1"},
		{"up.signed_in", "yes"},
		{"up.is_u18", "no"},
	})
	c.postGACollect(ctx, gaAnalyticsCollectURL+"?"+q, "", true)
}

// sendGABFSendEvent 发送提示词提交时的 analytics.google.com G-BF8Q35BMLM 173899 上报
func (c *Client) sendGABFSendEvent(ctx context.Context) {
	now := time.Now()
	seq, navID, cid, sid, tfd, et := c.nextGABFState(now)
	ua := ChromeUserAgent(c.chromeBuild().major)
	q := c.gaBFBaseQuery(navID, cid, sid, seq, tfd, true, [][2]string{
		{"en", "173899"},
		{"_c", "1"},
		{"ep.user_onboarding_status", "available"},
		{"ep.user_agent", ua},
		{"ep.is_eea", "false"},
		{"ep.event_type", "INTERACTION"},
		{"_et", strconv.FormatInt(et, 10)},
	})
	c.postGACollect(ctx, gaAnalyticsCollectURL+"?"+q, "", true)
}

// sendMeasurementConversion 发送提示词提交时的第一方 www.google.com/measurement/conversion 上报
func (c *Client) sendMeasurementConversion(ctx context.Context) {
	now := time.Now()
	c.telemetry.mu.Lock()
	cid := c.telemetry.cid
	auid := c.telemetry.auid
	c.telemetry.mu.Unlock()
	ms := strconv.FormatInt(now.UnixMilli(), 10)
	query := buildOrderedQuery([][2]string{
		{"random", ms},
		{"cv", "11"},
		{"tid", gaTagIDBF},
		{"fst", ms},
		{"fmt", "8"},
		{"en", "173899"},
		{"gtm", gaContainerBFConv},
		{"gcd", "13l3l3l3l1l1"},
		{"dma", "0"},
		{"u_w", "2048"},
		{"u_h", "1152"},
		{"url", geminiOrigin + pathInit + "/"},
		{"top", geminiOrigin + pathInit},
		{"gacid", cid},
		{"hn", "www.googleadservices.com"},
		{"frm", "0"},
		{"tiba", "Google Gemini"},
		{"npa", "0"},
		{"_ng", "1"},
		{"_ono", "1"},
		{"pscdl", "noapi"},
		{"auid", auid},
		{"uaa", "x86"},
		{"uab", "64"},
		{"uafvl", gaFullVersionList(c.chromeBuild().fullBrands)},
		{"uamb", "0"},
		{"uam", ""},
		{"uap", "Windows"},
		{"uapv", "10.0.0"},
		{"uaw", "0"},
		{"rcb", strconv.Itoa(rand.IntN(16) + 3)},
	})
	c.postGACollect(ctx, measurementConversionURL+"?"+query, "", true)
}

func (c *Client) nextGAWCState(now time.Time) (seq, navID int64, cid, sid string, tfd, et int64) {
	c.telemetry.mu.Lock()
	defer c.telemetry.mu.Unlock()
	c.telemetry.gaWCSeq++
	seq = c.telemetry.gaWCSeq
	navID = c.telemetry.navID
	cid = c.telemetry.cid
	sid = c.telemetry.sessionID
	tfd = max(now.Sub(c.telemetry.navAt).Milliseconds(), 100)
	et = max(now.Sub(c.telemetry.lastGAWCAt).Milliseconds(), 1)
	c.telemetry.lastGAWCAt = now
	return
}

func (c *Client) nextGABFState(now time.Time) (seq, navID int64, cid, sid string, tfd, et int64) {
	c.telemetry.mu.Lock()
	defer c.telemetry.mu.Unlock()
	c.telemetry.gaBFSeq++
	seq = c.telemetry.gaBFSeq
	navID = c.telemetry.navID
	cid = c.telemetry.cid
	sid = c.telemetry.sessionID
	tfd = max(now.Sub(c.telemetry.navAt).Milliseconds(), 100)
	et = max(now.Sub(c.telemetry.lastGABFAt).Milliseconds(), 1)
	c.telemetry.lastGABFAt = now
	return
}

func (c *Client) gaWCBaseQuery(navID int64, cid, sid string, seq, tfd int64, extra [][2]string) string {
	params := [][2]string{
		{"v", "2"},
		{"tid", gaTagIDWC},
		{"gtm", gaContainerWC},
		{"_p", strconv.FormatInt(navID, 10)},
		{"gcd", "13l3l3l3l1l1"},
		{"npa", "0"},
		{"dma", "0"},
		{"_eu", "AAAAAAQ"},
		{"cid", cid},
		{"frm", "0"},
		{"ir", "1"},
		{"ngs", "1"},
		{"pscdl", "noapi"},
		{"rcb", "15"},
		{"sr", "2048x1152"},
		{"uaa", "x86"},
		{"uab", "64"},
		{"uafvl", gaFullVersionList(c.chromeBuild().fullBrands)},
		{"uam", ""},
		{"uamb", "0"},
		{"uap", "Windows"},
		{"uapv", "10.0.0"},
		{"uaw", "0"},
		{"ul", primaryLowerLanguage(c.language)},
		{"_s", strconv.FormatInt(seq, 10)},
		{"dl", geminiOrigin + pathInit + "/"},
		{"sid", sid},
		{"sct", "1"},
		{"seg", "1"},
		{"dt", "Google Gemini"},
	}
	params = append(params, extra...)
	params = append(params, [2]string{"tfd", strconv.FormatInt(tfd, 10)}, [2]string{"gaf", "1"})
	return buildOrderedQuery(params)
}

func (c *Client) gaBFBaseQuery(navID int64, cid, sid string, seq, tfd int64, prsOK bool, extra [][2]string) string {
	params := [][2]string{
		{"v", "2"},
		{"tid", gaTagIDBF},
		{"gtm", gaContainerBF},
		{"_p", strconv.FormatInt(navID, 10)},
		{"gcd", "13l3l3l3l1l1"},
		{"npa", "0"},
		{"dma", "0"},
		{"_eu", "AAAAAGQC"},
		{"_ng", "1"},
	}
	if prsOK {
		params = append(params, [2]string{"_prs", "ok"})
	}
	params = append(params,
		[2]string{"cid", cid},
		[2]string{"frm", "0"},
		[2]string{"pscdl", "noapi"},
		[2]string{"rcb", "17"},
		[2]string{"sr", "2048x1152"},
		[2]string{"uaa", "x86"},
		[2]string{"uab", "64"},
		[2]string{"uafvl", gaFullVersionList(c.chromeBuild().fullBrands)},
		[2]string{"uam", ""},
		[2]string{"uamb", "0"},
		[2]string{"uap", "Windows"},
		[2]string{"uapv", "10.0.0"},
		[2]string{"uaw", "0"},
		[2]string{"ul", primaryLowerLanguage(c.language)},
		[2]string{"gaf", "2"},
		[2]string{"_s", strconv.FormatInt(seq, 10)},
		[2]string{"dl", geminiOrigin + pathInit + "/"},
		[2]string{"sid", sid},
		[2]string{"sct", "1"},
		[2]string{"seg", "1"},
		[2]string{"dt", "Google Gemini"},
	)
	params = append(params, extra...)
	params = append(params, [2]string{"tfd", strconv.FormatInt(tfd, 10)})
	return buildOrderedQuery(params)
}

// postGACollect 按官网 no-cors fetch 形态向第一方 GA4/CCM/Conversion 端点发出上报
func (c *Client) postGACollect(ctx context.Context, target, body string, withCookies bool) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, reader)
	if err != nil {
		return
	}
	req.ContentLength = int64(len(body))
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "*/*")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("cache-control", "no-cache")
	req.Header.Set("pragma", "no-cache")
	if body != "" {
		req.Header.Set("content-type", "text/plain;charset=UTF-8")
	}
	req.Header.Set("origin", geminiOrigin)
	req.Header.Set("referer", geminiOrigin+"/")
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "no-cors")
	req.Header.Set("sec-fetch-site", "same-site")
	req.Header.Set("priority", "u=1, i")
	req.Header[http.HeaderOrderKey] = gaCollectHeaderOrder
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
	c.doTelemetryRequest(req, withCookies)
}

// doTelemetryRequest 发送单条统计上报请求，失败仅写 Debug 日志，不中断或冷却账号
func (c *Client) doTelemetryRequest(req *http.Request, withCookies bool) {
	var (
		resp *http.Response
		err  error
	)
	if !withCookies {
		if nc, ok := c.httpClient.(noCookieDoer); ok {
			resp, err = nc.DoNoCookie(req)
		} else {
			resp, err = c.httpClient.Do(req)
		}
	} else {
		resp, err = c.httpClient.Do(req)
	}
	if err != nil {
		logging.Debug(c.accountID, "发送页面统计上报失败", "主机", req.URL.Hostname(), "路径", req.URL.Path, "原因", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if withCookies && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := c.absorbResponseCookies(req.URL, resp); err != nil {
			logging.Debug(c.accountID, "吸收统计上报响应 Cookie 失败", "原因", err)
		}
	}
}

// parseBrandList 把 sec-ch-ua 格式字符串解析为 Clearcut 浏览器品牌二维数组
func parseBrandList(header string) [][]string {
	parts := strings.Split(header, ",")
	result := make([][]string, 0, len(parts))
	for _, part := range parts {
		name, ver, ok := strings.Cut(strings.TrimSpace(part), ";")
		if !ok {
			continue
		}
		name = strings.Trim(strings.TrimSpace(name), `"`)
		ver = strings.TrimSpace(ver)
		ver = strings.TrimPrefix(ver, "v=")
		ver = strings.Trim(ver, `"`)
		if name != "" {
			result = append(result, []string{name, ver})
		}
	}
	return result
}

// gaFullVersionList 把 sec-ch-ua-full-version-list 转为 GA4 uafvl 参数格式
func gaFullVersionList(header string) string {
	brands := parseBrandList(header)
	items := make([]string, 0, len(brands))
	for _, b := range brands {
		items = append(items, formEscaper.Replace(url.QueryEscape(b[0]))+";"+b[1])
	}
	return strings.Join(items, "|")
}

// primaryLowerLanguage 从 Accept-Language 提取小写主语言标签（如 zh-tw、en-us）
func primaryLowerLanguage(acceptLanguage string) string {
	first, _, _ := strings.Cut(acceptLanguage, ",")
	first, _, _ = strings.Cut(first, ";")
	first = strings.ToLower(strings.TrimSpace(first))
	if first == "" {
		return "en-us"
	}
	return first
}

// buildOrderedQuery 按给定顺序拼接 URL 查询串，使用浏览器 encodeURIComponent 编码
func buildOrderedQuery(params [][2]string) string {
	var b strings.Builder
	for i, kv := range params {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(kv[0])
		b.WriteByte('=')
		b.WriteString(formEscaper.Replace(url.QueryEscape(kv[1])))
	}
	return b.String()
}

// newTelemetryUUID 复用 newProtocolID 返回标准小写 UUIDv4 字符串
func newTelemetryUUID() string {
	id, _ := newProtocolID()
	return strings.ToLower(id)
}
