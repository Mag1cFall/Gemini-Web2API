package adapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/tokencount"
)

// generationMedia 是请求对生成媒体的要求
type generationMedia struct {
	// requireImage 表示请求必须返回生成图片
	requireImage bool
	// aspectRatio 为生成媒体的宽高比
	aspectRatio string
	// imageCount 为 Create image 一次生成的张数
	imageCount int
	// thinkingExplicit 表示客户端显式指定了思考强度，-task 模型据此允许使用同一模型 Chat 策略支持的档位
	thinkingExplicit bool
}

type generationResult struct {
	claim          *tipClaim
	Accumulator    *EventAccumulator
	Client         *gemini.Client
	ConversationID string
	ResponseID     string
	Model          string
	ProviderModel  string
	// StopSequence 是截断正文的停止序列
	StopSequence string
	// Truncated 表示输出达到请求的输出上限后被截断
	Truncated bool
	// FirstEventTokens 仅用于保留旧版管理日志的 after_first_tokens，不用于测速。
	FirstEventTokens int
	textSample upstreamTextSample
	// MCPCalls 是本轮请求经官网自定义应用回调本机 MCP 服务执行的工具调用
	MCPCalls []gemini.MCPToolCall
}

// upstreamTextSample 仅观察本次尝试主候选的上游正文，不代表客户端实际收到的分块。
type upstreamTextSample struct {
	first, last     string
	firstAt, lastAt time.Time
	rewritten       bool
}

func (s *upstreamTextSample) observe(event gemini.Event, acc *EventAccumulator, at time.Time) {
	if event.Kind != gemini.EventText || event.Candidate != 0 || s.rewritten {
		return
	}
	text := acc.Primary().Text
	if text == s.last || s.firstAt.IsZero() && strings.TrimSpace(text) == "" {
		return
	}
	// 追加事件已由 Apply 拼接。快照改写时先前的分块不再可比，不能按差值测速。
	if (event.Snapshot != "" || event.Operation != gemini.SnapshotAppend) && !strings.HasPrefix(text, s.last) {
		s.rewritten = true
		return
	}
	if s.firstAt.IsZero() {
		s.first, s.firstAt = text, at
	}
	s.last, s.lastAt = text, at
}

func (s *upstreamTextSample) record(trace *logging.Request) {
	if trace == nil || s.rewritten || s.firstAt.IsZero() {
		return
	}
	// 仅在成功后分词，首末使用相同的本地词表，不混入上游用量或失败尝试。
	tokens := 0
	if len(s.last) > len(s.first) {
		tokens = max(0, tokencount.Text(s.last)-tokencount.Text(s.first))
	}
	trace.SetUpstreamText(s.firstAt, s.lastAt, tokens, len(s.last)-len(s.first))
}

type adapterEmitError struct{ err error }

func (e adapterEmitError) Error() string { return e.err.Error() }
func (e adapterEmitError) Unwrap() error { return e.err }

type accountContextError struct {
	err *gemini.ProtocolError
	// tokens 是新会话尝试需要的输入 token 数，续接已有会话时为 0
	tokens int
}

func (e *accountContextError) Error() string { return e.err.Error() }
func (e *accountContextError) Unwrap() error { return e.err }

// outputMismatchError 是回答不符合请求要求的输出形式时的可重试错误，validation 表示结构化输出没有通过解析或校验，correction 表示回答声称工具不可用、重新生成时附带纠正说明
type outputMismatchError struct {
	err        *gemini.ProtocolError
	validation bool
	correction toolCorrectionKind
}

// correctableKey 是请求上下文中报告本次回答能否作废并带纠正说明重新生成的函数
type correctableKey struct{}

func canCorrectBeforeOutput(visible bool, regenerated int, key string, newSession, rebuildable bool) bool {
	return !visible && regenerated < regenerations && (key == "" || newSession || rebuildable)
}

// toolOpeningHoldBytes 是带工具的回答开头扣住正文的字节数，期间没有出现声称或拒答的谓语才开始实时输出
const toolOpeningHoldBytes = 600

func (e *outputMismatchError) Error() string { return e.err.Error() }
func (e *outputMismatchError) Unwrap() error { return e.err }

// errSnapshotDiverged 是上游改写了已发给客户端的内容且找不到继续输出的位置时的错误
var errSnapshotDiverged = &gemini.ProtocolError{HTTPStatus: 502, Message: "Gemini Web 改写了已发出的内容"}

type streamProjection struct {
	bridge        ToolBridge
	bufferText    bool
	bufferThought bool
	// gateCalls 表示正文扣到结束时仍实时输出调用块之前的部分
	gateCalls bool
	// heldText 是已到达但可能属于调用块开头的正文尾部
	heldText string
	// holdOpening 表示正文开头仍扣住，用于在发出前识别声称工具不可用的回答
	holdOpening bool
	// quotaClaim 表示扣住的开头已出现额度声称，之后扣到回答结束
	quotaClaim     bool
	includeThought bool
	// sentText 是已发出的正文
	sentText strings.Builder
	// sentThought 是已发出的思考
	sentThought strings.Builder
	// textRunes 是已发出的正文在当前正文快照中的 rune 位置
	textRunes int
	// textRewritten 表示上游改写过已发出的正文
	textRewritten bool
	visibleOutput bool
	holdLocalText bool
}

func newStreamProjection(bridge ToolBridge, includeThought bool) *streamProjection {
	disallowHostedTools := bridge.disallowsHostedTools()
	holdAll := len(bridge.JSONSchema) > 0 || len(bridge.Enum) > 0 || bridge.WebSearch || bridge.RequireImageGeneration || bridge.RequireCodeExecution || bridge.RequireHostedTool || disallowHostedTools || fakeStream.Load()
	return &streamProjection{
		bridge:         bridge,
		bufferText:     len(bridge.Definitions) > 0 || holdAll,
		bufferThought:  bridge.RequireImageGeneration || disallowHostedTools || fakeStream.Load(),
		gateCalls:      len(bridge.Definitions) > 0 && !holdAll,
		holdOpening:    len(bridge.Definitions) > 0 && !holdAll,
		includeThought: includeThought,
	}
}

func (p *streamProjection) holdForLocalMCP() {
	if p == nil {
		return
	}
	p.holdLocalText = true
	p.bufferText = true
	p.gateCalls = false
}

