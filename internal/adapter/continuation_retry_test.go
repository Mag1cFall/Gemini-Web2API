package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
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
