package gemini

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxAttachmentTextBytes caps each plain-text context attachment to 240 KiB.
// Google Gemini Web silently truncates a single text/plain upload around ~300-400 KiB,
// whereas multiple <= 240 KiB text files alongside an inline prompt tail are read losslessly.
const MaxAttachmentTextBytes = 240 * 1024

// DefaultInlineTailRunes is the preferred rune budget preserved directly inline at the
// tail of the prompt when spilling older context to chunked attachments, ensuring the
// latest user message, recent turns, tool outputs, and tool protocol are never truncated.
const DefaultInlineTailRunes = 600_000

// MaxAttachmentsPerMessage limits total attachments on one Gemini Web request.
const MaxAttachmentsPerMessage = 10

// SplitLongPrompt keeps the most recent portion of body (plus tailSuffix) inline within
// MaxPromptLength and spills older prefix content into deterministic <= MaxAttachmentTextBytes
// UTF-8 plain-text attachments. Because prefix chunks are cut forward from byte 0 at clean
// turn/newline boundaries, earlier chunks remain byte-for-byte stable across subsequent turns
// and hit the per-client upload cache.
func SplitLongPrompt(body string, tailSuffix string, existingFiles int, filePrefix string) (string, []FileData) {
	if filePrefix == "" {
		filePrefix = "message"
	}
	return splitLongPromptWithLimits(body, tailSuffix, existingFiles, filePrefix, MaxPromptLength, DefaultInlineTailRunes, MaxAttachmentTextBytes, MaxAttachmentsPerMessage)
}

func splitLongPromptWithLimits(
	body string,
	tailSuffix string,
	existingFiles int,
	filePrefix string,
	maxPromptRunes int,
	defaultInlineTailRunes int,
	maxChunkBytes int,
	maxAttachments int,
) (string, []FileData) {
	if maxChunkBytes <= 0 {
		maxChunkBytes = MaxAttachmentTextBytes
	}
	if maxPromptRunes <= 0 {
		maxPromptRunes = MaxPromptLength
	}
	if defaultInlineTailRunes <= 0 || defaultInlineTailRunes > maxPromptRunes {
		defaultInlineTailRunes = maxPromptRunes / 2
	}

	suffixRunes := utf8.RuneCountInString(tailSuffix)
	if utf8.RuneCountInString(body)+suffixRunes <= maxPromptRunes {
		return body + tailSuffix, nil
	}

	const headerReserve = 512
	maxInlineRunes := maxPromptRunes - suffixRunes - headerReserve
	if maxInlineRunes < 0 {
		maxInlineRunes = 0
	}
	targetInlineRunes := min(defaultInlineTailRunes, maxInlineRunes)

	availSlots := maxAttachments - existingFiles
	if availSlots < 0 {
		availSlots = 0
	}

	// Fast path when no attachment slots remain: keep the maximum inline tail.
	if availSlots == 0 {
		tail := keepTailRunes(body, maxInlineRunes)
		header := "Note: the earliest portion of this conversation was omitted to stay within the prompt length limit. Continue with the recent context below and respond directly to the latest request.\n\n"
		return assembleInlinePrompt(header, tail, tailSuffix, maxPromptRunes), nil
	}

	// Cut forward from byte 0 in deterministic <= maxChunkBytes pieces until the
	// remaining tail fits inside targetInlineRunes.
	var rawChunks []string
	rem := body
	remRunes := utf8.RuneCountInString(rem)
	for remRunes > targetInlineRunes && len(rem) > 0 {
		cut := cutChunkBoundary(rem, maxChunkBytes)
		if cut <= 0 || cut >= len(rem) {
			break
		}
		chunk := rem[:cut]
		chunkRunes := utf8.RuneCountInString(chunk)
		// Avoid creating an empty inline tail when a single cut would eat everything.
		if remRunes-chunkRunes == 0 && targetInlineRunes > 0 {
			break
		}
		rawChunks = append(rawChunks, chunk)
		rem = rem[cut:]
		remRunes -= chunkRunes
	}

	// If chunk count exceeds available attachment slots, pull the most recent chunks
	// back into the inline tail up to maxInlineRunes before dropping the oldest overflow.
	for len(rawChunks) > availSlots {
		last := rawChunks[len(rawChunks)-1]
		lastRunes := utf8.RuneCountInString(last)
		if remRunes+lastRunes > maxInlineRunes {
			break
		}
		rem = last + rem
		remRunes += lastRunes
		rawChunks = rawChunks[:len(rawChunks)-1]
	}

	droppedOlder := false
	if len(rawChunks) > availSlots {
		rawChunks = rawChunks[len(rawChunks)-availSlots:]
		droppedOlder = true
	}

	// Guarantee rem itself still fits inside maxInlineRunes even if the last turn was huge.
	if remRunes > maxInlineRunes {
		// Try spilling overflow from the front of rem into any remaining free slots first.
		for remRunes > maxInlineRunes && len(rawChunks) < availSlots && len(rem) > 0 {
			cut := cutChunkBoundary(rem, maxChunkBytes)
			if cut <= 0 || cut >= len(rem) {
				break
			}
			rawChunks = append(rawChunks, rem[:cut])
			rem = rem[cut:]
			remRunes = utf8.RuneCountInString(rem)
		}
		if remRunes > maxInlineRunes {
			rem = keepTailRunes(rem, maxInlineRunes)
			droppedOlder = true
		}
	}

	files := make([]FileData, 0, len(rawChunks))
	names := make([]string, 0, len(rawChunks))
	for i, chunk := range rawChunks {
		name := fmt.Sprintf("%s_part_%d.txt", filePrefix, i+1)
		names = append(names, name)
		files = append(files, FileData{
			Data:     []byte(chunk),
			FileName: name,
			MimeType: "text/plain",
		})
	}

	var header strings.Builder
	if droppedOlder {
		header.WriteString("Note: the earliest portion of this very long conversation was omitted due to attachment limits. ")
	}
	if len(names) > 0 {
		fmt.Fprintf(&header, "Earlier conversation context is attached in chronological order in: %s. Read all attached files in order first, then continue seamlessly with the recent context below and respond directly to the latest request.\n\n", strings.Join(names, ", "))
	}

	return assembleInlinePrompt(header.String(), rem, tailSuffix, maxPromptRunes), files
}