func (p *streamProjection) project(event gemini.Event, emit func(gemini.Event) error) error {
	if usageOnly(event) && !p.visibleOutput {
		holdLocal := p.holdLocalText
		*p = *newStreamProjection(p.bridge, p.includeThought)
		if holdLocal {
			p.holdForLocalMCP()
		}
		return nil
	}
	if event.Candidate != 0 {
		return nil
	}
	if event.Kind == gemini.EventCode || event.Kind == gemini.EventMedia || event.Kind == gemini.EventMCPTool {
		p.bufferText = true
		p.gateCalls = false
		return nil
	}
	if event.Kind != gemini.EventText && event.Kind != gemini.EventThought {
		return nil
	}
	if event.Kind == gemini.EventThought && !p.includeThought {
		return nil
	}
	if event.Operation != gemini.SnapshotAppend {
		var aligned bool
		if event, aligned = p.realign(event); !aligned {
			return errSnapshotDiverged
		}
	}
	if event.Kind == gemini.EventText && p.gateCalls {
		safe, held, call := splitCallGate(p.sentText.String(), p.heldText+event.Delta)
		p.gateCalls = !call
		if opening := safe + held; p.holdOpening && !call && (p.quotaClaim || len(opening) < toolOpeningHoldBytes || p.excuseOpening(opening)) {
			p.heldText = opening
			return nil
		}
		p.holdOpening = false
		p.heldText = held
		if safe == "" {
			return nil
		}
		event.Delta = safe
		return p.send(event, emit)
	}
	buffered := p.bufferText
	if event.Kind == gemini.EventThought {
		buffered = p.bufferThought
	}
	if event.Kind == gemini.EventText && p.sentText.Len() == 0 {
		event.Delta = p.heldText + event.Delta
		if strings.TrimSpace(event.Delta) == "" {
			p.heldText = event.Delta
			return nil
		}
		p.heldText = ""
	}
	if buffered || event.Delta == "" {
		return nil
	}
	return p.send(event, emit)
}

// excuseOpening 报告扣住的正文开头是否出现额度声称或不超过 toolRefusalMaxRunes 个字符的拒答谓语，出现额度声称时记入 quotaClaim
func (p *streamProjection) excuseOpening(opening string) bool {
	p.quotaClaim = matches(toolQuotaClaims, opening)
	return p.quotaClaim || toolRefusalOpening(opening)
}

// keepSentText 在上游改写过已发出内容时把最终正文换成客户端收到的内容加上尚未发出的部分
func (p *streamProjection) keepSentText(output *CandidateOutput) {
	if !p.textRewritten {
		return
	}
	text := []rune(output.Text)
	output.Text = p.sentText.String() + string(text[min(p.textRunes, len(text)):])
}

// send 发出一段增量并记录已发出的内容
func (p *streamProjection) send(event gemini.Event, emit func(gemini.Event) error) error {
	if err := emit(event); err != nil {
		return err
	}
	if event.Kind == gemini.EventThought {
		p.sentThought.WriteString(event.Delta)
	} else {
		p.sentText.WriteString(event.Delta)
		p.textRunes += len([]rune(event.Delta))
	}
	p.visibleOutput = true
	return nil
}

// realign 把改写快照的事件换算成已发出内容之后的追加，并把发出位置移到已发出内容在新快照中的结尾，已发出内容保持客户端收到的原文，找不到结尾时 aligned 为 false
func (p *streamProjection) realign(event gemini.Event) (result gemini.Event, aligned bool) {
	sent := p.sentText.String()
	if event.Kind == gemini.EventThought {
		sent = p.sentThought.String()
	}
	snapshot := []rune(event.Snapshot)
	position, aligned := alignedLength([]rune(sent), snapshot)
	if !aligned {
		return event, false
	}
	if event.Kind == gemini.EventText {
		p.textRunes, p.heldText = position, ""
		p.textRewritten = p.textRewritten || !strings.HasPrefix(event.Snapshot, sent)
	}
	event.Delta = string(snapshot[position:])
	event.Operation = gemini.SnapshotAppend
	return event, true
}

const (
	// alignWindow 是重新定位时比较的已发出内容末尾的最大 rune 数
	alignWindow = 200
	// alignMinimum 是认定为同一段内容的最短末尾 rune 数
	alignMinimum = 8
)

// alignedLength 返回已发出内容的结尾在新快照中的 rune 位置：已发出内容仍是快照前缀时为其长度，否则取其末尾在快照中最接近原位置的匹配，没有匹配时 aligned 为 false
func alignedLength(sent, snapshot []rune) (position int, aligned bool) {
	prefix := 0
	for prefix < len(sent) && prefix < len(snapshot) && sent[prefix] == snapshot[prefix] {
		prefix++
	}
	if prefix == len(sent) {
		return prefix, true
	}
	text, expected := string(snapshot), len(string(sent))
	distance := func(end int) int { return max(end-expected, expected-end) }
	for size := min(len(sent), alignWindow); size >= alignMinimum; size-- {
		tail := string(sent[len(sent)-size:])
		best := -1
		for offset := 0; ; {
			index := strings.Index(text[offset:], tail)
			if index < 0 {
				break
			}
			if end := offset + index + len(tail); best < 0 || distance(end) < distance(best) {
				best = end
			}
			offset += index + 1
		}
		if best >= 0 {
			return utf8.RuneCountInString(text[:best]), true
		}
	}
	return 0, false
}

// assistantTurnStart 是转录末尾留出的助手轮开头
const assistantTurnStart = "<|im_start|>assistant\n"

// correctedPrompt 把纠正说明作为系统块写在提示词末尾的助手轮之前，单条消息的提示词接在末尾
func correctedPrompt(prompt, correction string) string {
	if body, transcript := strings.CutSuffix(prompt, assistantTurnStart); transcript {
		return body + "<|im_start|>system\n" + correction + "\n<|im_end|>\n" + assistantTurnStart
	}
	return prompt + "\n\n" + correction
}

// partialCallPattern 匹配正文末尾可能是调用块开头前缀的部分
var partialCallPattern = regexp.MustCompile(`\\?\[\s*(?:C(?:a(?:l(?:l\s*(?:\\?(?::[^\]\r\n\\]*\\?)?)?)?)?)?)?$|\\$`)

// splitCallGate 把 sent 之后待输出的正文分为可以输出的部分与暂扣的尾部：代码以外出现调用块开头时从调用块起全部暂扣，前面有未闭合的反引号串时所在行写完才报告 call，其余情况立即报告；否则暂扣可能是调用块开头前缀的尾部与末尾空白
func splitCallGate(sent, text string) (safe string, held string, call bool) {
	cut := len(text)
	if callStartPattern.MatchString(text) {
		all := sent + text
		if location := firstCallStart(all); location != nil {
			_, unclosed := codeSpanAt(all, location[0])
			cut, call = max(location[0]-len(sent), 0), !unclosed || strings.Contains(all[location[1]:], "\n")
		}
	}
	if location := partialCallPattern.FindStringIndex(text); location != nil && !call && location[0] < cut {
		cut = location[0]
	}
	cut = len(strings.TrimRightFunc(text[:cut], unicode.IsSpace))
	return text[:cut], text[cut:], call
}

// sessionPolicy 是带会话键的请求在会话未登记或无法续接时的处理方式
type sessionPolicy int

const (
	// sessionCreate 在会话键未登记时新建会话并登记到该键
	sessionCreate sessionPolicy = iota
	// sessionContinue 只续接已登记的会话
	sessionContinue
	// sessionRebuild 续接已登记的会话，会话未登记或无法续接时在首个可见输出前以重建的完整历史新建会话
	sessionRebuild
)

