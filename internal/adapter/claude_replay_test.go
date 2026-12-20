package adapter

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

func TestHistoryContinuationMatchesSchemaDefaultToolArguments(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })

	bridge := ToolBridge{
		Definitions: []ToolDefinition{{
			Name: "Edit",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"file_path": {"type": "string"},
					"old_string": {"type": "string"},
					"new_string": {"type": "string"},
					"replace_all": {"type": "boolean", "default": false}
				},
				"required": ["file_path", "old_string", "new_string"]
			}`),
		}},
	}

	// Simulate rememberHistory storing a turn where Gemini omitted optional replace_all.
	userTurn := historyTurn{Role: "user", Text: "update privacy.rs"}
	wireReply := historyTurn{
		Role: "assistant",
		Calls: []historyCall{{
			Name:      "Edit",
			Arguments: canonicalJSON(json.RawMessage(`{"file_path":"privacy.rs","old_string":"a","new_string":"b"}`)),
		}},
	}
	key := historyKeys("client_fixture", "sys", bridge, []historyTurn{userTurn}, wireReply)[0]

	const cid = "c_schema_default_fixture"
	conversations.mu.Lock()
	conversations.temporary[cid] = temporaryChat{}
	conversations.mu.Unlock()
	t.Cleanup(func() {
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		delete(conversations.states, key)
		delete(conversations.temporary, cid)
	})
	conversations.put(gemini.NewConversationStateFrom(gemini.ConversationSnapshot{CID: cid, RID: "r_1", RCID: "rc_1"}), "acc", 100, key)

	// Next turn: Claude Code echoes back replace_all: false injected by Zod schema defaults.
	echoed := claudeHistoryTurns([]claude.Message{
		{Role: "user", Content: json.RawMessage(`"update privacy.rs"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"call_1","name":"Edit","input":{"replace_all":false,"file_path":"privacy.rs","old_string":"a","new_string":"b"}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]`)},
	})
	ctx := context.WithValue(context.Background(), clientSessionKey{}, "client_fixture")
	if got := continuedHistoryKey(ctx, "sys", bridge, echoed); got != key {
		t.Fatalf("expected continuation hit when client echoes schema default replace_all=false, got %q want %q", got, key)
	}

	// Non-default value (replace_all: true) must NOT match omitted replace_all.
	changed := claudeHistoryTurns([]claude.Message{
		{Role: "user", Content: json.RawMessage(`"update privacy.rs"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"call_1","name":"Edit","input":{"replace_all":true,"file_path":"privacy.rs","old_string":"a","new_string":"b"}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]`)},
	})
	if got := continuedHistoryKey(ctx, "sys", bridge, changed); got != "" {
		t.Fatalf("expected miss when non-default replace_all=true differs, got %q", got)
	}

	// Symmetric case: wire explicitly passed replace_all: false and echoed omitted it.
	explicitDefault := historyTurn{
		Role: "assistant",
		Calls: []historyCall{{
			Name:      "Edit",
			Arguments: canonicalJSON(json.RawMessage(`{"file_path":"privacy.rs","old_string":"a","new_string":"b","replace_all":false}`)),
		}},
	}
	if symKey := historyKeys("client_fixture", "sys", bridge, []historyTurn{userTurn}, explicitDefault)[0]; symKey != key {
		t.Fatalf("expected symmetric key for explicit default, got %q want %q", symKey, key)
	}
}

func TestClaudeRebuildOmitsStaleHistoricalImagesAndAnchorsCurrentTask(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)

	imgBlock := func(b64 string) map[string]any {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": "image/png",
				"data":       b64,
			},
		}
	}
	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	req := claude.ClaudeRequest{
		Messages: []claude.Message{
			{Role: "user", Content: mustJSON([]any{
				map[string]any{"type": "text", "text": "old ui layout question"},
				imgBlock("YQ=="),
			})},
			{Role: "assistant", Content: mustJSON([]any{
				map[string]any{"type": "tool_use", "id": "old_read", "name": "Read", "input": map[string]any{"file_path": "shot.png"}},
			})},
			{Role: "user", Content: mustJSON([]any{
				map[string]any{"type": "tool_result", "tool_use_id": "old_read", "content": []any{imgBlock("Yg==")}},
			})},
			{Role: "assistant", Content: json.RawMessage(`"old ui layout answer"`)},
			{Role: "user", Content: json.RawMessage(`"fix privacy.rs issue #43"`)},
			{Role: "assistant", Content: mustJSON([]any{
				map[string]any{"type": "tool_use", "id": "edit_1", "name": "Edit", "input": map[string]any{"file_path": "privacy.rs", "old_string": "a", "new_string": "b"}},
			})},
			{Role: "user", Content: mustJSON([]any{
				map[string]any{"type": "tool_result", "tool_use_id": "edit_1", "content": "updated privacy.rs"},
				map[string]any{"type": "text", "text": "<system-reminder>\nnested memory\n</system-reminder>"},
			})},
			{Role: "system", Content: json.RawMessage(`"<total_tokens>14989462 tokens left</total_tokens>"`)},
		},
	}

	prompt, files, err := buildClaudePrompt(c, nil, req, false, ToolBridge{})
	if err != nil {
		t.Fatalf("buildClaudePrompt failed: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("expected 0 re-uploaded files from historical turns, got %d", len(files))
	}
	if !strings.Contains(prompt, "[Historical image omitted]") {
		t.Fatalf("expected historical image placeholder in prompt")
	}
	if !strings.Contains(prompt, "[Current user request]\nfix privacy.rs issue #43") {
		t.Fatalf("expected [Current user request] anchor on active user prompt, got tail: %s", prompt[max(0, len(prompt)-400):])
	}

	// If the CURRENT task includes a new screenshot (in active user message or its tool_result), it must still be uploaded.
	reqWithCurrentImg := req
	reqWithCurrentImg.Messages = append([]claude.Message(nil), req.Messages...)
	reqWithCurrentImg.Messages[6] = claude.Message{
		Role: "user",
		Content: mustJSON([]any{
			map[string]any{"type": "tool_result", "tool_use_id": "edit_1", "content": []any{imgBlock("Yw==")}},
		}),
	}
	_, currentFiles, err := buildClaudePrompt(c, nil, reqWithCurrentImg, false, ToolBridge{})
	if err != nil {
		t.Fatalf("buildClaudePrompt with current image failed: %v", err)
	}
	if len(currentFiles) != 1 || string(currentFiles[0].Data) != "c" {
		t.Fatalf("expected only the current-turn image to be uploaded, got %d files", len(currentFiles))
	}

	// Incremental continuation must remain unchanged.
	delta, deltaFiles, err := buildClaudePrompt(c, nil, req, true, ToolBridge{})
	if err != nil {
		t.Fatalf("continuation buildClaudePrompt failed: %v", err)
	}
	if len(deltaFiles) != 0 || strings.Contains(delta, "old ui layout") || strings.Contains(delta, "[Current user request]") || !strings.Contains(delta, "updated privacy.rs") {
		t.Fatalf("unexpected continuation prompt: %q", delta)
	}

	// Oversize rebuild keeps active task inline and archives earlier history into message.txt.
	longReq := req
	longReq.Messages = append([]claude.Message(nil), req.Messages...)
	longReq.Messages[0] = claude.Message{
		Role:    "user",
		Content: mustJSON("old-prefix-" + strings.Repeat("x", gemini.MaxPromptLength)),
	}
	longPrompt, longFiles, err := buildClaudePrompt(c, nil, longReq, false, ToolBridge{})
	if err != nil {
		t.Fatalf("oversize buildClaudePrompt failed: %v", err)
	}
	if utf8.RuneCountInString(longPrompt) > gemini.MaxPromptLength {
		t.Fatalf("oversize prompt exceeded MaxPromptLength: %d", utf8.RuneCountInString(longPrompt))
	}
	if len(longFiles) != 1 || longFiles[0].FileName != "message.txt" {
		t.Fatalf("expected 1 message.txt archive file (no stale images), got %d files", len(longFiles))
	}
	if !strings.Contains(longPrompt, "fix privacy.rs issue #43") || !strings.Contains(longPrompt, "updated privacy.rs") || strings.Contains(longPrompt, "old-prefix-") {
		t.Fatalf("active task was not kept inline cleanly")
	}
	if !strings.Contains(string(longFiles[0].Data), "old-prefix-") || strings.Contains(string(longFiles[0].Data), "fix privacy.rs issue #43") {
		t.Fatalf("archived history did not separate cleanly from active task")
	}
}

func TestClaudeRebuildArchivesHistoryAboveReplayInlineLimitAndKeepsSystemInline(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// Exceeds replayInlineLimit (250K runes) but stays well below gemini.MaxPromptLength (1M runes).
	req := claude.ClaudeRequest{
		System: mustJSON("core-system-instructions"),
		Messages: []claude.Message{
			{Role: "user", Content: mustJSON("early-turn-" + strings.Repeat("a", replayInlineLimit+1000))},
			{Role: "assistant", Content: mustJSON("early-reply")},
			{Role: "user", Content: mustJSON("current-active-task")},
		},
	}
	bridge := ToolBridge{
		Definitions: []ToolDefinition{{Name: "Read", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}

	prompt, files, err := buildClaudePrompt(c, nil, req, false, bridge)
	if err != nil {
		t.Fatalf("buildClaudePrompt failed: %v", err)
	}
	if len(files) != 1 || files[0].FileName != "message.txt" {
		t.Fatalf("expected earlier history archived to message.txt above replayInlineLimit, got %d files", len(files))
	}
	if !strings.Contains(prompt, "core-system-instructions") || !strings.Contains(prompt, "[Current user request]\ncurrent-active-task") || !strings.Contains(prompt, `"name":"Read"`) {
		t.Fatalf("expected system prompt, active task, and tool definitions inline")
	}
	if strings.Contains(prompt, "early-turn-") {
		t.Fatalf("expected early history moved out of inline prompt")
	}
	archived := string(files[0].Data)
	if !strings.Contains(archived, "early-turn-") || strings.Contains(archived, "core-system-instructions") || strings.Contains(archived, "current-active-task") {
		t.Fatalf("unexpected archived message.txt contents")
	}
}

func TestHistoryContinuationRedeclaresToolsAtHighContextAndOnToolChanges(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })

	baseBridge := ToolBridge{
		Definitions: []ToolDefinition{{Name: "Read", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	expandedBridge := ToolBridge{
		Definitions: []ToolDefinition{
			{Name: "Read", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "Grep", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}

	userTurn := historyTurn{Role: "user", Text: "inspect repo"}
	replyTurn := historyTurn{Role: "assistant", Text: "checked"}
	exactKey := historyKeys("client_tools", "sys", baseBridge, []historyTurn{userTurn}, replyTurn)[0]
	flexKey := historyFlexibleKeys("client_tools", "sys", baseBridge, []historyTurn{userTurn}, replyTurn)[0]

	const cidLow = "c_low_context_fixture"
	const cidHigh = "c_high_context_fixture"
	conversations.mu.Lock()
	conversations.temporary[cidLow] = temporaryChat{}
	conversations.temporary[cidHigh] = temporaryChat{}
	conversations.mu.Unlock()
	t.Cleanup(func() {
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		delete(conversations.states, exactKey)
		delete(conversations.states, flexKey)
		delete(conversations.temporary, cidLow)
		delete(conversations.temporary, cidHigh)
	})

	conversations.put(gemini.NewConversationStateFrom(gemini.ConversationSnapshot{CID: cidLow, RID: "r_1", RCID: "rc_1"}), "acc", 50_000, exactKey, flexKey)

	turns := []historyTurn{userTurn, replyTurn, {Role: "user", Text: "next"}}
	ctx := context.WithValue(context.Background(), clientSessionKey{}, "client_tools")

	// Same tools at low context: exact hit, tools remain declared.
	key, changed := continuedHistoryMatch(ctx, "sys", baseBridge, turns)
	if key != exactKey || changed {
		t.Fatalf("expected exact match with toolsChanged=false, got key=%q changed=%v", key, changed)
	}
	if !historyToolsDeclared(true, key, changed) {
		t.Fatalf("expected declared=true for low-context unchanged continuation")
	}

	// ToolSearch adds a tool: flexible hit keeps continuation and forces tool re-declaration.
	key, changed = continuedHistoryMatch(ctx, "sys", expandedBridge, turns)
	if key != flexKey || !changed {
		t.Fatalf("expected flexible match with toolsChanged=true, got key=%q changed=%v", key, changed)
	}
	if historyToolsDeclared(true, key, changed) {
		t.Fatalf("expected declared=false when tool definitions changed")
	}

	// High context (>= redeclareToolsThreshold): even unchanged tools must re-declare.
	conversations.put(gemini.NewConversationStateFrom(gemini.ConversationSnapshot{CID: cidHigh, RID: "r_2", RCID: "rc_2"}), "acc", redeclareToolsThreshold, exactKey, flexKey)
	key, changed = continuedHistoryMatch(ctx, "sys", baseBridge, turns)
	if key != exactKey || changed {
		t.Fatalf("expected exact match at high context, got key=%q changed=%v", key, changed)
	}
	if historyToolsDeclared(true, key, changed) {
		t.Fatalf("expected declared=false when contextTokens >= redeclareToolsThreshold")
	}
}

func TestClaudeOversizeSingleUserTurnArchivesAboveReplayInlineLimit(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	bridge := ToolBridge{
		Definitions: []ToolDefinition{{Name: "Read", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}

	// 1. Post-compaction resume (messages=5, activeUserTurn == systemEnd) with leading <system-reminder>,
	//    where summary fits inline but total exceeds replayInlineLimit (stays < MaxPromptLength).
	compactionReq := claude.ClaudeRequest{
		System: mustJSON("system-prompt-" + strings.Repeat("s", replayInlineLimit+5000)),
		Messages: []claude.Message{
			{Role: "user", Content: mustJSON("<system-reminder>meta</system-reminder>\nThis session is being continued from a previous conversation. key-summary-state")},
			{Role: "assistant", Content: mustJSON([]any{map[string]any{"type": "tool_use", "id": "t1", "name": "Read", "input": map[string]any{"file_path": "a.go"}}})},
			{Role: "user", Content: mustJSON([]any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "restored-file-body"}})},
			{Role: "user", Content: mustJSON("<system-reminder>reminder</system-reminder>")},
			{Role: "user", Content: mustJSON("<total_tokens>100</total_tokens>")},
		},
	}
	prompt, files, err := buildClaudePrompt(c, nil, compactionReq, false, bridge)
	if err != nil {
		t.Fatalf("compaction buildClaudePrompt failed: %v", err)
	}
	if utf8.RuneCountInString(prompt) > replayInlineLimit {
		t.Fatalf("compaction inline prompt exceeded replayInlineLimit: %d", utf8.RuneCountInString(prompt))
	}
	if len(files) != 1 || files[0].FileName != "message.txt" {
		t.Fatalf("expected 1 message.txt archive, got %d files", len(files))
	}
	if !strings.Contains(prompt, "key-summary-state") || !strings.Contains(prompt, `"name":"Read"`) {
		t.Fatalf("expected summary and tool protocol inline")
	}
	if !strings.Contains(string(files[0].Data), "restored-file-body") || !strings.Contains(string(files[0].Data), "system-prompt-") {
		t.Fatalf("expected system prompt and trailing turns in message.txt")
	}

	// 2. Post-compaction where the summary user message itself exceeds replayInlineLimit.
	hugeSummaryReq := claude.ClaudeRequest{
		System: mustJSON("sys"),
		Messages: []claude.Message{
			{Role: "user", Content: mustJSON("This session is being continued from a previous conversation. " + strings.Repeat("u", replayInlineLimit+5000))},
		},
	}
	prompt, files, err = buildClaudePrompt(c, nil, hugeSummaryReq, false, bridge)
	if err != nil {
		t.Fatalf("huge summary buildClaudePrompt failed: %v", err)
	}
	if utf8.RuneCountInString(prompt) > replayInlineLimit || len(files) != 1 || files[0].FileName != "message.txt" {
		t.Fatalf("expected huge summary archived to message.txt, got runes=%d files=%d", utf8.RuneCountInString(prompt), len(files))
	}
	if !strings.Contains(prompt, `"name":"Read"`) || !strings.Contains(string(files[0].Data), "This session is being continued") {
		t.Fatalf("expected tool protocol inline and full summary in message.txt")
	}

	// 3. Single-user-turn multi-step tool loop rebuild above replayInlineLimit (< MaxPromptLength).
	toolLoopReq := claude.ClaudeRequest{
		System: mustJSON("sys"),
		Messages: []claude.Message{
			{Role: "user", Content: mustJSON("fix the bug")},
			{Role: "assistant", Content: mustJSON([]any{map[string]any{"type": "tool_use", "id": "t1", "name": "Read", "input": map[string]any{"file_path": "big.go"}}})},
			{Role: "user", Content: mustJSON([]any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "tool-output-" + strings.Repeat("r", replayInlineLimit+5000)}})},
		},
	}
	prompt, files, err = buildClaudePrompt(c, nil, toolLoopReq, false, bridge)
	if err != nil {
		t.Fatalf("tool loop buildClaudePrompt failed: %v", err)
	}
	if utf8.RuneCountInString(prompt) > replayInlineLimit || len(files) != 1 || files[0].FileName != "message.txt" {
		t.Fatalf("expected tool loop archived to message.txt, got runes=%d files=%d", utf8.RuneCountInString(prompt), len(files))
	}
	if !strings.Contains(prompt, `"name":"Read"`) || !strings.Contains(string(files[0].Data), "tool-output-") {
		t.Fatalf("expected tool protocol inline and tool output in message.txt")
	}

	// 4. Oversize continuation delta (with and without tools) also archives above replayInlineLimit.
	for _, b := range []ToolBridge{bridge, {}} {
		deltaPrompt, deltaFiles, err := buildClaudePrompt(c, nil, toolLoopReq, true, b)
		if err != nil {
			t.Fatalf("oversize delta failed: %v", err)
		}
		if utf8.RuneCountInString(deltaPrompt) > replayInlineLimit || len(deltaFiles) != 1 || deltaFiles[0].FileName != "message.txt" {
			t.Fatalf("expected oversize delta archived to message.txt, got runes=%d files=%d", utf8.RuneCountInString(deltaPrompt), len(deltaFiles))
		}
	}
}