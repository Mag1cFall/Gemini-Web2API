package gemini

import (
	"context"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

type cookieMutatingTelemetryStub struct {
	*telemetryStubClient
}

func (s *cookieMutatingTelemetryStub) Do(req *http.Request) (*http.Response, error) {
	resp, err := s.telemetryStubClient.Do(req)
	if err == nil && resp != nil && (req.URL.Hostname() == "play.google.com" || req.URL.Hostname() == "www.google.com") {
		resp.Header.Add("Set-Cookie", "NID=tele-updated; Domain=.google.com; Path=/; Secure")
	}
	return resp, nil
}

// TestValidationClientTelemetryCookieRace 验证 DisableTelemetry 为真时临时验证客户端不发后台统计上报，消除 Init 后落盘读写 Cookie 的并发竞争
func TestValidationClientTelemetryCookieRace(t *testing.T) {
	var saved []Cookie
	client, err := NewClient(AccountSource{
		ID:               "import-verify",
		Cookies:          []Cookie{{Name: "__Secure-1PSID", Value: "v1", Domain: ".google.com", Path: "/", Secure: true}},
		DisableTelemetry: true,
		Save: func(cookies []Cookie) error {
			saved = cookies
			return nil
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &cookieMutatingTelemetryStub{
		telemetryStubClient: &telemetryStubClient{HttpClient: client.httpClient, telemetryLag: 10 * time.Millisecond},
	}
	client.httpClient = stub
	if err := client.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.CloseIdleConnections()
	deadline := time.Now().Add(40 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = len(saved)
		time.Sleep(time.Millisecond)
	}
	client.waitTelemetry(context.Background())
	for _, req := range stub.requests {
		if strings.Contains(req.URL, "play.google.com") || strings.Contains(req.URL, "analytics.google.com") {
			t.Fatalf("DisableTelemetry client sent telemetry request: %s", req.URL)
		}
	}
}
