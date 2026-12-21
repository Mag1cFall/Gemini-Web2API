package admin

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/adapter"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
)

func TestCleanupWarmupSessionsDeletesSavedChatAndPersistsFailures(t *testing.T) {
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	pool := balancer.NewAccountPool(time.Minute, time.Minute)
	adapter.ConfigureStore(pool, store)

	resolved := gemini.Model{
		ID:             "gemini-4-neon",
		Mode:           4,
		Variant:        "v-neon",
		ThinkingLevels: []gemini.ThinkingLevel{gemini.ThinkingLow, gemini.ThinkingHigh},
	}

	// 1. 普通会话（Saved=true）且不保存历史：按快照实际 Mode 与 ThinkingLevel 删除，同一 CID 去重
	type call struct {
		cid     string
		mode    int
		variant string
		level   gemini.ThinkingLevel
	}
	var calls []call
	cleanupWarmupSessions(true, "acc-1", resolved, []gemini.ConversationSnapshot{
		{CID: "c_saved_ok", Saved: true, ModelMode: 4, ThinkingLevel: gemini.ThinkingLow},
		{CID: "c_saved_ok", Saved: true, ModelMode: 9, ThinkingLevel: gemini.ThinkingHigh},
		{CID: "c_temp", Saved: false, ModelMode: 6, ThinkingLevel: gemini.ThinkingLow},
	}, func(_ context.Context, cid string, mode int, variant string, level gemini.ThinkingLevel) error {
		calls = append(calls, call{cid: cid, mode: mode, variant: variant, level: level})
		return nil
	})
	if len(calls) != 1 || calls[0] != (call{cid: "c_saved_ok", mode: 9, variant: "v-neon", level: gemini.ThinkingHigh}) {
		t.Fatalf("unexpected delete calls: %#v", calls)
	}
	if pending, err := store.PendingChats(context.Background()); err != nil || len(pending) != 0 {
		t.Fatalf("successful delete should not leave pending chat: pending=%#v err=%v", pending, err)
	}

	// 2. 删除失败时必须登记到共用待删除表并落盘
	cleanupWarmupSessions(true, "acc-1", resolved, []gemini.ConversationSnapshot{
		{CID: "c_saved_fail", Saved: true, ModelMode: 4, ThinkingLevel: gemini.ThinkingHigh},
	}, func(context.Context, string, int, string, gemini.ThinkingLevel) error {
		return errors.New("network failed")
	})
	pending, err := store.PendingChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].CID != "c_saved_fail" || pending[0].Account != "acc-1" ||
		pending[0].Mode != 4 || pending[0].Variant != "v-neon" || pending[0].Level != int(gemini.ThinkingHigh) {
		t.Fatalf("expected failed warmup chat persisted in pending_chats, got %#v", pending)
	}

	// 3. 保存历史开启时不删除也不登记
	called := false
	cleanupWarmupSessions(false, "acc-1", resolved, []gemini.ConversationSnapshot{
		{CID: "c_keep", Saved: true, ModelMode: 4, ThinkingLevel: gemini.ThinkingLow},
	}, func(context.Context, string, int, string, gemini.ThinkingLevel) error {
		called = true
		return nil
	})
	if called {
		t.Fatal("should not delete warmup session when save history is enabled")
	}
}
