package logging

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// StatusClientClosed 是客户端在请求完成前断开或请求被取消时记录的状态
const StatusClientClosed = 499

// 请求状态
const (
	StateRunning   = "running"
	StateCompleted = "completed"
	StateToolCalls = "tool_calls"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// 等待诊断阈值
const (
	stallThreshold = 15 * time.Second
	stallRepeat    = 30 * time.Second
)

// requestPhase 是请求当前所处的等待位置
type requestPhase int

const (
	phaseQueued requestPhase = iota
	phasePreparing
	phaseAwaiting
	phaseStreaming
	phaseBackground
	phaseDone
)

// Usage 是一次请求的 token 用量，AfterFirstTokens 为首个上游分块之后到达的输出 token 数
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
	ReplyTokens      int `json:"reply_tokens"`
	OutputTokens     int `json:"output_tokens"`
	AfterFirstTokens int `json:"after_first_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens"`
}

// Attempt 是一次未成功的上游尝试
type Attempt struct {
	Account    string `json:"account"`
	Status     int    `json:"status"`
	Error      string `json:"error"`
	DurationMS int64  `json:"duration_ms"`
	// Hedge 表示首事件超时后发起的备用请求，Superseded 表示另一方先返回首事件后被取消
	Hedge      bool `json:"hedge,omitempty"`
	Superseded bool `json:"superseded,omitempty"`
	// FailureSource 记录该次尝试触发固定失败回复的命中来源
	FailureSource string `json:"failure_source,omitempty"`
}

// UpstreamText 是成功尝试中主候选的正文观测。时间相对请求开始，计数不含首块。
type UpstreamText struct {
	FirstMS                   int64 `json:"first_ms"`
	LastMS                    int64 `json:"last_ms"`
	SpanUS                    int64 `json:"span_us"`
	AfterFirstEstimatedTokens int   `json:"after_first_estimated_tokens"`
	AfterFirstBytes           int   `json:"after_first_bytes"`
}

// RequestInfo 是请求的阶段、账号、用量与结果
type RequestInfo struct {
	ID                  string    `json:"id"`
	ResponseID          string    `json:"response_id,omitempty"`
	ConversationID      string    `json:"conversation_id,omitempty"`
	State               string    `json:"state"`
	Protocol            string    `json:"protocol,omitempty"`
	Method              string    `json:"method"`
	Path                string    `json:"path"`
	ClientIP            string    `json:"client_ip,omitempty"`
	Model               string    `json:"model,omitempty"`
	ProviderModel       string    `json:"provider_model,omitempty"`
	Thinking            string    `json:"thinking,omitempty"`
	Account             string    `json:"account,omitempty"`
	APIKey              string    `json:"api_key,omitempty"`
	APIKeyMask          string    `json:"api_key_mask,omitempty"`
	Stream              bool      `json:"stream"`
	Status              int       `json:"status,omitempty"`
	StartedAt           time.Time `json:"started_at"`
	DurationMS          int64     `json:"duration_ms"`
	QueueMS             int64     `json:"queue_ms,omitempty"`
	FirstEventMS        int64     `json:"first_event_ms,omitempty"`
	AttemptFirstEventMS int64     `json:"attempt_first_event_ms,omitempty"`
	Stage               string    `json:"stage,omitempty"`
	Messages            int       `json:"messages,omitempty"`
	Media               int       `json:"media,omitempty"`
	Tools               int       `json:"tools,omitempty"`
	ToolCalls           int       `json:"tool_calls,omitempty"`
	LocalMCP            bool      `json:"local_mcp,omitempty"`
	FinishReason        string    `json:"finish_reason,omitempty"`
	Usage               *Usage    `json:"usage,omitempty"`
	Error               string    `json:"error,omitempty"`
	FailureSource       string    `json:"failure_source,omitempty"`
	ContinuationMode    string    `json:"continuation_mode,omitempty"`
	RebuildReason       string    `json:"rebuild_reason,omitempty"`
	Attempts            []Attempt `json:"attempts,omitempty"`
	UpstreamBytes       int64     `json:"upstream_bytes,omitempty"`
	Heartbeats          int       `json:"heartbeats,omitempty"`
	SentPromptBytes     int       `json:"sent_prompt_bytes,omitempty"`

	UpstreamText *UpstreamText `json:"upstream_text,omitempty"`
}