func assembleInlinePrompt(header, tail, tailSuffix string, maxPromptRunes int) string {
	allowed := maxPromptRunes - utf8.RuneCountInString(header) - utf8.RuneCountInString(tailSuffix)
	if allowed < 0 {
		allowed = 0
	}
	if utf8.RuneCountInString(tail) > allowed {
		tail = keepTailRunes(tail, allowed)
	}
	return header + tail + tailSuffix
}

// cutChunkBoundary picks a deterministic UTF-8 byte offset <= maxBytes preferring
// ChatML turn boundaries ("\n<|im_start|>"), then newlines, then spaces.
func cutChunkBoundary(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return len(s)
	}
	limit := maxBytes
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	if limit == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return size
	}
	floor := limit / 2
	if idx := strings.LastIndex(s[floor:limit], "\n<|im_start|>"); idx >= 0 {
		return floor + idx + 1
	}
	if idx := strings.LastIndexByte(s[floor:limit], '\n'); idx >= 0 {
		return floor + idx + 1
	}
	spaceFloor := (limit * 3) / 4
	if idx := strings.LastIndexByte(s[spaceFloor:limit], ' '); idx >= 0 {
		return spaceFloor + idx + 1
	}
	return limit
}

// keepTailRunes returns the trailing portion of s with at most maxRunes UTF-8 runes,
// snapping forward slightly to a clean ChatML turn or newline boundary when available.
func keepTailRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	total := utf8.RuneCountInString(s)
	if total <= maxRunes {
		return s
	}
	skip := total - maxRunes
	byteOffset := 0
	for i := 0; i < skip && byteOffset < len(s); i++ {
		_, size := utf8.DecodeRuneInString(s[byteOffset:])
		byteOffset += size
	}
	tail := s[byteOffset:]
	snapWindow := min(len(tail), 4096)
	if idx := strings.Index(tail[:snapWindow], "<|im_start|>"); idx > 0 {
		return tail[idx:]
	}
	if idx := strings.IndexByte(tail[:snapWindow], '\n'); idx >= 0 && idx+1 < len(tail) {
		return tail[idx+1:]
	}
	return tail
}
