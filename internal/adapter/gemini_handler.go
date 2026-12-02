package adapter

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/fieldorder"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/Mag1cFall/Gemini-Web2API/internal/streamio"
	"github.com/Mag1cFall/Gemini-Web2API/internal/tokencount"
	"github.com/gin-gonic/gin"
)

// GeminiInlineData 表示 Gemini 内联文件
type GeminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// GeminiFileData 表示 Gemini 远程文件
type GeminiFileData struct {
	MimeType string `json:"mimeType"`
	FileURI  string `json:"fileUri"`
}

// GeminiFunctionCall 表示 Gemini 函数调用
type GeminiFunctionCall struct {
	Name string                 `json:"name"`
	ID   string                 `json:"id,omitempty"`
	Args map[string]interface{} `json:"args"`
}

// GeminiFunctionResponse 表示 Gemini 函数结果，parts 为结果中的图片与文件
type GeminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
	Parts    []GeminiPart    `json:"parts,omitempty"`
}

// GeminiExecutableCode 表示 Gemini 已执行代码
type GeminiExecutableCode struct {
	ID       string `json:"id,omitempty"`
	Language string `json:"language"`
	Code     string `json:"code"`
}

// GeminiCodeExecutionResult 表示 Gemini 代码执行结果
type GeminiCodeExecutionResult struct {
	ID      string `json:"id,omitempty"`
	Outcome string `json:"outcome"`
	Output  string `json:"output"`
}

// GeminiPart 表示 Gemini 内容段
type GeminiPart struct {
	Text             string                     `json:"text,omitempty"`
	Thought          bool                       `json:"thought,omitempty"`
	ThoughtSignature string                     `json:"thoughtSignature,omitempty"`
	InlineData       *GeminiInlineData          `json:"inlineData,omitempty"`
	FileData         *GeminiFileData            `json:"fileData,omitempty"`
	FunctionCall     *GeminiFunctionCall        `json:"functionCall,omitempty"`
	FunctionResponse *GeminiFunctionResponse    `json:"functionResponse,omitempty"`
	ExecutableCode   *GeminiExecutableCode      `json:"executableCode,omitempty"`
	CodeResult       *GeminiCodeExecutionResult `json:"codeExecutionResult,omitempty"`
}

// GeminiContent 表示 Gemini 消息
type GeminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts"`
}

// GeminiGenerateContentRequest 表示 Gemini 生成请求
type GeminiGenerateContentRequest struct {
	Contents           []GeminiContent `json:"contents"`
	SystemInstruction  *GeminiContent  `json:"systemInstruction,omitempty"`
	GenerationConfig   json.RawMessage `json:"generationConfig,omitempty"`
	Tools              json.RawMessage `json:"tools,omitempty"`
	ToolConfig         json.RawMessage `json:"toolConfig,omitempty"`
	ConversationID     string          `json:"conversationId,omitempty"`
	PreviousResponseID string          `json:"previousResponseId,omitempty"`
	// CachedContent 为引用的显式缓存资源名
	CachedContent string `json:"cachedContent,omitempty"`
	// GenerateContentRequest 为 countTokens 请求包装的完整生成请求
	GenerateContentRequest *GeminiGenerateContentRequest `json:"generateContentRequest,omitempty"`
}

