package adapter

import (
	"bytes"
	"compress/gzip"
	"crypto/subtle"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
)

// CORSMiddleware 允许任意网页跨域调用公开 API，预检回显请求的请求头并暴露全部响应头，管理端 /api 不允许跨域
func CORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Next()
			return
		}
		header := c.Writer.Header()
		header.Set("Access-Control-Allow-Origin", "*")
		header.Set("Access-Control-Expose-Headers", "*")
		header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if requested := c.GetHeader("Access-Control-Request-Headers"); requested != "" {
			header.Set("Access-Control-Allow-Headers", requested)
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// authFailedKey 是标记请求鉴权失败的 gin 上下文键
const authFailedKey = "gw.auth_failed"

// AuthMiddleware 校验服务公开 API key，apiKey 返回当前生效的密钥，多个 key 以逗号分隔，任一匹配即通过，账号池按匹配的 key 绑定的账号选号；未设密钥时拒绝 null 来源与非本机网页发起的请求，以 IP 地址打开的本服务页面照常访问，断点续传的后续请求凭 upload_id 授权
func AuthMiddleware(apiKey func() string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if (c.Request.URL.Path == "/upload/v1beta/files" || c.Request.URL.Path == "/upload/v1/files") && geminiUploadExists(c.Query("upload_id")) {
			c.Next()
			return
		}
		keys := config.SplitList(apiKey())
		if len(keys) == 0 {
			if foreignWebOrigin(c.GetHeader("Origin"), c.Request.Host) {
				writeAuthError(c, false)
				c.Abort()
				return
			}
			c.Next()
			return
		}
		provided, matched := apiKeyMatches(c, keys)
		if matched == "" {
			writeAuthError(c, provided)
			c.Abort()
			return
		}
		logging.FromContext(c.Request.Context()).SetAPIKey(logging.APIKeyID(matched), logging.MaskAPIKey(matched))
		c.Request = c.Request.WithContext(balancer.ContextWithAPIKey(c.Request.Context(), matched))
		c.Next()
	}
}

// accountHeader 是按请求指定处理账号的请求头，值为账号 ID
const accountHeader = "X-Gemini-Web2API-Account"

// AccountMiddleware 读取指定处理账号的请求头：账号不存在返回 400，不在 API key 绑定的账号中返回 403，其余请求只由该账号处理
func AccountMiddleware(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		accountID := strings.TrimSpace(c.GetHeader(accountHeader))
		if accountID == "" {
			c.Next()
			return
		}
		exists, allowed := pool.AccountAllowed(c.Request.Context(), accountID)
		switch {
		case !exists:
			writeProtocolError(c, http.StatusBadRequest, fmt.Sprintf("%s 指定的账号 %q 不存在", accountHeader, accountID))
			c.Abort()
			return
		case !allowed:
			writeProtocolError(c, http.StatusForbidden, fmt.Sprintf("%s 指定的账号 %q 不在当前 API key 可用的账号中", accountHeader, accountID))
			c.Abort()
			return
		}
		c.Request = c.Request.WithContext(balancer.ContextWithAccount(c.Request.Context(), accountID))
		c.Next()
	}
}

// DecompressMiddleware 按 Content-Encoding 解压 gzip 与 zstd 请求体，解压在处理函数读取请求体时同步进行，请求体上限作用于解压后的字节，请求结束时关闭解压器
func DecompressMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		encoding := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Encoding")))
		if encoding == "" || encoding == "identity" {
			c.Next()
			return
		}
		var body io.ReadCloser
		switch encoding {
		case "gzip", "x-gzip":
			reader, err := gzip.NewReader(c.Request.Body)
			if err != nil {
				writeProtocolError(c, http.StatusBadRequest, fmt.Sprintf("请求体不是有效的 %s 数据：%v", encoding, err))
				c.Abort()
				return
			}
			body = reader
		case "zstd":
			decoder, err := zstd.NewReader(c.Request.Body, zstd.WithDecoderConcurrency(1))
			if err != nil {
				writeProtocolError(c, http.StatusBadRequest, fmt.Sprintf("请求体不是有效的 %s 数据：%v", encoding, err))
				c.Abort()
				return
			}
			body = decoder.IOReadCloser()
		default:
			writeProtocolError(c, http.StatusUnsupportedMediaType, fmt.Sprintf("不支持请求体压缩格式 %q，可用 gzip 或 zstd", encoding))
			c.Abort()
			return
		}
		defer body.Close()
		c.Request.Body = body
		c.Request.Header.Del("Content-Encoding")
		c.Request.ContentLength = -1
		c.Next()
	}
}