// previousResponsePolicy 返回只有会话标识的请求的处理方式：带 previous_response_id 时只续接已登记的会话
func previousResponsePolicy(previousResponseID string) sessionPolicy {
	if previousResponseID != "" {
		return sessionContinue
	}
	return sessionCreate
}

func runGeneration(
	ctx context.Context,
	pool *balancer.AccountPool,
	sessionKey string,
	policy sessionPolicy,
	modelName string,
	responseID string,
	media generationMedia,
	thinkingLevel gemini.ThinkingLevel,
	bridge ToolBridge,
	prepare func(*gemini.Client, bool) (string, []gemini.FileData, error),
	onEvent func(gemini.Event) error,
	projection *streamProjection,
) (generationResult, string, error) {
	trace := logging.FromContext(ctx)
	result, accountID, err := runGenerationAttempts(ctx, pool, sessionKey, policy, modelName, responseID, media, thinkingLevel, bridge, prepare, onEvent, projection)
	err = accountSessionError(cancelledError(ctx, err))
	if err != nil {
		trace.SetFailureSource(gemini.FailureSource(err))
		trace.Fail(upstreamStatus(err), err.Error())
		return result, accountID, err
	}
	trace.SetUsage(result.Accumulator.Usage.PromptTokens, result.Accumulator.Usage.ThoughtTokens, result.Accumulator.Usage.CompletionTokens)
	trace.SetAfterFirstTokens(max(0, result.Accumulator.Usage.ThoughtTokens+result.Accumulator.Usage.CompletionTokens-result.FirstEventTokens))
	trace.SetResult(result.ProviderModel, result.Accumulator.Session.CID, string(result.Accumulator.FinishReason))
	plainText := !result.Truncated && result.StopSequence == "" && result.Accumulator.FinishReason == gemini.FinishStop
	if len(bridge.Definitions) > 0 {
		if _, calls, err := bridge.truncated(result.Truncated).Parse(result.Accumulator.Primary().Text); err == nil {
			trace.SetToolCalls(len(calls))
			plainText = plainText && len(calls) == 0
		} else {
			plainText = false
		}
	}
	if plainText {
		result.textSample.record(trace)
	}
	return result, accountID, nil
}

// cancelledError 在管理端取消请求时把失败换成 499 取消错误，其余错误原样返回
func cancelledError(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), logging.ErrCancelled) {
		return &gemini.ProtocolError{HTTPStatus: logging.StatusClientClosed, Message: logging.ErrCancelled.Error()}
	}
	return err
}

// accountSessionError 把账号会话失效与续签失败改为写明账号原因的 503，客户端凭据错误只由本服务 API key 校验返回 401
func accountSessionError(err error) error {
	if !errors.Is(err, gemini.ErrSignedOut) {
		return err
	}
	return &gemini.ProtocolError{HTTPStatus: http.StatusServiceUnavailable, Message: "Gemini 账号会话失效：" + err.Error(), Retryable: true, Cause: err}
}

