package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/fieldorder"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/Mag1cFall/Gemini-Web2API/internal/tokencount"
	"github.com/gin-gonic/gin"
)

// responseJob 是进行中的后台响应
type responseJob struct {
	cancel    func()
	cancelled bool
}

// responseJobs 保存进行中的后台响应，取消时据此停止生成
var responseJobs = struct {
	sync.Mutex
	jobs map[string]*responseJob
}{jobs: make(map[string]*responseJob)}

// cancelResponseJob 停止进行中的后台响应，返回该响应是否仍在运行
func cancelResponseJob(id string) bool {
	responseJobs.Lock()
	job := responseJobs.jobs[id]
	if job != nil {
		job.cancelled = true
	}
	responseJobs.Unlock()
	if job == nil {
		return false
	}
	job.cancel()
	return true
}

// startResponseJob 登记进行中的后台任务，cancel 停止它的生成
func startResponseJob(id string, cancel func()) {
	responseJobs.Lock()
	responseJobs.jobs[id] = &responseJob{cancel: cancel}
	responseJobs.Unlock()
}

// finishResponseJob 移除后台响应并返回它是否已被取消
func finishResponseJob(id string) bool {
	responseJobs.Lock()
	defer responseJobs.Unlock()
	job := responseJobs.jobs[id]
	delete(responseJobs.jobs, id)
	return job != nil && job.cancelled
}

// backgroundRun 是后台任务的执行函数，以脱离请求取消的 ctx 与复制的请求上下文 background 执行，成功时返回保存结果的 save
type backgroundRun func(ctx context.Context, background *gin.Context) (save func(), err error)

// startBackgroundJob 在独立的请求跟踪中于新协程运行后台任务 id，客户端的请求结束后任务继续，cancelResponseJob 可停止它
// run 出错或 panic 时错误按上游状态记入请求跟踪，并以 failed 返回的 save 保存失败结果；任务没有被取消时调用 save，最后把这次请求写入账本
func startBackgroundJob(c *gin.Context, store *requestdb.Store, id string, kind string, model string, inputs int, tools int, run backgroundRun, failed func(ctx context.Context, background *gin.Context, err error) (save func())) {
	parent := logging.FromContext(c.Request.Context())
	trace, ctx := logging.NewRequest(withBackgroundJob(context.WithoutCancel(c.Request.Context())), c.Request.Method, c.Request.URL.Path, c.ClientIP())
	trace.SetAPIKey(parent.APIKey())
	trace.Begin(kind, model, false, inputs, tools)
	startResponseJob(id, trace.Cancel)
	background := c.Copy()
	background.Request = c.Request.Clone(ctx)
	go func() {
		save, err := run.recovered(ctx, background)
		status := http.StatusOK
		if err != nil {
			status = upstreamStatus(err)
			trace.Fail(status, err.Error())
			save = failed(ctx, background, err)
		}
		if !finishResponseJob(id) {
			save()
		}
		store.Record(trace.Finish(status, false), nil)
	}()
}

// recovered 执行 run，panic 时记录调用栈并返回 500 错误
func (run backgroundRun) recovered(ctx context.Context, background *gin.Context) (save func(), err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logging.Error(logging.SourceService, "后台任务出错", "错误", recovered, "调用栈", string(debug.Stack()))
			save, err = nil, &gemini.ProtocolError{HTTPStatus: http.StatusInternalServerError, Message: fmt.Sprintf("background task failed: %v", recovered)}
		}
	}()
	return run(ctx, background)
}

// detachStream 让后台流式请求在客户端断开后继续生成：返回脱离请求取消的上下文并把 id 登记为可取消的后台任务，写往客户端的输出在断开后丢弃；处理结束时调用返回的 done
func detachStream(c *gin.Context, id string) (context.Context, func()) {
	requestContext := c.Request.Context()
	ctx, cancel := context.WithCancelCause(withBackgroundJob(context.WithoutCancel(requestContext)))
	logging.FromContext(requestContext).Detach(cancel)
	startResponseJob(id, func() { cancel(nil) })
	c.Writer = &detachedWriter{ResponseWriter: c.Writer}
	return ctx, func() {
		finishResponseJob(id)
		cancel(nil)
	}
}

// storesResponse 判断响应是否保存：store 不为 false 或以后台模式创建
func (request ResponsesRequest) storesResponse() bool {
	return request.Store == nil || *request.Store || request.Background
}

