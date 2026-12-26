package accounts

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func TestBrowserRelogin(t *testing.T) {
	root, err := os.MkdirTemp("", "gw-relogin-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "w.sock")
	ls, err := net.Listen("unix", socket)
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("GEMINI_BROWSER_SOCKET", socket)
	const email = "owner@example.test"
	const proxy = "http://127.0.0.1:9999"
	identity := browserchat.Identity{Email: email, Enterprise: true, AuthUser: 2, Models: []browserchat.Model{{ID: "gemini-4-neon", Name: "Neon"}}}
	var fail atomic.Bool
	var discards atomic.Int32
	done := make(chan struct{})
	defer func() { ls.Close(); <-done }()
	go func() {
		defer close(done)
		for {
			conn, err := ls.Accept()
			if err != nil {
				return
			}
			var q struct {
				Op, ID, Proxy string
				AuthUser      int
			}
			if json.NewDecoder(conn).Decode(&q) != nil {
				conn.Close()
				continue
			}
			enc := json.NewEncoder(conn)
			switch q.Op {
			case "inspect":
				if q.Proxy != proxy || q.AuthUser != 2 {
					t.Errorf("unexpected account route")
				}
				if fail.Load() {
					_ = enc.Encode(map[string]bool{"Login": true})
				} else {
					_ = enc.Encode(map[string]any{"Identity": identity})
				}
			case "discard":
				discards.Add(1)
			default:
				t.Errorf("unexpected worker op %s", q.Op)
			}
			_ = enc.Encode(map[string]bool{"Done": true})
			conn.Close()
		}
	}()
	for _, disabled := range []bool{false, true} {
		dir := t.TempDir()
		profile, err := browserchat.NewProfile(dir)
		if err != nil {
			t.Fatal(err)
		}
		id := filepath.Base(filepath.Dir(profile))
		path := filepath.Join(filepath.Dir(profile), "storage-state.json")
		f, err := auth.New(path, auth.StorageState{Metadata: auth.Metadata{ID: id, Email: email, Proxy: proxy, Disabled: disabled, Language: "zh-CN", Source: auth.ImportSource{Browser: "browser"}, BrowserTarget: browserchat.Enterprise}})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.Write(); err != nil {
			t.Fatal(err)
		}
		pool := balancer.NewAccountPool(time.Minute, time.Minute)
		m := New(t.Context(), pool, Settings{AuthDir: dir, InitTimeout: time.Second})
		m.register(f.Account(), nil)
		if !disabled {
			pool.MarkFailed(id, gemini.ErrSignedOut)
		}
		if m.BrowserEmail(id) != email {
			t.Fatal("missing original email")
		}
		login, err := m.BeginBrowserRelogin(id)
		if err != nil {
			t.Fatal(err)
		}
		checkOld := func() {
			t.Helper()
			a, err := auth.LoadFiles([]string{dir})
			if err != nil || len(a) != 1 || a[0].Source.BrowserProfile != profile || !browserchat.ValidProfile(profile) || len(m.IDs()) != 1 {
				t.Fatalf("original overwritten %v", err)
			}
		}
		checkOld()
		other := identity
		other.Email = "other@example.test"
		if m.FinishBrowserRelogin(t.Context(), login, other) == nil {
			t.Fatal("wrong Google login accepted")
		}
		checkOld()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if m.FinishBrowserRelogin(ctx, login, identity) == nil {
			t.Fatal("accepted cancelled request")
		}
		checkOld()
		fail.Store(true)
		if m.FinishBrowserRelogin(t.Context(), login, identity) == nil {
			t.Fatal("failed inspection accepted")
		}
		checkOld()
		fail.Store(false)
		for range 2 {
			before := discards.Load()
			if err = m.FinishBrowserRelogin(t.Context(), login, identity); err != nil {
				t.Fatal(err)
			}
			if discards.Load() != before+1 || browserchat.ValidProfile(profile) {
				t.Fatal("obsolete profile was not retired")
			}
			if m.FinishBrowserRelogin(t.Context(), login, identity) == nil {
				t.Fatal("consumed login reused")
			}
			a, err := auth.LoadFiles([]string{dir})
			if err != nil || len(a) != 1 || a[0].ID != id || a[0].File.Path() != path || a[0].Disabled != disabled || a[0].Source.AuthUser != 2 || a[0].Source.BrowserProfile != login.Profile || a[0].ProxyURL != proxy || a[0].Source.Language != "zh-CN" {
				t.Fatalf("lost settings or generated duplicate: %v", err)
			}
			if len(m.IDs()) != 1 || len(pool.Status().Accounts) != 1 {
				t.Fatal("duplicate account")
			}
			if !disabled && (m.state(id) != balancer.StateReady || pool.Client(id).Email() != email) {
				t.Fatal("account did not recover")
			}
			if disabled && m.state(id) != balancer.StateDisabled {
				t.Fatal("disabled account re-enabled")
			}
			profile = login.Profile
			login, err = m.BeginBrowserRelogin(id)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err = m.Remove(id); err != nil {
			t.Fatal(err)
		}
		if m.FinishBrowserRelogin(t.Context(), login, identity) == nil || len(m.IDs()) != 0 {
			t.Fatal("removed account restored by stale window")
		}
		if err = browserchat.Discard(login.Profile); err != nil {
			t.Fatal(err)
		}
	}
}
