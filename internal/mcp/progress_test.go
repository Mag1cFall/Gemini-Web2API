package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// setResearchProgressInterval 在测试期间缩短进度轮询间隔并在测试结束后恢复原值
func setResearchProgressInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	orig := researchProgressInterval
	researchProgressInterval = interval
	t.Cleanup(func() { researchProgressInterval = orig })
}

// TestMCPResearchProgress 验证 Deep Research 工具调用带 _meta.progressToken 时以 text/event-stream 应答：报告进行中推送带同一 progressToken、progress 递增的 notifications/progress，完成后发出同一 id 的工具结果与报告正文；不带 progressToken 时以 application/json 立即返回当前状态（MCP 2025-06-18 Progress 与 Streamable HTTP）
func TestMCPResearchProgress(t *testing.T) {
	setResearchProgressInterval(t, 5*time.Millisecond)
	polls := 0
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/responses/resp_1" {
			if polls++; polls < 3 {
				w.Write([]byte(`{"id":"resp_1","status":"in_progress"}`))
				return
			}
			w.Write([]byte(`{"id":"resp_1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"REPORT"}]}]}`))
			return
		}
		http.NotFound(w, r)
	})
	router := mcpRouter(api)
	call := func(meta string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_deep_research","arguments":{"id":"resp_1"}`+meta+`}}`))
		request.Header.Set("Accept", "application/json, text/event-stream")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	response := call(`,"_meta":{"progressToken":"tok"}`)
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/event-stream") {
		t.Fatalf("Content-Type = %q, body = %s", contentType, response.Body)
	}
	var messages []map[string]any
	for _, event := range strings.Split(strings.TrimSpace(response.Body.String()), "\n\n") {
		_, data, _ := strings.Cut(event, "data: ")
		var message map[string]any
		if err := json.Unmarshal([]byte(data), &message); err != nil {
			t.Fatalf("event %q: %v", event, err)
		}
		messages = append(messages, message)
	}
	if len(messages) < 2 {
		t.Fatalf("messages = %v", messages)
	}
	last := 0.0
	for _, message := range messages[:len(messages)-1] {
		params, _ := message["params"].(map[string]any)
		progress, _ := params["progress"].(float64)
		if message["method"] != "notifications/progress" || params["progressToken"] != "tok" || progress <= last {
			t.Fatalf("progress notification = %v", message)
		}
		last = progress
	}
	final := messages[len(messages)-1]
	encoded, _ := json.Marshal(final["result"])
	if final["id"] != float64(7) || !strings.Contains(string(encoded), "REPORT") || !strings.Contains(string(encoded), `"completed"`) {
		t.Fatalf("final message = %v", final)
	}

	polls = 0
	response = call("")
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") || !strings.Contains(response.Body.String(), "in_progress") {
		t.Fatalf("without token: Content-Type = %q, body = %s", contentType, response.Body)
	}
}

// TestMCPResearchProgressIncludesTaskIDInFirstNotification 验证带 progressToken 调用 start_deep_research 时首条进度通知即包含可用于 get_deep_research 的任务 ID，且最终流式返回完成报告
func TestMCPResearchProgressIncludesTaskIDInFirstNotification(t *testing.T) {
	setResearchProgressInterval(t, 5*time.Millisecond)
	startHit := false
	polls := 0
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
			startHit = true
			w.Write([]byte(`{"id":"resp_dr_42","status":"in_progress"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/responses/resp_dr_42":
			if polls++; polls < 2 {
				w.Write([]byte(`{"id":"resp_dr_42","status":"in_progress"}`))
				return
			}
			w.Write([]byte(`{"id":"resp_dr_42","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"DONE"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	router := mcpRouter(api)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"start_deep_research","arguments":{"query":"topic","model":"gemini-research"},"_meta":{"progressToken":"pt1"}}}`))
	request.Header.Set("Accept", "application/json, text/event-stream")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if !startHit {
		t.Fatal("expected POST /v1/responses to be called")
	}
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/event-stream") {
		t.Fatalf("Content-Type = %q, body = %s", contentType, response.Body)
	}
	events := strings.Split(strings.TrimSpace(response.Body.String()), "\n\n")
	if len(events) < 2 {
		t.Fatalf("expected progress + result events, got %q", response.Body.String())
	}
	var messages []map[string]any
	for _, event := range events {
		_, data, _ := strings.Cut(event, "data: ")
		var msg map[string]any
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			t.Fatalf("unmarshal event %q: %v", event, err)
		}
		messages = append(messages, msg)
	}
	firstParams, _ := messages[0]["params"].(map[string]any)
	firstMsg, _ := firstParams["message"].(string)
	if !strings.Contains(firstMsg, "resp_dr_42") {
		t.Fatalf("first progress message = %q, want task id resp_dr_42", firstMsg)
	}
	last := 0.0
	for _, msg := range messages[:len(messages)-1] {
		params, _ := msg["params"].(map[string]any)
		progress, _ := params["progress"].(float64)
		if msg["method"] != "notifications/progress" || params["progressToken"] != "pt1" || progress <= last {
			t.Fatalf("progress notification = %v", msg)
		}
		last = progress
	}
	final := messages[len(messages)-1]
	encoded, _ := json.Marshal(final["result"])
	if final["id"] != float64(9) || !strings.Contains(string(encoded), "DONE") || !strings.Contains(string(encoded), `"completed"`) {
		t.Fatalf("final message = %v", final)
	}
}
