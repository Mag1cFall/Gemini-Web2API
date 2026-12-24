package balancer

import (
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func newUsageClient(t *testing.T, id string, usage *gemini.UsageInfo) *gemini.Client {
	t.Helper()
	client, err := gemini.NewClient(gemini.AccountSource{ID: id, Concurrency: 1, DisableTelemetry: true}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if usage != nil {
		client.SetCachedUsage(usage)
	}
	return client
}

func makeUsage(cur, weekly float64, fetchedAt time.Time, resetAt time.Time) *gemini.UsageInfo {
	return &gemini.UsageInfo{
		Tier:      "pro",
		TierCode:  2,
		Current:   &gemini.UsageWindow{UsedRatio: cur, ResetAt: resetAt},
		Weekly:    &gemini.UsageWindow{UsedRatio: weekly, ResetAt: resetAt},
		FetchedAt: fetchedAt,
	}
}

func TestLeastUsedPicksLowestCurrentRatio(t *testing.T) {
	pool := NewAccountPool(time.Minute, time.Hour)
	pool.SetStrategy(LeastUsed)
	pool.index = 0
	now := time.Now()
	reset := now.Add(3 * time.Hour)

	pool.Add(newUsageClient(t, "a", makeUsage(0.80, 0.50, now, reset)), "a")
	pool.Add(newUsageClient(t, "b", makeUsage(0.48, 0.30, now, reset)), "b")
	pool.Add(newUsageClient(t, "c", makeUsage(0.19, 0.20, now, reset)), "c")
	pool.Add(newUsageClient(t, "d", makeUsage(0.12, 0.20, now, reset)), "d")

	_, got := pool.NextForModelExcluding("", "", nil)
	if got != "d" {
		t.Fatalf("picked %q, want d", got)
	}
}

func TestLeastUsedBreaksTieByWeeklyAndRoundRobin(t *testing.T) {
	pool := NewAccountPool(time.Minute, time.Hour)
	pool.SetStrategy(LeastUsed)
	pool.index = 0
	now := time.Now()
	reset := now.Add(3 * time.Hour)

	// a、b、c 的 5 小时用量在 5% 同档内，但 a 周用量高，应在 b 和 c 之间轮转
	pool.Add(newUsageClient(t, "a", makeUsage(0.10, 0.70, now, reset)), "a")
	pool.Add(newUsageClient(t, "b", makeUsage(0.12, 0.20, now, reset)), "b")
	pool.Add(newUsageClient(t, "c", makeUsage(0.13, 0.22, now, reset)), "c")

	counts := map[string]int{}
	for range 6 {
		_, got := pool.NextForModelExcluding("", "", nil)
		counts[got]++
	}
	if counts["a"] != 0 {
		t.Fatalf("high-weekly account a was picked %d times, want 0", counts["a"])
	}
	if counts["b"] != 3 || counts["c"] != 3 {
		t.Fatalf("counts = %v, want b=3 c=3", counts)
	}
}

func TestLeastUsedDispatchWeightSpreadsAndResetsOnRefresh(t *testing.T) {
	pool := NewAccountPool(time.Minute, time.Hour)
	pool.SetStrategy(LeastUsed)
	pool.index = 0
	t0 := time.Now().Add(-time.Minute)
	reset := time.Now().Add(3 * time.Hour)

	low := newUsageClient(t, "low", makeUsage(0.10, 0.20, t0, reset))
	mid := newUsageClient(t, "mid", makeUsage(0.16, 0.20, t0, reset))
	high := newUsageClient(t, "high", makeUsage(0.80, 0.20, t0, reset))
	pool.Add(low, "low")
	pool.Add(mid, "mid")
	pool.Add(high, "high")

	// 初始 low 比 mid 低 6%（超出 5% 同档），连续派发若干次后临时权重把 low 拉近到 mid 同档内，开始分流给 mid
	counts := map[string]int{}
	for range 6 {
		_, got := pool.NextForModelExcluding("", "", nil)
		counts[got]++
	}
	if counts["low"] == 0 || counts["mid"] == 0 || counts["high"] != 0 {
		t.Fatalf("counts before refresh = %v, want both low and mid used and high=0", counts)
	}

	// 官网用量刷新后（FetchedAt 变化），临时派发计数清零，重新严格按新用量选 low
	t1 := time.Now()
	low.SetCachedUsage(makeUsage(0.10, 0.20, t1, reset))
	mid.SetCachedUsage(makeUsage(0.30, 0.20, t1, reset))
	_, got := pool.NextForModelExcluding("", "", nil)
	if got != "low" {
		t.Fatalf("after refresh picked %q, want low", got)
	}
	if pool.entry("low").dispatches != 1 {
		t.Fatalf("low dispatches after refresh and one pick = %d, want 1", pool.entry("low").dispatches)
	}
}

func TestLeastUsedTreatsExpiredResetAsZero(t *testing.T) {
	pool := NewAccountPool(time.Minute, time.Hour)
	pool.SetStrategy(LeastUsed)
	pool.index = 0
	now := time.Now()

	// a 的 5 小时窗口已过重置时间，应按 0% 参与比较
	pool.Add(newUsageClient(t, "a", makeUsage(0.90, 0.20, now, now.Add(-time.Minute))), "a")
	pool.Add(newUsageClient(t, "b", makeUsage(0.20, 0.20, now, now.Add(2*time.Hour))), "b")

	_, got := pool.NextForModelExcluding("", "", nil)
	if got != "a" {
		t.Fatalf("picked %q, want a with expired reset", got)
	}
}

func TestLeastUsedHandlesMissingUsageAndBusyAccount(t *testing.T) {
	pool := NewAccountPool(time.Minute, time.Hour)
	pool.SetStrategy(LeastUsed)
	pool.index = 0
	now := time.Now()
	reset := now.Add(3 * time.Hour)

	low := newUsageClient(t, "low", makeUsage(0.10, 0.10, now, reset))
	noUsage := newUsageClient(t, "no-usage", nil)
	high := newUsageClient(t, "high", makeUsage(0.80, 0.80, now, reset))
	// 给 no-usage 设成同样 pro 层级以便上下文窗口一致
	noUsage.SetCachedUsage(&gemini.UsageInfo{Tier: "pro", TierCode: 2, FetchedAt: now})

	pool.Add(low, "low")
	pool.Add(noUsage, "no-usage")
	pool.Add(high, "high")

	// low 忙时优先选空闲的 no-usage（均值 45%），而非 high（80%）
	release, ok := low.TryAcquireRequest()
	if !ok {
		t.Fatal("failed to acquire low")
	}
	defer release()

	_, got := pool.NextForModelExcluding("", "", nil)
	if got != "no-usage" {
		t.Fatalf("picked %q, want no-usage when low is busy", got)
	}
}
