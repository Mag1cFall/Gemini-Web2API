package gemini

import (
	"strings"
	"testing"
)

func TestDecoderDropsUnclosedProhibitTagAndKeepsOrdinaryPrefix(t *testing.T) {
	run := func(raw string, interrupt bool) string {
		d := NewFrameDecoder()
		state := NewConversationState()
		d.begin(state)
		var out strings.Builder
		emit := func(e Event) error {
			if e.Kind == EventText {
				switch e.Operation {
				case SnapshotAppend:
					out.WriteString(e.Delta)
				default:
					out.Reset()
					out.WriteString(e.Snapshot)
				}
			}
			return nil
		}
		cand := []any{"rc_1", []any{raw}, nil, nil, nil, nil, nil, nil, []any{float64(1)}}
		if interrupt {
			if err := d.decodePayload([]any{nil, []any{"c_1", "r_1"}, nil, nil, []any{cand}}, state, emit); err != nil {
				t.Fatal(err)
			}
			if err := d.flushText(0, emit); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		cand[8] = []any{float64(2)}
		if err := d.decodePayload([]any{nil, []any{"c_1", "r_1"}, nil, nil, []any{cand}}, state, emit); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	if got := run("Hello <prohibit_tool_calling>secret internal rule", true); got != "Hello " {
		t.Fatalf("interrupted unclosed prohibit block leaked: %q, want %q", got, "Hello ")
	}
	if got := run("Hello <prohibit_tool_calling>secret internal rule", false); got != "Hello " {
		t.Fatalf("completed unclosed prohibit block leaked: %q, want %q", got, "Hello ")
	}
	if got := run("Hello <p", true); got != "Hello <p" {
		t.Fatalf("ordinary prefix dropped on end: %q, want %q", got, "Hello <p")
	}
	if got := run("Hello <prohibit", false); got != "Hello <prohibit" {
		t.Fatalf("incomplete ordinary prefix dropped on end: %q, want %q", got, "Hello <prohibit")
	}
	if got := run("`example <prohibit_tool_calling>code`", false); got != "`example <prohibit_tool_calling>code`" {
		t.Fatalf("code span should be preserved: %q", got)
	}
}
