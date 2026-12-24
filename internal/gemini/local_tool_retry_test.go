package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type localToolRetryStub struct {
	tls_client.HttpClient
	mu             sync.Mutex
	uploads        int
	processCalls   int
	openCalls      int
	generateCalls  int
	onOpen         func(attempt int) (status int)
	onGenerate     func(attempt int) string
}

func (s *localToolRetryStub) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	hdr := make(http.Header)
	host := req.URL.Hostname()
	statusCode := http.StatusOK
	respBody := ""
	switch {
	case host == "gemini.google.com" && req.URL.Path == "/app":
		respBody = `<script src="https://gemini.gstatic.com/_/mss/boq-gemini-web-uiserver/_/js/k=boq-gemini-web-uiserver.BardChatUi.en.x.2018.O/am=x"></script>` +
			`window.WIZ_global_data = {"SNlM0e":"AT","cfb2h":"boq_gemini-web-uiserver_20261208.07_p0","FdrFJe":"1","TuX5cc":"en","h1eoVe":"https://push.clients6.google.com/upload/","qKIAYe":"feeds/test","Ylro7b":"pctx","d2zJAe":"AIzaSyTestKey","PI9WOb":"CAMS_SERVER"};`
	case strings.Contains(req.URL.Path, "/batchexecute"):
		rpc := req.URL.Query().Get("rpcids")
		switch rpc {
		case "otAQ7b":
			row := make([]any, 18)
			row[0], row[4], row[11], row[17] = "cf41b0e0dd7d53e5", 2, "4 Hydrogen", 1
			cat := make([]any, 25)
			cat[0], cat[15] = 1, []any{row}
			cat[24] = []any{nil, []any{[]any{[]any{nil, 1}, []any{[]any{1}}, nil, []any{2}}}}
			enc, _ := json.Marshal(cat)
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(enc)}})
			respBody = ")]}'\n\n" + string(frame) + "\n"
		default:
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", rpc, "[]"}})
			respBody = ")]}'\n\n" + string(frame) + "\n"
		}
	case host == "push.clients6.google.com" && req.URL.Query().Has("upload_id"):
		s.mu.Lock()
		s.uploads++
		n := s.uploads
		s.mu.Unlock()
		respBody = fmt.Sprintf("/contrib_service/ttl_1d/f-%d", n)
	case host == "push.clients6.google.com":
		hdr.Set("x-goog-upload-url", "https://push.clients6.google.com/upload/?upload_id=1&upload_protocol=resumable")
	case strings.HasSuffix(req.URL.Path, "/ProcessFile"):
		s.mu.Lock()
		s.processCalls++
		n := s.processCalls
		s.mu.Unlock()
		respBody = fmt.Sprintf(")]}'\n\n[[\"wrb.fr\",null,\"[null,null,1,[\\\"fid-%d\\\"]]\"]]\n", n)
	case host == "geminiweb-pa.clients6.google.com":
		q := req.URL.Query()
		switch {
		case q.Has("CVER"):
			s.mu.Lock()
			s.openCalls++
			attempt := s.openCalls
			onOpen := s.onOpen
			s.mu.Unlock()
			if onOpen != nil {
				if st := onOpen(attempt); st != 0 && st != http.StatusOK {
					statusCode = st
					respBody = "unauthorized"
					break
				}
			}
			hdr.Set("X-HTTP-Session-Id", fmt.Sprintf("gsess-%d", attempt))
			respBody = "51\n[[0,[\"c\",\"sid-u\",\"\",8,14,30000]]]\n"
		case q.Get("TYPE") == "terminate":
		case q.Get("TYPE") == "xmlhttp":
			s.mu.Lock()
			s.generateCalls++
			attempt := s.generateCalls
			onGen := s.onGenerate
			s.mu.Unlock()
			if onGen != nil {
				respBody = onGen(attempt)
			}
		default:
			respBody = "8\n[1,1,0]\n"
		}
	}
	return &http.Response{
		StatusCode: statusCode, Header: hdr, Body: io.NopCloser(strings.NewReader(respBody)), Request: req,
	}, nil
}

func channelFrame(payload ...any) string {
	frame, _ := json.Marshal(payload)
	return strconvItoa(len(frame)) + "\n" + string(frame) + "\n"
}

func status16Frame() string {
	status := []any{[]any{[]any{16, "unauthenticated"}}}
	return channelFrame(
		[]any{1, map[string]any{"__sm__": map[string]any{"status": status}}},
		[]any{2, []any{"close"}},
	)
}

func bard1100Frame() string {
	status := []any{[]any{[]any{8, "unreadable", []any{[]any{"type.googleapis.com/assistant.boq.bard.application.BardErrorInfo", []any{1100}}}}}}
	return channelFrame(
		[]any{1, map[string]any{"__sm__": map[string]any{"status": status}}},
		[]any{2, []any{"close"}},
	)
}