// GeminiRouterHandler 处理 Gemini 原生 models/{model}:{method}，生成、流式生成、计数与视频长时操作之外的方法返回 404
func GeminiRouterHandler(pool *balancer.AccountPool, store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		action := strings.TrimPrefix(c.Param("action"), "/")
		separator := strings.LastIndex(action, ":")
		if separator < 0 {
			writeGeminiError(c, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Method not found: POST %s", c.Request.URL.Path))
			return
		}
		model, method := strings.TrimPrefix(action[:separator], "models/"), action[separator+1:]
		suffix, err := takeModelSuffix(&model)
		if err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		bindScope(c, pool, model)
		switch method {
		case "generateContent", "streamGenerateContent", "countTokens":
		case "predict":
			if imageModel(pool, model) {
				geminiImagePredict(c, pool, model)
				return
			}
			writeGeminiError(c, http.StatusNotFound, "NOT_FOUND", geminiUnsupportedMethod(model, method, geminiMethodCapability(method)))
			return
		case "predictLongRunning":
			if videoModel(pool, model) {
				geminiVideoOperation(c, pool, store, model)
				return
			}
			writeGeminiError(c, http.StatusNotFound, "NOT_FOUND", geminiUnsupportedMethod(model, method, "video generation for this model"))
			return
		default:
			writeGeminiError(c, http.StatusNotFound, "NOT_FOUND", geminiUnsupportedMethod(model, method, geminiMethodCapability(method)))
			return
		}

		var request GeminiGenerateContentRequest
		err = decodeGeminiRequest(c, &request)
		if err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		if method == "countTokens" && len(request.Contents) == 0 && request.GenerateContentRequest != nil {
			request = *request.GenerateContentRequest
		}
		if method != "countTokens" {
			logging.FromContext(c.Request.Context()).Begin("gemini", model, method == "streamGenerateContent", len(request.Contents), geminiToolCount(request.Tools))
		}
		cache, ok := applyGeminiCache(c, request.CachedContent, &request)
		if !ok {
			return
		}
		if len(request.Contents) == 0 {
			if request.SystemInstruction == nil || len(request.SystemInstruction.Parts) == 0 {
				writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "contents or systemInstruction is required")
				return
			}
			request.Contents = []GeminiContent{{Role: "user", Parts: request.SystemInstruction.Parts}}
			request.SystemInstruction = nil
		}
		if err := modelKnown(pool, model); err != nil {
			writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
			return
		}
		if method == "countTokens" {
			countGeminiTokens(c, pool, request, cache)
			return
		}
		if err := continuationInputError("previousResponseId", request.PreviousResponseID, "conversationId", request.ConversationID, "X-Conversation-ID", c.GetHeader("X-Conversation-ID")); err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		if err := awaitModel(c, pool, model); err != nil {
			writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
			return
		}
		thinkingLevel, includeThoughts, err := geminiRequestThinkingSettings(request)
		if err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		thinkingLevel, includeThoughts = suffix.apply(thinkingLevel, includeThoughts)

		bridge, unsupported, err := geminiToolBridge(request)
		if err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		setUnsupportedParameters(c, unsupported)
		sessionKey := conversationKey(request.PreviousResponseID, request.ConversationID, c.GetHeader("X-Conversation-ID"))
		var system string
		var turns []historyTurn
		if sessionKey == "" {
			system = geminiSystemText(request.SystemInstruction)
			turns = geminiHistoryTurns(request.Contents)
			sessionKey = continuedHistoryKey(system, bridge, turns)
		}
		responseID := fmt.Sprintf("resp_%d", time.Now().UnixNano())
		streaming := method == "streamGenerateContent"
		count := geminiCandidateCount(request)
		generate := func(index int, onEvent func(gemini.Event) error, projection *streamProjection) (generationResult, error) {
			key, policy := sessionKey, previousResponsePolicy(request.PreviousResponseID)
			if index > 0 {
				key, policy = "", sessionCreate
			}
			result, accountID, err := runGeneration(
				c.Request.Context(), pool, key, policy, model, responseID, generationMedia{aspectRatio: bridge.AspectRatio}, thinkingLevel, bridge,
				func(client *gemini.Client, continuation bool) (string, []gemini.FileData, error) {
					return buildGeminiPrompt(c, client, request, continuation, bridge.declared(continuation && isHistoryKey(key)))
				}, onEvent, projection,
			)
			c.Set("account_id", accountID)
			return result, err
		}
		var usage *gemini.Usage

		if streaming {
			writer := newGeminiStreamWriter(c, c.Query("alt") == "sse")
			defer writer.close()
			stream, stop := holdStream(c, geminiKeepalive)
			defer stop()
			writer.w = c.Writer
			streamModel := publicModelID(pool, model)
			for index := range count {
				projection := newStreamProjection(bridge, includeThoughts)
				result, err := generate(index, func(event gemini.Event) error {
					if !usageOnly(event) {
						stream.release()
					}
					return projection.project(event, func(event gemini.Event) error {
						return writer.delta(responseID, streamModel, index, event)
					})
				}, projection)
				if err != nil {
					if feedback, ok := geminiPromptFeedback(c, err, streamModel, responseID); ok {
						_ = writer.write(feedback)
						return
					}
					if stream.reject() {
						writer.closed = true
						writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
					} else {
						_ = writer.fail(upstreamStatus(err), geminiUpstreamStatus(err), streamFailure(c, err))
					}
					return
				}
				if err := inlineResultMedia(c.Request.Context(), &result); err != nil {
					_ = writer.fail(http.StatusBadGateway, "INTERNAL", streamFailure(c, err))
					return
				}
				response, err := buildGeminiResponse(result, bridge, includeThoughts)
				if err != nil {
					_ = writer.fail(http.StatusBadGateway, "INTERNAL", streamFailure(c, err))
					return
				}
				if index == 0 {
					rememberHistory(pool, result, system, bridge, turns, projection)
				}
				response["candidates"].([]gin.H)[0]["index"] = index
				if pages := requestPages(c); len(pages) > 0 {
					response["candidates"].([]gin.H)[0]["urlContextMetadata"] = geminiURLContextMetadata(pages)
				}
				usage = addUsage(usage, result.Accumulator.Usage)
				delete(response, "usageMetadata")
				if index == count-1 {
					response["usageMetadata"] = cache.cacheUsage(geminiUsage(usage))
				}
				_ = writer.write(projectGeminiStreamTail(response, projection))
			}
			recordChoiceUsage(c, count, usage)
			return
		}

		defer startNonstreamKeepalive(c)()
		var response gin.H
		for index := range count {
			result, err := generate(index, nil, nil)
			if feedback, ok := geminiPromptFeedback(c, err, publicModelID(pool, model), responseID); ok {
				c.JSON(http.StatusOK, fieldorder.Official("gemini", feedback))
				return
			}
			if err != nil {
				writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
				return
			}
			if err := inlineResultMedia(c.Request.Context(), &result); err != nil {
				writeGeminiError(c, http.StatusBadGateway, "INTERNAL", err.Error())
				return
			}
			built, err := buildGeminiResponse(result, bridge, includeThoughts)
			if err != nil {
				writeGeminiError(c, http.StatusBadGateway, "INTERNAL", err.Error())
				return
			}
			if index == 0 {
				rememberHistory(pool, result, system, bridge, turns, nil)
			}
			usage = addUsage(usage, result.Accumulator.Usage)
			if index == 0 {
				c.Header("X-Provider-Model", result.ProviderModel)
			}
			if pages := requestPages(c); len(pages) > 0 {
				built["candidates"].([]gin.H)[0]["urlContextMetadata"] = geminiURLContextMetadata(pages)
			}
			if response == nil {
				response = built
				continue
			}
			next := built["candidates"].([]gin.H)[0]
			next["index"] = index
			response["candidates"] = append(response["candidates"].([]gin.H), next)
		}
		recordChoiceUsage(c, count, usage)
		response["usageMetadata"] = cache.cacheUsage(geminiUsage(usage))
		c.JSON(http.StatusOK, fieldorder.Official("gemini", response))
	}
}

