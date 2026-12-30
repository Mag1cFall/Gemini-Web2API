package gemini

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/enterprisewire"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestEnterpriseWireCreate(t *testing.T) {
	// 独立检查字段路径，避免编码和解码共享错误。
	field := func(data []byte, path ...protowire.Number) []byte {
		t.Helper()
		for _, key := range path {
			var found []byte
			for len(data) > 0 {
				n, typ, size := protowire.ConsumeTag(data)
				if size < 0 {
					t.Fatal(protowire.ParseError(size))
				}
				data = data[size:]
				size = protowire.ConsumeFieldValue(n, typ, data)
				if size < 0 {
					t.Fatal(protowire.ParseError(size))
				}
				if n == key {
					found = data[:size]
					if typ == protowire.BytesType {
						found, _ = protowire.ConsumeBytes(found)
					}
					break
				}
				data = data[size:]
			}
			data = found
		}
		return data
	}
	for model, want := range map[string]string{"": "", "auto": "", "gemini-auto": "", "test-id": "publishers/google/models/test-id", "publishers/example/models/id": "publishers/example/models/id"} {
		data := encodeEnterpriseTask("agents/a", "问题", model, "high", "Asia/Shanghai", "t1")
		create := field(data, 1)
		task := field(create, 3)
		cfg := field(task, 5)
		if string(field(data, 7)) != "agents/a" || string(field(create, 1)) != "agents/a" || string(field(task, 4)) != "agents/a" || string(field(create, 6, 3)) != "Asia/Shanghai" {
			t.Fatalf("invalid agent or timezone for %q", model)
		}
		if string(field(create, 2)) != "t1" || string(field(task, 10, 1)) != "creation_token" || string(field(task, 10, 2)) != "t1" || bytes.Contains(data, []byte("connector_consent_banner")) || field(cfg, 2) != nil {
			t.Fatal("unexpected labels or environment")
		}
		if string(field(cfg, 7, 12, 1)) != "user" || string(field(cfg, 7, 12, 2, 10, 3)) != "问题" || !bytes.Equal(field(cfg, 24, 1), []byte{2}) {
			t.Fatal("invalid content or config")
		}
		urls := field(create, 7, 1, 2, 1)
		if bytes.Count(urls, []byte("https://")) != 5 || !bytes.Equal(urls, field(cfg, 7, 100, 141, 2, 1)) {
			t.Fatal("invalid catalogs")
		}
		selection := field(cfg, 15)
		if want == "" {
			if selection != nil {
				t.Fatal("auto has explicit selection")
			}
		} else if string(field(selection, 1)) != want || string(field(selection, 3)) != "high" || !bytes.Equal(field(selection, 5), []byte{2}) {
			t.Fatalf("invalid model selection for %q", model)
		}
	}
}

func TestEnterpriseWireBrowserRequest(t *testing.T) {
	const prompt = "翻译\nA+B🦊"
	for _, model := range []string{"gemini-auto", "gemini-4-neon", "4-neon"} {
		data := encodeEnterpriseTask("agents/test", prompt, model, "", "UTC", "example")
		body := url.Values{"count": {"1"}, "ofs": {"0"}, "req0___data__": {base64.StdEncoding.EncodeToString(data)}}.Encode()
		id := "gemini-4-neon"
		if model == "gemini-auto" {
			id = model
		}
		if !enterprisewire.MatchesCreate(body, prompt, id) {
			t.Errorf("not recognized: %s", model)
		}
		for _, tc := range [][3]string{{body, "unrelated", id}, {body, prompt, "gemini-other"}, {body + "&req0___data__=", prompt, id}, {"count=1&req0___data__=@", prompt, id}} {
			if enterprisewire.MatchesCreate(tc[0], tc[1], tc[2]) {
				t.Fatal("accepted unrelated turn")
			}
		}
	}
}

func TestEnterpriseWireDecode(t *testing.T) {
	// 合成帧含多个文本 part，角色位于正文之后，并穿插未知字段。
	const header = "\x0a\x03\x0a\x01a"
	const answer = "\x62\x15\x12\x05\x52\x03\x1a\x01A\x12\x05\x52\x03\x1a\x01B\x0a\x05model"
	const summary = "\x1a\x07\x12\x05\x52\x03\x1a\x01S"
	const usage = "\x6a\x09\x38\x05\x58\x02\x80\x01\x03\x30\x0a"
	const event = "\x0a\x20" + answer + summary + "\x12\x02\x08\x02" + usage
	frame, err := decodeEnterpriseTask([]byte(header + "\x25abcd\x1a" + string(rune(len(event))) + event))
	if err != nil || frame.Name != "a" || frame.Role != "model" || frame.Text != "AB" || frame.Thought != "S" || frame.State != 2 || frame.Narration || frame.Usage == nil || *frame.Usage != (Usage{PromptTokens: 5, CompletionTokens: 2, ThoughtTokens: 3, TotalTokens: 10}) {
		t.Fatalf("frame=%+v usage=%+v err=%v", frame, frame.Usage, err)
	}
	for _, state := range []byte{0, 1, 2, 9} {
		f, err := decodeEnterpriseTask([]byte{0x1a, 4, 0x12, 2, 8, state})
		if err != nil || f.State != int(state) {
			t.Fatalf("state %d: %+v %v", state, f, err)
		}
	}
	for _, tc := range []struct {
		usage     string
		narration bool
	}{{"", false}, {"\x6a\x00", true}, {"\x6a\x03\x80\x01\x01", true}, {"\x6a\x02\x58\x01", false}} {
		payload := "\x0a\x17" + answer + tc.usage
		f, err := decodeEnterpriseTask([]byte("\x1a" + string(rune(len(payload))) + payload))
		if err != nil || f.Text != "AB" || f.Narration != tc.narration || (f.Usage == nil) != (tc.usage == "") {
			t.Fatalf("usage %x: %+v %v", tc.usage, f, err)
		}
	}
}

func TestEnterpriseWireMalformed(t *testing.T) {
	for _, data := range [][]byte{{0}, {0x80}, {0x1a, 3, 1}, {0x1a, 2, 0x12, 0xff}, {0x1a, 4, 0x6a, 2, 8, 0x80}, {0x1a, 6, 0x0a, 4, 0x62, 2, 0x12, 1}, {0xa, 3, 0xa, 1, 'a', 7}} {
		if f, err := decodeEnterpriseTask(data); err == nil || f != (enterpriseFrame{}) {
			t.Fatalf("malformed %x: %+v %v", data, f, err)
		}
	}
}
