package browserchat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPreparedPageBoundToDocument(t *testing.T) {
	const origin = "https://enterprise.gemini.google.com"
	p := &runtimePage{origin: origin}
	w := preparedPage{loader: "first", address: origin + "/cid/example/", created: time.Now()}
	if !w.matches(p, w.loader, w.address) {
		t.Fatal("matching document refused")
	}
	for _, tc := range []struct{ loader, addr string }{{"", w.address}, {"next", w.address}, {w.loader, w.address + "chat/1"}, {w.loader, origin + "/"}, {w.loader, "https://accounts.google.com/"}} {
		if w.matches(p, tc.loader, tc.addr) {
			t.Fatal("unrelated document accepted")
		}
	}
	w.created = time.Now().Add(-3 * time.Minute)
	if w.valid(t.Context(), p) {
		t.Fatal("stale document accepted")
	}
}

func TestPreparedBrowserRejectsConversationAndDraft(t *testing.T) {
	exe := testChromium(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := runtimeHTML
		if r.URL.Path == "/draft" {
			body = strings.ReplaceAll(body, "app-chat-turns-agent", "old-turn")
			body = strings.Replace(body, `height:80px"></div>`, `height:80px">existing draft</div>`, 1)
		}
		io.WriteString(w, body)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r := Runtime{Executable: exe, Target: Enterprise, Profile: t.TempDir(), Proxy: "http://127.0.0.1:1"}
	for _, path := range []string{"/chat", "/draft"} {
		err := r.withPage(ctx, server.URL+path, func(p *runtimePage) error {
			p.prepared = true
			return p.chat(ctx, true, "bot@example.test", "gemini-pro", "must not send", func(string) error { t.Fatal("unexpected output"); return nil })
		})
		if err == nil || !strings.Contains(err.Error(), "prepared page is not empty") {
			t.Errorf("%s: %v", path, err)
		}
	}
}
