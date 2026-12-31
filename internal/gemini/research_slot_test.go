package gemini

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type completeTurnHTTP struct {
	tls_client.HttpClient
}

func (completeTurnHTTP) Do(req *http.Request) (*http.Response, error) {
	cand := make([]any, 13)
	cand[0] = "rc_done"
	cand[1] = []any{"done"}
	cand[8] = []any{2}
	turn := []any{
		[]any{"c_1", "r_1"}, nil,
		[]any{nil, nil, nil, nil, "hash_1"},
		[]any{[]any{cand}},
	}
	inner, _ := json.Marshal([]any{[]any{turn}})
	rec, _ := json.Marshal([]any{[]any{"wrb.fr", "hNvQHb", string(inner)}})
	body := ")]}'\n\n" + strconv.Itoa(len(rec)+1) + "\n" + string(rec) + "\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// TestAwaitTurnAfterSlotYield 验证请求槽已被首事件等待让出时轮询不再释放，账号仍只有一个请求槽
func TestAwaitTurnAfterSlotYield(t *testing.T) {
	client, err := NewClient(AccountSource{Concurrency: 1}, "", false)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatalf("AcquireRequest failed: %v", err)
	}
	release()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = WithSlotYieldController(ctx, func() (func(), bool) {
		return func() {}, true
	})
	if err := client.awaitTurn(ctx, NewConversationState(), nil, Model{ID: "gemini-video"}, 0, true, nil, nil, func(Event) error { return nil }); err == nil {
		t.Fatal("expected context canceled error")
	}
	if _, ok := client.TryAcquireRequest(); !ok {
		t.Fatal("the yielded request slot should be free for other requests")
	}
	if _, ok := client.TryAcquireRequest(); ok {
		t.Fatal("the account should still have exactly one request slot")
	}
}

// TestAwaitTurnKeepsHeldSlot 验证调用方持有请求槽且轮询正常结束时返回前重新占用并调用恢复函数，请求结束后请求槽空闲
func TestAwaitTurnKeepsHeldSlot(t *testing.T) {
	prev := turnPollInterval
	turnPollInterval = time.Millisecond
	defer func() { turnPollInterval = prev }()

	client, err := NewClient(AccountSource{Concurrency: 1}, "", false)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	client.httpClient = completeTurnHTTP{client.httpClient}
	client.bootstrap = &Bootstrap{SNlM0e: "at", BL: "bl", FSID: "sid", Language: "en"}
	release, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatalf("AcquireRequest failed: %v", err)
	}

	restored := false
	ctx := WithSlotYieldController(context.Background(), func() (func(), bool) {
		return func() { restored = true }, false
	})
	state := NewConversationStateFrom(ConversationSnapshot{CID: "c_1", RID: "r_1"})
	if err := client.awaitTurn(ctx, state, nil, Model{ID: "gemini-video"}, 0, true, nil, nil, func(Event) error { return nil }); err != nil {
		t.Fatalf("awaitTurn failed: %v", err)
	}
	if !restored {
		t.Fatal("the yield controller should be restored so the request releases its slot when it ends")
	}
	if _, ok := client.TryAcquireRequest(); ok {
		t.Fatal("the request should hold its slot again after polling")
	}
	release()
	if _, ok := client.TryAcquireRequest(); !ok {
		t.Fatal("the slot should be free after the request ends")
	}
}

// TestAwaitTurnCancelDoesNotReacquireSlot 验证单账号并发 1 下研究让出槽、普通请求占槽时取消研究：研究协程在普通请求结束前退出，普通请求仍独占槽，它结束后第三个请求恰好取得一个槽
func TestAwaitTurnCancelDoesNotReacquireSlot(t *testing.T) {
	prev := turnPollInterval
	turnPollInterval = time.Hour
	defer func() { turnPollInterval = prev }()

	client, err := NewClient(AccountSource{Concurrency: 1}, "", false)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	releaseResearch, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatalf("AcquireRequest research failed: %v", err)
	}

	yielded := make(chan struct{})
	released := false
	ctx, cancel := context.WithCancel(context.Background())
	ctx = WithSlotYieldController(ctx, func() (func(), bool) {
		released = true
		close(yielded)
		return func() { released = false }, false
	})

	done := make(chan error, 1)
	go func() {
		defer func() {
			if !released {
				releaseResearch()
			}
		}()
		done <- client.awaitTurn(ctx, NewConversationStateFrom(ConversationSnapshot{CID: "c_1", RID: "r_1"}), nil, Model{ID: "gemini-deep-research"}, 0, true, nil, nil, func(Event) error { return nil })
	}()

	<-yielded
	// 等待 awaitTurn 释放槽后由普通请求占槽
	releaseNormal, err := client.AcquireRequest(context.Background())
	if err != nil {
		t.Fatalf("AcquireRequest normal failed: %v", err)
	}
	// 取消研究请求：协程必须在普通请求释放槽之前退出
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context canceled error from awaitTurn")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled awaitTurn blocked waiting to reacquire request slot")
	}
	// 普通请求仍独占唯一请求槽
	if _, ok := client.TryAcquireRequest(); ok {
		t.Fatal("normal request should still hold exclusive access to the slot")
	}
	// 普通请求结束后第三个请求恰好取得一个槽
	releaseNormal()
	releaseThird, ok := client.TryAcquireRequest()
	if !ok {
		t.Fatal("third request should acquire the slot after normal request finishes")
	}
	if _, ok := client.TryAcquireRequest(); ok {
		t.Fatal("account should still have exactly one request slot")
	}
	releaseThird()
}
