package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

// streamUploadStub 模拟完整的 Init、附件上传、ProcessFile 与 processSession 生成流，验证上传去重、缓存、MIME 隔离与 1100 失效重传
type streamUploadStub struct {
	tls_client.HttpClient
	mu            sync.Mutex
	uploads       int
	processCalls  int
	generateCalls int
	failGen1100   map[int]bool
}

func (s *streamUploadStub) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	hdr := make(http.Header)
	host := req.URL.Hostname()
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
			cat := make([]any, 16)
			cat[0], cat[15] = 1, []any{row}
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
			hdr.Set("X-HTTP-Session-Id", "gsess-u")
			respBody = "51\n[[0,[\"c\",\"sid-u\",\"\",8,14,30000]]]\n"
		case q.Get("TYPE") == "terminate":
		case q.Get("TYPE") == "xmlhttp":
			s.mu.Lock()
			s.generateCalls++
			gen := s.generateCalls
			want1100 := s.failGen1100[gen]
			s.mu.Unlock()
			if want1100 {
				status := []any{[]any{[]any{8, "unreadable", []any{[]any{"type.googleapis.com/assistant.boq.bard.application.BardErrorInfo", []any{1100}}}}}}
				frame, _ := json.Marshal([]any{[]any{1, map[string]any{"__sm__": map[string]any{"status": status}}}, []any{2, []any{"close"}}})
				respBody = strconvItoa(len(frame)) + "\n" + string(frame) + "\n"
			} else {
				root := make([]any, 43)
				root[1] = []any{"c_1", "r_1"}
				root[4] = []any{[]any{"rc_1", []any{"OK"}, nil, nil, nil, nil, nil, nil, []any{2}}}
				root[39] = "cf41b0e0dd7d53e5"
				root[42] = "4 Hydrogen"
				item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
				msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
				frame, _ := json.Marshal([]any{[]any{1, []any{msg}}, []any{2, []any{[]any{nil, nil, nil, []any{}}}}, []any{3, []any{"close"}}})
				respBody = strconvItoa(len(frame)) + "\n" + string(frame) + "\n"
			}
		default:
			respBody = "8\n[1,1,0]\n"
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(respBody)), Request: req,
	}, nil
}

// TestClientStreamUploadDedupCacheMIMEAnd1100Recovery 通过完整 Client.Stream 链路验证同请求去重、跨请求缓存、同字节不同 MIME 隔离与 1100 缓存失效重传
func TestClientStreamUploadDedupCacheMIMEAnd1100Recovery(t *testing.T) {
	client, err := NewClient(AccountSource{
		ID:               "upload-e2e",
		Cookies:          []Cookie{{Name: "__Secure-1PSID", Value: "v1", Domain: ".google.com", Path: "/", Secure: true}},
		DisableTelemetry: true,
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &streamUploadStub{
		HttpClient:  client.httpClient,
		failGen1100: map[int]bool{4: true, 6: true, 7: true},
	}
	client.httpClient = stub
	if err := client.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	payload := []byte(`{"k":"v"}`)
	// 1. 同请求两份相同字节、相同 MIME 去重为 1 次上传
	req1 := GenerateRequest{
		Prompt: "hi",
		Files: []FileData{
			{Data: payload, FileName: "a.txt", MimeType: "text/plain"},
			{Data: payload, FileName: "a.txt", MimeType: "text/plain"},
		},
	}
	if err := client.Stream(context.Background(), req1, func(Event) error { return nil }); err != nil {
		t.Fatalf("req1 err = %v", err)
	}
	if stub.uploads != 1 || stub.processCalls != 1 {
		t.Fatalf("after req1: uploads=%d process=%d, want 1/1", stub.uploads, stub.processCalls)
	}

	// 2. 跨请求同字节同 MIME 命中缓存（0 次新上传）
	if err := client.Stream(context.Background(), req1, func(Event) error { return nil }); err != nil {
		t.Fatalf("req2 err = %v", err)
	}
	if stub.uploads != 1 || stub.processCalls != 1 {
		t.Fatalf("after req2 cache hit: uploads=%d process=%d, want 1/1", stub.uploads, stub.processCalls)
	}

	// 3. 同字节但 MIME 为 application/json 不复用 text/plain 缓存
	reqJSON := GenerateRequest{
		Prompt: "hi",
		Files:  []FileData{{Data: payload, FileName: "a.json", MimeType: "application/json"}},
	}
	if err := client.Stream(context.Background(), reqJSON, func(Event) error { return nil }); err != nil {
		t.Fatalf("reqJSON err = %v", err)
	}
	if stub.uploads != 2 || stub.processCalls != 2 {
		t.Fatalf("after distinct MIME: uploads=%d process=%d, want 2/2", stub.uploads, stub.processCalls)
	}

	// 4. 命中缓存后生成流第 4 次返回 1100 -> 清除缓存、重传一次并在第 5 次成功
	var text strings.Builder
	err = client.Stream(context.Background(), req1, func(e Event) error {
		if e.Kind == EventText {
			text.WriteString(e.Delta)
		}
		return nil
	})
	if err != nil || text.String() != "OK" {
		t.Fatalf("1100 recovery: text=%q err=%v", text.String(), err)
	}
	if stub.uploads != 3 || stub.generateCalls != 5 {
		t.Fatalf("after 1100 recovery: uploads=%d want 3, gen=%d want 5", stub.uploads, stub.generateCalls)
	}

	// 5. 缓存命中后第 6/7 次连续返回 1100 -> 仅重试一次并返回 1100 错误
	err = client.Stream(context.Background(), req1, func(Event) error { return nil })
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.Code != 1100 {
		t.Fatalf("persistent 1100 err = %v, want ProtocolError 1100", err)
	}
	if stub.uploads != 4 {
		t.Fatalf("after persistent 1100: uploads=%d, want 4", stub.uploads)
	}
}