func runGenerationAttempts(
	ctx context.Context,
	pool *balancer.AccountPool,
	sessionKey string,
	policy sessionPolicy,
	modelName string,
	responseID string,
	media generationMedia,
	thinkingLevel gemini.ThinkingLevel,
	bridge ToolBridge,
	prepare func(*gemini.Client, bool) (string, []gemini.FileData, error),
	onEvent func(gemini.Event) error,
	projection *streamProjection,
) (generationResult, string, error) {
	trace := logging.FromContext(ctx)
	trace.SetResponseID(responseID)
	visibleOutput := func() bool { return projection != nil && projection.visibleOutput }
	requestedModel := config.MapModel(modelName)
	if err := modelKnown(ctx, pool, modelName); err != nil {
		return generationResult{}, "", err
	}
	trace.SetContinuation("new", "")
	rebuildable := policy == sessionRebuild || isHistoryKey(sessionKey)
	if _, _, _, exists := conversations.get(sessionKey); policy == sessionRebuild && !exists {
		if sessionKey != "" {
			trace.Progress("INFO", "", "未找到已确认的会话，使用完整历史重建")
			trace.SetContinuation("rebuild", "session_missing")
		}
		sessionKey = ""
	}
	releaseSession := func() {}
	if policy == sessionCreate && sessionKey != "" {
		var err error
		releaseSession, err = conversations.acquire(ctx, sessionKey)
		if err != nil {
			return generationResult{}, "", err
		}
	}
	defer releaseSession()
	var alias string
	if policy == sessionCreate {
		sessionKey, alias = conversations.resolveAlias(sessionKey)
	}
	newSession := policy == sessionCreate || sessionKey == ""
	if policy == sessionCreate && sessionKey != "" {
		_, _, _, exists := conversations.get(sessionKey)
		newSession = !exists
	}

	excludedAccountIDs := make(map[string]struct{})
	// promptTokens 是新会话尝试因窗口不足失败时需要的输入 token 数，之后选号跳过上下文窗口装不下它的账号
	var promptTokens atomic.Int64
	ctx = balancer.ContextWithPromptTokens(ctx, &promptTokens)
	regenerated, regenerating := 0, false
	// 声称工具不可用的回答只在首个可见输出前、还能在新会话重新生成时作废
	ctx = context.WithValue(ctx, correctableKey{}, func() bool {
		return canCorrectBeforeOutput(visibleOutput(), regenerated, sessionKey, newSession, rebuildable)
	})
	availableAccounts := pool.Size()
	if availableAccounts == 0 {
		return generationResult{}, "", noAccountError(ctx, pool, modelName)
	}
	requestAttempts := 1
	if sessionKey == "" || newSession {
		requestAttempts = accountAttempts(availableAccounts)
	}
	usedRequestAttempts := 0
	// switches 是非额度失败后已换账号的次数，quotaSwitchCount 是额度失败后已换账号的次数，pinned 是非额度换号次数用尽后同号重新生成的账号
	switches, quotaSwitchCount, pinned := 0, 0, ""
	nonQuotaSwitchExhausted := func() bool {
		limit := accountSwitches.Load()
		return limit >= 0 && switches >= int(limit)
	}
	quotaSwitchExhausted := func() bool {
		limit := quotaSwitches.Load()
		return limit >= 0 && quotaSwitchCount >= int(limit)
	}
	// avoid 在非额度失败后排除失败的账号；换号次数用尽时改为只在该账号上重新生成
	avoid := func(accountID string) {
		if nonQuotaSwitchExhausted() {
			pinned = accountID
			return
		}
		switches++
		excludedAccountIDs[accountID] = struct{}{}
	}
	lastAccountID := ""
	rebuildOnAccount := ""
	lastFailedAt := time.Time{}
	lastFailedAccount := ""
	var lastErr error
	// recoverAccounts 在账号都因频率限制不可用且一分钟内恢复时等待恢复并重新选号，首个可见输出之后不等待
	recoverAccounts := func() bool {
		if visibleOutput() || regenerated >= regenerations || !awaitAccountRecovery(ctx, pool, requestedModel) {
			return false
		}
		regenerated++
		usedRequestAttempts = 0
		clear(excludedAccountIDs)
		return true
	}
	// attemptsLeft 判断还能继续选号，账号都已试过且最后的错误是频率限制且未达额度换号上限时先等待恢复
	attemptsLeft := func() bool {
		if len(excludedAccountIDs) < availableAccounts || regenerating {
			return true
		}
		return rateLimitError(lastErr) && !quotaSwitchExhausted() && recoverAccounts()
	}
	// retryPending 表示上一次尝试失败后要换号重试，取得下一个账号时才写入重试日志
	retryPending := false
	rebuild := func(reason string) {
		trace.SetContinuation("rebuild", reason)
		sessionKey, newSession, requestAttempts = "", true, accountAttempts(availableAccounts)
	}
	for attemptsLeft() {
		selectionKey := sessionKey
		requiredAccount := rebuildOnAccount
		sameAccountRebuild := rebuildOnAccount != ""
		if newSession {
			selectionKey = ""
		} else if sessionKey != "" {
			_, owner, _, ok := conversations.get(sessionKey)
			if !ok || owner == "" {
				if !rebuildable || visibleOutput() {
					return generationResult{}, "", &gemini.ProtocolError{HTTPStatus: 400, Message: "未知会话标识，请发送完整历史重建会话"}
				}
				trace.Progress("INFO", "", "未找到已确认的会话，使用完整历史重建")
				rebuild("session_missing")
				continue
			}
			requiredAccount = owner
		}
		trace.SetStage("等待账号")
		excluded := excludedAccountIDs
		if pinned != "" {
			excluded = pool.OtherAccounts(pinned)
		}
		if _, excludedLast := excluded[lastFailedAccount]; !lastFailedAt.IsZero() && excludedLast && len(excludedAccountIDs) < availableAccounts {
			if err := waitSwitchInterval(ctx, lastFailedAt, lastFailedAccount, ""); err != nil {
				return generationResult{}, lastAccountID, err
			}
		}
		acquire := pool.AcquireForGeneration
		if requiredAccount != "" {
			acquire, selectionKey = pool.AcquireForConversationGeneration, requiredAccount
		}
		client, accountID, releaseRequest, localExclusive, err := acquire(ctx, selectionKey, requestedModel, excluded)
		if err != nil {
			return generationResult{}, accountID, err
		}
		rebuildOnAccount = ""
		if client == nil && sameAccountRebuild && !visibleOutput() {
			trace.Progress("INFO", accountID, "原会话账号不可用，重新选择账号并发送完整历史")
			continue
		}
		if client == nil && bridge.correction == correctReadPromise {
			return generationResult{}, lastAccountID, lastErr
		}
		if client == nil && regenerating {
			regenerating = false
			clear(excludedAccountIDs)
			continue
		}
		attemptRegenerating := regenerating
		regenerating = false
		if client == nil {
			if sessionKey != "" && !newSession && accountID != "" {
				reason := pool.PublicAccountReason(ctx, accountID, requestedModel)
				if rebuildable && !visibleOutput() {
					trace.Progress("INFO", accountID, "原会话账号不可用，重新选择账号并发送完整历史", "原因", reason)
					rebuild("account_unavailable")
					continue
				}
				return generationResult{}, accountID, &gemini.ProtocolError{HTTPStatus: 503, Message: fmt.Sprintf("The Gemini Web account that holds this conversation is unavailable (%s) and the conversation has no saved history to continue on another account", reason)}
			}
			if (lastErr == nil || rateLimitError(lastErr) && !quotaSwitchExhausted()) && recoverAccounts() {
				continue
			}
			if lastErr != nil {
				return generationResult{}, lastAccountID, lastErr
			}
			return generationResult{}, accountID, noAccountError(ctx, pool, requestedModel)
		}
		if err := waitSwitchInterval(ctx, lastFailedAt, lastFailedAccount, accountID); err != nil {
			releaseRequest()
			return generationResult{}, lastAccountID, err
		}
		if retryPending {
			trace.RetryLastAttempt()
			retryPending = false
		}
		if projection != nil && !projection.visibleOutput {
			holdLocal := projection.holdLocalText
			*projection = *newStreamProjection(projection.bridge, projection.includeThought)
			if holdLocal {
				projection.holdForLocalMCP()
			}
		}
		attemptSessionKey, attemptNewSession := sessionKey, newSession
		var attemptLocalCalled atomic.Bool
		run := func(ctx context.Context, client *gemini.Client, accountID string, emit func(gemini.Event) error) (generationResult, error) {
			return runGenerationWithClient(ctx, pool, client, accountID, attemptSessionKey, attemptNewSession, requestedModel, responseID, media, thinkingLevel, bridge, prepare, &attemptLocalCalled, emit)
		}
		var target *hedgeTarget
		// A slow continuation must not race an unrelated account or a fresh web chat.
		if !localExclusive {
			if delay, ok := hedgeDelay(requestedModel); ok && bridge.correction != correctReadPromise && newSession && !sameAccountRebuild {
				hedgeSessionKey := sessionKey
				target = &hedgeTarget{delay: delay, excluded: excludedAccountIDs, run: func(ctx context.Context, client *gemini.Client, accountID string, emit func(gemini.Event) error) (generationResult, error) {
					return runGenerationWithClient(ctx, pool, client, accountID, hedgeSessionKey, true, requestedModel, responseID, media, thinkingLevel, bridge, prepare, &attemptLocalCalled, emit)
				}}
			}
		}
		result, winnerID, err := raceFirstEvent(ctx, pool, requestedModel, client, accountID, releaseRequest, !localExclusive, run, onEvent, target)
		accountID = winnerID
		if err == nil {
			conversations.rememberWinner(pool, result, accountID, alias)
			result.Model = cmp.Or(result.Model, requestedModel)
			if projection != nil {
				projection.keepSentText(result.Accumulator.candidate(0))
			}
			return result, accountID, nil
		}
		if lastErr == nil || !isAccountContextError(err) {
			lastErr, lastAccountID = err, accountID
		}
		lastFailedAt, lastFailedAccount = time.Now(), accountID
		if tokens := accountContextTokens(err); tokens > int(promptTokens.Load()) {
			promptTokens.Store(int64(tokens))
			trace.Progress("WARN", accountID, "排除上下文窗口装不下请求的账号", "所需 tokens", tokens)
		}
		if ctx.Err() != nil {
			return generationResult{}, accountID, err
		}
		if attemptLocalCalled.Load() {
			status := upstreamStatus(err)
			if status < 400 {
				status = http.StatusBadGateway
			}
			trace.AttemptFailed(accountID, status, err)
			return generationResult{}, accountID, &gemini.ProtocolError{
				HTTPStatus: status,
				Code:       status,
				Message:    fmt.Sprintf("本机工具已执行，停止自动重试或重新生成以免重复执行：%s", err.Error()),
				Retryable:  false,
				Cause:      err,
			}
		}
		var mismatch *outputMismatchError
		if bridge.correction == correctReadPromise { // never loop a failed repair
			return generationResult{}, accountID, err
		}
		if errors.As(err, &mismatch) && mismatch.correction != noToolCorrection {
			bridge.correction = mismatch.correction
			if mismatch.correction == correctReadPromise {
				// No visible output or tool execution. Rebuild from the caller's full input on the same account.
				trace.AttemptFailed(accountID, upstreamStatus(err), err)
				pinned = accountID
				rebuild("tool_output_mismatch")
				regenerated++
				regenerating, retryPending = true, true
				continue
			}
		}
		if errors.Is(err, gemini.ErrConversationLost) && rebuildable && !newSession && !visibleOutput() {
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			trace.Progress("INFO", accountID, "原网页会话无法安全续接，优先在同一账号发送完整历史")
			retryPending = true
			rebuildOnAccount = accountID
			rebuild("conversation_lost")
			continue
		}
		if errors.Is(err, gemini.ErrGuestAttachments) && !pool.RetryAfter(ctx, requestedModel).IsZero() && (sessionKey == "" || newSession || rebuildable) {
			retrying := recoverAccounts()
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			retryPending = retrying
			if !retrying {
				return generationResult{}, accountID, noAccountError(ctx, pool, requestedModel)
			}
			if sessionKey != "" && !newSession {
				rebuild("guest_attachments")
			} else {
				sessionKey, newSession, requestAttempts = "", true, accountAttempts(availableAccounts)
			}
			continue
		}
		if rebuildable && sessionKey != "" && !newSession && !visibleOutput() && (isAccountContextError(err) || errors.Is(err, gemini.ErrGuestAttachments) || retryableAccountError(err)) {
			transient := transientGenerationError(err)
			isQuota := quotaSwitchError(err)
			if isQuota && quotaSwitchExhausted() || !isAccountContextError(err) && !errors.Is(err, gemini.ErrGuestAttachments) && !isQuota && !transient && nonQuotaSwitchExhausted() {
				trace.AttemptFailed(accountID, upstreamStatus(err), err)
				return generationResult{}, accountID, err
			}
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			retryPending = true
			switch {
			case isAccountContextError(err) || errors.Is(err, gemini.ErrGuestAttachments):
				excludedAccountIDs[accountID] = struct{}{}
			case isQuota:
				quotaSwitchCount++
				excludedAccountIDs[accountID] = struct{}{}
			default:
				avoid(accountID)
			}
			if transient && !visibleOutput() && regenerated < regenerations {
				regenerated++
				regenerating = true
			}
			switch {
			case isAccountContextError(err):
				rebuild("context_limit")
			case errors.Is(err, gemini.ErrGuestAttachments):
				rebuild("guest_attachments")
			case gemini.IsHighDemandModelMismatch(err):
				rebuild("high_demand")
			case isOutputMismatchError(err):
				rebuild("output_mismatch")
			case isQuota:
				rebuild("quota")
			default:
				rebuild("retryable_failure")
			}
			continue
		}
		if isAccountContextError(err) {
			if sessionKey != "" && !newSession {
				return generationResult{}, accountID, err
			}
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			retryPending = true
			excludedAccountIDs[accountID] = struct{}{}
			regenerating = attemptRegenerating
			continue
		}
		if transientGenerationError(err) && (sessionKey == "" || newSession) && regenerated < regenerations && !visibleOutput() {
			regenerated++
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			retryPending = true
			avoid(accountID)
			regenerating = true
			continue
		}
		isQuota := quotaSwitchError(err)
		limitHit := false
		if isQuota {
			limitHit = quotaSwitchExhausted()
		} else {
			usedRequestAttempts++
			limitHit = usedRequestAttempts >= requestAttempts || nonQuotaSwitchExhausted()
		}
		if (sessionKey != "" && !newSession) || limitHit || !retryableAccountError(err) || visibleOutput() {
			retrying := rateLimitError(err) && !limitHit && retryableAccountError(err) && recoverAccounts()
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			retryPending = retrying
			if retrying {
				continue
			}
			if sessionKey != "" && !newSession && visibleOutput() && isOutputMismatchError(err) {
				conversations.delete(sessionKey)
			}
			return generationResult{}, accountID, err
		}
		if isQuota {
			quotaSwitchCount++
		} else {
			switches++
		}
		trace.AttemptFailed(accountID, upstreamStatus(err), err)
		retryPending = true
		excludedAccountIDs[accountID] = struct{}{}
	}
	return generationResult{}, lastAccountID, lastErr
}