// Request 跟踪一次公开 API 请求从进入服务到结束的全部阶段
type Request struct {
	mu             sync.Mutex
	info           RequestInfo
	started        time.Time
	cancel         context.CancelCauseFunc
	begun          bool
	phase          requestPhase
	failed         bool
	canceled       bool
	detached       bool
	detachedCancel context.CancelCauseFunc

	attemptStarted time.Time
	phaseStarted   time.Time
	lastEvent      time.Time
	lastEventKind  string
	lastRead       time.Time
	attemptBytes   int64
	stallLogged    time.Time
	stalled        bool
	finished       bool
	results        int // 单请求多次生成（如 n > 1）不能用某一次正文代表整个请求。
	// failedUsage 是失败尝试的用量之和
	failedUsage Usage
	// afterFirstTokens 是最终尝试在首个上游分块之后到达的输出 token 数
	afterFirstTokens int

	// parent 是备用请求跟踪所属的原请求，owner 是备用请求胜出后接管其后续记录的原请求
	parent *Request
	owner  atomic.Pointer[Request]
}

type requestContextKey struct{}

var active = struct {
	sync.Mutex
	requests map[string]*Request
}{requests: make(map[string]*Request)}

// NewRequest 登记一个进入服务的请求并返回带请求跟踪与取消函数的 context
func NewRequest(parent context.Context, method string, path string, clientIP string) (*Request, context.Context) {
	ctx, cancel := context.WithCancelCause(parent)
	now := time.Now()
	request := &Request{
		info: RequestInfo{
			ID: newRequestID(), State: StateRunning, Method: method, Path: path,
			ClientIP: clientIP, StartedAt: now,
		},
		started: now, cancel: cancel, phaseStarted: now,
	}
	active.Lock()
	active.requests[request.info.ID] = request
	active.Unlock()
	return request, context.WithValue(ctx, requestContextKey{}, request)
}

// FromContext 返回 context 中的请求跟踪，没有时返回 nil，nil 上的方法不执行任何操作
func FromContext(ctx context.Context) *Request {
	request, _ := ctx.Value(requestContextKey{}).(*Request)
	return request
}

// WithRequest 返回以 request 为请求跟踪的 context
func WithRequest(ctx context.Context, request *Request) context.Context {
	return context.WithValue(ctx, requestContextKey{}, request)
}

// APIKeyID 返回 API key 的不可逆标识，空串返回空串
func APIKeyID(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// MaskAPIKey 返回 API key 的显示掩码：圆点加末 4 个字符，不足 8 个字符时只取后一半，空串返回空串
func MaskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	runes := []rune(key)
	return "••••" + string(runes[len(runes)-min(4, len(runes)/2):])
}

// SetAPIKey 记录请求所用 API key 的不可逆标识与显示掩码
func (r *Request) SetAPIKey(id, mask string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.info.APIKey = id
	r.info.APIKeyMask = mask
	r.mu.Unlock()
}

// SetLocalMCP 记录请求是否通过官网自定义应用通道挂载了本机工具
func (r *Request) SetLocalMCP(used bool) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.LocalMCP = used
	r.mu.Unlock()
}

// APIKey 返回请求所用 API key 的不可逆标识与显示掩码
func (r *Request) APIKey() (string, string) {
	if r == nil {
		return "", ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info.APIKey, r.info.APIKeyMask
}

// Progress 以 source 输出一条带请求 ID 的进度日志
func (r *Request) Progress(level string, source string, message string, fields ...any) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publishLocked(level, source, EventRequestProgress, message, Fields(fields...))
}

// self 返回实际记录的跟踪：备用请求胜出后为原请求
func (r *Request) self() *Request {
	if r == nil {
		return nil
	}
	if owner := r.owner.Load(); owner != nil {
		return owner
	}
	return r
}

// Hedge 返回首事件备用请求的跟踪，日志沿用原请求 ID 并附带原请求的状态，账号、阶段与网络计数只记在备用请求自身
func (r *Request) Hedge() *Request {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	return &Request{
		info:    RequestInfo{ID: r.info.ID, State: StateRunning, Protocol: r.info.Protocol, Model: r.info.Model, StartedAt: r.info.StartedAt},
		started: r.started, cancel: func(error) {}, begun: true, phaseStarted: now, parent: r,
	}
}

