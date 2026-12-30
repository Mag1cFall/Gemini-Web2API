package browserchat

import (
	"context"
	"testing"
)

func TestIdleBrowsersIsolatedAndBounded(t *testing.T) {
	s := workerSessions{ctx: t.Context()}
	defer s.close()
	closed := map[string]bool{}
	makeBrowser := func(id string) *managedBrowser {
		w := &Window{done: make(chan struct{})}
		w.workerCancel = func() { closed[id] = true; close(w.done) }
		return &managedBrowser{profile: id, window: w}
	}
	a, b, c := makeBrowser("a"), makeBrowser("b"), makeBrowser("c")
	s.put(a)
	s.put(b)
	if s.take("other") != nil || s.take("b") != b || s.take("b") != nil {
		t.Fatal("browser reused across profiles or while leased")
	}
	s.put(b)
	s.put(c)
	if !closed["a"] || closed["b"] || closed["c"] {
		t.Fatal("unexpected eviction")
	}
	if s.take("a") != nil || s.take("b") != b || s.take("c") != c {
		t.Fatal("lost browser")
	}
	b.window.Close()
	c.window.Close()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	s.ctx = ctx
	s.put(makeBrowser("closed"))
	if !closed["closed"] || s.take("closed") != nil {
		t.Fatal("worker shutdown leaked a browser")
	}
}
func TestRestoredWorkspaceTab(t *testing.T) {
	const origin = "https://enterprise.gemini.google.com"
	const workspace = "09574dfa-782e-46e5-9d56-998877665544"
	tabs := []browserTab{{"page", "login", "https://accounts.google.com/"}, {"page", "other", origin + "/u/1/cid/" + workspace + "/"}, {"page", "external", origin + ".example.test/cid/" + workspace + "/"}}
	if id, ambiguous := restoredWorkspaceTab(tabs, origin, workspace, 0); id != "" || ambiguous {
		t.Fatal(id)
	}
	tabs = append(tabs, browserTab{"page", "good", origin + "/cid/" + workspace + "/"})
	if id, ambiguous := restoredWorkspaceTab(tabs, origin, workspace, 0); id != "good" || ambiguous {
		t.Fatal(id)
	}
	tabs = append(tabs, browserTab{"page", "duplicate", origin + "/cid/" + workspace + "/chat/1"})
	if id, ambiguous := restoredWorkspaceTab(tabs, origin, workspace, 0); id != "" || !ambiguous {
		t.Fatal("ambiguous restored tab")
	}
}
func TestManagedWorkspaceGuard(t *testing.T) {
	p := &runtimePage{expectedWorkspace: "09574dfa-782e-46e5-9d56-998877665544"}
	if p.checkWorkspace() == nil {
		t.Fatal("unbound workspace accepted")
	}
	p.workspace = "09574dfa-782e-46e5-9d56-998877665543"
	if p.checkWorkspace() == nil {
		t.Fatal("account changed workspace")
	}
	p.workspace = p.expectedWorkspace
	if p.checkWorkspace() != nil {
		t.Fatal("matched workspace rejected")
	}
}
