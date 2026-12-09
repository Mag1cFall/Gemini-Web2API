package gemini

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type recordedTelemetryReq struct {
	Method      string
	URL         string
	Headers     http.Header
	HeaderOrder []string
	Body        []byte
	WithCookies bool
}

type telemetryStubClient struct {
	tls_client.HttpClient
	mu                  sync.Mutex
	requests            []recordedTelemetryReq
	sendDone            chan struct{}
	sendOnce            sync.Once
	telemetryErr        error
	telemetryLag        time.Duration
	telemetrySetCookies []string
	telemetryHit        chan struct{}
	telemetryRelease    <-chan struct{}
	telemetryHitCount   int
}

func (s *telemetryStubClient) Do(req *http.Request) (*http.Response, error) {
	return s.handle(req, true)
}

func (s *telemetryStubClient) DoNoCookie(req *http.Request) (*http.Response, error) {
	return s.handle(req, false)
}

func (s *telemetryStubClient) handle(req *http.Request, withCookies bool) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	host := req.URL.Hostname()
	isTelemetry := host == "play.google.com" || host == "www.google.com" || host == "analytics.google.com" ||
		(strings.Contains(req.URL.Path, "/batchexecute") && req.URL.Query().Get("rpcids") == "PCck7e")
	if isTelemetry {
		s.mu.Lock()
		s.telemetryHitCount++
		s.mu.Unlock()
		if s.telemetryHit != nil {
			select {
			case s.telemetryHit <- struct{}{}:
			default:
			}
		}
		if s.telemetryRelease != nil {
			select {
			case <-s.telemetryRelease:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		} else if s.telemetryLag > 0 {
			select {
			case <-time.After(s.telemetryLag):
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		if s.telemetryErr != nil {
			return nil, s.telemetryErr
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, recordedTelemetryReq{
		Method:      req.Method,
		URL:         req.URL.String(),
		Headers:     req.Header.Clone(),
		HeaderOrder: append([]string(nil), req.Header[http.HeaderOrderKey]...),
		Body:        body,
		WithCookies: withCookies,
	})
	s.mu.Unlock()

	status, respBody := http.StatusOK, ""
	hdr := make(http.Header)
	switch {
	case host == "gemini.google.com" && req.URL.Path == "/app":
		respBody = `<script src="https://gemini.gstatic.com/_/mss/boq-gemini-web-uiserver/_/js/k=boq-gemini-web-uiserver.BardChatUi.zh_TW.QiISwNbq-xA.2018.O/am=x"></script>` +
			`window.WIZ_global_data = {"SNlM0e":"AT_TOKEN","cfb2h":"boq_gemini-web-uiserver_20261208.07_p0","FdrFJe":"123456","TuX5cc":"zh-TW","h1eoVe":"https://push.clients6.google.com/upload/","qKIAYe":"feeds/test","Ylro7b":"pctx","45725082":15552000,"d2zJAe":"AIzaSyTestKey","PI9WOb":"CAMS_SERVER","TSDtV":"{\"token\":\"CAMS_EXP_TOKEN\\u003d\"}","S6lZl":103135050,"eVVd6e":"d56663c17d933da5795aa3492d36a4b25cf2d7b285cadc3456c0d9b8ce500a0f"};` +
			`["JPN","zh-TW","1037715757.0",8,null,1,0,null,null,null,null,"3700949,119265854,120955874,120955876",null,null,null,"FAYZa4OeNry40-kP-bHV-As"]`
	case strings.Contains(req.URL.Path, "/batchexecute"):
		rpc := req.URL.Query().Get("rpcids")
		switch rpc {
		case "otAQ7b":
			row := make([]any, 18)
			row[0], row[4], row[11], row[17] = "cf41b0e0dd7d53e5", 2, "4 Hydrogen", 1
			cat := make([]any, 16)
			cat[0], cat[15] = 1, []any{row}
			enc, _ := json.Marshal(cat)
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", "otAQ7b", string(enc)}})
			respBody = ")]}'\n\n" + string(frame) + "\n"
		case "ESY5D":
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", "ESY5D", "[[null,true]]"}})
			respBody = ")]}'\n\n" + string(frame) + "\n"
		default:
			frame, _ := json.Marshal([]any{[]any{"wrb.fr", rpc, "[]"}})
			respBody = ")]}'\n\n" + string(frame) + "\n"
		}
	case host == "geminiweb-pa.clients6.google.com":
		q := req.URL.Query()
		switch {
		case q.Has("CVER"):
			hdr.Set("X-HTTP-Session-Id", "gsess-1")
			respBody = "51\n[[0,[\"c\",\"sid-1\",\"\",8,14,30000]]]\n"
		case q.Get("TYPE") == "terminate":
			status = http.StatusOK
		case q.Get("TYPE") == "xmlhttp":
			if s.sendDone != nil {
				select {
				case <-s.sendDone:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			// 发出含 c_cid1 / r_rid1、实际模型 hash 与文本 OK 的正常回答帧与收尾帧
			root := make([]any, 43)
			root[1] = []any{"c_cid1", "r_rid1"}
			root[4] = []any{[]any{"rc_1", []any{"OK"}, nil, nil, nil, nil, nil, nil, []any{2}}}
			root[39] = "cf41b0e0dd7d53e5"
			root[42] = "4 Hydrogen"
			item := []any{nil, nil, nil, []any{nil, nil, nil, root}}
			msg := []any{nil, []any{nil, nil, nil, nil, nil, nil, []any{item}}}
			frame1, _ := json.Marshal([]any{[]any{1, []any{msg}}, []any{2, []any{[]any{nil, nil, nil, []any{}}}}})
			respBody = strconvItoa(len(frame1)) + "\n" + string(frame1) + "\n"
		default:
			if s.sendDone != nil {
				s.sendOnce.Do(func() { close(s.sendDone) })
			}
			respBody = "8\n[1,1,0]\n"
		}
	case host == "play.google.com":
		respBody = `["1",null,[[[null,null,null,null,null,null,null,null,null,1]],1]]`
		for _, sc := range s.telemetrySetCookies {
			hdr.Add("Set-Cookie", sc)
		}
	case host == "www.google.com" && req.URL.Path == "/g/collect", host == "analytics.google.com":
		status = http.StatusNoContent
	}
	return &http.Response{
		StatusCode: status,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestClearcutAuthFormulaMatchesOfficialCapture(t *testing.T) {
	// 官网 20261209-gemini-official-c4-telemetry-bin 实测值验证
	c, err := NewClient(AccountSource{
		ID: "test",
		Cookies: []Cookie{
			{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
			{Name: "__Secure-1PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
			{Name: "__Secure-3PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	got := c.clearcutAuthValue()
	want := "SAPISIDHASH f8dd5871359014e2347ad45bf49319830dbdba69 SAPISID1PHASH f8dd5871359014e2347ad45bf49319830dbdba69 SAPISID3PHASH f8dd5871359014e2347ad45bf49319830dbdba69"
	if got != want {
		t.Fatalf("clearcutAuthValue = %q, want %q", got, want)
	}
}

func TestTelemetryFullLifecycleSequence(t *testing.T) {
	c, err := NewClient(AccountSource{
		ID:       "test-acc",
		Language: "zh-TW,zh;q=0.9,en-US;q=0.8",
		Chrome:   158,
		Cookies: []Cookie{
			{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
			{Name: "__Secure-1PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
			{Name: "__Secure-3PAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &telemetryStubClient{HttpClient: c.httpClient, sendDone: make(chan struct{})}
	c.httpClient = stub

	ctx := context.Background()
	if err := c.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := c.waitTelemetry(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Stream(ctx, GenerateRequest{Prompt: "Reply with exactly: OK"}, func(Event) error { return nil }); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if err := c.waitTelemetry(ctx); err != nil {
		t.Fatal(err)
	}

	stub.mu.Lock()
	reqs := append([]recordedTelemetryReq(nil), stub.requests...)
	stub.mu.Unlock()

	var kinds []string
	var saw2060Batch3WithModelHash bool
	var saw2392WithRPCs bool
	var sawPCck7eWithRID bool
	var sawGWCNoCookie bool
	var sawGABFWithCookie bool

	for _, r := range reqs {
		u, _ := url.Parse(r.URL)
		q := u.Query()
		switch {
		case u.Hostname() == "play.google.com" && u.Path == "/log":
			raw := r.Body
			if r.Headers.Get("content-encoding") == "gzip" {
				gr, err := gzip.NewReader(strings.NewReader(string(raw)))
				if err != nil {
					t.Fatalf("gzip decode %s: %v", r.URL, err)
				}
				raw, err = io.ReadAll(gr)
				gr.Close()
				if err != nil {
					t.Fatal(err)
				}
				if got := r.Headers.Get("priority"); got != "u=1, i" {
					t.Errorf("clearcut fetch priority = %q, want u=1, i", got)
				}
			} else {
				if got := r.Headers.Get("priority"); got != "u=4, i" {
					t.Errorf("clearcut ping priority = %q, want u=4, i", got)
				}
				if !strings.Contains(q.Get("auth"), "SAPISIDHASH ") {
					t.Errorf("clearcut ping missing auth query param: %q", r.URL)
				}
			}
			var arr []any
			if err := json.Unmarshal(raw, &arr); err != nil {
				t.Fatalf("clearcut json: %v", err)
			}
			ls := int(arr[1].(float64))
			kinds = append(kinds, "clearcut:"+strconvItoa(ls))
			if ls == 2060 && strings.Contains(string(raw), "cf41b0e0dd7d53e5") && strings.Contains(string(raw), "173899") {
				saw2060Batch3WithModelHash = true
			}
			if ls == 2392 && strings.Contains(string(raw), "/BardFrontendService.ReadUserPreferences") && strings.Contains(string(raw), "/BardFrontendService.GetUserStatus") {
				saw2392WithRPCs = true
			}
		case u.Hostname() == "www.google.com" && u.Path == "/ccm/collect":
			kinds = append(kinds, "ccm:"+q.Get("en"))
			if !r.WithCookies {
				t.Errorf("ccm/collect should carry cookies")
			}
		case u.Hostname() == "www.google.com" && u.Path == "/g/collect":
			en := q.Get("en")
			if en == "" && len(r.Body) > 0 {
				en = "batch_page_load"
			}
			kinds = append(kinds, "ga_wc:"+en)
			if !r.WithCookies {
				sawGWCNoCookie = true
			} else {
				t.Errorf("www.google.com/g/collect should omit cookies via DoNoCookie")
			}
		case u.Hostname() == "analytics.google.com" && u.Path == "/g/collect":
			kinds = append(kinds, "ga_bf:"+q.Get("en"))
			if r.WithCookies {
				sawGABFWithCookie = true
			}
		case u.Hostname() == "www.google.com" && u.Path == "/measurement/conversion":
			kinds = append(kinds, "measurement:"+q.Get("en"))
		case strings.Contains(u.Path, "/batchexecute") && q.Get("rpcids") == "PCck7e":
			kinds = append(kinds, "rpc:PCck7e")
			if strings.Contains(string(r.Body), "r_rid1") {
				sawPCck7eWithRID = true
			}
		}
	}

	wantPrefix := []string{
		"clearcut:2060", "clearcut:2060", "clearcut:373",
		"ccm:page_view", "ga_wc:batch_page_load", "ga_bf:page_view",
	}
	if len(kinds) < 15 {
		t.Fatalf("expected >= 15 telemetry requests, got %d: %v", len(kinds), kinds)
	}
	for i, w := range wantPrefix {
		if kinds[i] != w {
			t.Errorf("page_load telemetry[%d] = %q, want %q (all=%v)", i, kinds[i], w, kinds)
		}
	}
	wantAll := map[string]int{
		"clearcut:2060": 3, "clearcut:373": 1, "clearcut:1957": 1, "clearcut:2392": 1,
		"ccm:page_view": 1, "ga_wc:batch_page_load": 1, "ga_bf:page_view": 1,
		"ga_wc:356556": 1, "ga_wc:173899": 1, "ga_bf:173899": 1,
		"measurement:173899": 1, "rpc:PCck7e": 1, "ga_wc:current_conversation_mode": 1,
	}
	counts := map[string]int{}
	for _, k := range kinds {
		counts[k]++
	}
	for k, want := range wantAll {
		if counts[k] != want {
			t.Errorf("telemetry count[%q] = %d, want %d (all=%v)", k, counts[k], want, kinds)
		}
	}
	if !saw2060Batch3WithModelHash {
		t.Errorf("logSource 2060 batch 3 missing active model hash or 173899 interaction")
	}
	if !saw2392WithRPCs {
		t.Errorf("logSource 2392 missing actual RPC counts")
	}
	if !sawPCck7eWithRID {
		t.Errorf("PCck7e missing response ID r_rid1")
	}
	if !sawGWCNoCookie || !sawGABFWithCookie {
		t.Errorf("cookie split mismatch: gwcNoCookie=%v gabfWithCookie=%v", sawGWCNoCookie, sawGABFWithCookie)
	}
}

func TestTelemetryNeverBlocksOrFailsGeneration(t *testing.T) {
	c, err := NewClient(AccountSource{
		ID:     "test-nonblock",
		Chrome: 158,
		Cookies: []Cookie{
			{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	hit := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unlock()
		c.CloseIdleConnections()
	})
	stub := &telemetryStubClient{
		HttpClient:       c.httpClient,
		sendDone:         make(chan struct{}),
		telemetryHit:     hit,
		telemetryRelease: release,
		telemetryErr:     io.EOF,
	}
	c.httpClient = stub

	start := time.Now()
	if err := c.Init(context.Background()); err != nil {
		t.Fatalf("Init should ignore telemetry errors: %v", err)
	}
	if err := c.Stream(context.Background(), GenerateRequest{Prompt: "hi"}, func(Event) error { return nil }); err != nil {
		t.Fatalf("Stream should ignore telemetry errors: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("Init+Stream blocked on slow telemetry: %v", elapsed)
	}
	select {
	case <-hit:
	case <-time.After(time.Second):
		t.Fatal("expected at least one telemetry request to enter stub")
	}
	unlock()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.waitTelemetry(waitCtx); err != nil {
		t.Fatalf("waitTelemetry: %v", err)
	}
	stub.mu.Lock()
	hits := stub.telemetryHitCount
	stub.mu.Unlock()
	if hits == 0 {
		t.Fatal("expected telemetry hits > 0")
	}
}

func TestTelemetryFIFOOrderAndCloseStopsBackground(t *testing.T) {
	// 1. 有延迟时 page_load 与 turn_send 仍须严格顺序，GA4 page_view (_s=1) 必须早于 356556/173899，且 Clearcut 2060 序号单调递增
	c, err := NewClient(AccountSource{
		ID:     "test-fifo",
		Chrome: 158,
		Cookies: []Cookie{
			{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	stub := &telemetryStubClient{
		HttpClient:   c.httpClient,
		sendDone:     make(chan struct{}),
		telemetryLag: 15 * time.Millisecond,
	}
	c.httpClient = stub
	if err := c.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Stream(context.Background(), GenerateRequest{Prompt: "hi"}, func(Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.waitTelemetry(waitCtx); err != nil {
		t.Fatalf("waitTelemetry: %v", err)
	}
	c.CloseIdleConnections()

	var gawcEvents []string
	var seq2060 []int64
	for _, r := range stub.requests {
		u, _ := url.Parse(r.URL)
		if u.Hostname() == "www.google.com" && u.Path == "/g/collect" {
			en := u.Query().Get("en")
			if en == "" && strings.Contains(string(r.Body), "en=page_view") {
				en = "page_view"
			}
			gawcEvents = append(gawcEvents, en+"@_s="+u.Query().Get("_s"))
		}
		if u.Hostname() == "play.google.com" && u.Path == "/log" && r.Headers.Get("content-encoding") == "gzip" {
			zr, err := gzip.NewReader(strings.NewReader(string(r.Body)))
			if err != nil {
				t.Fatalf("gzip: %v", err)
			}
			raw, _ := io.ReadAll(zr)
			zr.Close()
			var arr []any
			if err := json.Unmarshal(raw, &arr); err == nil && len(arr) >= 3 && int(arr[1].(float64)) == clearcutSourceBardVE {
				for _, ev := range arr[2].([]any) {
					evArr := ev.([]any)
					seq2060 = append(seq2060, int64(evArr[20].(float64)))
				}
			}
		}
	}
	if len(gawcEvents) < 3 || gawcEvents[0] != "page_view@_s=1" {
		t.Fatalf("GA4 WC order broken: %v", gawcEvents)
	}
	for i := 1; i < len(seq2060); i++ {
		if seq2060[i] <= seq2060[i-1] {
			t.Fatalf("Clearcut 2060 seq not monotonic: %v", seq2060)
		}
	}

	// 2. CloseIdleConnections 必须停止后台遥测并等待退出，之后不再触发 Save 回调
	var saved []Cookie
	c2, err := NewClient(AccountSource{
		ID:     "test-close-stop",
		Chrome: 158,
		Cookies: []Cookie{
			{Name: "SAPISID", Value: "JUPVaDtut3FHc_Eq/Ar9GlsEsMYoAR-H3z", Domain: ".google.com", Path: "/"},
		},
		Save: func(cookies []Cookie) error {
			saved = cookies
			return nil
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	c2.httpClient = &telemetryStubClient{
		HttpClient:          c2.httpClient,
		telemetryLag:        15 * time.Millisecond,
		telemetrySetCookies: []string{"NID=tele-updated; Domain=.google.com; Path=/; Secure"},
	}
	if err := c2.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	c2.CloseIdleConnections()
	// 关闭后主协程立即读取 saved 不得与后台遥测发生竞争
	for range 30 {
		_ = len(saved)
		time.Sleep(time.Millisecond)
	}
}