func customMCPToolAndStatusFrame(status []any) string {
	toolPayload := make([]any, 25)
	toolPayload[24] = []any{[]any{"custom_mcp__app-1", "write_file"}}
	msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{[]any{nil, nil, nil, []any{nil, nil, nil, toolPayload}}}}}
	return channelFrame(
		[]any{1, []any{msg}},
		[]any{2, map[string]any{"__sm__": map[string]any{"status": status}}},
		[]any{3, []any{"close"}},
	)
}

func remyToolAndStatusFrame(status []any) string {
	toolPayload := make([]any, 7)
	prog := make([]any, 13)
	call := make([]any, 8)
	call[7] = []any{[]any{nil, "remy_tool"}}
	prog[12] = []any{call}
	toolPayload[6] = prog
	msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{[]any{nil, nil, nil, []any{nil, nil, nil, toolPayload}}}}}
	return channelFrame(
		[]any{1, []any{msg}},
		[]any{2, map[string]any{"__sm__": map[string]any{"status": status}}},
		[]any{3, []any{"close"}},
	)
}

func okGenerateFrame() string {
	root := make([]any, 43)
	root[1] = []any{"c_1", "r_1"}
	root[4] = []any{[]any{"rc_1", []any{"OK"}, nil, nil, nil, nil, nil, nil, []any{2}}}
	root[39] = "cf41b0e0dd7d53e5"
	root[42] = "4 Hydrogen"
	item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
	msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
	return channelFrame(
		[]any{1, []any{msg}},
		[]any{2, []any{[]any{nil, nil, nil, []any{}}}},
		[]any{3, []any{"close"}},
	)
}

func newLocalToolRetryClient(t *testing.T, stub *localToolRetryStub, refreshCalls *atomic.Int32) *Client {
	t.Helper()
	client, err := NewClient(AccountSource{
		ID:               "local-tool-retry",
		Cookies:          []Cookie{{Name: "__Secure-1PSID", Value: "v1", Domain: ".google.com", Path: "/", Secure: true}},
		DisableTelemetry: true,
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub.HttpClient = client.httpClient
	client.httpClient = stub
	client.SetRefresh(func(context.Context) ([]Cookie, error) {
		refreshCalls.Add(1)
		return []Cookie{{Name: "__Secure-1PSID", Value: "v2", Domain: ".google.com", Path: "/", Secure: true}}, nil
	})
	if err := client.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.SetLocalMCPApp(CustomApp{ID: "app-1", Name: "GeminiLocal"})
	return client
}

func primeUploadCache(t *testing.T, client *Client, stub *localToolRetryStub, file FileData) {
	t.Helper()
	stub.onGenerate = func(int) string { return okGenerateFrame() }
	if err := client.Stream(context.Background(), GenerateRequest{
		Prompt: "prime",
		Model:  "gemini-4-hydrogen-task-local",
		Files:  []FileData{file},
	}, func(Event) error { return nil }); err != nil {
		t.Fatalf("prime upload cache failed: %v", err)
	}
	stub.mu.Lock()
	stub.generateCalls = 0
	stub.openCalls = 0
	stub.mu.Unlock()
}

func TestLocalToolNoRestreamOnAuthError(t *testing.T) {
	t.Run("callback_called_channel_status_16", func(t *testing.T) {
		var refreshCalls atomic.Int32
		var toolCalled atomic.Bool
		stub := &localToolRetryStub{}
		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				toolCalled.Store(true)
				return status16Frame()
			}
			return okGenerateFrame()
		}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt:          "run tool",
			Model:           "gemini-4-hydrogen-task-local",
			LocalToolCalled: toolCalled.Load,
		}, func(Event) error { return nil })
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("err = %v, want 401 ProtocolError", err)
		}
		if stub.generateCalls != 1 || refreshCalls.Load() != 0 {
			t.Fatalf("generateCalls=%d refreshCalls=%d, want 1/0", stub.generateCalls, refreshCalls.Load())
		}
	})

	t.Run("callback_called_open_channel_401", func(t *testing.T) {
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{
			onOpen: func(attempt int) int {
				if attempt == 1 {
					return http.StatusUnauthorized
				}
				return http.StatusOK
			},
			onGenerate: func(int) string { return okGenerateFrame() },
		}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt:          "run tool",
			Model:           "gemini-4-hydrogen-task-local",
			LocalToolCalled: func() bool { return true },
		}, func(Event) error { return nil })
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("err = %v, want 401 ProtocolError", err)
		}
		if stub.openCalls != 1 || refreshCalls.Load() != 0 {
			t.Fatalf("openCalls=%d refreshCalls=%d, want 1/0", stub.openCalls, refreshCalls.Load())
		}
	})

	t.Run("event_mcp_tool_before_metadata_status_16", func(t *testing.T) {
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{}
		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				return customMCPToolAndStatusFrame([]any{[]any{[]any{16, "unauthenticated"}}})
			}
			return okGenerateFrame()
		}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt: "run tool",
			Model:  "gemini-4-hydrogen-task-local",
		}, func(Event) error { return nil })
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("err = %v, want 401 ProtocolError", err)
		}
		if stub.generateCalls != 1 || refreshCalls.Load() != 0 {
			t.Fatalf("generateCalls=%d refreshCalls=%d, want 1/0", stub.generateCalls, refreshCalls.Load())
		}
	})
}