// AdoptHedge 在备用请求取得输出时并入其跟踪：reason 非空时原请求的尝试以该原因记为被取代，账号、阶段、网络计数与首事件取备用请求的，此后备用请求跟踪的记录都写入原请求
func (r *Request) AdoptHedge(hedge *Request, reason string) {
	if r == nil || hedge == nil {
		return
	}
	hedge.mu.Lock()
	defer hedge.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if reason != "" {
		r.info.Attempts = append(r.info.Attempts, Attempt{
			Account: r.info.Account, Status: StatusClientClosed, Error: reason, DurationMS: time.Since(r.attemptStarted).Milliseconds(), Superseded: true,
		})
	}
	r.info.Account, r.info.Stage, r.info.Thinking, r.info.Media = hedge.info.Account, hedge.info.Stage, hedge.info.Thinking, hedge.info.Media
	r.info.Heartbeats, r.info.UpstreamBytes = hedge.info.Heartbeats, r.info.UpstreamBytes+hedge.info.UpstreamBytes
	r.info.FirstEventMS = hedge.info.FirstEventMS
	r.info.AttemptFirstEventMS = hedge.info.AttemptFirstEventMS
	r.attemptStarted, r.attemptBytes, r.lastRead = hedge.attemptStarted, hedge.attemptBytes, hedge.lastRead
	r.lastEvent, r.lastEventKind = hedge.lastEvent, hedge.lastEventKind
	r.phase, r.phaseStarted, r.stallLogged, r.stalled = hedge.phase, hedge.phaseStarted, time.Time{}, false
	hedge.owner.Store(r)
}

// HedgeSuperseded 记录原请求先返回首事件后被取消的备用请求
func (r *Request) HedgeSuperseded(account string, duration time.Duration, reason string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info.Attempts = append(r.info.Attempts, Attempt{
		Account: account, Status: StatusClientClosed, Error: reason, DurationMS: duration.Milliseconds(), Hedge: true, Superseded: true,
	})
}

// ID 返回请求 ID
func (r *Request) ID() string {
	if r == nil {
		return ""
	}
	return r.info.ID
}

// Begin 记录生成请求的协议、模型与输入概况并输出请求开始日志
func (r *Request) Begin(protocol string, model string, stream bool, messages int, tools int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.begun = true
	r.info.Protocol, r.info.Model, r.info.Stream = protocol, model, stream
	r.info.Messages, r.info.Tools = messages, tools
	r.phase, r.phaseStarted = phaseQueued, time.Now()
	fields := []any{"", protocol, "", model, "流式", stream, "消息", messages}
	if tools > 0 {
		fields = append(fields, "工具", tools)
	}
	r.publishLocked("INFO", SourceRequest, EventRequestStarted, "请求开始", Fields(fields...))
	r.mu.Unlock()
}

// SetMedia 记录本次请求上传的附件数
func (r *Request) SetMedia(count int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.Media = count
	r.mu.Unlock()
}

// SetResponseID 记录协议响应 ID
func (r *Request) SetResponseID(responseID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.info.ResponseID = responseID
	r.mu.Unlock()
}

// AccountReady 记录已取得账号请求槽，开始一次上游尝试
func (r *Request) AccountReady(account string, model string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.info.Account = account
	if r.info.QueueMS == 0 {
		r.info.QueueMS = now.Sub(r.started).Milliseconds()
	}
	r.attemptStarted, r.attemptBytes, r.lastRead = now, 0, time.Time{}
	r.lastEvent, r.lastEventKind = time.Time{}, ""
	r.info.AttemptFirstEventMS = 0
	r.info.Heartbeats = 0
	r.setPhaseLocked(phasePreparing, now)
	fields := []any{"模型", model}
	if waited := now.Sub(r.started); waited >= time.Second {
		fields = append(fields, "排队", waited)
	}
	if len(r.info.Attempts) > 0 {
		fields = append(fields, "尝试", len(r.info.Attempts)+1)
	}
	r.publishLocked("INFO", account, EventRequestProgress, "账号开始处理", Fields(fields...))
}

// Stage 记录上游准备阶段，例如上传附件与接受条款
func (r *Request) Stage(stage string, fields ...any) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info.Stage = stage
	r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, stage, Fields(fields...))
}

// SetThinking 记录按账号模型目录选定的网页思考强度
func (r *Request) SetThinking(level string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.Thinking = level
	r.mu.Unlock()
}

// SetStage 记录当前阶段名，不输出日志，等待诊断与取消日志使用该名称
func (r *Request) SetStage(stage string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.Stage = stage
	r.mu.Unlock()
}