// geminiPromptFeedback 在上游按输入拦截时返回 Gemini API 的输入拒绝：不含候选，promptFeedback 的 blockReason 为 OTHER（Gemini Web 不给出拦截类别），blockReasonMessage 为官网的过滤提示，并把提示写入请求记录
func geminiPromptFeedback(c *gin.Context, err error, model string, responseID string) (gin.H, bool) {
	if !errors.Is(err, gemini.ErrInputBlocked) {
		return nil, false
	}
	logging.FromContext(c.Request.Context()).Fail(http.StatusOK, err.Error())
	return gin.H{"promptFeedback": gin.H{"blockReason": "OTHER", "blockReasonMessage": err.Error()}, "modelVersion": model, "responseId": responseID}, true
}

// geminiCandidateCount 返回 generationConfig.candidateCount 要求的候选数，缺省或小于 1 时为 1
func geminiCandidateCount(request GeminiGenerateContentRequest) int {
	var config struct {
		CandidateCount protoInt `json:"candidateCount"`
	}
	_ = json.Unmarshal(request.GenerationConfig, &config)
	return max(int(config.CandidateCount), 1)
}

// geminiUnsupportedMethod 返回与官方相同的方法不可用说明，并写明 Gemini Web 不提供的能力
func geminiUnsupportedMethod(model string, method string, capability string) string {
	return fmt.Sprintf("models/%s is not found for API version v1beta, or is not supported for %s. Call ListModels to see the list of available models and their supported methods. %s.", model, method, unavailableCapability(capability))
}

// geminiMethodCapability 返回 Gemini 方法对应的能力名称
func geminiMethodCapability(method string) string {
	switch method {
	case "embedContent", "batchEmbedContents", "asyncBatchEmbedContent", "embedText", "batchEmbedText":
		return "embeddings"
	case "predict":
		return "Imagen predictions"
	case "bidiGenerateContent":
		return "the Live API"
	case "batchGenerateContent":
		return "batch generation"
	case "generateAnswer":
		return "attributed question answering"
	default:
		return "the " + method + " method"
	}
}

