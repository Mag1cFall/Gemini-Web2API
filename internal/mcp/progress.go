package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// researchProgressInterval 是带 progressToken 的 Deep Research 工具调用查询报告状态并推送进度的间隔
var researchProgressInterval = 10 * time.Second

// notification 是 JSON-RPC 2.0 通知
type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// streamResearch 处理带 _meta.progressToken 的 start_deep_research 与 get_deep_research 调用：以 text/event-stream 应答，报告进行中时每隔 researchProgressInterval 推送一条 notifications/progress，结束时发出带报告的工具结果；其余消息返回 false
func (s *server) streamResearch(c *gin.Context, message *request) bool {
	if len(message.ID) == 0 || message.Method != "tools/call" {
		return false
	}
	var params struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if json.Unmarshal(message.Params, &params) != nil || len(params.Meta.ProgressToken) == 0 || params.Name != "start_deep_research" && params.Name != "get_deep_research" {
		return false
	}
	tool, _ := toolByName(params.Name)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	send := func(value any) {
		encoded, _ := json.Marshal(value)
		fmt.Fprintf(c.Writer, "event: message\ndata: %s\n\n", encoded)
		c.Writer.Flush()
	}
	started := time.Now()
	result := tool.call(s, c, arguments(params.Arguments))
	for progress := 1; ; progress++ {
		summary, _ := result["structuredContent"].(gin.H)
		status, _ := summary["status"].(string)
		id, _ := summary["id"].(string)
		if status != "queued" && status != "in_progress" {
			break
		}
		message := fmt.Sprintf("Deep Research %s, %s elapsed", status, time.Since(started).Round(time.Second))
		if id != "" {
			message = fmt.Sprintf("Deep Research %s (id: %s), %s elapsed", status, id, time.Since(started).Round(time.Second))
		}
		send(notification{JSONRPC: "2.0", Method: "notifications/progress", Params: gin.H{
			"progressToken": params.Meta.ProgressToken, "progress": progress,
			"message": message,
		}})
		select {
		case <-c.Request.Context().Done():
			return true
		case <-time.After(researchProgressInterval):
		}
		encoded, _ := json.Marshal(id)
		result = researchStatus(s, c, arguments{"id": encoded})
	}
	send(response{JSONRPC: "2.0", ID: message.ID, Result: result})
	return true
}