// applyRequestFields 把请求的后台模式、保存选项与 metadata 写入响应对象
func applyRequestFields(response gin.H, request ResponsesRequest) {
	response["background"] = request.Background
	response["store"] = request.storesResponse()
	if len(request.Metadata) > 0 && string(request.Metadata) != "null" {
		response["metadata"] = request.Metadata
	}
	if request.Instructions != "" {
		response["instructions"] = request.Instructions
	}
	if request.PreviousResponseID != "" {
		response["previous_response_id"] = request.PreviousResponseID
	}
	for field, value := range map[string]json.RawMessage{"text": request.Text, "reasoning": request.Reasoning, "tool_choice": request.ToolChoice} {
		if len(value) > 0 && string(value) != "null" {
			response[field] = value
		}
	}
	if request.Tools != nil {
		response["tools"] = request.Tools
	}
	if request.ParallelToolCalls != nil {
		response["parallel_tool_calls"] = *request.ParallelToolCalls
	}
	if request.MaxOutputTokens != nil {
		response["max_output_tokens"] = *request.MaxOutputTokens
	}
	if request.Temperature != nil {
		response["temperature"] = *request.Temperature
	}
	if request.TopP != nil {
		response["top_p"] = *request.TopP
	}
	if request.Truncation != "" {
		response["truncation"] = request.Truncation
	}
}

// responsesInputItems 把请求输入整理为带 ID 的输入项：字符串输入与字符串内容转为内容数组，缺少 ID 的项按位置编号
func responsesInputItems(raw json.RawMessage, responseID string) json.RawMessage {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw, _ = json.Marshal([]gin.H{{"role": "user", "content": text}})
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return json.RawMessage("[]")
	}
	stored := make([]json.RawMessage, 0, len(items))
	for index, rawItem := range items {
		var item map[string]json.RawMessage
		var head struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(rawItem, &item) != nil || json.Unmarshal(rawItem, &head) != nil {
			continue
		}
		if head.Type == "" || head.Type == "message" {
			item["type"] = json.RawMessage(`"message"`)
			var content string
			if json.Unmarshal(head.Content, &content) == nil {
				part := gin.H{"type": "input_text", "text": content}
				if head.Role == "assistant" {
					part = gin.H{"type": "output_text", "text": content, "annotations": []any{}}
				}
				item["content"], _ = json.Marshal([]any{part})
			}
			if _, ok := item["status"]; !ok {
				item["status"] = json.RawMessage(`"completed"`)
			}
		}
		if head.ID == "" {
			prefix := "item"
			if head.Type == "" || head.Type == "message" {
				prefix = "msg"
			}
			item["id"], _ = json.Marshal(fmt.Sprintf("%s_%s_%d", prefix, responseID, index))
		}
		encoded, _ := json.Marshal(item)
		stored = append(stored, encoded)
	}
	encoded, _ := json.Marshal(stored)
	return encoded
}

// saveResponse 保存响应对象与输入项
func saveResponse(ctx context.Context, store *requestdb.Store, request ResponsesRequest, id string, created int64, response gin.H) {
	if !request.storesResponse() {
		return
	}
	encoded, err := json.Marshal(fieldorder.Official("responses", response))
	if err != nil {
		return
	}
	status, _ := response["status"].(string)
	conversation, _ := responsesConversationID(request.Conversation)
	if err := store.SaveResponse(context.WithoutCancel(ctx), requestdb.StoredResponse{
		ID: id, CreatedAt: time.Unix(created, 0), PreviousID: request.PreviousResponseID, Background: request.Background,
		Status: status, Response: encoded, Input: responsesInputItems(request.Input, id), Conversation: conversation,
	}); err != nil {
		logging.Warn(logging.SourceRequest, "保存响应失败", "响应", id, "错误", err)
	}
}

