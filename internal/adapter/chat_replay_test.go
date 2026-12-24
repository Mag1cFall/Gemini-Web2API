package adapter

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

func TestChatRebuildKeepsAttachmentOwnersAndCurrentInstruction(t *testing.T) {
	quoted := func(s string) json.RawMessage { b, _ := json.Marshal(s); return b }
	images := json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,Yg=="}},{"type":"image_url","image_url":{"url":"data:image/png;base64,Yw=="}}]`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, long := range []bool{false, true} {
		history := "first-user-instruction"
		if long {
			history += strings.Repeat("x", gemini.MaxPromptLength)
		}
		first, _ := json.Marshal([]map[string]any{
			{"type": "text", "text": history + " literal [Image] inside prose"},
			{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64,YQ=="}},
		})
		req := ChatRequest{Messages: []ChatMessage{
			{Role: "user", Content: first},
			{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall("old", "Read", "{}")}},
			{Role: "tool", ToolCallID: "old", Content: images},
			{Role: "user", Content: quoted("current-docs-instruction")},
			{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall("one", "Edit", "{}"), responsesPriorToolCall("two", "Edit", "{}")}},
			{Role: "tool", ToolCallID: "two", Content: quoted("second-edit-result")},
			{Role: "tool", ToolCallID: "one", Content: quoted("first-edit-result")},
			{Role: "system", Content: quoted("turn budget")},
		}}
		wantFiles := 3
		if long {
			wantFiles++
		}
		prompt, files, err := buildOpenAIChatPrompt(c, nil, req, false, ToolBridge{})
		if err != nil || utf8.RuneCountInString(prompt) > gemini.MaxPromptLength || len(files) != wantFiles || string(files[0].Data)+string(files[1].Data)+string(files[2].Data) != "abc" {
			t.Fatalf("long=%v input runes=%d files=%d err=%v", long, utf8.RuneCountInString(prompt), len(files), err)
		}
		for _, marker := range []string{"current-docs-instruction", "second-edit-result", "first-edit-result", "turn budget", "[Result:Edit #1]", "[Result:Edit #2]"} {
			if strings.Count(prompt, marker) != 1 {
				t.Fatalf("long=%v missing/duplicated live tail: %s", long, marker)
			}
		}
		hist := prompt
		if long {
			hist = string(files[3].Data)
			if strings.Contains(hist, "current-docs-instruction") || strings.Contains(prompt, "first-user-instruction") {
				t.Fatal("current turn duplicated or misplaced")
			}
		}
		if !strings.Contains(hist, "first-user-instruction") || !strings.Contains(hist, "literal [Image] inside prose") || !strings.Contains(hist, "Attachment 1 belongs to this historical user message") || !strings.Contains(hist, "Attachments 2–3 belong to this historical tool message") || !strings.Contains(prompt, "Current user request") {
			t.Fatalf("long=%v current task or historical attachment owner not marked", long)
		}
		delta, deltaFiles, err := buildOpenAIChatPrompt(c, nil, req, true, ToolBridge{})
		if err != nil || len(deltaFiles) != 0 || strings.Contains(delta, "first-user-instruction") || strings.Contains(delta, "Current user request") || !strings.Contains(delta, "second-edit-result") {
			t.Fatal("incremental continuation was changed")
		}
	}
}

func TestChatRebuildOversizeCurrentToolResultIsLossless(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, size := range []int{replayInlineLimit + 5000, gemini.MaxPromptLength} {
		result := "begin-tool-result" + strings.Repeat("汉", size) + "end-tool-result"
		b, _ := json.Marshal(result)
		req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"active instruction"`)}, {Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall("tool", "Read", "{}")}}, {Role: "tool", ToolCallID: "tool", Content: b}}}
		prompt, files, err := buildOpenAIChatPrompt(c, nil, req, false, ToolBridge{})
		if err != nil || utf8.RuneCountInString(prompt) > replayInlineLimit || len(files) != 1 || !strings.Contains(string(files[0].Data), result) || !strings.Contains(string(files[0].Data), "active instruction") {
			t.Fatalf("size=%d oversize tool result or active instruction was lost (runes=%d files=%d err=%v)", size, utf8.RuneCountInString(prompt), len(files), err)
		}
	}
}