// writeProtocolError 按请求所属协议写出错误
func writeProtocolError(c *gin.Context, status int, message string) {
	switch {
	case IsGeminiRequest(c):
		writeGeminiError(c, status, geminiStatusName(status), message)
	case strings.HasPrefix(c.Request.URL.Path, "/v1/messages") || c.GetHeader("anthropic-version") != "":
		writeClaudeError(c, status, claudeErrorType(status), message)
	default:
		writeOpenAIError(c, status, "invalid_request", message)
	}
}

// apiKeyMatches 报告请求是否带了 API key，并返回查询参数或请求头中与配置相同的 key，没有时为空串
func apiKeyMatches(c *gin.Context, keys []string) (bool, string) {
	bearer := ""
	if scheme, value, ok := strings.Cut(strings.TrimSpace(c.GetHeader("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
		bearer = value
	}
	provided := false
	for _, candidate := range []string{c.Query("key"), c.GetHeader("x-goog-api-key"), c.GetHeader("x-api-key"), bearer} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		provided = true
		for _, key := range keys {
			if subtle.ConstantTimeCompare([]byte(candidate), []byte(key)) == 1 {
				return true, key
			}
		}
	}
	return provided, ""
}

// foreignWebOrigin 报告 Origin 为 null，或是非本机且不是以 IP 地址打开的本服务页面的 http、https 网页，没有 Origin 的客户端与其他 scheme 不算
func foreignWebOrigin(value string, host string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	origin, err := url.Parse(value)
	if err != nil || value == "null" {
		return true
	}
	return (origin.Scheme == "http" || origin.Scheme == "https") && !LoopbackHost(origin.Host) && !sameAddressHost(origin.Host, host)
}

// sameAddressHost 报告 Origin 主机与请求 Host 相同且是 IP 地址，域名同源可能来自 DNS 重绑定
func sameAddressHost(origin string, host string) bool {
	if !strings.EqualFold(origin, host) {
		return false
	}
	if hostname, _, err := net.SplitHostPort(origin); err == nil {
		origin = hostname
	}
	return net.ParseIP(strings.Trim(origin, "[]")) != nil
}

// LoopbackHost 报告 Host 或 Origin 主机名为 localhost 或回环地址
func LoopbackHost(host string) bool {
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		host = hostname
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RequestMiddleware 为公开 API 请求分配 ID、跟踪生成请求的阶段，结束时输出结果并把生成请求写入账本
func RequestMiddleware(store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		started := time.Now()
		request, ctx := logging.NewRequest(c.Request.Context(), c.Request.Method, c.Request.URL.Path, c.ClientIP())
		c.Request = c.Request.WithContext(ctx)
		c.Header("X-Request-ID", request.ID())
		var capture *bodyCapture
		if store.BodyCapture() {
			capture = captureBodies(c)
		}
		c.Next()
		status := c.Writer.Status()
		info := request.Finish(status, ctx.Err() != nil)
		if request.Begun() {
			store.Record(info, capture.body())
			return
		}
		target := c.Request.Method + " " + c.Request.URL.Path
		switch {
		case c.GetBool(authFailedKey):
			logging.Warn(logging.SourceRequest, "鉴权失败", "", target, "IP", c.ClientIP())
		case status == http.StatusNotFound && c.FullPath() == "":
			logging.Warn(logging.SourceRequest, "未知路由", "", target, "IP", c.ClientIP())
		case status >= 400:
			logging.Warn(logging.SourceRequest, "请求被拒绝", "", target, "", status, "", info.Error)
		default:
			logging.Debug(logging.SourceRequest, "访问", "", target, "", status, "", time.Since(started))
		}
	}
}

// bodyCapture 保存请求与响应正文的前 requestdb.BodyLimit 字节与原始字节数
type bodyCapture struct {
	gin.ResponseWriter
	request  limitedBuffer
	response limitedBuffer
}

// limitedBuffer 只保留前 requestdb.BodyLimit 字节并统计总字节数
type limitedBuffer struct {
	data  bytes.Buffer
	total int64
}

func (buffer *limitedBuffer) Write(data []byte) (int, error) {
	buffer.total += int64(len(data))
	if room := requestdb.BodyLimit - buffer.data.Len(); room > 0 {
		buffer.data.Write(data[:min(len(data), room)])
	}
	return len(data), nil
}

// captureBodies 在请求体被读取与响应写出时同步记录正文
func captureBodies(c *gin.Context) *bodyCapture {
	capture := &bodyCapture{ResponseWriter: c.Writer}
	c.Request.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(c.Request.Body, &capture.request), c.Request.Body}
	c.Writer = capture
	return capture
}

func (capture *bodyCapture) Write(data []byte) (int, error) {
	_, _ = capture.response.Write(data)
	return capture.ResponseWriter.Write(data)
}

func (capture *bodyCapture) WriteString(data string) (int, error) {
	_, _ = capture.response.Write([]byte(data))
	return capture.ResponseWriter.WriteString(data)
}

