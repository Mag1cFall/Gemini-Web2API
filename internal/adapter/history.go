package adapter

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// historyKeyPrefix 是按对话历史续接网页会话的会话键前缀
const historyKeyPrefix = "hist_"

// redeclareToolsThreshold 是续接会话重新附带完整工具定义的累计上下文水位（tokens）；
// 官网 Task 模式在 ~250K–280K tokens 会触发服务端自动压缩并丢弃首轮工具定义，提前重申可避免失忆后无法调工具。
const redeclareToolsThreshold = 200_000

type clientSessionKey struct{}

// A client session isolates implicit history matching per client session without pinning new conversations to one account.
func bindClientSession(c *gin.Context, userID string) {
	if !continueSession.Load() {
		return
	}
	id := c.GetHeader("X-Claude-Code-Session-Id")
	if id == "" && len(userID) <= 1024 {
		if strings.HasPrefix(userID, "{") {
			var metadata struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal([]byte(userID), &metadata) == nil {
				id = metadata.SessionID
			}
		} else if strings.HasPrefix(userID, "user_") {
			if at := strings.LastIndex(userID, "_session_"); at >= 0 {
				id = userID[at+len("_session_"):]
			}
		}
	}
	session, err := uuid.Parse(id)
	if err != nil || session == uuid.Nil {
		return
	}
	ctx := c.Request.Context()
	sum := sha256.Sum256([]byte(balancer.HistoryPrincipal(ctx) + "\x00" + session.String()))
	c.Request = c.Request.WithContext(context.WithValue(ctx, clientSessionKey{}, "client_"+hex.EncodeToString(sum[:])))
}

func historyPrincipal(ctx context.Context) string {
	if clientSession, _ := ctx.Value(clientSessionKey{}).(string); clientSession != "" {
		return clientSession
	}
	return balancer.HistoryPrincipal(ctx)
}

// historyTurn 是参与历史会话键的一条消息：角色、去掉首尾空白的正文与工具调用，思考、工具调用 ID 与缓存标记不参与
type historyTurn struct {
	Role      string            `json:"r"`
	Text      string            `json:"t,omitempty"`
	Calls     []historyCall     `json:"c,omitempty"`
	ResultFor string            `json:"result_for,omitempty"`
	Parts     []json.RawMessage `json:"parts,omitempty"`
}

// historyCall 是历史中的一次工具调用，参数为规范化后的 JSON
type historyCall struct {
	Name      string          `json:"n"`
	Arguments json.RawMessage `json:"a,omitempty"`
}

// isHistoryKey 判断会话键是否由对话历史得出
func isHistoryKey(key string) bool {
	return strings.HasPrefix(key, historyKeyPrefix)
}

func (bridge ToolBridge) historyTools() []ToolDefinition {
	if bridge.disallowsHostedTools() {
		return nil
	}
	return bridge.Definitions
}

// historyKeys 返回系统指令、提示词发送的工具定义与消息序列 turns 分别接上 replies 中各条消息后对应的会话键，tool_choice 为 none 时提示词不含工具定义；turns 只编码一次
func historyKeys(principal, system string, bridge ToolBridge, turns []historyTurn, replies ...historyTurn) []string {
	tools := bridge.historyTools()
	return historyKeysWithVersion(2, principal, system, tools, tools, bridge.JSONSchema, turns, replies...)
}

// historyNormalizedKeys 只忽略临时标记，仍区分实际发送的工具定义。
func historyNormalizedKeys(principal, system string, bridge ToolBridge, turns []historyTurn, replies ...historyTurn) []string {
	tools := bridge.historyTools()
	return historyKeysWithVersion(4, principal, stripHistoryTags(system), tools, tools, bridge.JSONSchema,
		flexibleHistoryTurns(turns), flexibleHistoryTurns(replies)...)
}

// historyFlexibleKeys 返回忽略工具定义列表差异的会话键（Version 3），用于在 ToolSearch 等动态增删工具时仍可续接原网页会话并在本轮重新声明工具
func historyFlexibleKeys(principal, system string, bridge ToolBridge, turns []historyTurn, replies ...historyTurn) []string {
	return historyKeysWithVersion(3, principal, stripHistoryTags(system), nil, bridge.historyTools(), bridge.JSONSchema,
		flexibleHistoryTurns(turns), flexibleHistoryTurns(replies)...)
}

var ephemeralHistoryTags = regexp.MustCompile(`(?s)<total_tokens>.*?</total_tokens>|<system-reminder>.*?</system-reminder>`)

