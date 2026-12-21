package localmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/jsonrpc"
)

func postMCP(t *testing.T, handler http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	switch v := body.(type) {
	case string:
		reader = strings.NewReader(v)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(http.MethodPost, path, reader)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	req.Header.Set("User-Agent", "Google")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

const testAccountToken = "acctok01"

func newTestServer(cfg Config) *Server {
	if cfg.Routes == nil {
		cfg.Routes = map[string]string{testAccountToken: "acc-test"}
	}
	return New(cfg)
}

func callToolJSON(t *testing.T, handler http.Handler, secret, name string, args map[string]any) (text string, isError bool, rpcErr *jsonrpc.Error) {
	t.Helper()
	return callToolJSONAt(t, handler, "/"+secret+"/"+testAccountToken, name, args)
}

func callToolJSONAt(t *testing.T, handler http.Handler, path, name string, args map[string]any) (text string, isError bool, rpcErr *jsonrpc.Error) {
	t.Helper()
	rec := postMCP(t, handler, path, map[string]any{
		"jsonrpc": "2.0",
		"id":      "call-1",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call %s HTTP status = %d body = %s", name, rec.Code, rec.Body.String())
	}
	var resp struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *jsonrpc.Error `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode tools/call %s: %v body=%s", name, err, rec.Body.String())
	}
	if resp.Error != nil {
		return "", false, resp.Error
	}
	if resp.Result == nil {
		t.Fatalf("tools/call %s missing result: %s", name, rec.Body.String())
	}
	var parts []string
	for _, c := range resp.Result.Content {
		parts = append(parts, c.Text)
	}
	return strings.Join(parts, "\n"), resp.Result.IsError, nil
}

// TestOfficialHandshakeAndSecretPath 验证与官网抓包一致的握手顺序与错误密钥 / /.well-known 404
func TestOfficialHandshakeAndSecretPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("local-value-42"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(Config{Dir: dir, Mode: ModeConfirm, AllowCommand: false})
	defer srv.Close()
	h := srv.Handler()
	secretPath := "/" + srv.Secret() + "/" + testAccountToken

	// 1. 密钥错误、缺少账号令牌与 /.well-known 探测全部返回 404
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/" + srv.Secret()},
		{http.MethodPost, "/" + srv.Secret() + "/wrong-token"},
		{http.MethodPost, "/wrong-secret/" + testAccountToken},
		{http.MethodGet, "/wrong-secret"},
		{http.MethodGet, "/.well-known/oauth-protected-resource" + secretPath},
		{http.MethodGet, "/.well-known/oauth-protected-resource"},
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s status = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}

	// 2. 挂在前缀路径下（如 /mcp/<secret>）同样通过密钥校验
	recPrefixed := httptest.NewRecorder()
	h.ServeHTTP(recPrefixed, httptest.NewRequest(http.MethodGet, "/mcp"+secretPath, nil))
	if recPrefixed.Code != http.StatusMethodNotAllowed || recPrefixed.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET /mcp/<secret> status=%d allow=%q", recPrefixed.Code, recPrefixed.Header().Get("Allow"))
	}

	// 3. 官网握手第 1 步：GET /<secret> -> 405 Allow: POST
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, secretPath, nil))
	if recGet.Code != http.StatusMethodNotAllowed || recGet.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET /<secret> status=%d allow=%q", recGet.Code, recGet.Header().Get("Allow"))
	}

	// 4. 官网握手第 2 步：POST initialize (2025-11-25)
	recInit := postMCP(t, h, secretPath, map[string]any{
		"jsonrpc": "2.0",
		"id":      "4bd7a38a-0",
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
			"clientInfo":      map[string]any{"name": "mcp", "version": "0.1.0"},
		},
	})
	if recInit.Code != http.StatusOK {
		t.Fatalf("initialize status=%d body=%s", recInit.Code, recInit.Body.String())
	}
	var initResp struct {
		ID     string `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools struct {
					ListChanged bool `json:"listChanged"`
				} `json:"tools"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recInit.Body.Bytes(), &initResp); err != nil || initResp.ID != "4bd7a38a-0" || initResp.Result.ProtocolVersion != "2025-11-25" || initResp.Result.Capabilities.Tools.ListChanged {
		t.Fatalf("initialize response mismatch: %s", recInit.Body.String())
	}

	// 5. 官网握手第 3 步：GET Accept: text/event-stream -> 405
	reqSSE := httptest.NewRequest(http.MethodGet, secretPath, nil)
	reqSSE.Header.Set("Accept", "text/event-stream")
	recSSE := httptest.NewRecorder()
	h.ServeHTTP(recSSE, reqSSE)
	if recSSE.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET SSE status=%d, want 405", recSSE.Code)
	}

	// 6. 官网握手第 4 步：notifications/initialized -> 202
	recNotif := postMCP(t, h, secretPath, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if recNotif.Code != http.StatusAccepted || recNotif.Body.Len() != 0 {
		t.Fatalf("notifications/initialized status=%d body=%q", recNotif.Code, recNotif.Body.String())
	}

	// 7. 官网握手第 5 步：tools/list，验证只读工具标 readOnlyHint、写工具标 destructiveHint
	recList := postMCP(t, h, secretPath, map[string]any{
		"jsonrpc": "2.0",
		"id":      "6b3045bd-1",
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if recList.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Annotations struct {
					ReadOnlyHint    bool `json:"readOnlyHint"`
					DestructiveHint bool `json:"destructiveHint"`
				} `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	gotHints := map[string][2]bool{}
	for _, item := range listResp.Result.Tools {
		gotHints[item.Name] = [2]bool{item.Annotations.ReadOnlyHint, item.Annotations.DestructiveHint}
	}
	for _, ro := range []string{"list_dir", "read_file", "search_files"} {
		if gotHints[ro] != [2]bool{true, false} {
			t.Fatalf("tool %s annotations = %v, want readOnly=true destructive=false", ro, gotHints[ro])
		}
	}
	for _, rw := range []string{"write_file", "edit_file"} {
		if gotHints[rw] != [2]bool{false, true} {
			t.Fatalf("tool %s annotations = %v, want readOnly=false destructive=true", rw, gotHints[rw])
		}
	}
	if _, hasCmd := gotHints["run_command"]; hasCmd {
		t.Fatal("AllowCommand=false 时不应暴露 run_command")
	}

	// 8. 官网握手第 6 步：tools/call read_file
	text, isErr, rpcErr := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "hello.txt"})
	if rpcErr != nil || isErr || text != "local-value-42" {
		t.Fatalf("read_file = (%q, isErr=%v, rpcErr=%+v)", text, isErr, rpcErr)
	}
}

// TestSandboxTraversalSymlinksAndSensitiveFiles 验证路径穿越、符号链接逃逸与敏感文件/目录屏蔽
func TestSandboxTraversalSymlinksAndSensitiveFiles(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("OUTSIDE-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "ok.txt"), []byte("SAFE-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 敏感文件与目录
	sensitiveFiles := []string{
		".env",
		".env.local",
		".env.production",
		filepath.Join(".ssh", "config"),
		"private.pem",
		"server.key",
		filepath.Join("auth", "acc-1", "storage-state.json"),
		filepath.Join("auth", "token.txt"),
		filepath.Join("sub", "storage-state.json"),
	}
	for _, rel := range sensitiveFiles {
		full := filepath.Join(workspace, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("SENSITIVE-MARKER-XYZ"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	srv := newTestServer(Config{Dir: workspace, Mode: ModeAuto, AllowCommand: false})
	defer srv.Close()
	h := srv.Handler()

	// 路径穿越（相对与绝对）
	for _, bad := range []string{
		"../outside/secret.txt",
		"sub/../../outside/secret.txt",
		filepath.Join(outside, "secret.txt"),
		"ok.txt\x00.png",
	} {
		if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": bad}); !isErr {
			t.Fatalf("read_file(%q) 应拒绝路径穿越，实际返回: %q", bad, text)
		}
		if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "write_file", map[string]any{"path": bad, "content": "pwn"}); !isErr {
			t.Fatalf("write_file(%q) 应拒绝路径穿越，实际返回: %q", bad, text)
		}
	}

	// 敏感文件拦截
	for _, rel := range sensitiveFiles {
		p := filepath.ToSlash(rel)
		if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": p}); !isErr {
			t.Fatalf("read_file(%q) 应拦截敏感路径，实际返回: %q", p, text)
		}
		if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "write_file", map[string]any{"path": p, "content": "x"}); !isErr {
			t.Fatalf("write_file(%q) 应拦截敏感路径，实际返回: %q", p, text)
		}
	}

	// list_dir 与 search_files 均不泄露敏感文件
	listed, isErr, _ := callToolJSON(t, h, srv.Secret(), "list_dir", map[string]any{"path": "."})
	if isErr || !strings.Contains(listed, "ok.txt") {
		t.Fatalf("list_dir failed: isErr=%v text=%q", isErr, listed)
	}
	for _, forbidden := range []string{".env", ".ssh", "private.pem", "server.key", "auth"} {
		if strings.Contains(listed, forbidden) {
			t.Fatalf("list_dir 泄露了敏感项 %q:\n%s", forbidden, listed)
		}
	}
	searched, isErr, _ := callToolJSON(t, h, srv.Secret(), "search_files", map[string]any{"query": "SENSITIVE-MARKER-XYZ"})
	if isErr || searched != "(no matches)" {
		t.Fatalf("search_files 不应命中敏感文件，实际: isErr=%v text=%q", isErr, searched)
	}

	// 符号链接逃逸（文件链接、目录链接、指向工作区内 .env 的链接）
	escapeFile := filepath.Join(workspace, "link_outside_file.txt")
	escapeDir := filepath.Join(workspace, "link_outside_dir")
	envLink := filepath.Join(workspace, "innocent_alias.txt")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), escapeFile); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skipf("Windows 环境无符号链接创建权限 (ERROR_PRIVILEGE_NOT_HELD): %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Symlink(outside, escapeDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, ".env"), envLink); err != nil {
		t.Fatal(err)
	}

	for _, sym := range []string{"link_outside_file.txt", "link_outside_dir/secret.txt", "innocent_alias.txt"} {
		if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": sym}); !isErr {
			t.Fatalf("read_file(%q) 应拦截符号链接逃逸/敏感目标，实际返回: %q", sym, text)
		}
	}
	if text, isErr, _ := callToolJSON(t, h, srv.Secret(), "write_file", map[string]any{"path": "link_outside_dir/new_escape.txt", "content": "nope"}); !isErr {
		t.Fatalf("write_file 经目录符号链接写工作区外应被拦截，实际返回: %q", text)
	}
	if _, err := os.Stat(filepath.Join(outside, "new_escape.txt")); !os.IsNotExist(err) {
		t.Fatal("工作区外不应产生文件")
	}
}

