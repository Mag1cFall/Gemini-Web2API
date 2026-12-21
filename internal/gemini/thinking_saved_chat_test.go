package gemini

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// TestStreamThinkingLevelSelectsChat 验证不保存历史时经 Client.Stream 发出的生成请求：有思考档位的模型以中、高思考强度在普通会话中发送并写入该档位，低思考强度仍为临时对话，没有思考档位的模型带高思考强度仍为临时对话
func TestStreamThinkingLevelSelectsChat(t *testing.T) {
	levels := []ThinkingLevel{ThinkingLow, ThinkingMedium, ThinkingHigh}
	for _, c := range []struct {
		name      string
		levels    []ThinkingLevel
		requested ThinkingLevel
		temporary bool
	}{
		{"high", levels, ThinkingHigh, false},
		{"medium", levels, ThinkingMedium, false},
		{"low", levels, ThinkingLow, true},
		{"no-levels-high", nil, ThinkingHigh, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, err := NewClient(AccountSource{
				ID:       "thinking-chat",
				Language: "zh-TW,zh;q=0.9,en-US;q=0.8",
				Chrome:   158,
				Cookies: []Cookie{
					{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
					{Name: "__Secure-1PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
					{Name: "__Secure-3PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
				},
			}, "", false)
			if err != nil {
				t.Fatal(err)
			}
			stub := &telemetryStubClient{HttpClient: client.httpClient, sendDone: make(chan struct{})}
			client.httpClient = stub
			ctx := context.Background()
			if err := client.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			client.bootstrapMu.Lock()
			for i := range client.bootstrap.Catalog.models {
				client.bootstrap.Catalog.models[i].ThinkingLevels = c.levels
			}
			client.bootstrapMu.Unlock()

			var session ConversationSnapshot
			request := GenerateRequest{Prompt: "Reply with exactly: OK", ThinkingLevel: c.requested, OnSession: func(snapshot ConversationSnapshot) { session = snapshot }}
			if err := client.Stream(ctx, request, func(Event) error { return nil }); err != nil {
				t.Fatalf("Stream: %v", err)
			}

			inner := sentGenerateInner(t, stub)
			if c.temporary && inner[45] != float64(1) || !c.temporary && inner[45] != nil {
				t.Fatalf("inner[45] = %v，临时对话 = %v", inner[45], c.temporary)
			}
			if inner[80] != float64(c.requested) {
				t.Fatalf("inner[80] = %v，want %d", inner[80], c.requested)
			}
			if session.CID == "" || session.Saved == c.temporary || session.ThinkingLevel != c.requested {
				t.Fatalf("OnSession 快照 = %+v，want Saved=%v ThinkingLevel=%d", session, !c.temporary, c.requested)
			}
		})
	}
}

// sentGenerateInner 返回 stub 记录到的唯一一次生成请求的 inner 数组
func sentGenerateInner(t *testing.T, stub *telemetryStubClient) []any {
	t.Helper()
	stub.mu.Lock()
	defer stub.mu.Unlock()
	var found []any
	for _, recorded := range stub.requests {
		if recorded.Method != "POST" || !strings.Contains(recorded.URL, "/v1/processSession") {
			continue
		}
		form, err := url.ParseQuery(string(recorded.Body))
		if err != nil || form.Get("count") != strconv.Itoa(2) {
			continue
		}
		var config any
		if err := json.Unmarshal([]byte(form.Get("req0___data__")), &config); err != nil {
			t.Fatal(err)
		}
		inner, _ := valueAt(config, 0, 7, 4, 0)
		if found != nil {
			t.Fatal("记录到多次生成请求")
		}
		found, _ = inner.([]any)
	}
	if found == nil {
		t.Fatal("没有记录到生成请求")
	}
	return found
}