// accountSwitches 是非额度失败时一个请求最多换账号的次数，小于 0 时每个可用账号各试一次
var accountSwitches atomic.Int64

// quotaSwitches 是额度用尽时一个请求最多换账号的次数，小于 0 时不限制
var quotaSwitches atomic.Int64

// accountSwitchInterval 是同一请求内换到另一个账号前的最短等待间隔（纳秒），0 表示不等待
var accountSwitchInterval atomic.Int64

func init() {
	accountSwitches.Store(-1)
	quotaSwitches.Store(-1)
}

// SetAccountSwitches 设置非额度失败时一个请求最多换账号的次数，小于 0 时每个可用账号各试一次，下一个请求生效
func SetAccountSwitches(limit int) {
	accountSwitches.Store(int64(limit))
}

// SetQuotaSwitches 设置额度用尽时一个请求最多换账号的次数，小于 0 时不限制，下一个请求生效
func SetQuotaSwitches(limit int) {
	quotaSwitches.Store(int64(limit))
}

// SetAccountSwitchInterval 设置同一请求内换到另一个账号前的最短等待间隔，0 表示关闭，下一个请求生效
func SetAccountSwitchInterval(interval time.Duration) {
	accountSwitchInterval.Store(int64(max(interval, 0)))
}

// waitSwitchInterval 在同一请求内换到另一个账号前从上次失败起等满 ACCOUNT_SWITCH_INTERVAL，同号重生成或未开启时不等待，ctx 结束立即返回
func waitSwitchInterval(ctx context.Context, failedAt time.Time, failedAccount, nextAccount string) error {
	interval := time.Duration(accountSwitchInterval.Load())
	if interval <= 0 || failedAt.IsZero() || nextAccount == failedAccount {
		return nil
	}
	wait := time.Until(failedAt.Add(interval))
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// accountAttempts 返回非额度失败时新会话请求最多尝试的账号数
func accountAttempts(available int) int {
	if limit := accountSwitches.Load(); limit >= 0 {
		return min(available, int(limit)+1)
	}
	return available
}

// awaitAccountRecovery 在账号全部冷却且最早的账号在 modelRecoveryWindow 内恢复时等到恢复，返回是否等待完成
func awaitAccountRecovery(ctx context.Context, pool *balancer.AccountPool, modelID string) bool {
	recoverAt := pool.RetryAfter(ctx, modelID)
	wait := time.Until(recoverAt)
	if recoverAt.IsZero() || wait > recoveryWindow(pool) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

// regenerations 是首个可见输出之前生成流中断、5xx、固定失败文字或输出不符合请求要求时重新生成的次数上限，优先换用其他账号，没有其他账号时回到失败的账号
const regenerations = 3

// markLocalToolEvent 仅在请求挂载了本机应用时把工具进度事件计为本机工具已执行，避免普通 Task 的 Remy 进度阻断重试
func markLocalToolEvent(event gemini.Event, model gemini.Model, called *atomic.Bool) {
	if event.Kind == gemini.EventMCPTool && model.CustomAppID != "" && called != nil {
		called.Store(true)
	}
}

func runGenerationWithClient(
	ctx context.Context,
	pool *balancer.AccountPool,
	client *gemini.Client,
	accountID string,
	sessionKey string,
	allowNewSession bool,
	requestedModel string,
	responseID string,
	media generationMedia,
	thinkingLevel gemini.ThinkingLevel,
	bridge ToolBridge,
	prepare func(*gemini.Client, bool) (string, []gemini.FileData, error),
	localToolCalled *atomic.Bool,
	onEvent func(gemini.Event) error,
) (generationResult, error) {
	trace := logging.FromContext(ctx)
	trace.AccountReady(accountID, requestedModel)

	model, err := client.ResolveModel(requestedModel)
	if err != nil {
		return generationResult{}, &gemini.ProtocolError{HTTPStatus: 404, Message: err.Error()}
	}
	if model.CustomAppID != "" {
		trace.SetLocalMCP(true)
	}
	var conversation *gemini.ConversationState
	continuation := false
	contextTokens := 0
	existingCID := ""
	existingSaved := false
	if sessionKey != "" {
		var boundAccountID string
		var ok bool
		conversation, boundAccountID, contextTokens, ok = conversations.get(sessionKey)
		if !ok {
			if !allowNewSession {
				pool.ClearSession(sessionKey)
				return generationResult{}, &gemini.ProtocolError{HTTPStatus: 400, Message: fmt.Sprintf("未知会话标识 %q", sessionKey)}
			}
			conversation = gemini.NewConversationState()
			boundAccountID = accountID
		} else {
			continuation = true
			snapshot := conversation.Snapshot()
			existingCID, existingSaved = snapshot.CID, snapshot.Saved
		}
		if boundAccountID != accountID {
			return generationResult{}, &gemini.ProtocolError{HTTPStatus: 409, Message: "会话绑定账号已变化，请开始新会话"}
		}
	}
	defer conversations.hold(existingCID)()
	mode := "完整历史"
	if continuation {
		mode = "续接"
	}
	trace.Progress("DEBUG", accountID, "选择网页会话路径", "模式", mode)
	prompt, files, err := prepare(client, continuation)
	trace.SetMedia(len(files))
	if err != nil {
		var protocolErr *gemini.ProtocolError
		if errors.As(err, &protocolErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return generationResult{}, err
		}
		return generationResult{}, &gemini.ProtocolError{HTTPStatus: 400, Message: err.Error()}
	}
	if bridge.correction != noToolCorrection {
		prompt = correctedPrompt(prompt, bridge.toolCorrection())
	}
	promptTokens := contextTokens + tokencount.Content(prompt) + mediaTokens(files)
	if contextWindow := client.ContextWindow(); contextWindow > 0 && promptTokens > contextWindow {
		contextErr := &accountContextError{err: &gemini.ProtocolError{
			HTTPStatus: 413,
			Message:    fmt.Sprintf("账号上下文窗口为 %d tokens，当前请求需要 %d tokens", contextWindow, promptTokens),
		}}
		if !continuation {
			contextErr.tokens = promptTokens
		}
		return generationResult{}, contextErr
	}
	feature := gemini.Feature(0)
	if media.requireImage {
		feature = gemini.FeatureImage
	}
	accumulator := NewEventAccumulator()
	cutter := newStopCutter(bridge.Stop)
	limit := newOutputLimit(bridge.MaxTokens)
	if cutter != nil {
		cutter.toolCalls = len(bridge.Definitions) > 0
	}
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	if onEvent != nil {
		if err := onEvent(gemini.Event{Kind: gemini.EventMetadata, Usage: &gemini.Usage{PromptTokens: promptTokens, TotalTokens: promptTokens}}); err != nil {
			return generationResult{}, adapterEmitError{err: err}
		}
	}
	firstEventSeen := false
	firstEventTokens := 0
	var textSample upstreamTextSample
	handle := func(event gemini.Event) error {
		if cutter != nil && cutter.matched != "" || limit != nil && limit.hit {
			return nil
		}
		observedAt := time.Now()
		isContent := false
		switch event.Kind {
		case gemini.EventText, gemini.EventThought, gemini.EventCode, gemini.EventMedia, gemini.EventImageProgress:
			if event.Candidate == 0 {
				isContent = true
				trace.UpstreamEvent(string(event.Kind))
			}
		}
		if event.Kind == gemini.EventMetadata && event.Metadata != nil {
			metadata := *event.Metadata
			metadata.ModelName = actualProviderModel(client, model, event.Metadata)
			event.Metadata = &metadata
		}
		markLocalToolEvent(event, model, localToolCalled)
		if err := accumulator.Apply(event); err != nil {
			return err
		}
		textSample.observe(event, accumulator, observedAt)
		if isContent && !firstEventSeen {
			firstEventSeen = true
			firstUsage := estimatedUsage(accumulator, 0)
			firstEventTokens = firstUsage.ThoughtTokens + firstUsage.CompletionTokens
		}
		if limit != nil {
			var hit bool
			if event, hit = limit.apply(accumulator, event); hit {
				stopStream()
			}
		}
		if cutter != nil && event.Kind == gemini.EventText && event.Candidate == 0 {
			delta, hit := cutter.cut(accumulator.Primary().Text)
			if hit {
				stopStream()
			}
			if event.Operation == gemini.SnapshotAppend {
				if delta == "" {
					return nil
				}
				event = gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: delta}
			} else {
				event.Snapshot = cutter.text[:cutter.sent]
			}
		}
		if onEvent != nil {
			if err := onEvent(event); err != nil {
				return adapterEmitError{err: err}
			}
		}
		return nil
	}
	var claim *tipClaim
	var releaseSend func()
	defer func() {
		if releaseSend != nil {
			releaseSend()
		}
	}()
	var createdSessions []gemini.ConversationSnapshot
	var localReqID string
	var localToolCalledFn func() bool
	var mcpCalls []gemini.MCPToolCall
	takenLocal := false
	if model.CustomAppID != "" {
		localReqID = beginLocalMCPRequest(accountID)
		localToolCalledFn = func() bool {
			return localMCPToolCalled(localReqID)
		}
	}
	defer func() {
		if localReqID != "" && !takenLocal {
			if _, called := finishLocalMCPRequest(localReqID); called && localToolCalled != nil {
				localToolCalled.Store(true)
			}
		}
	}()
	err = client.Stream(streamCtx, gemini.GenerateRequest{
		Prompt:           prompt,
		Model:            model.ID,
		ThinkingLevel:    thinkingLevel,
		ThinkingExplicit: allowTaskThinking(media.thinkingExplicit),
		Feature:          feature,
		AspectRatio:      media.aspectRatio,
		ImageCount:       media.imageCount,
		Files:            files,
		Conversation:     conversation,
		BeginContinuation: func(parent gemini.ConversationSnapshot, allowBranch bool) (branch bool, err error) {
			if releaseSend != nil { // Client 内部重发时，上一轮已退出收发。
				releaseSend()
			}
			branch, claim, releaseSend, err = conversations.beginContinuation(parent, allowBranch)
			if parent.CID != "" {
				if err != nil {
					trace.Progress("DEBUG", accountID, "网页会话父轮未确认，拒绝增量续接")
				} else {
					mode := "delta"
					if branch {
						mode = "branch"
					}
					trace.SetContinuation(mode, "")
					trace.Progress("DEBUG", accountID, "已验证网页会话父轮", "从原父轮分支", branch)
				}
			}
			return branch, err
		},
		ClientTools:     len(bridge.Definitions) > 0,
		LocalToolCalled: localToolCalledFn,
		OnSession: func(snapshot gemini.ConversationSnapshot) {
			if snapshot.CID != "" {
				createdSessions = append(createdSessions, snapshot)
			}
		},
	}, handle)
	if len(createdSessions) == 0 && accumulator.Session.CID != "" {
		createdSessions = append(createdSessions, accumulator.Session)
	}
	for _, snapshot := range createdSessions {
		if snapshot.CID == "" {
			continue
		}
		if !conversations.isTemporary(snapshot.CID) && (!client.TemporaryChats() || !snapshot.Saved || snapshot.CID == existingCID && existingSaved) {
			continue
		}
		if snapshot.ModelMode == 0 {
			snapshot.ModelMode = model.Mode
		}
		conversations.markTemporaryChat(snapshot, accountID, model.Variant, snapshot.ThinkingLevel)
	}
	if (cutter != nil && cutter.matched != "" || limit != nil && limit.hit) && errors.Is(err, context.Canceled) && ctx.Err() == nil {
		err = nil
	}
	if err == nil && cutter != nil {
		if cutter.matched != "" {
			accumulator.candidate(0).Text = cutter.text[:cutter.cutAt]
			accumulator.FinishReason = gemini.FinishStop
		} else if rest := cutter.rest(); rest != "" && onEvent != nil {
			if err := onEvent(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: rest}); err != nil {
				return generationResult{}, adapterEmitError{err: err}
			}
		}
	}
	if err != nil && len(bridge.Definitions) > 0 && ctx.Err() == nil && callsComplete(accumulator.Primary().Text) {
		if _, calls, parseErr := bridge.Parse(accumulator.Primary().Text); parseErr == nil && len(calls) > 0 {
			trace.AttemptFailed(accountID, upstreamStatus(err), err)
			trace.Progress("WARN", accountID, "回答写完函数调用后上游出错，按已收到的调用正常结束", "原因", err.Error())
			accumulator.FinishReason, err = gemini.FinishStop, nil
		}
	}
	if err != nil {
		if usage := estimatedUsage(accumulator, promptTokens); usage.CompletionTokens+usage.ThoughtTokens > 0 {
			trace.AddAttemptUsage(usage.PromptTokens, usage.ThoughtTokens, usage.CompletionTokens)
		}
		return generationResult{}, err
	}
	if media.requireImage {
		generatedImage := false
		for _, media := range accumulator.Primary().Media {
			if media.Type == gemini.MediaGeneratedImage {
				generatedImage = true
				break
			}
		}
		if !generatedImage {
			message := "Gemini Web 未返回生成图片"
			if text := strings.TrimSpace(accumulator.Primary().Text); text != "" {
				message += "：" + text
			}
			return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: message, Retryable: true}}
		}
	}
	primary := accumulator.Primary()
	truncated := limit != nil && limit.hit
	if truncated && len(bridge.Definitions) > 0 {
		accumulator.candidate(0).Text = dropUnfinishedCalls(primary.Text)
		primary = accumulator.Primary()
	}
	if strings.TrimSpace(primary.Text) == "" && len(primary.Codes) == 0 && len(primary.Media) == 0 && (cutter == nil || cutter.matched == "") && !truncated {
		return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: "Gemini Web 完成了回答但没有正文、代码、媒体或工具调用", Retryable: true}}
	}
	if (len(bridge.Definitions) > 0 || len(bridge.JSONSchema) > 0 || len(bridge.Enum) > 0) && !truncated {
		_, calls, err := bridge.Parse(primary.Text)
		if err != nil && !errors.Is(err, errMissingRequiredCall) {
			return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: err.Error(), Retryable: true}, validation: len(bridge.Definitions) == 0}
		}
		correctable, _ := ctx.Value(correctableKey{}).(func() bool)
		if correctable != nil && correctable() && ctx.Err() == nil {
			switch kind := bridge.missingToolCorrection(primary.Text, calls); kind {
			case correctToolRefusal:
				return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: "回答声称工具调用次数用尽或无法使用工具", Retryable: true}, correction: kind}
			case correctReadPromise:
				if (cutter == nil || cutter.matched == "") && len(primary.Codes)+len(primary.Media)+len(primary.Citations) == 0 {
					return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: "模型只承诺读取文件，未发出工具调用", Retryable: true}, correction: kind}
				}
			}
		}
		if err != nil {
			return generationResult{}, &outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Message: err.Error(), Retryable: true}}
		}
	}
	if accumulator.Usage == nil {
		accumulator.Usage = estimatedUsage(accumulator, promptTokens)
	}

	if conversation == nil && accumulator.Session.CID != "" {
		session := accumulator.Session
		session.ModelMode = model.Mode
		conversation = gemini.NewConversationStateFrom(session)
	}
	if conversation != nil {
		if accumulator.Session.CID != "" {
			conversation.Update(accumulator.Session)
		}
		accumulator.Session = conversation.Snapshot()
	}

	providerModel := actualProviderModel(client, model, accumulator.Metadata)
	for _, media := range accumulator.Primary().Media {
		if media.Type == gemini.MediaGeneratedImage && media.Generator != "" {
			providerModel = media.Generator
			break
		}
	}
	if len(bridge.SearchDomains) > 0 || len(bridge.SearchBlocked) > 0 {
		for _, candidate := range accumulator.Candidates {
			candidate.Citations = slices.DeleteFunc(candidate.Citations, func(citation gemini.Citation) bool {
				return !domainsPermit(citation.URL, bridge.SearchDomains, bridge.SearchBlocked)
			})
		}
	}
	result := generationResult{
		claim:         claim,
		Model:         model.ID,
		Accumulator:   accumulator,
		Client:        client,
		ResponseID:    responseID,
		ProviderModel: providerModel,
	}
	if continueSession.Load() && !client.Guest() {
		result.ConversationID = accumulator.Session.CID
	}
	if cutter != nil {
		result.StopSequence = cutter.matched
	}
	result.Truncated = truncated
	result.FirstEventTokens = firstEventTokens
	result.textSample = textSample
	if localReqID != "" && !takenLocal {
		var called bool
		mcpCalls, called = finishLocalMCPRequest(localReqID)
		if called && localToolCalled != nil {
			localToolCalled.Store(true)
		}
		takenLocal = true
	}
	if model.CustomAppID != "" {
		result.MCPCalls = mcpCalls
	}
	return result, nil
}

