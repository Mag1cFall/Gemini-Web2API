package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestFetchExitIPFallsBackWhenFirstEndpointHangs 验证首个出口 IP 端点卡顿时，仍能在超时内从其余可达端点取回有效出口 IP
func TestFetchExitIPFallsBackWhenFirstEndpointHangs(t *testing.T) {
	releaseHang := make(chan struct{})
	t.Cleanup(func() { close(releaseHang) })

	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-releaseHang:
		case <-r.Context().Done():
		}
	}))
	defer hangSrv.Close()

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway"))
	}))
	defer badSrv.Close()

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("203.0.113.7\n"))
	}))
	defer okSrv.Close()

	orig := exitIPServices
	exitIPServices = []string{hangSrv.URL, badSrv.URL, okSrv.URL}
	t.Cleanup(func() { exitIPServices = orig })

	start := time.Now()
	got := fetchExitIP(context.Background(), "")
	elapsed := time.Since(start)
	if got != "203.0.113.7" {
		t.Fatalf("fetchExitIP() = %q, want %q (elapsed %v)", got, "203.0.113.7", elapsed)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("fetchExitIP() took %v, expected fast fallback without waiting full timeout", elapsed)
	}
}
