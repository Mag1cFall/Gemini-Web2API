package gemini

import "testing"

func TestThinkingLevelSavedChatOnly(t *testing.T) {
	if ThinkingLevel(0).SavedChatOnly() {
		t.Fatalf("unspecified thinking level should not require saved chat")
	}
	if ThinkingLow.SavedChatOnly() {
		t.Fatalf("ThinkingLow should keep Temporary Chat enabled")
	}
	if !ThinkingMedium.SavedChatOnly() {
		t.Fatalf("ThinkingMedium must disable Temporary Chat so Gemini Web honors thinking")
	}
	if !ThinkingHigh.SavedChatOnly() {
		t.Fatalf("ThinkingHigh must disable Temporary Chat so Gemini Web honors thinking")
	}
}

func TestModelEffectiveThinkingLevel(t *testing.T) {
	chatModel := Model{
		ID:             "gemini-helium",
		ThinkingLevels: []ThinkingLevel{ThinkingLow, ThinkingMedium, ThinkingHigh},
	}
	if got := chatModel.EffectiveThinkingLevel(ThinkingHigh); got != ThinkingHigh || !got.SavedChatOnly() {
		t.Fatalf("expected ThinkingHigh (SavedChatOnly=true), got %v", got)
	}
	if got := chatModel.EffectiveThinkingLevel(ThinkingLow); got != ThinkingLow || got.SavedChatOnly() {
		t.Fatalf("expected ThinkingLow (SavedChatOnly=false), got %v", got)
	}

	taskModel := Model{
		ID:             "gemini-helium-task",
		Feature:        FeatureTask,
		ThinkingLevels: []ThinkingLevel{ThinkingLow},
	}
	if got := taskModel.EffectiveThinkingLevel(ThinkingHigh); got != ThinkingLow {
		t.Fatalf("expected task model to clamp ThinkingHigh to ThinkingLow, got %v", got)
	}
}

func TestBuildGeneratePayloadThinkingHighDisablesTempSlot(t *testing.T) {
	req := GenerateRequest{
		Prompt:        "test",
		ModelMode:     3,
		ThinkingLevel: ThinkingHigh,
		Conversation:  NewConversationState(),
	}
	// When SAVE_HISTORY=false, ThinkingHigh.SavedChatOnly() forces temporaryChat=false.
	temporaryChat := !req.Feature.SavedChatOnly() && !req.ThinkingLevel.SavedChatOnly() && req.FormatOption == 0 && !req.ClientTools
	if temporaryChat {
		t.Fatalf("expected temporaryChat=false for ThinkingHigh")
	}
	inner := buildGeneratePayload(req, "en", Preferences{}, "req-1", "ctx-1", temporaryChat, false)
	if inner[45] != nil {
		t.Fatalf("expected inner[45] to be nil when temporaryChat=false, got %v", inner[45])
	}
	if inner[80] != int(ThinkingHigh) {
		t.Fatalf("expected inner[80]=%d, got %v", int(ThinkingHigh), inner[80])
	}
}
