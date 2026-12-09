//go:build desktop

package desktop

import "testing"

func TestTrayTooltip(t *testing.T) {
	cases := map[string]string{
		"zh-CN": "Gemini-Web2API · 3/5 就绪",
		"zh-TW": "Gemini-Web2API · 3/5 就緒",
		"en":    "Gemini-Web2API · 3/5 ready",
		"ja":    "Gemini-Web2API · 3/5 利用可能",
		"ko":    "Gemini-Web2API · 3/5 준비됨",
		"fr":    "Gemini-Web2API · 3/5 prêts",
		"de":    "Gemini-Web2API · 3/5 bereit",
	}
	for loc, want := range cases {
		if got := trayTooltip("Gemini-Web2API", loc, 3, 5); got != want {
			t.Errorf("locale %s: got %q, want %q", loc, got, want)
		}
	}
	if got := trayTooltip("Gemini-Web2API", "unknown", 2, 4); got != "Gemini-Web2API · 2/4 ready" {
		t.Errorf("fallback locale: got %q", got)
	}
}
