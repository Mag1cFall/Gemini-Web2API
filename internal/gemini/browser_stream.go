package gemini

import (
	"context"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// 浏览器只在文字变化时上报快照。使用独立定时器，生成暂停时也能发出已稳定的前缀。
func browserStability() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("GEMINI_ENTERPRISE_STREAM_STABILITY")))
	if err != nil || d < 100*time.Millisecond || d > 5*time.Second {
		return 200 * time.Millisecond
	}
	return d
}

// 页面上的进度提示可能停留很久才被替换。暂缓发送，正常结束时仍保留原文中的省略号。
func browserProgress(text string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	first = strings.TrimSpace(first)
	return strings.HasSuffix(first, "...") || strings.HasSuffix(first, "…") || strings.HasSuffix(first, "。。。")
}

// 仅在短文本已经构成明确答案时放行全段，普通片段仍需新的快照确认。
func browserAtomicAnswer(text string) bool {
	if len(text) == 0 || len(text) > 20 {
		return false
	}
	switch strings.ToLower(text) {
	case "ok", "yes", "no", "true", "false", "是", "否":
		return true
	}
	for i, c := range text {
		if i == 0 && c == '-' && len(text) > 1 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// 按字符预留可改写尾部，返回 UTF-8 字节边界。
func browserPrefix(text string) int {
	if browserAtomicAnswer(text) {
		return len(text)
	}
	n := utf8.RuneCountInString(text)
	keep := min(128, max(32, n/8))
	if n <= keep {
		return 0
	}
	end := len(text)
	for range keep {
		_, size := utf8.DecodeLastRuneInString(text[:end])
		end -= size
	}
	return end
}

func shortBrowserPrefix(previous, suffix string) bool {
	if utf8.RuneCountInString(previous) < 3 || suffix == "" || browserProgress(previous) {
		return false
	}
	word, _, _ := strings.Cut(strings.ToLower(previous), " ")
	if strings.HasSuffix(word, "ing") || strings.HasPrefix(previous, "正在") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(suffix)
	return strings.ContainsRune(" ，。！？：；,!?;:\n", r)
}

// 企业版渲染代码块后，innerText 会把语言和两个图标名拼到参数前面。
// 仅移除调用参数开头完整匹配的控件，保留普通正文、代码示例和围栏内的原始值。
var browserArgHeader = regexp.MustCompile(`(\[Arg:[^\]\r\n]+\][ \t\n]*)(?:纯文本|純文字|Plain text|Plaintext)\nnotes\ncontent_copy\n`)

func browserToolSnapshot(text string) string {
	if !strings.Contains(text, "\nnotes\ncontent_copy\n") || !strings.Contains(text, "[Call:") {
		return text
	}
	var b strings.Builder
	last := 0
	for _, m := range browserArgHeader.FindAllStringSubmatchIndex(text, -1) {
		prefix := text[:m[0]]
		if strings.LastIndex(prefix, "[Call:") <= strings.LastIndex(prefix, "[/Call]") || InFencedCode(text, m[0]) {
			continue
		}
		b.WriteString(text[last:m[3]])
		last = m[1]
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

type browserChatFunc func(context.Context, func(string) error) error

func stableBrowserChat(ctx context.Context, chat browserChatFunc, emit func(string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	snapshots := make(chan string)
	var chatErr error
	go func() {
		defer close(snapshots)
		chatErr = chat(ctx, func(text string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case snapshots <- text:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	// 只在调用方协程中输出。下游中断时先结束浏览器请求，再释放账号。
	defer func() {
		cancel()
		for range snapshots {
		}
	}()
	delay := browserStability()
	var timer *time.Timer
	var tick <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var latest, sent string
	var candidate int
	var finalOnly bool
	arm := func() {
		if tick != nil || finalOnly || candidate <= len(sent) {
			return
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		tick = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text, ok := <-snapshots:
			if !ok {
				if chatErr != nil {
					return chatErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				// 用最终快照收尾。已发送的部分若确实被改写，仍交由原投影逻辑对齐或报错。
				if latest == sent {
					return nil
				}
				return emit(latest)
			}
			if text == latest {
				continue
			}
			previous := latest
			latest = text
			if finalOnly {
				continue
			}
			shared := commonPrefix(previous, text)
			// 提示换成正文时重新计时。正文大幅改写或覆盖已发内容时，等待最终快照。
			if shared < len(sent) || (sent == "" && len(previous) > 0 && shared < len(previous)/2 && !browserProgress(previous)) {
				finalOnly = true
				tick = nil
				continue
			}
			if sent == "" && browserProgress(text) {
				candidate = 0
				tick = nil
				continue
			}
			end := browserPrefix(text)
			// 短快照只提前发出下一次追加确认过的词组。保留省略号和进行中的进度提示。
			if end == 0 && shared == len(previous) && shortBrowserPrefix(previous, text[shared:]) {
				end = shared
			}
			if tick != nil {
				candidate = min(candidate, shared, end)
				if candidate > len(sent) {
					continue
				}
				tick = nil
			}
			candidate = end
			arm()
		case <-tick:
			tick = nil
			if err := ctx.Err(); err != nil {
				return err
			}
			if candidate > len(sent) {
				sent = latest[:candidate]
				if err := emit(sent); err != nil {
					return err
				}
			}
			candidate = browserPrefix(latest)
			arm()
		}
	}
}
