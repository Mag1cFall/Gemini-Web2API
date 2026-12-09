package fieldorder

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func samplePayloads() []struct {
	name     string
	protocol string
	payload  any
} {
	return []struct {
		name     string
		protocol string
		payload  any
	}{
		{
			name:     "chat_chunk",
			protocol: "chat",
			payload: gin.H{
				"usage":   gin.H{"prompt_tokens": 1200, "completion_tokens": 48, "total_tokens": 1248},
				"model":   "gemini-4-hydrogen",
				"object":  "chat.completion.chunk",
				"created": 1765200000,
				"id":      "chatcmpl-12345",
				"choices": []gin.H{{
					"finish_reason": nil,
					"index":         0,
					"delta":         gin.H{"role": "assistant", "content": "hello world", "reasoning_content": "thinking"},
				}},
			},
		},
		{
			name:     "responses_full",
			protocol: "responses",
			payload: gin.H{
				"status":     "completed",
				"object":     "response",
				"id":         "resp_12345",
				"created_at": 1765200000,
				"model":      "gemini-4-hydrogen",
				"output": []gin.H{
					{
						"id":     "rs_1",
						"type":   "reasoning",
						"status": "completed",
						"summary": []gin.H{
							{"type": "summary_text", "text": "step one summary"},
						},
					},
					{
						"id":     "msg_1",
						"type":   "message",
						"role":   "assistant",
						"status": "completed",
						"content": []gin.H{
							{"type": "output_text", "text": "Here is the final answer.", "annotations": []any{}},
						},
					},
				},
				"usage": gin.H{
					"input_tokens":         1200,
					"output_tokens":        80,
					"total_tokens":         1280,
					"input_tokens_details": gin.H{"cached_tokens": 400},
				},
			},
		},
	}
}

func TestOfficialMarshalKeyOrder(t *testing.T) {
	samples := samplePayloads()
	rawChat, err := json.Marshal(Official(samples[0].protocol, samples[0].payload))
	if err != nil {
		t.Fatalf("chat marshal: %v", err)
	}
	if !strings.HasPrefix(string(rawChat), `{"id":"chatcmpl-12345","object":"chat.completion.chunk","created":1765200000,"model":"gemini-4-hydrogen"`) {
		t.Fatalf("unexpected chat order: %s", rawChat)
	}
	rawResp, err := json.Marshal(Official(samples[1].protocol, samples[1].payload))
	if err != nil {
		t.Fatalf("responses marshal: %v", err)
	}
	if !strings.HasPrefix(string(rawResp), `{"id":"resp_12345","object":"response","created_at":1765200000,"status":"completed"`) {
		t.Fatalf("unexpected responses order: %s", rawResp)
	}
}

func BenchmarkOfficialMarshal(b *testing.B) {
	for _, s := range samplePayloads() {
		b.Run(s.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := json.Marshal(Official(s.protocol, s.payload))
				if err != nil || len(out) == 0 {
					b.Fatalf("marshal: %v", err)
				}
			}
		})
	}
}
