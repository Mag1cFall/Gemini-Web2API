package gemini

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrImageQuota 表示账号的生图额度已用尽或生图暂时受限
var ErrImageQuota = errors.New("账号的生图额度已用尽或暂时受限")

// ImageQuotaError 携带上游在生图额度拒答中给出的重置时刻，ResetAt 为零时使用默认模型冷却时长
type ImageQuotaError struct {
	ResetAt time.Time
}

// Error 返回生图额度受限的说明
func (e *ImageQuotaError) Error() string {
	return ErrImageQuota.Error()
}

// Is 把 ImageQuotaError 匹配到 ErrImageQuota
func (e *ImageQuotaError) Is(target error) bool {
	return target == ErrImageQuota
}

// ImageQuotaReset 返回错误携带的生图额度重置时刻，未携带时为零值
func ImageQuotaReset(err error) time.Time {
	var quotaErr *ImageQuotaError
	if errors.As(err, &quotaErr) {
		return quotaErr.ResetAt
	}
	return time.Time{}
}

// imageQuotaPhrases 是官网在生图额度用尽或生图限流时以文字回复给出的特征短语（小写与直单引号匹配）
var imageQuotaPhrases = []string{
	"create more images as soon as your limit resets",
	"generate more images as soon as your limit resets",
	"limit resets",
	"reached your limit",
	"image limit",
	"image generation limit",
	"out of image",
	"usage limit",
	"a lot of requests",
	"too many requests",
	"try again in",
	"达到生图上限",
	"達到生圖上限",
	"图片生成上限",
	"圖片生成上限",
	"达到使用上限",
	"達到使用上限",
	"额度重置",
	"額度重置",
	"达到容量上限",
	"已達容量上限",
}

// imageRefusalPhrases 是官网拒绝生图但未给出固定失败文字时的拒答短语（小写与直单引号匹配）
var imageRefusalPhrases = []string{
	"can't generate",
	"cannot generate",
	"can't create",
	"cannot create",
	"unable to generate",
	"unable to create",
	"can't help with",
	"cannot help with",
	"couldn't generate",
	"unable to fulfill",
	"无法生成图片",
	"無法生成圖片",
	"无法为你生成",
	"無法為你生成",
	"不能生成图片",
	"不能生成圖片",
}

// isImageQuotaText 判断生图请求的文字回复是否属于额度用尽或限流拒答
func isImageQuotaText(text string) bool {
	lower := strings.ToLower(normalizeFailureText(text))
	for _, phrase := range imageQuotaPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// isImageRefusalText 判断生图请求的文字回复是否属于普通拒答
func isImageRefusalText(text string) bool {
	lower := strings.ToLower(normalizeFailureText(text))
	for _, phrase := range imageRefusalPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// imageQuotaError 返回生图额度用尽或生图限流的可重试 429 协议错误
func imageQuotaError(text, limitNotice string, resetAt time.Time) *ProtocolError {
	detail := strings.TrimSpace(limitNotice)
	if detail == "" {
		detail = strings.TrimSpace(text)
	}
	message := "账号的生图额度已用尽或暂时受限，稍后重试或切换其他账号"
	if !resetAt.IsZero() {
		message = fmt.Sprintf("账号的生图额度已用尽或暂时受限，预计 %s 后恢复", resetAt.Local().Format(time.TimeOnly))
	}
	if detail != "" {
		message += "：" + detail
	}
	return &ProtocolError{
		HTTPStatus: 429,
		Code:       429,
		Message:    message,
		Retryable:  true,
		Cause:      &ImageQuotaError{ResetAt: resetAt},
	}
}

// imageRefusalError 返回官网拒绝生图的可重试 502 协议错误，携带上游原文且不冷却账号
func imageRefusalError(text string) *ProtocolError {
	message := "官网未返回生成的图片，请稍后重试"
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		message = "官网拒绝生成图片：" + trimmed
	}
	return &ProtocolError{
		HTTPStatus: 502,
		Code:       502,
		Message:    message,
		Retryable:  true,
		Cause:      ErrUpstreamFailureText,
	}
}
