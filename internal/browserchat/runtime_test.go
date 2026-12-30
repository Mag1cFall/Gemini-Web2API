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

// TestComposerMultiline checks the renderer before clicking send, including
// empty paragraphs, pasted indentation and a controlled editor changing text.
func TestComposerMultiline(t *testing.T) {
	exe := testChromium(t)
	const question = "You are a helpful AI assistant.\n\n# Rules\n\n  - one  two\n    - nested\n\n\n\treturn '你好🦊'\n\n<|im_start|>user\nhi\n<|im_end|>\n<|im_start|>assistant\n"
	const original = `<div contenteditable=true id=editor style="height:80px"></div>`
	const div = `<div contenteditable=true id=editor style="height:80px;white-space:pre-wrap"></div>`
	for _, tc := range []struct{ name, editor, alter string }{
		{"rich", original, ""}, {"prewrap", div, ""}, {"paragraph", `<div contenteditable=true id=editor><p><br></p></div>`, ""}, {"textarea", `<textarea id=editor></textarea>`, ""},
		{"lost text", div, `editor.firstChild.deleteData(0, 1)`}, {"extra text", div, `editor.append('x')`}, {"lost blank line", div, `editor.querySelector('div:has(br)').remove()`}, {"lost indentation", div, `editor.querySelectorAll('div')[2].textContent=' - one  two'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			html := strings.Replace(runtimeHTML, original, tc.editor, 1) + `<script>let sends=0;reply=()=>{sends++}</script>`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, html) }))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			r := Runtime{Executable: exe, Target: Enterprise, Profile: t.TempDir(), Proxy: "http://127.0.0.1:1"}
			err := r.withPage(ctx, server.URL, func(p *runtimePage) error {
				a := runtimeAction{"enterprise": true, "email": "bot@example.test", "model": "gemini-pro", "name": "Pro", "prompt": question}
				for _, op := range []string{"open", "choose", "fill"} {
					if _, err := p.action(ctx, a, op); err != nil {
						return err
					}
				}
				if tc.alter != "" {
					if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": tc.alter}, nil); err != nil {
						return err
					}
				}
				_, err := p.action(ctx, a, "send")
				want := 1
				if tc.alter != "" {
					want = 0
					if !errors.Is(err, ErrComposerMismatch) {
						t.Errorf("modified prompt: %v", err)
					}
				} else if err != nil {
					return err
				}
				var count struct{ Result struct{ Value int } }
				if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": "sends", "returnByValue": true}, &count); err != nil {
					return err
				}
				if count.Result.Value != want {
					t.Errorf("clicked %d times, want %d", count.Result.Value, want)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgentComposer(t *testing.T) {
	exe := testChromium(t)
	prompt := "Agent context\n" + strings.Repeat("  - 例子\n\treturn 'a  b'\n\n", 4096) + "<script>invalid()</script> 🦊"
	const original = `<div contenteditable=true id=editor style="height:80px"></div>`
	for _, tc := range []struct{ name, editor, before string }{
		{"rich", original, ""},
		{"paragraph", `<div contenteditable=true id=editor><p><br></p></div>`, ""},
		{"textarea", `<textarea id=editor></textarea>`, ""},
		{"intercepted", original, `editor.onbeforeinput=e=>{e.preventDefault();editor.textContent=e.data.slice(0,-1)}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			html := strings.Replace(runtimeHTML, original, tc.editor, 1) + `<script>
			let clicks=0, events=0, exact=false;reply=()=>clicks++
			editor.oninput=e=>{events++;exact=(editor.value??editor.innerText)===e.data}
			` + tc.before + `</script>`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, html) }))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r := Runtime{Executable: exe, Target: Enterprise, Profile: t.TempDir(), Proxy: "http://127.0.0.1:1"}
			err := r.withPage(ctx, server.URL, func(p *runtimePage) error {
				a := runtimeAction{"enterprise": true, "email": "bot@example.test", "model": "gemini-pro", "name": "Pro", "prompt": prompt}
				for _, op := range []string{"open", "choose", "fill"} {
					if _, err := p.action(ctx, a, op); err != nil {
						return err
					}
				}
				_, err := p.action(ctx, a, "send")
				check := "clicks===1 && events===1 && exact && !editor.querySelector('script')"
				if tc.before != "" {
					check = "clicks===0 && events===0"
					if !errors.Is(err, ErrComposerMismatch) {
						t.Errorf("intercepted fill: %v", err)
					}
				} else if err != nil {
					return err
				}
				var state struct{ Result struct{ Value bool } }
				if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": check, "returnByValue": true}, &state); err != nil {
					return err
				}
				if !state.Result.Value {
					t.Errorf("editor failed %s", check)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestComposerFillFailure(t *testing.T) {
	for _, tc := range []struct {
		op   string
		err  error
		want bool
	}{
		{"fill", context.DeadlineExceeded, true}, {"fill", errors.New("Chromium connection closed"), true},
		{"fill", errSignInLink, false}, {"fill", context.Canceled, false}, {"send", context.DeadlineExceeded, false},
		{"fill", &pageWaitError{reason: "Gemini model selection not confirmed"}, false},
	} {
		if errors.Is(&actionFailure{tc.op, tc.err}, ErrComposerFill) != tc.want {
			t.Errorf("unexpected classification for %s %v", tc.op, tc.err)
		}
	}
}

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
