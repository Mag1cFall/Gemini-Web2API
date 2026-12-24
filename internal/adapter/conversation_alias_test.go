package adapter

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
)

func TestFixedConversationAliasAdvancesEachTurn(t *testing.T) {
	const alias, cid, account = sessionAliasPrefix + "my-conversation", "c_test", "test"
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r := conversationRegistry{states: make(map[string]conversationEntry), ttl: time.Hour, lastGC: time.Now(), store: store}
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	pool.Add(&gemini.Client{}, account)

	save := func(key string, policy sessionPolicy, response, rcid string) {
		result := generationResult{
			ResponseID: response, ConversationID: cid,
			Accumulator: &EventAccumulator{Session: gemini.ConversationSnapshot{CID: cid, RCID: rcid}, Usage: &gemini.Usage{}},
		}
		var dest string
		if policy == sessionCreate {
			_, dest = r.resolveAlias(key)
		}
		r.rememberWinner(pool, result, account, dest)
	}
	assertSnapshot := func(key, want string) {
		t.Helper()
		lookup, _ := r.resolveAlias(key)
		state, bound, _, ok := r.get(lookup)
		if !ok || bound != account || state.Snapshot().RCID != want {
			t.Fatalf("snapshot %q = %q, account %q, found %v; want %q", key, state.Snapshot().RCID, bound, ok, want)
		}
	}

	save(alias, sessionCreate, "resp_1", "turn-1")
	assertSnapshot(alias, "turn-1")
	// Full-history keys, like previous_response_id, refer to a single immutable turn.
	const hist = historyKeyPrefix + "first-turn"
	first, _, _, _ := r.get("resp_1")
	r.put(first, account, 1, hist)
	save(alias, sessionCreate, "resp_2", "turn-2")
	assertSnapshot(alias, "turn-2") // what the third request will read
	save(alias, sessionCreate, "resp_3", "turn-3")
	assertSnapshot(alias, "turn-3")
	assertSnapshot(cid, "turn-3")
	assertSnapshot(sessionAliasPrefix+cid, "turn-3")
	assertSnapshot("resp_1", "turn-1")
	assertSnapshot("resp_2", "turn-2")

	save("resp_1", sessionContinue, "resp_fork", "fork-from-1")
	save(hist, sessionCreate, "resp_fork2", "another-fork")
	save("resp_2", sessionRebuild, "resp_fork3", "rebuilt-fork")
	assertSnapshot(alias, "turn-3")
	assertSnapshot("resp_1", "turn-1")
	assertSnapshot("resp_2", "turn-2")
	assertSnapshot(hist, "turn-1")

	// A fixed name chosen equal to an old response can advance without changing that response.
	const collision = sessionAliasPrefix + "resp_1"
	assertSnapshot(collision, "turn-1")
	save(collision, sessionCreate, "resp_4", "collision-2")
	assertSnapshot(collision, "collision-2")
	save(collision, sessionCreate, "resp_5", "collision-3")
	assertSnapshot(collision, "collision-3")
	assertSnapshot("resp_1", "turn-1")
	// Upgrade from an old unprefixed alias without losing its established account or turn.
	r.put(first, account, 1, "old-custom")
	const legacy = sessionAliasPrefix + "old-custom"
	assertSnapshot(legacy, "turn-1")
	save(legacy, sessionCreate, "resp_6", "legacy-2")
	assertSnapshot(legacy, "legacy-2")

	// After a restart the persisted alias must name turn 3, not the first response.
	sessions, err := store.Sessions(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		if session.Key == alias {
			if session.RCID != "turn-3" || session.Account != account {
				t.Fatalf("persisted alias: rcid=%q account=%q", session.RCID, session.Account)
			}
			return
		}
	}
	t.Fatal("missing persisted alias")
}

func TestContinuationRequiresConfirmedParent(t *testing.T) {
	r := conversationRegistry{states: make(map[string]conversationEntry), active: make(map[string]int), ttl: time.Hour,
		temporary: map[string]temporaryChat{"c_A": {}, "c_B": {}}, // keep the unit test entirely in memory
	}
	a := gemini.ConversationSnapshot{CID: "c_A", RID: "r_A", RCID: "rc_A"}
	b := gemini.ConversationSnapshot{CID: "c_B", RID: "r_B", RCID: "rc_B"}
	put := func(s gemini.ConversationSnapshot, claim *tipClaim) {
		r.putClaim(gemini.NewConversationStateFrom(s), "test", 0, claim, s.CID)
	}
	begin := func(s gemini.ConversationSnapshot, wantBranch bool) *tipClaim {
		t.Helper()
		branch, claim, err := r.beginContinuation(s)
		if err != nil || branch != wantBranch {
			t.Fatalf("begin %s/%s: branch=%t err=%v; want branch=%t", s.CID, s.RID, branch, err, wantBranch)
		}
		return claim
	}
	put(a, nil)
	put(b, nil)
	first := begin(a, false)
	begin(b, false)         // a different session is independent
	retry := begin(a, true) // no successful answer for first (cancelled)
	if retry == first {
		t.Fatal("retry reused a previous send ticket")
	}
	next := a
	next.RID, next.RCID = "r_next", "rc_next"
	put(next, retry)
	linear := begin(next, false) // normal linear fast path is restored
	lagging := next
	lagging.RID, lagging.RCID = "r_late", "rc_late"
	r.active[next.CID] = 2
	overlap := begin(next, true)
	delete(r.active, next.CID)
	put(lagging, linear) // a tardy completion must not erase the newer pending send
	begin(lagging, true)
	put(next, overlap) // even a successful overlapping turn is not proof of the final tip
	begin(next, true)
	sparse := next
	sparse.RCID = ""
	if _, _, err := r.beginContinuation(sparse); !errors.Is(err, gemini.ErrConversationLost) {
		t.Fatalf("uncertain incomplete parent must not use the CID-only path: %v", err)
	}
}