// startBackgroundResponse 保存 queued 响应并立即返回，生成在独立的请求跟踪中进行，结果写入账本库
func startBackgroundResponse(c *gin.Context, pool *balancer.AccountPool, store *requestdb.Store, request ResponsesRequest, run responsesRun) {
	shell := responseShell(run.id, config.MapModel(request.Model), run.created, "queued")
	applyRequestFields(shell, request)
	saveResponse(c.Request.Context(), store, request, run.id, run.created, shell)
	startBackgroundJob(c, store, run.id, "responses", request.Model, responsesInputCount(request.Input), len(request.Tools), func(ctx context.Context, background *gin.Context) (func(), error) {
		running := responseShell(run.id, config.MapModel(request.Model), run.created, "in_progress")
		applyRequestFields(running, request)
		saveResponse(ctx, store, request, run.id, run.created, running)
		result, _, err := runGeneration(ctx, pool, run.sessionKey, run.policy, request.Model, run.id, run.media, run.thinkingLevel, run.bridge,
			responsesPrompt(background, request, run.rebuilt, run.sessionKey, run.bridge), nil, nil)
		if err == nil {
			err = inlineResultMedia(ctx, &result)
		}
		var response gin.H
		if err == nil {
			response, err = buildResponsesObject(run.id, run.created, request.PreviousResponseID, result, run.bridge, run.includeThoughts)
		}
		if err != nil {
			return nil, err
		}
		rememberHistory(ctx, pool, result, request.Instructions, run.bridge, run.turns, nil)
		applyRequestFields(response, request)
		return func() { saveResponse(ctx, store, request, run.id, run.created, response) }, nil
	}, func(ctx context.Context, background *gin.Context, err error) func() {
		response := responseShell(run.id, config.MapModel(request.Model), run.created, "failed")
		response["error"] = gin.H{"code": responsesErrorCode(err), "message": publicMessage(background, err.Error())}
		applyRequestFields(response, request)
		return func() { saveResponse(ctx, store, request, run.id, run.created, response) }
	})
	c.Header("X-Response-ID", run.id)
	c.JSON(http.StatusOK, fieldorder.Official("responses", shell))
}

// interruptedMessage 是服务重启前未完成的后台任务的错误说明
const interruptedMessage = "The service restarted before this background task finished."

// failInterruptedResponses 把上次运行未完成的后台响应保存为 failed
func failInterruptedResponses(store *requestdb.Store) {
	ctx := context.Background()
	responses, err := store.UnfinishedResponses(ctx)
	if err != nil {
		logging.Warn(logging.SourceService, "读取未完成的后台响应失败", "错误", err)
		return
	}
	for _, stored := range responses {
		var response map[string]any
		if json.Unmarshal(stored.Response, &response) != nil {
			continue
		}
		response["status"] = "failed"
		protocol := "responses"
		if strings.HasPrefix(stored.ID, interactionIDPrefix) {
			protocol = "interactions"
			response["errors"] = []gin.H{{"code": "UNAVAILABLE", "message": interruptedMessage}}
		} else {
			response["error"] = gin.H{"code": "server_error", "message": interruptedMessage}
		}
		stored.Status = "failed"
		stored.Response, _ = json.Marshal(fieldorder.Official(protocol, response))
		if err := store.SaveResponse(ctx, stored); err != nil {
			logging.Warn(logging.SourceService, "保存响应失败", "响应", stored.ID, "错误", err)
		}
	}
}

// saveFailedResponse 保存以错误结束的响应
func saveFailedResponse(ctx context.Context, store *requestdb.Store, request ResponsesRequest, id string, created int64, failure gin.H) {
	if finishResponseJob(id) {
		return
	}
	response := responseShell(id, config.MapModel(request.Model), created, "failed")
	response["error"] = failure
	applyRequestFields(response, request)
	saveResponse(ctx, store, request, id, created, response)
}

// detachedWriter 在客户端断开后丢弃写入，后台流式响应据此在断开后继续生成并保存结果
type detachedWriter struct {
	gin.ResponseWriter
	gone bool
}

// Write 写入输出，客户端断开后丢弃
func (w *detachedWriter) Write(data []byte) (int, error) {
	if !w.gone {
		if _, err := w.ResponseWriter.Write(data); err != nil {
			w.gone = true
		}
	}
	return len(data), nil
}

