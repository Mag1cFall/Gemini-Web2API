package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// 在 HTTP 边界模拟生成通道，实际执行解码、模型校验和关闭流程。
type branchCancelWire struct {
	*telemetryStubClient
	mismatch   bool
	terminated chan struct{}
	failSend   chan struct{}
	pollDone   <-chan struct{}
}

func (s *branchCancelWire) Do(req *http.Request) (*http.Response, error) {
	resp, err := s.telemetryStubClient.Do(req)
	if err != nil {
		return nil, err
	}
	switch req.URL.Query().Get("TYPE") {
	case "terminate":
		s.terminated <- struct{}{}
	case "":
		if s.failSend != nil && req.URL.Query().Has("SID") {
			// 先让长轮询拿到新 RID，再让初始发送失败；后续结束请求正常响应。
			select {
			case _, first := <-s.failSend:
				if first {
					resp.StatusCode = http.StatusUnauthorized
				}
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
	case "xmlhttp":
		s.pollDone = req.Context().Done()
		if err := resp.Body.Close(); err != nil {
			return nil, err
		}
		root := make([]any, 43)
		root[1] = []any{"c_test", "r_test"}
		root[4] = []any{[]any{"rc_1", []any{"OK"}, nil, nil, nil, nil, nil, nil, []any{2}}}
		root[20] = []any{"test-stop-token"}
		root[39] = "cf41b0e0dd7d53e5"
		root[42] = "4 Hydrogen"
		if s.mismatch {
			root[39] = "different-model"
		}
		item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
		msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
		frame, err := json.Marshal([]any{[]any{1, []any{msg}}, []any{2, []any{[]any{nil, nil, nil, []any{}}}}})
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf("%d\n%s\n", len(frame), frame)))
	}
	return resp, nil
}

func TestStreamBranchAndAbort(t *testing.T) {
	abort := errors.New("consumer stopped")
	for _, tc := range []struct {
		name      string
		req       GenerateRequest
		mismatch  bool
		emitErr   error
		sendFails bool
		wantErr   error
		wantStops int
	}{
		{name: "task branch", req: GenerateRequest{Feature: FeatureTask, Branch: true}, wantErr: ErrConversationLost},
		{name: "late task branch", req: GenerateRequest{Feature: FeatureTask, BeginContinuation: func(ConversationSnapshot, bool) (bool, error) { return true, nil }}, wantErr: ErrConversationLost},
		{name: "task admission", req: GenerateRequest{Feature: FeatureTask, BeginContinuation: func(_ ConversationSnapshot, allowBranch bool) (bool, error) {
			if allowBranch {
				return false, errors.New("task admission allowed branching")
			}
			return false, conversationLostError("Task 不支持从旧回答分支续接，请重建会话")
		}}, wantErr: ErrConversationLost},
		{name: "regular admission", req: GenerateRequest{BeginContinuation: func(_ ConversationSnapshot, allowBranch bool) (bool, error) {
			if !allowBranch {
				return false, errors.New("regular admission prohibited branching")
			}
			return true, nil
		}}},
		{name: "regular branch", req: GenerateRequest{Branch: true}},
		{name: "new turn mismatch", mismatch: true, wantErr: ErrModelMismatch, wantStops: 1},
		{name: "prior turn mismatch", req: GenerateRequest{Conversation: NewConversationStateFrom(ConversationSnapshot{CID: "c_test", RID: "r_test"})}, mismatch: true, wantErr: ErrModelMismatch},
		{name: "early consumer abort", emitErr: abort, wantErr: abort, wantStops: 1},
		{name: "send failure after RID", sendFails: true, emitErr: abort, wantErr: ErrSignedOut, wantStops: 1},
		{name: "send failure at interruption", sendFails: true, emitErr: ErrTransport, wantErr: ErrSignedOut},
		{name: "interruption", emitErr: fmt.Errorf("wrapped: %w", ErrTransport), wantErr: ErrTransport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(AccountSource{ID: "branch-test", DisableTelemetry: true, Cookies: []Cookie{{Name: "__Secure-1PSID", Value: "test", Domain: ".google.com", Path: "/", Secure: true}}}, "", false)
			if err != nil {
				t.Fatal(err)
			}
			wire := &branchCancelWire{
				telemetryStubClient: &telemetryStubClient{HttpClient: c.httpClient, sendDone: make(chan struct{})},
				mismatch:            tc.mismatch,
				terminated:          make(chan struct{}, 1),
			}
			if tc.sendFails {
				wire.failSend = make(chan struct{}, 1)
			}
			c.httpClient = wire
			if err := c.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			tc.req.Prompt = "hello"
			err = c.Stream(t.Context(), tc.req, func(e Event) error {
				if e.Kind == EventMetadata {
					if tc.sendFails {
						wire.failSend <- struct{}{}
						close(wire.failSend)
						select {
						case <-wire.pollDone:
						case <-time.After(3 * time.Second):
							t.Fatal("send failure did not cancel poll")
						}
					}
					return tc.emitErr
				}
				return nil
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Stream = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == ErrConversationLost {
				var pe *ProtocolError
				if !errors.As(err, &pe) || pe.HTTPStatus != 409 {
					t.Fatalf("expected HTTP 409, got %v", err)
				}
			}
			select {
			case <-wire.terminated:
			case <-time.After(3 * time.Second):
				t.Fatal("channel not terminated")
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			stops := 0
			for _, r := range wire.requests {
				u, err := url.Parse(r.URL)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantErr == ErrConversationLost && (u.Query().Get("TYPE") == "xmlhttp" || strings.Contains(string(r.Body), "count=2")) {
					t.Fatal("sent task branch")
				}
				if u.Query().Get("rpcids") == "NkpXw" {
					stops++
					form, err := url.ParseQuery(string(r.Body))
					if err != nil {
						t.Fatal(err)
					}
					for _, part := range []string{"c_test", "r_test", "test-stop-token"} {
						if !strings.Contains(form.Get("f.req"), part) {
							t.Errorf("stop RPC missing %q", part)
						}
					}
				}
			}
			if stops != tc.wantStops {
				t.Errorf("stop RPCs = %d, want %d", stops, tc.wantStops)
			}
		})
	}
}
