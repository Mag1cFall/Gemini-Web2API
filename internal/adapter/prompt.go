package adapter

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

// generatedFileSeq 在同一时钟步长内为自动命名的附件分配递增序号，避免命中上传缓存
var generatedFileSeq atomic.Uint64

// generatedFileName 为未提供文件名的内联或远程附件生成唯一文件名
func generatedFileName(prefix, mediaType string, data []byte) string {
	return fmt.Sprintf("%s_%d_%d%s", prefix, time.Now().UnixNano(), generatedFileSeq.Add(1), mimeTypeToExt(cmp.Or(mediaType, http.DetectContentType(data))))
}

// writeTextSegment 把同一消息的一个文本段写入提示词，与前文相接处两侧都不是空白时以换行分隔
func writeTextSegment(builder *strings.Builder, text string) {
	if text == "" {
		return
	}
	if current := builder.String(); current != "" {
		last, _ := utf8.DecodeLastRuneInString(current)
		first, _ := utf8.DecodeRuneInString(text)
		if !unicode.IsSpace(last) && !unicode.IsSpace(first) {
			builder.WriteByte('\n')
		}
	}
	builder.WriteString(text)
}

// decodeMessageContent 把消息内容解码为提示词正文与附件，toolNames 是历史调用 ID 到工具名称的映射，用于写出工具结果
func decodeMessageContent(ctx context.Context, raw json.RawMessage, client *gemini.Client, toolNames map[string]string) (string, []gemini.FileData, error) {
	return decodeMessageContentWithMedia(ctx, raw, client, toolNames, true)
}

// decodeMessageContentWithMedia 解码消息内容；includeMedia 为 false 时跳过历史媒体附件的下载与上传，仅保留文字占位，避免全量重建时旧截图劫持当前轮注意力
func decodeMessageContentWithMedia(ctx context.Context, raw json.RawMessage, client *gemini.Client, toolNames map[string]string, includeMedia bool) (string, []gemini.FileData, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if !includeMedia {
			return markdownImagePattern.ReplaceAllString(text, "[Historical image omitted]"), nil, nil
		}
		return decodeMarkdownImages(ctx, text, client)
	}

	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, fmt.Errorf("消息 content 必须是字符串或内容段数组")
	}

	var builder strings.Builder
	var files []gemini.FileData
	for _, part := range parts {
		var partType string
		_ = json.Unmarshal(part["type"], &partType)
		switch partType {
		case "text", "input_text", "output_text":
			var value string
			_ = json.Unmarshal(part["text"], &value)
			writeTextSegment(&builder, value)
		case "refusal":
			var value string
			_ = json.Unmarshal(part["refusal"], &value)
			writeTextSegment(&builder, value)
		case "image_url", "input_image", "image":
			if !includeMedia {
				builder.WriteString("[Historical image omitted]")
				continue
			}
			label, file, err := decodeImagePart(ctx, part, client)
			if err != nil {
				return "", nil, err
			}
			builder.WriteString(label)
			if file != nil {
				files = append(files, *file)
			}
		case "document", "input_file", "input_audio", "audio", "input_video", "video", "video_url", "file":
			if partType == "document" {
				var source struct {
					Type    string          `json:"type"`
					Data    string          `json:"data"`
					Content json.RawMessage `json:"content"`
				}
				_ = json.Unmarshal(part["source"], &source)
				if source.Type == "text" {
					builder.WriteString(source.Data)
					continue
				}
				if source.Type == "content" {
					text, attachments, err := decodeMessageContentWithMedia(ctx, source.Content, client, toolNames, includeMedia)
					if err != nil {
						return "", nil, err
					}
					builder.WriteString(text)
					files = append(files, attachments...)
					continue
				}
			}
			if !includeMedia {
				builder.WriteString("[Historical file omitted]")
				continue
			}
			if partType == "file" && len(part["file"]) > 0 {
				var nested map[string]json.RawMessage
				if err := json.Unmarshal(part["file"], &nested); err != nil {
					return "", nil, fmt.Errorf("file 内容段格式无效: %w", err)
				}
				part = nested
			}
			label, file, err := decodeFilePart(ctx, part, client)
			if err != nil {
				return "", nil, err
			}
			builder.WriteString(label)
			if file != nil {
				files = append(files, *file)
			}
		case "server_tool_use", "web_search_tool_result", "web_fetch_tool_result", "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result",
			"tool_search_tool_result", "advisor_tool_result", "mcp_tool_use", "mcp_tool_result", "container_upload", "search_result", "tool_reference":
			appendTranscriptObject(&builder, part)
		case "compaction":
			var summary string
			_ = json.Unmarshal(part["content"], &summary)
			writeTextSegment(&builder, summary)
		case "tool_use":
			var name string
			_ = json.Unmarshal(part["name"], &name)
			writeCallBlock(&builder, name, part["input"])
		case "tool_result":
			var id string
			_ = json.Unmarshal(part["tool_use_id"], &id)
			content, attachments, err := toolResultContentWithMedia(ctx, part["content"], client, includeMedia)
			if err != nil {
				return "", nil, err
			}
			files = append(files, attachments...)
			var failed bool
			_ = json.Unmarshal(part["is_error"], &failed)
			if failed && strings.TrimSpace(content) == "" {
				content = failedResult
			}
			writeResultBlock(&builder, cmp.Or(toolNames[id], id), content)
		case "thinking", "redacted_thinking":
		default:
			return "", nil, fmt.Errorf("不支持的消息内容段类型 %q", partType)
		}
	}
	return builder.String(), files, nil
}

