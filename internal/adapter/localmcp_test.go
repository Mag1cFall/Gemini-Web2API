package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/gin-gonic/gin"
)

func TestLocalMCPResponsesAndClaudeBlocks(t *testing.T) {
	calls := []gemini.MCPToolCall{{
		ID:          "call_abc123",
		ServerLabel: "GeminiLocal",
		Name:        "read_file",
		Arguments:   `{"path":"config.json"}`,
		Output:      `{"service":"aurorasync"}`,
		IsError:     false,
		DurationMS:  12,
	}}
	acc := NewEventAccumulator()
	_ = acc.Apply(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: "aurorasync"})
	acc.Usage = &gemini.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	result := generationResult{
		Accumulator: acc,
		ResponseID:  "resp_1",
		Model:       "gemini-4-hydrogen-local",
		MCPCalls:    calls,
	}

	// Responses 非流式对象
	respObj, err := buildResponsesObject("resp_1", 100, "", result, ToolBridge{}, false)
	if err != nil {
		t.Fatalf("buildResponsesObject failed: %v", err)
	}
	items := respObj["output"].([]gin.H)
	if len(items) != 2 || items[0]["type"] != "mcp_call" || items[0]["server_label"] != "GeminiLocal" || items[0]["name"] != "read_file" || items[0]["output"] != `{"service":"aurorasync"}` || items[0]["error"] != nil {
		t.Fatalf("unexpected responses output: %#v", items)
	}
	if items[1]["type"] != "message" {
		t.Fatalf("expected message after mcp_call, got %#v", items[1])
	}

	// Responses 流式事件
	var sseBuf bytes.Buffer
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	w := responseSequenceWriter{writer: rec, responseID: "resp_1", model: "gemini-4-hydrogen-local", created: 100, outputIndexes: map[string]int{}}
	if err := w.finishOutput(respObj); err != nil {
		t.Fatalf("finishOutput failed: %v", err)
	}
	sseText := rec.Body.String()
	for _, want := range []string{
		"event: response.mcp_call.in_progress",
		"event: response.mcp_call_arguments.delta",
		"event: response.mcp_call_arguments.done",
		"event: response.mcp_call.completed",
		"\"type\":\"mcp_call\"",
	} {
		if !strings.Contains(sseText, want) {
			t.Fatalf("missing %q in Responses SSE: %s", want, sseText)
		}
	}

	// Claude 流式块
	sseBuf.Reset()
	proc := claude.NewStreamProcessor("gemini-4-hydrogen-local", &sseBuf, "msg_1")
	if err := proc.EmitMCPToolCall(calls[0].ID, calls[0].Name, calls[0].ServerLabel, calls[0].Arguments, calls[0].Output, calls[0].IsError); err != nil {
		t.Fatalf("EmitMCPToolCall failed: %v", err)
	}
	if err := proc.Finish("end_turn"); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	claudeSSE := sseBuf.String()
	for _, want := range []string{
		`"type":"mcp_tool_use"`,
		`"server_name":"GeminiLocal"`,
		`"type":"mcp_tool_result"`,
		`"tool_use_id":"call_abc123"`,
		`"stop_reason":"end_turn"`,
	} {
		if !strings.Contains(claudeSSE, want) {
			t.Fatalf("missing %q in Claude SSE: %s", want, claudeSSE)
		}
	}

	// Chat Completions 扩展字段（不输出 tool_calls）
	chatObj, err := buildOpenAIResponse("chat_1", 100, result, ToolBridge{}, false, nil)
	if err != nil {
		t.Fatalf("buildOpenAIResponse failed: %v", err)
	}
	choiceMsg := chatObj["choices"].([]gin.H)[0]["message"].(gin.H)
	if _, hasToolCalls := choiceMsg["tool_calls"]; hasToolCalls {
		t.Fatal("Chat Completions 不应输出客户端 tool_calls")
	}
	if _, hasMCP := chatObj["mcp_calls"]; !hasMCP {
		t.Fatal("Chat Completions 应携带 mcp_calls 扩展字段")
	}

	// Gemini 扩展字段（不输出 functionCall）
	gemObj, err := buildGeminiResponse(result, ToolBridge{}, false)
	if err != nil {
		t.Fatalf("buildGeminiResponse failed: %v", err)
	}
	rawGem, _ := json.Marshal(gemObj)
	if strings.Contains(string(rawGem), "functionCall") {
		t.Fatalf("Gemini 响应不应输出 functionCall: %s", rawGem)
	}
	if !strings.Contains(string(rawGem), "mcpCalls") {
		t.Fatalf("Gemini 响应应携带 mcpCalls 扩展字段: %s", rawGem)
	}
}

