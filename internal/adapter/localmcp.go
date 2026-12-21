package adapter

import (
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

func isLocalMCPModel(modelName string) bool {
	return strings.HasSuffix(gemini.NormalizeModelID(config.MapModel(modelName)), gemini.LocalModelSuffix)
}

type localMCPCallHooks struct {
	begin      func(accountID string) string
	toolCalled func(reqID string) bool
	finish     func(reqID string) ([]gemini.MCPToolCall, bool)
}

var localMCPCalls atomic.Pointer[localMCPCallHooks]

// SetLocalMCPCalls 登记按账号归属开启、查询与一次性收割本机 MCP 工具调用的回调
func SetLocalMCPCalls(begin func(accountID string) string, toolCalled func(reqID string) bool, finish func(reqID string) ([]gemini.MCPToolCall, bool)) {
	localMCPCalls.Store(&localMCPCallHooks{begin: begin, toolCalled: toolCalled, finish: finish})
}

func beginLocalMCPRequest(accountID string) string {
	if h := localMCPCalls.Load(); h != nil && h.begin != nil {
		return h.begin(accountID)
	}
	return ""
}

func localMCPToolCalled(reqID string) bool {
	if h := localMCPCalls.Load(); h != nil && h.toolCalled != nil {
		return h.toolCalled(reqID)
	}
	return false
}

func finishLocalMCPRequest(reqID string) ([]gemini.MCPToolCall, bool) {
	if h := localMCPCalls.Load(); h != nil && h.finish != nil {
		return h.finish(reqID)
	}
	return nil, false
}

// responsesMCPCallItems 把本机 MCP 调用转换为 OpenAI Responses 官方 mcp_call 输出项
func responsesMCPCallItems(calls []gemini.MCPToolCall) []gin.H {
	items := make([]gin.H, 0, len(calls))
	for _, call := range calls {
		args := call.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		var errVal any
		var outVal any
		if call.IsError {
			errVal = call.Output
		} else {
			outVal = call.Output
		}
		items = append(items, gin.H{
			"id":                  call.ID,
			"type":                "mcp_call",
			"approval_request_id": nil,
			"arguments":           args,
			"error":               errVal,
			"name":                call.Name,
			"output":              outVal,
			"server_label":        call.ServerLabel,
		})
	}
	return items
}

// claudeMCPCallInput 解析本机 MCP 调用的 JSON 参数对象，供 Anthropic mcp_tool_use.input 使用
func claudeMCPCallInput(raw string) map[string]interface{} {
	input := map[string]interface{}{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &input)
	}
	return input
}

// claudeMCPResultContent 构造 Anthropic mcp_tool_result.content 数组
func claudeMCPResultContent(output string) json.RawMessage {
	data, _ := json.Marshal([]gin.H{{"type": "text", "text": output}})
	return data
}
