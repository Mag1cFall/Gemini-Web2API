package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
)

func callLocalMCPReadFile(t *testing.T, handler http.Handler, path, file string) (string, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "read_file",
			"arguments": map[string]any{"path": file},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s status = %d, body = %s", path, rec.Code, rec.Body.String())
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v, body = %s", err, rec.Body.String())
	}
	if resp.Error != nil {
		t.Fatalf("unexpected jsonrpc error: %+v", resp.Error)
	}
	if len(resp.Result.Content) == 0 {
		return "", resp.Result.IsError
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestLocalMCPApplyPreservesInFlightRequestAndRoute(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "hello.txt"), []byte("FROM-DIR1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "hello.txt"), []byte("FROM-DIR2"), 0o644); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	pool := balancer.NewAccountPool(time.Second, time.Minute)
	ctrl := newLocalMCPControllerWith(context.Background(), pool, statePath, func(context.Context, string, string, func(string)) (*localmcp.Tunnel, error) {
		return nil, nil
	})
	defer ctrl.Shutdown(context.Background())

	cfg1 := config.Config{
		LocalMCPEnabled:      true,
		LocalMCPDir:          dir1,
		LocalMCPMode:         localmcp.ModeReadOnly,
		LocalMCPAllowCommand: false,
		LocalMCPPublicURL:    "https://example.invalid",
		LocalMCPListenAddr:   "127.0.0.1:0",
	}
	ctrl.Apply(cfg1)

	ctrl.mu.Lock()
	srv1 := ctrl.srv
	ctrl.mu.Unlock()
	if srv1 == nil {
		t.Fatal("expected initial server to be created")
	}
	srv1.SetAccountRoute("tok-1", "acc-1")
	routePath := "/" + srv1.Secret() + "/tok-1"

	reqID := ctrl.BeginRequest("acc-1")
	if reqID == "" {
		t.Fatal("expected non-empty request id")
	}

	h1 := ctrl.handler.Load()
	if h1 == nil || *h1 == nil {
		t.Fatal("expected handler after Apply")
	}
	text, isErr := callLocalMCPReadFile(t, *h1, routePath, "hello.txt")
	if isErr || text != "FROM-DIR1" {
		t.Fatalf("first read_file = (%q, %v), want (FROM-DIR1, false)", text, isErr)
	}

	// 在途请求尚未结束时连续两次 Apply：改目录、改权限档、改命令开关
	cfg2 := cfg1
	cfg2.LocalMCPDir = dir2
	cfg2.LocalMCPMode = localmcp.ModeConfirm
	ctrl.Apply(cfg2)

	cfg3 := cfg2
	cfg3.LocalMCPMode = localmcp.ModeAuto
	cfg3.LocalMCPAllowCommand = true
	ctrl.Apply(cfg3)

	if !ctrl.HasToolCalled(reqID) {
		t.Errorf("HasToolCalled(%q) = false after two Apply calls, want true", reqID)
	}
	calls := ctrl.TakeRequestCalls(reqID)
	if len(calls) != 1 || calls[0].Name != "read_file" || calls[0].Output != "FROM-DIR1" {
		t.Errorf("TakeRequestCalls(%q) = %+v, want 1 read_file call with FROM-DIR1", reqID, calls)
	}
	if statusCalls := ctrl.Status().Calls; len(statusCalls) != 1 || statusCalls[0].Tool != "read_file" {
		t.Errorf("Status().Calls = %+v after two Apply calls, want 1 read_file record", statusCalls)
	}

	// 旧路由在两次重建后仍应可用，并读取新目录
	h3 := ctrl.handler.Load()
	if h3 == nil || *h3 == nil {
		t.Fatal("expected handler after third Apply")
	}
	text2, isErr2 := callLocalMCPReadFile(t, *h3, routePath, "hello.txt")
	if isErr2 || text2 != "FROM-DIR2" {
		t.Fatalf("post-Apply read_file on old route = (%q, %v), want (FROM-DIR2, false)", text2, isErr2)
	}
}

func TestLocalMCPFinishRequestAndDisablePreservesTracker(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("PERSISTED"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := localmcp.NewTracker()
	tracker.SetAccountRoute("tok-2", "acc-2")
	srv1 := localmcp.New(localmcp.Config{Dir: dir, Mode: localmcp.ModeReadOnly, Tracker: tracker})
	reqID := srv1.BeginRequest("acc-2")
	text, isErr := callLocalMCPReadFile(t, srv1.Handler(), "/"+srv1.Secret()+"/tok-2", "note.txt")
	if isErr || text != "PERSISTED" {
		t.Fatalf("read_file = (%q, %v), want (PERSISTED, false)", text, isErr)
	}
	if err := srv1.Close(); err != nil {
		t.Fatal(err)
	}
	calls, called := srv1.FinishRequest(reqID)
	if !called || len(calls) != 1 || calls[0].Output != "PERSISTED" {
		t.Fatalf("FinishRequest after Close = (%+v, %v), want 1 call and called=true", calls, called)
	}
	if calls2, called2 := tracker.FinishRequest(reqID); called2 || len(calls2) != 0 {
		t.Fatalf("second FinishRequest = (%+v, %v), want (nil, false)", calls2, called2)
	}

	pool := balancer.NewAccountPool(time.Second, time.Minute)
	ctrl := newLocalMCPControllerWith(context.Background(), pool, filepath.Join(t.TempDir(), "state.json"), func(context.Context, string, string, func(string)) (*localmcp.Tunnel, error) {
		return nil, nil
	})
	defer ctrl.Shutdown(context.Background())
	ctrl.Apply(config.Config{
		LocalMCPEnabled:    true,
		LocalMCPDir:        dir,
		LocalMCPMode:       localmcp.ModeReadOnly,
		LocalMCPPublicURL:  "https://example.invalid",
		LocalMCPListenAddr: "127.0.0.1:0",
	})
	ctrl.mu.Lock()
	ctrlSrv := ctrl.srv
	ctrl.mu.Unlock()
	ctrlSrv.SetAccountRoute("tok-3", "acc-3")
	reqID3 := ctrl.BeginRequest("acc-3")
	callLocalMCPReadFile(t, *ctrl.handler.Load(), "/"+ctrlSrv.Secret()+"/tok-3", "note.txt")
	// 关闭本机工具后，在途请求仍应能读到已执行标记与调用记录
	ctrl.Apply(config.Config{LocalMCPEnabled: false})
	if !ctrl.HasToolCalled(reqID3) {
		t.Fatalf("HasToolCalled(%q) = false after disable, want true", reqID3)
	}
	calls3, called3 := ctrl.FinishRequest(reqID3)
	if !called3 || len(calls3) != 1 || calls3[0].Output != "PERSISTED" {
		t.Fatalf("FinishRequest(%q) after disable = (%+v, %v), want 1 call and called=true", reqID3, calls3, called3)
	}
}
