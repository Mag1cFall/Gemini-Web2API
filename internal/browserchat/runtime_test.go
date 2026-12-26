package browserchat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestRuntimeProxy(t *testing.T) {
	for _, s := range []string{"http://u:p@localhost:80", "http://example.test/a", "socks5://:90", "https://localhost", "http://localhost:65536", "http://host;direct://"} {
		if _, err := runtimeProxy(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	for _, s := range []string{"", "http://localhost:8888/", "socks5://[::1]:1234"} {
		if _, err := runtimeProxy(s); err != nil {
			t.Errorf("rejected %s", s)
		}
	}
}

const runtimeHTML = `<!doctype html><meta charset=utf-8>
<script>window.WIZ_global_data={oPEP7c:'bot@example.test'}</script>
<button aria-label="Switch model: Auto" class=composer-model-btn onclick="options.hidden=false">Pro</button>
<div hidden id=options>
<button role=menuitemradio disabled><span class=composer-model-row__label>Other</span></button>
<button role=menuitemradio jslog="xFZKLc:W251bGwsInBybyJd" onclick="document.querySelector('.composer-model-btn').setAttribute('aria-label','Switch model: Pro');options.hidden=true"><span class=composer-model-row__label>Pro</span></button></div>
<div contenteditable=true id=editor style="height:80px"></div>
<app-chat-turns-agent><div class=agent-response><div class=msg-text>Old answer</div></div></app-chat-turns-agent>
<button aria-label=Submit onclick="reply(this)">Send</button>
<script>function reply(button){
 button.setAttribute('aria-label','Stop response');
 const query=document.createElement('user-query');query.innerText=editor.innerText;document.body.append(query);
 const node=document.createElement('app-chat-turns-agent');node.innerHTML='<div class=agent-response><div class=msg-text>First</div></div>';document.body.append(node);
 setTimeout(()=>{node.querySelector('.msg-text').innerText+=' part';button.setAttribute('aria-label','Send')},2300)
}</script>`

func TestRuntimeOrigin(t *testing.T) {
	p := runtimePage{origin: "https://gemini.google.com"}
	if !errors.Is(p.validateURL("https://accounts.google.com/ServiceLogin"), ErrLoginRequired) {
		t.Fatal("login not detected")
	}
	for _, s := range []string{"http://gemini.google.com/", "https://gemini.google.com.example.test/", "https://enterprise.gemini.google.com/"} {
		if p.validateURL(s) == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func testChromium(t *testing.T) string {
	t.Helper()
	var exe string
	for _, s := range []string{"chrome", "google-chrome", "chromium", `C:\Program Files\Google\Chrome\Application\chrome.exe`, `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`} {
		if path, err := exec.LookPath(s); err == nil {
			exe = path
			break
		}
	}
	if exe == "" {
		t.Skip("no Chromium installed")
	}
	return exe
}

func TestBrowserSessionSurvivesColdLaunch(t *testing.T) {
	exe := testChromium(t)
	profile, err := NewProfile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.SetCookie(w, &http.Cookie{Name: "example", Value: "yes", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		} else if cookie, e := r.Cookie("example"); e != nil || cookie.Value != "yes" {
			io.WriteString(w, `<a href="https://accounts.google.com/SignIn">Sign in</a>`)
			return
		}
		io.WriteString(w, runtimeHTML)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	r := Runtime{Target: Enterprise, Executable: exe, Profile: profile, Proxy: "http://127.0.0.1:1"}
	for _, path := range []string{"/start", "/first", "/second"} {
		err = r.withPage(ctx, server.URL+path, func(p *runtimePage) error {
			_, e := p.inspect(ctx, true)
			return e
		})
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

func TestRuntimeBrowser(t *testing.T) {
	exe := testChromium(t)
	t.Log(exe)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		html := runtimeHTML
		if r.URL.Path == "/personal" {
			html = strings.NewReplacer("app-chat-turns-agent", "model-response", "<div class=agent-response><div class=msg-text>", "<message-content><div class=markdown>", "</div></div>", "</div></message-content>", ".msg-text", ".markdown", "<script>window.WIZ_global_data={oPEP7c:'bot@example.test'}</script>", "<button aria-label='Google Account (bot@example.test)'>Account</button>").Replace(html)
		}
		io.WriteString(w, html)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r := Runtime{Target: "personal", Executable: exe, Profile: t.TempDir(), Proxy: "http://127.0.0.1:1"}
	err := r.withPage(ctx, server.URL, func(p *runtimePage) error {
		id, err := p.inspect(ctx, true)
		if err != nil {
			return err
		}
		if id.Email != "bot@example.test" || len(id.Models) != 1 || id.Models[0].ID != "gemini-pro" {
			t.Fatalf("unexpected identity %+v", id)
		}
		// A stale matching caption cannot override the conflicting accessible label.
		short, stopWaiting := context.WithTimeout(ctx, 350*time.Millisecond)
		_, err = p.action(short, runtimeAction{"enterprise": true, "email": id.Email, "name": "Pro", "prompt": "wrong"}, "fill")
		stopWaiting()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unverified model was accepted: %v", err)
		}
		var got []string
		snapshot := func(s string) error { got = append(got, s); return nil }
		if err = p.chat(ctx, true, "other@example.test", "gemini-pro", "wrong", snapshot); err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatal(err)
		}
		if err = p.chat(ctx, true, id.Email, "gemini-auto", "wrong", snapshot); err == nil || !strings.Contains(err.Error(), "unavailable") {
			t.Fatal(err)
		}
		if err = p.chat(ctx, true, id.Email, "gemini-pro", "Question\n第二行", snapshot); err != nil {
			return err
		}
		if strings.Join(got, "|") != "First|First part" {
			t.Fatalf("unexpected snapshots %q", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop callback")
	err = r.withPage(ctx, server.URL+"/personal", func(p *runtimePage) error {
		id, err := p.inspect(ctx, false)
		if err != nil {
			return err
		}
		if id.Email != "bot@example.test" || len(id.Models) != 1 || id.Models[0].ID != "gemini-auto" {
			t.Fatal(id)
		}
		return p.chat(ctx, false, id.Email, "", "hi", func(s string) error {
			if s != "First" {
				t.Fatalf("unexpected snapshot %q", s)
			}
			return stop
		})
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	cancel()
	if _, err = r.Inspect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
