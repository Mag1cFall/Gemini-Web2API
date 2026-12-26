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

// Exercise the real worker protocol and SSE writer. The browser sends entire
// page snapshots, including status text which can disappear on the next update.
func TestEnterpriseBrowserStreamRewrite(t *testing.T) {
	dir, err := os.MkdirTemp("", "gw-sse-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "worker.sock")
	ls, err := net.Listen("unix", socket)
	if err != nil {
		t.Skip(err)
	}
	defer ls.Close()
	t.Setenv("GEMINI_BROWSER_SOCKET", socket)
	t.Setenv("GEMINI_ENTERPRISE_STREAM_STABILITY", "500ms")
	profile, err := browserchat.NewProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	const interim = "Translating and explaining that phrase..."
	const final = "这句话表示该节点不属于异常 IP 的候选节点。"
	const mail = "browser@example.test"
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ls.Accept()
			if err != nil {
				return
			}
			var req struct{ Op string }
			if json.NewDecoder(conn).Decode(&req) != nil {
				conn.Close()
				return
			}
			enc := json.NewEncoder(conn)
			switch req.Op {
			case "inspect":
				_ = enc.Encode(gin.H{"Identity": browserchat.Identity{Email: mail, Enterprise: true, Models: []browserchat.Model{{ID: "gemini-4-neon", Name: "Neon"}}}})
			case "chat":
				_ = enc.Encode(gin.H{"Snapshot": interim})
				time.Sleep(650 * time.Millisecond)
				_ = enc.Encode(gin.H{"Snapshot": final})
			}
			_ = enc.Encode(gin.H{"Done": true})
			conn.Close()
		}
	}()
	defer func() { ls.Close(); <-done }()
	client, err := gemini.NewClient(gemini.AccountSource{ID: "fixture-test", ExpectedEmail: mail, BrowserProfile: profile, BrowserTarget: browserchat.Enterprise}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	if err = client.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(client, "fixture-test")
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