// WriteString 写入输出，客户端断开后丢弃
func (w *detachedWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

// FlushError 刷新输出，客户端断开后不执行
func (w *detachedWriter) FlushError() error {
	if !w.gone && http.NewResponseController(w.ResponseWriter).Flush() != nil {
		w.gone = true
	}
	return nil
}

// Flush 刷新输出，客户端断开后不执行
func (w *detachedWriter) Flush() {
	_ = w.FlushError()
}

// responsesRun 是一次 Responses 生成共用的参数
type responsesRun struct {
	id              string
	created         int64
	sessionKey      string
	policy          sessionPolicy
	rebuilt         *ResponsesRequest
	media           generationMedia
	thinkingLevel   gemini.ThinkingLevel
	bridge          ToolBridge
	includeThoughts bool
	turns           []historyTurn
}

// storedResponseOrNotFound 读取保存的响应，不存在时写入 404
func storedResponseOrNotFound(c *gin.Context, store *requestdb.Store, id string) (requestdb.StoredResponse, bool) {
	stored, err := store.Response(c.Request.Context(), id)
	if errors.Is(err, requestdb.ErrNotFound) {
		writeResponseNotFound(c, id)
		return requestdb.StoredResponse{}, false
	}
	if err != nil {
		writeOpenAIError(c, http.StatusInternalServerError, "server_error", err.Error())
		return requestdb.StoredResponse{}, false
	}
	return stored, true
}

// writeResponseNotFound 返回响应不存在的 404
func writeResponseNotFound(c *gin.Context, id string) {
	writeOpenAIError(c, http.StatusNotFound, "not_found", fmt.Sprintf("Response with id '%s' not found.", id))
}

// responsePollInterval 是流式取回进行中的后台响应时重新读取账本库的间隔
const responsePollInterval = 500 * time.Millisecond

// ResponseRetrieveHandler 返回保存的响应对象；stream=true 时等后台响应结束，再按创建时的流式事件回放，starting_after 之前的事件不输出
func ResponseRetrieveHandler(store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("response")
		stored, ok := storedResponseOrNotFound(c, store, id)
		if !ok {
			return
		}
		if stream, _ := strconv.ParseBool(c.Query("stream")); !stream {
			c.Data(http.StatusOK, "application/json; charset=utf-8", stored.Response)
			return
		}
		startingAfter := -1
		if raw := c.Query("starting_after"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 0 {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "starting_after must be a non-negative integer")
				return
			}
			startingAfter = value
		}
		setSSEHeaders(c)
		stream, stop := startStreamWriter(c, openAIKeepalive, false)
		defer stop()
		if stored.Status != "queued" && stored.Status != "in_progress" {
			_ = replayResponse(c.Writer, stored, startingAfter)
			return
		}
		w, _, err := replayOpening(c.Writer, stored, startingAfter)
		if err != nil {
			return
		}
		stream.setPulse(w.progress)
		for stored.Status == "queued" || stored.Status == "in_progress" {
			select {
			case <-c.Request.Context().Done():
				return
			case <-time.After(responsePollInterval):
			}
			next, err := store.Response(c.Request.Context(), id)
			if err != nil {
				return
			}
			stored = next
		}
		var decoded map[string]any
		if err := json.Unmarshal(stored.Response, &decoded); err != nil {
			return
		}
		response, _ := ginValue(decoded).(gin.H)
		_ = w.replayOutput(response)
	}
}

// replayOpening 输出保存的响应的开场事件 response.created 与 response.in_progress，返回接着输出其余事件的写出器与保存的响应对象
func replayOpening(writer http.ResponseWriter, stored requestdb.StoredResponse, startingAfter int) (*responseSequenceWriter, gin.H, error) {
	var decoded map[string]any
	if err := json.Unmarshal(stored.Response, &decoded); err != nil {
		return nil, nil, err
	}
	response, _ := ginValue(decoded).(gin.H)
	running := maps.Clone(response)
	running["status"], running["output"], running["usage"], running["error"], running["completed_at"] = "in_progress", []any{}, nil, nil, nil
	created := running
	if stored.Background {
		created = maps.Clone(running)
		created["status"] = "queued"
	}
	model, _ := response["model"].(string)
	createdAt, _ := response["created_at"].(float64)
	w := &responseSequenceWriter{writer: writer, startAt: startingAfter + 1, responseID: stored.ID, model: model, created: int64(createdAt), outputIndexes: make(map[string]int)}
	if err := w.emit("response.created", gin.H{"response": created}); err != nil {
		return nil, nil, err
	}
	return w, response, w.emit("response.in_progress", gin.H{"response": running})
}

// replayResponse 按创建时的流式事件顺序输出保存的响应：created、in_progress、各输出项的事件，最后为 completed 或 failed
func replayResponse(writer http.ResponseWriter, stored requestdb.StoredResponse, startingAfter int) error {
	w, response, err := replayOpening(writer, stored, startingAfter)
	if err != nil {
		return err
	}
	return w.replayOutput(response)
}

// replayOutput 接着开场事件输出保存的响应的各输出项事件与 completed 或 failed
func (w *responseSequenceWriter) replayOutput(response gin.H) error {
	if response["status"] == "failed" {
		return w.emit("response.failed", gin.H{"response": response})
	}
	return w.finishOutput(response)
}