// countGeminiTokens 以生成时的提示词编码计算文本 token，附件按官方计数规则估算并按模态列出，引用显式缓存时另给出缓存的 token 数
func countGeminiTokens(c *gin.Context, pool *balancer.AccountPool, request GeminiGenerateContentRequest, cache *geminiCache) {
	bridge, unsupported, err := geminiToolBridge(request)
	if err != nil {
		writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	setUnsupportedParameters(c, unsupported)
	counts, err := geminiTokenCounts(c, pool, request, bridge)
	if err != nil {
		writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
		return
	}
	total := 0
	details := make([]gin.H, 0, len(counts))
	for _, modality := range []mediaModality{modalityText, modalityImage, modalityAudio, modalityVideo, modalityDocument} {
		if tokens, ok := counts[modality]; ok {
			total += tokens
			details = append(details, gin.H{"modality": string(modality), "tokenCount": tokens})
		}
	}
	response := gin.H{"totalTokens": total, "promptTokensDetails": details}
	if cache != nil {
		response["cachedContentTokenCount"] = cache.tokens
	}
	c.JSON(http.StatusOK, fieldorder.Official("gemini", response))
}

// geminiTokenCounts 以生成时的提示词编码返回请求各模态的输入 token 数，不读取网页，只有 systemInstruction 的请求按其作为首个 user 轮计算
func geminiTokenCounts(c *gin.Context, pool *balancer.AccountPool, request GeminiGenerateContentRequest, bridge ToolBridge) (map[mediaModality]int, error) {
	if len(request.Contents) == 0 && request.SystemInstruction != nil {
		request.Contents = []GeminiContent{{Role: "user", Parts: request.SystemInstruction.Parts}}
		request.SystemInstruction = nil
	}
	bridge.URLContext = false
	prompt, files, err := buildGeminiPrompt(c, countClient(pool), request, false, bridge)
	if err != nil {
		var protocolErr *gemini.ProtocolError
		if errors.As(err, &protocolErr) {
			return nil, err
		}
		return nil, &gemini.ProtocolError{HTTPStatus: http.StatusBadRequest, Message: err.Error()}
	}
	counts := mediaTokenCount(files)
	counts[modalityText] += tokencount.Content(prompt)
	return counts, nil
}

// geminiPromptTokens 返回请求以生成时的提示词编码计算的输入 token 总数
func geminiPromptTokens(c *gin.Context, pool *balancer.AccountPool, request GeminiGenerateContentRequest) (int, error) {
	bridge, _, err := geminiToolBridge(request)
	if err != nil {
		return 0, &gemini.ProtocolError{HTTPStatus: http.StatusBadRequest, Message: err.Error()}
	}
	counts, err := geminiTokenCounts(c, pool, request, bridge)
	total := 0
	for _, tokens := range counts {
		total += tokens
	}
	return total, err
}

// geminiToolNames 返回带 ID 的 functionCall 的调用 ID 到结果标签的映射
func geminiToolNames(contents []GeminiContent) map[string]string {
	names := map[string]string{}
	for _, content := range contents {
		var turn []toolCallRef
		for _, part := range content.Parts {
			if part.FunctionCall != nil && part.FunctionCall.ID != "" {
				turn = append(turn, toolCallRef{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name})
			}
		}
		labelToolCalls(names, turn)
	}
	return names
}

func buildGeminiPrompt(c *gin.Context, client *gemini.Client, request GeminiGenerateContentRequest, continuation bool, bridge ToolBridge) (string, []gemini.FileData, error) {
	toolNames := geminiToolNames(request.Contents)
	contents := request.Contents
	if continuation {
		for index := len(contents) - 1; index >= 0; index-- {
			if contents[index].Role == "model" && index+1 < len(contents) {
				contents = contents[index+1:]
				break
			}
		}
	}
	turns := make([]transcriptTurn, 0, len(contents)+1)
	var files []gemini.FileData
	if request.SystemInstruction != nil && !continuation {
		text, attachments, err := decodeGeminiParts(c, client, request.SystemInstruction.Parts, nil)
		if err != nil {
			return "", nil, err
		}
		turns = append(turns, transcriptTurn{Role: "system", Text: text})
		files = append(files, attachments...)
	}
	for _, content := range contents {
		text, attachments, err := decodeGeminiParts(c, client, content.Parts, toolNames)
		if err != nil {
			return "", nil, err
		}
		turns = append(turns, transcriptTurn{Role: transcriptRole(content.Role), Text: text})
		files = append(files, attachments...)
	}
	suffix, err := bridge.PromptSuffix()
	if err != nil {
		return "", nil, err
	}
	if last := request.Contents[len(request.Contents)-1]; bridge.URLContext && transcriptRole(last.Role) == "user" {
		var text strings.Builder
		for _, part := range last.Parts {
			text.WriteString(part.Text + "\n")
		}
		section, pageFiles := pagePrompt(urlContextPages(c, client, text.String(), urlContextLimit, nil, nil))
		if section != "" {
			suffix += "\n\n" + section
			files = append(files, pageFiles...)
		}
	}
	prompt, files := transcriptPrompt(turns, suffix, files)
	return prompt, files, nil
}

// functionResponseText 按 Gemini 约定返回函数结果原文：output 与 error 字段分别是函数输出与错误详情，两者都没有时整个 response 是输出
func functionResponseText(response json.RawMessage) string {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(response, &fields)
	output, hasOutput := fields["output"]
	failure, hasError := fields["error"]
	if !hasOutput && !hasError {
		return jsonValueText(response)
	}
	var parts []string
	if hasOutput {
		parts = append(parts, jsonValueText(output))
	}
	if hasError {
		parts = append(parts, "error: "+jsonValueText(failure))
	}
	return strings.Join(parts, "\n")
}

// jsonValueText 返回 JSON 值写入提示词的原文：字符串取原文，其余取去掉空白的 JSON 原文，对象保持客户端输入的键顺序
func jsonValueText(value json.RawMessage) string {
	var text string
	if json.Unmarshal(value, &text) == nil {
		return text
	}
	var compact bytes.Buffer
	if json.Compact(&compact, value) != nil {
		return string(value)
	}
	return compact.String()
}

func decodeGeminiParts(c *gin.Context, client *gemini.Client, parts []GeminiPart, toolNames map[string]string) (string, []gemini.FileData, error) {
	var builder strings.Builder
	var files []gemini.FileData
	for _, part := range parts {
		if !part.Thought {
			writeTextSegment(&builder, part.Text)
		}
		if part.FunctionCall != nil {
			arguments, _ := json.Marshal(part.FunctionCall.Args)
			writeCallBlock(&builder, part.FunctionCall.Name, arguments)
		}
		if part.FunctionResponse != nil {
			content := functionResponseText(part.FunctionResponse.Response)
			if len(part.FunctionResponse.Parts) > 0 {
				label, attachments, err := decodeGeminiParts(c, client, part.FunctionResponse.Parts, nil)
				if err != nil {
					return "", nil, err
				}
				content = strings.TrimSpace(content + "\n" + label)
				files = append(files, attachments...)
			}
			writeResultBlock(&builder, cmp.Or(toolNames[part.FunctionResponse.ID], part.FunctionResponse.Name), content)
		}
		if part.ExecutableCode != nil {
			appendTranscriptObject(&builder, map[string]interface{}{
				"type": "code_execution", "id": part.ExecutableCode.ID, "language": part.ExecutableCode.Language, "code": part.ExecutableCode.Code,
			})
		}
		if part.CodeResult != nil {
			appendTranscriptObject(&builder, map[string]interface{}{
				"type": "code_execution_result", "id": part.CodeResult.ID, "outcome": part.CodeResult.Outcome, "output": part.CodeResult.Output,
			})
		}
		if part.InlineData != nil {
			partType := "document"
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(part.InlineData.MimeType)), "image/") {
				partType = "image"
			}
			raw, _ := json.Marshal([]gin.H{{"type": partType, "source": gin.H{"type": "base64", "media_type": part.InlineData.MimeType, "data": part.InlineData.Data}}})
			label, attachments, err := decodeMessageContent(c.Request.Context(), raw, client, nil)
			if err != nil {
				return "", nil, err
			}
			builder.WriteString(label)
			files = append(files, attachments...)
		}
		if part.FileData != nil && part.FileData.FileURI != "" {
			uri := part.FileData.FileURI
			if isYouTubeURL(uri) {
				builder.WriteString("\n" + uri + "\n")
				continue
			}
			if id, ok := storedFileID(uri); ok && (!strings.Contains(uri, "://") || strings.Contains(uri, "/v1beta/files/")) {
				file, err := storedFileData(c.Request.Context(), id)
				if errors.As(err, new(missingFileError)) {
					return "", nil, geminiFileNotFound(id)
				}
				if err != nil {
					return "", nil, err
				}
				if part.FileData.MimeType != "" {
					file.MimeType = part.FileData.MimeType
				}
				files = append(files, *file)
				builder.WriteString("[File]")
				continue
			}
			data, err := fetchRemoteMedia(c.Request.Context(), client, uri)
			if err != nil {
				return "", nil, fmt.Errorf("下载远程文件失败: %w", err)
			}
			filename := fmt.Sprintf("file_%d%s", time.Now().UnixNano(), mimeTypeToExt(part.FileData.MimeType))
			files = append(files, gemini.FileData{Data: data, FileName: filename, MimeType: part.FileData.MimeType})
			builder.WriteString("[File]")
		}
	}
	return builder.String(), files, nil
}

