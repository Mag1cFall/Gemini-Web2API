package gemini

import (
	"net/url"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

// TestBareGoogleDomainCookieReachesGemini 验证导入的 Cookie 域写成不带前导点的 google.com 时仍发往 gemini.google.com，__Host- 前缀的 Cookie 保持只属于写明的主机
func TestBareGoogleDomainCookieReachesGemini(t *testing.T) {
	jar := newCookieJar()
	for _, cookie := range []Cookie{
		{Name: "__Secure-1PSID", Value: "sid", Domain: "google.com", Secure: true},
		{Name: "__Host-GAPS", Value: "gaps", Domain: "google.com", Secure: true},
	} {
		cookie = normalizeCookie(cookie, "gemini.google.com")
		target, err := cookieURL(cookie)
		if err != nil {
			t.Fatal(err)
		}
		jar.SetCookies(target, []*http.Cookie{toHTTPCookie(cookie)})
	}
	gemini, _ := url.Parse("https://gemini.google.com/app")
	sent := map[string]string{}
	for _, cookie := range jar.Cookies(gemini) {
		sent[cookie.Name] = cookie.Value
	}
	if sent["__Secure-1PSID"] != "sid" {
		t.Errorf("bare google.com cookie not sent to gemini.google.com: %v", sent)
	}
	if _, leaked := sent["__Host-GAPS"]; leaked {
		t.Errorf("__Host- cookie sent to another host: %v", sent)
	}
}
