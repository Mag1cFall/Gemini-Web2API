package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
)

func TestAttemptSuccessPreservesCooldownSetAfterStart(t *testing.T) {
	ctx := context.Background()
	pool := balancer.NewAccountPool(2*time.Minute, time.Hour)
	client, err := gemini.NewClient(gemini.AccountSource{ID: "a", Concurrency: 1, DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	pool.Add(client, "a")
	release, ok := client.TryAcquireRequest()
	if !ok {
		t.Fatal("expected an available slot")
	}
	ready, finish := make(chan struct{}), make(chan struct{})
	attempt := startAttempt(ctx, pool, &outputGate{}, client, "a", release, false, false,
		func(context.Context, *gemini.Client, string, func(gemini.Event) error) (generationResult, error) {
			close(ready)
			<-finish
			return generationResult{}, nil
		}, nil, "")
	<-ready
	// Windows may report the same timestamp for both ordered operations.
	for !time.Now().After(attempt.started) {
		time.Sleep(time.Millisecond)
	}
	pool.ReportFailure("a", "", &gemini.ProtocolError{HTTPStatus: http.StatusTooManyRequests, Retryable: true, Message: "rate limit"})
	before := pool.RetryAfter(ctx, "")
	close(finish)
	<-attempt.done
	attempt.rethrow()
	after := pool.RetryAfter(ctx, "")
	if before.IsZero() || !after.Equal(before) {
		t.Fatalf("newer cooldown must survive: attempt=%v, before=%v, after=%v", attempt.started, before, after)
	}
}

func TestRecoveryWindowUsesConfiguredCooldownWithMinimum(t *testing.T) {
	for _, tc := range []struct{ cooldown, want time.Duration }{
		{15 * time.Second, time.Minute},
		{2 * time.Minute, 2 * time.Minute},
	} {
		if got := recoveryWindow(balancer.NewAccountPool(tc.cooldown, time.Hour)); got != tc.want {
			t.Errorf("cooldown %v: recovery window %v, want %v", tc.cooldown, got, tc.want)
		}
	}
}

func TestContinuationFailureClassification(t *testing.T) {
	highDemand := &gemini.ModelMismatchError{HighDemand: true}
	reset := &gemini.ModelMismatchError{ResetAt: time.Now().Add(time.Hour)}
	for _, tc := range []struct {
		err                          error
		regenerate, quota, rateLimit bool
	}{
		{highDemand, true, false, false},
		{&gemini.ProtocolError{HTTPStatus: 429, Code: 429, Retryable: true, Cause: highDemand}, true, false, false},
		{reset, false, true, false},
		{&gemini.ProtocolError{HTTPStatus: 429, Code: 429, Retryable: true, Cause: reset}, false, true, true},
		{&gemini.ProtocolError{HTTPStatus: 429, Retryable: true}, false, true, true},
		{&gemini.ProtocolError{Code: 1037}, false, true, false},
		{&outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 502, Retryable: true}, correction: correctReadPromise}, true, false, false},
		{&gemini.ProtocolError{HTTPStatus: 502}, false, false, false},
		{&outputMismatchError{err: &gemini.ProtocolError{HTTPStatus: 400}}, false, false, false},
		{errors.New("transport"), false, false, false},
	} {
		regenerate := retryableAccountError(tc.err) && transientGenerationError(tc.err)
		quota, rateLimit := quotaSwitchError(tc.err), rateLimitError(tc.err)
		if regenerate != tc.regenerate || quota != tc.quota || rateLimit != tc.rateLimit {
			t.Errorf("%#v: regenerate=%t quota=%t rateLimit=%t", tc.err, regenerate, quota, rateLimit)
		}
	}
}

