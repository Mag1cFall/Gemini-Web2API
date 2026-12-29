package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/gin-gonic/gin"
)

func TestClaudeClientSessionIsolatesHistoryWithoutPinningNewConversations(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })
	const id = "89ed479b-a1f2-4d10-8ee2-c34fb7083e6e"
	const otherID = "87cd9180-a863-46ad-99de-a518557ddfd0"
	emptyPool := balancer.NewAccountPool(time.Minute, time.Hour)
	contextFor := func(apiKey, header, userID string) *gin.Context {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		body := fmt.Sprintf("{\"model\":\"fixture-model\",\"messages\":[{\"role\":\"user\",\"content\":\"sample\"}],\"metadata\":{\"user_id\":%q}}", userID)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request = c.Request.WithContext(balancer.ContextWithAPIKey(c.Request.Context(), apiKey))
		c.Request.Header.Set("X-Claude-Code-Session-Id", header)
		if userID != "" {
			ClaudeMessagesHandler(emptyPool)(c)
		} else {
			ChatCompletionHandler(emptyPool)(c)
		}
		return c
	}
	scope := func(c *gin.Context) string {
		v, _ := c.Request.Context().Value(clientSessionKey{}).(string)
		return v
	}
	native := contextFor("fixture-key-a", "", fmt.Sprintf("{\"session_id\":%q}", id))
	chat := contextFor("fixture-key-a", id, "")
	legacy := contextFor("fixture-key-a", "", "user_device_account__session_"+id)
	route := scope(native)
	if route == "" || scope(chat) != route || scope(legacy) != route {
		t.Fatal("native metadata, legacy metadata and forwarded header must identify the same client session")
	}
	for _, bad := range []string{"", "username", "00000000-0000-0000-0000-000000000000"} {
		if scope(contextFor("fixture-key-a", bad, "")) != "" {
			t.Fatal("a missing or invalid UUID acquired account affinity")
		}
	}

	turns := []historyTurn{{Role: "user", Text: "current task"}, {Role: "assistant", Text: "verified parent"}, {Role: "user", Text: "continue"}}
	previous := historyKeys(historyPrincipal(native.Request.Context()), "", ToolBridge{}, turns[:1], turns[1])[0]
	const cid = "c_client_session_fixture"
	conversations.mu.Lock()
	conversations.temporary[cid] = temporaryChat{}
	conversations.mu.Unlock()
	t.Cleanup(func() {
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		delete(conversations.states, previous)
		delete(conversations.temporary, cid)
	})
	conversations.put(gemini.NewConversationStateFrom(gemini.ConversationSnapshot{CID: cid, RID: "r_test", RCID: "rc_test"}), "a", 42, previous)
	if key, _ := continuedHistoryMatch(chat.Request.Context(), "", ToolBridge{}, turns); key != previous {
		t.Fatal("an exact parent under the same stable session should still continue")
	}
	for _, c := range []*gin.Context{contextFor("fixture-key-a", otherID, ""), contextFor("fixture-key-b", id, "")} {
		if key, _ := continuedHistoryMatch(c.Request.Context(), "", ToolBridge{}, turns); scope(c) == route || key != "" {
			t.Fatal("another session or API key must not inherit the parent or account affinity")
		}
	}

	turns[0].Text = "rebuilt input with a changed prefix"
	if key, _ := continuedHistoryMatch(chat.Request.Context(), "", ToolBridge{}, turns); key != "" {
		t.Fatal("a stable session must not make an unverified parent eligible for delta continuation")
	}
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	for _, account := range []string{"a", "b"} {
		client, err := gemini.NewClient(gemini.AccountSource{ID: account, Concurrency: 1, DisableTelemetry: true}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		pool.Add(client, account)
	}
	pool.BindSession(route, "a")
	c, account, release, err := pool.AcquireForModel(chat.Request.Context(), route, "", nil)
	if err != nil || c == nil || account != "a" {
		t.Fatalf("full replay did not use original account: %q %v", account, err)
	}
	release()
	excluded := map[string]struct{}{"a": {}}
	if c, account := pool.NextForModelExcluding(route, "", excluded); c != nil || account != "a" {
		t.Fatal("pinned but unusable account was not reported")
	}
	pool.ClearSessionIfBound(route, "a")
	if c, account := pool.NextForModelExcluding(route, "", excluded); c == nil || account != "b" {
		t.Fatal("a genuinely unavailable account did not allow a fresh full replay on another account")
	}
	pool.ClearSessionIfBound(route, "a")
	if _, account := pool.NextForModelExcluding(route, "", nil); account != "b" {
		t.Fatal("a stale failure cleared the newer account binding")
	}
}