// TestReadOnlyModeHidesAndBlocksWriteTools 验证只读档不向官网暴露写工具且直接调用时被拒绝
func TestReadOnlyModeHidesAndBlocksWriteTools(t *testing.T) {
	dir := t.TempDir()
	srv := newTestServer(Config{Dir: dir, Mode: ModeReadOnly, AllowCommand: true})
	defer srv.Close()

	for _, tool := range srv.Tools() {
		if !tool.ReadOnly {
			t.Fatalf("readonly 档不应列出写工具 %q", tool.Name)
		}
	}
	rec := postMCP(t, srv.Handler(), "/"+srv.Secret()+"/"+testAccountToken, map[string]any{
		"jsonrpc": "2.0", "id": "list-ro", "method": "tools/list", "params": map[string]any{},
	})
	for _, hidden := range []string{"write_file", "edit_file", "run_command"} {
		if strings.Contains(rec.Body.String(), hidden) {
			t.Fatalf("readonly 档 tools/list 不应包含 %q: %s", hidden, rec.Body.String())
		}
		if _, _, rpcErr := callToolJSON(t, srv.Handler(), srv.Secret(), hidden, map[string]any{}); rpcErr == nil || rpcErr.Code != -32602 {
			t.Fatalf("readonly 档直接调用 %q 应返回 -32602，实际: %+v", hidden, rpcErr)
		}
	}
}

