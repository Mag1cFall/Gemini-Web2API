package auth

import (
	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
	"os"
	"path/filepath"
	"testing"
)

func TestBrowserProfileRoundtrip(t *testing.T) {
	root := t.TempDir()
	profile, err := browserchat.NewProfile(root)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := LoadFiles([]string{root}); err != nil || len(list) > 0 {
		t.Fatal("incomplete login was registered")
	}
	folder := filepath.Dir(profile)
	id := filepath.Base(folder)
	path := filepath.Join(folder, "storage-state.json")
	state := StorageState{Metadata: Metadata{Source: ImportSource{Browser: "browser"}, BrowserTarget: "enterprise", ID: id, Email: "example@example.test"}}
	f, err := New(path, state)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Write(); err != nil {
		t.Fatal(err)
	}
	if err = f.SetDisabled(true); err != nil {
		t.Fatal(err)
	}
	list, err := LoadFiles([]string{root})
	if err != nil || len(list) != 1 {
		t.Fatalf("restore: %v", err)
	}
	a := list[0]
	if !a.Disabled || a.Source.BrowserProfile != profile || a.Source.ExpectedEmail != state.Metadata.Email || a.Source.BrowserTarget != "enterprise" || len(a.Source.Cookies) != 0 || a.Source.Save != nil {
		t.Fatal("wrong account after restore")
	}
	for _, invalid := range []string{"../outside", id, "browser-00000000000000000000000000000000", "profile", filepath.Join(id, "profile")} {
		state.Metadata.BrowserProfileID = invalid
		if _, err := New(path, state); err == nil {
			t.Fatal("browser profile binding accepted invalid path")
		}
	}
	state.Metadata.BrowserProfileID = ""
	state.Metadata.BrowserTarget = "unknown"
	if _, err := New(path, state); err == nil {
		t.Fatal("unrecognized site accepted")
	}
	state.Metadata.BrowserTarget = "enterprise"
	state.Cookies = []StateCookie{{Name: "fixture"}}
	if _, err := New(path, state); err == nil {
		t.Fatal("mixed credential sources accepted")
	}
	if err = browserchat.Discard(root); err == nil {
		t.Fatal("unrelated path accepted")
	}
	if err = browserchat.Discard(profile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("discard removed other files")
	}
	if _, err := Load(path); err == nil {
		t.Fatal("missing profile accepted")
	}
}
