package admin

import (
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
)

func TestLoadEventSnapshotCachesWithinTTL(t *testing.T) {
	pool := balancer.NewAccountPool(2*time.Minute, 30*time.Minute)
	settings := NewSettings("", config.Load(), nil)
	h := &handler{
		Deps: Deps{
			Pool:       pool,
			Settings:   settings,
			Version:    "0.2.3",
			StartedAt:  time.Now(),
			ListenAddr: "127.0.0.1:8007",
		},
	}

	first := h.loadEventSnapshot()
	if first.version != 1 {
		t.Fatalf("expected initial version 1, got %d", first.version)
	}
	second := h.loadEventSnapshot()
	if second.version != first.version {
		t.Fatalf("expected cached version %d within TTL, got %d", first.version, second.version)
	}

	// 过期后状态未变化时版本保持不变
	h.eventsMu.Lock()
	h.snapAt = time.Time{}
	h.eventsMu.Unlock()
	third := h.loadEventSnapshot()
	if third.version != first.version {
		t.Fatalf("unchanged snapshot should keep version %d, got %d", first.version, third.version)
	}
}