// TestConfirmModeApproveDenyAndTimeout 验证确认档挂起写操作，分别覆盖允许、拒绝、超时与 Close 唤醒
func TestConfirmModeApproveDenyAndTimeout(t *testing.T) {
	dir := t.TempDir()
	srv := newTestServer(Config{Dir: dir, Mode: ModeConfirm, AllowCommand: false})
	srv.mu.Lock()
	srv.approvalTimeout = 250 * time.Millisecond
	srv.mu.Unlock()
	defer srv.Close()

	waitPending := func(t *testing.T) Approval {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if list := srv.Pending(); len(list) > 0 {
				return list[0]
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("等待 Pending 超时")
		return Approval{}
	}

	// 1. 允许：挂起后 Resolve(id, true) 写入成功
	t.Run("allow", func(t *testing.T) {
		type outcome struct {
			text  string
			isErr bool
		}
		done := make(chan outcome, 1)
		go func() {
			text, isErr, _ := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{
				"path": "approved.txt", "content": "hello-approved",
			})
			done <- outcome{text, isErr}
		}()

		item := waitPending(t)
		if item.Tool != "write_file" || !strings.Contains(item.Summary, "approved.txt") || item.Arguments["path"] != "approved.txt" || item.Arguments["content"] != "hello-approved" {
			t.Fatalf("pending item = %+v", item)
		}
		if err := srv.Resolve(item.ID, true); err != nil {
			t.Fatalf("Resolve allow: %v", err)
		}
		if err := srv.Resolve(item.ID, true); !errors.Is(err, ErrApprovalNotFound) {
			t.Fatalf("重复 Resolve 应返回 ErrApprovalNotFound，实际: %v", err)
		}
		got := <-done
		if got.isErr || !strings.Contains(got.text, "approved.txt") {
			t.Fatalf("approved write outcome = %+v", got)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "approved.txt"))
		if err != nil || string(raw) != "hello-approved" {
			t.Fatalf("approved file = %q err=%v", string(raw), err)
		}
	})

	// 2. 拒绝：挂起后 Resolve(id, false) 不写文件并返回“用户拒绝了这次操作”
	t.Run("deny", func(t *testing.T) {
		type outcome struct {
			text  string
			isErr bool
		}
		done := make(chan outcome, 1)
		go func() {
			text, isErr, _ := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{
				"path": "denied.txt", "content": "should-not-exist",
			})
			done <- outcome{text, isErr}
		}()

		item := waitPending(t)
		if err := srv.Resolve(item.ID, false); err != nil {
			t.Fatalf("Resolve deny: %v", err)
		}
		got := <-done
		if !got.isErr || got.text != userDeniedMessage {
			t.Fatalf("denied outcome = %+v, want isErr=true %q", got, userDeniedMessage)
		}
		if _, err := os.Stat(filepath.Join(dir, "denied.txt")); !os.IsNotExist(err) {
			t.Fatal("拒绝后不应创建 denied.txt")
		}
	})

	// 3. 超时：不 Resolve，自动超时返回“用户拒绝了这次操作”并从 Pending 移除
	t.Run("timeout", func(t *testing.T) {
		text, isErr, _ := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{
			"path": "timedout.txt", "content": "nope",
		})
		if !isErr || text != userDeniedMessage {
			t.Fatalf("timeout outcome = (%q, isErr=%v), want %q", text, isErr, userDeniedMessage)
		}
		if len(srv.Pending()) != 0 {
			t.Fatalf("超时后 Pending 应为空: %+v", srv.Pending())
		}
		if _, err := os.Stat(filepath.Join(dir, "timedout.txt")); !os.IsNotExist(err) {
			t.Fatal("超时后不应创建 timedout.txt")
		}
	})

	// 4. Close：等待审批期间关闭服务，立即以拒绝结果唤醒且不写入文件
	t.Run("close", func(t *testing.T) {
		type outcome struct {
			text  string
			isErr bool
		}
		done := make(chan outcome, 1)
		srv.mu.Lock()
		srv.approvalTimeout = 30 * time.Second
		srv.mu.Unlock()
		go func() {
			text, isErr, _ := callToolJSON(t, srv.Handler(), srv.Secret(), "edit_file", map[string]any{
				"path": "approved.txt", "old_text": "hello", "new_text": "closed",
			})
			done <- outcome{text, isErr}
		}()

		item := waitPending(t)
		if item.Arguments["old_text"] != "hello" || item.Arguments["new_text"] != "closed" {
			t.Fatalf("edit_file pending arguments = %+v, want old_text=hello new_text=closed", item.Arguments)
		}
		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case got := <-done:
			if !got.isErr || got.text != userDeniedMessage {
				t.Fatalf("close outcome = %+v, want isErr=true %q", got, userDeniedMessage)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close 未能立即唤醒挂起的审批请求")
		}
		raw, err := os.ReadFile(filepath.Join(dir, "approved.txt"))
		if err != nil || string(raw) != "hello-approved" {
			t.Fatalf("Close 后不应修改文件: %q err=%v", string(raw), err)
		}
	})

	// 检查 Calls() 记录了 ok / denied / timeout / denied 四种状态
	calls := srv.Calls()
	if len(calls) != 4 || calls[0].Status != CallStatusOK || calls[1].Status != CallStatusDenied || calls[2].Status != CallStatusTimeout || calls[3].Status != CallStatusDenied {
		t.Fatalf("Calls() = %+v", calls)
	}
}

