package gemini

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrModelMismatch 表示上游实际回答的模型与请求的模型不同，常见于该模型额度用尽后的降级
var ErrModelMismatch = errors.New("官网改用了其他模型回答")

// ModelMismatchError 携带上游在降级提示中给出的额度重置时刻与高峰分流标记，ResetAt 为零时回退到账号用量或默认冷却时长
type ModelMismatchError struct {
	ResetAt    time.Time
	HighDemand bool
}

// Error 返回模型降级的说明
func (e *ModelMismatchError) Error() string {
	return ErrModelMismatch.Error()
}

// Is 把 ModelMismatchError 匹配到 ErrModelMismatch
func (e *ModelMismatchError) Is(target error) bool {
	return target == ErrModelMismatch
}

// ModelMismatchReset 返回模型降级错误携带的重置时刻，未携带时为零值
func ModelMismatchReset(err error) time.Time {
	var mismatchErr *ModelMismatchError
	if errors.As(err, &mismatchErr) {
		return mismatchErr.ResetAt
	}
	return time.Time{}
}

// IsHighDemandModelMismatch 报告模型降级错误是否属于官网高峰期不扣额度的瞬时负载分流
func IsHighDemandModelMismatch(err error) bool {
	var mismatchErr *ModelMismatchError
	return errors.As(err, &mismatchErr) && mismatchErr.HighDemand
}

// isHighDemandNotice 判断降级提示是否表示高峰期不扣额度的瞬时负载分流
func isHighDemandNotice(notice string) bool {
	lower := strings.ToLower(notice)
	return strings.Contains(lower, "high demand") ||
		strings.Contains(lower, "didn't count toward your limit") ||
		strings.Contains(lower, "didn’t count toward your limit") ||
		strings.Contains(notice, "用量高峰期") ||
		strings.Contains(notice, "不占用你的用量限额")
}

// modelGuard 在公开任何上游事件前确认实际回答的模型，预期产出媒体（视频、图片、GIF）的请求在收到预期媒体或回答结束前同时暂存事件，以识别固定失败、额度用尽与文字拒答
type modelGuard struct {
	expected     Model
	emit         func(Event) error
	pending      []Event
	hashChecked  bool
	nameChecked  bool
	emitted      bool
	text         string
	limitNotice  string
	failureReply bool
	// blockNotice 表示正文中出现过按输入拦截的过滤提示
	blockNotice  bool
	hasMedia     bool
	mediaChecked bool
	mismatch     *ProtocolError
	// renamed 重读账号目录，报告请求的模型在官网上是否已改名为上游回报的型号名
	renamed func(name string) bool
}

func newModelGuard(expected Model, emit func(Event) error) *modelGuard {
	return &modelGuard{expected: expected, emit: emit}
}

func (g *modelGuard) expectsMedia() bool {
	return g.expected.Feature == FeatureVideo || g.expected.Feature == FeatureImage || g.expected.FormatOption != 0
}

func (g *modelGuard) needsHash() bool {
	return !g.expected.TemporaryChat && g.expected.Variant == ""
}

func (g *modelGuard) needsName() bool {
	return g.expected.checksName()
}

// ready 报告实际模型要求核对的 hash 与型号名是否均已通过
func (g *modelGuard) ready() bool {
	return (!g.needsHash() || g.hashChecked) && (!g.needsName() || g.nameChecked)
}

// hasIdentity 报告结束前是否至少确认了必须核对的身份标识（只核对 hash 时的 hash，否则型号名）
func (g *modelGuard) hasIdentity() bool {
	if g.needsHash() {
		return g.hashChecked
	}
	return g.nameChecked
}

