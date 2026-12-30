package adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/encoding/protowire"
)

// 只用本地假上游。独立组装最小回答，检查调用方的完整 API 输出。
func enterpriseAnswer(text string) string {
	field := func(n protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, 2), b)
	}
	msg := append(field(1, []byte("model")), field(2, field(10, field(3, []byte(text))))...)
	event := field(1, field(12, msg))
	event = append(event, field(13, []byte{56, 17, 88, 2, 48, 19})...)
	return base64.StdEncoding.EncodeToString(field(3, event))
}

func TestEnterpriseHandlers(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_ACCOUNTS", "team-test")
	var submitted, closed atomic.Int32
	var tool atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Header.Get("X-Orig-Host")
		if host == "enterprise.gemini.google.com" && r.URL.Path == "/u/2/" {
			io.WriteString(w, `<script>window.WIZ_global_data={"oPEP7c":"team@example.test","SNlM0e":"test","iklPnb":"server-test","config":"{\"projectNumber\":\"9876543210\",\"modelConfigInfo\":{\"resolvedModels\":[{\"modelId\":\"gemini-4-neon\",\"displayName\":\"Gemini Neon\"}]}}"}</script>`)
			return
		}
		if r.Header.Get("X-Goog-AuthUser") != "2" || r.Header.Get("Origin") != "https://enterprise.gemini.google.com" || r.Header.Get("Authorization") == "" {
			t.Error("incorrect Enterprise account or origin")
			http.Error(w, "denied", 403)
			return
		}
		if host == "discoveryengine.clients6.google.com" && strings.Contains(r.URL.Path, "/projects/9876543210/") && strings.HasSuffix(r.URL.Path, ":listAvailableAgentViews") {
			io.WriteString(w, `{"agentViews":[{"name":"projects/9876543210/locations/global/agents/assistant-test"}]}`)
			return
		}
		if host != "aiplatform.clients6.google.com" || !strings.HasSuffix(r.URL.Path, "/CreateTaskBidiStream") || r.Header.Get("X-Server-Token") != "server-test" {
			t.Error("unexpected transport")
			http.Error(w, "invalid", 400)
			return
		}
		q := r.URL.Query()
		switch {
		case q.Has("CVER"):
			if r.FormValue("count") != "0" {
				t.Error("missing handshake")
			}
			w.Header().Set("X-HTTP-Session-Id", "header-session")
			io.WriteString(w, localTestChannelFrame([]any{0, []any{"c", "test-sid", "", 8}}))
		case q.Get("TYPE") == "terminate":
			closed.Add(1)
		case q.Get("RID") == "rpc":
			answer := "企业回复"
			if tool.Load() {
				answer = "[Call:lookup]\n[Arg:name]\n```\nsample\n```\n[/Arg]\n[/Call]"
			}
			io.WriteString(w, localTestChannelFrame([]any{1, []any{enterpriseAnswer(answer)}}, []any{2, []any{"GgQSAggB"}}))
		default:
			submitted.Add(1)
			data, err := base64.StdEncoding.DecodeString(r.FormValue("req0___data__"))
			if err != nil || !bytes.Contains(data, []byte("publishers/google/models/gemini-4-neon")) || !bytes.Contains(data, []byte("check-me")) || q.Get("SID") != "test-sid" || q.Get("gsessionid") != "header-session" {
				t.Error("invalid CreateTask")
			}
			if tool.Load() && !bytes.Contains(data, []byte("lookup")) {
				t.Error("tool definition missing from task")
			}
			io.WriteString(w, "7\n[1,1,0]")
		}
	}))
	defer srv.Close()
	cli, err := gemini.NewClient(gemini.AccountSource{ID: "team-test", AuthUser: 2, ExpectedEmail: "team@example.test", DisableTelemetry: true, Cookies: []gemini.Cookie{{Name: "SAPISID", Value: "synthetic", Domain: ".google.com", Path: "/"}}}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.CloseIdleConnections()
	attachTestUpstream(t, cli, srv)
	if err = cli.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = cli.FetchUsage(context.Background()); !errors.Is(err, gemini.ErrUsageUnavailable) {
		t.Fatalf("usage: %v", err)
	}
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(cli, "team-test")
	router := gin.New()
	router.GET("/v1/models", ListModelsHandler(pool))
	models := httptest.NewRecorder()
	router.ServeHTTP(models, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if models.Code != 200 || !strings.Contains(models.Body.String(), `"gemini-4-neon"`) || strings.Contains(models.Body.String(), `"image"`) || !strings.Contains(models.Body.String(), `"input_modalities":["text"]`) {
		t.Fatalf("Enterprise models: %s", models.Body.String())
	}
	router.POST("/v1/chat/completions", ChatCompletionHandler(pool))
	router.POST("/v1/responses", ResponsesHandler(pool, nil))
	router.POST("/v1/messages", ClaudeMessagesHandler(pool))
	router.POST("/v1beta/models/*action", GeminiRouterHandler(pool, nil))
	for _, tc := range []struct{ name, route, input, want, end string }{
		{"chat", "/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"check-me"}],"stream":true}`, "企业回复", "[DONE]"},
		{"responses", "/v1/responses", `{"model":"gemini-4-neon","input":"check-me","store":false,"stream":true}`, "企业回复", "response.completed"},
		{"claude", "/v1/messages", `{"model":"gemini-4-neon","max_tokens":100,"messages":[{"role":"user","content":"check-me"}],"stream":true}`, "企业回复", "message_stop"},
		{"google", "/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"check-me"}]}]}`, "企业回复", "STOP"},
		{"tool", "/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"check-me"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"name":{"type":"string"}}}}}]}`, "lookup", "tool_calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool.Store(tc.name == "tool")
			before := submitted.Load()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.route, strings.NewReader(tc.input))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			out := rec.Body.String()
			if rec.Code != 200 || !strings.Contains(out, tc.want) || !strings.Contains(out, tc.end) {
				t.Fatalf("HTTP %d: %.900s", rec.Code, out)
			}
			if submitted.Load() != before+1 || closed.Load() != submitted.Load() {
				t.Error("unexpected number of submitted/closed tasks")
			}
		})
	}
}