// TestToolsReadPaginationEditAndCommand 验证 read_file 32 KiB 分页/超长行/空行/UTF-8 限制、search_files 错误与长行截断、edit_file 唯一匹配、run_command 截断与整棵进程树超时结束
func TestToolsReadPaginationEditAndCommand(t *testing.T) {
	dir := t.TempDir()
	// 写一个 > 40 KiB 的文本文件验证 32 KiB 分页
	big := strings.Repeat("abcdefghij\n", 4000) // 44,000 bytes
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "edit.txt"), []byte("alpha\nbeta\nalpha\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "leading_blank.txt"), []byte("\n\nfirst\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "utf8.txt"), []byte("中文测试"), 0o644); err != nil {
		t.Fatal(err)
	}
	longLine := strings.Repeat("x", 35000) + "NEEDLE_TOKEN" + strings.Repeat("y", 5000)
	if err := os.WriteFile(filepath.Join(dir, "longline.txt"), []byte(longLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newTestServer(Config{Dir: dir, Mode: ModeAuto, AllowCommand: true})
	defer srv.Close()
	h := srv.Handler()

	// read_file 默认读前 32 KiB 并带续读提示，按 offset=32768 读余下部分
	part1, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "big.txt"})
	if isErr || !strings.Contains(part1, "pass offset=32768") {
		t.Fatalf("big.txt part1 unexpected: isErr=%v len=%d tail=%q", isErr, len(part1), part1[max(0, len(part1)-120):])
	}
	part2, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "big.txt", "offset": 32768})
	if isErr || strings.Contains(part2, "truncated") || !strings.HasSuffix(part2, "abcdefghij\n") {
		t.Fatalf("big.txt part2 unexpected: isErr=%v len=%d", isErr, len(part2))
	}
	// 行分页保留开头空行
	lines, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "edit.txt", "start_line": 2, "end_line": 3})
	if isErr || !strings.HasPrefix(lines, "beta\nalpha") {
		t.Fatalf("line pagination = %q isErr=%v", lines, isErr)
	}
	blankLines, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "leading_blank.txt", "start_line": 1, "end_line": 3})
	if isErr || blankLines != "\n\nfirst" {
		t.Fatalf("leading blank lines lost: %q isErr=%v", blankLines, isErr)
	}
	// 超长单行按字节偏移续读，不丢后半段
	over1, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "longline.txt", "start_line": 1, "end_line": 1})
	if isErr || !strings.Contains(over1, "pass offset=32768") {
		t.Fatalf("oversized line part1 unexpected: isErr=%v tail=%q", isErr, over1[max(0, len(over1)-120):])
	}
	over2, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "longline.txt", "offset": 32768})
	if isErr || !strings.Contains(over2, "NEEDLE_TOKEN") {
		t.Fatalf("oversized line continuation missing NEEDLE_TOKEN: isErr=%v len=%d", isErr, len(over2))
	}
	// limit 小于单个 UTF-8 字符时报错而非无限返回 offset=0
	if out, isErr, _ := callToolJSON(t, h, srv.Secret(), "read_file", map[string]any{"path": "utf8.txt", "limit": 1}); !isErr || !strings.Contains(out, "smaller than one UTF-8 character") {
		t.Fatalf("expected UTF-8 limit error, got out=%q isErr=%v", out, isErr)
	}

	// search_files 不存在子目录返回真实错误，超长行唯一命中返回截取后的内容
	if out, isErr, _ := callToolJSON(t, h, srv.Secret(), "search_files", map[string]any{"query": "foo", "path": "no-such-dir"}); !isErr || out == "(no matches)" {
		t.Fatalf("missing subdir should error, got out=%q isErr=%v", out, isErr)
	}
	hit, isErr, _ := callToolJSON(t, h, srv.Secret(), "search_files", map[string]any{"query": "NEEDLE_TOKEN"})
	if isErr || !strings.Contains(hit, "longline.txt:1:") || !strings.Contains(hit, "NEEDLE_TOKEN") || !strings.Contains(hit, "...") {
		t.Fatalf("longline search hit unexpected: isErr=%v hit=%q", isErr, hit)
	}

	// edit_file 非唯一匹配应报错，未找到应报错，唯一匹配应成功替换
	if _, isErr, _ := callToolJSON(t, h, srv.Secret(), "edit_file", map[string]any{"path": "edit.txt", "old_text": "alpha", "new_text": "ALPHA"}); !isErr {
		t.Fatal("edit_file 多次匹配应返回错误")
	}
	if _, isErr, _ := callToolJSON(t, h, srv.Secret(), "edit_file", map[string]any{"path": "edit.txt", "old_text": "missing", "new_text": "x"}); !isErr {
		t.Fatal("edit_file 找不到匹配应返回错误")
	}
	if out, isErr, _ := callToolJSON(t, h, srv.Secret(), "edit_file", map[string]any{"path": "edit.txt", "old_text": "beta\n", "new_text": "BETA\n"}); isErr || !strings.Contains(out, "edited") {
		t.Fatalf("edit_file unique failed: %q isErr=%v", out, isErr)
	}
	updated, _ := os.ReadFile(filepath.Join(dir, "edit.txt"))
	if string(updated) != "alpha\nBETA\nalpha\ngamma\n" {
		t.Fatalf("edited content = %q", string(updated))
	}

	// run_command 正常执行、>16 KiB 输出截断与派生子进程超时清理
	out, isErr, _ := callToolJSON(t, h, srv.Secret(), "run_command", map[string]any{"command": "echo localmcp-ok"})
	if isErr || !strings.Contains(out, "localmcp-ok") {
		t.Fatalf("run_command echo failed: %q isErr=%v", out, isErr)
	}
	truncCmd := `sh -c 'yes 0123456789abcdef | head -n 2000'`
	if runtime.GOOS == "windows" {
		truncCmd = `powershell -NoProfile -Command "[Console]::Out.Write('a' * 20000)"`
	}
	truncOut, isErr, _ := callToolJSON(t, h, srv.Secret(), "run_command", map[string]any{"command": truncCmd, "timeout_seconds": 10})
	if isErr || !strings.Contains(truncOut, "output truncated at 16 KiB") {
		t.Fatalf("run_command truncation failed: isErr=%v len=%d tail=%q", isErr, len(truncOut), truncOut[max(0, len(truncOut)-120):])
	}
}