func TestContinuationAdmissionOnRestoreRetryAndCancel(t *testing.T) {
	const cid, account = "c_admission_tst", "admission-fixture"
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	prev := continueSession.Swap(true)
	conversations.mu.Lock()
	oldStore := conversations.store
	conversations.mu.Unlock()
	t.Cleanup(func() {
		conversations.delete(cid)
		conversations.mu.Lock()
		conversations.store = oldStore
		conversations.mu.Unlock()
		continueSession.Store(prev)
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	store.SaveSessions([]requestdb.StoredSession{{Key: cid, CID: cid, RID: "r_parent", RCID: "rc_parent", Account: account, ExpiresAt: time.Now().Add(time.Hour)}})
	srv, polls := newLocalTestUpstream(t, func(attempt int, w http.ResponseWriter, _ *http.Request) {
		if attempt == 1 {
			w.WriteHeader(http.StatusUnauthorized) // enter the client's internal restream path
			return
		}
		body := strings.ReplaceAll(localTestStreamBody("", "OK", "cf41b0e0dd7d53e5", "4 Hydrogen"), "c_localmcp_test", cid)
		if attempt == 3 {
			body = strings.ReplaceAll(body, "r_localmcp_test", "r_cancelled_tst")
		}
		_, _ = w.Write([]byte(body))
	})
	client := newInitializedLocalClient(t, account, srv, true)
	client.SetRefresh(func(context.Context) ([]gemini.Cookie, error) {
		return []gemini.Cookie{{Name: "__Secure-1PSID", Value: "fixture", Domain: ".google.com", Path: "/", Secure: true}}, nil
	})
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	pool.Add(client, account)
	configureSessionStore(pool, store)
	run := func(ctx context.Context, model string, emit func(gemini.Event) error) (generationResult, error) {
		return runGenerationWithClient(ctx, pool, client, account, cid, false, model, "", generationMedia{}, 0, ToolBridge{},
			func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "next", nil, nil }, nil, emit)
	}
	tip := func() *tipClaim {
		t.Helper()
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		if n, ok := conversations.sending[cid]; ok {
			t.Fatalf("request left a send count: %d", n)
		}
		return conversations.states[cid].pendingTip
	}
	if _, err := run(t.Context(), "gemini-4-hydrogen-task-local", nil); !errors.Is(err, gemini.ErrConversationLost) || polls.Load() != 0 || tip() != uncertainTip {
		t.Fatalf("Task after restore: polls=%d err=%v", polls.Load(), err)
	}
	const model = "gemini-4-hydrogen"
	result, err := run(t.Context(), model, nil)
	if err != nil || polls.Load() != 2 || result.claim == nil || !result.claim.solo || tip() != result.claim {
		t.Fatalf("internal retry: polls=%d claim=%v err=%v", polls.Load(), result.claim, err)
	}
	conversations.rememberWinner(pool, result, account, "")
	if tip() != nil {
		t.Fatal("successful solo retry did not confirm the new tip")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = run(ctx, model, func(event gemini.Event) error {
		if event.Kind == gemini.EventText {
			cancel()
			return ctx.Err()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || polls.Load() != 3 || tip() == nil {
		t.Fatalf("cancel after upstream text: polls=%d err=%v", polls.Load(), err)
	}
}

func TestContinuationOutputMismatchEvictsVisibleSession(t *testing.T) {
	const key = "resp_continuation_visible_mismatch"
	conversations.mu.Lock()
	conversations.states[key] = conversationEntry{snapshot: gemini.ConversationSnapshot{CID: "c_localmcp_test", RID: "rid", RCID: "rcid"}, accountID: "acc-1", expiresAt: time.Now().Add(time.Hour)}
	conversations.mu.Unlock()
	t.Cleanup(func() { conversations.delete(key) })
	srv, _ := newLocalTestUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(localTestStreamBody("", strings.Repeat("visible ", 100), "cf41b0e0dd7d53e5", "4 Hydrogen")))
	})
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newInitializedLocalClient(t, "acc-1", srv, false), "acc-1")
	bridge := ToolBridge{Choice: "required", Definitions: []ToolDefinition{{Name: "tool", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	projection := newStreamProjection(bridge, false)
	_, _, err := runGenerationAttempts(
		context.Background(), pool, key, sessionContinue, "gemini-4-hydrogen", key,
		generationMedia{}, 0, bridge,
		func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "hello", nil, nil },
		func(event gemini.Event) error {
			return projection.project(event, func(gemini.Event) error { return nil })
		},
		projection,
	)
	if err == nil || !isOutputMismatchError(err) {
		t.Fatalf("expected visible continuation output mismatch, got %v", err)
	}
	if _, _, _, ok := conversations.get(key); ok {
		t.Fatal("visible continuation output mismatch must evict the session key")
	}
}

func TestContinuationVisibleOrdinaryErrorKeepsSession(t *testing.T) {
	const key = "resp_continuation_visible_transport"
	conversations.mu.Lock()
	conversations.states[key] = conversationEntry{snapshot: gemini.ConversationSnapshot{CID: "cid_visible_transport", RID: "rid", RCID: "rcid"}, accountID: "acc-1", expiresAt: time.Now().Add(time.Hour)}
	conversations.mu.Unlock()
	t.Cleanup(func() { conversations.delete(key) })
	srv, _ := newLocalTestUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream transport failure"))
	})
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newInitializedLocalClient(t, "acc-1", srv, false), "acc-1")
	projection := newStreamProjection(ToolBridge{}, false)
	projection.visibleOutput = true
	_, _, err := runGenerationAttempts(
		context.Background(), pool, key, sessionContinue, "gemini-4-hydrogen", key,
		generationMedia{}, 0, ToolBridge{},
		func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "hello", nil, nil },
		func(event gemini.Event) error {
			return projection.project(event, func(gemini.Event) error { return nil })
		},
		projection,
	)
	if err == nil || isOutputMismatchError(err) {
		t.Fatalf("expected ordinary upstream error, got %v", err)
	}
	if _, _, _, ok := conversations.get(key); !ok {
		t.Fatal("ordinary visible-output error must keep the session key")
	}
}

