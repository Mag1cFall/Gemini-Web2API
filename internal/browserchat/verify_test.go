package browserchat

import (
	"errors"
	"testing"
)

func TestVerifySelectsGeminiPageOnly(t *testing.T) {
	const origin = "https://enterprise.gemini.google.com"
	tabs := []browserTab{
		{"page", "a", "https://accounts.google.com/SignIn"},
		{"iframe", "b", origin + "/"},
		{"page", "c", origin + ".example.test/"},
		{"page", "d", "https://gemini.google.com/app"},
		{"page", "e", "http://enterprise.gemini.google.com/"},
	}
	if _, err := selectGeminiTab(tabs, origin); !errors.Is(err, ErrLoginRequired) {
		t.Fatal(err)
	}
	tabs = append(tabs, browserTab{"page", "f", origin + "/u/2/chat/42"})
	if id, err := selectGeminiTab(tabs, origin); err != nil || id != "f" {
		t.Fatal(id, err)
	}
	tabs = append(tabs, browserTab{"page", "g", origin + "/u/1/"})
	if _, err := selectGeminiTab(tabs, origin); !errors.Is(err, ErrMultiplePages) {
		t.Fatal(err)
	}
}
func TestVerifyRetainsOnlyAccountSlot(t *testing.T) {
	for path, want := range map[string]int{"/u/2/chat/123?x=1#test": 2, "/u/42": 42, "/u/1-foo": 0, "/u/-1/": 0, "/other/u/2/": 0, "/u/12345/": 0, "/": 0} {
		if got := accountSlot("https://enterprise.gemini.google.com" + path); got != want {
			t.Errorf("slot %q = %d, want %d", path, got, want)
		}
	}
	for _, tc := range []struct {
		target string
		slot   int
		want   string
	}{{Enterprise, 2, "https://enterprise.gemini.google.com/u/2/"}, {Enterprise, 0, "https://enterprise.gemini.google.com/"}, {Personal, 2, "https://gemini.google.com/u/2/app"}} {
		addr, err := (Runtime{Target: tc.target, AuthUser: tc.slot}).address()
		if err != nil || addr != tc.want {
			t.Fatalf("%q, %v", addr, err)
		}
	}
}