// toolResultContent 返回工具结果写入提示词的原文与附件：字符串取原文，内容段数组解码为正文与附件，其余取 JSON 原文
func toolResultContent(ctx context.Context, raw json.RawMessage, client *gemini.Client) (string, []gemini.FileData, error) {
	return toolResultContentWithMedia(ctx, raw, client, true)
}

func toolResultContentWithMedia(ctx context.Context, raw json.RawMessage, client *gemini.Client, includeMedia bool) (string, []gemini.FileData, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil, nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) == nil {
		return decodeMessageContentWithMedia(ctx, raw, client, nil, includeMedia)
	}
	return string(raw), nil, nil
}

var markdownImagePattern = regexp.MustCompile(`!\[[^\r\n]*\]\((data:image/[A-Za-z0-9.+-]+(?:;[A-Za-z0-9=._-]+)*;base64,[A-Za-z0-9+/_=-]+)\)`)

func decodeMarkdownImages(ctx context.Context, text string, client *gemini.Client) (string, []gemini.FileData, error) {
	matches := markdownImagePattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, nil, nil
	}

	var builder strings.Builder
	files := make([]gemini.FileData, 0, len(matches))
	cursor := 0
	for _, match := range matches {
		builder.WriteString(text[cursor:match[0]])
		imageURL, _ := json.Marshal(text[match[2]:match[3]])
		label, file, err := decodeImagePart(ctx, map[string]json.RawMessage{"image_url": imageURL}, client)
		if err != nil {
			return "", nil, err
		}
		builder.WriteString(label)
		if file != nil {
			files = append(files, *file)
		}
		cursor = match[1]
	}
	builder.WriteString(text[cursor:])
	return builder.String(), files, nil
}

