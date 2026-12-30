package balancer

import (
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

// TestCooldownRules 验证冷却规则：冷却期间的并发失败不计次，较短冷却不覆盖较长冷却，截止时刻按墙上时钟比较，连续 1060 依次冷却 ACCOUNT_COOLDOWN、5、15、30、60 分钟并在成功后复位
func TestCooldownRules(t *testing.T) {
	rateLimited := &gemini.ProtocolError{HTTPStatus: 429, Code: 1095}
	restricted := &gemini.ProtocolError{HTTPStatus: 403, Code: 1060}
	pool := NewAccountPool(2*time.Minute, time.Minute)
	for _, id := range []string{"concurrent", "longer", "ladder"} {
		pool.Register(id, AccountInfo{}, false)
		pool.MarkReady(id)
	}
	remaining := func(id string) time.Duration {
		return time.Until(pool.entry(id).Cooldown.until).Round(time.Minute)
	}

	for range 3 {
		pool.ReportFailure("concurrent", "m", rateLimited)
	}
	if got := remaining("concurrent"); got != time.Minute || pool.entry("concurrent").ConsecutiveFails != 1 {
		t.Fatalf("冷却期间的并发失败计次：冷却 %v，连续 %d 次", got, pool.entry("concurrent").ConsecutiveFails)
	}
	if until := pool.entry("concurrent").Cooldown.until; strings.Contains(until.String(), "m=") {
		t.Fatalf("冷却截止时刻带单调时钟读数：%v", until)
	}

	pool.ReportFailure("longer", "m", restricted)
	pool.ReportFailure("longer", "m", rateLimited)
	if got, reason := remaining("longer"), pool.entry("longer").Cooldown.reason; got != 2*time.Minute || reason != "ip_restricted" {
		t.Fatalf("较短冷却覆盖了较长冷却：冷却 %v，原因 %s", got, reason)
	}

	for _, want := range []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour} {
		pool.entry("ladder").Cooldown.until = time.Now().Add(-time.Second)
		pool.ReportFailure("ladder", "m", restricted)
		if got := remaining("ladder"); got != want {
			t.Fatalf("连续 1060 第 %d 次冷却 %v，应为 %v", pool.entry("ladder").ConsecutiveFails, got, want)
		}
	}
	pool.ReportSuccess("ladder", "m")
	pool.ReportFailure("ladder", "m", restricted)
	if got := remaining("ladder"); got != 2*time.Minute {
		t.Fatalf("成功后 1060 冷却 %v，应复位为 2m0s", got)
	}
}

func TestModelMismatchCooldownUsesNoticeReset(t *testing.T) {
	pool := NewAccountPool(2*time.Minute, time.Minute)
	pool.Register("acct", AccountInfo{}, false)
	pool.MarkReady("acct")

	resetAt := time.Now().Add(2 * time.Hour).Round(time.Second)
	err := &gemini.ProtocolError{
		HTTPStatus: 429,
		Code:       429,
		Retryable:  true,
		Cause:      &gemini.ModelMismatchError{ResetAt: resetAt},
	}
	pool.ReportFailure("acct", "target-model", err)

	mc := pool.entry("acct").ModelCooldowns["target-model"]
	if mc.reason != "model_mismatch" {
		t.Fatalf("cooldown reason = %q, want model_mismatch", mc.reason)
	}
	if !mc.until.Equal(resetAt) {
		t.Fatalf("model cooldown until = %v, want %v", mc.until, resetAt)
	}
	if !pool.entry("acct").Cooldown.until.IsZero() {
		t.Fatalf("expected account-level cooldown to remain zero, got %v", pool.entry("acct").Cooldown.until)
	}
}

func TestReportSuccessAtKeepsNewerCooldownsAndFailureCount(t *testing.T) {
	p := NewAccountPool(time.Minute, time.Hour)
	p.Register("a", AccountInfo{}, false)
	p.MarkReady("a")
	p.ReportFailure("a", "", &gemini.ProtocolError{HTTPStatus: 403, Code: 1060})
	entry := p.entry("a")
	old := entry.Cooldown
	p.ReportFailure("a", "m", &gemini.ProtocolError{HTTPStatus: 429, Cause: &gemini.ModelMismatchError{ResetAt: time.Now().Add(time.Hour)}})
	fresh := entry.ModelCooldowns["m"]
	if old.gen == 0 || fresh.gen <= old.gen || fresh.setAt.IsZero() {
		t.Fatalf("non-monotonic cooldown stamps: %+v then %+v", old, fresh)
	}
	started := fresh.setAt.Add(-time.Nanosecond)
	// Keep a deterministic strict order even if two time.Now reads have equal resolution.
	entry.Cooldown.setAt = started
	fails := entry.ConsecutiveFails
	p.ReportSuccessAt("a", "m", started)
	if !entry.Cooldown.until.IsZero() || entry.ModelCooldowns["m"] != fresh || entry.ConsecutiveFails != fails {
		t.Fatalf("stale completion cleared newer model cooldown or reset failures: %+v", entry)
	}
	p.ReportSuccessAt("a", "m", fresh.setAt)
	if len(entry.ModelCooldowns) != 0 || entry.ConsecutiveFails != 0 {
		t.Fatalf("same-generation success did not clear the old model cooldown: %+v", entry)
	}
}

func TestRestoredAndExitCooldownsReceiveNewGenerations(t *testing.T) {
	p := NewAccountPool(time.Minute, time.Hour)
	p.Register("a", AccountInfo{Proxy: "fixture"}, false)
	p.Register("b", AccountInfo{}, false)
	p.MarkReady("a")
	p.RestoreCooldowns([]Cooldown{
		{Account: "a", Model: "m", Until: time.Now().Add(time.Hour)},
		{Account: "b", Until: time.Now().Add(time.Hour)},
	})
	p.MarkReady("b")
	first, second := p.entry("a").ModelCooldowns["m"], p.entry("b").Cooldown
	p.CoolExit("fixture", time.Now().Add(time.Hour), "")
	exit := p.entry("a").Cooldown
	if first.gen == 0 || first.setAt.IsZero() || second.gen <= first.gen || second.setAt.IsZero() ||
		exit.gen <= second.gen || exit.setAt.IsZero() {
		t.Fatalf("restore or exit cooldown skipped its generation: %+v / %+v / %+v", first, second, exit)
	}
	p.ReportSuccessAt("a", "m", exit.setAt.Add(-time.Nanosecond))
	if p.entry("a").Cooldown != exit {
		t.Fatal("stale success cleared the newer exit cooldown")
	}
}
