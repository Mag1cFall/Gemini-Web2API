package gemini

import (
	"errors"
	"fmt"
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
	validated    bool
	emitted      bool
	text         string
	limitNotice  string
	failureReply bool
	// blockNotice 表示正文中出现过按输入拦截的过滤提示
	blockNotice  bool
	hasMedia     bool
	mediaChecked bool
	mismatch     *ProtocolError
}

func newModelGuard(expected Model, emit func(Event) error) *modelGuard {
	return &modelGuard{expected: expected, emit: emit}
}

func (g *modelGuard) expectsMedia() bool {
	return g.expected.Feature == FeatureVideo || g.expected.Feature == FeatureImage || g.expected.FormatOption != 0
}

func (g *modelGuard) Emit(event Event) error {
	if g.expectsMedia() && !g.mediaChecked {
		g.observeMediaEvent(event)
	}
	if g.validated && (!g.expectsMedia() || g.mediaChecked) {
		g.emitted = true
		return g.emit(event)
	}
	if !g.validated && event.Kind == EventMetadata && event.Metadata != nil && event.Metadata.ModelHash != "" {
		if !g.expected.ServedBy(*event.Metadata) {
			err := modelMismatchError(g.expected, *event.Metadata)
			if !g.expectsMedia() {
				return err
			}
			g.mismatch = err
		} else {
			g.validated = true
			g.mismatch = nil
		}
	}
	if !g.expectsMedia() {
		g.pending = append(g.pending, event)
		if !g.validated {
			return nil
		}
		return g.flush()
	}
	if event.Kind == EventError {
		return g.emit(event)
	}
	g.pending = append(g.pending, event)
	if g.hasMedia && g.validated {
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
		if !g.validated {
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
	if !g.validated {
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
	return nil
}

func (g *modelGuard) Emitted() bool {
	return g.emitted
}

// isMediaGeneratorModel 判断上游回报的模型名是否为生图或生音乐模型
func isMediaGeneratorModel(name string) bool {
	return strings.HasPrefix(name, "Nano Banana") || strings.HasPrefix(name, "Lyria")
}

// ServedBy 报告上游元数据是否表明回答来自该模型：变体模型的响应带账号默认模型的 hash，按型号名核对，上游在 Low 以外的思考强度下于型号名后加档位名（如 4 Neon High），会话中自行切到生图或生音乐模型时不视为降级
func (m Model) ServedBy(metadata EventMetadataData) bool {
	if isMediaGeneratorModel(metadata.ModelName) {
		return true
	}
	if m.Variant == "" {
		return metadata.ModelHash == m.Hash
	}
	name := m.DisplayName
	switch m.Feature {
	case FeatureTask:
		name = strings.TrimSuffix(name, " Task")
	case FeatureDeepResearch:
		name = strings.TrimSuffix(name, " Deep Research")
	}
	return metadata.ModelName == name || strings.HasPrefix(metadata.ModelName, name+" ")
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
