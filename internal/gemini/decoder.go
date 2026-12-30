package gemini

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxProtocolFrameSize = 64 * 1024 * 1024

// errStreamEnded 表示生成流在结束帧前被服务端关闭
var errStreamEnded = errors.New("官网的回答在结束前中断")

// ErrConversationLost 表示续接的网页会话在上游已不存在：上游在新会话中作答或返回 1097
var ErrConversationLost = errors.New("Gemini Web 网页会话已失效")

// FrameDecoder 将 Google 累计帧转换为唯一规范事件流
type FrameDecoder struct {
	texts       map[int]string
	emittedText map[int]string
	thoughts    map[int]string
	codes       map[codeEventKey]codeSnapshot
	citations   map[int][]Citation
	// markerCitations 是各候选正文中引用标记指向的网页来源
	markerCitations map[int][]Citation
	imageProgress   Phase
	media           map[string]struct{}
	lastSession     ConversationSnapshot
	// lost 是续接失效时上游新分配的会话
	lost        ConversationSnapshot
	metadata    EventMetadataData
	sawComplete bool
	sawError    bool
	sawEnd      bool
	// background 表示生成流以后台生成记录或运行中的 Task 状态结束，成品由 hNvQHb 读取
	background bool
	// videoBackground 表示生成流已收到 video_generation 后台进度，即使主候选伴随拒答文字先标完成，未收到媒体前仍需进入 hNvQHb 轮询
	videoBackground bool
	// awaitIncomplete 表示生成流没有完成的候选时按后台生成处理，用于 Deep Research 计划轮
	awaitIncomplete bool
	// continuedCID 是本轮续接的网页会话 ID，新会话为空
	continuedCID string
	// researchConfirm 为 Deep Research 计划卡片上确认按钮的文字
	researchConfirm string
	// heartbeat 在收到上游等待心跳帧 [{"37":[n]}] 时调用
	heartbeat func()
}

type codeEventKey struct {
	Candidate int
	Index     int
	Type      CodeEventType
}

type codeSnapshot struct {
	Index    int
	Type     CodeEventType
	Language string
	Content  string
	Offset   int
	Complete bool
}

// NewFrameDecoder 创建独立的单响应解码器
func NewFrameDecoder() *FrameDecoder {
	decoder := &FrameDecoder{}
	decoder.reset()
	return decoder
}

// begin 为新一轮回答重置解码状态
func (d *FrameDecoder) begin(state *ConversationState) {
	d.reset()
	d.lastSession = state.Snapshot()
	d.continuedCID = d.lastSession.CID
}

// Decode 依次解析 records 给出的生成流记录并原子更新会话状态
func (d *FrameDecoder) Decode(records func(yield func(streamRecord) error) error, state *ConversationState, emit func(Event) error) error {
	d.begin(state)

	var protocolErr *ProtocolError
	err := records(func(record streamRecord) error {
		switch {
		case record.bardCode != 0:
			protocolErr = bardProtocolError(record.bardCode)
			if record.bardCode == 1097 && d.continuedCID != "" {
				protocolErr = conversationLostError(fmt.Sprintf("续接的网页会话 %s 已在 Gemini Web 中失效 (1097)", d.continuedCID))
			}
			d.sawError = true
			return emit(Event{Kind: EventError, Err: protocolErr, FinishReason: FinishError})
		case record.err != nil:
			protocolErr = record.err
			d.sawError = true
			return emit(Event{Kind: EventError, Err: protocolErr, FinishReason: FinishError})
		case record.end:
			d.sawEnd = true
			if ((d.background || d.awaitIncomplete) && !d.sawComplete || d.videoBackground && len(d.media) == 0) && !d.sawError {
				d.background = true
				return nil
			}
			return d.finish(state, emit)
		case isHeartbeat(record.payload):
			if d.heartbeat != nil {
				d.heartbeat()
			}
			return nil
		}
		return d.decodePayload(record.payload, state, emit)
	})
	if err == nil && protocolErr == nil && !d.sawEnd {
		err = retryableProtocolError(errStreamEnded.Error(), errStreamEnded)
	}
	if streamInterrupted(err) {
		for candidateIndex := range d.texts {
			if flushErr := d.flushText(candidateIndex, emit); flushErr != nil {
				return flushErr
			}
		}
	}
	if err != nil {
		return err
	}
	if protocolErr != nil {
		return protocolErr
	}
	return nil
}

// isHeartbeat 判断载荷是否为上游生成期间约每 60 s 一帧的等待心跳 [{"37":[n]}]
func isHeartbeat(payload []any) bool {
	if len(payload) != 1 {
		return false
	}
	fields, ok := payload[0].(map[string]any)
	if !ok {
		return false
	}
	_, ok = fields["37"]
	return ok && len(fields) == 1
}

// decodeTurn 解析 hNvQHb 读取到的已完成回答，只输出解码器此前未输出的正文
func (d *FrameDecoder) decodeTurn(payload []any, state *ConversationState, emit func(Event) error) error {
	if err := d.decodePayload(payload, state, emit); err != nil {
		return err
	}
	return d.finish(state, emit)
}

// finish 在回答结束时发布剩余正文与结束原因
func (d *FrameDecoder) finish(state *ConversationState, emit func(Event) error) error {
	if !d.sawComplete && !d.sawError {
		return retryableProtocolError("官网的回答没有完成就结束了", nil)
	}
	for candidateIndex := range d.texts {
		if err := d.flushText(candidateIndex, emit); err != nil {
			return err
		}
	}
	finish := FinishStop
	if d.sawError {
		finish = FinishError
	}
	return emit(Event{Kind: EventDone, FinishReason: finish, Session: state.Snapshot()})
}

// bardProtocolError 把 BardErrorInfo 错误码映射为公开状态与重试策略
func bardProtocolError(code int) *ProtocolError {
	err := &ProtocolError{HTTPStatus: 502, Code: code, Retryable: true}
	switch code {
	case 1030:
		err.HTTPStatus = 429
		err.Message = "Gemini Web 当前请求过多或服务过载 (1030)"
	case 1031:
		err.HTTPStatus = 400
		err.Retryable = false
		err.Message = "Google 账号存储空间已满，无法继续处理请求 (1031)"
	case 1033:
		err.HTTPStatus = 503
		err.Cause = ErrAccountRestricted
		err.Message = "Gemini Web 账号未通过信任校验 (1033)"
	case 1036:
		err.HTTPStatus = 429
		err.Message = "Gemini Web 文件对话用量已达上限 (1036)"
	case 1037:
		err.HTTPStatus = 429
		err.Message = "Gemini Web 账号的当前模型用量已达上限 (1037)"
	case 1050:
		err.HTTPStatus = 400
		err.Retryable = false
		err.Message = "Gemini Web 模型与会话历史不一致 (1050)"
	case 1052:
		err.Retryable = false
		err.Message = "Gemini Web 拒绝了模型请求头，模型暂不可用或协议已变化 (1052)"
	case 1061:
		err.HTTPStatus = 403
		err.Message = "Gemini Web 当前账号不支持该功能或模型 (1061)"
	case 1068:
		err.HTTPStatus = 429
		err.Message = "Gemini Web 动态视图用量已达上限 (1068)"
	case 1095:
		err.HTTPStatus = 429
		err.Message = "Gemini Web 暂时限制了该账号的请求频率 (1095)"
	case 1060:
		err.HTTPStatus = 403
		err.Message = "Google 暂时限制了当前出口 IP (1060)"
	case 1100:
		err.HTTPStatus = 400
		err.Retryable = false
		err.Message = "Gemini Web 无法读取请求中的附件，例如附件为 0 字节 (1100)"
	case 1152, 1185:
		err.Message = fmt.Sprintf("Gemini Web 本轮回答在官网侧失败 (%d)", code)
	default:
		err.Message = fmt.Sprintf("Gemini Web 返回错误码 %d", code)
	}
	return err
}

func (d *FrameDecoder) reset() {
	d.texts = make(map[int]string)
	d.emittedText = make(map[int]string)
	d.thoughts = make(map[int]string)
	d.codes = make(map[codeEventKey]codeSnapshot)
	d.citations = make(map[int][]Citation)
	d.markerCitations = make(map[int][]Citation)
	d.imageProgress = PhaseUnknown
	d.media = make(map[string]struct{})
	d.lastSession = ConversationSnapshot{}
	d.lost = ConversationSnapshot{}
	d.metadata = EventMetadataData{}
	d.sawComplete = false
	d.sawError = false
	d.sawEnd = false
	d.background = false
	d.videoBackground = false
}