func TestLocalToolNoRetryUploadCacheOn1100(t *testing.T) {
	file := FileData{Data: []byte("hello"), FileName: "a.txt", MimeType: "text/plain"}

	t.Run("callback_called", func(t *testing.T) {
		var refreshCalls atomic.Int32
		var toolCalled atomic.Bool
		stub := &localToolRetryStub{}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		primeUploadCache(t, client, stub, file)

		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				toolCalled.Store(true)
				return bard1100Frame()
			}
			return okGenerateFrame()
		}
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt:          "run tool",
			Model:           "gemini-4-hydrogen-task-local",
			Files:           []FileData{file},
			LocalToolCalled: toolCalled.Load,
		}, func(Event) error { return nil })
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Code != 1100 {
			t.Fatalf("err = %v, want ProtocolError 1100", err)
		}
		if stub.generateCalls != 1 || stub.uploads != 1 {
			t.Fatalf("generateCalls=%d uploads=%d, want 1/1", stub.generateCalls, stub.uploads)
		}
	})

	t.Run("event_mcp_tool_before_metadata", func(t *testing.T) {
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		primeUploadCache(t, client, stub, file)

		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				return customMCPToolAndStatusFrame([]any{[]any{[]any{8, "unreadable", []any{[]any{"type.googleapis.com/assistant.boq.bard.application.BardErrorInfo", []any{1100}}}}}})
			}
			return okGenerateFrame()
		}
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt: "run tool",
			Model:  "gemini-4-hydrogen-task-local",
			Files:  []FileData{file},
		}, func(Event) error { return nil })
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.Code != 1100 {
			t.Fatalf("err = %v, want ProtocolError 1100", err)
		}
		if stub.generateCalls != 1 || stub.uploads != 1 {
			t.Fatalf("generateCalls=%d uploads=%d, want 1/1", stub.generateCalls, stub.uploads)
		}
	})
}

func TestLocalToolStillRetriesBeforeToolCalled(t *testing.T) {
	t.Run("status_16_restreams", func(t *testing.T) {
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{}
		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				return status16Frame()
			}
			return okGenerateFrame()
		}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		var text strings.Builder
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt:          "hi",
			Model:           "gemini-4-hydrogen-task-local",
			LocalToolCalled: func() bool { return false },
		}, func(e Event) error {
			if e.Kind == EventText {
				text.WriteString(e.Delta)
			}
			return nil
		})
		if err != nil || text.String() != "OK" {
			t.Fatalf("text=%q err=%v, want OK/nil", text.String(), err)
		}
		if stub.generateCalls != 2 || refreshCalls.Load() != 1 {
			t.Fatalf("generateCalls=%d refreshCalls=%d, want 2/1", stub.generateCalls, refreshCalls.Load())
		}
	})

	t.Run("code_1100_reuploads", func(t *testing.T) {
		file := FileData{Data: []byte("hello"), FileName: "a.txt", MimeType: "text/plain"}
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		primeUploadCache(t, client, stub, file)

		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				return bard1100Frame()
			}
			return okGenerateFrame()
		}
		var text strings.Builder
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt:          "hi",
			Model:           "gemini-4-hydrogen-task-local",
			Files:           []FileData{file},
			LocalToolCalled: func() bool { return false },
		}, func(e Event) error {
			if e.Kind == EventText {
				text.WriteString(e.Delta)
			}
			return nil
		})
		if err != nil || text.String() != "OK" {
			t.Fatalf("text=%q err=%v, want OK/nil", text.String(), err)
		}
		if stub.generateCalls != 2 || stub.uploads != 2 {
			t.Fatalf("generateCalls=%d uploads=%d, want 2/2", stub.generateCalls, stub.uploads)
		}
	})

	t.Run("non_local_remy_progress_still_retries", func(t *testing.T) {
		file := FileData{Data: []byte("hello"), FileName: "a.txt", MimeType: "text/plain"}
		var refreshCalls atomic.Int32
		stub := &localToolRetryStub{}
		client := newLocalToolRetryClient(t, stub, &refreshCalls)
		primeUploadCache(t, client, stub, file)

		stub.onGenerate = func(attempt int) string {
			if attempt == 1 {
				return remyToolAndStatusFrame([]any{[]any{[]any{8, "unreadable", []any{[]any{"type.googleapis.com/assistant.boq.bard.application.BardErrorInfo", []any{1100}}}}}})
			}
			return okGenerateFrame()
		}
		var text strings.Builder
		err := client.Stream(context.Background(), GenerateRequest{
			Prompt: "hi",
			Model:  "gemini-4-hydrogen",
			Files:  []FileData{file},
		}, func(e Event) error {
			if e.Kind == EventText {
				text.WriteString(e.Delta)
			}
			return nil
		})
		if err != nil || text.String() != "OK" {
			t.Fatalf("text=%q err=%v, want OK/nil", text.String(), err)
		}
		if stub.generateCalls != 2 || stub.uploads != 2 {
			t.Fatalf("generateCalls=%d uploads=%d, want 2/2", stub.generateCalls, stub.uploads)
		}
	})
}