// estimatedUsage 按已收到的正文、代码与思考的本地计数估算用量，生成图片按 Gemini API 图片模型的输出 token 数计入回答
func estimatedUsage(accumulator *EventAccumulator, promptTokens int) *gemini.Usage {
	primary := accumulator.Primary()
	completionTokens := tokencount.Text(primary.Text)
	for _, code := range primary.Codes {
		completionTokens += tokencount.Text(code.Content)
	}
	for _, media := range primary.Media {
		switch media.Type {
		case gemini.MediaGeneratedImage:
			completionTokens += generatedImageTokens(media.Width, media.Height)
		case gemini.MediaGeneratedVideo:
			completionTokens += generatedVideoTokens(media.Width, media.Height)
		}
	}
	thoughtTokens := tokencount.Text(primary.Thought)
	return &gemini.Usage{
		PromptTokens: promptTokens, CompletionTokens: completionTokens, ThoughtTokens: thoughtTokens,
		TotalTokens: promptTokens + completionTokens + thoughtTokens,
	}
}

// generatedImageTokens 返回一张生成图片按 Gemini 3.1 Flash Image 计的输出 token 数：长边不超过 512、1024、2048 像素分别为 747、1120、1680，更大为 2520，尺寸未知时按 1024
func generatedImageTokens(width, height int) int {
	switch side := max(width, height); {
	case side == 0 || side > 512 && side <= 1024:
		return 1120
	case side <= 512:
		return 747
	case side <= 2048:
		return 1680
	}
	return 2520
}