type adapterHTTPServerProxy struct {
	tls_client.HttpClient
	server *httptest.Server
}

func (p *adapterHTTPServerProxy) Do(req *http.Request) (*http.Response, error) {
	target, err := url.Parse(p.server.URL)
	if err != nil {
		return nil, err
	}
	target.Path = req.URL.Path
	target.RawQuery = req.URL.RawQuery
	stdReq, err := stdhttp.NewRequestWithContext(req.Context(), req.Method, target.String(), req.Body)
	if err != nil {
		return nil, err
	}
	stdReq.Header.Set("X-Orig-Host", req.URL.Hostname())
	for k, vals := range req.Header {
		if k == http.HeaderOrderKey || k == http.PHeaderOrderKey || strings.HasPrefix(k, ":") {
			continue
		}
		for _, v := range vals {
			stdReq.Header.Add(k, v)
		}
	}
	stdResp, err := p.server.Client().Do(stdReq)
	if err != nil {
		return nil, err
	}
	hdr := make(http.Header, len(stdResp.Header))
	for k, vals := range stdResp.Header {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	return &http.Response{
		StatusCode: stdResp.StatusCode,
		Status:     stdResp.Status,
		Header:     hdr,
		Body:       stdResp.Body,
		Request:    req,
	}, nil
}

func attachTestUpstream(t *testing.T, cli *gemini.Client, srv *httptest.Server) {
	t.Helper()
	field := reflect.ValueOf(cli).Elem().FieldByName("httpClient")
	slot := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	orig := slot.Interface().(tls_client.HttpClient)
	slot.Set(reflect.ValueOf(&adapterHTTPServerProxy{HttpClient: orig, server: srv}))
}

func localTestChannelFrame(payload ...any) string {
	frame, _ := json.Marshal(payload)
	return strconv.Itoa(len(frame)) + "\n" + string(frame) + "\n"
}

func localTestStreamBody(thought, text, modelHash, modelName string) string {
	candidate := make([]any, 38)
	candidate[0] = "rc_1"
	candidate[1] = []any{text}
	candidate[8] = []any{2}
	if thought != "" {
		candidate[37] = []any{[]any{thought}}
	}
	root := make([]any, 43)
	root[1] = []any{"c_localmcp_test", "r_localmcp_test"}
	root[4] = []any{candidate}
	root[39] = modelHash
	root[42] = modelName
	item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
	msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
	return localTestChannelFrame(
		[]any{1, []any{msg}},
		[]any{2, []any{[]any{nil, nil, nil, []any{}}}},
		[]any{3, []any{"close"}},
	)
}

func newLocalTestUpstream(t *testing.T, onGenerate func(attempt int, w stdhttp.ResponseWriter, r *stdhttp.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var genCalls atomic.Int32
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
			_ = r.Body.Close()
		}
		host := r.Header.Get("X-Orig-Host")
		switch {
		case host == "gemini.google.com" && r.URL.Path == "/app":
			_, _ = io.WriteString(w, `<script src="https://gemini.gstatic.com/_/mss/boq-gemini-web-uiserver/_/js/k=boq-gemini-web-uiserver.BardChatUi.en.x.2018.O/am=x"></script>`+
				`window.WIZ_global_data = {"SNlM0e":"AT","cfb2h":"boq_gemini-web-uiserver_20261208.07_p0","FdrFJe":"1","TuX5cc":"en","h1eoVe":"https://push.clients6.google.com/upload/","qKIAYe":"feeds/test","Ylro7b":"pctx","d2zJAe":"AIzaSyTestKey","PI9WOb":"CAMS_SERVER"};`)
		case strings.Contains(r.URL.Path, "/batchexecute"):
			rpc := r.URL.Query().Get("rpcids")
			if rpc == "otAQ7b" {
				row := make([]any, 18)
				row[0], row[4], row[11], row[17] = "cf41b0e0dd7d53e5", 2, "4 Hydrogen", 1
				cat := make([]any, 25)
				cat[0], cat[15] = 1, []any{row}
				cat[24] = []any{nil, []any{[]any{[]any{nil, 1}, []any{[]any{1}}, nil, []any{2}}}}
				enc, _ := json.Marshal(cat)
				frame, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(enc)}})
				_, _ = io.WriteString(w, ")]}'\n\n"+string(frame)+"\n")
				return
			}
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", rpc, "[]"}})
			_, _ = io.WriteString(w, ")]}'\n\n"+string(frame)+"\n")
		case host == "geminiweb-pa.clients6.google.com":
			q := r.URL.Query()
			switch {
			case q.Has("CVER"):
				n := genCalls.Load() + 1
				w.Header().Set("X-HTTP-Session-Id", fmt.Sprintf("gsess-%d", n))
				_, _ = io.WriteString(w, "51\n[[0,[\"c\",\"sid-u\",\"\",8,14,30000]]]\n")
			case q.Get("TYPE") == "terminate":
				w.WriteHeader(stdhttp.StatusOK)
			case q.Get("TYPE") == "xmlhttp":
				attempt := int(genCalls.Add(1))
				if onGenerate != nil {
					onGenerate(attempt, w, r)
					return
				}
				_, _ = io.WriteString(w, localTestStreamBody("", "OK", "cf41b0e0dd7d53e5", "4 Hydrogen"))
			default:
				_, _ = io.WriteString(w, "8\n[1,1,0]\n")
			}
		default:
			w.WriteHeader(stdhttp.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &genCalls
}

