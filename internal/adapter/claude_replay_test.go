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