func geminiToolBridge(request GeminiGenerateContentRequest) (ToolBridge, []string, error) {
	bridge := ToolBridge{Choice: "auto"}
	var unsupported []string
	if len(request.GenerationConfig) > 0 && string(request.GenerationConfig) != "null" {
		var config map[string]json.RawMessage
		if err := json.Unmarshal(request.GenerationConfig, &config); err != nil {
			return bridge, nil, err
		}
		for field := range config {
			if field == "responseMimeType" || field == "responseJsonSchema" || field == "responseSchema" || field == "responseFormat" || field == "responseModalities" || field == "thinkingConfig" || field == "imageConfig" || field == "candidateCount" || field == "stopSequences" || field == "maxOutputTokens" {
				continue
			}
			unsupported = append(unsupported, "generationConfig."+field)
		}
		if raw, ok := config["responseModalities"]; ok && len(raw) > 0 && string(raw) != "null" {
			var modalities []string
			if err := json.Unmarshal(raw, &modalities); err != nil {
				return bridge, nil, fmt.Errorf("generationConfig.responseModalities 必须是字符串数组")
			}
			var hasImage, hasText bool
			for _, modality := range modalities {
				switch strings.ToUpper(strings.TrimSpace(modality)) {
				case "IMAGE":
					hasImage = true
				case "TEXT":
					hasText = true
				}
			}
			if hasImage && !hasText {
				bridge.ImageOnly = true
			}
		}
		var imageConfig map[string]json.RawMessage
		if len(config["imageConfig"]) > 0 && string(config["imageConfig"]) != "null" {
			if err := json.Unmarshal(config["imageConfig"], &imageConfig); err != nil {
				return bridge, nil, fmt.Errorf("generationConfig.imageConfig 必须是对象")
			}
		}
		for field := range imageConfig {
			if field != "aspectRatio" && field != "outputMimeType" {
				unsupported = append(unsupported, "generationConfig.imageConfig."+field)
			}
		}
		var rawAspectRatio string
		_ = json.Unmarshal(imageConfig["aspectRatio"], &rawAspectRatio)
		bridge.AspectRatio = normalizeGeminiAspectRatio(rawAspectRatio)
		if rawOutMime := imageConfig["outputMimeType"]; len(rawOutMime) > 0 && string(rawOutMime) != "null" {
			var outMime string
			if err := json.Unmarshal(rawOutMime, &outMime); err != nil {
				return bridge, nil, fmt.Errorf("generationConfig.imageConfig.outputMimeType 必须是字符串")
			}
			outMime = strings.ToLower(strings.TrimSpace(outMime))
			if outMime != "" && outMime != "image/gif" && outMime != "image/png" && outMime != "image/jpeg" && outMime != "image/webp" {
				unsupported = append(unsupported, "generationConfig.imageConfig.outputMimeType")
			}
		}
		if raw, ok := config["maxOutputTokens"]; ok {
			if err := json.Unmarshal(raw, &bridge.MaxTokens); err != nil {
				return bridge, nil, fmt.Errorf("generationConfig.maxOutputTokens 必须是整数")
			}
		}
		if raw, ok := config["stopSequences"]; ok {
			if err := json.Unmarshal(raw, &bridge.Stop); err != nil {
				return bridge, nil, fmt.Errorf("generationConfig.stopSequences 必须是字符串数组")
			}
		}
		var mime string
		_ = json.Unmarshal(config["responseMimeType"], &mime)
		schema := config["responseJsonSchema"]
		if len(schema) == 0 && len(config["responseSchema"]) > 0 {
			converted, err := geminiSchema(config["responseSchema"])
			if err != nil {
				return bridge, nil, fmt.Errorf("responseSchema 无效: %w", err)
			}
			schema = converted
		}
		formats, err := geminiResponseFormats(config["responseFormat"])
		if err != nil {
			return bridge, nil, fmt.Errorf("responseFormat 无效: %w", err)
		}
		for _, format := range formats {
			if format.Text != nil {
				if format.Text.MIMEType != "" {
					mime = geminiResponseFormatValue(format.Text.MIMEType)
				}
				if len(format.Text.Schema) > 0 {
					if schema, err = geminiSchema(format.Text.Schema); err != nil {
						return bridge, nil, fmt.Errorf("responseFormat.text.schema 无效: %w", err)
					}
				}
			}
			if format.Image != nil {
				if format.Image.AspectRatio != "" {
					bridge.AspectRatio = normalizeGeminiAspectRatio(geminiResponseFormatValue(format.Image.AspectRatio))
				}
				if format.Image.ImageSize != "" {
					unsupported = append(unsupported, "generationConfig.responseFormat.image.imageSize")
				}
			}
			if len(format.Video) > 0 {
				unsupported = append(unsupported, "generationConfig.responseFormat.video")
			}
		}
		switch {
		case strings.HasPrefix(strings.ToLower(strings.TrimSpace(mime)), "image/"):
		case mime == "text/x.enum":
			var enum struct {
				Enum []string `json:"enum"`
			}
			if err := json.Unmarshal(schema, &enum); err != nil || len(enum.Enum) == 0 {
				return bridge, nil, fmt.Errorf("text/x.enum 需要带 enum 的 responseSchema")
			}
			bridge.Enum = enum.Enum
		case mime == "application/json" || len(schema) > 0:
			bridge.JSONSchema = schema
			if len(bridge.JSONSchema) == 0 {
				bridge.JSONSchema = json.RawMessage(`{}`)
			}
		}
	}
	if len(request.Tools) > 0 && string(request.Tools) != "null" {
		var groups []map[string]json.RawMessage
		if err := json.Unmarshal(request.Tools, &groups); err != nil {
			return bridge, nil, err
		}
		for _, group := range groups {
			for field := range group {
				switch field {
				case "functionDeclarations", "googleSearch", "googleSearchRetrieval", "codeExecution", "urlContext":
				default:
					return bridge, nil, fmt.Errorf("不支持的 Gemini 工具组 %q", field)
				}
			}
			if len(group["googleSearch"]) > 0 || len(group["googleSearchRetrieval"]) > 0 {
				bridge.WebSearch = true
			}
			if len(group["urlContext"]) > 0 {
				bridge.URLContext = true
			}
			if len(group["codeExecution"]) > 0 {
				bridge.CodeExecution = true
			}
			var declarations []struct {
				Name                 string          `json:"name"`
				Description          string          `json:"description"`
				Parameters           json.RawMessage `json:"parameters"`
				ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
			}
			if err := json.Unmarshal(group["functionDeclarations"], &declarations); err != nil && len(group["functionDeclarations"]) > 0 {
				return bridge, nil, err
			}
			for _, function := range declarations {
				parameters, err := geminiSchema(function.Parameters)
				if err != nil {
					return bridge, nil, fmt.Errorf("函数 %q 的 parameters 无效: %w", function.Name, err)
				}
				if len(function.ParametersJSONSchema) > 0 {
					parameters = function.ParametersJSONSchema
				}
				bridge.Definitions = append(bridge.Definitions, ToolDefinition{Name: function.Name, Description: function.Description, Parameters: parameters})
			}
		}
	}
	if len(request.ToolConfig) > 0 && string(request.ToolConfig) != "null" {
		var rawConfig map[string]json.RawMessage
		if err := json.Unmarshal(request.ToolConfig, &rawConfig); err != nil {
			return bridge, nil, err
		}
		for field := range rawConfig {
			if field != "functionCallingConfig" && field != "retrievalConfig" {
				unsupported = append(unsupported, "toolConfig."+field)
			}
		}
		var retrieval struct {
			LatLng *struct {
				Latitude  float64 `json:"latitude"`
				Longitude float64 `json:"longitude"`
			} `json:"latLng"`
			LanguageCode string `json:"languageCode"`
		}
		if len(rawConfig["retrievalConfig"]) > 0 && string(rawConfig["retrievalConfig"]) != "null" {
			if err := json.Unmarshal(rawConfig["retrievalConfig"], &retrieval); err != nil {
				return bridge, nil, err
			}
		}
		if retrieval.LatLng != nil {
			bridge.SearchLocation = fmt.Sprintf("%g, %g", retrieval.LatLng.Latitude, retrieval.LatLng.Longitude)
		}
		if retrieval.LanguageCode != "" {
			unsupported = append(unsupported, "toolConfig.retrievalConfig.languageCode")
		}
		var functionConfig map[string]json.RawMessage
		if len(rawConfig["functionCallingConfig"]) > 0 && string(rawConfig["functionCallingConfig"]) != "null" {
			if err := json.Unmarshal(rawConfig["functionCallingConfig"], &functionConfig); err != nil {
				return bridge, nil, err
			}
		}
		for field := range functionConfig {
			if field != "mode" && field != "allowedFunctionNames" {
				unsupported = append(unsupported, "toolConfig.functionCallingConfig."+field)
			}
		}
		var mode string
		var allowedNames []string
		_ = json.Unmarshal(functionConfig["mode"], &mode)
		_ = json.Unmarshal(functionConfig["allowedFunctionNames"], &allowedNames)
		switch strings.ToUpper(mode) {
		case "NONE":
			bridge.Choice = "none"
		case "ANY":
			bridge.Choice = "required"
			if len(allowedNames) == 1 {
				bridge.Choice = explicitChoicePrefix + allowedNames[0]
			}
		case "", "AUTO", "VALIDATED", "MODE_UNSPECIFIED":
		default:
			return bridge, nil, fmt.Errorf("不支持的 functionCallingConfig.mode %q", mode)
		}
		if len(allowedNames) > 0 {
			allowed := make(map[string]struct{}, len(allowedNames))
			for _, name := range allowedNames {
				allowed[name] = struct{}{}
			}
			filtered := make([]ToolDefinition, 0, len(allowed))
			for _, definition := range bridge.Definitions {
				if _, ok := allowed[definition.Name]; ok {
					filtered = append(filtered, definition)
					delete(allowed, definition.Name)
				}
			}
			if len(allowed) != 0 {
				return bridge, nil, fmt.Errorf("allowedFunctionNames 包含未声明的工具")
			}
			bridge.Definitions = filtered
		}
	}
	sort.Strings(unsupported)
	return bridge, unsupported, nil
}

