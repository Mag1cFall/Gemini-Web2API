package gemini

import (
	"errors"
	"testing"
)

// TestFailureTextGuardUserEcho 验证提示词中已含固定失败文字时同文的回答按正常回答输出，提示词不含或上游标为失败回复时仍返回可重试错误
func TestFailureTextGuardUserEcho(t *testing.T) {
	const reply = "Something went wrong. Please try again."
	run := func(prompt string, flagged bool) (string, error) {
		var text string
		guard := newFailureTextGuard(func(event Event) error {
			if event.Kind == EventText {
				text = event.Snapshot
			}
			return nil
		})
		guard.prompt = prompt
		events := []Event{{Kind: EventText, Snapshot: reply}}
		if flagged {
			events = append(events, Event{Kind: EventMetadata, Metadata: &EventMetadataData{FailureReply: true}})
		}
		for _, event := range append(events, Event{Kind: EventDone}) {
			if err := guard.Emit(event); err != nil {
				return text, err
			}
		}
		return text, nil
	}
	if text, err := run("Repeat this sentence exactly:  Something went wrong.\nPlease try again.", false); err != nil || text != reply {
		t.Errorf("echo: text = %q, error = %v", text, err)
	}
	if text, err := run("hello", false); !errors.Is(err, ErrUpstreamFailureText) || text != "" {
		t.Errorf("failure: text = %q, error = %v", text, err)
	}
	if text, err := run("Repeat this sentence exactly: "+reply, true); !errors.Is(err, ErrUpstreamFailureText) || text != "" {
		t.Errorf("flagged: text = %q, error = %v", text, err)
	}
}

// TestVideoPollRefusal 验证后台视频轮询中未完成的候选正文已是拒答或额度提示时返回错误，生成中的正文继续轮询
func TestVideoPollRefusal(t *testing.T) {
	candidate := func(text string) []any { return []any{"rc_1", []any{text}} }
	var protocolErr *ProtocolError
	if err := videoPollRefusal(candidate("I can't generate that video. Try describing something else.")); !errors.As(err, &protocolErr) || protocolErr.HTTPStatus != 502 || !protocolErr.Retryable {
		t.Errorf("refusal = %v", err)
	}
	if err := videoPollRefusal(candidate("You've reached your limit for video generation.")); !errors.Is(err, ErrVideoQuota) {
		t.Errorf("quota = %v", err)
	}
	if err := videoPollRefusal(candidate("Your video is being generated. This can take a few minutes.")); err != nil {
		t.Errorf("in progress = %v", err)
	}
}