func stripHistoryTags(text string) string {
	return strings.TrimSpace(ephemeralHistoryTags.ReplaceAllString(text, ""))
}

func flexibleHistoryTurns(turns []historyTurn) []historyTurn {
	clean := slices.Clone(turns)
	for i := range clean {
		clean[i].Text = stripHistoryTags(clean[i].Text)
		if len(clean[i].Parts) == 0 {
			continue
		}
		parts := make([]json.RawMessage, 0, len(clean[i].Parts))
		for _, raw := range clean[i].Parts {
			var part map[string]json.RawMessage
			if json.Unmarshal(raw, &part) != nil || !normalizeHistoryBlock(part, true) {
				continue
			}
			encoded, _ := json.Marshal(part)
			parts = append(parts, encoded)
		}
		clean[i].Parts = parts
	}
	return clean
}

// normalizeHistoryBlock descends through tool-result blocks, not into tool inputs.
func normalizeHistoryBlock(part map[string]json.RawMessage, stripTags bool) bool {
	delete(part, "cache_control")
	var kind string
	_ = json.Unmarshal(part["type"], &kind)
	switch kind {
	case "text", "input_text", "output_text":
		if stripTags {
			var text string
			if json.Unmarshal(part["text"], &text) == nil {
				clean := stripHistoryTags(text)
				if clean != strings.TrimSpace(text) {
					if clean == "" {
						return false
					}
					part["text"], _ = json.Marshal(clean)
				}
			}
		}
	case "tool_result":
		var content []map[string]json.RawMessage
		if json.Unmarshal(part["content"], &content) == nil && content != nil {
			content = slices.DeleteFunc(content, func(child map[string]json.RawMessage) bool {
				return !normalizeHistoryBlock(child, stripTags)
			})
			part["content"], _ = json.Marshal(content)
		} else if stripTags {
			var text string
			if json.Unmarshal(part["content"], &text) == nil {
				if clean := stripHistoryTags(text); clean != strings.TrimSpace(text) {
					part["content"], _ = json.Marshal(clean)
				}
			}
		}
	}
	return true
}

func historyKeysWithVersion(version int, principal, system string, hashedTools, defaultsTools []ToolDefinition, schema json.RawMessage, turns []historyTurn, replies ...historyTurn) []string {
	defaults := toolSchemaDefaults(defaultsTools)
	if len(defaults) > 0 {
		turns = normalizeHistoryTurns(turns, defaults)
	}
	data, _ := json.Marshal(struct {
		Version   int              `json:"v"` // Old persisted keys did not distinguish tool result bindings.
		Principal string           `json:"p"` // Opaque authenticated namespace; never store the API key.
		System    string           `json:"s"`
		Tools     []ToolDefinition `json:"d,omitempty"`
		Schema    json.RawMessage  `json:"j,omitempty"`
		Turns     []historyTurn    `json:"m"`
	}{version, principal, strings.TrimSpace(system), hashedTools, canonicalJSON(schema), turns})
	prefix := data[:len(data)-len("]}")]
	keys := make([]string, 0, len(replies))
	for _, reply := range replies {
		if len(defaults) > 0 {
			reply = normalizeHistoryTurn(reply, defaults)
		}
		encoded, _ := json.Marshal(reply)
		hash := sha256.New()
		hash.Write(prefix)
		if len(turns) > 0 {
			hash.Write([]byte(","))
		}
		hash.Write(encoded)
		hash.Write([]byte("]}"))
		keys = append(keys, historyKeyPrefix+hex.EncodeToString(hash.Sum(nil)[:16]))
	}
	return keys
}

// toolSchemaDefaults 提取各工具参数 Schema 中声明了 default 的顶层属性及其规范化 JSON 值，用于消除客户端回传时自动补齐的默认值差异
func toolSchemaDefaults(tools []ToolDefinition) map[string]map[string][]byte {
	var result map[string]map[string][]byte
	for _, tool := range tools {
		if len(tool.Parameters) == 0 {
			continue
		}
		var schema struct {
			Properties map[string]map[string]json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(tool.Parameters, &schema) != nil || len(schema.Properties) == 0 {
			continue
		}
		for prop, spec := range schema.Properties {
			rawDefault, ok := spec["default"]
			if !ok {
				continue
			}
			canon := canonicalDefaultJSON(rawDefault)
			if len(canon) == 0 {
				continue
			}
			if result == nil {
				result = make(map[string]map[string][]byte)
			}
			if result[tool.Name] == nil {
				result[tool.Name] = make(map[string][]byte)
			}
			result[tool.Name][prop] = canon
		}
	}
	return result
}

func canonicalDefaultJSON(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return []byte("null")
	}
	return canonicalJSON(raw)
}

