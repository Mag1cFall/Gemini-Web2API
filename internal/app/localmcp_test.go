package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

func TestLocalMCPApplyPreservesTunnelOnServerRebuild(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	pool := balancer.NewAccountPool(time.Minute, time.Minute)

	var opens atomic.Int32
	var tunnelCanceled atomic.Bool
	fakeOpen := func(ctx context.Context, localAddr, proxy string, onURL func(string)) (*localmcp.Tunnel, error) {
		opens.Add(1)
		go func() {
			<-ctx.Done()
			tunnelCanceled.Store(true)
		}()
		if onURL != nil {
			onURL("https://stable.run.pinggy-free.link")
		}
		return &localmcp.Tunnel{}, nil
	}

	ctrl := newLocalMCPControllerWith(context.Background(), pool, stateFile, fakeOpen)
	defer ctrl.Shutdown(context.Background())

	cfg := config.Config{
		LocalMCPEnabled: true,
		LocalMCPDir:     dir1,
		LocalMCPMode:    localmcp.ModeConfirm,
	}
	ctrl.Apply(cfg)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && ctrl.Status().TunnelURL == "" {
		time.Sleep(10 * time.Millisecond)
	}
	if opens.Load() != 1 || ctrl.Status().TunnelURL != "https://stable.run.pinggy-free.link" {
		t.Fatalf("first Apply failed: opens=%d status=%+v", opens.Load(), ctrl.Status())
	}

	// 修改权限档、工作目录与命令开关，不应取消仍在使用的内置隧道
	cfg.LocalMCPDir = dir2
	cfg.LocalMCPMode = localmcp.ModeReadOnly
	cfg.LocalMCPAllowCommand = true
	ctrl.Apply(cfg)
	time.Sleep(50 * time.Millisecond)

	if tunnelCanceled.Load() {
		t.Fatal("修改本机服务配置不应取消仍在使用的内置隧道")
	}
	if opens.Load() != 1 {
		t.Fatalf("不应重新建隧道，opens=%d", opens.Load())
	}
	st := ctrl.Status()
	if st.TunnelURL != "https://stable.run.pinggy-free.link" || st.Dir != dir2 || st.Mode != localmcp.ModeReadOnly {
		t.Fatalf("status after rebuild = %+v", st)
	}
}

