package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/accounts"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/gin-gonic/gin"
)

func TestBrowserLoginNetwork(t *testing.T) {
	t.Setenv("GEMINI_BROWSER_PROXY", "direct")
	if browserLoginProxy() != "" {
		t.Fatal("direct setting ignored")
	}
	t.Setenv("GEMINI_BROWSER_PROXY", " http://127.0.0.1:8000 ")
	if browserLoginProxy() != "http://127.0.0.1:8000" {
		t.Fatal("browser setting ignored")
	}
}

func TestBrowserLoginAuthorization(t *testing.T) {
	cfg := config.Config{AdminAuthEnabled: true}
	h := handler{Deps: Deps{Settings: NewSettings("", cfg, nil)}}
	router := gin.New()
	h.mountBrowserLogin(router.Group("/api", h.guard))
	first, second := h.sessions.create(), h.sessions.create()
	defer h.sessions.clear()
	session := h.sessions.lookup(first)
	ctx, cancel := context.WithTimeout(session.ctx, time.Minute)
	defer cancel()
	h.loginWindows.current = &loginWindow{id: "test-id", owner: session, mode: "remote", target: "enterprise", ctx: ctx, cancel: cancel, relogin: &accounts.BrowserRelogin{ID: "original", Email: "owner@example.test", Proxy: "secret-proxy", Profile: "private-profile"}}
	get := func(target, token, origin string, https bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://service.test/api/browser-login"+target, nil)
		if https {
			req.Header.Set("X-Forwarded-Proto", "https")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct {
		path, token, origin string
		secure              bool
		want                int
	}{
		{"/test-id", "", "", true, 401}, {"/test-id", first, "", false, 403}, {"/test-id", second, "", true, 404}, {"/test-id/view", second, "https://service.test", true, 404}, {"/test-id/view", first, "", true, 403}, {"/test-id", first, "https://other.test", true, 403}, {"/test-id", first, "http://service.test", true, 403}, {"/test-id", first, "https://service.test", true, 200},
	} {
		if got := get(tc.path, tc.token, tc.origin, tc.secure); got.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.path, got.Code, tc.want)
		}
	}
	if response := get("", second, "", true); strings.Contains(response.Body.String(), "test-id") {
		t.Fatal("leaked login id")
	}
	if response := get("", first, "", true); !strings.Contains(response.Body.String(), "test-id") || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("resume not available")
	}
	if response := get("", first, "", true); !strings.Contains(response.Body.String(), "original") || !strings.Contains(response.Body.String(), "owner@example.test") || strings.Contains(response.Body.String(), "secret-proxy") || strings.Contains(response.Body.String(), "private-profile") {
		t.Fatal("unsafe re-login status")
	}
	h.sessions.remove(first)
	if ctx.Err() == nil {
		t.Fatal("logout did not revoke view")
	}
}

func TestBrowserLoginRejectsUnknownTarget(t *testing.T) {
	h := handler{Deps: Deps{Settings: NewSettings("", config.Config{}, nil)}}
	router := gin.New()
	h.mountBrowserLogin(router.Group("/api", h.guard))
	for _, tc := range []struct {
		mime string
		want int
	}{{"application/json", 400}, {"text/plain", 403}} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/browser-login", strings.NewReader(`{"target":"https://other.example/"}`))
		req.RemoteAddr = "127.0.0.1:24545"
		req.Header.Set("Content-Type", tc.mime)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatal(rec.Code)
		}
	}
}