func (g *modelGuard) Emit(event Event) error {
	if g.expectsMedia() && !g.mediaChecked {
		g.observeMediaEvent(event)
	}
	if g.ready() && (!g.expectsMedia() || g.mediaChecked) {
		g.emitted = true
		return g.emit(event)
	}
	if !g.ready() && event.Kind == EventMetadata && event.Metadata != nil {
		meta := *event.Metadata
		var err *ProtocolError
		switch {
		case isMediaGeneratorModel(meta.ModelName):
			g.hashChecked, g.nameChecked, g.mismatch = true, true, nil
		default:
			if g.needsHash() && !g.hashChecked && meta.ModelHash != "" {
				if meta.ModelHash != g.expected.Hash {
					err = modelMismatchError(g.expected, meta)
				} else {
					g.hashChecked = true
					g.mismatch = nil
				}
			}
			if err == nil && g.needsName() && !g.nameChecked && meta.ModelName != "" && (!g.needsHash() || g.hashChecked) {
				if g.expected.answeredAs(meta.ModelName) || g.renamedTo(meta) {
					g.nameChecked = true
					g.mismatch = nil
				} else {
					err = modelMismatchError(g.expected, meta)
				}
			}
		}
		if err != nil {
			if !g.expectsMedia() {
				return err
			}
			g.mismatch = err
		}
	}
	if event.Kind == EventError {
		return g.emit(event)
	}
	if !g.expectsMedia() {
		g.pending = append(g.pending, event)
		if g.ready() || event.Kind == EventDone && g.hasIdentity() && g.mismatch == nil {
			return g.flush()
		}
		return nil
	}
	g.pending = append(g.pending, event)
	if g.hasMedia && g.ready() {
		g.mediaChecked = true
		return g.flush()
	}
	if event.Kind == EventDone {
		if err := g.checkMediaReply(); err != nil {
			return err
		}
		if g.mismatch != nil {
			return g.mismatch
		}
		if !g.hasIdentity() {
			return nil
		}
		g.mediaChecked = true
		return g.flush()
	}
	return nil
}

// observeMediaEvent 记录预期媒体请求的正文、额度提示、失败回复标记与预期媒体事件
func (g *modelGuard) observeMediaEvent(event Event) {
	switch {
	case event.Kind == EventText && event.Candidate == 0:
		if event.Snapshot != "" || event.Operation != SnapshotAppend {
			g.text = event.Snapshot
		} else {
			g.text += event.Delta
		}
		g.blockNotice = g.blockNotice || strings.Contains(g.text, inputBlockNotice)
	case event.Kind == EventMetadata && event.Metadata != nil:
		if event.Metadata.LimitNotice != "" {
			g.limitNotice = event.Metadata.LimitNotice
		}
		g.failureReply = event.Metadata.FailureReply
	case event.Kind == EventMedia && event.Candidate == 0 && event.Media != nil &&
		((g.expected.Feature == FeatureVideo && g.expected.FormatOption == 0 && event.Media.Type == MediaGeneratedVideo) ||
			(g.expected.FormatOption != 0 && event.Media.Type == MediaGeneratedImage && strings.EqualFold(event.Media.MIMEType, "image/gif")) ||
			(g.expected.Feature == FeatureImage && g.expected.FormatOption == 0 && event.Media.Type == MediaGeneratedImage)):
		g.hasMedia = true
	}
}

// checkMediaReply 在未收到预期媒体时识别固定失败、额度用尽与文字拒答；按输入拦截的回答交给 failureTextGuard 返回输入拒绝
func (g *modelGuard) checkMediaReply() error {
	if g.hasMedia || g.blockNotice && g.failureReply && !isFailureText(g.text) {
		return nil
	}
	if g.limitNotice == "" && isKnownFailureText(g.text) {
		source := "stream:text"
		if g.failureReply {
			source = "stream:flag+text"
		}
		return failureTextError(g.text, source)
	}
	if g.expected.Feature == FeatureImage && g.expected.FormatOption == 0 {
		switch {
		case g.limitNotice != "" || isImageQuotaText(g.text):
			return imageQuotaError(g.text, g.limitNotice, parseVideoResetTime(time.Now(), g.limitNotice, g.text))
		case g.failureReply || isImageRefusalText(g.text):
			return imageRefusalError(g.text)
		}
		return nil
	}
	switch {
	case g.limitNotice != "" || isVideoQuotaText(g.text):
		return videoQuotaError(g.text, g.limitNotice, parseVideoResetTime(time.Now(), g.limitNotice, g.text))
	case g.expected.FormatOption != 0:
		message := "官网未返回生成的 GIF 动图，请稍后重试"
		if trimmed := strings.TrimSpace(g.text); trimmed != "" {
			message = "官网未生成 GIF 动图，返回了文字回复：" + trimmed
		}
		return &ProtocolError{HTTPStatus: 502, Code: 502, Message: message, Retryable: true, Cause: ErrUpstreamFailureText}
	case isVideoRefusalText(g.text):
		return videoRefusalError(g.text)
	}
	return noVideoError(g.text)
}