func normalizeHistoryTurns(turns []historyTurn, defaults map[string]map[string][]byte) []historyTurn {
	var copied []historyTurn
	for i, turn := range turns {
		normalized := normalizeHistoryTurn(turn, defaults)
		if copied != nil {
			copied[i] = normalized
			continue
		}
		if len(turn.Calls) > 0 && !historyCallsEqual(turn.Calls, normalized.Calls) {
			copied = make([]historyTurn, len(turns))
			copy(copied, turns)
			copied[i] = normalized
		}
	}
	if copied != nil {
		return copied
	}
	return turns
}

func normalizeHistoryTurn(turn historyTurn, defaults map[string]map[string][]byte) historyTurn {
	if len(turn.Calls) == 0 {
		return turn
	}
	var copied []historyCall
	for i, call := range turn.Calls {
		toolDefs := defaults[call.Name]
		if len(toolDefs) == 0 || len(call.Arguments) == 0 {
			if copied != nil {
				copied[i] = call
			}
			continue
		}
		stripped, changed := stripSchemaDefaults(call.Arguments, toolDefs)
		if !changed {
			if copied != nil {
				copied[i] = call
			}
			continue
		}
		if copied == nil {
			copied = make([]historyCall, len(turn.Calls))
			copy(copied, turn.Calls)
		}
		call.Arguments = stripped
		copied[i] = call
	}
	if copied != nil {
		turn.Calls = copied
	}
	return turn
}

func historyCallsEqual(a, b []historyCall) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || !bytes.Equal(a[i].Arguments, b[i].Arguments) {
			return false
		}
	}
	return true
}

func stripSchemaDefaults(raw json.RawMessage, defaults map[string][]byte) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return raw, false
	}
	changed := false
	for k, v := range obj {
		def, ok := defaults[k]
		if !ok {
			continue
		}
		if bytes.Equal(canonicalDefaultJSON(v), def) {
			delete(obj, k)
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return raw, false
	}
	return canonicalJSON(encoded), true
}

// continuedHistoryKey 返回请求历史到最后一个 assistant 轮为止的会话键，该键已登记到网页会话时可按增量续接，否则或续接官网会话开关关闭时返回空
func continuedHistoryKey(ctx context.Context, system string, bridge ToolBridge, turns []historyTurn) string {
	key, _ := continuedHistoryMatch(ctx, system, bridge, turns)
	return key
}

// continuedHistoryMatch 在 continuedHistoryKey 基础上区分精确命中与仅工具定义变化的命中（toolsChanged=true）
func continuedHistoryMatch(ctx context.Context, system string, bridge ToolBridge, turns []historyTurn) (string, bool) {
	if !continueSession.Load() {
		return "", false
	}
	principal := historyPrincipal(ctx)
	for index := len(turns) - 1; index > 0; index-- {
		if turns[index].Role != "assistant" {
			continue
		}
		key := historyKeys(principal, system, bridge, turns[:index], turns[index])[0]
		if _, ok := conversations.lookup(key, false); ok {
			return key, false
		}
		normalized := historyNormalizedKeys(principal, system, bridge, turns[:index], turns[index])[0]
		if _, ok := conversations.lookup(normalized, false); ok {
			return normalized, false
		}
		// 无工具压缩请求不得通过忽略工具定义的 v3 键接管仍在使用工具的网页会话。
		flexKey := historyFlexibleKeys(principal, system, bridge, turns[:index], turns[index])[0]
		if _, ok := conversations.lookup(flexKey, len(bridge.historyTools()) == 0); ok {
			return flexKey, true
		}
		return "", false
	}
	return "", false
}

// historyToolsDeclared 判断续接轮次能否省略工具 JSON 定义而仅写“沿用前文”；
// 工具定义发生变化或累计上下文达到官网服务端压缩警戒水位时必须重新声明完整工具定义。
func historyToolsDeclared(continuation bool, sessionKey string, toolsChanged bool) bool {
	if !continuation || !isHistoryKey(sessionKey) || toolsChanged {
		return false
	}
	if _, _, contextTokens, ok := conversations.get(sessionKey); ok && contextTokens >= redeclareToolsThreshold {
		return false
	}
	return true
}

