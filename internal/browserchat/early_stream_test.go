package browserchat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func protoPart(n protowire.Number, b string) string {
	return string(protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), b))
}
func replyPart(role, text string) string {
	return protoPart(1, role) + protoPart(2, protoPart(10, protoPart(3, text)))
}
func sendForm(prompt string) string {
	cfg := protoPart(7, protoPart(12, replyPart("user", prompt))) + protoPart(15, protoPart(1, "publishers/google/models/pro"))
	data := protoPart(1, protoPart(3, protoPart(5, cfg)))
	return url.Values{"count": {"1"}, "req0___data__": {base64.StdEncoding.EncodeToString([]byte(data))}}.Encode()
}
func channelBatch(id int, body string) string {
	b, _ := json.Marshal([]any{[]any{id, []string{base64.StdEncoding.EncodeToString([]byte(protoPart(3, body)))}}})
	return strconv.Itoa(len(b)) + "\n" + string(b)
}
func modelMessage(s string) string { return protoPart(1, protoPart(12, replyPart("model", s))) }

func TestEarlyStreamInterrupted(t *testing.T) {
	p := &runtimePage{frame: "main", world: "ours"}
	source := earlyStream{frame: p.frame, world: p.world, requestID: "own", streaming: true}
	source.feed(base64.StdEncoding.EncodeToString([]byte(channelBatch(1, modelMessage("first")))))
	var r runtimeResult
	source.read(t.Context(), p, &r)
	if !source.selected || !r.Busy || r.Text != "first" || r.Complete {
		t.Fatal("invalid partial result")
	}
	source.event("Network.loadingFailed", json.RawMessage(`{"requestId":"other"}`))
	if source.failed {
		t.Fatal("other task affected this request")
	}
	source.event("Network.loadingFinished", json.RawMessage(`{"requestId":"own"}`))
	source.read(t.Context(), p, &r)
	if !source.failed || r.Complete {
		t.Fatal("truncation accepted as stop")
	}
}

func TestEarlyStreamRejectsInvalidFrames(t *testing.T) {
	good := channelBatch(1, modelMessage("完整🦊"))
	finish := channelBatch(2, protoPart(2, "\x08\x01"))
	var split earlyStream
	for _, part := range []byte(good + finish) {
		split.feed(base64.StdEncoding.EncodeToString([]byte{part}))
	}
	if split.failed || split.body.Text() != "完整🦊" || !split.body.Done() {
		t.Fatal("split frame lost")
	}
	for _, data := range []string{channelBatch(2, modelMessage("missing")), "1\n[[1,[\"abc\"]]]", channelBatch(1, protoPart(2, "\x08\x09")), good + channelBatch(3, protoPart(2, "\x08\x01")), "-4\nnull", "4194305\n"} {
		var stream earlyStream
		stream.feed(base64.StdEncoding.EncodeToString([]byte(data)))
		if !stream.failed || stream.body.Done() {
			t.Fatal("accepted malformed or missing frame")
		}
	}
}

func TestEarlyStreamRequestBoundary(t *testing.T) {
	const endpoint = "https://example.test/channel"
	request := func(s *earlyStream, method, where, frame, body string) {
		raw, _ := json.Marshal(map[string]any{"frameId": frame, "requestId": method, "request": map[string]string{"url": where, "method": method, "postData": body}})
		s.event("Network.requestWillBeSent", raw)
	}
	s := earlyStream{endpoint: endpoint, frame: "main", world: "this", prompt: "prompt", model: "gemini-pro"}
	const poll = endpoint + "?SID=turn&RID=rpc&TYPE=xmlhttp"
	request(&s, "POST", endpoint+"?SID=turn", "subframe", sendForm("prompt"))
	request(&s, "POST", endpoint+"?SID=turn", "main", sendForm("unrelated"))
	request(&s, "GET", poll, "other", "")
	request(&s, "GET", "https://elsewhere.example/?dest="+poll, "main", "")
	if s.sid != "" || s.requestID != "" {
		t.Fatal("unrelated data accepted")
	}
	request(&s, "GET", poll, "main", "")
	request(&s, "POST", endpoint+"?SID=turn", "main", sendForm("prompt"))
	if s.failed || s.sid != "turn" || s.pollSID != s.sid {
		t.Fatal("poll before submit did not bind")
	}
	p := &runtimePage{frame: "main", world: "different"}
	r := runtimeResult{Text: "safe"}
	s.read(t.Context(), p, &r)
	if !s.failed || s.selected || r.Text != "safe" {
		t.Fatal("followed a different document")
	}
}

