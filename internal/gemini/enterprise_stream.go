package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	http "github.com/bogdanfinn/fhttp"
)

// Enterprise 的长轮询可能在一轮生成结束前先关闭。只从已处理的 AID 继续读，
// 服务器重发的帧不再输出；没有完成状态的断流不能被当成正常的 stop。
func (ch *enterpriseChannel) poll(ctx context.Context, stream *enterpriseStream) error {
	quiet := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		before := ch.aid
		endpoint := ch.endpoint("rpc", url.Values{"CI": {"0"}, "TYPE": {"xmlhttp"}})
		resp, err := ch.send(ctx, http.MethodGet, endpoint, "")
		if err == nil {
			done, readErr := ch.readPoll(ctx, resp.Body, stream)
			resp.Body.Close()
			if done {
				return readErr
			}
			err = readErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, ErrTransport) {
			return err
		}
		if ch.aid > before {
			quiet = 0
		} else {
			quiet++
		}
		if quiet > 5 {
			if err != nil {
				return err
			}
			return errors.New("Gemini Enterprise 连续轮询未返回新事件")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond << quiet):
		}
	}
}

func (ch *enterpriseChannel) readPoll(ctx context.Context, r io.Reader, stream *enterpriseStream) (bool, error) {
	// 上游长度以 UTF-16 计；按 JSON 值读边界，避免非 ASCII 字符截断。
	limited := &io.LimitedReader{R: r, N: maxProtocolFrameSize}
	decoder := json.NewDecoder(limited)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var size int
		if err := decoder.Decode(&size); err != nil {
			if err == io.EOF && limited.N > 0 {
				return false, nil
			}
			return false, enterpriseReadError(err)
		}
		if size <= 0 || size > maxProtocolFrameSize {
			return false, errors.New("Gemini Enterprise 帧长度无效")
		}
		var items [][]json.RawMessage
		if err := decoder.Decode(&items); err != nil {
			return false, enterpriseReadError(err)
		}
		limited.N = maxProtocolFrameSize
		for _, item := range items {
			var id int
			if len(item) < 2 || string(item[0]) == "null" || json.Unmarshal(item[0], &id) != nil || id < 0 {
				return false, errors.New("Gemini Enterprise 事件序号无效")
			}
			if id <= ch.aid {
				continue
			}
			done, err := stream.handle(item[1])
			if err != nil || done {
				return done, err
			}
			ch.aid = id
		}
	}
}

func enterpriseReadError(err error) error {
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &shape) {
		return errors.New("Gemini Enterprise WebChannel 帧格式无效")
	}
	return transportProtocolError("读取 Gemini Enterprise 事件", err)
}

type enterpriseStream struct {
	text, thought enterpriseOutput
	possibleAbort string
	usage         *Usage
	running       bool
	emit          func(Event) error
}

func (s *enterpriseStream) handle(payload json.RawMessage) (bool, error) {
	if len(payload) > 0 && payload[0] == '{' {
		var envelope struct {
			Status struct {
				Items []json.RawMessage `json:"status"`
			} `json:"__sm__"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			return false, errors.New("Gemini Enterprise 状态格式无效")
		}
		for _, item := range envelope.Status.Items {
			entries := []json.RawMessage{item}
			if len(item) > 0 && item[0] == '[' {
				_ = json.Unmarshal(item, &entries)
			}
			for _, entry := range entries {
				var detail struct{ Error *struct{ Code int } }
				if json.Unmarshal(entry, &detail) == nil && detail.Error != nil {
					return false, enterpriseStatus(detail.Error.Code)
				}
			}
		}
		if len(envelope.Status.Items) > 0 {
			return false, errors.New("Gemini Enterprise 返回未知任务状态")
		}
		return false, nil
	}
	var items []json.RawMessage
	var value string
	if len(payload) > 0 && payload[0] == '[' {
		if json.Unmarshal(payload, &items) != nil || len(items) == 0 {
			return false, errors.New("Gemini Enterprise 事件为空")
		}
		payload = items[0]
	}
	if json.Unmarshal(payload, &value) != nil || value == "" {
		return false, errors.New("Gemini Enterprise 事件格式无效")
	}
	switch value {
	case "noop", "c":
		return false, nil
	case "close", "stop":
		return false, errors.New("Gemini Enterprise 生成未完成，通道提前关闭")
	}
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return false, errors.New("Gemini Enterprise 任务帧编码无效")
	}
	frame, err := decodeEnterpriseTask(data)
	if err != nil {
		return false, err
	}
	return s.apply(frame)
}

type enterpriseOutput struct {
	strings.Builder
	runes int
}

func (s *enterpriseStream) append(kind EventKind, b *enterpriseOutput, delta string) error {
	if delta == "" {
		return nil
	}
	prefix := b.runes
	b.runes += utf8.RuneCountInString(delta)
	b.WriteString(delta)
	return s.emit(Event{Kind: kind, Phase: PhaseGenerating, Operation: SnapshotAppend, Snapshot: b.String(), Delta: delta, PrefixLength: prefix})
}

func (s *enterpriseStream) apply(f enterpriseFrame) (bool, error) {
	switch f.State {
	case 0, 1:
	case 2:
		s.running = true
	default:
		return false, fmt.Errorf("Gemini Enterprise 任务状态异常 %d", f.State)
	}
	if f.Usage != nil && f.Usage.TotalTokens > 0 {
		s.usage = f.Usage
	}
	if f.Thought != "" {
		// 同一阶段的可见摘要为快照，下一阶段可能只返回新增段落。
		prev, delta := s.thought.String(), f.Thought
		switch {
		case strings.HasPrefix(delta, prev):
			delta = delta[len(prev):]
		case strings.HasPrefix(prev, delta):
			delta = ""
		default:
			delta = "\n\n" + delta
		}
		if err := s.append(EventThought, &s.thought, delta); err != nil {
			return false, err
		}
	}
	if f.Role == "model" && !f.Narration && f.Text != "" {
		// 服务端中止时可能把错误当作正文分成多帧发出，确认前不转发该前缀。
		const aborted = "error: agent execution terminated"
		delta := f.Text
		if s.text.Len() == 0 {
			delta = s.possibleAbort + delta
			s.possibleAbort = ""
			start := strings.ToLower(strings.TrimSpace(delta))
			if strings.HasPrefix(start, aborted) {
				return false, errors.New("Gemini Enterprise 助手在生成期间中止，请检查输入长度与项目状态")
			}
			if len(delta) <= 128 && strings.HasPrefix(aborted, start) && f.State != 1 {
				s.possibleAbort = delta
				delta = ""
			}
		}
		if err := s.append(EventText, &s.text, delta); err != nil {
			return false, err
		}
	}
	if f.State == 1 && s.possibleAbort != "" {
		if err := s.append(EventText, &s.text, s.possibleAbort); err != nil {
			return false, err
		}
		s.possibleAbort = ""
	}
	if f.State != 1 || (!s.running && s.text.Len() == 0) {
		return false, nil
	}
	if strings.TrimSpace(s.text.String()) == "" {
		return false, errors.New("Gemini Enterprise 任务完成但没有正文")
	}
	if s.usage != nil {
		if err := s.emit(Event{Kind: EventMetadata, Usage: s.usage}); err != nil {
			return false, err
		}
	}
	return true, s.emit(Event{Kind: EventDone, Phase: PhaseComplete, FinishReason: FinishStop, Usage: s.usage})
}
