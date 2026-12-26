package browserchat

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBrowserWorkerScope(t *testing.T) {
	root := t.TempDir()
	sessions := &workerSessions{ctx: t.Context()}
	defer sessions.close()
	for _, id := range []string{"", "../other", "browser-../sensitive", "browser-0123456789abcdef0123456789abcdef/.."} {
		if sessions.performWorker(t.Context(), workerRequest{Op: "discard", ID: id}, root, root, nil) == nil {
			t.Fatal("unsafe profile accepted")
		}
	}
	profile, err := NewProfile(root)
	if err != nil {
		t.Fatal(err)
	}
	id := browserID(profile)
	if sessions.performWorker(t.Context(), workerRequest{Op: "login", Target: Enterprise, ID: id}, root, root, nil) == nil {
		t.Fatal("existing account reopened for login")
	}
	if sessions.performWorker(t.Context(), workerRequest{Op: "shell", Target: Enterprise, ID: id}, root, root, nil) == nil {
		t.Fatal("unknown operation accepted")
	}
	if err := sessions.performWorker(t.Context(), workerRequest{Op: "discard", ID: id}, root, root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("profile not removed")
	}
}
func TestBrowserWorkerStream(t *testing.T) {
	dir, err := os.MkdirTemp("", "gw-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "test.sock")
	ls, err := net.Listen("unix", socket)
	if err != nil {
		t.Skip(err)
	}
	defer ls.Close()
	t.Setenv(workerEnv, socket)
	p, err := NewProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := Runtime{Profile: p, Target: Enterprise}
	go func() {
		for i := 0; i < 4; i++ {
			c, e := ls.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			var q workerRequest
			if json.NewDecoder(c).Decode(&q) != nil || q.ID != browserID(p) {
				return
			}
			enc := json.NewEncoder(c)
			switch q.Op {
			case "inspect":
				_ = enc.Encode(workerReply{Identity: &Identity{Email: "bot@example.test", Enterprise: true}})
			case "chat":
				if q.Email == "wrong" {
					_ = enc.Encode(workerReply{Login: true})
					continue
				}
				for _, text := range []string{"a", "ab"} {
					_ = enc.Encode(workerReply{Snapshot: text})
				}
			case "login":
				_ = enc.Encode(workerReply{Window: true})
				var b [1]byte
				_, _ = c.Read(b[:])
				return
			}
			_ = enc.Encode(workerReply{Done: true})
		}
	}()
	if id, err := r.Inspect(ctx); err != nil || !id.Enterprise || id.Email != "bot@example.test" {
		t.Fatal(id, err)
	}
	var snapshots string
	if err := r.Chat(ctx, "bot@example.test", "gemini-neon", "ask", func(s string) error { snapshots += s; return nil }); err != nil || snapshots != "aab" {
		t.Fatal(snapshots, err)
	}
	if !errors.Is(r.Chat(ctx, "wrong", "gemini-neon", "ask", func(s string) error { return nil }), ErrLoginRequired) {
		t.Fatal("lost auth failure")
	}
	w, err := Open(ctx, p, Enterprise, "remote", "")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if !w.Closed() {
		t.Fatal("login still open")
	}
}