// The test server cannot send the second half or draw a DOM answer until
// the first callback arrives. Chromium must really stream a partial response.
func TestEnterpriseBrowserEarlyStream(t *testing.T) {
	exe := testChromium(t)
	const question = "只输出合成结果"
	const beginning = "第一段🦊，这是来自已验证的本轮对话的增量，网页尚未绘制任何正式正文。"
	const end = "\n    return answer"
	form, _ := json.Marshal(sendForm(question))
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%v", fallback), func(t *testing.T) {
			var submissions atomic.Int32
			var sentLast atomic.Bool
			released := make(chan struct{}, 1)
			sid := "ours"
			if fallback {
				sid = "other"
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/channel", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					submissions.Add(1)
					io.WriteString(w, "ok")
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				// Narration is a zero-usage model message. A visible thought is not an answer either.
				io.WriteString(w, channelBatch(1, modelMessage("status")+protoPart(13, ""))+channelBatch(2, protoPart(1, protoPart(3, replyPart("model", "summary")))))
				first := channelBatch(3, modelMessage(beginning))
				io.WriteString(w, first[:len(first)-3])
				w.(http.Flusher).Flush()
				io.WriteString(w, first[len(first)-3:])
				w.(http.Flusher).Flush()
				if !fallback {
					select {
					case <-released:
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
						t.Error("no early model text received")
					}
				}
				sentLast.Store(true)
				io.WriteString(w, first+channelBatch(4, modelMessage(end))+channelBatch(5, protoPart(2, "\x08\x01")))
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				page, _, _ := strings.Cut(runtimeHTML, "<script>function reply")
				io.WriteString(w, page+`<script>async function reply(button){
      button.setAttribute('aria-label','Stop response');
      await fetch('/channel?SID=ours&RID=31',{method:'POST',body:`+string(form)+`});
      const data=await fetch('/channel?RID=rpc&TYPE=xmlhttp&SID=`+sid+`');
      await data.text();
      const node=document.createElement('app-chat-turns-agent');
      node.innerHTML='<div class=agent-response><div class=msg-text>DOM answer</div></div>';document.body.append(node);
      button.setAttribute('aria-label','Send')
    }</script>`)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			r := Runtime{Executable: exe, Target: Enterprise, Profile: t.TempDir(), Proxy: "http://127.0.0.1:1"}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			err := r.withPage(ctx, server.URL, func(p *runtimePage) error {
				id, err := p.inspect(ctx, true)
				if err != nil {
					return err
				}
				obs := &earlyStream{endpoint: server.URL + "/channel", frame: p.frame, world: p.world, prompt: question, model: "gemini-pro"}
				stop := p.watchChannel(ctx, obs)
				defer stop()
				var got []string
				start := time.Now()
				err = p.chat(ctx, true, id.Email, "gemini-pro", question, func(s string) error {
					if len(got) == 0 {
						elapsed := time.Since(start)
						t.Logf("first text %s, last frame sent %t", elapsed, sentLast.Load())
						if !fallback && (elapsed >= 5*time.Second || sentLast.Load()) {
							t.Error("waited for DOM")
						}
						released <- struct{}{}
					}
					got = append(got, s)
					return nil
				})
				if err != nil {
					return err
				}
				if submissions.Load() != 1 {
					t.Error("duplicate submit")
				}
				if fallback {
					if len(got) != 1 || got[0] != "DOM answer" {
						t.Errorf("wrong SID: %q", got)
					}
				} else if len(got) != 2 || got[0] != beginning || got[1] != beginning+end {
					t.Errorf("snapshots: %q, poll=%t ready=%t active=%t failed=%t", got, obs.requestID != "", obs.ready, obs.streaming, obs.failed)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