func decodeImagePart(ctx context.Context, part map[string]json.RawMessage, client *gemini.Client) (string, *gemini.FileData, error) {
	if file, ok, err := referencedFile(ctx, part); ok || err != nil {
		return "[Image]", file, err
	}
	var imageURL string
	if raw := part["image_url"]; len(raw) > 0 {
		if json.Unmarshal(raw, &imageURL) != nil {
			var value struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(raw, &value)
			imageURL = value.URL
		}
	}
	if imageURL == "" {
		_ = json.Unmarshal(part["url"], &imageURL)
	}
	var source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	}
	_ = json.Unmarshal(part["source"], &source)
	imageURL = cmp.Or(imageURL, source.URL)
	if isYouTubeURL(imageURL) {
		return "\n" + imageURL + "\n", nil, nil
	}
	if imageURL != "" && !strings.HasPrefix(imageURL, "data:") {
		data, err := fetchRemoteMedia(ctx, client, imageURL)
		if err != nil {
			return "", nil, fmt.Errorf("下载远程图片失败: %w", err)
		}
		filename := generatedFileName("image", source.MediaType, data)
		return "[Image]", &gemini.FileData{Data: data, FileName: filename, MimeType: source.MediaType}, nil
	}
	if imageURL != "" {
		mime, data, ok := strings.Cut(strings.TrimPrefix(imageURL, "data:"), ",")
		if !ok {
			return "", nil, fmt.Errorf("图片 data URL 缺少数据")
		}
		source.MediaType, _, _ = strings.Cut(mime, ";")
		source.Data = data
	}
	if mimeType, data, ok := splitDataURL(source.Data); ok {
		source.MediaType, source.Data = cmp.Or(source.MediaType, mimeType), data
	}
	if source.Data == "" {
		return "", nil, fmt.Errorf("图片内容为空")
	}

	data, err := decodeBase64(source.Data)
	if err != nil {
		return "", nil, fmt.Errorf("图片 base64 解码失败: %w", err)
	}
	filename := generatedFileName("image", source.MediaType, data)
	return "[Image]", &gemini.FileData{Data: data, FileName: filename, MimeType: source.MediaType}, nil
}

func decodeFilePart(ctx context.Context, part map[string]json.RawMessage, client *gemini.Client) (string, *gemini.FileData, error) {
	if file, ok, err := referencedFile(ctx, part); ok || err != nil {
		return "[File]", file, err
	}
	var source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	}
	_ = json.Unmarshal(part["source"], &source)
	var embedded struct {
		Data     string `json:"data"`
		Format   string `json:"format"`
		MimeType string `json:"mime_type"`
	}
	for _, field := range []string{"input_audio", "audio", "input_video", "video"} {
		if len(part[field]) == 0 {
			continue
		}
		if err := json.Unmarshal(part[field], &embedded); err != nil {
			return "", nil, fmt.Errorf("媒体内容格式无效: %w", err)
		}
		if source.Data == "" {
			source.Data = embedded.Data
		}
		if source.MediaType == "" {
			source.MediaType = embedded.MimeType
			if source.MediaType == "" {
				source.MediaType = mediaFormatMIME(embedded.Format)
			}
		}
		break
	}
	var fileURL, filename string
	_ = json.Unmarshal(part["file_url"], &fileURL)
	_ = json.Unmarshal(part["filename"], &filename)
	if fileURL == "" {
		fileURL = source.URL
	}
	if raw := part["video_url"]; fileURL == "" && len(raw) > 0 && json.Unmarshal(raw, &fileURL) != nil {
		var value struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(raw, &value)
		fileURL = value.URL
	}
	if isYouTubeURL(fileURL) {
		return "\n" + fileURL + "\n", nil, nil
	}
	if fileURL != "" && !strings.HasPrefix(fileURL, "data:") {
		data, err := fetchRemoteMedia(ctx, client, fileURL)
		if err != nil {
			return "", nil, fmt.Errorf("下载远程文件失败: %w", err)
		}
		if filename == "" {
			filename = generatedFileName("file", source.MediaType, data)
		}
		return "[File]", &gemini.FileData{Data: data, FileName: filename, MimeType: source.MediaType}, nil
	}
	if strings.HasPrefix(fileURL, "data:") && source.Data == "" {
		source.Data = fileURL
	}
	if source.Data == "" {
		_ = json.Unmarshal(part["file_data"], &source.Data)
	}
	if source.Data == "" {
		return "", nil, fmt.Errorf("文件内容为空")
	}
	if strings.HasPrefix(source.Data, "data:") {
		metadata, data, ok := strings.Cut(strings.TrimPrefix(source.Data, "data:"), ",")
		if !ok {
			return "", nil, fmt.Errorf("文件 data URL 缺少数据")
		}
		source.MediaType, _, _ = strings.Cut(metadata, ";")
		source.Data = data
	}
	data, err := decodeBase64(source.Data)
	if err != nil {
		return "", nil, fmt.Errorf("文件 base64 解码失败: %w", err)
	}
	if filename == "" {
		filename = generatedFileName("file", source.MediaType, data)
	}
	return "[File]", &gemini.FileData{Data: data, FileName: filename, MimeType: source.MediaType}, nil
}

