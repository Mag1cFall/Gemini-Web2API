package gemini

import (
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    req,
	}, nil
}

// TestChromeClientSetCookieJarConcurrentWithDoAndDoNoCookie 验证续签替换 CookieJar 与并发 Do、DoNoCookie 不存在数据竞争，且 DoNoCookie 不携带 Cookie
func TestChromeClientSetCookieJarConcurrentWithDoAndDoNoCookie(t *testing.T) {
	raw, err := NewHTTPClient(5*time.Second, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cc := raw.(*chromeClient)
	cc.client.Transport = stubRoundTripper{}
	cc.noCookieClient.Transport = stubRoundTripper{}
	defer cc.CloseIdleConnections()

	target, _ := url.Parse("https://www.google.com/g/collect")
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 80 {
			jar := newCookieJar()
			jar.SetCookies(target, []*http.Cookie{{Name: "SID", Value: "v"}})
			cc.SetCookieJar(jar)
		}
	}()
	go func() {
		defer wg.Done()
		for range 80 {
			req, _ := http.NewRequest(http.MethodGet, target.String(), nil)
			resp, err := cc.Do(req)
			if err != nil {
				t.Errorf("Do: %v", err)
				return
			}
			resp.Body.Close()
		}
	}()
	go func() {
		defer wg.Done()
		for range 80 {
			req, _ := http.NewRequest(http.MethodGet, target.String(), nil)
			resp, err := cc.DoNoCookie(req)
			if err != nil {
				t.Errorf("DoNoCookie: %v", err)
				return
			}
			resp.Body.Close()
			if got := req.Header.Get("Cookie"); got != "" {
				t.Errorf("DoNoCookie sent Cookie %q", got)
				return
			}
		}
	}()
	wg.Wait()
}