func TestLocalMCPCustomPublicURLHasStableLocalTarget(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	dir := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	var opens atomic.Int32
	ctrl := newLocalMCPControllerWith(context.Background(), pool, stateFile, func(ctx context.Context, localAddr, proxy string, onURL func(string)) (*localmcp.Tunnel, error) {
		opens.Add(1)
		return nil, nil
	})
	defer ctrl.Shutdown(context.Background())

	cfg := config.Config{
		LocalMCPEnabled:    true,
		LocalMCPDir:        dir,
		LocalMCPMode:       localmcp.ModeReadOnly,
		LocalMCPPublicURL:  "https://mcp.example.com",
		LocalMCPListenAddr: addr,
	}
	ctrl.Apply(cfg)
	st := ctrl.Status()
	if opens.Load() != 0 {
		t.Fatalf("自定义公网入口不应启动内置隧道: opens=%d", opens.Load())
	}
	if st.TunnelMode != "custom" || st.TunnelURL != "https://mcp.example.com" || st.LocalTarget != "http://"+addr {
		t.Fatalf("custom status = %+v", st)
	}
	resp, err := stdhttp.Get(st.LocalTarget + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("GET local target: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != stdhttp.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

type appHTTPServerProxy struct {
	tls_client.HttpClient
	server *httptest.Server
}

func (p *appHTTPServerProxy) Do(req *http.Request) (*http.Response, error) {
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

func attachAppTestUpstream(t *testing.T, cli *gemini.Client, srv *httptest.Server) {
	t.Helper()
	field := reflect.ValueOf(cli).Elem().FieldByName("httpClient")
	slot := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	orig := slot.Interface().(tls_client.HttpClient)
	slot.Set(reflect.ValueOf(&appHTTPServerProxy{HttpClient: orig, server: srv}))
}

func TestLocalMCPPersistedOwnedApps(t *testing.T) {
	type rpcCall struct {
		rpcID string
		fReq  string
	}
	type remoteApp struct {
		id   string
		url  string
		name string
	}
	var mu sync.Mutex
	var seq int
	apps := make(map[string]remoteApp)
	permsByApp := make(map[string]map[string]int)
	var calls []rpcCall
	resetCalls := func() {
		mu.Lock()
		calls = nil
		mu.Unlock()
	}
	snapshotCalls := func() []rpcCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]rpcCall(nil), calls...)
	}

	wrb := func(rpcID, payload string) string {
		frame, _ := json.Marshal([]any{[]any{"wrb.fr", rpcID, payload, nil, nil, nil, "generic"}})
		return ")]}'\n\n" + string(frame) + "\n"
	}
	upstream := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.URL.Path == "/app" {
			_, _ = io.WriteString(w, `<script src="https://gemini.gstatic.com/_/mss/boq-gemini-web-uiserver/_/js/k=boq-gemini-web-uiserver.BardChatUi.en.x.2018.O/am=x"></script>`+
				`window.WIZ_global_data = {"SNlM0e":"AT","cfb2h":"boq_gemini-web-uiserver_20261208.07_p0","FdrFJe":"1","TuX5cc":"en","h1eoVe":"https://push.clients6.google.com/upload/","qKIAYe":"feeds/test","Ylro7b":"pctx","d2zJAe":"AIzaSyTestKey","PI9WOb":"CAMS_SERVER"};`)
			return
		}
		if strings.Contains(r.URL.Path, "/graphql/") {
			body, _ := io.ReadAll(r.Body)
			var qSig string
			var vars map[string]any
			if r.Method == stdhttp.MethodPost {
				var gReq struct {
					QuerySignature string         `json:"querySignature"`
					Variables      map[string]any `json:"variables"`
				}
				_ = json.Unmarshal(body, &gReq)
				qSig, vars = gReq.QuerySignature, gReq.Variables
			} else {
				qSig = r.URL.Query().Get("query_signature")
				_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
			}
			mu.Lock()
			switch qSig {
			case "2/dLpopBXcZufsjzht9BDN+Ds6n3LMI4cYUod/6xMm6j8=":
				calls = append(calls, rpcCall{rpcID: "initiateCustomMcpAuth"})
				mu.Unlock()
				_, _ = io.WriteString(w, `{"data":{"initiateCustomMcpAuth":{"authRequired":false}}}`)
			case "2/LcH7HIOmEAF0OA2/LBMuOCEHOzWfzD/gYIczuIWt0x0=":
				calls = append(calls, rpcCall{rpcID: "getCustomMcpServerDetails"})
				mu.Unlock()
				_, _ = io.WriteString(w, `{"data":{"viewer":{"rpcs":{"getCustomMcpServerDetails":{"serverDetails":{"serverDisplayName":"GeminiLocal","operations":[{"name":"read_file"}]}}}}}}`)
			case "2/bk2VQpongA6oVovsRFmUx7lJhr/WT6Ax6WiGNL2F7s4=":
				reqObj, _ := vars["request"].(map[string]any)
				srvObj, _ := reqObj["customMcpServer"].(map[string]any)
				ep, _ := srvObj["url"].(string)
				name, _ := srvObj["displayName"].(string)
				seq++
				id := "app-" + string(rune('0'+seq))
				apps[id] = remoteApp{id: id, url: ep, name: name}
				permsByApp[id] = map[string]int{}
				calls = append(calls, rpcCall{rpcID: "createCustomMcpServer", fReq: ep})
				mu.Unlock()
				enc, _ := json.Marshal(map[string]any{
					"data": map[string]any{
						"createCustomMcpServer": map[string]any{
							"customMcpServer": map[string]any{
								"serverId":    id,
								"url":         ep,
								"displayName": name,
								"state":       map[string]any{"state": "ENABLED"},
							},
						},
					},
				})
				_, _ = w.Write(enc)
			default:
				mu.Unlock()
				w.WriteHeader(stdhttp.StatusBadRequest)
			}
			return
		}
		if !strings.Contains(r.URL.Path, "/batchexecute") {
			w.WriteHeader(stdhttp.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		fReq := form.Get("f.req")
		rpcID := r.URL.Query().Get("rpcids")
		if rpcID == "otAQ7b" {
			row := make([]any, 18)
			row[0], row[4], row[11], row[17] = "cf41b0e0dd7d53e5", 2, "4 Hydrogen", 1
			cat := make([]any, 16)
			cat[0], cat[15] = 1, []any{row}
			enc, _ := json.Marshal(cat)
			_, _ = io.WriteString(w, wrb(rpcID, string(enc)))
			return
		}
		var outer [][][]any
		_ = json.Unmarshal([]byte(fReq), &outer)
		innerPayload, _ := outer[0][0][1].(string)
		mu.Lock()
		calls = append(calls, rpcCall{rpcID: rpcID, fReq: innerPayload})
		var resp string
		switch rpcID {
		case "YR47f":
			resp = `[true]`
		case "SFvMZb":
			rows := make([]any, 0, len(apps))
			for _, a := range apps {
				rows = append(rows, []any{a.id, a.url, a.name, nil, nil, nil, []any{1, 0}, []any{1796800000, 0}, nil, nil, "", nil, a.url})
			}
			enc, _ := json.Marshal([]any{rows})
			resp = string(enc)
		case "PXXNzd":
			var args []any
			_ = json.Unmarshal([]byte(innerPayload), &args)
			id, _ := args[0].(string)
			rows := make([]any, 0)
			for tool, st := range permsByApp[id] {
				rows = append(rows, []any{[]any{[]any{"custom_mcp__" + id, tool}}, nil, nil, nil, []any{"custom_mcp__" + id, "", "", tool, 1}, st})
			}
			enc, _ := json.Marshal([]any{id, nil, "GeminiLocal", nil, nil, nil, []any{1, 0}, nil, nil, nil, "", nil, "", rows})
			resp = string(enc)
		case "QOyZyd":
			var args [][][]any
			_ = json.Unmarshal([]byte(innerPayload), &args)
			if len(args) > 0 {
				for _, item := range args[0] {
					permID, _ := item[1].([]any)
					pair, _ := permID[0].([]any)
					extID, _ := pair[0].(string)
					tool, _ := pair[1].(string)
					appID := strings.TrimPrefix(extID, "custom_mcp__")
					stFloat, _ := item[2].(float64)
					if permsByApp[appID] == nil {
						permsByApp[appID] = map[string]int{}
					}
					permsByApp[appID][tool] = int(stFloat)
				}
			}
			resp = `[]`
		case "CXdTEd":
			var args []string
			_ = json.Unmarshal([]byte(innerPayload), &args)
			if len(args) > 0 {
				delete(apps, args[0])
				delete(permsByApp, args[0])
			}
			resp = `[]`
		default:
			resp = `[]`
		}
		mu.Unlock()
		_, _ = io.WriteString(w, wrb(rpcID, resp))
	}))
	defer upstream.Close()

	newPoolWithClient := func() *balancer.AccountPool {
		cli, err := gemini.NewClient(gemini.AccountSource{
			ID:               "acc-1",
			Cookies:          []gemini.Cookie{{Name: "__Secure-1PSID", Value: "v1", Domain: ".google.com", Path: "/", Secure: true}},
			DisableTelemetry: true,
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cli.CloseIdleConnections)
		attachAppTestUpstream(t, cli, upstream)
		if err := cli.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		pool.Add(cli, "acc-1")
		return pool
	}

	fakeOpen := func(ctx context.Context, localAddr, proxy string, onURL func(string)) (*localmcp.Tunnel, error) {
		if onURL != nil {
			onURL("https://stable.run.pinggy-free.link")
		}
		return &localmcp.Tunnel{}, nil
	}
	waitApp := func(ctrl *localMCPController, wantID string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			for _, acc := range ctrl.Status().Accounts {
				if acc.AccountID == "acc-1" && acc.Registered && acc.PermissionsOK && acc.AppID == wantID {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for acc-1 AppID=%q, status=%+v", wantID, ctrl.Status().Accounts)
	}
	readPersisted := func(path string) localMCPPersistedState {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read persisted state: %v", err)
		}
		var st localMCPPersistedState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("unmarshal persisted state: %v", err)
		}
		return st
	}

	dir := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	cfg := config.Config{
		LocalMCPEnabled: true,
		LocalMCPDir:     dir,
		LocalMCPMode:    localmcp.ModeReadOnly,
	}

	// 1. 首次启动 Apply：登记 app-1 并真实持久化到 stateFile
	ctrl1 := newLocalMCPControllerWith(context.Background(), newPoolWithClient(), stateFile, fakeOpen)
	ctrl1.Apply(cfg)
	waitApp(ctrl1, "app-1")
	persisted1 := readPersisted(stateFile)
	if persisted1.Secret == "" || persisted1.Apps["acc-1"].AppID != "app-1" {
		t.Fatalf("persisted state after first Apply = %+v", persisted1)
	}
	// 模拟进程重启（不调用 Shutdown，避免提前删除官网 app-1），仅释放本地监听与服务资源
	ctrl1.mu.Lock()
	if ctrl1.opCancel != nil {
		ctrl1.opCancel()
	}
	if ctrl1.tunnelCancel != nil {
		ctrl1.tunnelCancel()
	}
	if ctrl1.httpSrv != nil {
		_ = ctrl1.httpSrv.Close()
	}
	if ctrl1.srv != nil {
		_ = ctrl1.srv.Close()
	}
	ctrl1.mu.Unlock()

	// 2. 新建控制器读取持久化文件，相同配置再次 Apply 应复用 app-1 而非重新登记或删除
	resetCalls()
	ctrl2 := newLocalMCPControllerWith(context.Background(), newPoolWithClient(), stateFile, fakeOpen)
	defer ctrl2.Shutdown(context.Background())
	if ctrl2.serverSecret != persisted1.Secret || ctrl2.ownedApps["acc-1"].AppID != "app-1" {
		t.Fatalf("failed to reload persisted state: secret=%q apps=%+v", ctrl2.serverSecret, ctrl2.ownedApps)
	}
	ctrl2.Apply(cfg)
	waitApp(ctrl2, "app-1")
	for _, c := range snapshotCalls() {
		if c.rpcID == "createCustomMcpServer" || c.rpcID == "CXdTEd" {
			t.Fatalf("重启后同配置 Apply 应复用 app-1，不应调用 %s（payload=%s）", c.rpcID, c.fReq)
		}
	}

	// 3. 修改工具集合触发重新登记：应新建 app-2 并删除旧应用 app-1，更新持久化文件
	resetCalls()
	cfg2 := cfg
	cfg2.LocalMCPAllowCommand = true
	cfg2.LocalMCPMode = localmcp.ModeAuto
	ctrl2.Apply(cfg2)
	waitApp(ctrl2, "app-2")

	var registered, deletedOld bool
	for _, c := range snapshotCalls() {
		if c.rpcID == "createCustomMcpServer" {
			registered = true
		}
		if c.rpcID == "CXdTEd" && c.fReq == `["app-1"]` {
			deletedOld = true
		}
	}
	if !registered || !deletedOld {
		t.Fatalf("expected re-register + delete app-1, registered=%v deletedOld=%v calls=%+v", registered, deletedOld, snapshotCalls())
	}
	persisted2 := readPersisted(stateFile)
	if persisted2.Apps["acc-1"].AppID != "app-2" {
		t.Fatalf("persisted state after re-register = %+v, want app-2", persisted2)
	}
}

func TestLocalMCPAccountDetachCleansStateAndRoute(t *testing.T) {
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	ctrl := newLocalMCPControllerWith(context.Background(), pool, filepath.Join(t.TempDir(), "apps.json"), nil)
	srv := localmcp.New(localmcp.Config{Dir: t.TempDir(), Mode: localmcp.ModeReadOnly, Routes: map[string]string{"tok-a": "acc-a"}})
	defer srv.Close()
	ctrl.mu.Lock()
	ctrl.srv = srv
	ctrl.accounts["acc-a"] = admin.LocalMCPAccountStatus{AccountID: "acc-a", Eligible: true, Registered: true, PermissionsOK: true, AppID: "app-a"}
	ctrl.ownedApps["acc-a"] = localMCPOwnedApp{AppID: "app-a", Token: "tok-a", URL: "https://example.com/app-a"}
	ctrl.mu.Unlock()

	ctrl.OnAccountDetach("acc-a", nil)
	if len(ctrl.Status().Accounts) != 0 {
		t.Fatalf("expected acc-a removed from status, got %+v", ctrl.Status().Accounts)
	}
	if len(srv.RoutesSnapshot()) != 0 {
		t.Fatalf("expected tok-a route removed, got %+v", srv.RoutesSnapshot())
	}
}