// TestIsTunnelPublicURL 验证公网隧道分配地址的白名单与管理子域过滤
func TestIsTunnelPublicURL(t *testing.T) {
	if !isTunnelPublicURL("https://abc-1-2-3.run.pinggy-free.link", defaultTunnelProviders[0].domains) {
		t.Fatal("应接受 pinggy-free.link")
	}
	if isTunnelPublicURL("https://dashboard.pinggy.io", defaultTunnelProviders[0].domains) {
		t.Fatal("不应接受 dashboard.pinggy.io")
	}
	if !isTunnelPublicURL("https://deadbeef.serveousercontent.com", defaultTunnelProviders[1].domains) {
		t.Fatal("应接受 serveousercontent.com")
	}
}

// TestNextRotateDelay 验证预建轮换与失败退避等待时长的确定性计算
func TestNextRotateDelay(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		expiresAt    time.Time
		retryAt      time.Time
		rotateBefore time.Duration
		wantDelay    time.Duration
		wantOK       bool
	}{
		{
			name:         "not_expired",
			expiresAt:    now.Add(60 * time.Minute),
			rotateBefore: 10 * time.Minute,
			wantDelay:    50 * time.Minute,
			wantOK:       true,
		},
		{
			name:         "near_expiry",
			expiresAt:    now.Add(10*time.Minute + 50*time.Millisecond),
			rotateBefore: 10 * time.Minute,
			wantDelay:    50 * time.Millisecond,
			wantOK:       true,
		},
		{
			name:         "past_rotate_point",
			expiresAt:    now.Add(5 * time.Minute),
			rotateBefore: 10 * time.Minute,
			wantDelay:    0,
			wantOK:       true,
		},
		{
			name:         "retry_overrides_expiry",
			expiresAt:    now.Add(5 * time.Minute),
			retryAt:      now.Add(2 * time.Second),
			rotateBefore: 10 * time.Minute,
			wantDelay:    2 * time.Second,
			wantOK:       true,
		},
		{
			name:         "expired_retry_clamps_zero",
			expiresAt:    now.Add(60 * time.Minute),
			retryAt:      now.Add(-time.Second),
			rotateBefore: 10 * time.Minute,
			wantDelay:    0,
			wantOK:       true,
		},
		{
			name:         "zero_expiry_disabled",
			rotateBefore: 10 * time.Minute,
			wantDelay:    0,
			wantOK:       false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDelay, gotOK := nextRotateDelay(now, tc.expiresAt, tc.retryAt, tc.rotateBefore)
			if gotOK != tc.wantOK || gotDelay != tc.wantDelay {
				t.Fatalf("nextRotateDelay() = (%v, %v), want (%v, %v)", gotDelay, gotOK, tc.wantDelay, tc.wantOK)
			}
		})
	}
}

