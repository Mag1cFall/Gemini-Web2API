package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type batchHTTPTestAdapter struct {
	tls_client.HttpClient
	server *httptest.Server
}

func (a *batchHTTPTestAdapter) Do(req *http.Request) (*http.Response, error) {
	target, err := url.Parse(a.server.URL)
	if err != nil {
		return nil, err
	}
	target.Path = req.URL.Path
	target.RawQuery = req.URL.RawQuery
	stdReq, err := stdhttp.NewRequestWithContext(req.Context(), req.Method, target.String(), req.Body)
	if err != nil {
		return nil, err
	}
	for k, vals := range req.Header {
		if k == http.HeaderOrderKey || k == http.PHeaderOrderKey || strings.HasPrefix(k, ":") {
			continue
		}
		for _, v := range vals {
			stdReq.Header.Add(k, v)
		}
	}
	stdResp, err := a.server.Client().Do(stdReq)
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

func TestCustomMCPGeneratePayloadMatchesOfficialCapture(t *testing.T) {
	base := buildGeneratePayload(GenerateRequest{
		Prompt:    "hello",
		ModelMode: 4,
	}, "en", Preferences{}, "req-1", "ctx-1", false, false)
	if base[9] != nil {
		t.Fatalf("普通请求 inner[9] 应为空，得到 %#v", base[9])
	}

	withApp := buildGeneratePayload(GenerateRequest{
		Prompt:        "read config.json",
		ModelMode:     4,
		CustomAppID:   "28aa53eb-7971-41f3-b7c2-001122334455",
		CustomAppName: "GeminiLocal",
	}, "en", Preferences{}, "req-2", "ctx-2", false, false)
	got, err := json.Marshal(withApp[9])
	if err != nil {
		t.Fatalf("序列化 inner[9] 失败: %v", err)
	}
	want := `[["custom_mcp__28aa53eb-7971-41f3-b7c2-001122334455","GeminiLocal"]]`
	if string(got) != want {
		t.Fatalf("inner[9] = %s, want %s", got, want)
	}
	if withApp[49] != 0 {
		t.Fatalf("普通自定义应用请求 inner[49] = %v, want 0", withApp[49])
	}
	if msg, ok := withApp[0].([]any); !ok || len(msg) == 0 || msg[0] != "read config.json" {
		t.Fatalf("自定义应用请求 inner[0][0] = %#v, want %q", withApp[0], "read config.json")
	}

	taskWithApp := buildGeneratePayload(GenerateRequest{
		Prompt:        "read README.md",
		ModelMode:     4,
		Feature:       FeatureTask,
		CustomAppID:   "28aa53eb-7971-41f3-b7c2-001122334455",
		CustomAppName: "GeminiLocal",
	}, "en", Preferences{}, "req-3", "ctx-3", false, false)
	gotTaskSlot9, _ := json.Marshal(taskWithApp[9])
	if string(gotTaskSlot9) != want {
		t.Fatalf("Task 自定义应用请求 inner[9] = %s, want %s", gotTaskSlot9, want)
	}
	if taskWithApp[49] != int(FeatureTask) || taskWithApp[83] != 1 {
		t.Fatalf("Task 自定义应用请求槽位错误: inner[49]=%v inner[83]=%v", taskWithApp[49], taskWithApp[83])
	}
}

func TestFormatCustomAppPrompt(t *testing.T) {
	if got := formatCustomAppPrompt("GeminiLocal", "Read config.json"); got != "@GeminiLocal  Read config.json" {
		t.Fatalf("got %q", got)
	}
	if got := formatCustomAppPrompt("GeminiLocal", "@GeminiLocal  Read config.json"); got != "@GeminiLocal  Read config.json" {
		t.Fatalf("重复加前缀: got %q", got)
	}
}

func TestCustomMCPRPCPayloadsMatchOfficialCapture(t *testing.T) {
	type capturedCall struct {
		kind       string // "batch" | "graphql_post" | "graphql_get"
		rpcID      string
		sourcePath string
		hl         string
		ext730     string
		ext525     []any
		fReq       string
		querySig   string
		vars       string
	}
	var mu sync.Mutex
	var captured []capturedCall
	var getPermPayload string
	var permUpdated bool

	wrbResponse := func(rpcID, payload string) string {
		frame, err := json.Marshal([]any{[]any{"wrb.fr", rpcID, payload, nil, nil, nil, "generic"}})
		if err != nil {
			t.Fatalf("marshal wrb.fr failed: %v", err)
		}
		return ")]}'\n\n" + string(frame) + "\n"
	}

	const (
		probeEndpoint = "https://demo-our-violation-casa.trycloudflare.com/mcp/gemprobe2026secretkey99"
		deleteAppID   = "92f1c9e8f79eefcf0006622e90918d4800adfbb24f077ed5"
		getAppID      = "f9ef80d29de130c80006622dfadf691d00802878052bd5b9"
	)

	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if strings.Contains(r.URL.Path, "/graphql/") {
			var qSig, vars string
			kind := "graphql_get"
			if r.Method == stdhttp.MethodPost {
				kind = "graphql_post"
				var reqBody struct {
					QuerySignature string          `json:"querySignature"`
					Variables      json.RawMessage `json:"variables"`
				}
				if err := json.Unmarshal(bodyBytes, &reqBody); err != nil {
					t.Errorf("decode graphql body: %v", err)
				}
				qSig = reqBody.QuerySignature
				vars = string(reqBody.Variables)
			} else {
				qSig = r.URL.Query().Get("query_signature")
				vars = r.URL.Query().Get("variables")
			}
			mu.Lock()
			captured = append(captured, capturedCall{kind: kind, querySig: qSig, vars: vars})
			mu.Unlock()
			switch qSig {
			case customMCPAuthQuerySig:
				_, _ = io.WriteString(w, `{"data":{"initiateCustomMcpAuth":{"authRequired":false}}}`)
			case customMCPDetailsQuerySig:
				_, _ = io.WriteString(w, `{"data":{"viewer":{"rpcs":{"getCustomMcpServerDetails":{"serverDetails":{"serverDisplayName":"Gem Probe MCP","operations":[{"name":"read_workspace_file"}]}}}}}}`)
			case customMCPCreateQuerySig:
				_, _ = io.WriteString(w, `{"data":{"createCustomMcpServer":{"customMcpServer":{"serverId":"`+deleteAppID+`","url":"`+probeEndpoint+`","displayName":"LocalProbeMCP","state":{"state":"ENABLED"}}}}}`)
			default:
				t.Errorf("unexpected graphql querySignature=%q", qSig)
				w.WriteHeader(stdhttp.StatusBadRequest)
			}
			return
		}
		form, err := url.ParseQuery(string(bodyBytes))
		if err != nil {
			t.Errorf("parse form: %v", err)
		}
		var ext525 []any
		if raw := r.Header.Get("x-goog-ext-525001261-jspb"); raw != "" {
			if err := json.Unmarshal([]byte(raw), &ext525); err != nil {
				t.Errorf("decode ext525: %v", err)
			}
		}
		rpcID := r.URL.Query().Get("rpcids")
		mu.Lock()
		captured = append(captured, capturedCall{
			kind:       "batch",
			rpcID:      rpcID,
			sourcePath: r.URL.Query().Get("source-path"),
			hl:         r.URL.Query().Get("hl"),
			ext730:     r.Header.Get("x-goog-ext-73010989-jspb"),
			ext525:     ext525,
			fReq:       form.Get("f.req"),
		})
		permResp := getPermPayload
		updated := permUpdated
		if rpcID == customMCPPermissionRPC {
			permUpdated = true
		}
		mu.Unlock()

		var respPayload string
		switch rpcID {
		case customMCPEligibleRPC:
			respPayload = `[true]`
		case customMCPListRPC:
			respPayload = `[[["` + deleteAppID + `","` + probeEndpoint + `","LocalProbeMCP",null,null,null,[1,0],[1796801993,761020547],null,null,"",null,"` + probeEndpoint + `"]]]`
		case customMCPGetRPC:
			if updated {
				respPayload = strings.ReplaceAll(permResp, "],2]]]", "],1]]]")
			} else {
				respPayload = permResp
			}
		case customMCPPermissionRPC:
			respPayload = `[]`
		case customMCPDeleteRPC:
			respPayload = `[]`
		default:
			t.Errorf("unexpected rpcids=%q", rpcID)
			w.WriteHeader(stdhttp.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, wrbResponse(rpcID, respPayload))
	}))
	defer srv.Close()

	client, err := NewClient(AccountSource{ID: "custom-mcp-rpc", DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	client.httpClient = &batchHTTPTestAdapter{HttpClient: client.httpClient, server: srv}
	// 官网 /customize/connectors 抓包中交互请求 ext525[14]=1
	client.bootstrap = &Bootstrap{
		SNlM0e:   "AT",
		BL:       "boq_gemini-web-uiserver_20261209.00_p0",
		FSID:     "1",
		Language: "en",
		Catalog: ModelCatalog{
			models:       []Model{{ID: "gemini-default", Mode: 1, Default: true}},
			lookup:       map[string]int{"gemini-default": 0},
			defaultIndex: 0,
		},
	}

	ctx := context.Background()
	if ok, err := client.CheckCustomMCPEligible(ctx); err != nil || !ok {
		t.Fatalf("CheckCustomMCPEligible = (%v, %v)", ok, err)
	}
	if oauth, err := client.ProbeCustomMCP(ctx, probeEndpoint); err != nil || oauth {
		t.Fatalf("ProbeCustomMCP = (%v, %v)", oauth, err)
	}
	if title, tools, err := client.DiscoverCustomMCPTools(ctx, probeEndpoint); err != nil || title != "Gem Probe MCP" || len(tools) != 1 {
		t.Fatalf("DiscoverCustomMCPTools = (%q, %#v, %v)", title, tools, err)
	}
	if app, err := client.RegisterCustomApp(ctx, probeEndpoint, "LocalProbeMCP"); err != nil || app.ID != deleteAppID {
		t.Fatalf("RegisterCustomApp = (%#v, %v)", app, err)
	}
	if apps, err := client.ListCustomApps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("ListCustomApps = (%#v, %v)", apps, err)
	}
	if apps, err := client.RefreshCustomApps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("RefreshCustomApps = (%#v, %v)", apps, err)
	}
	if err := client.DeleteCustomApp(ctx, deleteAppID); err != nil {
		t.Fatalf("DeleteCustomApp: %v", err)
	}

	// 取自 20261209 官网现场 02354.request.bin / PXXNzd，并验证 QOyZyd 回写携带 operation_schema_hash
	mu.Lock()
	getPermPayload = `["` + getAppID + `","` + probeEndpoint + `","LocalProbeMCP",null,null,null,[1,0],null,null,null,"",null,"` + probeEndpoint + `",[[[["custom_mcp__` + getAppID + `","write_file"],null,null,null,null,null,null,null,null,[["operation_schema_hash","deadbeef"]]],null,null,null,["custom_mcp__` + getAppID + `","","","Write File",3],2]]]`
	permUpdated = false
	mu.Unlock()
	perms, err := client.GetCustomAppToolPermissions(ctx, getAppID)
	if err != nil || len(perms) != 1 || perms[0].ToolName != "write_file" || perms[0].Category != 3 || perms[0].State != 2 {
		t.Fatalf("GetCustomAppToolPermissions = (%#v, %v)", perms, err)
	}
	if _, err := client.SetCustomMCPToolPermissions(ctx, getAppID, []string{"write_file"}, ToolPermissionAlwaysAllow); err != nil {
		t.Fatalf("SetCustomMCPToolPermissions with hash: %v", err)
	}

	// 无预设权限 ID 时的 QOyZyd 回写载荷（写入前详情为空，写入后返回两项 state=1）
	mu.Lock()
	getPermPayload = `["` + getAppID + `","` + probeEndpoint + `","LocalProbeMCP",null,null,null,[1,0],null,null,null,"",null,"` + probeEndpoint + `",[[[["custom_mcp__` + getAppID + `","write_file"]],null,null,null,["custom_mcp__` + getAppID + `","","","Write File",3],1],[[["custom_mcp__` + getAppID + `","edit_file"]],null,null,null,["custom_mcp__` + getAppID + `","","","Edit File",3],1]]]`
	permUpdated = false
	mu.Unlock()
	if _, err := client.SetCustomMCPToolPermissions(ctx, getAppID, []string{"write_file", "edit_file"}, ToolPermissionAlwaysAllow); err != nil {
		t.Fatalf("SetCustomMCPToolPermissions without hash: %v", err)
	}

	// 以下 batchexecute 期望载荷与头槽位均对照官网抓取现场
	want := []struct {
		kind     string
		rpcID    string
		ext730   string
		slot14   any
		fReq     string
		querySig string
		vars     string
	}{
		{kind: "batch", rpcID: "YR47f", ext730: "[]", slot14: nil, fReq: `[[["YR47f","[]",null,"generic"]]]`},
		{kind: "graphql_post", querySig: customMCPAuthQuerySig, vars: `{"request":{"url":"` + probeEndpoint + `"}}`},
		{kind: "graphql_get", querySig: customMCPDetailsQuerySig, vars: `{"request":{"url":"` + probeEndpoint + `"}}`},
		{kind: "graphql_post", querySig: customMCPCreateQuerySig, vars: `{"request":{"customMcpServer":{"displayName":"LocalProbeMCP","url":"` + probeEndpoint + `"}}}`},
		{kind: "batch", rpcID: "SFvMZb", ext730: "[]", slot14: nil, fReq: `[[["SFvMZb","[100,null,0,0]",null,"generic"]]]`},
		{kind: "batch", rpcID: "SFvMZb", ext730: "[0]", slot14: float64(1), fReq: `[[["SFvMZb","[100,null,0,0]",null,"generic"]]]`},
		{kind: "batch", rpcID: "CXdTEd", ext730: "[0]", slot14: float64(1), fReq: `[[["CXdTEd","[\"` + deleteAppID + `\"]",null,"generic"]]]`},
		{kind: "batch", rpcID: "PXXNzd", ext730: "[0]", slot14: float64(1), fReq: `[[["PXXNzd","[\"` + getAppID + `\",1,1]",null,"generic"]]]`},
		{kind: "batch", rpcID: "PXXNzd", ext730: "[0]", slot14: float64(1), fReq: `[[["PXXNzd","[\"` + getAppID + `\",1,1]",null,"generic"]]]`},
		{kind: "batch", rpcID: "QOyZyd", ext730: "[0]", slot14: float64(1), fReq: `[[["QOyZyd","[[[null,[[\"custom_mcp__` + getAppID + `\",\"write_file\"],null,null,null,null,null,null,null,null,[[\"operation_schema_hash\",\"deadbeef\"]]],1]]]",null,"generic"]]]`},
		{kind: "batch", rpcID: "PXXNzd", ext730: "[0]", slot14: float64(1), fReq: `[[["PXXNzd","[\"` + getAppID + `\",1,1]",null,"generic"]]]`},
		{kind: "batch", rpcID: "PXXNzd", ext730: "[0]", slot14: float64(1), fReq: `[[["PXXNzd","[\"` + getAppID + `\",1,1]",null,"generic"]]]`},
		{kind: "batch", rpcID: "QOyZyd", ext730: "[0]", slot14: float64(1), fReq: `[[["QOyZyd","[[[null,[[\"custom_mcp__` + getAppID + `\",\"write_file\"]],1],[null,[[\"custom_mcp__` + getAppID + `\",\"edit_file\"]],1]]]",null,"generic"]]]`},
		{kind: "batch", rpcID: "PXXNzd", ext730: "[0]", slot14: float64(1), fReq: `[[["PXXNzd","[\"` + getAppID + `\",1,1]",null,"generic"]]]`},
	}

	mu.Lock()
	got := append([]capturedCall(nil), captured...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("captured %d calls, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.kind != w.kind {
			t.Fatalf("[%d] kind = %q, want %q", i, g.kind, w.kind)
		}
		if w.kind != "batch" {
			if g.querySig != w.querySig || g.vars != w.vars {
				t.Fatalf("[%d] graphql mismatch: got sig=%q vars=%s, want sig=%q vars=%s", i, g.querySig, g.vars, w.querySig, w.vars)
			}
			continue
		}
		if g.rpcID != w.rpcID || g.sourcePath != "/customize/connectors" || g.hl != "en" {
			t.Fatalf("[%d] meta mismatch: got rpc=%q sp=%q hl=%q, want %q /customize/connectors en", i, g.rpcID, g.sourcePath, g.hl, w.rpcID)
		}
		if g.ext730 != w.ext730 {
			t.Fatalf("[%d] %s ext730 = %q, want %q", i, w.rpcID, g.ext730, w.ext730)
		}
		if len(g.ext525) <= 14 || g.ext525[14] != w.slot14 {
			var gotSlot any
			if len(g.ext525) > 14 {
				gotSlot = g.ext525[14]
			}
			t.Fatalf("[%d] %s ext525[14] = %#v, want %#v", i, w.rpcID, gotSlot, w.slot14)
		}
		if strings.TrimSpace(g.fReq) != w.fReq {
			t.Fatalf("[%d] %s f.req = %s, want %s", i, w.rpcID, g.fReq, w.fReq)
		}
	}
}

