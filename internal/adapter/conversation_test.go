package adapter

import (
	"context"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
)

func TestDeleteChatsRetriesNextMinute(t *testing.T) {
	conversations.mu.Lock()
	oldTemp := conversations.temporary
	oldStore := conversations.store
	conversations.temporary = make(map[string]temporaryChat)
	conversations.store = nil
	conversations.mu.Unlock()
	defer func() {
		conversations.mu.Lock()
		conversations.temporary = oldTemp
		conversations.store = oldStore
		conversations.mu.Unlock()
	}()

	now := time.Now()
	conversations.mu.Lock()
	conversations.temporary["c_retry"] = temporaryChat{
		accountID: "missing-account",
		mode:      4,
		touched:   now.Add(-2 * time.Minute),
	}
	conversations.mu.Unlock()

	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	taken := conversations.takeTemporary(now, false)
	if len(taken) != 1 {
		t.Fatalf("expected 1 chat taken initially, got %d", len(taken))
	}
	deleteChats(context.Background(), pool, taken, true)

	// 下一个 1 分钟周期到来时必须立即重试，而不是再隔一个周期
	next := conversations.takeTemporary(now.Add(time.Minute), false)
	if len(next) != 1 {
		t.Fatalf("expected failed chat to be retried on next 1-minute tick, got %d", len(next))
	}
	if next["c_retry"].retries != 1 {
		t.Fatalf("expected retries=1, got %d", next["c_retry"].retries)
	}
}