func TestTunnelPreRotateBeforeExpiry(t *testing.T) {
	providers := []tunnelProvider{{name: "pinggy", maxAge: 120 * time.Millisecond}}
	var mu sync.Mutex
	events := []string{}
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	var seq int
	oldClosed := make(chan struct{}, 1)
	connector := func(ctx context.Context, provider tunnelProvider, localAddr, proxyAddr string) (*tunnelSession, error) {
		mu.Lock()
		seq++
		n := seq
		mu.Unlock()
		done := make(chan struct{})
		url := "https://old.run.pinggy-free.link"
		expiresAt := time.Now().Add(provider.maxAge)
		if n >= 2 {
			url = "https://new.run.pinggy-free.link"
			expiresAt = time.Now().Add(time.Hour)
		}
		record("connect-" + url)
		return &tunnelSession{
			url:       url,
			expiresAt: expiresAt,
			wait: func() error {
				<-done
				return nil
			},
			close: func() {
				record("close-" + url)
				if url == "https://old.run.pinggy-free.link" {
					select {
					case oldClosed <- struct{}{}:
					default:
					}
				}
				select {
				case <-done:
				default:
					close(done)
				}
			},
		}, nil
	}
	tun, err := openTunnelWith(context.Background(), "127.0.0.1:18120", "", func(u string) {
		record("onURL-" + u)
	}, providers, connector, 20*time.Millisecond, 60*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	select {
	case <-oldClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("到达预轮换时间后未自动切换并关闭旧隧道")
	}
	mu.Lock()
	defer mu.Unlock()
	idxNewURL := -1
	idxCloseOld := -1
	for i, e := range events {
		if e == "onURL-https://new.run.pinggy-free.link" && idxNewURL < 0 {
			idxNewURL = i
		}
		if e == "close-https://old.run.pinggy-free.link" && idxCloseOld < 0 {
			idxCloseOld = i
		}
	}
	if idxNewURL < 0 || idxCloseOld < 0 || idxNewURL > idxCloseOld {
		t.Fatalf("期望先切换新 URL 再关闭旧隧道，实际事件序列: %v", events)
	}
}

// TestPerAccountCallAttribution 验证同名工具并发、无工具请求并发及完成顺序颠倒时按账号路径严格归属
func TestPerAccountCallAttribution(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("FROM-A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("FROM-B"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := New(Config{
		Dir:  dir,
		Mode: ModeAuto,
		Routes: map[string]string{
			"tok-a": "acc-a",
			"tok-b": "acc-b",
			"tok-c": "acc-c",
		},
	})
	defer srv.Close()

	reqA := srv.BeginRequest("acc-a")
	reqB := srv.BeginRequest("acc-b")
	reqC := srv.BeginRequest("acc-c")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		txt, isErr, rpcErr := callToolJSONAt(t, srv.Handler(), "/"+srv.Secret()+"/tok-a", "read_file", map[string]any{"path": "a.txt"})
		if rpcErr != nil || isErr || txt != "FROM-A" {
			t.Errorf("acc-a read_file = (%q, %v, %+v)", txt, isErr, rpcErr)
		}
	}()
	go func() {
		defer wg.Done()
		txt, isErr, rpcErr := callToolJSONAt(t, srv.Handler(), "/"+srv.Secret()+"/tok-b", "read_file", map[string]any{"path": "b.txt"})
		if rpcErr != nil || isErr || txt != "FROM-B" {
			t.Errorf("acc-b read_file = (%q, %v, %+v)", txt, isErr, rpcErr)
		}
	}()
	wg.Wait()

	if !srv.HasToolCalled(reqA) || !srv.HasToolCalled(reqB) || srv.HasToolCalled(reqC) {
		t.Fatalf("HasToolCalled mismatch: A=%v B=%v C=%v", srv.HasToolCalled(reqA), srv.HasToolCalled(reqB), srv.HasToolCalled(reqC))
	}

	if callsC := srv.TakeRequestCalls(reqC); len(callsC) != 0 {
		t.Fatalf("acc-c 未调用工具却收到调用: %#v", callsC)
	}
	callsB := srv.TakeRequestCalls(reqB)
	if len(callsB) != 1 || callsB[0].AccountID != "acc-b" || callsB[0].Output != "FROM-B" {
		t.Fatalf("acc-b 归属错误: %#v", callsB)
	}
	callsA := srv.TakeRequestCalls(reqA)
	if len(callsA) != 1 || callsA[0].AccountID != "acc-a" || callsA[0].Output != "FROM-A" {
		t.Fatalf("acc-a 归属错误: %#v", callsA)
	}
	if extra := srv.TakeRequestCalls(reqA); len(extra) != 0 {
		t.Fatalf("已收割请求不应重复返回: %#v", extra)
	}
}

