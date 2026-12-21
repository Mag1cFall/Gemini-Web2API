package gemini

import (
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/Mag1cFall/fhttp"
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

type stubH2Transport struct {
	fn     func(*fhttp.Request) (*fhttp.Response, error)
	calls  atomic.Int32
	closed atomic.Int32
}

func (s *stubH2Transport) RoundTrip(req *fhttp.Request) (*fhttp.Response, error) {
	s.calls.Add(1)
	return s.fn(req)
}

func (s *stubH2Transport) CloseIdleConnections() {
	s.closed.Add(1)
}

func fhttpResponse(status int, location string) *fhttp.Response {
	header := make(fhttp.Header)
	if location != "" {
		header.Set("Location", location)
	}
	return &fhttp.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader("ok")),
	}
}

func TestChromeTransportDirectIPv6SorryFallsBackToIPv4(t *testing.T) {
	clearDirectIPv6Blocked()
	t.Cleanup(clearDirectIPv6Blocked)

	primary := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return fhttpResponse(http.StatusFound, "https://www.google.com/sorry/index?continue=https://gemini.google.com/app"), nil
	}}
	ipv4 := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return fhttpResponse(http.StatusOK, ""), nil
	}}
	tr := &chromeTransport{transport: primary, ipv4Transport: ipv4, direct: true}
	tr.usedIPv6.Store(true)

	req, _ := http.NewRequest(http.MethodGet, "https://gemini.google.com/app", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("first RoundTrip: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, want 200", resp.StatusCode)
	}
	if primary.calls.Load() != 1 || ipv4.calls.Load() != 1 {
		t.Fatalf("calls primary=%d ipv4=%d, want 1/1", primary.calls.Load(), ipv4.calls.Load())
	}
	if !preferDirectIPv4(time.Now()) {
		t.Fatalf("expected preferDirectIPv4 to be enabled after fallback")
	}

	req2, _ := http.NewRequest(http.MethodGet, "https://gemini.google.com/app", nil)
	resp2, err := tr.RoundTrip(req2)
	if err != nil {
		t.Fatalf("second RoundTrip: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}
	if primary.calls.Load() != 1 || ipv4.calls.Load() != 2 {
		t.Fatalf("second calls primary=%d ipv4=%d, want 1/2", primary.calls.Load(), ipv4.calls.Load())
	}
}

func TestChromeTransportDirectIPv4FallbackSkippedWhenIPv4AlsoSorryOrNotIPv6(t *testing.T) {
	clearDirectIPv6Blocked()
	t.Cleanup(clearDirectIPv6Blocked)

	sorry := "https://www.google.com/sorry/index?continue=https://gemini.google.com/app"
	primary := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return fhttpResponse(http.StatusFound, sorry), nil
	}}
	ipv4 := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return fhttpResponse(http.StatusFound, sorry), nil
	}}
	tr := &chromeTransport{transport: primary, ipv4Transport: ipv4, direct: true}
	tr.usedIPv6.Store(true)

	req, _ := http.NewRequest(http.MethodGet, "https://gemini.google.com/app", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	if preferDirectIPv4(time.Now()) {
		t.Fatalf("preferDirectIPv4 should not be enabled when IPv4 also returns /sorry")
	}

	// Already IPv4: should not retry via ipv4Transport
	tr.usedIPv6.Store(false)
	ipv4CallsBefore := ipv4.calls.Load()
	req2, _ := http.NewRequest(http.MethodGet, "https://gemini.google.com/app", nil)
	resp2, err := tr.RoundTrip(req2)
	if err != nil {
		t.Fatalf("RoundTrip ipv4-only: %v", err)
	}
	resp2.Body.Close()
	if ipv4.calls.Load() != ipv4CallsBefore {
		t.Fatalf("ipv4Transport should not be called when primary did not use IPv6")
	}
}

func TestChromeTransportDirectIPv4ErrorRecoversToPrimary(t *testing.T) {
	clearDirectIPv6Blocked()
	t.Cleanup(clearDirectIPv6Blocked)

	markDirectIPv6Blocked(time.Now().Add(time.Hour))
	primary := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return fhttpResponse(http.StatusOK, ""), nil
	}}
	ipv4 := &stubH2Transport{fn: func(*fhttp.Request) (*fhttp.Response, error) {
		return nil, errors.New("network is unreachable")
	}}
	tr := &chromeTransport{transport: primary, ipv4Transport: ipv4, direct: true}

	req, _ := http.NewRequest(http.MethodGet, "https://gemini.google.com/app", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if preferDirectIPv4(time.Now()) {
		t.Fatalf("preferDirectIPv4 should be cleared after IPv4 dial failure")
	}
	if primary.calls.Load() != 1 || ipv4.calls.Load() != 1 {
		t.Fatalf("calls primary=%d ipv4=%d, want 1/1", primary.calls.Load(), ipv4.calls.Load())
	}
}
