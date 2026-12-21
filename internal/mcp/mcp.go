// Package mcp 在 /mcp 以 MCP Streamable HTTP 提供联网搜索、生图、音乐、视频与 Deep Research 工具，工具调用转为本服务公开 API 的进程内请求
package mcp

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/jsonrpc"
	"github.com/gin-gonic/gin"
)

// protocolVersions 是支持的 MCP 协议版本，第一个为最新版本
var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

type request = jsonrpc.Request
type response = jsonrpc.Response
type rpcError = jsonrpc.Error

// server 处理 MCP 请求，工具经 api 调用本服务的公开 API
type server struct {
	api     http.Handler
	pool    *balancer.AccountPool
	version string
}

// Handler 返回 /mcp 的处理函数：POST 接收 JSON-RPC 消息或批量消息并以 application/json 应答，带 progressToken 的 Deep Research 工具调用以 text/event-stream 应答并推送进度，只有通知与响应时返回 202，GET 与 DELETE 返回 405（不提供独立的服务端推送流与会话）
func Handler(api http.Handler, pool *balancer.AccountPool, version string) gin.HandlerFunc {
	s := &server{api: api, pool: pool, version: version}
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost {
			c.Header("Allow", http.MethodPost)
			c.Status(http.StatusMethodNotAllowed)
			return
		}
		messages, isBatch, decErr := jsonrpc.DecodeBody(c.Request.Body)
		if decErr != nil {
			c.JSON(http.StatusBadRequest, response{JSONRPC: "2.0", Error: decErr})
			return
		}
		if isBatch {
			var replies []response
			for index := range messages {
				if reply := s.dispatch(c, &messages[index]); reply != nil {
					replies = append(replies, *reply)
				}
			}
			if len(replies) == 0 {
				c.Status(http.StatusAccepted)
				return
			}
			c.JSON(http.StatusOK, replies)
			return
		}
		message := messages[0]
		if s.streamResearch(c, &message) {
			return
		}
		reply := s.dispatch(c, &message)
		if reply == nil {
			c.Status(http.StatusAccepted)
			return
		}
		c.JSON(http.StatusOK, reply)
	}
}

// dispatch 处理一条消息，通知与客户端发来的响应返回 nil
func (s *server) dispatch(c *gin.Context, message *request) *response {
	if message.IsNotification() {
		return nil
	}
	reply := &response{JSONRPC: "2.0", ID: message.ID}
	switch message.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(message.Params, &params)
		version := protocolVersions[0]
		if slices.Contains(protocolVersions, params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		reply.Result = gin.H{
			"protocolVersion": version,
			"capabilities":    gin.H{"tools": gin.H{"listChanged": false}},
			"serverInfo":      gin.H{"name": "gemini-web2api", "title": "Gemini-Web2API", "version": s.version},
		}
	case "ping":
		reply.Result = gin.H{}
	case "tools/list":
		reply.Result = gin.H{"tools": s.tools()}
	case "tools/call":
		var params struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(message.Params, &params); err != nil {
			reply.Error = &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
			break
		}
		tool, ok := toolByName(params.Name)
		if !ok {
			reply.Error = &rpcError{Code: -32602, Message: "unknown tool: " + params.Name}
			break
		}
		reply.Result = tool.call(s, c, arguments(params.Arguments))
	default:
		reply.Error = &rpcError{Code: -32601, Message: "method not found: " + message.Method}
	}
	return reply
}