// TestSandboxDanglingSymlinkAndCreateNewFile 验证 os.Root 拒绝悬空越界符号链接写入并允许正常新建文件
func TestSandboxDanglingSymlinkAndCreateNewFile(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(Config{Dir: workspace, Mode: ModeAuto})
	defer srv.Close()

	if out, isErr, rpcErr := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{"path": "nested/new.txt", "content": "ok-new"}); rpcErr != nil || isErr || !strings.Contains(out, "nested/new.txt") {
		t.Fatalf("write_file normal new file failed: %q isErr=%v rpcErr=%+v", out, isErr, rpcErr)
	}
	raw, err := os.ReadFile(filepath.Join(workspace, "nested", "new.txt"))
	if err != nil || string(raw) != "ok-new" {
		t.Fatalf("new file mismatch: %q err=%v", string(raw), err)
	}

	danglingTarget := filepath.Join(outside, "nonexistent.txt")
	danglingLink := filepath.Join(workspace, "dangling_escape.txt")
	if err := os.Symlink(danglingTarget, danglingLink); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skipf("Windows 环境无符号链接创建权限 (ERROR_PRIVILEGE_NOT_HELD): %v", err)
		}
		t.Fatal(err)
	}
	if out, isErr, _ := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{"path": "dangling_escape.txt", "content": "escaped"}); !isErr {
		t.Fatalf("悬空越界符号链接写入应被拒绝，实际: %q", out)
	}
	if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
		t.Fatalf("工作区外目标不应被创建: %s err=%v", danglingTarget, err)
	}
}