func TestHistoryToolResultIdentity(t *testing.T) {
	key := func(turns []historyTurn) string {
		return historyKeys("", "", ToolBridge{}, turns, historyTurn{Role: "assistant", Text: "same answer"})[0]
	}
	check := func(label, a, b string, same bool) {
		t.Helper()
		if (a == b) != same {
			t.Errorf("%s: keys %q, %q; want equal=%v", label, a, b, same)
		}
	}
	claudeKey := func(a, b, results string) string {
		calls := fmt.Sprintf(`[{"type":"tool_use","id":%q,"name":"read","input":{"n":1}},{"type":"tool_use","id":%q,"name":"read","input":{"n":2}}]`, a, b)
		messages := []claude.Message{{Role: "user", Content: json.RawMessage(`"inspect"`)}, {Role: "assistant", Content: json.RawMessage(calls)}, {Role: "user", Content: json.RawMessage(results)}}
		return key(claudeHistoryTurns(messages))
	}
	const first = `[{"type":"tool_result","tool_use_id":"a","content":"xy"},{"type":"tool_result","tool_use_id":"b","content":"z"}]`
	base := claudeKey("a", "b", first)
	for name, changed := range map[string]string{
		"reassigned results":     `[{"type":"tool_result","tool_use_id":"b","content":"xy"},{"type":"tool_result","tool_use_id":"a","content":"z"}]`,
		"different boundary":     `[{"type":"tool_result","tool_use_id":"a","content":"x"},{"type":"tool_result","tool_use_id":"b","content":"yz"}]`,
		"unstructured user text": `"xyz"`,
		"failed execution":       `[{"type":"tool_result","tool_use_id":"a","content":"xy","is_error":true},{"type":"tool_result","tool_use_id":"b","content":"z"}]`,
	} {
		check(name, base, claudeKey("a", "b", changed), false)
	}
	check("IDs renamed together", base, claudeKey("fresh-a", "fresh-b", `[{"type":"tool_result","tool_use_id":"fresh-a","content":"xy"},{"type":"tool_result","tool_use_id":"fresh-b","content":"z"}]`), true)
	check("cache marker ignored", base, claudeKey("a", "b", strings.Replace(first, `"content":"xy"`, `"content":"xy","cache_control":{"type":"ephemeral"}`, 1)), true)

	chatKey := func(a, b, target string) string {
		return key(chatHistoryTurns([]ChatMessage{{Role: "user", Content: json.RawMessage(`"inspect"`)},
			{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall(a, "read", `{"n":1}`), responsesPriorToolCall(b, "read", `{"n":2}`)}},
			{Role: "tool", ToolCallID: target, Content: json.RawMessage(`"xy"`)}}))
	}
	check("Chat result rebound", chatKey("a", "b", "a"), chatKey("a", "b", "b"), false)
	check("Chat IDs renamed together", chatKey("a", "b", "a"), chatKey("fresh-a", "fresh-b", "fresh-a"), true)
	check("large integer argument", string(canonicalJSON(json.RawMessage(`{"id":9007199254740992}`))), string(canonicalJSON(json.RawMessage(`{"id":9007199254740993}`))), false)
	check("argument object order", string(canonicalJSON(json.RawMessage(`{"b":1,"a":9007199254740993}`))), string(canonicalJSON(json.RawMessage(`{"a":9007199254740993,"b":1}`))), true)
	check("false approval is not true", key(responsesHistoryTurns(json.RawMessage(`[{"type":"mcp_approval_response","approval_request_id":"r","approve":false}]`))), key(responsesHistoryTurns(json.RawMessage(`[{"type":"mcp_approval_response","approval_request_id":"r","approve":true}]`))), false)
	check("refusal retained", key(chatHistoryTurns([]ChatMessage{{Role: "assistant", Refusal: "declined"}})), key(chatHistoryTurns([]ChatMessage{{Role: "assistant"}})), false)
}