// videoSegmentSeconds 是 Create video 每次生成的视频时长
const videoSegmentSeconds = 10

// generatedVideoTokens 返回一段生成视频按 Gemini Omni 1.2 Flash 计的输出 token 数：短边不超过 360、720、1080 像素时每秒分别为 1931、5792、8688，更大为 17376，尺寸未知时按 720
func generatedVideoTokens(width, height int) int {
	perSecond := 17376
	switch side := min(width, height); {
	case side == 0 || side > 360 && side <= 720:
		perSecond = 5792
	case side <= 360:
		perSecond = 1931
	case side <= 1080:
		perSecond = 8688
	}
	return perSecond * videoSegmentSeconds
}

func retryableAccountError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var emitErr adapterEmitError
	if errors.As(err, &emitErr) {
		return false
	}
	var protocolErr *gemini.ProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr.Retryable
	}
	return true
}

func transientGenerationError(err error) bool {
	return gemini.TransientError(err) || isOutputMismatchError(err) || gemini.IsHighDemandModelMismatch(err)
}

func isOutputMismatchError(err error) bool {
	var mismatch *outputMismatchError
	return errors.As(err, &mismatch) || errors.Is(err, gemini.ErrUpstreamFailureText)
}

func isAccountContextError(err error) bool {
	var contextErr *accountContextError
	return errors.As(err, &contextErr)
}

