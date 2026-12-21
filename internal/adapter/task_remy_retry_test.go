package adapter

import (
	"sync/atomic"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func TestTaskRemyProgressDoesNotMarkLocalToolCalled(t *testing.T) {
	var called atomic.Bool
	taskModel := gemini.Model{ID: "gemini-helium-task", Feature: gemini.FeatureTask}
	markLocalToolEvent(gemini.Event{Kind: gemini.EventMCPTool, Delta: "remy_search"}, taskModel, &called)
	if called.Load() {
		t.Fatal("ordinary -task Remy progress must not set localToolCalled")
	}

	localTaskModel := gemini.Model{ID: "gemini-helium-task-local", Feature: gemini.FeatureTask, CustomAppID: "app-1"}
	markLocalToolEvent(gemini.Event{Kind: gemini.EventMCPTool, Delta: "read_file"}, localTaskModel, &called)
	if !called.Load() {
		t.Fatal("-local model MCP progress must set localToolCalled")
	}
}