// flush 把暂存事件按到达顺序转发给下游
func (g *modelGuard) flush() error {
	pending := g.pending
	g.pending = nil
	for _, event := range pending {
		g.emitted = true
		if err := g.emit(event); err != nil {
			return err
		}
	}
	return nil
}

func (g *modelGuard) Complete() error {
	if g.expectsMedia() && !g.mediaChecked && !g.hasMedia {
		if err := g.checkMediaReply(); err != nil {
			return err
		}
	}
	if g.mismatch != nil {
		return g.mismatch
	}
	if !g.hasIdentity() {
		return &ProtocolError{
			HTTPStatus: 502,
			Code:       502,
			Message:    fmt.Sprintf("官网回答没有标明实际回答的模型，请求的模型是 %s", g.expected.ID),
			Retryable:  true,
		}
	}
	if g.expectsMedia() && !g.mediaChecked {
		g.mediaChecked = true
		return g.flush()
	}
	if len(g.pending) > 0 {
		return g.flush()
	}
	return nil
}

// renamedTo 报告型号名不符而 hash 相符的回答是否来自已在官网改名的同一模型
func (g *modelGuard) renamedTo(metadata EventMetadataData) bool {
	if g.renamed == nil || metadata.ModelName == "" || !g.expected.checksName() || g.expected.Variant == "" && !g.expected.TemporaryChat && metadata.ModelHash != g.expected.Hash {
		return false
	}
	return g.renamed(metadata.ModelName)
}

func (g *modelGuard) Emitted() bool {
	return g.emitted
}

// isMediaGeneratorModel 判断上游回报的模型名是否为生图或生音乐模型
func isMediaGeneratorModel(name string) bool {
	return strings.HasPrefix(name, "Nano Banana") || strings.HasPrefix(name, "Lyria")
}

// ServedBy 报告上游元数据是否表明回答来自该模型：变体模型的响应带账号默认模型的 hash，按型号名核对；其余模型核对 hash，checksName 的模型在上游回报型号名时另核对型号名；上游在 Low 以外的思考强度下于型号名后加档位名（如 Neon High），会话中自行切到生图或生音乐模型时不视为降级
func (m Model) ServedBy(metadata EventMetadataData) bool {
	if isMediaGeneratorModel(metadata.ModelName) {
		return true
	}
	if m.TemporaryChat {
		return m.answeredAs(metadata.ModelName)
	}
	if m.Variant == "" {
		return metadata.ModelHash == m.Hash && (!m.checksName() || metadata.ModelName == "" || m.answeredAs(metadata.ModelName))
	}
	return m.answeredAs(metadata.ModelName)
}

// autoMode 是官网“自动”条目的 mode，上游为每个请求另选模型回答，回报的型号名是实际回答的模型
const autoMode = 6

// checksName 报告模型是否核对上游回报的型号名：临时对话派生条目、变体模型与“自动”以外的对话、Task 模型核对
func (m Model) checksName() bool {
	return m.TemporaryChat || m.Variant != "" || m.Mode != autoMode && m.Gem == "" && (m.Feature == 0 || m.Feature == FeatureTask)
}

// answeredAs 报告上游回报的型号名是否为 ServedNames 之一，或其后加空格与档位名
func (m Model) answeredAs(modelName string) bool {
	return slices.ContainsFunc(m.ServedNames, func(name string) bool { return modelName == name || strings.HasPrefix(modelName, name+" ") })
}

func modelMismatchError(expected Model, actual EventMetadataData) *ProtocolError {
	actualName := actual.ModelName
	if actualName == "" {
		actualName = actual.ModelHash
	}
	err := &ProtocolError{
		HTTPStatus: 502,
		Code:       502,
		Message:    fmt.Sprintf("官网改用 %s 回答，请求的模型是 %s", actualName, expected.ID),
		Retryable:  true,
		Cause:      ErrModelMismatch,
	}
	if actual.LimitNotice != "" {
		err.HTTPStatus, err.Code = 429, 429
		err.Message += ": " + actual.LimitNotice
		if resetAt := parseVideoResetTime(time.Now(), actual.LimitNotice); !resetAt.IsZero() {
			err.Cause = &ModelMismatchError{ResetAt: resetAt}
		} else if isHighDemandNotice(actual.LimitNotice) {
			err.Cause = &ModelMismatchError{HighDemand: true}
		}
	}
	return err
}
