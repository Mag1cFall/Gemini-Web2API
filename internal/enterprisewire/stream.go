package enterprisewire

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// A browser request is eligible only if the one submitted user message and
// the selected model match this turn. Ambiguity keeps us on the DOM path.
func MatchesCreate(body, prompt, model string) bool {
	if len(body) > 1<<20 || prompt == "" || model == "" {
		return false
	}
	form, err := url.ParseQuery(body)
	if err != nil || len(form["count"]) != 1 || form.Get("count") != "1" || len(form["req0___data__"]) != 1 {
		return false
	}
	for key := range form {
		if strings.HasPrefix(key, "req") && key != "req0___data__" {
			return false
		}
	}
	data, err := base64.StdEncoding.DecodeString(form.Get("req0___data__"))
	if err != nil {
		return false
	}
	var d decoder
	cfg := d.one(data, 1, 3, 5)
	var role string
	text := d.content(d.one(cfg, 7, 12), &role)
	if d.err != nil || role != "user" || text != prompt {
		return false
	}
	selection := d.one(cfg, 15)
	if len(selection) == 0 {
		return d.err == nil && model == "gemini-auto"
	}
	id := strings.TrimPrefix(string(d.one(selection, 1)), "publishers/google/models/")
	return d.err == nil && id != "" && "gemini-"+strings.TrimPrefix(strings.ToLower(id), "gemini-") == model
}

func (d *decoder) one(data []byte, path ...protowire.Number) []byte {
	for _, key := range path {
		var match []byte
		for n, b := range d.fields(data, protowire.BytesType) {
			if n != key {
				continue
			}
			if match != nil {
				d.err = errors.New("multiple task fields")
				return nil
			}
			match = b
		}
		data = match
	}
	return data
}

// BrowserStream collects only ordered model text from a single WebChannel.
// A stream may start in the middle of a JSON value or a multibyte character
// may span multiple CDP events. An incomplete prefix never counts as a stop.
type BrowserStream struct {
	pending []byte
	aid     int
	task    string
	text    strings.Builder
	done    bool
}

const maxBrowserBytes = 4 << 20

func (s *BrowserStream) Text() string { return s.text.String() }
func (s *BrowserStream) Done() bool   { return s.done }

func (s *BrowserStream) Feed(data []byte) bool {
	if len(s.pending)+len(data) > maxBrowserBytes {
		return false
	}
	s.pending = append(s.pending, data...)
	for !s.done {
		s.pending = bytes.TrimLeft(s.pending, " \r\t\n")
		if len(s.pending) == 0 {
			return true
		}
		line, body, ok := bytes.Cut(s.pending, []byte{'\n'})
		if !ok {
			return len(line) < 12
		}
		var size int
		if len(line) > 12 || json.Unmarshal(line, &size) != nil || size <= 0 || size > maxBrowserBytes {
			return false
		}
		if len(body) < size {
			return true
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		var items [][]json.RawMessage
		if err := dec.Decode(&items); err != nil {
			return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		}
		raw := body[:dec.InputOffset()]
		if !utf8.Valid(raw) {
			return false
		}
		units := 0
		for _, r := range string(raw) {
			units++
			if r > 0xffff {
				units++
			}
		}
		if units != size {
			return false
		}
		s.pending = body[len(raw):]
		for _, item := range items {
			var id int
			if len(item) != 2 || json.Unmarshal(item[0], &id) != nil || id < 1 {
				return false
			}
			if id <= s.aid {
				continue
			}
			if id != s.aid+1 {
				return false
			}
			s.aid = id
			var payload []string
			if json.Unmarshal(item[1], &payload) != nil || len(payload) != 1 {
				return false
			}
			if payload[0] == "noop" {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(payload[0])
			if err != nil {
				return false
			}
			frame, err := DecodeTask(data)
			if err != nil || frame.State > 2 || frame.State < 0 {
				return false
			}
			if frame.Name != "" {
				if s.task != "" && frame.Name != s.task {
					return false
				}
				s.task = frame.Name
			}
			if frame.Role == "model" && !frame.Narration && frame.Text != "" {
				if s.text.Len()+len(frame.Text) > maxBrowserBytes || !utf8.ValidString(frame.Text) {
					return false
				}
				s.text.WriteString(frame.Text)
			}
			if frame.State == 1 && s.text.Len() != 0 {
				s.done = true
				break
			}
		}
	}
	return true
}