// UpstreamResponse 记录生成请求取得响应头
func (r *Request) UpstreamResponse(status int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.stalled {
		r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, "请求准备结束", Fields("等待", now.Sub(r.phaseStarted), "响应头", status))
		r.stalled = false
	}
	r.info.Stage = "等待模型开始输出"
	r.setPhaseLocked(phaseAwaiting, now)
}

// UpstreamRead 记录读取到的上游响应字节
func (r *Request) UpstreamRead(n int) {
	if r = r.self(); r == nil || n <= 0 {
		return
	}
	r.mu.Lock()
	r.info.UpstreamBytes += int64(n)
	r.attemptBytes += int64(n)
	r.lastRead = time.Now()
	r.mu.Unlock()
}

// UpstreamHeartbeat 记录上游等待期间的心跳帧
func (r *Request) UpstreamHeartbeat() {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.Heartbeats++
	r.mu.Unlock()
}

// UpstreamEvent 记录解码出的语义事件，kind 为 thought、text、code、media 等
func (r *Request) UpstreamEvent(kind string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	offsetMS := max(1, now.Sub(r.started).Milliseconds())
	if r.info.FirstEventMS == 0 {
		r.info.FirstEventMS = offsetMS
	}
	if r.info.AttemptFirstEventMS == 0 {
		r.info.AttemptFirstEventMS = offsetMS
	}
	switch {
	case r.phase == phaseAwaiting || r.phase == phasePreparing:
		r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, "收到首个输出", Fields("", eventName(kind), "等待", now.Sub(r.attemptStarted)))
	case r.stalled:
		r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, "模型继续输出", Fields("等待", now.Sub(r.lastEvent), "当前事件", eventName(kind)))
	}
	r.stallLogged, r.stalled = time.Time{}, false
	r.lastEvent, r.lastEventKind = now, kind
	r.info.Stage = "接收输出"
	if r.phase != phaseStreaming {
		r.setPhaseLocked(phaseStreaming, now)
	}
}

// Background 记录生成转入后台，服务开始轮询成品
func (r *Request) Background(kind string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info.Stage = "后台生成"
	r.setPhaseLocked(phaseBackground, time.Now())
	r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, "转入后台生成", Fields("", kind))
}

type failureOrigin interface {
	FailureOrigin() string
}

func errorFailureSource(err error) string {
	var origin failureOrigin
	if errors.As(err, &origin) {
		return origin.FailureOrigin()
	}
	return ""
}

// AttemptFailed 记录一次失败的上游尝试
func (r *Request) AttemptFailed(account string, status int, err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	message := SanitizeError(err.Error())
	source := errorFailureSource(err)
	duration := time.Duration(0)
	if !r.attemptStarted.IsZero() {
		duration = time.Since(r.attemptStarted)
	}
	r.info.Attempts = append(r.info.Attempts, Attempt{Account: account, Status: status, Error: message, DurationMS: duration.Milliseconds(), FailureSource: source})
	if source != "" {
		r.info.FailureSource = source
	}
}

// RetryLastAttempt 在上一次失败尝试之后实际取得下一次尝试的账号时写入重试进度日志
// 调用方保证此前已调用 AttemptFailed
func (r *Request) RetryLastAttempt() {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.info.Attempts[len(r.info.Attempts)-1]
	r.info.AttemptFirstEventMS = 0
	r.setPhaseLocked(phaseQueued, time.Now())
	r.publishLocked("WARN", last.Account, EventRequestProgress, "本次尝试失败，重试", Fields("模型", r.info.Model, "状态", last.Status, "耗时", time.Duration(last.DurationMS)*time.Millisecond, "原因", last.Error))
}

// SetUsage 记录 token 用量：最终回答的用量加上此前失败尝试的用量之和
func (r *Request) SetUsage(input int, reasoning int, reply int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	usage := r.failedUsage.plus(input, reasoning, reply)
	usage.AfterFirstTokens = r.afterFirstTokens
	r.info.Usage = &usage
	r.mu.Unlock()
}

