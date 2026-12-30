package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

const enterpriseTestPage = `<script>window.WIZ_global_data={"SNlM0e":"test","oPEP7c":"member@example.test","iklPnb":"test-server","engineResourceDetails":{"projectNumber":"1234567890123456789"},"modelConfigInfo":{"resolvedModels":[{"modelId":"gemini-4-neon","displayName":"Gemini Neon"},{"displayName":"Auto"},{"modelId":"gemini-helium"},{"modelId":"gemini-helium"}]}}</script>`

type enterpriseHTTPStub struct {
	tls_client.HttpClient
	do func(*http.Request) (*http.Response, error)
}

func (s *enterpriseHTTPStub) Do(req *http.Request) (*http.Response, error) { return s.do(req) }

func enterpriseResponse(req *http.Request, body string) *http.Response {
	return &http.Response{Request: req, StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestEnterpriseRedirectAndCatalog(t *testing.T) {
	t.Setenv("GEMINI_ENTERPRISE_ACCOUNTS", "")
	cli, err := NewClient(AccountSource{ID: "work", AuthUser: 2, ExpectedEmail: "member@example.test", DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.CloseIdleConnections()
	var calls int
	stub := &enterpriseHTTPStub{HttpClient: cli.httpClient}
	cli.httpClient = stub
	stub.do = func(req *http.Request) (*http.Response, error) {
		calls++
		switch req.URL.String() {
		case geminiOrigin + "/u/2/app":
			resp := enterpriseResponse(req, "")
			resp.StatusCode = 302
			resp.Header.Set("Location", enterpriseOrigin+"/")
			return resp, nil
		case enterpriseOrigin + "/u/2/":
			return enterpriseResponse(req, enterpriseTestPage), nil
		default:
			t.Fatal("unexpected RPC during Enterprise init")
			return nil, nil
		}
	}
	if err := cli.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.FetchUsage(t.Context()); !errors.Is(err, ErrUsageUnavailable) {
		t.Fatalf("FetchUsage = %v", err)
	}
	def, err := cli.ResolveModel(DefaultModelID)
	if calls != 2 || cli.Tier() != "enterprise" || cli.Email() != "member@example.test" || len(cli.Models()) != 3 || err != nil || def.ID != "gemini-auto" || cli.bootstrap.enterprise.project != "1234567890123456789" {
		t.Fatalf("incorrect catalog: %v %v", cli.Models(), err)
	}
	if _, err := cli.ResolveModel("gemini-4-carbon"); err == nil {
		t.Fatal("model not offered by this account")
	}
	for _, bad := range []string{enterpriseOrigin + "/u/1/", enterpriseOrigin + "/?authuser=1", "https://enterprise.gemini.google.com.invalid/", "http://enterprise.gemini.google.com/"} {
		stub.do = func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "gemini.google.com" {
				t.Fatal("followed invalid redirect")
			}
			resp := enterpriseResponse(req, "")
			resp.StatusCode = 302
			resp.Header.Set("Location", bad)
			return resp, nil
		}
		if err := cli.Init(t.Context()); err == nil {
			t.Fatalf("accepted redirect %s", bad)
		}
	}
	t.Setenv("GEMINI_ENTERPRISE_ACCOUNTS", "work")
	stub.do = func(req *http.Request) (*http.Response, error) {
		return enterpriseResponse(req, strings.Replace(enterpriseTestPage, "member@", "other@", 1)), nil
	}
	if err := cli.Init(t.Context()); err == nil || cli.Email() != "member@example.test" {
		t.Fatal("cross-account replacement allowed")
	}
}

func TestEnterpriseMalformedPage(t *testing.T) {
	for _, field := range []string{"SNlM0e", "oPEP7c", "projectNumber", "resolvedModels"} {
		if _, err := parseEnterpriseBootstrap(strings.Replace(enterpriseTestPage, field, "-", 1)); err == nil {
			t.Fatal("accepted missing " + field)
		}
	}
}

func enterprisePollFrame(id int, text string) string {
	var m enterpriseMessage
	body := m.str(1, "model").field(2, m.field(10, m.str(3, text)))
	frame := m.field(3, m.field(1, m.field(12, body)))
	payload := fmt.Sprintf(`[[%d,["%s"]]]`, id, base64.StdEncoding.EncodeToString(frame))
	return fmt.Sprintf("%d\n%s", len(payload), payload)
}

func TestEnterprisePollRecovery(t *testing.T) {
	var sent int
	var events []Event
	stub := &enterpriseHTTPStub{}
	stub.do = func(req *http.Request) (*http.Response, error) {
		sent++
		if sent == 1 {
			return enterpriseResponse(req, enterprisePollFrame(1, "开始🌐")+"25\n[[2,["), nil
		}
		if sent != 2 || req.URL.Query().Get("AID") != "1" || len(events) != 1 {
			t.Fatal("poll failed to resume after first delta")
		}
		return enterpriseResponse(req, enterprisePollFrame(1, "开始🌐")+enterprisePollFrame(2, "完成")+"18\n[[3,[\"GgQSAggB\"]]]"), nil
	}
	c := &Client{httpClient: stub, cookies: map[string]Cookie{cookieKey(Cookie{Name: "SAPISID", Domain: ".google.com", Path: "/"}): {Value: "synthetic"}}}
	ch := enterpriseChannel{client: c, sid: "sid", session: "gs-id"}
	s := enterpriseStream{emit: func(e Event) error { events = append(events, e); return nil }}
	if err := ch.poll(t.Context(), &s); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].Snapshot != "开始🌐完成" || events[1].PrefixLength != 3 || events[2].Kind != EventDone {
		t.Fatalf("events %+v", events)
	}
}

// 公开 2+2 回包只保留答案和用量字段，去掉上下游任务标识。
// 来源 https://github.com/magpie-community/plugins/blob/main/packages/gemini-web/enterprise-http.test.mjs
func TestEnterpriseRecordedAnswer(t *testing.T) {
	var result string
	s := enterpriseStream{emit: func(e Event) error {
		if e.Kind == EventText {
			result += e.Delta
		}
		return nil
	}}
	const sample = "GiEKEGIOEgVSAxoBNAoFbW9kZWxqDUgAONkVWAGAAQAw2hU="
	if done, err := s.handle(json.RawMessage(`["` + sample + `"]`)); err != nil || done || result != "4" || s.usage == nil || s.usage.TotalTokens != 2778 {
		t.Fatalf("recorded reply %q usage %+v err %v", result, s.usage, err)
	}
	if done, err := s.handle(json.RawMessage(`["GgQSAggB"]`)); err != nil || !done {
		t.Fatal("missing completion", err)
	}
}

func TestEnterpriseCancelAndFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := new(enterpriseChannel).poll(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	s := enterpriseStream{emit: func(e Event) error { t.Errorf("unexpected visible event: %s", e.Kind); return nil }}
	for _, body := range []string{`["stop"]`, `["close"]`, `["@@@"]`, `[]`, `["AA=="]`} {
		if _, err := s.handle(json.RawMessage(body)); err == nil {
			t.Fatal("accepted malformed or incomplete stream")
		}
	}
	for _, code := range []int{401, 403, 429, 503} {
		_, err := s.handle(json.RawMessage(fmt.Sprintf(`{"__sm__":{"status":[[{"error":{"code":%d,"message":"private detail"}}]]}}`, code)))
		var pe *ProtocolError
		if !errors.As(err, &pe) || pe.HTTPStatus != code || strings.Contains(err.Error(), "private detail") || errors.Is(err, ErrSignedOut) != (code == 401) {
			t.Fatalf("unexpected status %d: %v", code, err)
		}
	}
	if _, err := s.apply(enterpriseFrame{Role: "model", Text: "Error: Agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.apply(enterpriseFrame{Role: "model", Text: " execution terminated due to error."}); err == nil {
		t.Fatal("accepted aborted generation")
	}
	if _, err := s.apply(enterpriseFrame{State: 9}); err == nil {
		t.Fatal("invalid task state")
	}
	for _, req := range []GenerateRequest{{Files: []FileData{{FileName: "x"}}}, {Feature: FeatureImage}, {Conversation: NewConversationStateFrom(ConversationSnapshot{CID: "consumer"})}, {Prompt: strings.Repeat("a", MaxPromptLength+1)}} {
		err := new(Client).streamEnterprise(t.Context(), Bootstrap{}, Model{}, req, nil)
		var pe *ProtocolError
		if !errors.As(err, &pe) || (pe.HTTPStatus != 400 && pe.HTTPStatus != 413) {
			t.Fatalf("unsupported request: %v", err)
		}
	}
}

func TestEnterpriseLongTextAndUsage(t *testing.T) {
	var last, summary string
	var usage *Usage
	s := enterpriseStream{emit: func(e Event) error {
		switch e.Kind {
		case EventText:
			last = e.Snapshot
		case EventThought:
			summary += e.Delta
		case EventMetadata:
			usage = e.Usage
		}
		return nil
	}}
	for _, f := range []enterpriseFrame{{State: 1}, {State: 2, Thought: "进"}, {Thought: "进度"}, {Role: "model", Narration: true, Text: "旁白"}, {Role: "user", Text: "原文"}} {
		if done, err := s.apply(f); done || err != nil {
			t.Fatalf("premature end: %v", err)
		}
	}
	chunk := strings.Repeat("长对话", 100)
	for range 1000 {
		if _, err := s.apply(enterpriseFrame{Role: "model", Text: chunk}); err != nil {
			t.Fatal(err)
		}
	}
	done, err := s.apply(enterpriseFrame{State: 1, Usage: &Usage{TotalTokens: 123}})
	if err != nil || !done || summary != "进度" || last != strings.Repeat(chunk, 1000) || usage == nil || usage.TotalTokens != 123 {
		t.Fatal("incorrect long output or usage")
	}
}