// conversationLostError 返回续接的网页会话已失效的 409 错误
func conversationLostError(message string) *ProtocolError {
	return &ProtocolError{HTTPStatus: 409, Message: message, Cause: ErrConversationLost}
}

func (d *FrameDecoder) decodePayload(payload []any, state *ConversationState, emit func(Event) error) error {
	session := d.sessionFromPayload(payload, state.Snapshot())
	if d.continuedCID != "" && session.CID != d.continuedCID {
		d.lost = session
		return conversationLostError(fmt.Sprintf("续接的网页会话 %s 已在 Gemini Web 中失效，上游在新会话 %s 中作答", d.continuedCID, session.CID))
	}
	if session != d.lastSession {
		state.Update(session)
		d.lastSession = state.Snapshot()
		if err := emit(Event{Kind: EventSession, Session: d.lastSession}); err != nil {
			return err
		}
	}
	if err := d.decodeMetadata(payload, emit); err != nil {
		return err
	}
	if err := d.decodeImageProgress(payload, emit); err != nil {
		return err
	}
	if err := d.decodeCustomMCPProgress(payload, emit); err != nil {
		return err
	}

	container, ok := arrayAt(payload, 4)
	if !ok {
		return nil
	}
	candidateIndex := 0
	for _, rawCandidate := range container {
		candidate, ok := rawCandidate.([]any)
		if !ok || !isCandidate(candidate) {
			continue
		}
		if cardErr := parseCustomMCPConfirmCard(candidate); cardErr != nil {
			d.sawError = true
			return emit(Event{Kind: EventError, Err: cardErr, FinishReason: FinishError})
		}
		rcid, _ := stringAt(candidate, 0)
		if rcid != "" && rcid != state.Snapshot().RCID {
			state.Update(ConversationSnapshot{RCID: rcid})
			d.lastSession = state.Snapshot()
			if err := emit(Event{Kind: EventSession, Candidate: candidateIndex, Session: d.lastSession}); err != nil {
				return err
			}
		}

		thought, _ := stringAt(candidate, 37, 0, 0)
		thought = dedupeThoughtSnapshot(normalizeSnapshot(thought))
		if event, changed := diffSnapshot(EventThought, candidateIndex, d.thoughts[candidateIndex], thought); changed {
			d.thoughts[candidateIndex] = thought
			if err := emit(event); err != nil {
				return err
			}
		}
		if err := d.decodeContent(candidate, candidateIndex, emit); err != nil {
			return err
		}
		phaseValue, _ := intAt(candidate, 8, 0)
		phase := Phase(phaseValue)
		if plan, ok := richContentField(candidate, 55); ok {
			d.researchConfirm, _ = stringAt(plan, 3, 0)
		}
		if _, ok := richContentField(candidate, 57); ok && phase != PhaseComplete {
			d.background = true
		}
		if phase == PhaseComplete {
			if err := d.flushText(candidateIndex, emit); err != nil {
				return err
			}
			d.sawComplete = d.sawComplete || candidateIndex == 0
		}
		if err := d.decodeCitations(candidate, candidateIndex, emit); err != nil {
			return err
		}
		if err := d.decodeMedia(candidate, candidateIndex, state.Snapshot(), emit); err != nil {
			return err
		}
		candidateIndex++
	}
	return nil
}

func (d *FrameDecoder) decodeImageProgress(payload []any, emit func(Event) error) error {
	value, _ := jspbField(payload, 6)
	raw, ok := value.([]any)
	if !ok {
		return nil
	}
	tool, _ := stringAt(raw, 1, 0)
	category, _ := intAt(raw, 1, 3, 1, 7, 0)
	status, _ := intAt(raw, 1, 2)
	if tool == "video_generation" {
		d.background = true
		d.videoBackground = true
	}
	if task, ok := intAt(raw, 12, 4, 0); ok {
		d.background = task == 4
	}
	if tool != "data_analysis_tool" || category != 20 && category != 23 {
		return nil
	}
	phase := PhaseUnknown
	switch status {
	case 1:
		phase = PhaseGenerating
	case 4:
		phase = PhaseToolComplete
	}
	if phase == PhaseUnknown || phase == d.imageProgress {
		return nil
	}
	d.imageProgress = phase
	return emit(Event{Kind: EventImageProgress, Phase: phase})
}

