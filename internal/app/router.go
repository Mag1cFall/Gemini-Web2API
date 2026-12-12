package app

import (
	"net/http"
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/adapter"
	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/mcp"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/Mag1cFall/Gemini-Web2API/internal/webui"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/gzhttp"
)

// Deps 是路由使用的运行期组件
type Deps struct {
	Pool  *balancer.AccountPool
	Store *requestdb.Store
	// APIKey 返回当前生效的公开 API key，多个 key 以逗号分隔
	APIKey func() string
	// Admin 为管理端组件，nil 时不注册 /api
	Admin *admin.Deps
}

// localProxies 是可以代客户端声明来源地址的对端：只有本机的反向代理转发的 X-Forwarded-For 计入客户端地址
var localProxies = []string{"127.0.0.1", "::1"}

// NewRouter 登记账本库并注册就绪检查与全部兼容 API
func NewRouter(deps Deps) *gin.Engine {
	pool := deps.Pool
	adapter.ConfigureStore(pool, deps.Store)
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	_ = router.SetTrustedProxies(localProxies)
	router.Use(gin.Recovery(), securityHeaders)

	router.GET("/readyz", func(c *gin.Context) {
		status := pool.Status()
		body := gin.H{"status": "ready", "accounts": status.Total, "available": status.Available, "version": Version()}
		if !status.Ready() {
			body["status"] = "unavailable"
			c.JSON(http.StatusServiceUnavailable, body)
			return
		}
		c.JSON(http.StatusOK, body)
	})

	api := router.Group("")
	api.Use(adapter.CORSMiddleware())
	api.Use(adapter.DecompressMiddleware())
	api.Use(adapter.RequestMiddleware(deps.Store))
	api.Use(adapter.AuthMiddleware(deps.APIKey))
	api.Use(adapter.AccountMiddleware(pool))
	api.POST("/v1/chat/completions", adapter.ChatCompletionHandler(pool))
	api.POST("/v1/responses", adapter.ResponsesHandler(pool, deps.Store))
	api.POST("/v1/images/generations", adapter.ImageGenerationHandler(pool))
	api.POST("/v1/images/edits", adapter.ImageEditHandler(pool))
	api.GET("/v1/models", adapter.GeminiOr(adapter.GeminiListModelsHandler(pool), adapter.ListModelsHandler(pool)))
	api.GET("/v1/models/:model", adapter.GeminiOr(adapter.GeminiGetModelHandler(pool), adapter.RetrieveModelHandler(pool)))
	api.POST("/v1/models/*action", adapter.GeminiRouterHandler(pool, deps.Store))
	api.POST("/v1/messages", adapter.ClaudeMessagesHandler(pool))
	api.POST("/v1/messages/count_tokens", adapter.ClaudeCountTokensHandler(pool))
	api.POST("/v1beta/models/*action", adapter.GeminiRouterHandler(pool, deps.Store))
	api.GET("/v1beta/models", adapter.GeminiListModelsHandler(pool))
	api.GET("/v1beta/models/:model", adapter.GeminiGetModelHandler(pool))
	for _, version := range []string{"/v1", "/v1beta"} {
		api.POST(version+"/interactions", adapter.InteractionsHandler(pool, deps.Store))
		api.GET(version+"/interactions/:interaction", adapter.InteractionRetrieveHandler(deps.Store))
		api.DELETE(version+"/interactions/:interaction", adapter.InteractionDeleteHandler(deps.Store))
		api.POST(version+"/interactions/:interaction/cancel", adapter.InteractionCancelHandler(deps.Store))
		api.POST(version+"/cachedContents", adapter.GeminiCacheCreateHandler(pool))
		api.GET(version+"/cachedContents", adapter.GeminiCacheListHandler())
		api.GET(version+"/cachedContents/:cache", adapter.GeminiCacheGetHandler())
		api.PATCH(version+"/cachedContents/:cache", adapter.GeminiCacheUpdateHandler())
		api.DELETE(version+"/cachedContents/:cache", adapter.GeminiCacheDeleteHandler())
	}
	api.GET("/v1/responses/:response", adapter.ResponseRetrieveHandler(deps.Store))
	api.DELETE("/v1/responses/:response", adapter.ResponseDeleteHandler(deps.Store))
	api.GET("/v1/responses/:response/input_items", adapter.ResponseInputItemsHandler(deps.Store))
	api.POST("/v1/responses/:response/cancel", adapter.ResponseCancelHandler(deps.Store))
	api.POST("/v1/responses/input_tokens", adapter.ResponsesInputTokensHandler(pool, deps.Store))
	api.POST("/v1/responses/compact", adapter.ResponsesCompactHandler(pool, deps.Store))
	api.POST("/v1/completions", adapter.CompletionHandler(pool))
	api.POST("/v1/files", adapter.FileUploadHandler(deps.Store))
	api.GET("/v1/files", adapter.GeminiOr(adapter.GeminiFileListHandler(deps.Store), adapter.FileListHandler(deps.Store)))
	api.GET("/v1/files/:file", adapter.GeminiOr(adapter.GeminiFileGetHandler(deps.Store), adapter.FileRetrieveHandler(deps.Store)))
	api.DELETE("/v1/files/:file", adapter.GeminiOr(adapter.GeminiFileDeleteHandler(deps.Store), adapter.FileDeleteHandler(deps.Store)))
	api.GET("/v1/files/:file/content", adapter.FileContentHandler(deps.Store))
	api.POST("/upload/v1/files", adapter.GeminiFileUploadHandler(deps.Store))
	api.PUT("/upload/v1/files", adapter.GeminiFileUploadHandler(deps.Store))
	api.POST("/upload/v1beta/files", adapter.GeminiFileUploadHandler(deps.Store))
	api.PUT("/upload/v1beta/files", adapter.GeminiFileUploadHandler(deps.Store))
	api.GET("/v1beta/files", adapter.GeminiFileListHandler(deps.Store))
	api.GET("/v1beta/files/:file", adapter.GeminiFileGetHandler(deps.Store))
	api.DELETE("/v1beta/files/:file", adapter.GeminiFileDeleteHandler(deps.Store))
	api.POST("/v1/videos", adapter.VideoCreateHandler(pool, deps.Store))
	api.GET("/v1/videos", adapter.VideoListHandler(deps.Store))
	api.GET("/v1/videos/:video", adapter.VideoRetrieveHandler(deps.Store))
	api.DELETE("/v1/videos/:video", adapter.VideoDeleteHandler(deps.Store))
	api.GET("/v1/videos/:video/content", adapter.VideoContentHandler(deps.Store))
	api.POST("/v1/videos/:video/remix", adapter.VideoRemixHandler(pool, deps.Store))
	api.POST("/v1/videos/extensions", adapter.VideoExtensionHandler(pool, deps.Store))
	api.GET("/v1beta/models/:model/operations/:operation", adapter.GeminiOperationHandler(deps.Store))
	api.GET("/v1beta/operations/:operation", adapter.GeminiOperationHandler(deps.Store))
	api.GET("/v1/models/:model/operations/:operation", adapter.GeminiOperationHandler(deps.Store))
	api.GET("/v1/operations/:operation", adapter.GeminiOperationHandler(deps.Store))
	api.POST("/v1/audio/speech", adapter.SpeechHandler(pool))
	api.POST("/v1/audio/transcriptions", adapter.TranscriptionHandler(pool))
	api.POST("/v1/audio/translations", adapter.TranslationHandler(pool))
	api.POST("/v1/embeddings", adapter.UnavailableOpenAIHandler("embeddings", "embeddings"))
	api.POST("/v1/moderations", adapter.UnavailableOpenAIHandler("moderations", "moderation"))
	api.GET("/v1/realtime", adapter.UnavailableOpenAIHandler("realtime", "the Realtime API"))
	api.POST("/v1/realtime/sessions", adapter.UnavailableOpenAIHandler("realtime", "the Realtime API"))
	api.POST("/v1/realtime/client_secrets", adapter.UnavailableOpenAIHandler("realtime", "the Realtime API"))
	api.GET("/ws/*method", adapter.GeminiLiveHandler)
	mcpHandler := mcp.Handler(router, pool, Version())
	api.POST("/mcp", mcpHandler)
	api.GET("/mcp", mcpHandler)
	api.DELETE("/mcp", mcpHandler)

	if deps.Admin != nil {
		admin.Mount(router, *deps.Admin)
	}

	webuiHandler := webui.Handler()
	router.NoRoute(adapter.CORSMiddleware(), adapter.RequestMiddleware(deps.Store), func(c *gin.Context) {
		path := c.Request.URL.Path
		switch {
		case adapter.IsGeminiRequest(c):
			adapter.WriteGeminiNotFound(c)
		case strings.HasPrefix(path, "/v1/"):
			adapter.WriteOpenAINotFound(c)
		case strings.HasPrefix(path, "/api/"):
			admin.NotFound(c)
		default:
			// NoRoute 预设 404；无压缩资源可能直接写正文。先改默认状态，不提前发送响应头。
			c.Status(http.StatusOK)
			webuiHandler.ServeHTTP(c.Writer, c.Request)
		}
	})
	return router
}

// securityHeaders 禁止页面被其他站点嵌入并关闭 MIME 嗅探与 Referer
func securityHeaders(c *gin.Context) {
	header := c.Writer.Header()
	header.Set("X-Frame-Options", "DENY")
	header.Set("Content-Security-Policy", "frame-ancestors 'none'")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	c.Next()
}

// compressAdmin 以 gzip 压缩管理接口发给接受 gzip 的客户端的 JSON、CSV 与事件流响应
func compressAdmin(next http.Handler) http.Handler {
	wrap, err := gzhttp.NewWrapper(gzhttp.ContentTypes([]string{"application/json", "text/csv", "text/event-stream"}))
	if err != nil {
		panic(err)
	}
	compressed := wrap(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			compressed.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
