package adapter

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

// browserStreamFixture 通过真实 Unix socket 协议向处理器提供页面快照。
func browserStreamFixture(t *testing.T, chat func(*json.Encoder, string)) *balancer.AccountPool {
	t.Helper()
	dir, err := os.MkdirTemp("", "gw-sse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "worker.sock")
	ls, err := net.Listen("unix", socket)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { ls.Close() })
	t.Setenv("GEMINI_BROWSER_SOCKET", socket)
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "500ms")
	profile, err := browserchat.NewProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	const mail = "browser@example.test"
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ls.Accept()
			if err != nil {
				return
			}
			var req struct{ Op, Prompt string }
			if json.NewDecoder(conn).Decode(&req) != nil {
				conn.Close()
				return
			}
			enc := json.NewEncoder(conn)
			switch req.Op {
			case "inspect":
				_ = enc.Encode(gin.H{"Identity": browserchat.Identity{Email: mail, Enterprise: true, Models: []browserchat.Model{{ID: "gemini-4-neon", Name: "Neon"}, {ID: "gemini-4-carbon", Name: "Carbon"}}}})
			case "chat":
				chat(enc, req.Prompt)
			}
			_ = enc.Encode(gin.H{"Done": true})
			conn.Close()
		}
	}()
	t.Cleanup(func() { ls.Close(); <-done })
	client, err := gemini.NewClient(gemini.AccountSource{ID: "fixture-test", ExpectedEmail: mail, BrowserProfile: profile, BrowserTarget: browserchat.Enterprise}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	if err = client.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(client, "fixture-test")
	return pool
}

// TestBrowserComposerMismatchDoesNotCooldown 验证编辑器错误不会阻止同一账号的后续请求。
func TestBrowserComposerMismatchDoesNotCooldown(t *testing.T) {
	attempt := 0
	pool := browserStreamFixture(t, func(enc *json.Encoder, _ string) {
		attempt++
		if attempt == 2 {
			_ = enc.Encode(gin.H{"FillFailed": true, "Error": "独立浏览器操作失败（fill）：timeout", "Done": true})
			return
		}
		if attempt == 1 {
			_ = enc.Encode(gin.H{"ComposerMismatch": true, "Error": "Gemini composer text mismatch", "Done": true})
			return
		}
		_ = enc.Encode(gin.H{"Snapshot": "accepted"})
	})
	router := gin.New()
	router.POST("/v1/responses", ResponsesHandler(pool, nil))
	for i, model := range []string{"gemini-4-neon", "gemini-4-neon", "gemini-4-carbon", "gemini-4-neon"} {
		payload, _ := json.Marshal(gin.H{"model": model, "stream": true, "store": false, "instructions": "# Instructions\n\n  - first\n  - second", "input": []gin.H{{"role": "user", "content": []gin.H{{"type": "input_text", "text": "hi"}}}}})
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		got := recorder.Body.String()
		if i < 2 {
			want := []string{"composer text mismatch", "composer fill failed"}[i]
			if !strings.Contains(got, want) || recorder.Code == 429 {
				t.Fatalf("expected input mismatch: HTTP %d %s", recorder.Code, got[max(0, len(got)-600):])
			}
		} else if recorder.Code != 200 || !strings.Contains(got, "accepted") || !strings.Contains(got, "response.completed") {
			t.Fatalf("%s: HTTP %d %.320s", model, recorder.Code, got)
		}
		if pool.Status().Available != 1 || pool.Status().CoolingDown != 0 {
			t.Fatal("composer failure disabled account")
		}
	}
}

func TestEnterpriseBrowserStreamRewrite(t *testing.T) {
	const interim = "Translating and explaining that phrase..."
	const final = "这句话表示该节点不属于异常 IP 的候选节点。"
	pool := browserStreamFixture(t, func(enc *json.Encoder, _ string) {
		_ = enc.Encode(gin.H{"Snapshot": interim})
		time.Sleep(650 * time.Millisecond)
		_ = enc.Encode(gin.H{"Snapshot": final})
	})
	router := gin.New()
	router.POST("/v1/chat/completions", ChatCompletionHandler(pool))
	for _, stream := range []bool{true, false} {
		payload, _ := json.Marshal(gin.H{"model": "gemini-4-neon", "stream": stream, "messages": []gin.H{{"role": "user", "content": "node is not an abnormal ip candidate\n这是什么意思"}}})
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		got := recorder.Body.String()
		if recorder.Code != 200 || strings.Contains(got, interim) || strings.Contains(got, `"error"`) || strings.Count(got, final) != 1 || stream && !strings.Contains(got, "[DONE]") {
			t.Fatalf("stream=%v HTTP %d: %.1200s", stream, recorder.Code, got)
		}
	}
}