// rememberHistory 把请求历史加上本轮回答后的会话键登记到本轮网页会话，供不带会话标识的客户端下一轮续接；回答按客户端可能回传的几种渲染各登记一次，projection 为流式请求的输出投影，非流式为 nil，turns 为空表示请求带有会话标识，续接官网会话开关关闭时不登记
func rememberHistory(ctx context.Context, pool *balancer.AccountPool, result generationResult, system string, bridge ToolBridge, turns []historyTurn, projection *streamProjection) {
	if len(turns) == 0 || !continueSession.Load() {
		return
	}
	state, accountID, contextTokens, ok := conversations.get(result.ResponseID)
	if !ok {
		return
	}
	primary := result.Accumulator.Primary()
	content, calls, err := bridge.truncated(result.Truncated).Parse(primary.Text)
	if err != nil {
		return
	}
	reply := historyTurn{Role: "assistant"}
	for _, call := range calls {
		reply.Calls = append(reply.Calls, historyCall{Name: call.Name, Arguments: canonicalJSON(call.Arguments)})
	}
	rendered := renderCandidateMarkdown(content, primary, 0)
	seen := make(map[string]struct{}, 6)
	var replies []historyTurn
	addReply := func(text string) {
		trimmed := strings.TrimSpace(text)
		if _, exists := seen[trimmed]; exists {
			return
		}
		seen[trimmed] = struct{}{}
		item := reply
		item.Text = trimmed
		replies = append(replies, item)
	}
	for _, text := range []string{content, rendered, renderCitationMarkdown(rendered, primary.Citations)} {
		addReply(text)
	}
	for _, text := range structuredHistoryTexts(content, primary, projection) {
		addReply(text)
	}
	principal := historyPrincipal(ctx)
	keys := historyKeys(principal, system, bridge, turns, replies...)
	keys = append(keys, historyNormalizedKeys(principal, system, bridge, turns, replies...)...)
	allKeys := append(keys, historyFlexibleKeys(principal, system, bridge, turns, replies...)...)
	conversations.putEntry(conversationEntry{
		snapshot: state.Snapshot(), accountID: accountID, contextTokens: contextTokens, hasTools: len(bridge.historyTools()) > 0,
	}, nil, allKeys...)
	for _, key := range allKeys {
		pool.BindSession(key, accountID)
	}
}

// structuredHistoryTexts 返回带媒体或代码的回答的回传形态对应的历史文本：Gemini 结构化内容段（inlineData、代码执行）、Responses image_generation_call，以及流式在媒体或代码到达前已发出正文时客户端收到的 Markdown 正文与 Gemini 内容段（已发出的正文接上尾帧）
func structuredHistoryTexts(content string, primary CandidateOutput, projection *streamProjection) []string {
	if len(primary.Media) == 0 && len(primary.Codes) == 0 {
		return nil
	}
	parts := geminiStructuredParts(content, primary)
	texts := []string{geminiHistoryTurns([]GeminiContent{{Role: "model", Parts: parts}})[0].Text}
	if projection != nil && projection.textRunes > 0 {
		sent := projection.sentText.String()
		texts = append(texts, sent+renderCandidateMarkdown(content, primary, projection.textRunes))
		output := make([]gin.H, 0, len(parts))
		for _, part := range parts {
			output = append(output, geminiOutputPart(part))
		}
		tail := projectGeminiStreamTail(gin.H{"candidates": []gin.H{{"content": gin.H{"parts": output}}}}, projection)
		encoded, _ := json.Marshal(append([]gin.H{{"text": sent}}, geminiResponseParts(tail)...))
		var received []GeminiPart
		_ = json.Unmarshal(encoded, &received)
		texts = append(texts, geminiHistoryTurns([]GeminiContent{{Role: "model", Parts: received}})[0].Text)
	}
	if hasGeneratedImage(primary) {
		var messages []ChatMessage
		for _, media := range primary.Media {
			if media.Type != gemini.MediaGeneratedImage {
				continue
			}
			_, data, ok := splitDataURL(media.URL)
			if !ok {
				continue
			}
			raw, err := responseImageContent(data)
			if err != nil {
				continue
			}
			messages = append(messages, ChatMessage{Role: "assistant", Content: raw})
		}
		if text := renderCandidateMarkdown(content, responsesMarkdownOutput(primary), 0); strings.TrimSpace(text) != "" {
			encoded, _ := json.Marshal(text)
			messages = append(messages, ChatMessage{Role: "assistant", Content: encoded})
		}
		if turns := chatHistoryTurns(messages); len(turns) > 0 {
			texts = append(texts, turns[0].Text)
		}
	}
	return texts
}

