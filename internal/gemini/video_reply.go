package gemini

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrVideoQuota 表示账号的视频生成额度已用尽或视频生成暂时受限
var ErrVideoQuota = errors.New("账号的视频生成额度已用尽或暂时受限")

// VideoQuotaError 携带上游在视频额度拒答中给出的重置时刻，ResetAt 为零时使用默认模型冷却时长
type VideoQuotaError struct {
	ResetAt time.Time
}

// Error 返回视频额度受限的说明
func (e *VideoQuotaError) Error() string {
	return ErrVideoQuota.Error()
}

// Is 把 VideoQuotaError 匹配到 ErrVideoQuota
func (e *VideoQuotaError) Is(target error) bool {
	return target == ErrVideoQuota
}

// VideoQuotaReset 返回错误携带的视频额度重置时刻，未携带时为零值
func VideoQuotaReset(err error) time.Time {
	var quotaErr *VideoQuotaError
	if errors.As(err, &quotaErr) {
		return quotaErr.ResetAt
	}
	return time.Time{}
}

// videoQuotaPhrases 是官网在视频额度用尽或视频限流时以文字回复给出的特征短语（小写匹配）
var videoQuotaPhrases = []string{
	"out of video generation quota",
	"limit resets",
	"reached your limit",
	"video limit",
	"usage limit",
	"a lot of requests",
	"too many requests",
	"try again in",
	"at full capacity",
	"达到容量上限",
	"已達容量上限",
}

// videoRefusalPhrases 是官网拒绝生成视频但未给出固定失败文字时的拒答短语（小写匹配）
var videoRefusalPhrases = []string{
	"can't generate",
	"cannot generate",
	"can't create",
	"unable to generate",
	"can't help with",
}

// maxVideoResetHorizon 是接受上游重置时刻的最大跨度
const maxVideoResetHorizon = 7*24*time.Hour + time.Hour

var (
	videoResetRelativePattern   = regexp.MustCompile(`(?i)\bin\s+(\d+)\s*(seconds?|secs?|minutes?|mins?|hours?|hrs?)\b`)
	videoResetMonthDayPattern   = regexp.MustCompile(`(?i)\b(?:on\s+)?(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\.?\s+(\d{1,2})(?:,\s*|\s+at\s+|\s+)(\d{1,2}:\d{2})(?:\s*(AM|PM)\b|(?:[^0-9A-Za-z:]|$))`)
	videoResetDayMonthPattern   = regexp.MustCompile(`(?i)\b(?:on\s+)?(\d{1,2})\s+(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\.?(?:,\s*|\s+at\s+|\s+)(\d{1,2}:\d{2})(?:\s*(AM|PM)\b|(?:[^0-9A-Za-z:]|$))`)
	videoResetViDayMonthPattern = regexp.MustCompile(`(?i)(?:^|[\s,(:])(?:(?:on|vào|ngày)\s+)?(\d{1,2})\s+(?:thg|tháng)\.?\s*(\d{1,2})(?:,?\s*(?:at|lúc)\s+|,\s*|\s+)(\d{1,2}:\d{2})(?:\s*(AM|PM)\b|(?:[^0-9A-Za-z:]|$))`)
	videoResetViTimeDayPattern  = regexp.MustCompile(`(?i)(?:^|[\s,(:])(?:(?:vào|lúc|at)\s+)?(\d{1,2}:\d{2})(?:\s*(AM|PM)\b)?(?:,?\s*ngày\s+|,\s*|\s+)(\d{1,2})\s+(?:thg|tháng)\.?\s*(\d{1,2})(?:[^0-9]|$)`)
	videoResetCJKMonthPattern   = regexp.MustCompile(`(?i)(\d{1,2})月(\d{1,2})日\s*(上午|下午)?\s*(\d{1,2}:\d{2})(?:\s*(AM|PM)\b)?`)
	videoResetClockPattern      = regexp.MustCompile(`(?i)(?:^|[\s,(:])(?:at|until|lúc|vào|đến)\s+(\d{1,2}:\d{2})(?:\s*(AM|PM)\b|(?:[^0-9A-Za-z:]|$))`)
)

