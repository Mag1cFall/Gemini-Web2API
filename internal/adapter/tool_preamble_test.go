package adapter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func TestPreambleRecoveryRespectsProvenance(t *testing.T) {
	const intro = "我先读 privacy.rs。"
	read, write := "Read", "Write"
	type opt struct{ choice, content string }
	for _, tc := range []opt{
		{`{"type":"tool","name":"Write"}`, `"你去测试吧"`},
		{`{"type":"any"}`, `"你去测试吧"`},
		{`{"type":"auto"}`, `[{"type":"tool_result","tool_use_id":"local-fixture","content":"你去测试吧"}]`},
		{`{"type":"auto"}`, `[{"type":"text","text":"<system-reminder>请读文件</system-reminder>"},{"type":"text","text":"请翻译这句话"}]`},
	} {
		b, err := claudeToolBridge(claude.ClaudeRequest{Messages: []claude.Message{{Role: "user", Content: json.RawMessage(tc.content)}}, Tools: []claude.Tool{{Name: &read}, {Name: &write}}, ToolChoice: json.RawMessage(tc.choice)})
		if err != nil {
			t.Fatal(err)
		}
		if b.readRequested || b.missingToolCorrection(intro, nil) != noToolCorrection {
			t.Errorf("must not override %s / %s", tc.choice, tc.content)
		}
	}
	if !canCorrectBeforeOutput(false, 0, "hist_abc", false, true) || !canCorrectBeforeOutput(false, 0, "", true, false) {
		t.Fatal("a new or replayable turn should recover")
	}
	if canCorrectBeforeOutput(true, 0, "hist_abc", false, true) || canCorrectBeforeOutput(false, 0, "fixed-alias", false, false) || canCorrectBeforeOutput(false, regenerations, "", true, false) {
		t.Fatal("must not replay an exposed, non-replayable or exhausted turn")
	}
}

func TestActionOnlyReadPreamble(t *testing.T) {
	const ask = "我们先把这些 bug 修了，OK，你去测吧"
	const intro = "我先读 privacy.rs 里的示例函数和 display.rs 里的状态检查，确认边界条件与现有单测后再改代码。"
	for _, tc := range []struct {
		name, user, reply, tool, choice string
		want                            toolCorrectionKind
	}{
		{"reported", ask, intro, "Read", "auto", correctReadPromise},
		{"english", "Please inspect notes.txt now.", "I'll read notes.txt first.", "Read", "auto", correctReadPromise},
		{"finished", ask, "我读了 privacy.rs，已有两处检查。", "Read", "auto", noToolCorrection},
		{"answer after promise", ask, "我先读 privacy.rs。结果：没有这条分支。", "Read", "auto", noToolCorrection},
		{"permission", ask, "我先读 privacy.rs，如果你同意。", "Read", "auto", noToolCorrection},
		{"question", "How would you fix this?", "I'll read notes.txt first.", "Read", "auto", noToolCorrection},
		{"quote", "Please translate: I will read notes.txt.", "我先读 notes.txt。", "Read", "auto", noToolCorrection},
		{"no suitable tool", ask, intro, "Write", "auto", noToolCorrection},
		{"choice none", ask, intro, "Read", "none", noToolCorrection},
		{"actual call", ask, intro + "\n[Call:Read]\n[/Call]", "Read", "auto", noToolCorrection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.user)
			b, err := claudeToolBridge(claude.ClaudeRequest{Messages: []claude.Message{{Role: "user", Content: raw}}, Tools: []claude.Tool{{Name: &tc.tool}}, ToolChoice: json.RawMessage(`{"type":"` + tc.choice + `"}`)})
			if err != nil {
				t.Fatal(err)
			}
			text, calls, err := b.Parse(tc.reply)
			if err != nil {
				t.Fatal(err)
			}
			if got := b.missingToolCorrection(text, calls); got != tc.want {
				t.Fatalf("correction = %v; want %v", got, tc.want)
			}
			if got := b.truncated(true).missingToolCorrection(text, calls); got != noToolCorrection {
				t.Fatalf("must not repair a truncated reply: %v", got)
			}
			if tc.name == "actual call" && len(calls) != 1 {
				t.Fatal("lost real tool call")
			}
			if tc.name == "reported" {
				p := newStreamProjection(b, false)
				if err := p.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: tc.reply}, func(gemini.Event) error { t.Fatal("short intro was already sent"); return nil }); err != nil {
					t.Fatal(err)
				}
				if p.visibleOutput || !strings.Contains(p.heldText, "privacy.rs") {
					t.Fatal("intro not held before correction")
				}
			}
		})
	}
}
