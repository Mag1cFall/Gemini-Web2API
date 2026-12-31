package gemini

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitLongPromptUnderLimitUnchanged(t *testing.T) {
	body := "hello world"
	suffix := "\n<|im_start|>system\ntools\n<|im_end|>\n<|im_start|>assistant\n"
	got, files := SplitLongPrompt(body, suffix, 0, "history")
	if got != body+suffix {
		t.Fatalf("expected unchanged prompt, got len=%d", len(got))
	}
	if len(files) != 0 {
		t.Fatalf("expected no attachments under limit, got %d", len(files))
	}
}

func TestSplitLongPromptChunksOlderPrefixAndKeepsRecentTailInline(t *testing.T) {
	// Build a ~1.25M-rune ChatML conversation spanning 125 turns (~10KB each).
	var b strings.Builder
	for i := 1; i <= 125; i++ {
		fmt.Fprintf(&b, "<|im_start|>user\nTurn %03d question <<<MARKER_%03d>>>\n", i, i)
		b.WriteString(strings.Repeat("abcdefghij", 1000))
		b.WriteString("\n<|im_end|>\n")
	}
	body := b.String()
	suffix := "<|im_start|>system\nTOOL_PROTOCOL_SUFFIX\n<|im_end|>\n<|im_start|>assistant\n"

	prompt, files := SplitLongPrompt(body, suffix, 0, "history")
	if gotRunes := utf8.RuneCountInString(prompt); gotRunes > MaxPromptLength {
		t.Fatalf("inline prompt exceeds MaxPromptLength: %d > %d", gotRunes, MaxPromptLength)
	}
	if len(files) < 2 {
		t.Fatalf("expected multiple <=240KiB chunks, got %d", len(files))
	}
	for i, f := range files {
		if len(f.Data) == 0 || len(f.Data) > MaxAttachmentTextBytes {
			t.Fatalf("chunk %d (%s) byte size %d out of bounds (1..%d)", i, f.FileName, len(f.Data), MaxAttachmentTextBytes)
		}
		if !utf8.Valid(f.Data) {
			t.Fatalf("chunk %d (%s) split invalid UTF-8", i, f.FileName)
		}
		if f.MimeType != "text/plain" {
			t.Fatalf("chunk %d unexpected mime %q", i, f.MimeType)
		}
	}
	// Latest turn and tool protocol suffix MUST be directly inline, never buried in an attachment.
	if !strings.Contains(prompt, "<<<MARKER_125>>>") {
		t.Fatalf("latest marker missing from inline prompt tail")
	}
	if !strings.HasSuffix(prompt, suffix) {
		t.Fatalf("expected inline prompt to end with tool protocol suffix")
	}
	// Earliest turn MUST be intact in chunk 1, and concatenating chunks + inline tail must preserve ALL 125 markers losslessly!
	var combined strings.Builder
	for _, f := range files {
		combined.Write(f.Data)
	}
	combined.WriteString(prompt)
	all := combined.String()
	for i := 1; i <= 125; i++ {
		marker := fmt.Sprintf("<<<MARKER_%03d>>>", i)
		if !strings.Contains(all, marker) {
			t.Fatalf("marker %s lost during SplitLongPrompt", marker)
		}
	}

	// Deterministic forward chunking: appending Turn 126 MUST keep history_part_1.txt byte-for-byte identical
	// so uploadCache hits with zero re-upload latency!
	body2 := body + "<|im_start|>user\nTurn 126 follow-up <<<MARKER_126>>>\n<|im_end|>\n"
	_, files2 := SplitLongPrompt(body2, suffix, 0, "history")
	if len(files2) == 0 || string(files2[0].Data) != string(files[0].Data) || files2[0].FileName != files[0].FileName {
		t.Fatalf("expected first history chunk to remain byte-for-byte stable across subsequent turns for upload cache hit")
	}
}

func TestSplitLongPromptRespectsExistingAttachmentsAndSlotCap(t *testing.T) {
	// Simulate 8 existing user attachments -> only 2 attachment slots left, with a large body.
	body := strings.Repeat("<|im_start|>user\n"+strings.Repeat("x", 1000)+"\n<|im_end|>\n", 50)
	suffix := "<|im_start|>system\nSUFFIX\n<|im_end|>\n<|im_start|>assistant\n"
	prompt, files := splitLongPromptWithLimits(body, suffix, 8, "history", 12_000, 6_000, 4_000, 10)
	if len(files) > 2 {
		t.Fatalf("expected at most 2 extra chunks with 8 existing files, got %d", len(files))
	}
	if utf8.RuneCountInString(prompt) > 12_000 {
		t.Fatalf("prompt exceeded maxPromptRunes: %d", utf8.RuneCountInString(prompt))
	}
	if !strings.HasSuffix(prompt, suffix) {
		t.Fatalf("prompt must end with suffix")
	}

	// With 10 existing attachments (0 free slots), must return 0 extra files and still keep tail + suffix inline.
	bodyEnd := body + "<|im_start|>user\nFINAL_TAIL_MARKER\n<|im_end|>\n"
	prompt0, files0 := splitLongPromptWithLimits(bodyEnd, suffix, 10, "history", 12_000, 6_000, 4_000, 10)
	if len(files0) != 0 {
		t.Fatalf("expected 0 chunks when attachment slots exhausted, got %d", len(files0))
	}
	if !strings.Contains(prompt0, "FINAL_TAIL_MARKER") || !strings.HasSuffix(prompt0, suffix) {
		t.Fatalf("expected FINAL_TAIL_MARKER and suffix preserved inline when slots exhausted")
	}
}