func newInitializedLocalClient(t *testing.T, id string, srv *httptest.Server, attachApp bool) *gemini.Client {
	t.Helper()
	cli, err := gemini.NewClient(gemini.AccountSource{
		ID:               id,
		Cookies:          []gemini.Cookie{{Name: "__Secure-1PSID", Value: "v1", Domain: ".google.com", Path: "/", Secure: true}},
		Concurrency:      1,
		DisableTelemetry: true,
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.CloseIdleConnections)
	attachTestUpstream(t, cli, srv)
	if err := cli.Init(context.Background()); err != nil {
		t.Fatalf("Init(%s): %v", id, err)
	}
	if attachApp {
		cli.SetLocalMCPApp(gemini.CustomApp{ID: "app-" + id, Name: "GeminiLocal"})
	}
	return cli
}

func TestLocalMCPNoHedgeAndNoRetryAfterToolCalled(t *testing.T) {
	prevHedge := *hedgeSettings.Load()
	defer SetFirstEventHedge(prevHedge)

	t.Run("no_hedge_for_local_model", func(t *testing.T) {
		srv, genCalls := newLocalTestUpstream(t, func(attempt int, w stdhttp.ResponseWriter, r *stdhttp.Request) {
			if attempt == 1 {
				time.Sleep(100 * time.Millisecond)
			}
			_, _ = io.WriteString(w, localTestStreamBody("", "OK", "cf41b0e0dd7d53e5", "4 Hydrogen"))
		})
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newInitializedLocalClient(t, "acc-1", srv, true), "acc-1")
		pool.Add(newInitializedLocalClient(t, "acc-2", srv, true), "acc-2")

		SetFirstEventHedge(FirstEventHedge{
			Auto:   false,
			After:  20 * time.Millisecond,
			Models: []string{"gemini-4-hydrogen-task-local", "gemini-4-hydrogen"},
		})
		proj := newStreamProjection(ToolBridge{}, false)
		proj.holdForLocalMCP()
		res, _, err := runGenerationAttempts(
			context.Background(), pool, "", sessionCreate, "gemini-4-hydrogen-task-local", "resp_local_no_hedge",
			generationMedia{}, 0, ToolBridge{},
			func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "hello", nil, nil },
			func(e gemini.Event) error { return proj.project(e, func(gemini.Event) error { return nil }) },
			proj,
		)
		if err != nil {
			t.Fatalf("runGenerationAttempts(-local) failed: %v", err)
		}
		if res.Accumulator.Primary().Text != "OK" {
			t.Fatalf("text = %q, want OK", res.Accumulator.Primary().Text)
		}
		if got := genCalls.Load(); got != 1 {
			t.Fatalf("-local 开启 FIRST_EVENT_HEDGE 时不应向第二个账号发起备用请求，实际生成次数=%d", got)
		}

		// 对照：普通模型在相同 20ms 阈值与 100ms 首包延迟下确实会触发第二个账号的备用请求
		genCalls.Store(0)
		projNorm := newStreamProjection(ToolBridge{}, false)
		_, _, err = runGenerationAttempts(
			context.Background(), pool, "", sessionCreate, "gemini-4-hydrogen", "resp_norm_hedge",
			generationMedia{}, 0, ToolBridge{},
			func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "hello", nil, nil },
			func(e gemini.Event) error { return projNorm.project(e, func(gemini.Event) error { return nil }) },
			projNorm,
		)
		if err != nil {
			t.Fatalf("runGenerationAttempts(normal) failed: %v", err)
		}
		if got := genCalls.Load(); got != 2 {
			t.Fatalf("对照普通模型应触发备用请求（2 次生成），实际=%d", got)
		}
	})

	t.Run("no_retry_after_tool_called", func(t *testing.T) {
		var toolCalled atomic.Bool
		var seq atomic.Int32
		SetLocalMCPCalls(
			func(accountID string) string { return fmt.Sprintf("lreq-%d-%s", seq.Add(1), accountID) },
			func(reqID string) bool { return toolCalled.Load() },
			func(reqID string) ([]gemini.MCPToolCall, bool) { return nil, toolCalled.Load() },
		)
		defer SetLocalMCPCalls(nil, nil, nil)

		srv, genCalls := newLocalTestUpstream(t, func(attempt int, w stdhttp.ResponseWriter, r *stdhttp.Request) {
			toolCalled.Store(true)
			w.WriteHeader(stdhttp.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream 502")
		})
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newInitializedLocalClient(t, "acc-1", srv, true), "acc-1")
		pool.Add(newInitializedLocalClient(t, "acc-2", srv, true), "acc-2")

		SetFirstEventHedge(FirstEventHedge{Auto: false, After: 0})
		proj := newStreamProjection(ToolBridge{}, false)
		proj.holdForLocalMCP()
		_, _, err := runGenerationAttempts(
			context.Background(), pool, "", sessionCreate, "gemini-4-hydrogen-task-local", "resp_local_no_retry",
			generationMedia{}, 0, ToolBridge{},
			func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "write file", nil, nil },
			func(e gemini.Event) error { return proj.project(e, func(gemini.Event) error { return nil }) },
			proj,
		)
		if err == nil || !strings.Contains(err.Error(), "本机工具已执行，停止自动重试") {
			t.Fatalf("expected stop-retry error after local tool called, got %v", err)
		}
		if got := genCalls.Load(); got != 1 {
			t.Fatalf("本机工具回调后返回可重试 502 不得发起第二次生成尝试，实际=%d", got)
		}
	})
}

