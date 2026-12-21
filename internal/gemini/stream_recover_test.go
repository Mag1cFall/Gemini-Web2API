package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type interruptedRecoverStub struct {
	tls_client.HttpClient
	mu           sync.Mutex
	catalogCalls int
	turnFrame    func() []any
	catalogName  string
}

func (s *interruptedRecoverStub) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	hdr := make(http.Header)
	host := req.URL.Hostname()
	var body string
	switch {
	case host == "geminiweb-pa.clients6.google.com":
		q := req.URL.Query()
		switch {
		case q.Has("CVER"):
			hdr.Set("X-HTTP-Session-Id", "gsess-rec")
			body = "51\n[[0,[\"c\",\"sid-rec\",\"\",8,14,30000]]]\n"
		case q.Get("TYPE") == "terminate":
		case q.Get("TYPE") == "xmlhttp":
			// 发出 CID/RID 与 close 帧但没有完成的候选，模拟生成流中断
			root := make([]any, 43)
			root[1] = []any{"c_rec", "r_rec"}
			root[39] = "h-neon"
			root[42] = "4 Neon"
			item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
			msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
			frame, _ := json.Marshal([]any{[]any{1, []any{msg}}, []any{2, []any{"close"}}})
			body = strconv.Itoa(len(frame)) + "\n" + string(frame) + "\n"
		}
	case strings.Contains(req.URL.Path, "/batchexecute"):
		rpc := req.URL.Query().Get("rpcids")
		switch rpc {
		case "hNvQHb":
			inner, _ := json.Marshal(s.turnFrame())
			rec, _ := json.Marshal([]any{[]any{"wrb.fr", "hNvQHb", string(inner)}})
			body = ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
		case "otAQ7b":
			s.mu.Lock()
			s.catalogCalls++
			name := s.catalogName
			s.mu.Unlock()
			row := make([]any, 18)
			row[0], row[4], row[11], row[17] = "h-neon", 4, name, 4
			cat := make([]any, 16)
			cat[0], cat[15] = 4, []any{row}
			enc, _ := json.Marshal(cat)
			rec, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(enc)}})
			body = ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
		default:
			rec, _ := json.Marshal([]any{[]any{"wrb.fr", rpc, "[]"}})
			body = ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestStreamInterruptedPreservesDecodedError(t *testing.T) {
	prev := turnPollInterval
	turnPollInterval = time.Millisecond
	defer func() { turnPollInterval = prev }()

	client, err := NewClient(AccountSource{ID: "acc-rec", Concurrency: 1}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	stub := &interruptedRecoverStub{
		HttpClient: client.httpClient,
		turnFrame: func() []any {
			cand := make([]any, 13)
			cand[0] = "rc_1"
			cand[1] = []any{"action"}
			cand[8] = []any{2}
			rich := make([]any, 35)
			rich[34] = []any{[]any{[]any{"http://googleusercontent.com/action_card_content/abc"}, map[string]any{"154": []any{nil, "LocalProbeMCP", "Allow write?"}}}}
			cand[12] = rich
			turn := []any{
				[]any{"c_rec", "r_rec"}, nil,
				[]any{nil, nil, nil, nil, "h-neon"},
				[]any{[]any{cand}},
			}
			return []any{[]any{turn}}
		},
	}
	client.httpClient = stub
	client.bootstrap = &Bootstrap{
		SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en",
		Catalog: ModelCatalog{
			models:       []Model{{ID: "gemini-4-neon", DisplayName: "4 Neon", ServedNames: []string{"4 Neon"}, Hash: "h-neon", Mode: 4, Default: true}},
			lookup:       map[string]int{"gemini-4-neon": 0},
			defaultIndex: 0,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := client.AcquireRequest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = client.Stream(ctx, GenerateRequest{Prompt: "hi", Model: "gemini-4-neon"}, func(e Event) error {
		if e.Kind == EventError && e.Err != nil {
			return e.Err
		}
		return nil
	})
	var protoErr *ProtocolError
	if !errors.As(err, &protoErr) || protoErr.HTTPStatus != 409 {
		t.Fatalf("expected HTTP 409 confirm card error preserved after stream interruption, got %v", err)
	}
}

func TestRenamedToUpdatesBootstrapCatalog(t *testing.T) {
	client, err := NewClient(AccountSource{ID: "acc-rename", Concurrency: 1}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	stub := &interruptedRecoverStub{
		HttpClient:  client.httpClient,
		catalogName: "4 Neon New",
	}
	client.httpClient = stub
	boot := Bootstrap{
		SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en",
		Catalog: ModelCatalog{
			models:       []Model{{ID: "gemini-4-neon", DisplayName: "4 Neon", ServedNames: []string{"4 Neon"}, Hash: "h-neon", Mode: 4, Default: true, Position: "chat/4"}},
			lookup:       map[string]int{"gemini-4-neon": 0},
			defaultIndex: 0,
		},
	}
	client.bootstrap = &boot
	client.ObserveCatalog()
	model := boot.Catalog.models[0]
	if !client.renamedTo(context.Background(), boot, model, "4 Neon New") {
		t.Fatal("expected renamedTo to confirm rename")
	}
	resolved, err := client.ResolveModel("gemini-4-neon")
	if err != nil {
		t.Fatalf("expected old model ID to remain resolvable or mapped after rename: %v", err)
	}
	if !resolved.ServedBy(EventMetadataData{ModelHash: "h-neon", ModelName: "4 Neon New"}) {
		t.Fatalf("bootstrap catalog not updated after rename; ServedNames=%v", resolved.ServedNames)
	}
	if stub.catalogCalls != 1 {
		t.Fatalf("expected 1 catalog fetch, got %d", stub.catalogCalls)
	}
	guard := newModelGuard(resolved, func(Event) error { return nil })
	guard.renamed = func(name string) bool { return client.renamedTo(context.Background(), *client.bootstrap, resolved, name) }
	if err := guard.Emit(Event{Kind: EventMetadata, Metadata: &EventMetadataData{ModelHash: "h-neon", ModelName: "4 Neon New"}}); err != nil {
		t.Fatalf("second request should match updated catalog without error: %v", err)
	}
	if stub.catalogCalls != 1 {
		t.Fatalf("expected second request not to refetch catalog, got %d fetches", stub.catalogCalls)
	}
}
