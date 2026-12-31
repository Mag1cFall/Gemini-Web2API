package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

func TestResponsesCompactHandlerWithThinkingSuffixAndExpandRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{
		{ID: "gemini-4-neon", DisplayName: "4 Neon"},
	}), "acc-a")

	router := gin.New()
	router.POST("/v1/responses/compact", ResponsesCompactHandler(pool, nil))

	reqBody := `{
		"model": "gemini-4-neon(high)",
		"input": [
			{"type": "message", "role": "user", "content": "Remember codename ORBIT-77"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Noted ORBIT-77."}]},
			{"type": "compaction_trigger"}
		]
	}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	var parsed struct {
		Object string            `json:"object"`
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if parsed.Object != "response.compaction" {
		t.Fatalf("object = %q, want response.compaction; body=%s", parsed.Object, string(body))
	}
	if len(parsed.Output) == 0 {
		t.Fatalf("expected non-empty output, got %s", string(body))
	}
	var lastItem struct {
		Type             string `json:"type"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(parsed.Output[len(parsed.Output)-1], &lastItem); err != nil {
		t.Fatalf("unmarshal last output item: %v", err)
	}
	if lastItem.Type != "compaction" {
		t.Fatalf("last output type = %q, want compaction", lastItem.Type)
	}
	decoded, err := base64.StdEncoding.DecodeString(lastItem.EncryptedContent)
	if err != nil {
		t.Fatalf("decode encrypted_content: %v", err)
	}
	var payload compactionPayload
	if err := json.Unmarshal(decoded, &payload); err != nil || payload.Version != 1 {
		t.Fatalf("invalid compactionPayload: err=%v payload=%+v", err, payload)
	}
	// Trailing compaction_trigger must have been stripped.
	for _, item := range payload.Items {
		if responsesItemType(item) == "compaction_trigger" {
			t.Fatalf("compaction_trigger leaked into compacted items: %s", string(item))
		}
	}

	// Round-trip: feeding output + new user message into expandCompaction must succeed cleanly.
	followUp := append(parsed.Output, userTextMessage("What was the codename?"))
	followUpRaw, _ := json.Marshal(followUp)
	expanded, err := expandCompaction(followUpRaw)
	if err != nil {
		t.Fatalf("expandCompaction failed: %v", err)
	}
	if !strings.Contains(string(expanded), "ORBIT-77") {
		t.Fatalf("expanded input lost original user text: %s", string(expanded))
	}
}

func TestResponsesHandlerCompactionTriggerNonStreamAndStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newClientWithModels(t, "acc-a", []gemini.Model{
		{ID: "gemini-4-neon", DisplayName: "4 Neon"},
	}), "acc-a")

	router := gin.New()
	router.POST("/v1/responses", ResponsesHandler(pool, nil))

	t.Run("non-stream", func(t *testing.T) {
		reqBody := `{
			"model": "gemini-4-neon",
			"stream": false,
			"store": false,
			"input": [
				{"type": "message", "role": "user", "content": "hello"},
				{"type": "compaction_trigger"}
			]
		}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Status string `json:"status"`
			Output []struct {
				Type string `json:"type"`
			} `json:"output"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.Status != "completed" {
			t.Fatalf("status field = %q, want completed", resp.Status)
		}
		if len(resp.Output) == 0 || resp.Output[0].Type != "compaction" {
			t.Fatalf("output.0.type want compaction; body=%s", rec.Body.String())
		}
	})

	t.Run("stream", func(t *testing.T) {
		reqBody := `{
			"model": "gemini-4-neon",
			"stream": true,
			"store": false,
			"input": [
				{"type": "message", "role": "user", "content": "hello"},
				{"type": "compaction_trigger"}
			]
		}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		sse := rec.Body.String()
		for _, wantEvent := range []string{
			"event: response.created",
			"event: response.in_progress",
			"event: response.output_item.added",
			"event: response.output_item.done",
			"event: response.completed",
			`"type":"compaction"`,
		} {
			if !strings.Contains(sse, wantEvent) {
				t.Fatalf("SSE stream missing %q;\nfull stream:\n%s", wantEvent, sse)
			}
		}
	})
}