func mediaFormatMIME(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "m4a":
		return "audio/mp4"
	case "opus":
		return "audio/ogg"
	case "amr":
		return "audio/amr"
	case "aiff", "aif":
		return "audio/aiff"
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov", "quicktime":
		return "video/quicktime"
	default:
		return "application/octet-stream"
	}
}

func decodeBase64(value string) ([]byte, error) {
	encodings := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}
	for _, encoding := range encodings {
		if data, err := encoding.DecodeString(strings.TrimSpace(value)); err == nil {
			return data, nil
		}
	}
	return nil, fmt.Errorf("base64 数据无效")
}

// transcriptTurn 是转录中的一轮消息：角色与已写成提示词的正文
type transcriptTurn struct {
	Role string
	Text string
}

// renderTranscript 把消息与协议说明写成网页提示词：单条用户消息与官网一样发送原文并接上协议说明；开头的系统消息写成普通文字，其余消息写成 ChatML 角色块，协议说明作为最后一个系统块，末尾留出助手轮
func renderTranscript(turns []transcriptTurn, suffix string) string {
	turns = clientTurns(turns)
	if len(turns) == 1 && turns[0].Role == "user" {
		return turns[0].Text + suffix
	}
	var builder strings.Builder
	for len(turns) > 0 && turns[0].Role == "system" {
		builder.WriteString(strings.TrimSpace(turns[0].Text) + "\n\n")
		turns = turns[1:]
	}
	for _, turn := range turns {
		builder.WriteString(transcriptBlock(turn))
	}
	if suffix = strings.TrimSpace(suffix); suffix != "" {
		fmt.Fprintf(&builder, "<|im_start|>system\n%s\n<|im_end|>\n", suffix)
	}
	builder.WriteString("<|im_start|>assistant\n")
	return builder.String()
}

// replayInlineLimit 是全量重建时正文内联的字符上限；超过后把更早历史归档到 message.txt，
// 避免超长单轮内联提示词在官网 Task 模式下丢失尾部当前任务与工具协议。
const replayInlineLimit = 250_000

// transcriptPrompt 把转录与协议说明写成提示词；超过内联上限时转录写入 message.txt 附件，工具与输出格式的协议说明留在提示词正文
func transcriptPrompt(turns []transcriptTurn, suffix string, files []gemini.FileData) (string, []gemini.FileData) {
	prompt := renderTranscript(turns, suffix)
	if utf8.RuneCountInString(prompt) <= replayInlineLimit {
		return prompt, files
	}
	body := renderTranscript(turns, "")
	return gemini.LongPromptInstruction + suffix, append(files, gemini.FileData{Data: []byte(body), FileName: "message.txt", MimeType: "text/plain"})
}

// transcriptBlock 返回一轮对话在转录中的角色块
func transcriptBlock(turn transcriptTurn) string {
	return "<|im_start|>" + turn.Role + "\n" + strings.TrimRightFunc(turn.Text, unicode.IsSpace) + "\n<|im_end|>\n"
}

func appendTranscriptObject(builder *strings.Builder, value interface{}) {
	data, err := marshalJSON(value)
	if err != nil {
		return
	}
	if builder.Len() > 0 && !strings.HasSuffix(builder.String(), "\n") {
		builder.WriteByte('\n')
	}
	builder.Write(data)
	builder.WriteByte('\n')
}

func transcriptRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "assistant", "model":
		return "assistant"
	case "system", "developer":
		return "system"
	case "tool":
		return "tool"
	default:
		return "user"
	}
}
