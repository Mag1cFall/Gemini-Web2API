package adapter

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

func TestTranscriptPromptSplitsOverMaxLengthWithoutTruncatingTail(t *testing.T) {
	turns := make([]transcriptTurn, 0, 120)
	turns = append(turns, transcriptTurn{Role: "system", Text: "SYSTEM_PROMPT_MARKER"})
	for i := 1; i <= 118; i++ {
		turns = append(turns, transcriptTurn{
			Role: "user",
			Text: fmt.Sprintf("Turn %03d <<<TURN_%03d>>> %s", i, i, strings.Repeat("0123456789", 1000)),
		})
	}
	turns = append(turns, transcriptTurn{Role: "user", Text: "FINAL_USER_INSTRUCTION <<<TURN_FINAL>>>"})
	suffix := "TOOL_PROTOCOL_MARKER"

	prompt, files := transcriptPrompt(turns, suffix, nil)
	if len(files) < 2 {
		t.Fatalf("expected multiple chunked history attachments over MaxPromptLength, got %d", len(files))
	}
	for _, f := range files {
		if len(f.Data) > gemini.MaxAttachmentTextBytes {
			t.Fatalf("attachment %s size %d exceeds MaxAttachmentTextBytes %d", f.FileName, len(f.Data), gemini.MaxAttachmentTextBytes)
		}
	}
	if !strings.Contains(prompt, "<<<TURN_FINAL>>>") {
		t.Fatalf("expected final user instruction to stay directly inline in prompt")
	}
	if !strings.Contains(prompt, "TOOL_PROTOCOL_MARKER") {
		t.Fatalf("expected tool protocol suffix to stay inline in prompt")
	}
	if !strings.HasSuffix(prompt, "<|im_start|>assistant\n") {
		t.Fatalf("expected prompt to end with assistant role header")
	}
	if !strings.Contains(string(files[0].Data), "SYSTEM_PROMPT_MARKER") {
		t.Fatalf("expected earliest system prompt preserved in first history chunk")
	}
}