func TestLocalMCPStreamingOrderAndInteractions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var called atomic.Bool
	var seq atomic.Int32
	SetLocalMCPCalls(
		func(accountID string) string { return fmt.Sprintf("req-%d-%s", seq.Add(1), accountID) },
		func(reqID string) bool { return called.Load() },
		func(reqID string) ([]gemini.MCPToolCall, bool) {
			if !called.Load() {
				return nil, false
			}
			return []gemini.MCPToolCall{{
				ID:          "call_1",
				ServerLabel: "GeminiLocal",
				Name:        "read_file",
				Arguments:   `{"path":"config.json"}`,
				Output:      "aurorasync",
			}}, true
		},
	)
	defer SetLocalMCPCalls(nil, nil, nil)

	srv, _ := newLocalTestUpstream(t, func(attempt int, w stdhttp.ResponseWriter, r *stdhttp.Request) {
		called.Store(true)
		_, _ = io.WriteString(w, localTestStreamBody("thinking first", "answer after tool", "cf41b0e0dd7d53e5", "4 Hydrogen"))
	})
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newInitializedLocalClient(t, "acc-1", srv, true), "acc-1")
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ConfigureStore(pool, store)

	router := gin.New()
	router.POST("/v1/responses", ResponsesHandler(pool, store))
	router.POST("/v1/messages", ClaudeMessagesHandler(pool))
	router.POST("/v1beta/interactions", InteractionsHandler(pool, store))

	assertOrder := func(t *testing.T, label, body string, markers ...string) {
		t.Helper()
		last := -1
		for _, m := range markers {
			idx := strings.Index(body, m)
			if idx < 0 {
				t.Fatalf("%s missing %q in:\n%s", label, m, body)
			}
			if idx <= last {
				t.Fatalf("%s order violation: %q (at %d) appeared before previous marker (at %d) in:\n%s", label, m, idx, last, body)
			}
			last = idx
		}
	}

	t.Run("responses_stream", func(t *testing.T) {
		called.Store(false)
		req := httptest.NewRequest(stdhttp.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gemini-4-hydrogen-task-local","input":"read config.json","reasoning":{"summary":"auto"},"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertOrder(t, "responses", rec.Body.String(),
			"event: response.reasoning_summary_text.delta",
			"event: response.mcp_call.in_progress",
			"event: response.mcp_call.completed",
			"event: response.output_text.delta",
		)
	})

	t.Run("claude_messages_stream", func(t *testing.T) {
		called.Store(false)
		req := httptest.NewRequest(stdhttp.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gemini-4-hydrogen-task-local","max_tokens":128,"messages":[{"role":"user","content":"read config.json"}],"thinking":{"type":"enabled","budget_tokens":1024},"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertOrder(t, "messages", rec.Body.String(),
			`"thinking_delta"`,
			`"type":"mcp_tool_use"`,
			`"type":"mcp_tool_result"`,
			`"text_delta"`,
			`"answer after tool"`,
		)
	})

	t.Run("interactions_stream", func(t *testing.T) {
		called.Store(false)
		req := httptest.NewRequest(stdhttp.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"gemini-4-hydrogen-task-local","input":"read config.json","generation_config":{"thinking_summaries":"auto"},"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertOrder(t, "interactions_stream", rec.Body.String(),
			`"type":"thought"`,
			`"type":"mcp_server_tool_call"`,
			`"type":"mcp_server_tool_result"`,
			`"type":"model_output"`,
		)
	})

	t.Run("interactions_nonstream", func(t *testing.T) {
		called.Store(false)
		req := httptest.NewRequest(stdhttp.MethodPost, "/v1beta/interactions", strings.NewReader(`{"model":"gemini-4-hydrogen-task-local","input":"read config.json","generation_config":{"thinking_summaries":"auto"},"stream":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertOrder(t, "interactions_nonstream", rec.Body.String(),
			`"type":"thought"`,
			`"type":"mcp_server_tool_call"`,
			`"type":"mcp_server_tool_result"`,
			`"type":"model_output"`,
		)
	})
}

func TestLocalModelTypoReturns404Not503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer SetLocalMCPReason(nil)

	postChat := func(router *gin.Engine, model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(stdhttp.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	t.Run("catalog_not_ready_returns_503", func(t *testing.T) {
		pendingPool := balancer.NewAccountPool(time.Minute, time.Minute)
		pendingPool.Register("acc-pending", balancer.AccountInfo{}, false)
		r := gin.New()
		r.POST("/v1/chat/completions", ChatCompletionHandler(pendingPool))
		if rec := postChat(r, "gemini-4-hydrogen-task-local"); rec.Code != stdhttp.StatusServiceUnavailable {
			t.Fatalf("unready catalog for known -task-local = %d body=%s, want 503", rec.Code, rec.Body.String())
		}
		if rec := postChat(r, "gemini-typo-local"); rec.Code != stdhttp.StatusServiceUnavailable {
			t.Fatalf("unready catalog for typo -local = %d body=%s, want 503", rec.Code, rec.Body.String())
		}
	})

	t.Run("initialized_catalog_known_vs_typo", func(t *testing.T) {
		srv, _ := newLocalTestUpstream(t, nil)
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(newInitializedLocalClient(t, "acc-1", srv, false), "acc-1")
		r := gin.New()
		r.GET("/v1/models", ListModelsHandler(pool))
		r.POST("/v1/chat/completions", ChatCompletionHandler(pool))

		modelsRec := httptest.NewRecorder()
		r.ServeHTTP(modelsRec, httptest.NewRequest(stdhttp.MethodGet, "/v1/models", nil))
		if modelsRec.Code != stdhttp.StatusOK || !strings.Contains(modelsRec.Body.String(), `"gemini-4-hydrogen"`) || strings.Contains(modelsRec.Body.String(), `"gemini-typo-local"`) {
			t.Fatalf("/v1/models = %d body=%s", modelsRec.Code, modelsRec.Body.String())
		}

		// 本机工具未开启 -> 已知 Task 模型返 400，非 Task 对话模型与拼错模型返 404 并写明只支持 Task 模型
		SetLocalMCPReason(func() (int, string) {
			return stdhttp.StatusBadRequest, "本机工具未开启"
		})
		if rec := postChat(r, "gemini-4-hydrogen-task-local"); rec.Code != stdhttp.StatusBadRequest {
			t.Fatalf("known Task model when disabled = %d body=%s, want 400", rec.Code, rec.Body.String())
		}
		if rec := postChat(r, "gemini-4-hydrogen-local"); rec.Code != stdhttp.StatusNotFound || !strings.Contains(rec.Body.String(), "本机工具只支持 Task 模型") {
			t.Fatalf("non-Task chat -local when disabled = %d body=%s, want 404 explaining Task only", rec.Code, rec.Body.String())
		}
		if rec := postChat(r, "gemini-typo-local"); rec.Code != stdhttp.StatusNotFound || !strings.Contains(rec.Body.String(), "本机工具只支持 Task 模型") {
			t.Fatalf("unknown typo model when disabled = %d body=%s, want 404 explaining Task only", rec.Code, rec.Body.String())
		}

		// 隧道尚未就绪 -> 已知 Task 模型返 503，非 Task 对话模型与拼错模型仍返 404
		SetLocalMCPReason(func() (int, string) {
			return stdhttp.StatusServiceUnavailable, "本机工具公网隧道正在建立"
		})
		if rec := postChat(r, "gemini-4-hydrogen-task-local"); rec.Code != stdhttp.StatusServiceUnavailable {
			t.Fatalf("known Task model when tunnel unavailable = %d body=%s, want 503", rec.Code, rec.Body.String())
		}
		if rec := postChat(r, "gemini-4-hydrogen-local"); rec.Code != stdhttp.StatusNotFound {
			t.Fatalf("non-Task chat -local when tunnel unavailable = %d body=%s, want 404", rec.Code, rec.Body.String())
		}
		if rec := postChat(r, "gemini-typo-local"); rec.Code != stdhttp.StatusNotFound {
			t.Fatalf("unknown typo model when tunnel unavailable = %d body=%s, want 404", rec.Code, rec.Body.String())
		}
	})
}
