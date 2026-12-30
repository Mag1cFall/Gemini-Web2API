package adapter

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
)

func TestCompactionHistoryMatch(t *testing.T) {
	prev := continueSession.Swap(true)
	t.Cleanup(func() { continueSession.Store(prev) })
	const principal, account = "client_compaction", "compaction-fixture"
	ctx := context.WithValue(t.Context(), clientSessionKey{}, principal)
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	pool.Add(&gemini.Client{}, account)
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	conversations.mu.Lock()
	oldStore := conversations.store
	conversations.store = store
	conversations.mu.Unlock()
	clearEntries := func() {
		conversations.mu.Lock()
		defer conversations.mu.Unlock()
		for key, entry := range conversations.states {
			if entry.accountID == account {
				delete(conversations.states, key)
			}
		}
	}
	t.Cleanup(func() {
		clearEntries()
		conversations.mu.Lock()
		conversations.store = oldStore
		conversations.mu.Unlock()
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	tools := ToolBridge{Definitions: []ToolDefinition{{Name: "Read"}}}
	other := ToolBridge{Definitions: []ToolDefinition{{Name: "Search"}}}
	disabled := ToolBridge{Definitions: tools.Definitions, Choice: " none "}
	turns := []historyTurn{{Role: "user", Text: "inspect"}, {Role: "assistant", Text: "done"}, {Role: "user", Text: "next"}}
	remember := func(cid string, bridge ToolBridge) {
		acc := NewEventAccumulator()
		acc.Session = gemini.ConversationSnapshot{CID: cid, RID: "r_" + cid, RCID: "rc_" + cid}
		acc.Usage = &gemini.Usage{}
		acc.Candidates[0] = &CandidateOutput{Text: "done"}
		result := generationResult{ConversationID: cid, ResponseID: "resp_" + cid, Accumulator: acc}
		conversations.rememberWinner(pool, result, account, "")
		rememberHistory(ctx, pool, result, "sys", bridge, turns[:1], nil)
	}
	check := func(name string, bridge ToolBridge, system, wantCID string, wantChanged bool) {
		t.Helper()
		key, changed := continuedHistoryMatch(ctx, system, bridge, turns)
		if wantCID == "" {
			if key != "" || changed {
				t.Errorf("%s: tool-less request claimed history %q (changed=%t)", name, key, changed)
			}
			return
		}
		state, owner, _, ok := conversations.get(key)
		if !ok || owner != account || state.Snapshot().CID != wantCID || changed != wantChanged {
			t.Errorf("%s: expected %s changed=%t, got key=%q changed=%t owner=%q state=%v", name, wantCID, wantChanged, key, changed, owner, state)
		}
	}

	remember("c_read", tools)
	flex := historyFlexibleKeys(principal, "sys", tools, turns[:1], turns[1])[0]
	conversations.mu.Lock()
	expiry := conversations.states[flex].expiresAt
	conversations.mu.Unlock()
	check("compaction", ToolBridge{}, "sys", "", false)
	check("disabled", disabled, "sys", "", false)
	conversations.mu.Lock()
	flexEntry := conversations.states[flex]
	conversations.mu.Unlock()
	if !flexEntry.hasTools || !flexEntry.expiresAt.Equal(expiry) {
		t.Fatal("rejected compaction must neither overwrite nor renew the original history")
	}
	check("same tools, transient tags", tools, "sys<total_tokens>9</total_tokens>", "c_read", false)
	check("changed tools", other, "sys", "c_read", true)
	exact := historyKeys(principal, "sys", tools, turns[:1], turns[1])[0]
	if key, changed := continuedHistoryMatch(ctx, "sys", tools, turns); key != exact || changed {
		t.Errorf("exact v2 did not win: %q, changed=%v", key, changed)
	}

	// A different session with the same visible transcript overwrites v3, not v4.
	remember("c_search", other)
	turns[0].Text = "<system-reminder>new</system-reminder>inspect"
	turns[1].Text = "done<total_tokens>20</total_tokens>"
	check("same tools beat v3 collision", tools, "sys", "c_read", false)
	check("tool-less despite v3 collision", ToolBridge{}, "sys", "", false)
	clearEntries()
	configureSessionStore(pool, store)
	check("restored compaction", ToolBridge{}, "sys", "", false)
	check("restored same tools", tools, "sys", "c_read", false)
	check("restored changed tools", ToolBridge{Definitions: []ToolDefinition{{Name: "Edit"}}}, "sys", "c_search", true)

	remember("c_plain", disabled)
	check("disabled and empty are both tool-less", ToolBridge{}, "sys", "c_plain", false)
	check("add tools to a plain session", ToolBridge{Definitions: []ToolDefinition{{Name: "Edit"}}}, "sys", "c_plain", true)

	// Only a v3 entry survives here. In memory its known tool-less state permits
	// continuation, unlike an ambiguous restored v3 entry.
	conversations.mu.Lock()
	for key, entry := range conversations.states {
		if entry.snapshot.CID == "c_plain" && key != flex {
			delete(conversations.states, key)
		}
	}
	conversations.mu.Unlock()
	check("known tool-less v3", ToolBridge{}, "sys", "c_plain", true)
}
