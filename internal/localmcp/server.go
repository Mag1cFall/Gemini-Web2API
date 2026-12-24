package localmcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/jsonrpc"
)

const (
	// maxCallHistory 是内存中保留的最近调用记录条数上限
	maxCallHistory = 200
	// userDeniedMessage 是确认档用户拒绝或超时返回给模型的工具错误正文
	userDeniedMessage = "用户拒绝了这次操作"
)

// protocolVersions 是本机 MCP 支持的协议版本，首项为官网当前使用的最新版本
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// serveHTTP 按官网 Custom MCP 实际握手顺序处理 Streamable HTTP 请求：校验路径密钥段、屏蔽 /.well-known/*、对 GET/DELETE 返回 405 Allow: POST、对 POST 分发 JSON-RPC 2.0
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	header.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	accountID, ok := s.matchAccountPath(r.URL.Path)
	if !ok {
		jsonrpc.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "path": r.URL.Path})
		return
	}

	if r.Method != http.MethodPost {
		header.Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	messages, isBatch, decErr := jsonrpc.DecodeBody(r.Body)
	if decErr != nil {
		jsonrpc.WriteJSON(w, http.StatusBadRequest, jsonrpc.Response{JSONRPC: "2.0", Error: decErr})
		return
	}
	if isBatch {
		var replies []jsonrpc.Response
		for i := range messages {
			if reply := s.dispatch(r.Context(), accountID, &messages[i]); reply != nil {
				replies = append(replies, *reply)
			}
		}
		if len(replies) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		jsonrpc.WriteJSON(w, http.StatusOK, replies)
		return
	}

	reply := s.dispatch(r.Context(), accountID, &messages[0])
	if reply == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	jsonrpc.WriteJSON(w, http.StatusOK, reply)
}

// matchAccountPath 校验请求路径末尾两段是否匹配服务密钥与已登记的账号令牌，并拒绝 /.well-known/* 探测路径
func (s *Server) matchAccountPath(rawPath string) (string, bool) {
	if strings.HasPrefix(rawPath, "/.well-known/") || rawPath == "/.well-known" {
		return "", false
	}
	trimmed := strings.Trim(rawPath, "/")
	if trimmed == "" {
		return "", false
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 {
		return "", false
	}
	secretSeg := parts[len(parts)-2]
	tokenSeg := parts[len(parts)-1]
	if subtle.ConstantTimeCompare([]byte(secretSeg), []byte(s.secret)) != 1 {
		return "", false
	}
	return s.tracker.MatchRoute(tokenSeg)
}

func (s *Server) dispatch(ctx context.Context, accountID string, msg *jsonrpc.Request) *jsonrpc.Response {
	if msg.IsNotification() {
		return nil
	}
	reply := &jsonrpc.Response{JSONRPC: "2.0", ID: msg.ID}
	switch msg.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		version := protocolVersions[0]
		if slices.Contains(protocolVersions, params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		reply.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "gemini-web2api-local", "title": "Local Workspace", "version": "1.0.0"},
		}
	case "ping":
		reply.Result = map[string]any{}
	case "tools/list":
		reply.Result = map[string]any{"tools": s.mcpToolList()}
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			reply.Error = &jsonrpc.Error{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
			break
		}
		def, ok := s.findTool(params.Name)
		if !ok {
			reply.Error = &jsonrpc.Error{Code: -32602, Message: "unknown tool: " + params.Name}
			break
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		reply.Result = s.executeTool(ctx, accountID, def, params.Arguments)
	default:
		reply.Error = &jsonrpc.Error{Code: -32601, Message: "method not found: " + msg.Method}
	}
	return reply
}

func (s *Server) mcpToolList() []map[string]any {
	defs := s.activeToolDefs()
	list := make([]map[string]any, 0, len(defs))
	for _, def := range defs {
		list = append(list, map[string]any{
			"name":        def.Name,
			"title":       def.Title,
			"description": def.Description,
			"inputSchema": def.inputSchema,
			"annotations": map[string]any{
				"title":           def.Title,
				"readOnlyHint":    def.ReadOnly,
				"destructiveHint": def.destructiveHint,
				"idempotentHint":  def.idempotentHint,
				"openWorldHint":   def.openWorldHint,
			},
		})
	}
	return list
}

func (s *Server) executeTool(ctx context.Context, accountID string, def toolDef, args map[string]any) map[string]any {
	started := time.Now()
	id := newCallID()
	summary := def.summarize(args)
	encodedArgs, _ := json.Marshal(args)
	argsJSON := string(encodedArgs)
	if argsJSON == "" || argsJSON == "null" {
		argsJSON = "{}"
	}
	reqID := s.tracker.markToolCalled(accountID)

	finish := func(status, output, errMsg string) map[string]any {
		isErr := status != CallStatusOK
		s.recordCallDetail(CallDetail{
			AccountID:  accountID,
			RequestID:  reqID,
			ID:         id,
			Tool:       def.Name,
			Arguments:  argsJSON,
			Output:     output,
			IsError:    isErr,
			Status:     status,
			Error:      errMsg,
			StartedAt:  started,
			DurationMS: time.Since(started).Milliseconds(),
		}, summary)
		if isErr {
			return mcpToolError(output)
		}
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": output}},
		}
	}

	var parsed any
	var approvalArgs map[string]any
	if def.prepare != nil {
		var err error
		parsed, approvalArgs, err = def.prepare(args)
		if err != nil {
			return finish(CallStatusError, err.Error(), err.Error())
		}
	}

	if !def.ReadOnly && s.cfg.Mode == ModeConfirm {
		status, errMsg := s.waitApproval(ctx, Approval{
			ID:        id,
			Tool:      def.Name,
			Summary:   summary,
			Arguments: approvalArgs,
			CreatedAt: started,
		})
		if status != "" {
			return finish(status, errMsg, errMsg)
		}
	}

	sb, err := openSandbox(s.cfg.Dir)
	if err != nil {
		return finish(CallStatusError, err.Error(), err.Error())
	}
	defer sb.Close()

	output, err := def.run(ctx, sb, args, parsed)
	if err != nil {
		return finish(CallStatusError, err.Error(), err.Error())
	}
	return finish(CallStatusOK, output, "")
}

// waitApproval 在确认档挂起写操作直到用户 Resolve、超时或请求取消；返回空状态表示已批准
func (s *Server) waitApproval(ctx context.Context, info Approval) (string, string) {
	ch := make(chan bool, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return CallStatusDenied, userDeniedMessage
	}
	timeout := s.approvalTimeout
	s.pending[info.ID] = &pendingApproval{info: info, ch: ch}
	s.order = append(s.order, info.ID)
	s.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case allowed := <-ch:
		if allowed {
			return "", ""
		}
		return CallStatusDenied, userDeniedMessage
	case <-timer.C:
		s.dropPending(info.ID)
		return CallStatusTimeout, userDeniedMessage
	case <-ctx.Done():
		s.dropPending(info.ID)
		return CallStatusDenied, userDeniedMessage
	}
}

func (s *Server) dropPending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[id]; ok {
		delete(s.pending, id)
		s.removeOrderLocked(id)
	}
}

func (s *Server) recordCallDetail(detail CallDetail, summary string) {
	s.tracker.recordCall(detail, summary)
}

func mcpToolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}
}

func newCallID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "call_" + hex.EncodeToString(raw[:])
}
