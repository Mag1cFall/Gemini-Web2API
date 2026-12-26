package browserchat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/enterprisewire"
)

// Scope observation to one verified page, one submit, and its matching poll.
// Never forward URLs, headers, protocol frames or account data to the API.
type earlyStream struct {
	endpoint, frame, world, prompt, model        string
	sid, pollSID, requestID                      string
	ready, streaming, failed, selected, finished bool
	body                                         enterprisewire.BrowserStream
}

func (p *runtimePage) watchAnswer(ctx context.Context, prompt, model string) func() {
	if p.origin != "https://enterprise.gemini.google.com" || p.frame == "" || p.world == "" {
		return func() {}
	}
	return p.watchChannel(ctx, &earlyStream{endpoint: enterprisewire.Endpoint, frame: p.frame, world: p.world, prompt: prompt, model: model})
}

func (p *runtimePage) watchChannel(ctx context.Context, stream *earlyStream) func() {
	if p.call(ctx, "Network.enable", map[string]any{"maxPostDataSize": 1 << 20}, nil) != nil {
		return func() {}
	}
	p.early = stream
	return func() {
		p.early = nil
		end, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.call(end, "Network.disable", nil, nil)
	}
}

// Ignore unrelated events even when other frames share a tab. Session IDs
// are used only for equality checks in this request and never logged.
func (s *earlyStream) event(method string, raw json.RawMessage) {
	if s.failed || s.body.Done() {
		return
	}
	switch method {
	case "Network.requestWillBeSent":
		var e struct {
			FrameID, RequestID string
			Request            struct{ Method, URL, PostData string }
			RedirectResponse   json.RawMessage
		}
		if json.Unmarshal(raw, &e) != nil || e.FrameID != s.frame || e.RequestID == "" {
			return
		}
		if len(e.RedirectResponse) > 0 {
			if e.RequestID == s.requestID {
				s.failed = true
			}
			return
		}
		query, ok := strings.CutPrefix(e.Request.URL, s.endpoint+"?")
		if !ok {
			return
		}
		q, err := url.ParseQuery(query)
		if err != nil || len(q["SID"]) != 1 || q.Get("SID") == "" {
			return
		}
		switch e.Request.Method {
		case "POST":
			if enterprisewire.MatchesCreate(e.Request.PostData, s.prompt, s.model) {
				if s.sid != "" || (s.pollSID != "" && s.pollSID != q.Get("SID")) {
					s.failed = true
					return
				}
				s.sid = q.Get("SID")
			}
		case "GET":
			// WebChannel can open the poll before the task POST. Do not read
			// the body until the exact submitted prompt and model have matched.
			if q.Get("RID") != "rpc" || q.Get("TYPE") != "xmlhttp" || (s.sid != "" && q.Get("SID") != s.sid) {
				return
			}
			if s.requestID != "" {
				s.failed = true
				return
			}
			s.pollSID, s.requestID = q.Get("SID"), e.RequestID
		}
	case "Network.responseReceived":
		if s.requestID == "" {
			return
		}
		var e struct {
			FrameID, RequestID string
			Response           struct {
				URL    string
				Status int
			}
		}
		if json.Unmarshal(raw, &e) == nil && e.RequestID == s.requestID {
			query, ok := strings.CutPrefix(e.Response.URL, s.endpoint+"?")
			q, err := url.ParseQuery(query)
			s.ready = ok && err == nil && e.FrameID == s.frame && e.Response.Status == 200 && len(q["SID"]) == 1 && q.Get("SID") == s.pollSID && q.Get("RID") == "rpc" && q.Get("TYPE") == "xmlhttp"
			if !s.ready {
				s.failed = true
			}
		}
	case "Network.dataReceived":
		if !s.streaming {
			return
		}
		var e struct{ RequestID, Data string }
		if json.Unmarshal(raw, &e) == nil && e.RequestID == s.requestID && e.Data != "" {
			s.feed(e.Data)
		}
	case "Network.loadingFailed", "Network.loadingFinished":
		var e struct{ RequestID string }
		if json.Unmarshal(raw, &e) == nil && e.RequestID != "" && e.RequestID == s.requestID {
			s.finished = true
			if method == "Network.loadingFailed" {
				s.failed = true
			}
		}
	}
}

func (s *earlyStream) feed(encoded string) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !s.body.Feed(data) {
		s.failed = true
	}
}

// CDP returns any buffered bytes on subscription. Do this outside the CDP
// read loop so one command cannot consume another command's reply.
func (s *earlyStream) read(ctx context.Context, p *runtimePage, dom *runtimeResult) {
	if p.frame != s.frame || p.world != s.world {
		s.failed = true
	}
	if !s.failed && s.ready && !s.streaming && s.sid != "" && s.pollSID == s.sid {
		var res struct{ BufferedData string }
		if err := p.call(ctx, "Network.streamResourceContent", map[string]any{"requestId": s.requestID}, &res); err != nil {
			s.failed = true
		} else {
			s.streaming = true
			s.feed(res.BufferedData)
		}
	}
	if s.finished && !s.body.Done() {
		s.failed = true
	}
	if s.failed {
		return
	}
	text := s.body.Text()
	// A visible answer takes precedence if the web channel hasn't produced any
	// text yet. Status lines can still be replaced by the first model delta.
	if !s.selected {
		if text == "" {
			if dom.Text != "" && !progressLine(dom.Text) {
				s.failed = true
			}
			return
		}
		start := strings.ToLower(strings.TrimSpace(text))
		const aborted = "error: agent execution terminated"
		if strings.HasPrefix(start, aborted) {
			s.failed = true
			return
		}
		if strings.HasPrefix(aborted, start) && !s.body.Done() {
			return
		}
		s.selected = true
	}
	dom.Text = text
	dom.Wait = false
	dom.Busy = !s.body.Done()
	dom.Complete = s.body.Done()
}

func progressLine(text string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	first = strings.TrimSpace(first)
	return strings.HasSuffix(first, "...") || strings.HasSuffix(first, "…") || strings.HasSuffix(first, "。。。")
}
