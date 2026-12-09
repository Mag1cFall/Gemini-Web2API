package adapter

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

// TestModelKnownDisjointScopeReturns403EvenWhenKeyAccountPending 验证 API key 绑定账号与模型绑定账号无交集时，即便 key 范围内无关账号仍在初始化也返回 403 而非 503
func TestModelKnownDisjointScopeReturns403EvenWhenKeyAccountPending(t *testing.T) {
	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	pool.SetAPIKeyAccounts(map[string][]string{
		"key-a": {"acc-a"},
	})
	pool.SetModelAccounts(map[string][]string{
		"gemini-4-hydrogen": {"acc-c"},
	})
	pool.Register("acc-a", balancer.AccountInfo{}, false)

	ctx := balancer.ContextWithAPIKey(context.Background(), "key-a")
	err := modelKnown(ctx, pool, "gemini-4-hydrogen")
	if err == nil {
		t.Fatal("expected 403 error, got nil")
	}
	var protoErr *gemini.ProtocolError
	if !errors.As(err, &protoErr) {
		t.Fatalf("expected *gemini.ProtocolError, got %T: %v", err, err)
	}
	if protoErr.HTTPStatus != http.StatusForbidden {
		t.Fatalf("HTTPStatus = %d (%s), want 403 Forbidden", protoErr.HTTPStatus, protoErr.Message)
	}
}