// isVideoQuotaText 判断视频请求的文字回复是否属于额度用尽或限流拒答
func isVideoQuotaText(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range videoQuotaPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// isVideoRefusalText 判断视频请求的文字回复是否属于视频拒答
func isVideoRefusalText(text string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range videoRefusalPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// parseVideoResetTime 从上游额度提示或拒答正文中解析未来重置时刻，未找到或超出合理范围时返回零值
func parseVideoResetTime(now time.Time, texts ...string) time.Time {
	for _, text := range texts {
		if text == "" {
			continue
		}
		if match := videoResetRelativePattern.FindStringSubmatch(text); match != nil {
			amount, err := strconv.Atoi(match[1])
			if err == nil && amount > 0 {
				var unit time.Duration
				switch strings.ToLower(match[2][:1]) {
				case "s":
					unit = time.Second
				case "m":
					unit = time.Minute
				case "h":
					unit = time.Hour
				}
				if delay := time.Duration(amount) * unit; delay > 0 && delay <= maxVideoResetHorizon {
					return now.Add(delay).Round(0)
				}
			}
		}
		if parsed, matched := parseExplicitDateReset(now, text); matched {
			if !parsed.IsZero() {
				return parsed
			}
			continue
		}
		if match := videoResetClockPattern.FindStringSubmatch(text); match != nil {
			if hour, min, ok := parseResetClock(match[1], match[2]); ok {
				parsed := time.Date(now.Year(), now.Month(), now.Day(), hour, min, 0, 0, now.Location())
				if !parsed.After(now) {
					parsed = parsed.AddDate(0, 0, 1)
				}
				if validVideoReset(now, parsed) {
					return parsed
				}
			}
		}
	}
	return time.Time{}
}

// parseExplicitDateReset 解析带明确月日的重置时刻，matched 为 true 表示文本已含明确日期，避免回退为无日期时钟误推到次日
func parseExplicitDateReset(now time.Time, text string) (time.Time, bool) {
	if match := videoResetMonthDayPattern.FindStringSubmatch(text); match != nil {
		if month, ok := parseEnglishMonth(match[1]); ok {
			return resolveMonthDayReset(now, month, match[2], match[3], match[4]), true
		}
	}
	if match := videoResetDayMonthPattern.FindStringSubmatch(text); match != nil {
		if month, ok := parseEnglishMonth(match[2]); ok {
			return resolveMonthDayReset(now, month, match[1], match[3], match[4]), true
		}
	}
	if match := videoResetViDayMonthPattern.FindStringSubmatch(text); match != nil {
		if month, err := strconv.Atoi(match[2]); err == nil && month >= 1 && month <= 12 {
			return resolveMonthDayReset(now, time.Month(month), match[1], match[3], match[4]), true
		}
	}
	if match := videoResetViTimeDayPattern.FindStringSubmatch(text); match != nil {
		if month, err := strconv.Atoi(match[4]); err == nil && month >= 1 && month <= 12 {
			return resolveMonthDayReset(now, time.Month(month), match[3], match[1], match[2]), true
		}
	}
	if match := videoResetCJKMonthPattern.FindStringSubmatch(text); match != nil {
		if month, err := strconv.Atoi(match[1]); err == nil && month >= 1 && month <= 12 {
			meridiem := match[5]
			if meridiem == "" {
				meridiem = match[3]
			}
			return resolveMonthDayReset(now, time.Month(month), match[2], match[4], meridiem), true
		}
	}
	return time.Time{}, false
}

// parseEnglishMonth 把英文月份简称转换为 time.Month
func parseEnglishMonth(raw string) (time.Month, bool) {
	if len(raw) < 3 {
		return 0, false
	}
	switch strings.ToLower(raw[:3]) {
	case "jan":
		return time.January, true
	case "feb":
		return time.February, true
	case "mar":
		return time.March, true
	case "apr":
		return time.April, true
	case "may":
		return time.May, true
	case "jun":
		return time.June, true
	case "jul":
		return time.July, true
	case "aug":
		return time.August, true
	case "sep":
		return time.September, true
	case "oct":
		return time.October, true
	case "nov":
		return time.November, true
	case "dec":
		return time.December, true
	}
	return 0, false
}

// parseResetClock 解析 12 小时制或 24 小时制时钟为 (hour, minute)
func parseResetClock(rawClock, meridiem string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(rawClock), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	hour, errH := strconv.Atoi(parts[0])
	min, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || min < 0 || min > 59 {
		return 0, 0, false
	}
	switch strings.ToUpper(strings.TrimSpace(meridiem)) {
	case "":
		if hour < 0 || hour > 23 {
			return 0, 0, false
		}
		return hour, min, true
	case "AM", "上午":
		if hour < 1 || hour > 12 {
			if meridiem == "上午" && hour == 0 {
				return 0, min, true
			}
			return 0, 0, false
		}
		if hour == 12 {
			hour = 0
		}
		return hour, min, true
	case "PM", "下午":
		if hour >= 1 && hour <= 11 {
			return hour + 12, min, true
		}
		if hour == 12 {
			return 12, min, true
		}
		if meridiem == "下午" && hour >= 13 && hour <= 23 {
			return hour, min, true
		}
		return 0, 0, false
	}
	return 0, 0, false
}

// resolveMonthDayReset 组合月日与时钟并处理跨年，超出合理未来窗口时返回零值
func resolveMonthDayReset(now time.Time, month time.Month, rawDay, rawClock, meridiem string) time.Time {
	day, err := strconv.Atoi(rawDay)
	if err != nil || day < 1 || day > 31 {
		return time.Time{}
	}
	hour, min, ok := parseResetClock(rawClock, meridiem)
	if !ok {
		return time.Time{}
	}
	parsed := time.Date(now.Year(), month, day, hour, min, 0, 0, now.Location())
	if parsed.Month() != month || parsed.Day() != day {
		return time.Time{}
	}
	if !parsed.After(now) && now.Month() == time.December && month == time.January {
		next := time.Date(now.Year()+1, month, day, hour, min, 0, 0, now.Location())
		if next.Month() == month && next.Day() == day {
			parsed = next
		}
	}
	if validVideoReset(now, parsed) {
		return parsed
	}
	return time.Time{}
}

// validVideoReset 判断候选重置时刻是否位于未来合理窗口内
func validVideoReset(now, reset time.Time) bool {
	return reset.After(now) && !reset.After(now.Add(maxVideoResetHorizon))
}

// videoQuotaErrorFromRichContent 从视频富内容字段中提取额度用尽状态与重置时间戳，未命中或包含成品视频地址时返回 nil
func videoQuotaErrorFromRichContent(raw any) *ProtocolError {
	file, _ := valueAt(raw, 0, 0, 0, 0)
	if mediaURL, _ := stringAt(file, 7, 1); mediaURL != "" {
		return nil
	}
	detail, resetUnix := scanVideoQuotaRichContent(raw)
	if detail == "" {
		return nil
	}
	now := time.Now()
	var resetAt time.Time
	if resetUnix > 0 {
		if candidate := time.Unix(resetUnix, 0); validVideoReset(now, candidate) {
			resetAt = candidate
		}
	}
	return videoQuotaError("", detail, resetAt)
}

// scanVideoQuotaRichContent 递归扫描视频富内容中的额度耗尽说明与 [unix秒, 纳秒] 重置时间戳
func scanVideoQuotaRichContent(value any) (string, int64) {
	var detail string
	var resetUnix int64
	var walk func(any)
	walk = func(node any) {
		switch typed := node.(type) {
		case string:
			if detail == "" && strings.Contains(strings.ToLower(typed), "out of video generation quota") {
				detail = typed
			}
		case []any:
			if len(typed) == 2 {
				sec, okSec := int64Value(typed[0])
				ns, okNS := int64Value(typed[1])
				if okSec && okNS && sec >= 1_700_000_000 && sec < 2_000_000_000 && ns >= 0 && ns < 1_000_000_000 && sec > resetUnix {
					resetUnix = sec
				}
			}
			for _, item := range typed {
				walk(item)
			}
		case map[string]any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(value)
	return detail, resetUnix
}

// int64Value 把 JSON 数字解码出的数值转为 int64
func int64Value(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		return int64(typed), float64(int64(typed)) == typed
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	}
	return 0, false
}

// videoQuotaError 返回视频额度用尽或视频限流的可重试 429 协议错误
func videoQuotaError(text, limitNotice string, resetAt time.Time) *ProtocolError {
	detail := strings.TrimSpace(limitNotice)
	if detail == "" {
		detail = strings.TrimSpace(text)
	}
	message := "账号的视频生成额度已用尽或暂时受限，稍后重试或切换其他账号"
	if !resetAt.IsZero() {
		message = fmt.Sprintf("账号的视频生成额度已用尽或暂时受限，预计 %s 后恢复", resetAt.Local().Format(time.TimeOnly))
	}
	if detail != "" {
		message += "：" + detail
	}
	return &ProtocolError{
		HTTPStatus: 429,
		Code:       429,
		Message:    message,
		Retryable:  true,
		Cause:      &VideoQuotaError{ResetAt: resetAt},
	}
}

// videoPollRefusal 检查后台视频生成轮询中尚未完成的候选，正文已是额度提示或拒答时返回对应错误以结束轮询
func videoPollRefusal(candidate []any) error {
	text, _ := stringAt(candidate, 1, 0)
	switch {
	case isVideoQuotaText(text):
		return videoQuotaError(text, "", parseVideoResetTime(time.Now(), text))
	case isVideoRefusalText(text):
		return videoRefusalError(text)
	}
	return nil
}

// videoRefusalError 返回官网拒绝生成视频的可重试 502 协议错误
func videoRefusalError(text string) *ProtocolError {
	return &ProtocolError{
		HTTPStatus: 502,
		Code:       502,
		Message:    fmt.Sprintf("官网拒绝生成视频，未返回视频文件：%s", strings.TrimSpace(text)),
		Retryable:  true,
		Cause:      ErrUpstreamFailureText,
	}
}

// noVideoError 返回视频生成只有文字回答或没有内容、未产出视频时的可重试 502 协议错误
func noVideoError(text string) *ProtocolError {
	message := "官网未返回生成的视频，请稍后重试"
	if text = strings.TrimSpace(text); text != "" {
		message = "官网未生成视频，返回了文字回复：" + text
	}
	return &ProtocolError{HTTPStatus: 502, Code: 502, Message: message, Retryable: true, Cause: ErrUpstreamFailureText}
}