// decodeCustomMCPProgress 从 f7.f13（Remy 任务帧）与 f25.f1 提取官网自定义应用调用的本机工具名
func (d *FrameDecoder) decodeCustomMCPProgress(payload []any, emit func(Event) error) error {
	if meta, ok := jspbField(payload, 24); ok {
		if entry, ok := arrayAt(meta, 0); ok {
			extID, _ := stringAt(entry, 0)
			toolName, _ := stringAt(entry, 1)
			if strings.HasPrefix(extID, customMCPExtensionPrefix) && toolName != "" {
				if err := emit(Event{Kind: EventMCPTool, Delta: toolName}); err != nil {
					return err
				}
			}
		}
	}
	if prog, ok := jspbField(payload, 6); ok {
		if remy, ok := arrayAt(prog, 12); ok {
			if call, ok := arrayAt(remy, 0); ok {
				if toolName, ok := stringAt(call, 7, 0, 1); ok && toolName != "" {
					if err := emit(Event{Kind: EventMCPTool, Delta: toolName}); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// parseCustomMCPConfirmCard 检测官网在 candidate[12][34] 下发的自定义 MCP 操作确认卡（154），避免把占位链接当成正常回复返回
func parseCustomMCPConfirmCard(candidate []any) *ProtocolError {
	cards, ok := richContentField(candidate, 34)
	if !ok {
		return nil
	}
	rows, ok := cards.([]any)
	if !ok {
		return nil
	}
	for _, raw := range rows {
		pair, ok := raw.([]any)
		if !ok || len(pair) < 2 {
			continue
		}
		bundle, ok := pair[1].(map[string]any)
		if !ok {
			continue
		}
		card, ok := bundle["154"].([]any)
		if !ok {
			continue
		}
		appName, _ := stringAt(card, 1)
		prompt, _ := stringAt(card, 2)
		msg := "Gemini 官网要求在网页端确认该本机工具操作"
		if appName != "" || prompt != "" {
			msg = fmt.Sprintf("Gemini 官网要求确认自定义应用操作（%s）：%s", appName, prompt)
		}
		return &ProtocolError{HTTPStatus: 409, Message: msg}
	}
	return nil
}

func (d *FrameDecoder) sessionFromPayload(payload []any, current ConversationSnapshot) ConversationSnapshot {
	values, ok := arrayAt(payload, 1)
	if !ok {
		return current
	}
	if cid, ok := stringAt(values, 0); ok && cid != "" {
		current.CID = cid
	}
	if rid, ok := stringAt(values, 1); ok && rid != "" {
		current.RID = rid
	}
	if token, ok := jspbString(payload, 25); ok && token != "" && token != channelCommitted {
		current.Token = token
	}
	return current
}

func (d *FrameDecoder) decodeMetadata(payload []any, emit func(Event) error) error {
	next := d.metadata
	if title, ok := jspbField(payload, 10); ok {
		next.Title, _ = stringAt(title, 0)
	}
	if token, ok := jspbField(payload, 20); ok {
		next.ControlToken, _ = stringAt(token, 0)
	}
	if modelHash, ok := jspbString(payload, 39); ok {
		next.ModelHash = modelHash
	}
	if modelName, ok := jspbString(payload, 42); ok {
		next.ModelName = modelName
	}
	if notice, ok := jspbField(payload, 52); ok {
		title, _ := stringAt(notice, 0, 0)
		detail, _ := stringAt(notice, 1, 0)
		next.LimitNotice = strings.TrimSpace(title + " " + detail)
	}
	if flag, ok := jspbField(payload, 31); ok {
		next.FailureReply = flag == true || flag == float64(1)
	}
	if next == d.metadata {
		return nil
	}
	d.metadata = next
	copy := next
	return emit(Event{Kind: EventMetadata, Metadata: &copy})
}

func (d *FrameDecoder) decodeContent(candidate []any, candidateIndex int, emit func(Event) error) error {
	raw, _ := stringAt(candidate, 1, 0)
	text, codes, citations := visibleContent(candidate, raw)
	if documentChipPattern.MatchString(text) {
		return retryableProtocolError("官网的回答已完成，但缺少其中的文档内容（Deep Research 报告或 Canvas 文档）", nil)
	}
	d.markerCitations[candidateIndex] = citations
	seen := make(map[codeEventKey]struct{}, len(codes))
	for _, code := range codes {
		key := codeEventKey{Candidate: candidateIndex, Index: code.Index, Type: code.Type}
		seen[key] = struct{}{}
		previous := d.codes[key]
		event, changed := diffSnapshot(EventCode, candidateIndex, previous.Content, code.Content)
		if !changed && previous.Language == code.Language && previous.Offset == code.Offset && previous.Complete == code.Complete {
			continue
		}
		if !changed {
			event = Event{
				Kind: EventCode, Candidate: candidateIndex, Operation: SnapshotReplace,
				Snapshot: code.Content, PrefixLength: utf8.RuneCountInString(code.Content),
			}
		}
		d.codes[key] = code
		data := CodeExecutionEvent{Index: code.Index, Type: code.Type, Language: code.Language, Offset: code.Offset, Complete: code.Complete}
		event.Code = &data
		if err := emit(event); err != nil {
			return err
		}
	}
	for key, previous := range d.codes {
		if key.Candidate != candidateIndex {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		delete(d.codes, key)
		data := CodeExecutionEvent{Index: key.Index, Type: key.Type, Language: previous.Language, Offset: previous.Offset, Complete: true}
		if err := emit(Event{Kind: EventCode, Candidate: candidateIndex, Operation: SnapshotTruncate, PrefixLength: 0, Code: &data}); err != nil {
			return err
		}
	}
	d.texts[candidateIndex] = text
	text = text[:pendingTailStart(text)]
	if event, changed := diffSnapshot(EventText, candidateIndex, d.emittedText[candidateIndex], text); changed {
		d.emittedText[candidateIndex] = text
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

// transcriptEnd 是提示词转录的轮次结束标记，模型有时在回答末尾仿写
const transcriptEnd = "<|im_end|>"

// trimTranscriptEnd 去掉回答末尾的轮次结束标记及其尚未写完的开头
func trimTranscriptEnd(text string) string {
	for size := len(transcriptEnd); size > 1; size-- {
		if strings.HasSuffix(text, transcriptEnd[:size]) {
			return text[:len(text)-size]
		}
	}
	return text
}

// visibleContent 把候选正文原文 raw 转为输出的正文与代码块，返回正文、代码块与引用标记指向的网页来源，代码块偏移为它在正文中的 rune 位置
func visibleContent(candidate []any, raw string) (string, []codeSnapshot, []Citation) {
	raw = stripFollowUps(stripProhibitToolCalling(expandImageResults(candidate, renderWidgets(candidate, stripContentCards(candidate, raw)))))
	tables := citationTables(candidate)
	prepared := stripOfficialMarkers(markCitations(restoreAutolinks(unwrapSearchLinks(expandDocuments(candidate, stripChameleon(raw)))), tables))
	text, codes := parseStructuredContent(prepared)
	text = trimTranscriptEnd(text)
	for index, code := range codes {
		prefix, _ := takeCitations(string([]rune(text)[:code.Offset]), tables)
		codes[index].Offset = utf8.RuneCountInString(prefix)
	}
	text, citations := takeCitations(text, tables)
	return text, codes, citations
}

func (d *FrameDecoder) flushText(candidateIndex int, emit func(Event) error) error {
	text := d.texts[candidateIndex]
	text = text[:unclosedProhibitStart(text)]
	event, changed := diffSnapshot(EventText, candidateIndex, d.emittedText[candidateIndex], text)
	if !changed {
		return nil
	}
	d.emittedText[candidateIndex] = text
	return emit(event)
}

func (d *FrameDecoder) decodeCitations(candidate []any, candidateIndex int, emit func(Event) error) error {
	raw, _ := valueAt(candidate, 2, 1)
	next := parseCitations(raw)
	for _, citation := range d.markerCitations[candidateIndex] {
		citation.ID = len(next) + 1
		next = append(next, citation)
	}
	if reflect.DeepEqual(next, d.citations[candidateIndex]) {
		return nil
	}
	d.citations[candidateIndex] = append([]Citation(nil), next...)
	return emit(Event{Kind: EventCitations, Candidate: candidateIndex, Citations: next})
}

func (d *FrameDecoder) decodeMedia(candidate []any, candidateIndex int, session ConversationSnapshot, emit func(Event) error) error {
	rcid, _ := stringAt(candidate, 0)
	if raw, ok := richContentField(candidate, 7); ok {
		if itemsValue, ok := valueAt(raw, 0); ok {
			if items, ok := itemsValue.([]any); ok {
				for index, item := range items {
					mediaURL, _ := stringAt(item, 0, 3, 3)
					if isGeneratedImagePlaceholder(mediaURL) {
						continue
					}
					fileName, _ := stringAt(item, 0, 3, 2)
					mimeType, _ := stringAt(item, 0, 3, 11)
					generator, _ := stringAt(item, 3, 18)
					placeholder, _ := stringAt(item, 1, 0)
					width, _ := intAt(item, 0, 3, 15, 0)
					height, _ := intAt(item, 0, 3, 15, 1)
					sizeBytes, _ := intAt(item, 0, 3, 15, 2)
					entry, _ := item.([]any)
					if err := d.emitMedia(candidateIndex, &Media{
						Type: MediaGeneratedImage, URL: mediaURL, Title: fmt.Sprintf("[Generated Image %d]", index+1),
						FileName: fileName, MIMEType: mimeType, Generator: generator, Placeholder: placeholder,
						Width: width, Height: height, SizeBytes: sizeBytes, Offset: mediaPlaceholderOffset(candidate, placeholder),
						download: &imageDownload{entry: entry, cid: session.CID, rid: session.RID, rcid: rcid, index: index},
					}, emit); err != nil {
						return err
					}
				}
			}
		}
	}
	if raw, ok := richContentField(candidate, 59); ok {
		if err := videoQuotaErrorFromRichContent(raw); err != nil {
			return err
		}
		file, _ := valueAt(raw, 0, 0, 0, 0)
		placeholder, _ := stringAt(candidate, 1, 0)
		placeholder = generatedVideoPattern.FindString(placeholder)
		if err := d.emitGeneratedFile(candidate, candidateIndex, MediaGeneratedVideo, file, placeholder, emit); err != nil {
			return err
		}
		if err := d.decodeAnimatedImages(candidate, candidateIndex, raw, emit); err != nil {
			return err
		}
	}
	if raw, ok := richContentField(candidate, 86); ok {
		audio, _ := valueAt(raw, 0, 1)
		placeholder, _ := stringAt(raw, 6, 0)
		if err := d.emitGeneratedFile(candidate, candidateIndex, MediaGeneratedAudio, audio, placeholder, emit); err != nil {
			return err
		}
		video, _ := valueAt(raw, 1, 1)
		if err := d.emitGeneratedFile(candidate, candidateIndex, MediaGeneratedVideo, video, "", emit); err != nil {
			return err
		}
	}
	return nil
}

// emitGeneratedFile 发布视频与音乐条目中的成品文件，下载地址为条目链接列表的第 2 项，视频的第 1 项为缩略图
func (d *FrameDecoder) emitGeneratedFile(candidate []any, candidateIndex int, mediaType MediaType, file any, placeholder string, emit func(Event) error) error {
	mediaURL, _ := stringAt(file, 7, 1)
	fileName, _ := stringAt(file, 2)
	mimeType, _ := stringAt(file, 11)
	width, _ := intAt(file, 17, 1)
	height, _ := intAt(file, 17, 2)
	media := &Media{
		Type: mediaType, URL: mediaURL, Title: fileName, FileName: fileName, MIMEType: mimeType,
		Placeholder: placeholder, Width: width, Height: height, Offset: mediaPlaceholderOffset(candidate, placeholder),
	}
	if mediaType == MediaGeneratedVideo {
		media.Thumbnail, _ = stringAt(file, 7, 0)
	}
	return d.emitMedia(candidateIndex, media, emit)
}

func (d *FrameDecoder) emitMedia(candidateIndex int, media *Media, emit func(Event) error) error {
	if media.URL == "" {
		return nil
	}
	key := string(media.Type) + "\x00" + media.URL
	if _, exists := d.media[key]; exists {
		return nil
	}
	d.media[key] = struct{}{}
	return emit(Event{Kind: EventMedia, Candidate: candidateIndex, Media: media})
}

func isGeneratedImagePlaceholder(value string) bool {
	imageURL, err := url.Parse(value)
	return err == nil && imageURL.Hostname() == "googleusercontent.com" && strings.HasPrefix(imageURL.Path, "/image_generation_content/")
}

var (
	structuredCodePattern = regexp.MustCompile("(?m)^```([^?`\\r\\n]*)\\?(code_reference|code_stdout|code_stderr)&code_event_index=(\\d+)\\r?\\n")
	// generatedImageTagPattern 匹配正文中标出生成图片位置的图片标记，第 1 组为占位地址去掉 http://googleusercontent.com/ 的部分
	generatedImageTagPattern = regexp.MustCompile(`<Image alt="[^"]*" src="(image_generation_content/\d+)"/>`)
	artifactPattern          = regexp.MustCompile("(?m)^(?:https?://googleusercontent\\.com/(?:image_generation_content|generated_video_content|generated_music_content|generated_animated_image)/\\S+|" + generatedImageTagPattern.String() + ")\\s*")
	generatedVideoPattern    = regexp.MustCompile(`https?://googleusercontent\.com/generated_video_content/\S+`)
)

// fullSizeImageAssetURL 给生成图/GIF 的 lh3 地址补上 =s0，避免 prepareGeneratedMediaURL 追加 =s1024-rj 把动图压成静态 JPEG
func fullSizeImageAssetURL(mediaURL, mimeType string) string {
	if !strings.HasPrefix(strings.ToLower(mimeType), "image/") || !strings.Contains(mediaURL, "lh3.googleusercontent.com/") {
		return mediaURL
	}
	slash := strings.LastIndexByte(mediaURL, '/')
	if slash >= 0 && !strings.Contains(mediaURL[slash+1:], "=") {
		return mediaURL + "=s0"
	}
	return mediaURL
}

// decodeAnimatedImages 提取视频模型（models/omni_1p5_gif）在富内容第 60 项 [0][0][9] 下输出的循环 GIF 动图
func (d *FrameDecoder) decodeAnimatedImages(candidate []any, candidateIndex int, raw any, emit func(Event) error) error {
	itemsValue, ok := valueAt(raw, 0, 0, 9)
	if !ok {
		return nil
	}
	items, ok := itemsValue.([]any)
	if !ok {
		return nil
	}
	generator, _ := stringAt(raw, 0, 0, 1, 2, 2)
	placeholder, _ := stringAt(raw, 0, 0, 2, 0)
	for _, entry := range items {
		mediaURL, _ := stringAt(entry, 3)
		mimeType, _ := stringAt(entry, 11)
		if !strings.Contains(mediaURL, "lh3.googleusercontent.com/gg/") || !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
			continue
		}
		fileName, _ := stringAt(entry, 2)
		if fileName == "" {
			fileName = "animated_image.gif"
		}
		width, _ := intAt(entry, 15, 0)
		height, _ := intAt(entry, 15, 1)
		sizeBytes, _ := intAt(entry, 15, 2)
		if err := d.emitMedia(candidateIndex, &Media{
			Type:        MediaGeneratedImage,
			URL:         fullSizeImageAssetURL(mediaURL, mimeType),
			Title:       fileName,
			FileName:    fileName,
			MIMEType:    mimeType,
			Generator:   generator,
			Placeholder: placeholder,
			Width:       width,
			Height:      height,
			SizeBytes:   sizeBytes,
			Offset:      mediaPlaceholderOffset(candidate, placeholder),
		}, emit); err != nil {
			return err
		}
	}
	return nil
}

func parseStructuredContent(raw string) (string, []codeSnapshot) {
	if !strings.Contains(raw, "&code_event_index=") {
		return normalizeSnapshot(stripArtifacts(raw)), nil
	}
	var text strings.Builder
	codes := make([]codeSnapshot, 0)
	cursor := 0
	for cursor < len(raw) {
		match := structuredCodePattern.FindStringSubmatchIndex(raw[cursor:])
		if match == nil {
			text.WriteString(raw[cursor:])
			break
		}
		start := cursor + match[0]
		bodyStart := cursor + match[1]
		text.WriteString(raw[cursor:start])
		language := raw[cursor+match[2] : cursor+match[3]]
		typeName := raw[cursor+match[4] : cursor+match[5]]
		indexValue := raw[cursor+match[6] : cursor+match[7]]
		index, _ := strconv.Atoi(indexValue)
		remainder := raw[bodyStart:]
		closing := strings.Index(remainder, "\n```")
		content := remainder
		complete := false
		if closing >= 0 {
			content = strings.TrimSuffix(remainder[:closing], "\r")
			cursor = bodyStart + closing + len("\n```")
			if cursor < len(raw) && raw[cursor] == '\r' {
				cursor++
			}
			if cursor < len(raw) && raw[cursor] == '\n' {
				cursor++
			}
			complete = true
		} else {
			cursor = len(raw)
		}
		visiblePrefix := normalizeSnapshot(stripArtifacts(text.String()))
		codes = append(codes, codeSnapshot{
			Index: index, Type: CodeEventType(typeName), Language: language,
			Content: content, Offset: utf8.RuneCountInString(visiblePrefix), Complete: complete,
		})
	}
	return normalizeSnapshot(stripArtifacts(text.String())), codes
}

// stripArtifacts 去掉正文中的生成内容占位行与生成图片标记
func stripArtifacts(text string) string {
	if !strings.Contains(text, "googleusercontent.com/") && !strings.Contains(text, "<Image alt=") {
		return text
	}
	return artifactPattern.ReplaceAllString(text, "")
}

func parseCitations(raw any) []Citation {
	groups, ok := raw.([]any)
	if !ok {
		return nil
	}
	result := make([]Citation, 0)
	for _, group := range groups {
		entriesValue, _ := valueAt(group, 2)
		entries, _ := entriesValue.([]any)
		sourceID, _ := stringAt(group, 3)
		claim, _ := stringAt(group, 0, 0)
		start, _ := intAt(group, 0, 3, 0, 0)
		end, _ := intAt(group, 0, 3, 0, 1)
		for _, entry := range entries {
			citationURL, _ := stringAt(entry, 0)
			if citationURL == "" {
				continue
			}
			title, _ := stringAt(entry, 1)
			favicon, _ := stringAt(entry, 2)
			snippet, _ := stringAt(entry, 3)
			publisher, _ := stringAt(entry, 6)
			result = append(result, Citation{
				ID: len(result) + 1, SourceID: sourceID, Claim: claim, Title: title,
				URL: citationURL, Favicon: favicon, Snippet: snippet, Publisher: publisher, Start: start, End: end,
			})
		}
	}
	return result
}

func richContentField(candidate []any, index int) (any, bool) {
	rich, ok := valueAt(candidate, 12)
	if !ok {
		return nil, false
	}
	return jspbField(rich, index)
}

func jspbField(container any, index int) (any, bool) {
	values, ok := container.([]any)
	if !ok || len(values) == 0 {
		return nil, false
	}
	if index >= 0 && index < len(values) && hasJSPBValue(values[index]) {
		if _, sparse := values[index].(map[string]any); !sparse {
			return values[index], true
		}
	}
	bundle, ok := values[len(values)-1].(map[string]any)
	if !ok {
		return nil, false
	}
	value, ok := bundle[strconv.Itoa(index+1)]
	return value, ok && hasJSPBValue(value)
}

func jspbString(container []any, index int) (string, bool) {
	value, ok := jspbField(container, index)
	if !ok {
		return "", false
	}
	result, ok := value.(string)
	return result, ok
}

func hasJSPBValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return true
	}
}

// stripContentCards 去掉正文中富内容第 28 项列出数据的卡片占位链接及其后的换行，官网在该位置显示天气等卡片
func stripContentCards(candidate []any, raw string) string {
	cards, _ := richContentField(candidate, 27)
	first, _ := valueAt(cards, 0)
	list, _ := first.([]any)
	var pairs []string
	for _, card := range list {
		if placeholder, _ := stringAt(card, 0, 0); placeholder != "" {
			pairs = append(pairs, placeholder+"\n", "", placeholder, "")
		}
	}
	if len(pairs) == 0 {
		return raw
	}
	return strings.NewReplacer(pairs...).Replace(raw)
}

// imageTagPattern 匹配正文中网页图片检索结果的图片标记
var imageTagPattern = regexp.MustCompile(`<Image\s[^>]*/>`)

// imageAttributePattern 匹配图片标记中的一个属性
var imageAttributePattern = regexp.MustCompile(`(\w+)="([^"]*)"`)

// expandImageResults 把正文中的图片轮播标记换成富内容第 2 项列出的网页图片，每张图片写为链接到来源页的 Markdown 图片
func expandImageResults(candidate []any, raw string) string {
	list, _ := richContentField(candidate, 1)
	items, _ := list.([]any)
	images := make(map[string][2]string)
	for _, item := range items {
		tag, _ := stringAt(item, 7, 0)
		image, _ := stringAt(item, 0, 0, 0)
		page, _ := stringAt(item, 1, 0, 0)
		if id, ok := strings.CutPrefix(tag, "http://googleusercontent.com/"); ok && image != "" {
			images[id] = [2]string{image, page}
		}
	}
	if len(images) == 0 {
		return raw
	}
	raw = strings.NewReplacer("<Carousel>\n", "", "</Carousel>\n", "", "<Carousel>", "", "</Carousel>", "").Replace(raw)
	return imageTagPattern.ReplaceAllStringFunc(raw, func(tag string) string {
		attributes := make(map[string]string)
		for _, match := range imageAttributePattern.FindAllStringSubmatch(tag, -1) {
			attributes[match[1]] = match[2]
		}
		image, ok := images[attributes["src"]]
		if !ok {
			return ""
		}
		caption := attributes["caption"]
		if caption == "" {
			caption = attributes["alt"]
		}
		return fmt.Sprintf("[![%s](%s)](%s)", caption, image[0], image[1])
	})
}

// followUpPattern 匹配官网渲染为追问按钮的 FollowUp、Elicitation 标记与 ElicitationsGroup 标记组
var followUpPattern = regexp.MustCompile(`(?s)<(?:FollowUp|Elicitation)\s[^>]*/>\n?|<ElicitationsGroup[\s>].*?</ElicitationsGroup>\n?`)

// prohibitToolOpenPattern 匹配上游注入的禁止调用工具开标签
var prohibitToolOpenPattern = regexp.MustCompile(`(?i)<prohibit_tool_calling>`)

// prohibitToolClosePattern 匹配上游注入的禁止调用工具闭合标签
var prohibitToolClosePattern = regexp.MustCompile(`(?i)</prohibit_tool_calling>`)

// prohibitToolOpenTag 是上游注入的禁止调用工具开标签
const prohibitToolOpenTag = "<prohibit_tool_calling>"

// inRanges 判断字节偏移 pos 是否落在有序区间列表 spans 的某个区间内
func inRanges(spans [][2]int, pos int) bool {
	for _, span := range spans {
		if pos >= span[0] && pos < span[1] {
			return true
		}
	}
	return false
}

// stripProhibitToolCalling 去掉代码以外成对的 <prohibit_tool_calling> 块与孤立闭合标签，偏移均基于原文
func stripProhibitToolCalling(raw string) string {
	if !prohibitToolOpenPattern.MatchString(raw) && !prohibitToolClosePattern.MatchString(raw) {
		return raw
	}
	spans := proseRanges(raw)
	opens := prohibitToolOpenPattern.FindAllStringIndex(raw, -1)
	closes := prohibitToolClosePattern.FindAllStringIndex(raw, -1)
	var result strings.Builder
	cursor := 0
	oi, ci := 0, 0
	for oi < len(opens) || ci < len(closes) {
		for oi < len(opens) && (!inRanges(spans, opens[oi][0]) || opens[oi][0] < cursor) {
			oi++
		}
		for ci < len(closes) && (!inRanges(spans, closes[ci][0]) || closes[ci][0] < cursor) {
			ci++
		}
		if oi < len(opens) && (ci >= len(closes) || opens[oi][0] < closes[ci][0]) {
			openStart, openEnd := opens[oi][0], opens[oi][1]
			oi++
			for ci < len(closes) && (!inRanges(spans, closes[ci][0]) || closes[ci][0] < openEnd) {
				ci++
			}
			if ci < len(closes) {
				result.WriteString(raw[cursor:openStart])
				cursor = closes[ci][1]
				ci++
				continue
			}
			break
		}
		if ci < len(closes) {
			result.WriteString(raw[cursor:closes[ci][0]])
			cursor = closes[ci][1]
			ci++
		}
	}
	if cursor == 0 {
		return raw
	}
	result.WriteString(raw[cursor:])
	return result.String()
}

// unclosedProhibitStart 返回代码以外首个尚未闭合的完整 <prohibit_tool_calling> 开标签起点，没有时返回正文长度
func unclosedProhibitStart(text string) int {
	if !prohibitToolOpenPattern.MatchString(text) {
		return len(text)
	}
	spans := proseRanges(text)
	for _, loc := range prohibitToolOpenPattern.FindAllStringIndex(text, -1) {
		if inRanges(spans, loc[0]) {
			return loc[0]
		}
	}
	return len(text)
}

// pendingProhibitStart 返回代码以外正文末尾尚未闭合的 <prohibit_tool_calling> 块或开标签前缀的起点，没有时返回正文长度
func pendingProhibitStart(text string) int {
	pos := unclosedProhibitStart(text)
	spans := proseRanges(text)
	for _, span := range spans {
		if span[1] != len(text) {
			continue
		}
		prose := text[span[0]:]
		if start := strings.LastIndexByte(prose, '<'); start >= 0 {
			tail := prose[start:]
			if len(tail) < len(prohibitToolOpenTag) && strings.EqualFold(tail, prohibitToolOpenTag[:len(tail)]) && span[0]+start < pos {
				pos = span[0] + start
			}
		}
	}
	return pos
}

// followUpStartPattern 匹配追问标记的开头
var followUpStartPattern = regexp.MustCompile(`<(?:FollowUp|Elicitation)\s|<ElicitationsGroup[\s>]`)

// followUpTags 是追问标记的开头，正文末尾是其前缀的片段可能是标记的开始
var followUpTags = []string{"<FollowUp ", "<Elicitation ", "<ElicitationsGroup "}

// stripFollowUps 去掉代码以外官网渲染为追问按钮的标记，尚未写完的标记从开头起截去，正文末尾可能是标记开始的片段一并去掉
func stripFollowUps(raw string) string {
	if !strings.Contains(raw, "<FollowUp") && !strings.Contains(raw, "<Elicitation") {
		last := strings.LastIndexByte(raw, '<')
		if last < 0 || !slices.ContainsFunc(followUpTags, func(tag string) bool { return strings.HasPrefix(tag, raw[last:]) }) {
			return raw
		}
	}
	raw = outsideCode(raw, func(prose string) string { return followUpPattern.ReplaceAllString(prose, "") })
	for _, span := range proseRanges(raw) {
		prose := raw[span[0]:span[1]]
		if location := followUpStartPattern.FindStringIndex(prose); location != nil {
			return raw[:span[0]+location[0]]
		}
		if start := strings.LastIndexByte(prose, '<'); start >= 0 && span[1] == len(raw) {
			for _, tag := range followUpTags {
				if strings.HasPrefix(tag, prose[start:]) {
					return raw[:span[0]+start]
				}
			}
		}
	}
	return raw
}

// documentChipPattern 匹配正文中 Canvas 文档的占位链接
var documentChipPattern = regexp.MustCompile(`http://googleusercontent\.com/immersive_entry_chip/\d+`)

// researchPlanPattern 匹配正文中 Deep Research 计划卡片的占位链接
var researchPlanPattern = regexp.MustCompile(`http://googleusercontent\.com/deep_research_confirmation_content/\d+`)

// chameleonMarker 是正文开头官网页面不显示的 Bento 卡片代码块的起始行
const chameleonMarker = "```json?chameleon"

// stripChameleon 去掉正文开头的 chameleon 卡片代码块；正文仍可能是该代码块的开头或代码块尚未结束时返回空正文
func stripChameleon(raw string) string {
	if strings.HasPrefix(chameleonMarker, raw) {
		return ""
	}
	if !strings.HasPrefix(raw, chameleonMarker) {
		return raw
	}
	end := strings.Index(raw[len(chameleonMarker):], "\n```")
	if end < 0 {
		return ""
	}
	return strings.TrimLeft(raw[len(chameleonMarker)+end+len("\n```"):], " \r\n")
}

// citationMarkerBase 是正文中引用标记占位符的起始码位，位于补充私用区
const citationMarkerBase = 0xF0000

// citationTable 是正文中的一个引用标记与它指向的网页来源
type citationTable struct {
	marker  string
	sources []Citation
}

// citationTables 返回富内容与 Deep Research 文档第 44 项列出的引用标记，官网把它们渲染为来源标签；指向上传文件的来源没有网页地址，只去掉标记
func citationTables(candidate []any) []citationTable {
	var fields []any
	if field, ok := richContentField(candidate, 43); ok {
		fields = append(fields, field)
	}
	documents, _ := arrayAt(candidate, 30)
	for _, document := range documents {
		if rich, ok := valueAt(document, 5); ok {
			if field, ok := jspbField(rich, 43); ok {
				fields = append(fields, field)
			}
		}
	}
	var tables []citationTable
	for _, field := range fields {
		entries, _ := field.([]any)
		for _, entry := range entries {
			marker, _ := stringAt(entry, 0, 0)
			if marker == "" {
				continue
			}
			table := citationTable{marker: marker}
			sourcesValue, _ := valueAt(entry, 1)
			sources, _ := sourcesValue.([]any)
			for _, source := range sources {
				citationURL, _ := stringAt(source, 3, 0, 1)
				if citationURL == "" {
					continue
				}
				favicon, _ := stringAt(source, 3, 0, 0)
				title, _ := stringAt(source, 3, 0, 2)
				table.sources = append(table.sources, Citation{Title: title, URL: citationURL, Favicon: favicon})
			}
			tables = append(tables, table)
		}
	}
	return tables
}

// markCitations 把 tables 列出的引用标记换成占位符，占位符码位减去 citationMarkerBase 为标记在 tables 中的下标
func markCitations(raw string, tables []citationTable) string {
	if len(tables) == 0 {
		return raw
	}
	pairs := make([]string, 0, len(tables)*2)
	for index, table := range tables {
		pairs = append(pairs, table.marker, string(rune(citationMarkerBase+index)))
	}
	return strings.NewReplacer(pairs...).Replace(raw)
}

// takeCitations 去掉 text 中的引用占位符，返回正文与各标记的网页来源；引用范围从标记所在段落开头或上一个标记之后的首个文字到标记位置
func takeCitations(text string, tables []citationTable) (string, []Citation) {
	if len(tables) == 0 {
		return text, nil
	}
	runes := make([]rune, 0, len(text))
	var citations []Citation
	start := 0
	for _, value := range text {
		index := int(value) - citationMarkerBase
		if index < 0 || index >= len(tables) {
			runes = append(runes, value)
			if value == '\n' {
				start = len(runes)
			}
			continue
		}
		for start < len(runes) && (unicode.IsSpace(runes[start]) || unicode.IsPunct(runes[start])) {
			start++
		}
		for _, source := range tables[index].sources {
			source.Start, source.End = start, len(runes)
			citations = append(citations, source)
		}
		start = len(runes)
	}
	return string(runes), citations
}

// expandDocuments 把 Deep Research 计划占位链接换成计划标题与步骤；回答完成后把文档占位链接换成 candidate[30] 的文档内容，没有文档内容的占位链接保留原样，完成前正文截止到第一个文档占位链接
func expandDocuments(candidate []any, raw string) string {
	if plan, ok := richContentField(candidate, 55); ok {
		raw = researchPlanPattern.ReplaceAllStringFunc(raw, func(string) string {
			title, _ := stringAt(plan, 0)
			lines := []string{title}
			steps, _ := valueAt(plan, 1)
			stepValues, _ := steps.([]any)
			for _, step := range stepValues {
				label, _ := stringAt(step, 1)
				detail, _ := stringAt(step, 2)
				lines = append(lines, strings.TrimSpace(label+"\n"+detail))
			}
			return strings.Join(lines, "\n\n")
		})
	}
	chips := documentChipPattern.FindAllStringIndex(raw, -1)
	if len(chips) == 0 {
		return raw
	}
	if phase, _ := intAt(candidate, 8, 0); Phase(phase) != PhaseComplete {
		return raw[:chips[0][0]]
	}
	documentIDs := make(map[string]string)
	if links, ok := richContentField(candidate, 56); ok {
		entries, _ := links.([]any)
		for _, entry := range entries {
			chip, _ := stringAt(entry, 0, 0)
			documentID, _ := stringAt(entry, 1)
			documentIDs[chip] = documentID
		}
	}
	contents := make(map[string]string)
	documents, _ := arrayAt(candidate, 30)
	for _, document := range documents {
		documentID, _ := stringAt(document, 0)
		content, _ := stringAt(document, 4)
		contents[documentID] = content
	}
	return documentChipPattern.ReplaceAllStringFunc(raw, func(chip string) string {
		if content := contents[documentIDs[chip]]; content != "" {
			return content
		}
		return chip
	})
}

// searchLinkPattern 匹配官网将未核验链接改写为 Google 搜索的 Markdown 链接目标部分 ](https://www.google.com/search?q=...)
var searchLinkPattern = regexp.MustCompile(`\]\((https?://(?:www\.)?google\.com/search\?((?:[^()\s]|\([^()\s]*\))+))\)`)

// localFileTargetPattern 匹配不带路径分隔符但形如本地文件名或带行号锚点的目标
var localFileTargetPattern = regexp.MustCompile(`^[^\s/]+\.[A-Za-z0-9]{1,16}(?:#[^\s]*)?(?::\d+(?:-\d+)?)?$`)

var pendingSearchLinkPrefixes = []string{
	"](https://www.google.com/search?q=",
	"](http://www.google.com/search?q=",
	"](https://google.com/search?q=",
	"](http://google.com/search?q=",
}

// unwrapSearchLinks 把围栏代码块以外官网将未核验链接改写的 ](https://www.google.com/search?q=...) 还原为原始链接或本地文件路径
func unwrapSearchLinks(text string) string {
	if !strings.Contains(text, "google.com/search?") {
		return text
	}
	return transformRanges(text, markdownRanges(text, false), func(prose string) string {
		var result strings.Builder
		cursor := 0
		for _, match := range searchLinkPattern.FindAllStringSubmatchIndex(prose, -1) {
			target, ok := unwrapSearchLinkTarget(prose[match[2]:match[3]])
			if !ok {
				continue
			}
			result.WriteString(prose[cursor:match[0]])
			result.WriteString("](")
			result.WriteString(target)
			result.WriteByte(')')
			cursor = match[1]
		}
		result.WriteString(prose[cursor:])
		return result.String()
	})
}

func unwrapSearchLinkTarget(rawURL string) (string, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "www.google.com" && host != "google.com" || parsed.Path != "/search" {
		return "", false
	}
	query := parsed.Query()
	if len(query) != 1 || !query.Has("q") {
		return "", false
	}
	target := query.Get("q")
	if target == "" || strings.ContainsAny(target, " \t\r\n") || !looksLikeLinkTarget(target) {
		return "", false
	}
	return target, true
}

func looksLikeLinkTarget(target string) bool {
	lower := strings.ToLower(target)
	for _, prefix := range []string{"https://", "http://", "mailto:", "file://", "vscode://", "vscode-insiders://", "cursor://"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") || strings.HasPrefix(target, "#") {
		return true
	}
	if strings.Contains(target, "/") || len(target) >= 3 && target[1] == ':' && (target[2] == '/' || target[2] == '\\') {
		return true
	}
	return localFileTargetPattern.MatchString(target)
}

// autolinkPattern 匹配 Markdown 链接 [文字](地址)，地址中可以有一层成对的括号
var autolinkPattern = regexp.MustCompile(`\[([^\[\]\s]+)\]\(((?:[^()\s]|\([^()\s]*\))+)\)`)

// pendingLinkPattern 匹配正文末尾尚未写完的 Markdown 链接
var pendingLinkPattern = regexp.MustCompile(`\[[^\[\]\s]*(?:\](?:\((?:[^()\s]|\([^()\s]*\)?)*)?)?$`)

// restoreAutolinks 把围栏代码块以外官网自动改写的 [http 或 https 地址](地址)、[域名路径](https://域名路径) 与 [邮箱](mailto:邮箱) 还原为原文，行内代码中的地址官网同样改写；Markdown 图片 ![文字](地址) 保持原样
func restoreAutolinks(text string) string {
	if !strings.Contains(text, "](") {
		return text
	}
	return transformRanges(text, markdownRanges(text, false), func(prose string) string {
		var result strings.Builder
		cursor := 0
		for _, match := range autolinkPattern.FindAllStringSubmatchIndex(prose, -1) {
			label, target := prose[match[2]:match[3]], prose[match[4]:match[5]]
			if match[0] > 0 && prose[match[0]-1] == '!' || !autolinked(label, target) {
				continue
			}
			result.WriteString(prose[cursor:match[0]])
			result.WriteString(label)
			cursor = match[1]
		}
		result.WriteString(prose[cursor:])
		return result.String()
	})
}

// autolinked 报告链接是否为官网对文字中地址的自动改写：文字与目标或去掉协议的目标相同，比较时 \/ 视为 /，不计末尾的 /
func autolinked(label, target string) bool {
	normal := func(value string) string { return strings.TrimSuffix(strings.ReplaceAll(value, `\/`, "/"), "/") }
	for _, scheme := range []string{"https://", "http://", "mailto:"} {
		if address, ok := strings.CutPrefix(target, scheme); ok && (normal(label) == normal(target) || normal(label) == normal(address)) {
			return true
		}
	}
	return false
}

// officialMarkerPattern 匹配官网前端不显示、且未被引用表消费的渲染标记（[cite_start]、[cite: N] 与 <StyleElicitation />）
var officialMarkerPattern = regexp.MustCompile(`\[cite_start\]|\[cite:\s*\d+(?:\s*,\s*\d+)*\]|(?:\r?\n[ \t]*)?<StyleElicitation\s*/>`)

var (
	pendingCitePattern    = regexp.MustCompile(`\[cite:\s*(?:\d+(?:\s*,\s*\d*)*)?$`)
	pendingMarkerPrefixes = []string{"[cite_start]", "[cite:", "<StyleElicitation />", "<StyleElicitation/>"}
)

// pendingMarkerOffset 返回片段末尾尚未写完的官网渲染标记起点，没有时返回 len(seg)
func pendingMarkerOffset(seg string) int {
	pos := len(seg)
	if loc := pendingCitePattern.FindStringIndex(seg); loc != nil && loc[0] < pos {
		pos = loc[0]
	}
	for _, marker := range pendingMarkerPrefixes {
		for size := min(len(seg), len(marker)-1); size >= 2; size-- {
			if strings.HasSuffix(seg, marker[:size]) {
				if idx := len(seg) - size; idx < pos {
					pos = idx
				}
				break
			}
		}
	}
	return pos
}

// stripOfficialMarkers 在代码、引用行与引号之外去掉未映射的官网渲染标记，保留代码块、引用原文与引号内的工具参数
func stripOfficialMarkers(text string) string {
	if !strings.Contains(text, "[cite") && !strings.Contains(text, "<StyleElicitation") {
		return text
	}
	return outsideCode(text, func(prose string) string {
		var result strings.Builder
		for start := 0; start < len(prose); {
			end := strings.IndexByte(prose[start:], '\n')
			next := len(prose)
			if end >= 0 {
				end += start
				next = end + 1
			} else {
				end = len(prose)
			}
			line := prose[start:end]
			if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
				result.WriteString(prose[start:next])
				start = next
				continue
			}
			cleaned := stripUnquotedMarkers(line)
			if strings.TrimSpace(cleaned) == "" && strings.Contains(line, "<StyleElicitation") {
				if next == len(prose) {
					trimmed := strings.TrimRight(result.String(), "\r\n")
					result.Reset()
					result.WriteString(trimmed)
					break
				}
				start = next
				continue
			}
			result.WriteString(cleaned)
			if next > end {
				result.WriteByte('\n')
			}
			start = next
		}
		return result.String()
	})
}

// unquotedSpans 返回单行中不在引号（"..."、“...”、「...」、『...』、独立 '...'）内的字节区间
func unquotedSpans(line string) [][2]int {
	var spans [][2]int
	open := 0
	var quote rune
	var prev rune
	escaped := false
	for index, ch := range line {
		if quote != 0 {
			if quote == '"' && escaped {
				escaped = false
				prev = ch
				continue
			}
			if quote == '"' && ch == '\\' {
				escaped = true
				prev = ch
				continue
			}
			if ch == quote {
				quote = 0
				open = index + utf8.RuneLen(ch)
			}
			prev = ch
			continue
		}
		var closer rune
		switch ch {
		case '"':
			if !unicode.IsDigit(prev) && !unicode.IsLetter(prev) {
				closer = '"'
			}
		case '“':
			closer = '”'
		case '「':
			closer = '」'
		case '『':
			closer = '』'
		case '\'':
			if prev == 0 || unicode.IsSpace(prev) || strings.ContainsRune("([{:,-=", prev) {
				if rest := line[index+1:]; strings.IndexByte(rest, '\'') >= 0 {
					closer = '\''
				}
			}
		}
		if closer != 0 {
			if index > open {
				spans = append(spans, [2]int{open, index})
			}
			quote = closer
			escaped = false
		}
		prev = ch
	}
	if quote == 0 && open < len(line) {
		spans = append(spans, [2]int{open, len(line)})
	}
	return spans
}

// stripUnquotedMarkers 去掉单行中引号外的官网渲染标记
func stripUnquotedMarkers(line string) string {
	if !strings.Contains(line, "[cite") && !strings.Contains(line, "<StyleElicitation") {
		return line
	}
	return transformRanges(line, unquotedSpans(line), func(seg string) string {
		return officialMarkerPattern.ReplaceAllString(seg, "")
	})
}

// pendingTailStart 返回代码以外正文末尾尚未写完的 Markdown 链接、官网渲染标记或禁止调用工具块前缀的起点，没有时返回正文长度
func pendingTailStart(text string) int {
	pos := pendingLinkStart(text)
	if searchLink := pendingSearchLinkStart(text); searchLink < pos {
		pos = searchLink
	}
	if marker := pendingMarkerStart(text); marker < pos {
		pos = marker
	}
	if prohibit := pendingProhibitStart(text); prohibit < pos {
		pos = prohibit
	}
	return pos
}

// pendingSearchLinkStart 返回围栏代码块以外正文末尾尚未闭合的 ](https://www.google.com/search?q=... 起点，避免流式提前输出未还原的搜索跳转链接
func pendingSearchLinkStart(text string) int {
	for _, span := range markdownRanges(text, false) {
		if span[1] != len(text) {
			continue
		}
		seg := text[span[0]:]
		lineOffset := strings.LastIndexByte(seg, '\n') + 1
		line := seg[lineOffset:]
		pos := len(line)
		for _, prefix := range pendingSearchLinkPrefixes {
			if idx := strings.LastIndex(line, prefix); idx >= 0 {
				rest := line[idx+len(prefix):]
				if !strings.ContainsAny(rest, ")\t\r\n ") && idx < pos {
					pos = idx
				}
			}
			for size := min(len(line), len(prefix)-1); size >= 2; size-- {
				if strings.HasSuffix(line, prefix[:size]) {
					if idx := len(line) - size; idx < pos {
						pos = idx
					}
					break
				}
			}
		}
		if pos < len(line) {
			return span[0] + lineOffset + pos
		}
	}
	return len(text)
}

// pendingMarkerStart 返回代码与引号以外正文末尾尚未写完的 [cite_start]、[cite: N] 或 <StyleElicitation /> 起点
func pendingMarkerStart(text string) int {
	for _, span := range proseRanges(text) {
		if span[1] != len(text) {
			continue
		}
		seg := text[span[0]:]
		lineOffset := strings.LastIndexByte(seg, '\n') + 1
		line := seg[lineOffset:]
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			return len(text)
		}
		for _, u := range unquotedSpans(line) {
			if u[1] != len(line) {
				continue
			}
			if offset := pendingMarkerOffset(line[u[0]:]); offset < len(line[u[0]:]) {
				pos := span[0] + lineOffset + u[0] + offset
				if strings.HasPrefix(text[pos:], "<S") {
					for pos > span[0] && (text[pos-1] == '\n' || text[pos-1] == '\r') {
						pos--
					}
				}
				return pos
			}
		}
	}
	return len(text)
}

// pendingLinkStart 返回代码以外正文末尾尚未写完的 Markdown 链接的起点，写完后它可能还原为原文，没有时返回正文长度
func pendingLinkStart(text string) int {
	tail := strings.LastIndexAny(text, " \t\n\f\r") + 1
	if strings.IndexByte(text[tail:], '[') < 0 {
		return len(text)
	}
	for _, span := range markdownRanges(text, false) {
		if span[1] != len(text) {
			continue
		}
		start := max(span[0], tail)
		if location := pendingLinkPattern.FindStringIndex(text[start:]); location != nil {
			return start + location[0]
		}
	}
	return len(text)
}

// outsideCode 对代码以外的各段正文调用 transform，代码原样保留
func outsideCode(text string, transform func(string) string) string {
	return transformRanges(text, proseRanges(text), transform)
}

// transformRanges 对 spans 中的各段文字调用 transform，其余内容原样保留
func transformRanges(text string, spans [][2]int, transform func(string) string) string {
	var result strings.Builder
	cursor := 0
	for _, span := range spans {
		result.WriteString(text[cursor:span[0]])
		result.WriteString(transform(text[span[0]:span[1]]))
		cursor = span[1]
	}
	result.WriteString(text[cursor:])
	return result.String()
}

// proseRanges 返回 Markdown 正文中围栏代码块与行内代码以外的字节区间，未闭合的围栏延伸到正文末尾，未闭合的行内代码延伸到段落末尾
func proseRanges(text string) [][2]int {
	return markdownRanges(text, true)
}

// markdownRanges 返回围栏代码块以外的字节区间，inline 为真时同时排除行内代码；inline 为假时按官网的判定，围栏内的任何围栏行都结束代码块
func markdownRanges(text string, inline bool) [][2]int {
	var ranges [][2]int
	prose, fence, ticks := 0, "", 0
	for start := 0; start < len(text); {
		end := strings.IndexByte(text[start:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += start
		}
		line := text[start:end]
		switch {
		case fence != "":
			if closesFence(line, fence) || !inline && fenceOpening(line) != "" {
				fence, prose = "", end
			}
		case fenceOpening(line) != "":
			if ticks == 0 {
				ranges = append(ranges, [2]int{prose, start})
			}
			fence, ticks = fenceOpening(line), 0
		case strings.TrimSpace(line) == "":
			if ticks > 0 {
				ticks, prose = 0, start
			}
		case inline:
			for index := 0; index < len(line); {
				if line[index] != '`' {
					index++
					continue
				}
				run := index
				for index < len(line) && line[index] == '`' {
					index++
				}
				if ticks == 0 {
					ranges = append(ranges, [2]int{prose, start + run})
					ticks = index - run
				} else if ticks == index-run {
					ticks, prose = 0, start+index
				}
			}
		}
		start = end + 1
	}
	if fence == "" && ticks == 0 {
		ranges = append(ranges, [2]int{prose, len(text)})
	}
	return ranges
}

// fenceOpening 返回作为围栏代码块开头的行的围栏标记，其他行返回空
func fenceOpening(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || trimmed[0] != '`' && trimmed[0] != '~' {
		return ""
	}
	marker := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
	if len(marker) < 3 || marker[0] == '`' && strings.Contains(trimmed[len(marker):], "`") {
		return ""
	}
	return marker
}

// closesFence 判断行是否结束以 fence 开头的围栏代码块
func closesFence(line string, fence string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	rest := strings.TrimLeft(trimmed, fence[:1])
	return len(trimmed)-len(rest) >= len(fence) && strings.TrimSpace(rest) == ""
}

// InFencedCode 判断字节位置是否在 Markdown 围栏代码块内，未闭合的围栏延伸到正文末尾
func InFencedCode(text string, position int) bool {
	fence := ""
	for start := 0; start <= position; {
		end := strings.IndexByte(text[start:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += start
		}
		line := text[start:end]
		if fence == "" {
			fence = fenceOpening(line)
		} else if closesFence(line, fence) {
			fence = ""
		}
		start = end + 1
	}
	return fence != ""
}

// mediaPlaceholderOffset 返回媒体占位链接或指向它的生成图片标记在输出正文中的 rune 位置，两者都没有时返回 -1
func mediaPlaceholderOffset(candidate []any, placeholder string) int {
	if placeholder == "" {
		return -1
	}
	raw, _ := stringAt(candidate, 1, 0)
	index := strings.Index(raw, placeholder)
	if index < 0 {
		source := strings.TrimPrefix(placeholder, "http://googleusercontent.com/")
		for _, match := range generatedImageTagPattern.FindAllStringSubmatchIndex(raw, -1) {
			if raw[match[2]:match[3]] == source {
				index = match[0]
				break
			}
		}
	}
	if index < 0 {
		return -1
	}
	prefix, _, _ := visibleContent(candidate, raw[:index])
	return utf8.RuneCountInString(prefix)
}

func diffSnapshot(kind EventKind, candidate int, previous, current string) (Event, bool) {
	if previous == current {
		return Event{}, false
	}
	prefix := commonPrefix(previous, current)
	operation := SnapshotReplace
	if prefix == len(previous) {
		operation = SnapshotAppend
	} else if prefix == len(current) {
		operation = SnapshotTruncate
	}
	return Event{
		Kind:         kind,
		Candidate:    candidate,
		Operation:    operation,
		Delta:        current[prefix:],
		Snapshot:     current,
		PrefixLength: utf8.RuneCountInString(current[:prefix]),
	}, true
}

// commonPrefix 返回两段文本相同前缀的字节长度，结尾落在 UTF-8 字符边界上
func commonPrefix(left, right string) int {
	prefix := 0
	for prefix < len(left) && prefix < len(right) && left[prefix] == right[prefix] {
		prefix++
	}
	for prefix > 0 && (prefix < len(left) && !utf8.RuneStart(left[prefix]) || prefix < len(right) && !utf8.RuneStart(right[prefix])) {
		prefix--
	}
	return prefix
}

func scanProtocolRecords(reader io.Reader, handle func([]any) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxProtocolFrameSize)
	var pending []byte
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(pending) == 0 {
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte(")]}'")))
			if len(line) == 0 {
				continue
			}
			if len(line) <= 20 {
				if _, err := strconv.ParseUint(string(line), 10, 64); err == nil {
					continue
				}
			}
		}
		if len(pending) > 0 {
			pending = append(pending, line...)
			line = pending
		}
		var frame []any
		if err := json.Unmarshal(line, &frame); err != nil {
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) && syntax.Error() == "unexpected end of JSON input" {
				if len(pending) == 0 {
					pending = append(pending, line...)
				}
				continue
			}
			return fmt.Errorf("解析官网回答失败: %w", err)
		}
		pending = nil
		for _, rawRecord := range frame {
			record, ok := rawRecord.([]any)
			if ok {
				if err := handle(record); err != nil {
					return err
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return transportProtocolError("接收回答", err)
	}
	return nil
}

func isCandidate(candidate []any) bool {
	rcid, ok := stringAt(candidate, 0)
	if !ok || !strings.HasPrefix(rcid, "rc_") {
		return false
	}
	_, hasPhase := intAt(candidate, 8, 0)
	return hasPhase
}

var snapshotReplacer = strings.NewReplacer(`\<`, `<`, `\>`, `>`, `\_`, `_`, `\[`, `[`, `\]`, `]`)

// normalizeSnapshot 去掉代码以外正文中的 Markdown 转义
func normalizeSnapshot(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	return outsideCode(value, snapshotReplacer.Replace)
}

var thoughtBlankLinePattern = regexp.MustCompile(`\r?\n[ \t]*\r?\n+`)

// dedupeThoughtSnapshot 去掉 Gemini Web -task 思考快照中反复追加的重复段落，保留首次出现顺序
func dedupeThoughtSnapshot(value string) string {
	if value == "" {
		return ""
	}
	trailingBlank := thoughtBlankLinePattern.FindStringIndex(value) != nil &&
		strings.HasSuffix(value, "\n\n") || strings.HasSuffix(value, "\r\n\r\n")
	rawParts := thoughtBlankLinePattern.Split(value, -1)
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(parts))
	kept := make([]string, 0, len(parts))
	for i, part := range parts {
		if _, dup := seen[part]; dup {
			continue
		}
		// 末尾尚未以空行结束的段落若仍是已出现段落的前缀，暂不输出，避免上游分片重复时破坏前缀单调性
		if i == len(parts)-1 && !trailingBlank && hasSeenPrefix(kept, part) {
			continue
		}
		seen[part] = struct{}{}
		kept = append(kept, part)
	}
	return strings.Join(kept, "\n\n")
}

func hasSeenPrefix(kept []string, candidate string) bool {
	for _, prev := range kept {
		if strings.HasPrefix(prev, candidate) {
			return true
		}
	}
	return false
}