func buildGeminiResponse(result generationResult, bridge ToolBridge, includeThoughts bool) (gin.H, error) {
	primary := result.Accumulator.Primary()
	if err := validateHostedOutput(primary, bridge); err != nil {
		return nil, err
	}
	content, calls, err := bridge.truncated(result.Truncated).Parse(primary.Text)
	if err != nil {
		return nil, err
	}
	calls = assignToolCallIDs(calls, result.ResponseID)
	parts := make([]gin.H, 0)
	if includeThoughts && primary.Thought != "" {
		parts = append(parts, gin.H{"text": primary.Thought, "thought": true})
	}
	displayText := content
	if bridge.ImageOnly && hasGeneratedImage(primary) {
		displayText = ""
	}
	for _, part := range geminiStructuredParts(displayText, primary) {
		parts = append(parts, geminiOutputPart(part))
	}
	for index, call := range calls {
		var arguments map[string]interface{}
		_ = json.Unmarshal(call.Arguments, &arguments)
		part := gin.H{"functionCall": gin.H{"id": call.ID, "name": call.Name, "args": arguments}}
		if index == 0 {
			part["thoughtSignature"] = thinkingSignature(result.ResponseID, 0)
		}
		parts = append(parts, part)
	}
	if len(calls) == 0 && len(parts) > 0 {
		parts[len(parts)-1]["thoughtSignature"] = thinkingSignature(result.ResponseID, 0)
	}
	finish := "STOP"
	if result.Truncated && len(calls) == 0 {
		finish = "MAX_TOKENS"
	}
	candidate := gin.H{"content": gin.H{"role": "model", "parts": parts}, "finishReason": finish, "index": 0}
	if len(primary.Citations) > 0 {
		candidate["groundingMetadata"] = geminiGroundingMetadata(content, primary.Citations)
	}
	response := gin.H{
		"candidates":   []gin.H{candidate},
		"modelVersion": cmp.Or(result.ProviderModel, result.Model), "responseId": result.ResponseID,
	}
	if result.ConversationID != "" {
		response["conversationId"] = result.ConversationID
	}
	response["usageMetadata"] = geminiUsage(result.Accumulator.Usage)
	return response, nil
}

