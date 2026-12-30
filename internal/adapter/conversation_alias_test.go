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
	r := conversationRegistry{states: make(map[string]conversationEntry), sending: make(map[string]int), ttl: time.Hour,
		temporary: map[string]temporaryChat{"c_A": {}, "c_B": {}}, // keep the unit test entirely in memory
	}
	a := gemini.ConversationSnapshot{CID: "c_A", RID: "r_A", RCID: "rc_A"}
	b := gemini.ConversationSnapshot{CID: "c_B", RID: "r_B", RCID: "rc_B"}
	put := func(s gemini.ConversationSnapshot, claim *tipClaim) {
		r.putClaim(gemini.NewConversationStateFrom(s), "test", 0, claim, s.CID)
	}
	begin := func(s gemini.ConversationSnapshot, allowBranch, wantBranch bool) (*tipClaim, func()) {
		t.Helper()
		branch, claim, release, err := r.beginContinuation(s, allowBranch)
		if err != nil || branch != wantBranch || claim == nil || release == nil {
			t.Fatalf("begin %s/%s: branch=%t claim=%v release=%t err=%v; want branch=%t", s.CID, s.RID, branch, claim, release != nil, err, wantBranch)
		}
		return claim, release
	}
	reject := func(s gemini.ConversationSnapshot, allowBranch bool, message string) {
		t.Helper()
		before, n := r.states[s.CID].pendingTip, r.sending[s.CID]
		branch, claim, release, err := r.beginContinuation(s, allowBranch)
		var pe *gemini.ProtocolError
		if !errors.Is(err, gemini.ErrConversationLost) || !errors.As(err, &pe) || pe.HTTPStatus != 409 || pe.Message != message || branch || claim != nil || release != nil {
			t.Fatalf("unexpected rejection: branch=%t claim=%v release=%t err=%v", branch, claim, release != nil, err)
		}
		if r.states[s.CID].pendingTip != before || r.sending[s.CID] != n {
			t.Fatal("local rejection changed the pending tip or took a send ticket")
		}
	}
	put(a, nil)
	put(b, nil)
	old := a
	old.RID, old.RCID = "r_old", "rc_old"
	const taskError = "Task 不支持从旧回答分支续接，请重建会话"
	reject(old, false, taskError)
	defer r.hold(a.CID)()
	defer r.hold(a.CID)() // a second request still preparing is not an overlapping send
	first, done := begin(a, false, false)
	reject(a, false, taskError)
	if !first.solo || r.states[a.CID].pendingTip != first || r.sending[a.CID] != 1 {
		t.Fatal("rejected task or concurrent prepare spoiled the admitted solo task")
	}
	_, otherDone := begin(b, false, false)
	otherDone()
	done()
	next := a
	next.RID, next.RCID = "r_next", "rc_next"
	put(next, first)
	cancelled, done := begin(next, true, false)
	done() // no winning result: release the count but do not confirm the parent
	retry, done := begin(next, true, true)
	if retry == cancelled || !retry.solo {
		t.Fatal("retry must own a fresh solo ticket")
	}
	done()
	put(next, retry)
	linear, doneA := begin(next, true, false)
	overlap, doneB := begin(next, true, true)
	if overlap.solo || r.sending[a.CID] != 2 {
		t.Fatal("two admitted sends did not overlap")
	}
	doneA()
	doneA()
	if r.sending[a.CID] != 1 {
		t.Fatal("double release stole another sender's ticket")
	}
	lagging := next
	lagging.RID, lagging.RCID = "r_late", "rc_late"
	put(lagging, linear) // older completion must not confirm the tip
	if r.states[a.CID].pendingTip != uncertainTip {
		t.Fatal("tardy completion confirmed the tip")
	}
	doneB()
	put(next, overlap)
	for _, sparse := range []gemini.ConversationSnapshot{
		{CID: next.CID, RID: next.RID}, {CID: next.CID, RCID: next.RCID},
	} {
		reject(sparse, true, "无法确认上一轮回答，请发送完整对话重建会话")
	}
	_, done = begin(next, true, true)
	done()
	if len(r.sending) != 0 {
		t.Fatalf("send tickets not cleared: %v", r.sending)
	}
}
