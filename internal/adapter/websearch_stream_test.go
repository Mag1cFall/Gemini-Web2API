package adapter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func TestStreamProjectionWebSearchOptionalStreamsLiveBody(t *testing.T) {
	bridge := ToolBridge{
		Definitions: []ToolDefinition{{Name: "exec_command", Description: "run shell"}},
		WebSearch:   true,
	}
	proj := newStreamProjection(bridge, true)
	if !proj.gateCalls || !proj.holdOpening {
		t.Fatalf("expected optional WebSearch with client tools to enable gateCalls & holdOpening, got bufferText=%v gateCalls=%v holdOpening=%v",
			proj.bufferText, proj.gateCalls, proj.holdOpening)
	}

	var emitted strings.Builder
	emit := func(ev gemini.Event) error {
		if ev.Kind == gemini.EventText {
			emitted.WriteString(ev.Delta)
		}
		return nil
	}

	var thoughts strings.Builder
	if err := proj.project(gemini.Event{Kind: gemini.EventThought, Operation: gemini.SnapshotAppend, Delta: "checking files"}, func(ev gemini.Event) error {
		if ev.Kind == gemini.EventThought {
			thoughts.WriteString(ev.Delta)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if thoughts.String() != "checking files" {
		t.Fatalf("expected live thought, got %q", thoughts.String())
	}

	chunk1 := "Here is the exact root cause we found in the codebase.\n"
	if err := proj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: chunk1}, emit); err != nil {
		t.Fatal(err)
	}
	if emitted.Len() == 0 {
		t.Fatalf("expected body text to release live after 48B clause boundary even with optional web_search mounted")
	}
	chunk2 := "Next we apply the targeted patch and re-run the test suite."
	if err := proj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: chunk2}, emit); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emitted.String(), "root cause") {
		t.Fatalf("expected live emitted body text, got %q", emitted.String())
	}
}

func TestStreamProjectionWebSearchOnlyNoDefsStreamsImmediately(t *testing.T) {
	bridge := ToolBridge{WebSearch: true}
	proj := newStreamProjection(bridge, true)
	if proj.bufferText {
		t.Fatalf("expected optional WebSearch without tool definitions to stream body without holdAll")
	}
	var got string
	if err := proj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: "Hello"}, func(ev gemini.Event) error {
		got += ev.Delta
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got != "Hello" {
		t.Fatalf("expected immediate first-token text stream, got %q", got)
	}
}

func TestStreamProjectionWebSearchCitationsEventBuffersWhenEarly(t *testing.T) {
	bridge := ToolBridge{
		Definitions: []ToolDefinition{{Name: "exec_command"}},
		WebSearch:   true,
	}
	proj := newStreamProjection(bridge, true)
	if err := proj.project(gemini.Event{
		Kind:      gemini.EventCitations,
		Citations: []gemini.Citation{{ID: 1, URL: "https://example.com", Title: "Example"}},
	}, func(gemini.Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !proj.bufferText || proj.gateCalls {
		t.Fatalf("expected EventCitations to switch projection into buffered mode for structured citation emission, got bufferText=%v gateCalls=%v",
			proj.bufferText, proj.gateCalls)
	}
}

func TestStreamProjectionRequireWebSearchStillHoldsAll(t *testing.T) {
	bridge := ToolBridge{
		Definitions:      []ToolDefinition{{Name: "exec_command"}},
		WebSearch:        true,
		RequireWebSearch: true,
	}
	proj := newStreamProjection(bridge, true)
	if !proj.bufferText || proj.gateCalls || proj.holdOpening {
		t.Fatalf("expected RequireWebSearch to keep full body holdAll for citation validation/retry, got bufferText=%v gateCalls=%v holdOpening=%v",
			proj.bufferText, proj.gateCalls, proj.holdOpening)
	}
	var emitted string
	if err := proj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: strings.Repeat("Long answer sentence. ", 20)}, func(ev gemini.Event) error {
		emitted += ev.Delta
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if emitted != "" {
		t.Fatalf("expected RequireWebSearch to buffer all body text until validation, got %q", emitted)
	}
}

func TestStreamProjectionToolOpeningFastReleaseVsSuspiciousHold(t *testing.T) {
	bridge := ToolBridge{
		Choice:      "auto",
		Definitions: []ToolDefinition{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}

	cleanProj := newStreamProjection(bridge, true)
	var cleanEmitted []string
	cleanOpening := "QUIC 是一种基于 UDP 构建的现代低延迟传输协议。\n下面继续展开核心原理"
	if err := cleanProj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: cleanOpening}, func(ev gemini.Event) error {
		cleanEmitted = append(cleanEmitted, ev.Delta)
		return nil
	}); err != nil {
		t.Fatalf("clean opening project failed: %v", err)
	}
	if len(cleanEmitted) == 0 || !strings.HasPrefix(cleanEmitted[0], "QUIC 是一种基于 UDP") {
		t.Fatalf("expected fast release on clean opening <600B, got emitted=%v held=%q", cleanEmitted, cleanProj.heldText)
	}

	suspiciousProj := newStreamProjection(bridge, true)
	var suspiciousEmitted []string
	suspiciousOpening := "抱歉，由于当前对话中工具调用的配额与次数问题，我接下来需要先说明具体限制。"
	if err := suspiciousProj.project(gemini.Event{Kind: gemini.EventText, Operation: gemini.SnapshotAppend, Delta: suspiciousOpening}, func(ev gemini.Event) error {
		suspiciousEmitted = append(suspiciousEmitted, ev.Delta)
		return nil
	}); err != nil {
		t.Fatalf("suspicious opening project failed: %v", err)
	}
	if len(suspiciousEmitted) != 0 || !suspiciousProj.holdOpening {
		t.Fatalf("expected suspicious opening to stay held, got emitted=%v holdOpening=%v", suspiciousEmitted, suspiciousProj.holdOpening)
	}
}
