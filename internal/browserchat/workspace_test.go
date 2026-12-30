package browserchat

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnterpriseWorkspaceRouting(t *testing.T) {
	const id = "09574dfa-782e-46e5-9d56-998877665544"
	const origin = "https://enterprise.gemini.google.com"
	for raw, want := range map[string]string{
		origin + "/cid/" + id + "/":                                  id,
		origin + "/u/2/cid/" + id + "/chat/private?source=x#session": id,
		origin + "/cid/" + id:                                        id,
		origin + "/u/2/":                                             "", origin + "/cid/invalid/": "", origin + "/cid/" + id + "%2Fetc": "",
		origin + "/app?next=/cid/" + id + "/": "", origin + ".example.test/cid/" + id + "/": "",
		"https://gemini.google.com/cid/" + id + "/": "", "https://accounts.google.com/cid/" + id + "/": "",
	} {
		if got := workspaceFromURL(raw); got != want {
			t.Errorf("wrong workspace for %s: %q", raw, got)
		}
	}
	for _, tc := range []struct {
		target string
		slot   int
		want   string
	}{{Enterprise, 0, origin + "/cid/" + id + "/"}, {Enterprise, 2, origin + "/u/2/cid/" + id + "/"}, {Personal, 0, "https://gemini.google.com/app"}} {
		addr, err := (Runtime{Target: tc.target, AuthUser: tc.slot, workspace: id}).address()
		if err != nil || addr != tc.want {
			t.Fatalf("%q, %v", addr, err)
		}
	}
	if _, err := (Runtime{Target: Enterprise, workspace: "../other"}).address(); err == nil {
		t.Fatal("invalid route accepted")
	}
}
func TestReloginRequiresSameWorkspace(t *testing.T) {
	p, err := NewProfile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "09574dfa-782e-46e5-9d56-998877665544"
	if err = rememberWorkspace(p, id); err != nil {
		t.Fatal(err)
	}
	r := Runtime{Target: Enterprise, PreviousProfile: p, ExpectedEmail: "bot@example.test"}
	if r.checkRelogin(Identity{Email: "Bot@example.test", workspace: id}) != nil {
		t.Fatal("same account refused")
	}
	for _, v := range []Identity{{Email: "other@example.test", workspace: id}, {Email: "bot@example.test", workspace: "09574dfa-782e-46e5-9d56-998877665543"}, {Email: "bot@example.test"}} {
		if r.checkRelogin(v) != ErrBrowserMismatch {
			t.Fatal("unrelated identity accepted")
		}
	}
}

func TestEnterpriseWorkspacePersists(t *testing.T) {
	const id = "09574dfa-782e-46e5-9d56-998877665544"
	p, err := NewProfile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readWorkspace(p); err != nil || got != "" {
		t.Fatal("existing profile", err)
	}
	for i := 0; i < 2; i++ {
		if err := rememberWorkspace(p, id); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := readWorkspace(p); err != nil || got != id {
		t.Fatalf("restore %q %v", got, err)
	}
	if err := rememberWorkspace(p, "abcd4dfa-782e-46e5-9d56-998877665544"); err == nil {
		t.Fatal("rebound to another workspace")
	}
	if err := os.WriteFile(filepath.Join(p, workspaceFile), []byte("https://other.example/"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readWorkspace(p); err == nil {
		t.Fatal("invalid stored route accepted")
	}
}