// ginValue 把 JSON 解码出的对象转为 gin.H、对象数组转为 []gin.H，供流式写出器按创建时的类型读取
func ginValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		object := make(gin.H, len(typed))
		for key, item := range typed {
			object[key] = ginValue(item)
		}
		return object
	case []any:
		objects := make([]gin.H, 0, len(typed))
		for _, item := range typed {
			object, ok := ginValue(item).(gin.H)
			if !ok {
				break
			}
			objects = append(objects, object)
		}
		if len(typed) > 0 && len(objects) == len(typed) {
			return objects
		}
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = ginValue(item)
		}
		return items
	}
	return value
}

// ResponseDeleteHandler 删除保存的响应，进行中的后台响应同时停止
func ResponseDeleteHandler(store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("response")
		if _, ok := storedResponseOrNotFound(c, store, id); !ok {
			return
		}
		cancelResponseJob(id)
		if _, err := store.DeleteResponse(c.Request.Context(), id); err != nil {
			writeOpenAIError(c, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		c.JSON(http.StatusOK, fieldorder.Official("responses", gin.H{"id": id, "object": "response", "deleted": true}))
	}
}

// ResponseCancelHandler 取消后台响应：进行中的响应停止生成并标为 cancelled，已结束的响应原样返回
func ResponseCancelHandler(store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("response")
		stored, ok := storedResponseOrNotFound(c, store, id)
		if !ok {
			return
		}
		if !stored.Background {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "Only responses created with background=true can be cancelled.")
			return
		}
		if stored.Status != "queued" && stored.Status != "in_progress" {
			c.Data(http.StatusOK, "application/json; charset=utf-8", stored.Response)
			return
		}
		cancelResponseJob(id)
		var response map[string]any
		if err := json.Unmarshal(stored.Response, &response); err != nil {
			writeOpenAIError(c, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		response["status"] = "cancelled"
		encoded, _ := json.Marshal(fieldorder.Official("responses", response))
		stored.Status, stored.Response = "cancelled", encoded
		if err := store.SaveResponse(c.Request.Context(), stored); err != nil {
			writeOpenAIError(c, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", encoded)
	}
}

// responseItems 返回保存的响应的输出项
func responseItems(stored requestdb.StoredResponse) []json.RawMessage {
	var response struct {
		Output []json.RawMessage `json:"output"`
	}
	_ = json.Unmarshal(stored.Response, &response)
	return response.Output
}

// itemID 返回条目的 id
func itemID(raw json.RawMessage) string {
	var head struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &head)
	return head.ID
}

// rebuiltResponsesRequest 返回把已保存的前文与本次输入合并为完整输入的请求，以及 instructions 是否与最近一个前序响应不同；前文为 previous_response_id 的响应链，续接官网会话开关关闭时也可为 conversation 中保存的全部响应，没有保存时请求为 nil
func rebuiltResponsesRequest(ctx context.Context, store *requestdb.Store, request ResponsesRequest, conversationID string) (*ResponsesRequest, bool) {
	var history []json.RawMessage
	var latest requestdb.StoredResponse
	switch {
	case request.PreviousResponseID != "":
		previous, err := store.Response(ctx, request.PreviousResponseID)
		if err != nil {
			return nil, false
		}
		history, latest = slices.Concat(responseChainItems(ctx, store, previous), responseItems(previous)), previous
	case conversationID != "" && !continueSession.Load():
		turns, _ := store.ConversationResponses(ctx, conversationID)
		if len(turns) == 0 {
			return nil, false
		}
		for _, turn := range turns {
			var input []json.RawMessage
			_ = json.Unmarshal(turn.Input, &input)
			history = append(append(history, input...), responseItems(turn)...)
		}
		latest = turns[len(turns)-1]
	default:
		return nil, false
	}
	var input []json.RawMessage
	_ = json.Unmarshal(responsesInputItems(request.Input, ""), &input)
	items, _ := json.Marshal(slices.Concat(history, input))
	rebuilt := request
	rebuilt.PreviousResponseID, rebuilt.Input = "", items
	var stored struct {
		Instructions string `json:"instructions"`
	}
	_ = json.Unmarshal(latest.Response, &stored)
	return &rebuilt, stored.Instructions != request.Instructions
}

// responseChainItems 返回生成该响应时的全部输入项：续接链上各前序响应的输入与输出，以及本次输入
func responseChainItems(ctx context.Context, store *requestdb.Store, stored requestdb.StoredResponse) []json.RawMessage {
	var items []json.RawMessage
	_ = json.Unmarshal(stored.Input, &items)
	segments := [][]json.RawMessage{items}
	for previous := stored.PreviousID; previous != ""; {
		parent, err := store.Response(ctx, previous)
		if err != nil {
			break
		}
		var input []json.RawMessage
		_ = json.Unmarshal(parent.Input, &input)
		segments = append(segments, responseItems(parent), input)
		previous = parent.PreviousID
	}
	slices.Reverse(segments)
	return slices.Concat(segments...)
}

// ResponseInputItemsHandler 按 after、before、limit 与 order 分页返回生成该响应时的输入项，未知的游标返回空页
func ResponseInputItemsHandler(store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := 20
		if raw := c.Query("limit"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > 100 {
				writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 100")
				return
			}
			limit = value
		}
		order := c.DefaultQuery("order", "desc")
		if order != "asc" && order != "desc" {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "order must be asc or desc")
			return
		}
		stored, ok := storedResponseOrNotFound(c, store, c.Param("response"))
		if !ok {
			return
		}
		items := responseChainItems(c.Request.Context(), store, stored)
		if order == "desc" {
			slices.Reverse(items)
		}
		start, end := 0, len(items)
		for _, cursor := range []string{"after", "before"} {
			value := c.Query(cursor)
			if value == "" {
				continue
			}
			index := slices.IndexFunc(items, func(item json.RawMessage) bool { return itemID(item) == value })
			if index < 0 {
				start, end = 0, 0
				break
			}
			if cursor == "after" {
				start = index + 1
			} else {
				end = index
			}
		}
		page := items[min(start, end):end]
		more := len(page) > limit
		if more && c.Query("before") != "" && c.Query("after") == "" {
			page = page[len(page)-limit:]
		} else if more {
			page = page[:limit]
		}
		list := gin.H{"object": "list", "data": page, "first_id": nil, "last_id": nil, "has_more": more}
		if len(page) > 0 {
			list["first_id"], list["last_id"] = itemID(page[0]), itemID(page[len(page)-1])
		}
		c.JSON(http.StatusOK, fieldorder.Official("responses", list))
	}
}

