package desktop

import (
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

// isBenignWindowStderr 报告一行窗口子进程标准错误是否为 Wails/WebView2 正常启停信息
func isBenignWindowStderr(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	return strings.Contains(trimmed, "[WebView2] Environment created successfully") ||
		strings.Contains(trimmed, "[WebView2] Focus failed:")
}

// windowExitReasons 把窗口子进程上报的内部退出标识译为日志可读原因
var windowExitReasons = map[string]string{
	"window_closed":            "窗口已关闭",
	"parent_quit":              "服务关闭窗口",
	"parent_quit_before_ready": "窗口未就绪时服务关闭",
	"stdin_eof":                "控制管道已关闭",
	"stdin_eof_before_ready":   "窗口未就绪时控制管道关闭",
	"stdin_eof_init":           "启动前控制管道关闭",
	"invalid_init":             "窗口配置无效",
	"run_return":               "窗口消息循环结束",
	"unknown":                  "未知",
}

// describeWindowExitReason 返回窗口退出原因的可读文案
func describeWindowExitReason(code string) string {
	if label, ok := windowExitReasons[code]; ok {
		return label
	}
	return code
}

// logWindowExit 在窗口子进程退出后按退出状态与已知原因记录服务日志，退出码 0 同样写入原因行
func logWindowExit(waitErr error, closing, quitting, loggedErr bool, exitReason, stderrSummary string) {
	if waitErr != nil {
		if quitting || loggedErr {
			return
		}
		fields := []any{"错误", waitErr}
		if exitReason != "" {
			fields = append(fields, "原因", describeWindowExitReason(exitReason))
		}
		if stderrSummary != "" {
			fields = append(fields, "输出", stderrSummary)
		}
		logging.Error(logging.SourceService, "桌面窗口异常退出", fields...)
		return
	}
	reason := exitReason
	if reason == "" {
		switch {
		case closing:
			reason = "window_closed"
		case quitting:
			reason = "parent_quit"
		default:
			reason = "unknown"
		}
	}
	label := describeWindowExitReason(reason)
	if closing || quitting {
		logging.Info(logging.SourceService, "桌面窗口已退出", "原因", label)
		return
	}
	fields := []any{"退出码", 0, "原因", label}
	if stderrSummary != "" {
		fields = append(fields, "输出", stderrSummary)
	}
	logging.Warn(logging.SourceService, "桌面窗口意外退出", fields...)
}
