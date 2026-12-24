// Package jsonrpc 提供 Streamable HTTP MCP 服务端共用的 JSON-RPC 2.0 消息类型与解析
package jsonrpc

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// MaxBodyBytes 是单次 JSON-RPC 请求体的大小上限
const MaxBodyBytes = 64 << 20

// Request 是 JSON-RPC 2.0 请求或通知
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response 是 JSON-RPC 2.0 响应
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error 是 JSON-RPC 错误对象
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// IsNotification 报告消息是否为不需要应答的通知或客户端响应
func (r *Request) IsNotification() bool {
	trimmed := bytes.TrimSpace(r.ID)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || r.Method == ""
}

// DecodeBody 读取并解析单条或批量 JSON-RPC 请求，返回消息列表与是否为批量请求
func DecodeBody(body io.Reader) ([]Request, bool, *Error) {
	raw, err := io.ReadAll(io.LimitReader(body, MaxBodyBytes))
	if err != nil {
		return nil, false, &Error{Code: -32700, Message: err.Error()}
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		var batch []Request
		if err := json.Unmarshal(raw, &batch); err != nil || len(batch) == 0 {
			return nil, true, &Error{Code: -32700, Message: "invalid JSON-RPC batch"}
		}
		return batch, true, nil
	}
	var msg Request
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, false, &Error{Code: -32700, Message: "invalid JSON-RPC message"}
	}
	return []Request{msg}, false, nil
}

// WriteJSON 以 application/json 写出响应
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