// SetUpstreamText 只保存计数和时间，不保存正文；不足 1 ms 的突发不外推速率。
func (r *Request) SetUpstreamText(first, last time.Time, tokens, bytes int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if first.IsZero() || first.Before(r.started) || last.Before(first) {
		return
	}
	sample := &UpstreamText{
		FirstMS: first.Sub(r.started).Milliseconds(),
		LastMS:  last.Sub(r.started).Milliseconds(),
		SpanUS:  last.Sub(first).Microseconds(),
	}
	if sample.SpanUS >= 1000 && bytes > 0 {
		sample.AfterFirstEstimatedTokens = max(0, tokens)
		sample.AfterFirstBytes = bytes
	}
	r.info.UpstreamText = sample
}

// SetAfterFirstTokens 记录最终尝试在首个上游分块之后到达的输出 token 数
func (r *Request) SetAfterFirstTokens(tokens int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.afterFirstTokens = max(0, tokens)
	if r.info.Usage != nil {
		r.info.Usage.AfterFirstTokens = r.afterFirstTokens
	}
	r.mu.Unlock()
}

// AddAttemptUsage 累加一次失败尝试的 token 用量，请求的用量随之更新
func (r *Request) AddAttemptUsage(input int, reasoning int, reply int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.failedUsage = r.failedUsage.plus(input, reasoning, reply)
	usage := r.failedUsage
	r.info.Usage = &usage
	r.mu.Unlock()
}

// plus 返回加上一次尝试用量后的用量
func (u Usage) plus(input int, reasoning int, reply int) Usage {
	u.InputTokens += input
	u.ReasoningTokens += reasoning
	u.ReplyTokens += reply
	u.OutputTokens += reasoning + reply
	u.TotalTokens += input + reasoning + reply
	return u
}

// SetResult 记录上游实际模型、会话与结束原因
func (r *Request) SetResult(providerModel string, conversationID string, finishReason string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.results++
	r.info.ProviderModel, r.info.ConversationID = providerModel, conversationID
	if finishReason != "" {
		r.info.FinishReason = finishReason
	}
	r.mu.Unlock()
}

// SetToolCalls 记录本次输出的函数调用数
func (r *Request) SetToolCalls(count int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.info.ToolCalls = count
	r.mu.Unlock()
}

// SetFailureSource 记录请求的固定失败回复命中来源
func (r *Request) SetFailureSource(source string) {
	if r == nil || source == "" {
		return
	}
	r.mu.Lock()
	r.info.FailureSource = source
	r.mu.Unlock()
}

// SetContinuation 记录请求的会话续接模式与重建原因
func (r *Request) SetContinuation(mode string, reason string) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	if mode != "" {
		r.info.ContinuationMode = mode
	}
	if reason != "" {
		r.info.RebuildReason = reason
	}
	r.mu.Unlock()
}

// SetSentPromptBytes 记录实际发送给上游的提示词字节数
func (r *Request) SetSentPromptBytes(bytes int) {
	if r = r.self(); r == nil {
		return
	}
	r.mu.Lock()
	r.info.SentPromptBytes = max(0, bytes)
	r.mu.Unlock()
}

// Fail 记录请求的最终失败状态与原因
func (r *Request) Fail(status int, message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.failed = true
	r.info.Status = status
	r.info.Error = SanitizeError(message)
	r.mu.Unlock()
}

// ErrCancelled 是管理端取消请求时请求 context 的取消原因
var ErrCancelled = errors.New("request cancelled by the service administrator")

// Cancel 取消请求
func (r *Request) Cancel() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.canceled = true
	detachedCancel := r.detachedCancel
	r.mu.Unlock()
	r.cancel(ErrCancelled)
	if detachedCancel != nil {
		detachedCancel(ErrCancelled)
	}
}

// Detach 标记请求与客户端连接分离，客户端断开后请求按实际结果结束，管理端取消时以 cancel 取消分离后的 context
func (r *Request) Detach(cancel context.CancelCauseFunc) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.detached = true
	r.detachedCancel = cancel
	r.mu.Unlock()
}

// Begun 报告请求是否为生成请求
func (r *Request) Begun() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.begun
}

// Snapshot 返回请求当前信息
func (r *Request) Snapshot() RequestInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(time.Now())
}