func TestCustomMCPParsersAndDerivedCatalog(t *testing.T) {
	if !parseCustomMCPEligible([]any{true}) {
		t.Fatal("YR47f [true] 应解析为具备权限")
	}
	if parseCustomMCPEligible([]any{false}) {
		t.Fatal("YR47f [false] 不应解析为具备权限")
	}
	if parseCustomMCPAuthRequired(map[string]any{"initiateCustomMcpAuth": map[string]any{"authRequired": false}}) {
		t.Fatal("initiateCustomMcpAuth authRequired=false 应为无认证")
	}
	if !parseCustomMCPAuthRequired(map[string]any{"initiateCustomMcpAuth": map[string]any{"authRequired": true}}) {
		t.Fatal("initiateCustomMcpAuth authRequired=true 应识别为 OAuth")
	}

	var listPayload []any
	if err := json.Unmarshal([]byte(`[[["79d30f80","https://a.pinggy-free.link/sec","GeminiLocal",null,null,null,[1,0],[1796800000,0],null,null,"",null,"https://a.pinggy-free.link/sec"]]]`), &listPayload); err != nil {
		t.Fatal(err)
	}
	apps := parseCustomMCPList(listPayload)
	if len(apps) != 1 || apps[0].ID != "79d30f80" || apps[0].State != 1 || apps[0].SubState != 0 || apps[0].OAuth {
		t.Fatalf("SFvMZb 解析异常: %#v", apps)
	}

	title, tools := parseCustomMCPGraphQLDetails(map[string]any{
		"viewer": map[string]any{
			"rpcs": map[string]any{
				"getCustomMcpServerDetails": map[string]any{
					"serverDetails": map[string]any{
						"serverDisplayName": "Local Workspace",
						"operations": []any{
							map[string]any{"name": "read_file"},
							map[string]any{"name": "write_file"},
						},
					},
				},
			},
		},
	})
	if title != "Local Workspace" || len(tools) != 2 || tools[0].Name != "read_file" || tools[1].Name != "write_file" {
		t.Fatalf("getCustomMcpServerDetails 解析异常: title=%q tools=%#v", title, tools)
	}
	created, ok := parseCustomMCPGraphQLCreated(map[string]any{
		"createCustomMcpServer": map[string]any{
			"customMcpServer": map[string]any{
				"serverId":    "79d30f80",
				"url":         "https://a.pinggy-free.link/sec",
				"displayName": "GeminiLocal",
				"state":       map[string]any{"state": "ENABLED"},
			},
		},
	})
	if !ok || created.ID != "79d30f80" || created.State != 1 || created.OAuth {
		t.Fatalf("createCustomMcpServer 解析异常: %#v ok=%v", created, ok)
	}

	catalog := ModelCatalog{
		models: []Model{
			{ID: "gemini-4-hydrogen", DisplayName: "4 Hydrogen", ServedNames: []string{"4 Hydrogen"}, Hash: "h1", Variant: "h1", Mode: 4, Default: true, Position: "chat/4/h1"},
			{ID: "gemini-4-hydrogen-task", DisplayName: "4 Hydrogen Task", ServedNames: []string{"4 Hydrogen"}, Hash: "h1", Variant: "h1", Mode: 4, Feature: FeatureTask, Position: "task/4/h1"},
			{ID: ImageModelID, DisplayName: "Nano Banana 2", Hash: "h1", Mode: 4, Feature: FeatureImage, Position: "tool/14"},
			{ID: "gem-abc", DisplayName: "My Gem", Hash: "h1", Mode: 4, Gem: "abc"},
		},
		lookup:       map[string]int{"gemini-4-hydrogen": 0, "4 hydrogen": 0, "h1": 0, "gemini-4-hydrogen-task": 1, ImageModelID: 2, "gem-abc": 3},
		defaultIndex: 0,
	}
	withApp := catalog.withCustomApp(CustomApp{ID: "79d30f80", Name: "GeminiLocal"})
	if _, err := withApp.Resolve("gemini-4-hydrogen-local"); err == nil {
		t.Fatal("普通对话模型不应派生 -local 模型")
	}
	localTask, err := withApp.Resolve("gemini-4-hydrogen-task-local")
	if err != nil || localTask.CustomAppID != "79d30f80" || localTask.Feature != FeatureTask {
		t.Fatalf("解析 -task-local 失败: model=%#v err=%v", localTask, err)
	}
	if _, err := withApp.Resolve(ImageModelID + "-local"); err == nil {
		t.Fatal("生图工具不应派生 -local 模型")
	}
	if _, err := withApp.Resolve("gem-abc-local"); err == nil {
		t.Fatal("Gem 不应派生 -local 模型")
	}
	if !localTask.ServedBy(EventMetadataData{ModelName: "4 Hydrogen High"}) {
		t.Fatal("-task-local 变体模型应通过 ServedBy 核对")
	}

	cleared := withApp.withCustomApp(CustomApp{})
	if _, err := cleared.Resolve("gemini-4-hydrogen-task-local"); err == nil {
		t.Fatal("清除自定义应用后不应再解析 -task-local 模型")
	}
	if _, err := cleared.Resolve("gemini-4-hydrogen"); err != nil {
		t.Fatalf("清除自定义应用后普通模型应不受影响: %v", err)
	}
}