func TestContinuationHistoryOutputMismatchEvictsAllSiblingKeys(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })

	bridge := ToolBridge{Choice: "required", Definitions: []ToolDefinition{{Name: "tool", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	userTurn := historyTurn{Role: "user", Text: "start"}
	replyTurn := historyTurn{Role: "assistant", Text: "ok"}
	turns := []historyTurn{userTurn, replyTurn, {Role: "user", Text: "next"}}
	ctx := context.WithValue(context.Background(), clientSessionKey{}, "client_evict_siblings")
	principal := historyPrincipal(ctx)

	v2Key := historyKeys(principal, "sys", bridge, []historyTurn{userTurn}, replyTurn)[0]
	v4Key := historyNormalizedKeys(principal, "sys", bridge, []historyTurn{userTurn}, replyTurn)[0]
	v3Key := historyFlexibleKeys(principal, "sys", bridge, []historyTurn{userTurn}, replyTurn)[0]
	const cid = "c_localmcp_test"
	conversations.mu.Lock()
	conversations.temporary[cid] = temporaryChat{}
	conversations.mu.Unlock()
	conversations.put(gemini.NewConversationStateFrom(gemini.ConversationSnapshot{CID: cid, RID: "rid", RCID: "rcid"}), "acc-1", 1000, v2Key, v4Key, v3Key)
	t.Cleanup(func() {
		conversations.delete(v2Key)
		conversations.mu.Lock()
		delete(conversations.temporary, cid)
		conversations.mu.Unlock()
	})

	key, changed := continuedHistoryMatch(ctx, "sys", bridge, turns)
	if key != v2Key || changed {
		t.Fatalf("expected v2 match before mismatch, got key=%q changed=%v", key, changed)
	}
	srv, _ := newLocalTestUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(localTestStreamBody("thinking...", "plain answer without tool call", "cf41b0e0dd7d53e5", "4 Hydrogen")))
	})
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.Add(newInitializedLocalClient(t, "acc-1", srv, false), "acc-1")
	projection := newStreamProjection(bridge, true)
	_, _, err := runGenerationAttempts(
		ctx, pool, key, sessionContinue, "gemini-4-hydrogen", "resp_evict_siblings",
		generationMedia{}, 0, bridge,
		func(*gemini.Client, bool) (string, []gemini.FileData, error) { return "next", nil, nil },
		func(event gemini.Event) error {
			return projection.project(event, func(gemini.Event) error { return nil })
		},
		projection,
	)
	if err == nil || !isOutputMismatchError(err) {
		t.Fatalf("expected visible thinking continuation output mismatch, got %v", err)
	}
	if gotKey, _ := continuedHistoryMatch(ctx, "sys", bridge, turns); gotKey != "" {
		t.Fatalf("expected all sibling hist_* keys evicted after visible output mismatch, still matched %q", gotKey)
	}
}

func TestFlexibleHistoryIgnoresEphemeralTagsAndNestedCacheControl(t *testing.T) {
	bridge := ToolBridge{}
	key := func(flexible bool, system, text string, content json.RawMessage) string {
		_, _, parts := historyContent(content, &historyBindings{})
		turns := []historyTurn{{Role: "user", Text: text}, {Role: "user", Parts: parts}}
		reply := historyTurn{Role: "assistant", Text: "done"}
		if flexible {
			return historyFlexibleKeys("test", system, bridge, turns, reply)[0]
		}
		return historyKeys("test", system, bridge, turns, reply)[0]
	}
	base := json.RawMessage(`[{"type":"tool_result","tool_use_id":"tool","content":[{"type":"text","text":"result"},{"type":"tool_result","content":[{"type":"text","text":"nested"}]}]}]`)
	cache := json.RawMessage(`[{"type":"tool_result","tool_use_id":"tool","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}},{"type":"tool_result","content":[{"type":"text","text":"nested","cache_control":{"type":"ephemeral"}}]}]}]`)
	ephemeral := json.RawMessage(`[{"type":"tool_result","tool_use_id":"tool","content":[{"type":"text","text":"result"},{"type":"text","text":"<total_tokens>99</total_tokens>"},{"type":"tool_result","content":[{"type":"text","text":"<system-reminder>x</system-reminder>nested"}]}]}]`)
	if key(false, "system", "read", base) != key(false, "system", "read", cache) {
		t.Fatal("nested cache_control must not change even the exact history key")
	}
	if key(true, "system", "read", base) != key(true, "system\n<system-reminder>x\ny</system-reminder>", "<total_tokens>123</total_tokens>read", ephemeral) {
		t.Fatal("ephemeral tags changed flexible history identity")
	}
	if key(false, "system", "read", base) == key(false, "system", "<total_tokens>123</total_tokens>read", ephemeral) {
		t.Fatal("exact history must still retain the ephemeral text")
	}
	if key(true, "system", "read", base) == key(true, "system", "write", base) {
		t.Fatal("actual prompt text differences must still be represented")
	}
}