// ResponsesInputTokensHandler 以与生成相同的提示词编码计算 Responses 请求的输入 token，续接时计入会话已有上下文，不续接会话时计入已保存的前文
func ResponsesInputTokensHandler(pool *balancer.AccountPool, store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		var request ResponsesRequest
		if err := decodeRequest(c, &request); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if _, err := takeModelSuffix(&request.Model); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		bindScope(c, pool, request.Model)
		if request.Model != "" {
			if err := modelKnown(c.Request.Context(), pool, request.Model); err != nil {
				writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
				return
			}
		}
		bridge, err := responsesToolBridge(request)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		conversationID, err := responsesConversationID(request.Conversation)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := continuationInputError("X-Conversation-ID", c.GetHeader("X-Conversation-ID")); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		contextTokens, continuation := 0, false
		if key := conversationKey(request.PreviousResponseID, conversationID, c.GetHeader("X-Conversation-ID")); key != "" {
			if request.PreviousResponseID == "" {
				key, _ = conversations.resolveAlias(key)
			}
			if _, _, tokens, ok := conversations.get(key); ok {
				contextTokens, continuation = tokens, true
			} else if request.PreviousResponseID != "" {
				writeResponseNotFound(c, request.PreviousResponseID)
				return
			}
		} else if request.PreviousResponseID != "" || conversationID != "" {
			rebuilt, _ := rebuiltResponsesRequest(c.Request.Context(), store, request, conversationID)
			if rebuilt != nil {
				request = *rebuilt
			} else if request.PreviousResponseID != "" {
				writeResponseNotFound(c, request.PreviousResponseID)
				return
			}
		}
		if len(request.Input) == 0 {
			request.Input = json.RawMessage(`[]`)
		}
		prompt, files, err := buildResponsesPrompt(c, countClient(pool), request, continuation, bridge)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		c.JSON(http.StatusOK, fieldorder.Official("responses", gin.H{"object": "response.input_tokens", "input_tokens": contextTokens + tokencount.Content(prompt) + mediaTokens(files)}))
	}
}