// Finish 按 HTTP 状态与记录的结果结束请求并输出结束日志，clientGone 表示客户端已断开
func (r *Request) Finish(httpStatus int, clientGone bool) RequestInfo {
	r.mu.Lock()
	if r.finished {
		info := r.snapshotLocked(time.Now())
		r.mu.Unlock()
		return info
	}
	r.finished = true
	now := time.Now()
	switch {
	case clientGone && !r.detached && (!r.failed || r.info.Status == StatusClientClosed) || r.canceled:
		r.info.State, r.info.Status = StateCancelled, StatusClientClosed
	case r.failed || httpStatus >= 400:
		r.info.State = StateFailed
		if r.info.Status == 0 {
			r.info.Status = httpStatus
		}
	case r.info.ToolCalls > 0:
		r.info.State, r.info.Status = StateToolCalls, httpStatus
	default:
		r.info.State, r.info.Status = StateCompleted, httpStatus
	}
	stage := r.info.Stage
	r.phase = phaseDone
	r.info.Stage = ""
	info := r.snapshotLocked(now)
	if r.begun {
		level, message, fields := finishMessage(info, stage)
		r.publishLocked(level, r.sourceLocked(), EventRequestFinished, message, fields)
	}
	begun := r.begun
	r.mu.Unlock()
	active.Lock()
	delete(active.requests, info.ID)
	active.Unlock()
	if begun {
		recent.Lock()
		recent.requests = append(recent.requests, info)
		if len(recent.requests) > recentLimit {
			recent.requests = recent.requests[len(recent.requests)-recentLimit:]
		}
		recent.Unlock()
	}
	r.cancel(nil)
	return info
}

// finishMessage 返回请求结束日志的级别、名称与字段
func finishMessage(info RequestInfo, stage string) (string, string, []Field) {
	duration := time.Duration(info.DurationMS) * time.Millisecond
	fields := []any{"", info.Status, "", info.Model, "", duration}
	switch info.State {
	case StateCancelled:
		if stage != "" {
			fields = append(fields, "阶段", stage)
		}
		return "WARN", "请求取消", Fields(fields...)
	case StateFailed:
		if info.Error != "" {
			fields = append(fields, "原因", info.Error)
		}
		if info.Status < 500 {
			return "WARN", "请求失败", Fields(fields...)
		}
		return "ERROR", "请求失败", Fields(fields...)
	}
	if info.Usage != nil {
		usage := fmt.Sprintf("输入 %d · 回复 %d", info.Usage.InputTokens, info.Usage.ReplyTokens)
		if info.Usage.ReasoningTokens > 0 {
			usage = fmt.Sprintf("输入 %d · 思考 %d · 回复 %d", info.Usage.InputTokens, info.Usage.ReasoningTokens, info.Usage.ReplyTokens)
		}
		fields = append(fields, "", usage)
	}
	if sample := info.UpstreamText; sample != nil && info.State == StateCompleted {
		fields = append(fields, "上游首段正文", time.Duration(sample.FirstMS)*time.Millisecond,
			"正文后收尾", time.Duration(max(0, info.DurationMS-sample.LastMS))*time.Millisecond)
		if seconds := float64(sample.SpanUS) / 1e6; sample.SpanUS >= 1000 && sample.AfterFirstBytes > 0 {
			if sample.AfterFirstEstimatedTokens > 0 {
				fields = append(fields, "上游正文估速", fmt.Sprintf("%.1f tokens/s", float64(sample.AfterFirstEstimatedTokens)/seconds))
			}
			fields = append(fields, "上游正文", fmt.Sprintf("%.1f B/s", float64(sample.AfterFirstBytes)/seconds))
		}
	}
	if info.Thinking != "" {
		fields = append(fields, "思考强度", info.Thinking)
	}
	if info.ToolCalls > 0 {
		fields = append(fields, "工具调用", info.ToolCalls)
	}
	if info.ProviderModel != "" && info.ProviderModel != info.Model {
		fields = append(fields, "实际模型", info.ProviderModel)
	}
	return "INFO", "请求完成", Fields(fields...)
}

func (r *Request) snapshotLocked(now time.Time) RequestInfo {
	info := r.info
	info.DurationMS = now.Sub(r.started).Milliseconds()
	if info.State != StateCompleted || r.results > 1 {
		info.UpstreamText = nil
	}
	info.Attempts = append([]Attempt(nil), r.info.Attempts...)
	if r.info.Usage != nil {
		usage := *r.info.Usage
		info.Usage = &usage
	}
	return info
}

func (r *Request) sourceLocked() string {
	if r.info.Account != "" {
		return r.info.Account
	}
	return SourceRequest
}

func (r *Request) setPhaseLocked(phase requestPhase, now time.Time) {
	r.phase, r.phaseStarted = phase, now
	r.stallLogged, r.stalled = time.Time{}, false
}