func TestCustomMCPConfirmCardAndProgress(t *testing.T) {
	// 取自 20261209 官网现场 hNvQHb 确认卡结构
	var candidate []any
	raw := `["rc_1",["action"],null,null,null,null,null,null,[2],null,null,null,[null,null,null,null,null,null,null,[],null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[["http://googleusercontent.com/action_card_content/abc"],{"154":[null,"LocalProbeMCP","Let Gemini use **Write Workspace File**?"]}]]]]`
	if err := json.Unmarshal([]byte(raw), &candidate); err != nil {
		t.Fatal(err)
	}
	if err := parseCustomMCPConfirmCard(candidate); err == nil || err.HTTPStatus != 409 {
		t.Fatalf("期望识别出 409 确认卡错误，得到: %#v", err)
	}

	decoder := NewFrameDecoder()
	var tools []string
	var payload []any
	pRaw := `[null,null,null,null,null,null,[null,null,null,null,null,null,null,null,null,null,null,null,[[null,null,null,null,null,null,null,[[null,"read_file"]]]]],null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[["custom_mcp__app1","write_file"]]]`
	if err := json.Unmarshal([]byte(pRaw), &payload); err != nil {
		t.Fatal(err)
	}
	if err := decoder.decodeCustomMCPProgress(payload, func(e Event) error {
		if e.Kind == EventMCPTool {
			tools = append(tools, e.Delta)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0] != "write_file" || tools[1] != "read_file" {
		t.Fatalf("decodeCustomMCPProgress = %#v, want [write_file read_file]", tools)
	}

	// 经过真实 FrameDecoder + modelGuard：确认卡必须在思考与正文之前发出 409，且不因缺少模型信息变成 502
	fullRaw := `[null,null,null,null,[` + raw + `]]`
	var fullPayload []any
	if err := json.Unmarshal([]byte(fullRaw), &fullPayload); err != nil {
		t.Fatal(err)
	}
	var gotEvents []Event
	guard := newModelGuard(Model{ID: "gemini-helium-local"}, func(e Event) error {
		gotEvents = append(gotEvents, e)
		return nil
	})
	d2 := NewFrameDecoder()
	if err := d2.decodePayload(fullPayload, NewConversationState(), guard.Emit); err != nil {
		t.Fatal(err)
	}
	if len(gotEvents) != 1 || gotEvents[0].Kind != EventError {
		t.Fatalf("expected only EventError before any text/thought, got %#v", gotEvents)
	}
	var protoErr *ProtocolError
	if !errors.As(gotEvents[0].Err, &protoErr) || protoErr.HTTPStatus != 409 {
		t.Fatalf("expected HTTP 409 confirm card error, got %#v", gotEvents[0].Err)
	}
}

func TestSetCustomMCPToolPermissionsVerifiesReadback(t *testing.T) {
	var mu sync.Mutex
	getCall := 0
	var beforePayload, afterPayload string
	var failAfter bool

	wrb := func(rpcID, payload string) string {
		frame, _ := json.Marshal([]any{[]any{"wrb.fr", rpcID, payload, nil, nil, nil, "generic"}})
		return ")]}'\n\n" + string(frame) + "\n"
	}
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		rpcID := r.URL.Query().Get("rpcids")
		switch rpcID {
		case customMCPGetRPC:
			mu.Lock()
			getCall++
			n := getCall
			b, a, fail := beforePayload, afterPayload, failAfter
			mu.Unlock()
			if n == 1 {
				_, _ = io.WriteString(w, wrb(rpcID, b))
				return
			}
			if fail {
				w.WriteHeader(stdhttp.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, wrb(rpcID, a))
		case customMCPPermissionRPC:
			_, _ = io.WriteString(w, wrb(rpcID, `[]`))
		default:
			w.WriteHeader(stdhttp.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client, err := NewClient(AccountSource{ID: "perm-verify", DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	client.httpClient = &batchHTTPTestAdapter{HttpClient: client.httpClient, server: srv}
	client.bootstrap = &Bootstrap{
		SNlM0e: "AT", BL: "boq_gemini-web-uiserver_20261218.13_p0", FSID: "1", Language: "en",
		Catalog: ModelCatalog{models: []Model{{ID: "gemini-default", Mode: 1, Default: true}}, lookup: map[string]int{"gemini-default": 0}},
	}
	ctx := context.Background()

	// 1. NoAlways 工具不可跳过装作成功
	mu.Lock()
	getCall, failAfter = 0, false
	beforePayload = `["app-1","","",null,null,null,[1,0],null,null,null,"",null,"",[[[["custom_mcp__app-1","read_file"]],null,null,null,["custom_mcp__app-1","","","Read",1],2,false],[[["custom_mcp__app-1","run_command"]],null,null,null,["custom_mcp__app-1","","","Run",3],2,true]]]`
	afterPayload = `["app-1","","",null,null,null,[1,0],null,null,null,"",null,"",[[[["custom_mcp__app-1","read_file"]],null,null,null,["custom_mcp__app-1","","","Read",1],1,false],[[["custom_mcp__app-1","run_command"]],null,null,null,["custom_mcp__app-1","","","Run",3],2,true]]]`
	mu.Unlock()
	if _, err := client.SetCustomMCPToolPermissions(ctx, "app-1", []string{"read_file", "run_command"}, ToolPermissionAlwaysAllow); err == nil || !strings.Contains(err.Error(), "run_command") || !strings.Contains(err.Error(), "官网禁止设为始终允许") {
		t.Fatalf("expected NoAlways error naming run_command, got %v", err)
	}

	// 2. 写入后复读详情失败必须报错
	mu.Lock()
	getCall, failAfter = 0, true
	beforePayload = `["app-1","","",null,null,null,[1,0],null,null,null,"",null,"",[[[["custom_mcp__app-1","read_file"]],null,null,null,["custom_mcp__app-1","","","Read",1],2,false]]]`
	mu.Unlock()
	if _, err := client.SetCustomMCPToolPermissions(ctx, "app-1", []string{"read_file"}, ToolPermissionAlwaysAllow); err == nil || !strings.Contains(err.Error(), "写入后读取工具权限详情失败") {
		t.Fatalf("expected post-write readback error, got %v", err)
	}

	// 3. 回读仍为状态 2（未生效）必须点名工具与状态
	mu.Lock()
	getCall, failAfter = 0, false
	afterPayload = `["app-1","","",null,null,null,[1,0],null,null,null,"",null,"",[[[["custom_mcp__app-1","read_file"]],null,null,null,["custom_mcp__app-1","","","Read",1],2,false]]]`
	mu.Unlock()
	if _, err := client.SetCustomMCPToolPermissions(ctx, "app-1", []string{"read_file"}, ToolPermissionAlwaysAllow); err == nil || !strings.Contains(err.Error(), "read_file") || !strings.Contains(err.Error(), "实际状态=2") {
		t.Fatalf("expected state mismatch error, got %v", err)
	}

	// 4. 全部工具都是 NoAlways 时应直接返回禁用原因，不被后续复读失败掩盖
	mu.Lock()
	getCall, failAfter = 0, true
	beforePayload = `["app-1","","",null,null,null,[1,0],null,null,null,"",null,"",[[[["custom_mcp__app-1","run_command"]],null,null,null,["custom_mcp__app-1","","","Run",3],2,true]]]`
	mu.Unlock()
	if _, err := client.SetCustomMCPToolPermissions(ctx, "app-1", []string{"run_command"}, ToolPermissionAlwaysAllow); err == nil || !strings.Contains(err.Error(), "run_command") || !strings.Contains(err.Error(), "官网禁止设为始终允许") {
		t.Fatalf("expected NoAlways error even if second read fails, got %v", err)
	}
}
