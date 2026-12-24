package balancer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func testConversationPool(t *testing.T) (*AccountPool, *gemini.Client, *gemini.Client) {
	t.Helper()
	p := NewAccountPool(time.Minute, time.Hour)
	client := func(id string) *gemini.Client {
		c, err := gemini.NewClient(gemini.AccountSource{ID: id, Concurrency: 1, DisableTelemetry: true}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		p.Add(c, id)
		return c
	}
	return p, client("original"), client("alternate")
}

func waitForConversationQueue(t *testing.T, p *AccountPool) {
	t.Helper()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		p.mu.Lock()
		n := len(p.queues)
		p.mu.Unlock()
		if n > 0 {
			return
		}
	}
	t.Fatal("continuation did not wait on original account")
}

func TestConversationWaitsForOriginalEvenWithoutRoutingCache(t *testing.T) {
	p, a, b := testConversationPool(t)
	release, ok := a.TryAcquireRequest()
	if !ok {
		t.Fatal("could not hold original's slot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		id      string
		client  *gemini.Client
		release func()
		err     error
	}
	done := make(chan result, 1)
	go func() {
		client, id, release, err := p.AcquireForConversation(ctx, "original", "", nil)
		done <- result{id, client, release, err}
	}()
	waitForConversationQueue(t, p)
	select {
	case got := <-done:
		if got.release != nil {
			got.release()
		}
		t.Fatalf("busy original should wait, not return %+v", got)
	default:
	}
	if b.Busy() {
		t.Fatal("alternate account was used while original was busy")
	}
	release()
	select {
	case got := <-done:
		if got.release != nil {
			defer got.release()
		}
		if got.err != nil || got.client != a || got.id != "original" {
			t.Fatalf("want original, got %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConversationUnavailableNeverSelectsAnotherInsidePin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*AccountPool)
		ctx      func() context.Context
		excluded map[string]struct{}
	}{
		{name: "removed", change: func(p *AccountPool) { p.Remove("original") }},
		{name: "api key scope", change: func(p *AccountPool) { p.SetAPIKeyAccounts(map[string][]string{"limited": {"alternate"}}) },
			ctx: func() context.Context { return ContextWithAPIKey(context.Background(), "limited") }},
		{name: "explicit exclusion", excluded: map[string]struct{}{"original": {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, alternate := testConversationPool(t)
			if tc.change != nil {
				tc.change(p)
			}
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			c, id, release, err := p.AcquireForConversation(ctx, "original", "", tc.excluded)
			if err != nil || c != nil || id != "original" || release != nil || alternate.Busy() {
				t.Fatalf("pin must report original unavailable without using alternate, id=%q client=%p error=%v", id, c, err)
			}
		})
	}
}

func TestConversationHonorsScopeRevokedWhileQueued(t *testing.T) {
	p, original, alternate := testConversationPool(t)
	release, ok := original.TryAcquireRequest()
	if !ok {
		t.Fatal("could not hold slot")
	}
	defer release()
	ctx, cancel := context.WithTimeout(ContextWithAPIKey(context.Background(), "key"), 3*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		client, id, doneRequest, err := p.AcquireForConversation(ctx, "original", "", nil)
		if doneRequest != nil {
			doneRequest()
		}
		done <- client == nil && id == "original" && err == nil
	}()
	waitForConversationQueue(t, p)
	p.SetAPIKeyAccounts(map[string][]string{"key": {"alternate"}})
	select {
	case refused := <-done:
		if !refused || alternate.Busy() {
			t.Fatal("scope change must not issue the queued request or switch account")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConversationCancellationDoesNotAcquireOrSwitch(t *testing.T) {
	p, a, b := testConversationPool(t)
	hold, ok := a.TryAcquireRequest()
	if !ok {
		t.Fatal("could not hold slot")
	}
	defer hold()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() {
		_, _, release, err := p.AcquireForConversation(ctx, "original", "", nil)
		if release != nil {
			release()
		}
		ch <- err
	}()
	waitForConversationQueue(t, p)
	cancel()
	select {
	case err := <-ch:
		if !errors.Is(err, context.Canceled) || b.Busy() {
			t.Fatalf("waiting request must cancel without switching: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not wake waiting request")
	}
}

func TestHighDemandOnlyDisfavorsNewSessions(t *testing.T) {
	p, original, alternate := testConversationPool(t)
	p.SetStrategy(FillFirst)
	p.SetAccountOrder([]string{"original", "alternate"})
	const model = ""
	resetAt := time.Now().Add(time.Hour)
	original.SetCachedUsage(&gemini.UsageInfo{Current: &gemini.UsageWindow{UsedRatio: 1, ResetAt: resetAt}})
	err := &gemini.ProtocolError{HTTPStatus: 429, Cause: &gemini.ModelMismatchError{HighDemand: true}}
	if got := usageReset(original, err); !got.IsZero() {
		t.Fatalf("high-demand mismatch read a quota reset: %v", got)
	}
	original.SetCachedUsage(nil)
	p.ReportFailure("original", model, err)
	entry := p.entry("original")
	if !entry.Cooldown.until.IsZero() || len(entry.ModelCooldowns) != 0 || entry.ConsecutiveFails != 0 {
		t.Fatal("high-demand mismatch must not set a hard cooldown or count towards failures")
	}
	if c, id := p.NextForModelExcluding("", model, nil); c != alternate || id != "alternate" {
		t.Fatalf("new session selected %q instead of the unaffected account", id)
	}
	c, id, release, acquireErr := p.AcquireForConversation(context.Background(), "original", model, nil)
	if release != nil {
		defer release()
	}
	if acquireErr != nil || c != original || id != "original" {
		t.Fatalf("continuation must still use its healthy original account: %q, %v", id, acquireErr)
	}
}

func TestNotifyQueueHeadsVisitsPinnedFirst(t *testing.T) {
	p := NewAccountPool(time.Minute, time.Hour)
	globalKey, global := p.joinQueue("", "", "m", nil)
	pinKey, pinned := p.joinQueue("", "original", "m", nil)
	_, later := p.joinQueue("", "original", "m", nil)
	if globalKey == pinKey {
		t.Fatal("global and pinned requests queued together")
	}
	p.mu.Lock()
	var order []chan struct{}
	for wake := range p.queueHeadsLocked() {
		order = append(order, wake)
	}
	p.notifyLocked()
	p.mu.Unlock()
	if len(order) != 2 || order[0] != pinned || order[1] != global ||
		len(pinned) != 1 || len(global) != 1 || len(later) != 0 {
		t.Fatal("pinned head must wake before the global head; later waiters must stay queued")
	}
}
