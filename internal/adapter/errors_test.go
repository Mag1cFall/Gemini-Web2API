package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

// TestNonStreamServerErrorsUseEnglishPrefix 验证三个非流式错误写入器在 5xx 时与流式一致加上英文开头，4xx 不加
func TestNonStreamServerErrorsUseEnglishPrefix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reason := "Gemini Web 本轮回答在官网侧失败 (1152)"
	writers := map[string]func(*gin.Context, int, string){
		"openai": func(c *gin.Context, status int, msg string) { writeOpenAIError(c, status, "upstream_error", msg) },
		"anthropic": func(c *gin.Context, status int, msg string) {
			writeClaudeError(c, status, claudeErrorType(status), msg)
		},
		"gemini": func(c *gin.Context, status int, msg string) {
			writeGeminiError(c, status, geminiStatusName(status), msg)
		},
	}
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusBadGateway, "Internal server error: " + reason},
		{http.StatusInternalServerError, "Internal server error: " + reason},
		{http.StatusServiceUnavailable, "Service unavailable: " + reason},
		{http.StatusGatewayTimeout, "Request timed out: " + reason},
		{http.StatusBadRequest, reason},
		{http.StatusTooManyRequests, reason},
	}

	extractMessage := func(t *testing.T, body []byte) string {
		t.Helper()
		var parsed struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("decode error body %s: %v", body, err)
		}
		return parsed.Error.Message
	}

	for name, write := range writers {
		for _, tc := range cases {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			write(c, tc.status, reason)
			got := extractMessage(t, recorder.Body.Bytes())
			if got != tc.want {
				t.Fatalf("%s %d message = %q, want %q", name, tc.status, got, tc.want)
			}
			// 与流式 streamFailure 输出正文一致
			if tc.status >= 500 {
				streamErr := streamFailure(c, &gemini.ProtocolError{HTTPStatus: tc.status, Message: reason})
				if streamErr.Error() != got {
					t.Fatalf("%s %d non-stream=%q != stream=%q", name, tc.status, got, streamErr.Error())
				}
			}
		}
	}
}
