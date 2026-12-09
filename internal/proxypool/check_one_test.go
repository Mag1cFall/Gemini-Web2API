package proxypool

import (
	"context"
	"testing"
	"time"
)

func TestCheckOneMatchesRedactedAndStoresExitIP(t *testing.T) {
	raw1 := "http://user:secret@127.0.0.1:8081"
	raw2 := "http://user:secret@127.0.0.1:8082"
	pool := New([]string{raw1, raw2})

	probed := []string{}
	status, moved, ok := pool.CheckOne(context.Background(), Redact(raw1), func(_ context.Context, proxyURL string) (time.Duration, string, error) {
		probed = append(probed, proxyURL)
		return 42 * time.Millisecond, "203.0.113.42", nil
	})
	if !ok {
		t.Fatal("expected redacted URL to match pool entry")
	}
	if len(probed) != 1 || probed[0] != raw1 {
		t.Fatalf("probed = %v, want [%s]", probed, raw1)
	}
	if len(moved) != 0 {
		t.Fatalf("moved = %v, want empty", moved)
	}
	if !status.Healthy || status.ExitIP != "203.0.113.42" || status.LatencyMS != 42 {
		t.Fatalf("unexpected status: %+v", status)
	}
	list := pool.Status()
	if list[0].ExitIP != "203.0.113.42" || list[1].ExitIP != "" || !list[1].CheckedAt.IsZero() {
		t.Fatalf("unexpected pool status: %+v", list)
	}
}

func TestBatchCheckFailureClearsExitIP(t *testing.T) {
	raw := "http://127.0.0.1:8081"
	pool := New([]string{raw})
	status, _, ok := pool.CheckOne(context.Background(), raw, func(_ context.Context, _ string) (time.Duration, string, error) {
		return 15 * time.Millisecond, "198.51.100.7", nil
	})
	if !ok || status.ExitIP != "198.51.100.7" {
		t.Fatalf("setup CheckOne status = %+v, ok=%v", status, ok)
	}
	pool.Check(context.Background(), func(_ context.Context, _ string) (time.Duration, error) {
		return 0, context.DeadlineExceeded
	})
	after := pool.Status()
	if after[0].Healthy || after[0].ExitIP != "" {
		t.Fatalf("after failed batch check: healthy=%v exit_ip=%q, want unhealthy with empty exit_ip", after[0].Healthy, after[0].ExitIP)
	}
}

func TestCheckOneDistinguishesSameUserDifferentPassword(t *testing.T) {
	raw1 := "http://user:pass-one@127.0.0.1:8081"
	raw2 := "http://user:pass-two@127.0.0.1:8081"
	pool := New([]string{raw1, raw2})
	statuses := pool.Status()
	if len(statuses) != 2 {
		t.Fatalf("statuses = %+v", statuses)
	}
	if statuses[0].ID == "" || statuses[1].ID == "" || statuses[0].ID == statuses[1].ID {
		t.Fatalf("expected distinct pool proxy IDs, got %+v", statuses)
	}
	var probed []string
	_, _, ok := pool.CheckOne(context.Background(), statuses[1].ID, func(_ context.Context, proxyURL string) (time.Duration, string, error) {
		probed = append(probed, proxyURL)
		return 10 * time.Millisecond, "198.51.100.2", nil
	})
	if !ok {
		t.Fatal("expected match for second proxy")
	}
	if len(probed) != 1 || probed[0] != raw2 {
		t.Fatalf("probed = %v, want [%s]", probed, raw2)
	}
	probed = nil
	_, _, ok = pool.CheckOne(context.Background(), statuses[0].ID, func(_ context.Context, proxyURL string) (time.Duration, string, error) {
		probed = append(probed, proxyURL)
		return 10 * time.Millisecond, "198.51.100.1", nil
	})
	if !ok || len(probed) != 1 || probed[0] != raw1 {
		t.Fatalf("first proxy probed = %v, ok=%v, want [%s]", probed, ok, raw1)
	}
}

func TestCheckOneSuccessClearsCaptchaBlockAndKeepsAccountBound(t *testing.T) {
	raw1 := "http://127.0.0.1:8081"
	raw2 := "http://127.0.0.1:8082"
	pool := New([]string{raw1, raw2})
	if got := pool.Assign("acc-1"); got != raw1 {
		t.Fatalf("Assign(acc-1) = %q, want %q", got, raw1)
	}
	pool.Block(raw1, time.Now().Add(2*time.Hour))

	status, moved, ok := pool.CheckOne(context.Background(), raw1, func(_ context.Context, _ string) (time.Duration, string, error) {
		return 20 * time.Millisecond, "198.51.100.10", nil
	})
	if !ok {
		t.Fatal("expected CheckOne match")
	}
	if !status.Healthy || status.ExitIP != "198.51.100.10" {
		t.Fatalf("status = %+v, want healthy with exit IP", status)
	}
	if !status.BlockedUntil.IsZero() {
		t.Fatalf("BlockedUntil = %v, want zero after healthy CheckOne", status.BlockedUntil)
	}
	if len(moved) != 0 {
		t.Fatalf("moved = %v, want empty when CheckOne succeeds", moved)
	}
}