func (r *Request) publishLocked(level string, source string, name string, message string, fields []Field) {
	if !Enabled(Level(level)) {
		return
	}
	var info RequestInfo
	if r.parent != nil {
		r.parent.mu.Lock()
		info = r.parent.snapshotLocked(time.Now())
		r.parent.mu.Unlock()
	} else {
		info = r.snapshotLocked(time.Now())
	}
	Publish(Event{Level: level, Source: source, Message: message, Fields: fields, Event: name, Request: &info})
}

// watch 在请求停留超过阈值时输出等待诊断
func (r *Request) watch(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.begun || r.finished {
		return
	}
	since := r.phaseStarted
	if r.phase == phaseStreaming {
		since = r.lastEvent
	}
	waited := now.Sub(since)
	if waited < stallThreshold || r.phase == phaseBackground {
		return
	}
	if !r.stallLogged.IsZero() && now.Sub(r.stallLogged) < stallRepeat {
		return
	}
	r.stallLogged, r.stalled = now, true
	waited = waited.Truncate(time.Second)
	network := []any{"心跳", r.info.Heartbeats, "网络字节", r.attemptBytes}
	if !r.lastRead.IsZero() {
		network = append(network, "最近网络", now.Sub(r.lastRead).Truncate(100*time.Millisecond))
	}
	var message string
	var fields []any
	switch r.phase {
	case phaseQueued:
		message, fields = "等待可用账号", []any{"已等待", waited, "当前", r.stageOr("选择账号"), "模型", r.info.Model}
	case phasePreparing:
		message, fields = "请求准备等待", []any{"已等待", waited, "当前", r.stageOr("发送生成请求"), "模型", r.info.Model}
	case phaseAwaiting:
		message, fields = "等待模型开始输出", append([]any{"已等待", waited, "模型", r.info.Model}, network...)
	case phaseStreaming:
		message, fields = "等待模型继续输出", append([]any{"已等待", waited, "最近事件", eventName(r.lastEventKind)}, network...)
	default:
		return
	}
	r.publishLocked("INFO", r.sourceLocked(), EventRequestProgress, message, Fields(fields...))
}

func (r *Request) stageOr(fallback string) string {
	if r.info.Stage != "" {
		return r.info.Stage
	}
	return fallback
}

// ActiveRequests 返回按开始时间排序的活动生成请求
func ActiveRequests() []RequestInfo {
	active.Lock()
	requests := make([]*Request, 0, len(active.requests))
	for _, request := range active.requests {
		requests = append(requests, request)
	}
	active.Unlock()
	result := make([]RequestInfo, 0, len(requests))
	for _, request := range requests {
		if request.Begun() {
			result = append(result, request.Snapshot())
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].StartedAt.Before(result[j].StartedAt) })
	return result
}

// recentLimit 是保留的最近结束生成请求数
const recentLimit = 20

// recent 按结束顺序保存最近结束的生成请求
var recent struct {
	sync.Mutex
	requests []RequestInfo
}

// RecentRequests 返回最近结束的生成请求，最新结束的在前
func RecentRequests() []RequestInfo {
	recent.Lock()
	defer recent.Unlock()
	result := make([]RequestInfo, len(recent.requests))
	for index, info := range recent.requests {
		result[len(result)-1-index] = info
	}
	return result
}

// ActiveCount 返回活动生成请求数
func ActiveCount() int {
	return len(ActiveRequests())
}

// CancelRequest 取消指定的活动请求
func CancelRequest(id string) bool {
	active.Lock()
	request := active.requests[id]
	active.Unlock()
	if request == nil {
		return false
	}
	request.Cancel()
	return true
}

// Watch 每秒检查一次活动请求的等待状态，直到 ctx 结束
func Watch(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			active.Lock()
			requests := make([]*Request, 0, len(active.requests))
			for _, request := range active.requests {
				requests = append(requests, request)
			}
			active.Unlock()
			for _, request := range requests {
				request.watch(now)
			}
		}
	}
}

func eventName(kind string) string {
	switch kind {
	case "thought":
		return "思考"
	case "text":
		return "正文"
	case "code":
		return "代码"
	case "media":
		return "媒体"
	case "image_progress":
		return "生图进度"
	case "":
		return "无"
	}
	return kind
}

func newRequestID() string {
	var value [6]byte
	_, _ = rand.Read(value[:])
	return "req_" + hex.EncodeToString(value[:])
}