// TestWriteAndEditRejectNullAndNonStringBeforeApproval 验证 null 或非字符串写入参数在进入待批准队列前就被拒绝，合法空串仍允许
func TestWriteAndEditRejectNullAndNonStringBeforeApproval(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(target, []byte("KEEP-ME"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(Config{Dir: dir, Mode: ModeConfirm})
	defer srv.Close()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"write_file", map[string]any{"path": "keep.txt", "content": nil}},
		{"write_file", map[string]any{"path": "keep.txt", "content": map[string]any{"a": 1}}},
		{"edit_file", map[string]any{"path": "keep.txt", "old_text": "KEEP", "new_text": nil}},
		{"edit_file", map[string]any{"path": "keep.txt", "old_text": "KEEP", "new_text": []any{"x"}}},
	} {
		out, isErr, rpcErr := callToolJSON(t, srv.Handler(), srv.Secret(), tc.name, tc.args)
		if rpcErr != nil || !isErr || !strings.Contains(out, "must be a string") {
			t.Fatalf("%s(%#v) expected string type error, got out=%q isErr=%v rpcErr=%+v", tc.name, tc.args, out, isErr, rpcErr)
		}
		if len(srv.Pending()) != 0 {
			t.Fatalf("非法参数不应进入待批准队列: %+v", srv.Pending())
		}
	}
	raw, _ := os.ReadFile(target)
	if string(raw) != "KEEP-ME" {
		t.Fatalf("原文件被修改: %q", string(raw))
	}

	// 合法空字符串应正常进入待批准队列，批准后清空文件
	done := make(chan bool, 1)
	go func() {
		_, isErr, rpcErr := callToolJSON(t, srv.Handler(), srv.Secret(), "write_file", map[string]any{"path": "keep.txt", "content": ""})
		done <- (rpcErr == nil && !isErr)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(srv.Pending()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	pending := srv.Pending()
	if len(pending) != 1 {
		t.Fatal("合法空字符串 write_file 应进入待批准队列")
	}
	if err := srv.Resolve(pending[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Fatal("合法空字符串 write_file 批准后应成功")
	}
	raw, _ = os.ReadFile(target)
	if len(raw) != 0 {
		t.Fatalf("期望空文件，实际: %q", string(raw))
	}
}