// Call IDs are transient: bind each result to its call's position in the entire
// visible history. Human-readable tool labels repeat in different turns.
type historyBindings struct {
	next int
	byID map[string]int
}

func (b *historyBindings) add(id string) {
	b.next++
	if id != "" {
		if b.byID == nil {
			b.byID = make(map[string]int)
		}
		b.byID[id] = b.next
	}
}

func (b *historyBindings) target(id, name string) string {
	if n, ok := b.byID[id]; ok {
		return "call:" + strconv.Itoa(n)
	}
	return "unresolved:" + cmp.Or(id, name)
}

// chatHistoryTurns 把 Chat 与 Responses 转换后的消息转为历史会话键的消息序列
func chatHistoryTurns(messages []ChatMessage) []historyTurn {
	turns := make([]historyTurn, 0, len(messages))
	var bindings historyBindings
	for _, message := range messages {
		turn := historyTurn{Role: transcriptRole(message.Role)}
		turn.Text, turn.Calls, turn.Parts = historyContent(message.Content, &bindings)
		if turn.Role == "tool" {
			turn.ResultFor = bindings.target(message.ToolCallID, message.Name)
		} else {
			turn.Text = speakerText(message.Name, cmp.Or(turn.Text, message.Refusal))
		}
		for _, item := range message.TranscriptItems {
			turn.Parts = append(turn.Parts, canonicalJSON(item))
		}
		for _, call := range message.ToolCalls {
			bindings.add(call.ID)
			turn.Calls = append(turn.Calls, historyCall{Name: call.Function.Name, Arguments: canonicalJSON(json.RawMessage(call.Function.Arguments))})
		}
		turns = appendHistoryTurn(turns, turn)
	}
	return turns
}

// responsesHistoryTurns 把 Responses 的 input 转为历史会话键的消息序列，无法转换时返回空
func responsesHistoryTurns(raw json.RawMessage) []historyTurn {
	input, err := expandCompaction(raw)
	if err != nil {
		return nil
	}
	messages, err := responsesMessages(input, nil)
	if err != nil {
		return nil
	}
	return chatHistoryTurns(messages)
}

// claudeHistoryTurns 把 Anthropic 消息转为历史会话键的消息序列
func claudeHistoryTurns(messages []claude.Message) []historyTurn {
	turns := make([]historyTurn, 0, len(messages))
	var bindings historyBindings
	for _, message := range messages {
		turn := historyTurn{Role: transcriptRole(message.Role)}
		turn.Text, turn.Calls, turn.Parts = historyContent(message.Content, &bindings)
		turns = appendHistoryTurn(turns, turn)
	}
	return turns
}

// geminiHistoryTurns 把 Gemini contents 转为历史会话键的消息序列：思考与签名跳过，函数调用取名称与规范化参数，其余非文字部件取 JSON；连续的 model 内容直接拼接为一轮，与 google-genai SDK chats 把流式回答的每个分块记为一个内容一致
func geminiHistoryTurns(contents []GeminiContent) []historyTurn {
	turns := make([]historyTurn, 0, len(contents))
	for _, content := range contents {
		role := transcriptRole(content.Role)
		if role != "assistant" || len(turns) == 0 || turns[len(turns)-1].Role != "assistant" {
			turns = append(turns, historyTurn{Role: role})
		}
		turn := &turns[len(turns)-1]
		for _, part := range content.Parts {
			if part.Thought {
				continue
			}
			turn.Text += part.Text
			if part.FunctionCall != nil {
				arguments, _ := json.Marshal(part.FunctionCall.Args)
				turn.Calls = append(turn.Calls, historyCall{Name: part.FunctionCall.Name, Arguments: canonicalJSON(arguments)})
			}
			rest := part
			rest.Text, rest.ThoughtSignature, rest.FunctionCall = "", "", nil
			if rest.InlineData != nil {
				mimeType, data := normalizeInlineData(rest.InlineData.MimeType, rest.InlineData.Data)
				rest.InlineData = &GeminiInlineData{MimeType: mimeType, Data: data}
			}
			if encoded, _ := json.Marshal(rest); string(encoded) != "{}" {
				turn.Text += string(encoded)
			}
		}
	}
	for index := range turns {
		turns[index].Text = strings.TrimSpace(turns[index].Text)
	}
	return turns
}

