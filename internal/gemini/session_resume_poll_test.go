package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type pollStubHTTP struct {
	tls_client.HttpClient
	mu    sync.Mutex
	polls int
	frame func(poll int) []any
}

func (s *pollStubHTTP) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	s.mu.Lock()
	s.polls++
	n := s.polls
	s.mu.Unlock()

	inner, _ := json.Marshal(s.frame(n))
	rec, _ := json.Marshal([]any{[]any{"wrb.fr", "hNvQHb", string(inner)}})
	body := ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// TestAwaitTurnStopsOnStalledNonCompletePhase 回归验证后台无限轮询修复：
// 当 hNvQHb 持续返回未完成状态且内容连续 turnStallPolls 次无变化时，普通 Chat 恢复必须终止而非无限轮询。
func TestAwaitTurnStopsOnStalledNonCompletePhase(t *testing.T) {
	prevInterval := turnPollInterval
	prevStall := turnStallPolls
	turnPollInterval = time.Millisecond
	turnStallPolls = 3
	defer func() {
		turnPollInterval = prevInterval
		turnStallPolls = prevStall
	}()

	client, err := NewClient(AccountSource{ID: "acc-stall", Concurrency: 1}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &pollStubHTTP{
		HttpClient: client.httpClient,
		frame: func(poll int) []any {
			cand := make([]any, 13)
			cand[0] = "rc_stuck"
			cand[1] = []any{"partial answer"}
			cand[8] = []any{1} // PhaseStreaming (未完成)
			turn := []any{
				[]any{"c_stall", "r_stall"}, nil,
				[]any{nil, nil, nil, nil, "h-neon"},
				[]any{[]any{cand}},
			}
			return []any{[]any{turn}}
		},
	}
	client.httpClient = stub
	client.bootstrap = &Bootstrap{SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en"}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := client.AcquireRequest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	state := NewConversationStateFrom(ConversationSnapshot{CID: "c_stall", RID: "r_stall"})
	err = client.awaitTurn(ctx, state, nil, Model{ID: "gemini-4-neon"}, 0, false, nil, nil, func(Event) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected error when non-complete turn stalls indefinitely")
	}
	if stub.polls != 3 {
		t.Fatalf("expected awaitTurn to stop after %d stagnant polls, got %d polls", 3, stub.polls)
	}
}

// TestAwaitTurnStopsOnTerminalFailurePhase 验证 phase > PhaseComplete 时立即退出轮询，不再死等。
func TestAwaitTurnStopsOnTerminalFailurePhase(t *testing.T) {
	prevInterval := turnPollInterval
	turnPollInterval = time.Millisecond
	defer func() { turnPollInterval = prevInterval }()

	client, err := NewClient(AccountSource{ID: "acc-term", Concurrency: 1}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &pollStubHTTP{
		HttpClient: client.httpClient,
		frame: func(poll int) []any {
			cand := make([]any, 13)
			cand[0] = "rc_term"
			cand[1] = []any{""}
			cand[8] = []any{3} // 终态非完成（> PhaseComplete）
			turn := []any{
				[]any{"c_term", "r_term"}, nil,
				[]any{nil, nil, nil, nil, "h-neon"},
				[]any{[]any{cand}},
			}
			return []any{[]any{turn}}
		},
	}
	client.httpClient = stub
	client.bootstrap = &Bootstrap{SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en"}

	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	state := NewConversationStateFrom(ConversationSnapshot{CID: "c_term", RID: "r_term"})
	err = client.awaitTurn(context.Background(), state, nil, Model{ID: "gemini-4-neon"}, 0, false, nil, nil, func(Event) error { return nil })
	if err == nil {
		t.Fatal("expected terminal non-complete phase to return error")
	}
	if stub.polls != 1 {
		t.Fatalf("expected immediate exit on poll 1, got %d polls", stub.polls)
	}
}

// TestAwaitTurnRespectsMaxWaitTimeout 验证即使快照每轮变化，普通恢复轮询也严格受 turnPollMaxWait 硬上限约束。
func TestAwaitTurnRespectsMaxWaitTimeout(t *testing.T) {
	prevInterval := turnPollInterval
	prevMaxWait := turnPollMaxWait
	turnPollInterval = 10 * time.Millisecond
	turnPollMaxWait = 45 * time.Millisecond
	defer func() {
		turnPollInterval = prevInterval
		turnPollMaxWait = prevMaxWait
	}()

	client, err := NewClient(AccountSource{ID: "acc-maxwait", Concurrency: 1}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &pollStubHTTP{
		HttpClient: client.httpClient,
		frame: func(poll int) []any {
			cand := make([]any, 13)
			cand[0] = "rc_grow"
			cand[1] = []any{"chunk-" + strconv.Itoa(poll)}
			cand[8] = []any{1}
			turn := []any{
				[]any{"c_grow", "r_grow"}, nil,
				[]any{nil, nil, nil, nil, "h-neon"},
				[]any{[]any{cand}},
			}
			return []any{[]any{turn}}
		},
	}
	client.httpClient = stub
	client.bootstrap = &Bootstrap{SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en"}

	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	started := time.Now()
	state := NewConversationStateFrom(ConversationSnapshot{CID: "c_grow", RID: "r_grow"})
	err = client.awaitTurn(context.Background(), state, nil, Model{ID: "gemini-4-neon"}, 0, false, nil, nil, func(Event) error { return nil })
	if err == nil {
		t.Fatal("expected timeout error after turnPollMaxWait")
	}
	if time.Since(started) > time.Second {
		t.Fatalf("awaitTurn exceeded expected hard timeout bound: %v", time.Since(started))
	}
}

type orderCheckStubHTTP struct {
	tls_client.HttpClient
	mu          sync.Mutex
	events      []string
	sendOfsList []string
	terminate   chan struct{}
}

func (s *orderCheckStubHTTP) Do(req *http.Request) (*http.Response, error) {
	var rawBody []byte
	if req.Body != nil {
		rawBody, _ = io.ReadAll(req.Body)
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
			hdr.Set("X-HTTP-Session-Id", "gsess-order")
			body = "51\n[[0,[\"c\",\"sid-order\",\"\",8,14,30000]]]\n"
		case q.Get("TYPE") == "terminate":
			s.mu.Lock()
			s.events = append(s.events, "terminate")
			s.mu.Unlock()
			select {
			case <-s.terminate:
			default:
				close(s.terminate)
			}
		case q.Get("TYPE") == "xmlhttp":
			root := make([]any, 43)
			root[1] = []any{"c_ord", "r_ord"}
			root[39] = "h-neon"
			root[42] = "4 Neon"
			item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
			msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
			frame, _ := json.Marshal([]any{[]any{1, []any{msg}}, []any{2, []any{"close"}}})
			body = strconv.Itoa(len(frame)) + "\n" + string(frame) + "\n"
		case req.Method == http.MethodPost && len(rawBody) > 0:
			vals, _ := url.ParseQuery(string(rawBody))
			if vals.Get("count") != "" && vals.Get("ofs") != "" {
				s.mu.Lock()
				s.sendOfsList = append(s.sendOfsList, vals.Get("count")+":"+vals.Get("ofs"))
				s.mu.Unlock()
			}
		}
	case strings.Contains(req.URL.Path, "/batchexecute"):
		rpc := req.URL.Query().Get("rpcids")
		if rpc == "hNvQHb" {
			s.mu.Lock()
			s.events = append(s.events, "hNvQHb")
			s.mu.Unlock()
			cand := make([]any, 13)
			cand[0] = "rc_ord"
			cand[1] = []any{"recovered ok"}
			cand[8] = []any{2}
			turn := []any{[]any{"c_ord", "r_ord"}, nil, []any{nil, nil, nil, nil, "h-neon"}, []any{[]any{cand}}}
			inner, _ := json.Marshal([]any{[]any{turn}})
			rec, _ := json.Marshal([]any{[]any{"wrb.fr", "hNvQHb", string(inner)}})
			body = ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// TestStreamInterruptedDoesNotTerminateBeforeRecovery 验证流中断进入 awaitTurn 恢复时不会抢先发送 TYPE=terminate 掐死服务端生成，同时验证初始上行按 ofs=0 -> ofs=1 拆分发送。
func TestStreamInterruptedDoesNotTerminateBeforeRecovery(t *testing.T) {
	prev := turnPollInterval
	turnPollInterval = time.Millisecond
	defer func() { turnPollInterval = prev }()

	client, err := NewClient(AccountSource{ID: "acc-ord", Concurrency: 1}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	stub := &orderCheckStubHTTP{
		HttpClient: client.httpClient,
		terminate:  make(chan struct{}),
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

	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	var text strings.Builder
	if err := client.Stream(context.Background(), GenerateRequest{Prompt: "hello", Model: "gemini-4-neon"}, func(ev Event) error {
		if ev.Kind == EventText {
			text.WriteString(ev.Delta)
		}
		return nil
	}); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if text.String() != "recovered ok" {
		t.Fatalf("expected recovered text, got %q", text.String())
	}

	select {
	case <-stub.terminate:
	case <-time.After(time.Second):
		t.Fatal("expected terminate to be called after recovery")
	}

	stub.mu.Lock()
	events := append([]string(nil), stub.events...)
	sends := append([]string(nil), stub.sendOfsList...)
	stub.mu.Unlock()
	if len(events) < 2 || events[0] != "hNvQHb" || events[1] != "terminate" {
		t.Fatalf("expected hNvQHb BEFORE terminate, got sequence %v", events)
	}
	if len(sends) < 2 || sends[0] != "1:0" || sends[1] != "1:1" {
		t.Fatalf("expected split initial WebChannel sends [1:0 1:1], got %v", sends)
	}
}

type failingReader struct {
	prefix []byte
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	return 0, r.err
}

type aidResumeStubHTTP struct {
	tls_client.HttpClient
	mu   sync.Mutex
	aids []string
}

func (s *aidResumeStubHTTP) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	hdr := make(http.Header)
	q := req.URL.Query()
	switch {
	case q.Has("CVER"):
		hdr.Set("X-HTTP-Session-Id", "gsess-aid")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader("51\n[[0,[\"c\",\"sid-aid\",\"\",8,14,30000]]]\n")),
			Request:    req,
		}, nil
	case q.Get("TYPE") == "xmlhttp":
		aid := q.Get("AID")
		s.mu.Lock()
		s.aids = append(s.aids, aid)
		attempt := len(s.aids)
		s.mu.Unlock()

		if attempt == 1 {
			cand := make([]any, 13)
			cand[0] = "rc_aid"
			cand[1] = []any{"hello "}
			cand[8] = []any{1}
			root := make([]any, 43)
			root[1] = []any{"c_aid", "r_aid"}
			root[4] = []any{cand}
			root[39] = "h-neon"
			root[42] = "4 Neon"
			item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
			msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
			frame, _ := json.Marshal([]any{[]any{1, []any{msg}}})
			prefix := strconv.Itoa(len(frame)) + "\n" + string(frame) + "\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(&failingReader{prefix: []byte(prefix), err: errors.New("connection reset by peer")}),
				Request:    req,
			}, nil
		}

		cand := make([]any, 13)
		cand[0] = "rc_aid"
		cand[1] = []any{"hello world"}
		cand[8] = []any{2}
		root := make([]any, 43)
		root[1] = []any{"c_aid", "r_aid"}
		root[4] = []any{cand}
		root[25] = "cont_token"
		root[39] = "h-neon"
		root[42] = "4 Neon"
		item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
		msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
		frame, _ := json.Marshal([]any{[]any{2, []any{msg}}})
		body := strconv.Itoa(len(frame)) + "\n" + string(frame) + "\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	default:
		return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	}
}

// TestChannelRecordsAutoResumesByAID 验证 WebChannel 长轮询在遭遇传输闪断时自动以最新 AID 重连续传。
func TestChannelRecordsAutoResumesByAID(t *testing.T) {
	prevDelay := channelResumeBaseDelay
	channelResumeBaseDelay = time.Millisecond
	defer func() { channelResumeBaseDelay = prevDelay }()

	client, err := NewClient(AccountSource{ID: "acc-aid", Concurrency: 1}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &aidResumeStubHTTP{HttpClient: client.httpClient}
	client.httpClient = stub
	client.bootstrap = &Bootstrap{
		SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en",
		Catalog: ModelCatalog{
			models:       []Model{{ID: "gemini-4-neon", DisplayName: "4 Neon", ServedNames: []string{"4 Neon"}, Hash: "h-neon", Mode: 4, Default: true}},
			lookup:       map[string]int{"gemini-4-neon": 0},
			defaultIndex: 0,
		},
	}

	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	var text strings.Builder
	if err := client.Stream(context.Background(), GenerateRequest{Prompt: "hi", Model: "gemini-4-neon"}, func(ev Event) error {
		if ev.Kind == EventText {
			text.WriteString(ev.Delta)
		}
		return nil
	}); err != nil {
		t.Fatalf("Stream with AID resume failed: %v", err)
	}
	if text.String() != "hello world" {
		t.Fatalf("expected full resumed text 'hello world', got %q", text.String())
	}
	stub.mu.Lock()
	aids := append([]string(nil), stub.aids...)
	stub.mu.Unlock()
	if len(aids) != 2 || aids[0] != "0" || aids[1] != "1" {
		t.Fatalf("expected AID sequence [0 1], got %v", aids)
	}
}
