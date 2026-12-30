package adapter

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBrowserResponsesAgentToolRoundTrip(t *testing.T) {
	// 企业版网页的代码块会把语言及按钮文字拼进 innerText。
	const call = "[Call:lookup]\n[Arg:name]\n\n纯文本\nnotes\ncontent_copy\nsample\n\n[/Arg]\n[/Call]"
	const result = "record-742"
	const final = "查询结果为 record-742。"
	var chats atomic.Int32
	prompts := make(chan string, 2)
	pool := browserStreamFixture(t, func(enc *json.Encoder, prompt string) {
		select {
		case prompts <- prompt:
		default:
			t.Error("unexpected extra prompt")
		}
		snapshot := final
		if chats.Add(1) == 1 {
			snapshot = call
		}
		_ = enc.Encode(gin.H{"Snapshot": snapshot})
	})
	router := gin.New()
	router.POST("/v1/responses", ResponsesHandler(pool, nil))

	context := "资料开始\n" + strings.Repeat("  - 条目 sample\n    detail: synthetic\n\n", 1024) + "资料结束"
	input := []gin.H{
		{"role": "user", "content": context},
		{"role": "assistant", "content": "已读完资料"},
		{"role": "user", "content": "选取第一项"},
		{"role": "assistant", "content": "选中 sample"},
		{"role": "user", "content": "查询选中项"},
	}
	store := false
	request := ResponsesRequest{Model: "gemini-4-neon", Stream: true, Store: &store, Tools: []ResponsesTool{{
		Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
	}}}
	var err error
	for round := 1; round <= 2; round++ {
		request.Input, err = json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var prompt string
		select {
		case prompt = <-prompts:
		default:
			t.Fatalf("round %d: missing prompt", round)
		}
		for i, msg := range input[:5] {
			if !strings.Contains(prompt, msg["content"].(string)) {
				t.Fatalf("round %d: message %d changed", round, i)
			}
		}
		if !strings.Contains(prompt, "lookup") || round == 2 && !strings.Contains(prompt, result) {
			t.Fatalf("round %d: missing tool context", round)
		}

		if s := pool.Status(); chats.Load() != int32(round) || s.Available != 1 || s.CoolingDown != 0 {
			t.Fatalf("round %d: chats=%d available=%d cooling=%d", round, chats.Load(), s.Available, s.CoolingDown)
		}
		body := rec.Body.String()
		_, data, ok := strings.Cut(body, "event: response.completed\ndata: ")
		if rec.Code != 200 || !ok {
			t.Fatalf("round %d: HTTP %d %s", round, rec.Code, body[max(0, len(body)-600):])
		}
		line, _, _ := strings.Cut(data, "\n")
		var completed struct{ Response struct{ Output []gin.H } }
		if err := json.Unmarshal([]byte(line), &completed); err != nil {
			t.Fatal(err)
		}
		output := completed.Response.Output
		if len(output) != 1 {
			t.Fatalf("round %d: output=%v", round, output)
		}
		item := output[0]
		if round == 1 {
			id, _ := item["call_id"].(string)
			if item["type"] != "function_call" || id == "" || item["name"] != "lookup" || item["arguments"] != `{"name":"sample"}` || !strings.Contains(body, "event: response.function_call_arguments.done") {
				t.Fatalf("unexpected call: %v", item)
			}
			input = append(input, item, gin.H{"type": "function_call_output", "call_id": id, "output": result})
		} else if item["type"] != "message" || !strings.Contains(line, `"text":"`+final+`"`) || !strings.Contains(body, "event: response.output_text.delta") {
			t.Fatalf("unexpected final message: %v", item)
		}
	}
}