// geminiSystemText 返回 systemInstruction 的文字
func geminiSystemText(instruction *GeminiContent) string {
	if instruction == nil {
		return ""
	}
	var text strings.Builder
	for _, part := range instruction.Parts {
		text.WriteString(part.Text)
	}
	return text.String()
}

// appendHistoryTurn 追加一条消息，连续的 assistant 消息合并为一轮，与 Responses 把思考、正文与每个函数调用拆成多项的回传一致
func appendHistoryTurn(turns []historyTurn, turn historyTurn) []historyTurn {
	if len(turns) == 0 || turn.Role != "assistant" || turns[len(turns)-1].Role != "assistant" || len(turn.Parts) != 0 || len(turns[len(turns)-1].Parts) != 0 {
		return append(turns, turn)
	}
	last := &turns[len(turns)-1]
	if last.Text != "" && turn.Text != "" {
		last.Text += "\n"
	}
	last.Text += turn.Text
	last.Calls = append(last.Calls, turn.Calls...)
	return turns
}

// historyContent normalizes text and calls; result-bearing messages retain ordered typed blocks.
func historyContent(raw json.RawMessage, bindings *historyBindings) (string, []historyCall, []json.RawMessage) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text), nil, nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return strings.TrimSpace(string(canonicalJSON(raw))), nil, nil
	}
	var builder strings.Builder
	var calls []historyCall
	hasResults := false
	for _, part := range parts {
		var partType string
		_ = json.Unmarshal(part["type"], &partType)
		switch partType {
		case "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result":
		case "text", "input_text", "output_text":
			var value string
			_ = json.Unmarshal(part["text"], &value)
			writeTextSegment(&builder, value)
		case "tool_use":
			var id, name string
			_ = json.Unmarshal(part["id"], &id)
			bindings.add(id)
			_ = json.Unmarshal(part["name"], &name)
			calls = append(calls, historyCall{Name: name, Arguments: canonicalJSON(part["input"])})
		case "tool_result":
			hasResults = true
			var id string
			_ = json.Unmarshal(part["tool_use_id"], &id)
			part["tool_use_id"], _ = json.Marshal(bindings.target(id, ""))
		default:
			delete(part, "cache_control")
			encoded, _ := json.Marshal(part)
			builder.Write(encoded)
		}
	}
	if hasResults {
		// A result is neither user text nor the concatenation of neighboring results.
		// Keep order, content, failure state and the resolved call (not a transient ID).
		var blocks []json.RawMessage
		for _, part := range parts {
			var typ string
			_ = json.Unmarshal(part["type"], &typ)
			if typ == "thinking" || typ == "redacted_thinking" {
				continue
			}
			normalizeHistoryBlock(part, false)
			if typ == "tool_use" {
				delete(part, "id")
			}
			encoded, _ := json.Marshal(part)
			blocks = append(blocks, canonicalJSON(encoded))
		}
		return "", nil, blocks
	}
	return strings.TrimSpace(builder.String()), calls, nil
}

// normalizeInlineData 把内联数据的 MIME 规范为小写、data URL 与 URL-safe 或无填充 Base64 规范为标准 Base64
func normalizeInlineData(mimeType, data string) (string, string) {
	if dataMime, payload, ok := splitDataURL(data); ok {
		if strings.TrimSpace(mimeType) == "" {
			mimeType = dataMime
		}
		data = payload
	}
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	return mimeType, canonicalBase64(data)
}

// canonicalBase64 把 URL-safe、无填充或带空白的 Base64 转为标准 Base64，已是标准 Base64 时原样返回
func canonicalBase64(value string) string {
	if value == "" {
		return ""
	}
	if len(value)%4 == 0 && !strings.ContainsAny(value, "-_ \t\r\n") {
		return value
	}
	decoded, err := decodeBase64(value)
	if err != nil {
		return strings.TrimSpace(value)
	}
	return base64.StdEncoding.EncodeToString(decoded)
}

// canonicalJSON 返回键按字典序排列的 JSON，无效或空值返回 nil
func canonicalJSON(raw json.RawMessage) json.RawMessage {
	var value interface{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber() // float64 would alias adjacent integer IDs above 2^53.
	if !json.Valid(raw) || decoder.Decode(&value) != nil || value == nil {
		return nil
	}
	encoded, _ := json.Marshal(value)
	return encoded
}
