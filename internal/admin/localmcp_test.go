package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
	"github.com/gin-gonic/gin"
)

type localMCPStatusStub struct {
	srv *localmcp.Server
}

func (s localMCPStatusStub) Status() LocalMCPStatus {
	return LocalMCPStatus{
		Enabled:      true,
		Mode:         localmcp.ModeConfirm,
		AllowCommand: true,
		Models:       []string{},
		Tools:        s.srv.Tools(),
		Accounts:     []LocalMCPAccountStatus{},
		Pending:      s.srv.Pending(),
		Calls:        s.srv.Calls(),
	}
}

func (s localMCPStatusStub) Resolve(id string, allow bool) error {
	return s.srv.Resolve(id, allow)
}

func TestLocalMCPStatusPendingArguments(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const accountToken = "acctok01"
	longContent := strings.Repeat("line content with unicode 中文 0123456789\n", 20)
	longCommand := "echo " + strings.Repeat("segment-", 30) + "end"

	cases := []struct {
		name     string
		tool     string
		callArgs map[string]any
		wantArgs map[string]any
	}{
		{
			name: "write_file",
			tool: "write_file",
			callArgs: map[string]any{
				"path":    "notes/output.txt",
				"content": longContent,
			},
			wantArgs: map[string]any{
				"path":    "notes/output.txt",
				"content": longContent,
			},
		},
		{
			name: "edit_file",
			tool: "edit_file",
			callArgs: map[string]any{
				"path":     "notes/output.txt",
				"old_text": "first line\nsecond line",
				"new_text": "updated first line\nupdated second line",
			},
			wantArgs: map[string]any{
				"path":     "notes/output.txt",
				"old_text": "first line\nsecond line",
				"new_text": "updated first line\nupdated second line",
			},
		},
		{
			name: "run_command_with_timeout",
			tool: "run_command",
			callArgs: map[string]any{
				"command":         longCommand,
				"timeout_seconds": 45,
			},
			wantArgs: map[string]any{
				"command":         longCommand,
				"timeout_seconds": float64(45),
			},
		},
		{
			name: "run_command_without_timeout",
			tool: "run_command",
			callArgs: map[string]any{
				"command": "echo plain",
				"extra":   "ignored",
			},
			wantArgs: map[string]any{
				"command": "echo plain",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := localmcp.New(localmcp.Config{
				Dir:          t.TempDir(),
				Mode:         localmcp.ModeConfirm,
				AllowCommand: true,
				Routes:       map[string]string{accountToken: "acc-test"},
			})

			router := gin.New()
			Mount(router, Deps{
				Settings: NewSettings("", config.Config{}, nil),
				LocalMCP: localMCPStatusStub{srv: srv},
			})

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				payload, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      "call-1",
					"method":  "tools/call",
					"params": map[string]any{
						"name":      tc.tool,
						"arguments": tc.callArgs,
					},
				})
				if err != nil {
					t.Errorf("marshal tools/call: %v", err)
					return
				}
				req := httptest.NewRequest(http.MethodPost, "/"+srv.Secret()+"/"+accountToken, bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
			}()
			defer func() {
				_ = srv.Close()
				wg.Wait()
			}()

			deadline := time.Now().Add(2 * time.Second)
			for len(srv.Pending()) == 0 {
				if time.Now().After(deadline) {
					t.Fatalf("等待 %s 进入待批准状态超时", tc.tool)
				}
				time.Sleep(5 * time.Millisecond)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/local-mcp", nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Host = "127.0.0.1:8007"
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/local-mcp status=%d body=%s", rec.Code, rec.Body.String())
			}

			var body struct {
				Pending []map[string]any `json:"pending"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode GET /api/local-mcp: %v body=%s", err, rec.Body.String())
			}
			if len(body.Pending) != 1 {
				t.Fatalf("期望 1 个待批准项，实际 %d: %s", len(body.Pending), rec.Body.String())
			}

			item := body.Pending[0]
			if detail, hasDetail := item["detail"]; hasDetail {
				t.Errorf("pending 项不应包含 detail 字段，实际 detail=%#v", detail)
			}
			rawArgs, hasArgs := item["arguments"]
			if !hasArgs {
				t.Fatalf("pending 项缺少 arguments 对象，实际项=%v", item)
			}
			gotArgs, ok := rawArgs.(map[string]any)
			if !ok {
				t.Fatalf("pending 项的 arguments 应为 JSON 对象，实际类型 %T (%#v)", rawArgs, rawArgs)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("pending arguments 不匹配:\n实际: %#v\n期望: %#v", gotArgs, tc.wantArgs)
			}
		})
	}
}