// accountContextTokens 返回新会话尝试因账号上下文窗口不足失败时需要的输入 token 数，其余错误为 0
func accountContextTokens(err error) int {
	var contextErr *accountContextError
	if errors.As(err, &contextErr) {
		return contextErr.tokens
	}
	return 0
}

// publicModelID 返回响应中的模型 ID：别名取映射目标，改名前的旧 ID 取当前 ID，gemini-default 在各就绪账号（没有账号时为访客会话）的默认模型相同时取该模型
func publicModelID(pool *balancer.AccountPool, requested string) string {
	id := gemini.CanonicalModelID(config.MapModel(requested))
	if id != gemini.DefaultModelID {
		return id
	}
	accounts := pool.CatalogAccounts()
	if slices.ContainsFunc(accounts, func(account balancer.CatalogAccount) bool { return account.Ready && !account.Guest }) {
		accounts = slices.DeleteFunc(accounts, func(account balancer.CatalogAccount) bool { return account.Guest })
	}
	resolved := ""
	for _, account := range accounts {
		if !account.Ready {
			continue
		}
		model, err := account.Client.ResolveModel(id)
		if err != nil {
			continue
		}
		if resolved != "" && resolved != model.ID {
			return id
		}
		resolved = model.ID
	}
	return cmp.Or(resolved, id)
}

// actualProviderModel 返回上游实际回答的模型 ID：变体模型通过核对时取该变体的型号，其余按上游给出的模型名与 hash 在账号目录中查找
func actualProviderModel(client *gemini.Client, requested gemini.Model, metadata *gemini.EventMetadataData) string {
	requestedModel := requested.ID
	if metadata == nil {
		return requestedModel
	}
	if requested.Variant != "" && requested.ServedBy(*metadata) {
		if model, err := client.ResolveModel(requested.Variant); err == nil {
			return model.ID
		}
	}
	for _, value := range []string{metadata.ModelName, metadata.ModelHash} {
		if value == "" {
			continue
		}
		if model, err := client.ResolveModel(value); err == nil {
			return model.ID
		}
	}
	if metadata.ModelName != "" {
		return metadata.ModelName
	}
	if metadata.ModelHash != "" {
		return metadata.ModelHash
	}
	return requestedModel
}

// 高峰分流也返回 429，但不消耗额度，不应等待账号冷却或原地重试续接。
func rateLimitError(err error) bool {
	return upstreamStatus(err) == http.StatusTooManyRequests && !gemini.IsHighDemandModelMismatch(err)
}

// quotaSwitchError 判断错误是否属于额度用尽或频率限制，换号次数受 MAX_QUOTA_SWITCHES 控制
func quotaSwitchError(err error) bool {
	return rateLimitError(err) || usageLimitError(err)
}

// usageLimitError 判断错误是否为官网用量上限 1037 或用量用满后的模型降级，此时先读取账号用量再按其重置时刻冷却
func usageLimitError(err error) bool {
	var protocolErr *gemini.ProtocolError
	return errors.As(err, &protocolErr) && protocolErr.Code == 1037 ||
		errors.Is(err, gemini.ErrModelMismatch) && !gemini.IsHighDemandModelMismatch(err)
}