func TestHistoryDelayedSameNameResultUsesOriginalCall(t *testing.T) {
	key := func(turns []historyTurn) string {
		return historyKeys("", "", ToolBridge{}, turns, historyTurn{Role: "assistant", Text: "done"})[0]
	}
	for _, api := range []string{"chat", "claude"} {
		get := func(target string) string {
			if api == "chat" {
				return key(chatHistoryTurns([]ChatMessage{
					{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall("early", "read", "{}")}},
					{Role: "user", Content: json.RawMessage(`"next"`)},
					{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall("late", "read", "{}")}},
					{Role: "tool", ToolCallID: target, Content: json.RawMessage(`"value"`)},
				}))
			}
			return key(claudeHistoryTurns([]claude.Message{
				{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","name":"read","id":"early","input":{}}]`)},
				{Role: "user", Content: json.RawMessage(`"next"`)},
				{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","name":"read","id":"late","input":{}}]`)},
				{Role: "user", Content: json.RawMessage(fmt.Sprintf(`[{"type":"tool_result","tool_use_id":%q,"content":"value"}]`, target))},
			}))
		}
		if get("early") == get("late") {
			t.Errorf("%s: delayed same-name tool result was rebound", api)
		}
	}
}

func TestChatChoiceExplicitContinuationRejectedBeforeGeneration(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })
	// With no accounts the compatibility controls proceed to model availability,
	// but rejection of ambiguous inputs must occur earlier and require no upstream.
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	for _, tc := range []struct {
		name          string
		n             int
		field, header string
		reject        bool
	}{
		{"previous ID", 2, "previous_response_id", "", true},
		{"conversation ID", 2, "conversation_id", "", true},
		{"header", 2, "", "alias", true},
		{"single explicit parent", 1, "previous_response_id", "", false},
		{"multiple without parent", 2, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"model": "fixture-choice-model", "n": tc.n, "messages": []map[string]string{{"role": "user", "content": "sample"}}}
			if tc.field != "" {
				body[tc.field] = "fixture-parent"
			}
			data, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(data)))
			if tc.header != "" {
				c.Request.Header.Set("X-Conversation-ID", tc.header)
			}
			ChatCompletionHandler(pool)(c)
			got := w.Code == http.StatusBadRequest && strings.Contains(w.Body.String(), "n=1")
			if got != tc.reject {
				t.Fatalf("status=%d body=%s; expected multi-choice-specific rejection=%t", w.Code, w.Body.String(), tc.reject)
			}
		})
	}
}

