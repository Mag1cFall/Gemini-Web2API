package desktop

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

func TestLogWindowExitAlwaysRecordsReasonOnZeroExit(t *testing.T) {
	var buf bytes.Buffer
	logging.Setup(logging.Options{Level: "info", Format: "text", Writer: &buf})

	logWindowExit(nil, true, false, false, "window_closed", "")
	out := buf.String()
	if !strings.Contains(out, "INFO") || !strings.Contains(out, "桌面窗口已退出") || !strings.Contains(out, "窗口已关闭") {
		t.Fatalf("expected INFO exit reason line, got: %s", out)
	}

	buf.Reset()
	logWindowExit(nil, false, false, false, "stdin_eof", "stderr line")
	out = buf.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "桌面窗口意外退出") || !strings.Contains(out, "退出码") || !strings.Contains(out, "控制管道已关闭") || !strings.Contains(out, "stderr line") {
		t.Fatalf("expected WARN unexpected exit-0 with reason and stderr, got: %s", out)
	}

	buf.Reset()
	logWindowExit(nil, false, false, false, "", "")
	out = buf.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "未知") {
		t.Fatalf("expected WARN with unknown reason, got: %s", out)
	}

	buf.Reset()
	logWindowExit(errors.New("exit status 0xc0000602"), false, false, false, "", "Chrome_WidgetWin_0")
	out = buf.String()
	if !strings.Contains(out, "ERROR") || !strings.Contains(out, "桌面窗口异常退出") || !strings.Contains(out, "0xc0000602") || !strings.Contains(out, "Chrome_WidgetWin_0") {
		t.Fatalf("expected ERROR with crash details, got: %s", out)
	}

	buf.Reset()
	logWindowExit(errors.New("killed"), false, true, false, "parent_quit", "")
	if buf.Len() != 0 {
		t.Fatalf("quitting non-zero exit should not log error, got: %s", buf.String())
	}
}