// geminiStructuredParts 返回候选输出的有序内容段：正文按代码与媒体的插入位置切分，代码为 executableCode，同一索引的执行输出合并为一个 codeExecutionResult，已下载为 data URL 的媒体为 inlineData
func geminiStructuredParts(text string, output CandidateOutput) []GeminiPart {
	if hasGeneratedImage(output) && strings.TrimSpace(text) == "" {
		text = ""
	}
	runes := []rune(text)
	parts := make([]GeminiPart, 0, len(output.Codes)+len(output.Media)+1)
	cursor := 0
	emittedResults := make(map[int]struct{})
	for _, insert := range candidateInserts(output) {
		offset := insert.offset
		if offset < 0 || offset > len(runes) {
			offset = len(runes)
		}
		if offset > cursor {
			parts = append(parts, GeminiPart{Text: string(runes[cursor:offset])})
			cursor = offset
		}
		if insert.code != nil {
			if insert.code.Type == gemini.CodeReference {
				parts = append(parts, GeminiPart{ExecutableCode: geminiExecutableCode(*insert.code)})
			} else if _, ok := emittedResults[insert.code.Index]; !ok {
				emittedResults[insert.code.Index] = struct{}{}
				parts = append(parts, GeminiPart{CodeResult: geminiCodeResult(output.Codes, insert.code.Index)})
			}
		} else if insert.media != nil {
			mimeType, data, ok := splitDataURL(insert.media.URL)
			if ok {
				parts = append(parts, GeminiPart{InlineData: &GeminiInlineData{MimeType: mimeType, Data: data}})
			}
		}
	}
	if cursor < len(runes) {
		parts = append(parts, GeminiPart{Text: string(runes[cursor:])})
	}
	return parts
}

// geminiOutputPart 返回正文、代码、代码结果或内联媒体内容段在 Gemini 响应中的对象
func geminiOutputPart(part GeminiPart) gin.H {
	switch {
	case part.ExecutableCode != nil:
		return gin.H{"executableCode": gin.H{"language": part.ExecutableCode.Language, "code": part.ExecutableCode.Code}}
	case part.CodeResult != nil:
		return gin.H{"codeExecutionResult": gin.H{"outcome": part.CodeResult.Outcome, "output": part.CodeResult.Output}}
	case part.InlineData != nil:
		return gin.H{"inlineData": gin.H{"mimeType": part.InlineData.MimeType, "data": part.InlineData.Data}}
	}
	return gin.H{"text": part.Text}
}

// geminiCodeResult 返回同一索引的代码执行输出合并成的结果，含 stderr 时为 OUTCOME_FAILED
func geminiCodeResult(codes []CodeOutput, index int) *GeminiCodeExecutionResult {
	outcome := "OUTCOME_OK"
	var output strings.Builder
	for _, code := range codes {
		if code.Index != index || code.Type == gemini.CodeReference || code.Content == "" {
			continue
		}
		if output.Len() > 0 {
			output.WriteByte('\n')
		}
		if code.Type == gemini.CodeStderr {
			outcome = "OUTCOME_FAILED"
			output.WriteString("stderr:\n")
		}
		output.WriteString(code.Content)
	}
	return &GeminiCodeExecutionResult{Outcome: outcome, Output: output.String()}
}

// geminiExecutableCode 返回代码段对应的 executableCode，Python 以外的语言为 LANGUAGE_UNSPECIFIED
func geminiExecutableCode(code CodeOutput) *GeminiExecutableCode {
	language := strings.ToUpper(strings.TrimSpace(code.Language))
	if language != "PYTHON" {
		language = "LANGUAGE_UNSPECIFIED"
	}
	return &GeminiExecutableCode{Language: language, Code: code.Content}
}