// Exercise registration, actual emitted IDs, echoed calls/results and discovery of the exact
// upstream parent. Do not rely solely on distinct fingerprints: making all histories miss
// would satisfy negative checks but break normal Claude Code and Chat continuations.
func TestHistoryToolRoundTripThroughRegistry(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	const account = "fixture-account"
	pool.Add(&gemini.Client{}, account)
	bridge := ToolBridge{Choice: "auto", Definitions: []ToolDefinition{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}}}`)}}}
	for _, api := range []string{"chat", "claude"} {
		t.Run(api, func(t *testing.T) {
			ctx := balancer.ContextWithAPIKey(t.Context(), "fixture-key-a")
			other := balancer.ContextWithAPIKey(t.Context(), "fixture-key-b")
			cid := "c_history_fixture_" + api
			conversations.mu.Lock()
			conversations.temporary[cid] = temporaryChat{}
			conversations.mu.Unlock()
			t.Cleanup(func() {
				conversations.mu.Lock()
				defer conversations.mu.Unlock()
				delete(conversations.temporary, cid)
				for key, entry := range conversations.states {
					if entry.snapshot.CID == cid {
						delete(conversations.states, key)
					}
				}
			})
			remember := func(step, raw string, turns []historyTurn) generationResult {
				snapshot := gemini.ConversationSnapshot{CID: cid, RID: "r_" + step, RCID: "rc_" + step}
				acc := NewEventAccumulator()
				acc.Session, acc.Usage = snapshot, &gemini.Usage{}
				acc.Candidates[0] = &CandidateOutput{Text: raw}
				result := generationResult{ResponseID: "resp_" + api + "_" + step, ConversationID: cid, Accumulator: acc}
				conversations.put(gemini.NewConversationStateFrom(snapshot), account, 1, result.ResponseID)
				rememberHistory(ctx, pool, result, "fixture-"+api, bridge, turns, nil)
				return result
			}
			check := func(turns []historyTurn, step string) {
				t.Helper()
				if otherKey, _ := continuedHistoryMatch(other, "fixture-"+api, bridge, turns); otherKey != "" {
					t.Fatalf("unrelated API key reused parent: %q", otherKey)
				}
				key, _ := continuedHistoryMatch(ctx, "fixture-"+api, bridge, turns)
				state, owner, _, ok := conversations.get(key)
				if !ok || owner != account || state.Snapshot().RCID != "rc_"+step {
					t.Fatalf("echo did not locate %s: key=%q owner=%q", step, key, owner)
				}
			}
			query := json.RawMessage(`"inspect"`)
			chat := []ChatMessage{{Role: "user", Content: query}}
			anthropic := []claude.Message{{Role: "user", Content: query}}
			turns := func() []historyTurn {
				if api == "chat" {
					return chatHistoryTurns(chat)
				}
				return claudeHistoryTurns(anthropic)
			}
			var text strings.Builder
			writeCallBlock(&text, "lookup", json.RawMessage(`{"key":"left"}`))
			writeCallBlock(&text, "lookup", json.RawMessage(`{"key":"right"}`))
			r := remember("calls", text.String(), turns())
			_, calls, err := bridge.Parse(text.String())
			if err != nil || len(calls) != 2 {
				t.Fatalf("fixture parse: %v, calls=%v", err, calls)
			}
			calls = assignToolCallIDs(calls, r.ResponseID)
			if api == "chat" {
				out, err := buildOpenAIResponse(r.ResponseID, 0, r, bridge, false, nil)
				if err != nil {
					t.Fatal(err)
				}
				data, _ := json.Marshal(out["choices"].([]gin.H)[0]["message"])
				var message ChatMessage
				if err := json.Unmarshal(data, &message); err != nil {
					t.Fatal(err)
				}
				chat = append(chat, message)
				for _, call := range message.ToolCalls {
					chat = append(chat, ChatMessage{Role: "tool", ToolCallID: call.ID, Content: json.RawMessage(`"result"`)})
				}
			} else {
				var blocks []claude.ContentBlock
				var results []map[string]string
				for _, call := range calls {
					input := claudeToolInput(call.Arguments)
					blocks = append(blocks, claude.ContentBlock{Type: "tool_use", ID: call.ID, Name: call.Name, Input: &input})
					results = append(results, map[string]string{"type": "tool_result", "tool_use_id": call.ID, "content": "result"})
				}
				a, _ := json.Marshal(blocks)
				u, _ := json.Marshal(results)
				anthropic = append(anthropic, claude.Message{Role: "assistant", Content: a}, claude.Message{Role: "user", Content: u})
			}
			check(turns(), "calls")
			remember("answer", "done", turns())
			chat = append(chat, ChatMessage{Role: "assistant", Content: json.RawMessage(`"done"`)}, ChatMessage{Role: "user", Content: json.RawMessage(`"next"`)})
			anthropic = append(anthropic, claude.Message{Role: "assistant", Content: json.RawMessage(`"done"`)}, claude.Message{Role: "user", Content: json.RawMessage(`"next"`)})
			check(turns(), "answer")
		})
	}
}

func TestProtocolHistoryToolDeclarationPrompts(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })
	// 仅记录发给本地模拟上游的表单；网页客户端、历史匹配与 HTTP 处理器均走实际代码。
	prompts := make(chan string, 1)
	submitted := make(chan struct{}, 1)
	upstream, _ := newLocalTestUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		select {
		case <-submitted:
			_, _ = w.Write([]byte(localTestStreamBody("", "OK", "cf41b0e0dd7d53e5", "4 Hydrogen")))
		case <-r.Context().Done():
		}
	})
	capture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("SID") {
			_ = r.ParseForm()
			if body := r.PostForm.Encode(); strings.Contains(body, "fixtureturn") {
				prompts <- body
				submitted <- struct{}{}
			}
		}
		upstream.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(capture.Close)
	const account = "tool-history-http-fixture"
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	pool.Add(newInitializedLocalClient(t, account, capture, false), account)
	t.Cleanup(func() {
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		for k, e := range conversations.states {
			if e.accountID == account {
				delete(conversations.states, k)
			}
		}
	})
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "responses.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	router := gin.New()
	router.POST("/responses", ResponsesHandler(pool, store))
	router.POST("/models/*action", GeminiRouterHandler(pool, nil))
	router.POST("/interactions", InteractionsHandler(pool, nil))
	const model = "gemini-4-hydrogen"
	for _, api := range []string{"responses", "gemini", "interactions"} {
		t.Run(api, func(t *testing.T) {
			var messages []gin.H
			tools := []string{"lookup", "lookup", "search"}
			if api == "responses" {
				tools = append(tools, "fetch") // 第四轮改工具并转入后台。
			}
			for turn, tool := range tools {
				path := "/" + api
				definition := gin.H{"name": tool, "description": "fullDefinitionMarker", "parameters": gin.H{"type": "object"}}
				input := fmt.Sprintf("fixtureturn%d", turn)
				req := gin.H{"model": model, "store": false}
				switch api {
				case "gemini":
					path = "/models/" + model + ":generateContent"
					if turn > 0 {
						messages = append(messages, gin.H{"role": "model", "parts": []gin.H{{"text": "OK"}}})
					}
					messages = append(messages, gin.H{"role": "user", "parts": []gin.H{{"text": input}}})
					req = gin.H{"contents": messages, "tools": []gin.H{{"functionDeclarations": []gin.H{definition}}}}
				case "responses":
					if turn == 3 {
						req["store"], req["background"] = true, true
					}
					if turn > 0 {
						messages = append(messages, gin.H{"role": "assistant", "content": "OK"})
					}
					messages = append(messages, gin.H{"role": "user", "content": input})
				case "interactions":
					if turn > 0 {
						messages = append(messages, gin.H{"type": "model_output", "content": []gin.H{{"type": "text", "text": "OK"}}})
					}
					messages = append(messages, gin.H{"type": "user_input", "content": []gin.H{{"type": "text", "text": input}}})
				}
				if api != "gemini" {
					definition["type"] = "function"
					req["input"], req["tools"] = messages, []gin.H{definition}
				}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(balancer.ContextWithAPIKey(t.Context(), api), 5*time.Second)
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(string(data)))
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				cancel()
				if w.Code != http.StatusOK {
					t.Fatalf("turn %d: HTTP %d: %s", turn, w.Code, w.Body.String())
				}
				if turn == 3 {
					id := w.Header().Get("X-Response-ID")
					deadline := time.Now().Add(5 * time.Second)
					for {
						row, err := store.Response(t.Context(), id)
						if err != nil || row.Status == "failed" || time.Now().After(deadline) {
							t.Fatalf("background response: status=%q err=%v", row.Status, err)
						}
						if row.Status == "completed" {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				select {
				case prompt := <-prompts:
					if !strings.Contains(prompt, input) || !strings.Contains(prompt, tool) ||
						(turn > 0 && strings.Contains(prompt, "fixtureturn0")) ||
						strings.Contains(prompt, "fullDefinitionMarker") != (turn != 1) {
						t.Fatalf("turn %d: wrong transcript or declaration (first turn present=%v, full=%v)", turn, strings.Contains(prompt, "fixtureturn0"), strings.Contains(prompt, "fullDefinitionMarker"))
					}
				default:
					t.Fatalf("turn %d: no prompt reached the fixture", turn)
				}
			}
		})
	}
}

func TestChatChoicePublicParentIsFirstChoice(t *testing.T) {
	public := "chatcmpl_fixture"
	r := conversationRegistry{states: make(map[string]conversationEntry), ttl: time.Hour, temporary: map[string]temporaryChat{}}
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	for i, cid := range []string{"c_choice0", "c_choice1", "c_choice2"} {
		r.temporary[cid] = temporaryChat{}
		res := generationResult{ResponseID: choiceSessionResponseID(public, i), ConversationID: cid, Accumulator: &EventAccumulator{Usage: &gemini.Usage{}, Session: gemini.ConversationSnapshot{CID: cid}}}
		r.rememberWinner(pool, res, "fixture", "")
	}
	state, _, _, ok := r.get(public)
	if !ok || state.Snapshot().CID != "c_choice0" {
		t.Fatal("later choice overwrote public parent")
	}
}
