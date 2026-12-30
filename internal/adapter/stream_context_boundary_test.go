package adapter

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// Check the payload prepared for a new web chat vs a known continuation;
// never rely on whether a real model happens to answer on topic.
func TestChatContinuationAndRebuildPayloadKeepToolResultsInTheirOwnHistory(t *testing.T) {
	quoted := func(s string) json.RawMessage {
		b, _ := json.Marshal(s)
		return b
	}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, label := range []string{"fixture-A", "fixture-B", "fixture-A"} {
		other := "fixture-A"
		if label == other {
			other = "fixture-B"
		}
		req := ChatRequest{Messages: []ChatMessage{
			{Role: "user", Content: quoted("common prefix")},
			{Role: "assistant", Content: quoted(label + " earlier answer")},
			{Role: "user", Content: quoted(label + " current instruction")},
			{Role: "assistant", ToolCalls: []OpenAIToolCall{
				responsesPriorToolCall("call_one", "Edit", `{"file":"one"}`),
				responsesPriorToolCall("call_two", "Edit", `{"file":"two"}`),
			}},
			{Role: "tool", ToolCallID: "call_two", Content: quoted(label + " second edit result")},
			{Role: "tool", ToolCallID: "call_one", Content: quoted(label + " first edit result")},
			{Role: "user", Content: quoted(label + " latest instruction")},
		}}
		for _, resume := range []bool{true, false} {
			prompt, files, err := buildOpenAIChatPrompt(ctx, nil, req, resume, ToolBridge{})
			if err != nil || len(files) != 0 {
				t.Fatalf("building prompt: files=%d, err=%v", len(files), err)
			}
			second := strings.Index(prompt, "[Result:Edit #2]")
			first := strings.Index(prompt, "[Result:Edit #1]")
			if second < 0 || first <= second ||
				!strings.Contains(prompt[second:first], label+" second edit result") ||
				!strings.Contains(prompt[first:], label+" first edit result") {
				t.Fatalf("reverse tool results lost their call binding (resume=%v): %s", resume, prompt)
			}
			if strings.Contains(prompt, other) || !strings.Contains(prompt, label+" latest instruction") {
				t.Fatalf("incorrect request boundary (resume=%v): %s", resume, prompt)
			}
			if got := strings.Contains(prompt, label+" current instruction"); got == resume {
				t.Fatalf("want the original instruction only on full rebuild (resume=%v): %s", resume, prompt)
			}
		}
	}
}