// geminiStreamWriter 按 alt=sse 输出 SSE 事件，未指定时与官方一样输出逐个对象的 JSON 数组
type geminiStreamWriter struct {
	c       *gin.Context
	w       http.ResponseWriter
	sse     bool
	written bool
	closed  bool
}

// newGeminiStreamWriter 写入流式响应头
func newGeminiStreamWriter(c *gin.Context, sse bool) *geminiStreamWriter {
	if sse {
		setSSEHeaders(c)
	} else {
		c.Header("Content-Type", "application/json; charset=UTF-8")
		c.Header("Cache-Control", "no-cache")
	}
	return &geminiStreamWriter{c: c, w: c.Writer, sse: sse}
}

// write 输出一个 GenerateContentResponse
func (w *geminiStreamWriter) write(payload interface{}) error {
	payload = fieldorder.Official("gemini", payload)
	if w.sse {
		return writeSSEJSON(w.w, payload)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	prefix := "["
	if w.written {
		prefix = "\r\n,\r\n"
	}
	w.written = true
	if _, err := io.WriteString(w.w, prefix+string(data)); err != nil {
		return err
	}
	return streamio.Flush(w.w)
}

// close 结束 JSON 数组
func (w *geminiStreamWriter) close() {
	if w.sse || w.closed {
		return
	}
	w.closed = true
	tail := "\r\n]"
	if !w.written {
		tail = "[]"
	}
	if _, err := io.WriteString(w.w, tail); err == nil {
		_ = streamio.Flush(w.w)
	}
}

// delta 输出第 index 个候选的一段正文或思考增量
func (w *geminiStreamWriter) delta(responseID string, model string, index int, event gemini.Event) error {
	part := gin.H{"text": event.Delta}
	if event.Kind == gemini.EventThought {
		part["thought"] = true
	}
	return w.write(gin.H{
		"candidates": []gin.H{{"content": gin.H{"role": "model", "parts": []gin.H{part}}, "index": index}},
		"responseId": responseID, "modelVersion": model,
	})
}

// fail 输出 Google 错误对象
func (w *geminiStreamWriter) fail(status int, statusName string, err error) error {
	return w.write(gin.H{"error": geminiErrorObject(status, statusName, err.Error(), retryAfterFor(w.c, status))})
}

// projectGeminiStreamTail 把完整回答改写为流的最后一块：去掉已在流中发出的正文与思考，带思考签名的部分保留为空文本，没有剩余部分时写一个空文本部分，google-genai 的对话历史跳过没有 parts 的块
func projectGeminiStreamTail(response gin.H, projection *streamProjection) gin.H {
	candidates, _ := response["candidates"].([]gin.H)
	for _, candidate := range candidates {
		content, _ := candidate["content"].(gin.H)
		parts, _ := content["parts"].([]gin.H)
		filtered := make([]gin.H, 0, len(parts))
		remainingTextRunes := projection.textRunes
		for _, part := range parts {
			_, hasText := part["text"]
			thought, _ := part["thought"].(bool)
			if hasText && thought && !projection.bufferThought {
				if _, signed := part["thoughtSignature"]; !signed {
					continue
				}
				part["text"] = ""
			}
			if hasText && !thought {
				if !projection.bufferText {
					if _, signed := part["thoughtSignature"]; !signed {
						continue
					}
					part["text"] = ""
					filtered = append(filtered, part)
					continue
				}
				text, _ := part["text"].(string)
				runes := []rune(text)
				if remainingTextRunes >= len(runes) {
					remainingTextRunes -= len(runes)
					if _, signed := part["thoughtSignature"]; signed {
						part["text"] = ""
						filtered = append(filtered, part)
					}
					continue
				}
				text = string(runes[remainingTextRunes:])
				remainingTextRunes = 0
				if text == "" {
					continue
				}
				part["text"] = text
			}
			filtered = append(filtered, part)
		}
		if len(filtered) == 0 {
			filtered = append(filtered, gin.H{"text": ""})
		}
		content["parts"] = filtered
	}
	return response
}

func geminiUsage(usage *gemini.Usage) gin.H {
	return gin.H{
		"promptTokenCount": usage.PromptTokens, "candidatesTokenCount": usage.CompletionTokens,
		"thoughtsTokenCount": usage.ThoughtTokens,
		"totalTokenCount":    usage.PromptTokens + usage.CompletionTokens + usage.ThoughtTokens,
	}
}

// mimeTypeToExt 返回附件文件名使用的扩展名，图片、PDF、文本、Office 文档与音视频之外的类型为 .bin
func mimeTypeToExt(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/markdown":
		return ".md"
	case "text/csv":
		return ".csv"
	case "application/json":
		return ".json"
	case "application/rtf", "text/rtf":
		return ".rtf"
	case "application/msword":
		return ".doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return ".docx"
	case "application/vnd.ms-excel":
		return ".xls"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return ".xlsx"
	case "application/vnd.ms-powerpoint":
		return ".ppt"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return ".pptx"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/ogg":
		return ".ogg"
	case "audio/flac":
		return ".flac"
	case "audio/aac":
		return ".aac"
	case "audio/amr":
		return ".amr"
	case "audio/aiff":
		return ".aiff"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	case "video/mp4":
		return ".mp4"
	case "audio/webm", "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	default:
		return ".bin"
	}
}

func splitDataURL(value string) (string, string, bool) {
	if !strings.HasPrefix(value, "data:") {
		return "", "", false
	}
	metadata, data, ok := strings.Cut(strings.TrimPrefix(value, "data:"), ",")
	if !ok {
		return "", "", false
	}
	mimeType := strings.TrimSuffix(metadata, ";base64")
	if mimeType == metadata {
		return "", "", false
	}
	return mimeType, data, true
}