// body 返回捕获的正文，未捕获时为 nil
func (capture *bodyCapture) body() *requestdb.Body {
	if capture == nil {
		return nil
	}
	return &requestdb.Body{
		Request: capture.request.data.Bytes(), RequestSize: capture.request.total,
		Response: capture.response.data.Bytes(), ResponseSize: capture.response.total,
	}
}

// thinkingLevelNames 返回模型可选思考强度的小写名称
func thinkingLevelNames(levels []gemini.ThinkingLevel) []string {
	names := make([]string, 0, len(levels))
	for _, level := range levels {
		names = append(names, level.String())
	}
	return names
}

// IsGeminiRequest 判断请求是否属于 Gemini 协议，/v1 上的请求以模型方法路径、x-goog-api-key 头识别，与 OpenAI 共用的模型与文件查询路由上另以不带 Authorization 与 anthropic-version 头的 key 查询参数识别
func IsGeminiRequest(c *gin.Context) bool {
	path := c.Request.URL.Path
	return strings.HasPrefix(path, "/v1beta/") || strings.HasPrefix(path, "/upload/") || strings.HasPrefix(path, "/ws/google.ai.generativelanguage.") ||
		strings.HasPrefix(path, "/v1/models/") && strings.Contains(path, ":") || strings.HasPrefix(path, "/v1/interactions") || strings.HasPrefix(path, "/v1/cachedContents") ||
		c.GetHeader("x-goog-api-key") != "" || c.Query("key") != "" && c.GetHeader("Authorization") == "" && c.GetHeader("anthropic-version") == "" && sharedGeminiRoute(c)
}

// sharedGeminiRoute 报告请求是否落在 Gemini 与 OpenAI 共用的路由：GET /v1/models、/v1/models/{id}、/v1/files、/v1/files/{id} 与 DELETE /v1/files/{id}
func sharedGeminiRoute(c *gin.Context) bool {
	path := c.Request.URL.Path
	switch c.Request.Method {
	case http.MethodGet:
		return path == "/v1/models" || strings.HasPrefix(path, "/v1/models/") || path == "/v1/files" || strings.HasPrefix(path, "/v1/files/") && strings.Count(path, "/") == 3
	case http.MethodDelete:
		return strings.HasPrefix(path, "/v1/files/") && strings.Count(path, "/") == 3
	}
	return false
}

// GeminiOr 在 Gemini 与 OpenAI 共用的路径上按请求协议选择处理函数
func GeminiOr(gemini, openAI gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if IsGeminiRequest(c) {
			gemini(c)
			return
		}
		openAI(c)
	}
}

// writeAuthError 按请求协议写与官方同形的鉴权错误，provided 表示请求带了 API key；Gemini 路由的无效 key 带 ErrorInfo 与 LocalizedMessage，不带 alt=sse 的 streamGenerateContent 外层为数组
func writeAuthError(c *gin.Context, provided bool) {
	c.Set(authFailedKey, true)
	path := c.Request.URL.Path
	var status int
	var message string
	var body gin.H
	switch {
	case IsGeminiRequest(c):
		if provided {
			status, message = http.StatusBadRequest, "API key not valid. Please pass a valid API key."
			body = gin.H{"error": gin.H{"code": status, "message": message, "status": "INVALID_ARGUMENT", "details": []gin.H{{
				"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "API_KEY_INVALID", "domain": "googleapis.com",
				"metadata": gin.H{"service": "generativelanguage.googleapis.com"},
			}, {"@type": "type.googleapis.com/google.rpc.LocalizedMessage", "locale": "en-US", "message": message}}}}
		} else {
			status, message = http.StatusForbidden, "Method doesn't allow unregistered callers (callers without established identity). Please use API Key or other form of API consumer identity to call this API."
			body = gin.H{"error": gin.H{"code": status, "message": message, "status": "PERMISSION_DENIED"}}
		}
	case strings.HasPrefix(path, "/v1/messages") || c.GetHeader("anthropic-version") != "":
		status, message = http.StatusUnauthorized, "x-api-key header is required"
		if provided {
			message = "invalid x-api-key"
		}
		body = gin.H{"type": "error", "error": gin.H{"type": "authentication_error", "message": message}}
	default:
		status, message = http.StatusUnauthorized, "You didn't provide an API key. You need to provide your API key in an Authorization header using Bearer auth (i.e. Authorization: Bearer YOUR_KEY)."
		var code any
		if provided {
			message, code = "Incorrect API key provided.", "invalid_api_key"
		}
		body = gin.H{"error": gin.H{"message": message, "type": "invalid_request_error", "param": nil, "code": code}}
	}
	logging.FromContext(c.Request.Context()).Fail(status, message)
	if strings.HasSuffix(path, ":streamGenerateContent") && c.Query("alt") != "sse" {
		c.JSON(status, []gin.H{body})
		return
	}
	c.JSON(status, body)
}
