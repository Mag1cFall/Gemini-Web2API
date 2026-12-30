package adapter

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/fieldorder"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"github.com/Mag1cFall/Gemini-Web2API/internal/streamio"
	"github.com/gin-gonic/gin"
)

// ResponsesTool 表示 Responses API 函数工具
type ResponsesTool struct {
	Type              string          `json:"type"`
	Name              string          `json:"name"`
	Description       string          `json:"description,omitempty"`
	Parameters        json.RawMessage `json:"parameters"`
	Action            string          `json:"action,omitempty"`
	Background        string          `json:"background,omitempty"`
	InputFidelity     string          `json:"input_fidelity,omitempty"`
	InputImageMask    json.RawMessage `json:"input_image_mask,omitempty"`
	ImageModel        string          `json:"model,omitempty"`
	Moderation        string          `json:"moderation,omitempty"`
	OutputCompression *int            `json:"output_compression,omitempty"`
	OutputFormat      string          `json:"output_format,omitempty"`
	PartialImages     *int            `json:"partial_images,omitempty"`
	Quality           string          `json:"quality,omitempty"`
	Size              string          `json:"size,omitempty"`
	Format            json.RawMessage `json:"format,omitempty"`
	Tools             []ResponsesTool `json:"tools,omitempty"`
	Filters           json.RawMessage `json:"filters,omitempty"`
	UserLocation      json.RawMessage `json:"user_location,omitempty"`
	DisplayWidth      int             `json:"display_width,omitempty"`
	DisplayHeight     int             `json:"display_height,omitempty"`
	Environment       json.RawMessage `json:"environment,omitempty"`
}

// ResponsesRequest 表示 OpenAI Responses 请求
type ResponsesRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       string          `json:"instructions,omitempty"`
	Stream             bool            `json:"stream"`
	Tools              []ResponsesTool `json:"tools,omitempty"`
	ToolChoice         json.RawMessage `json:"tool_choice,omitempty"`
	Text               json.RawMessage `json:"text,omitempty"`
	Conversation       json.RawMessage `json:"conversation,omitempty"`
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	MaxOutputTokens    *int            `json:"max_output_tokens,omitempty"`
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"top_p,omitempty"`
	Reasoning          json.RawMessage `json:"reasoning,omitempty"`
	Truncation         string          `json:"truncation,omitempty"`
	ParallelToolCalls  *bool           `json:"parallel_tool_calls,omitempty"`
	Store              *bool           `json:"store,omitempty"`
	Background         bool            `json:"background,omitempty"`
	Metadata           json.RawMessage `json:"metadata,omitempty"`
	// toolsChanged 仅记录本次隐式续接的匹配结果，前后台生成共用，不进入请求 JSON。
	toolsChanged bool
}

// ResponsesHandler 处理 OpenAI Responses API，store 不为 false 的响应写入账本库，background 为 true 时立即返回 queued
func ResponsesHandler(pool *balancer.AccountPool, store *requestdb.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		var request ResponsesRequest
		err := decodeRequest(c, &request)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		suffix, err := takeModelSuffix(&request.Model)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if !request.Background || request.Stream {
			logging.FromContext(c.Request.Context()).Begin("responses", request.Model, request.Stream, responsesInputCount(request.Input), len(request.Tools))
		}
		bindScope(c, pool, request.Model)
		if request.Model == "" {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "model is required")
			return
		}
		if len(request.Input) == 0 && strings.TrimSpace(request.Instructions) == "" {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "input 与 instructions 不能同时为空")
			return
		}
		if err := continuationInputError("X-Conversation-ID", c.GetHeader("X-Conversation-ID")); err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := awaitModel(c, pool, request.Model); err != nil {
			writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
			return
		}
		thinkingLevel, includeThoughts, thinkingExplicit, err := responsesThinkingSettings(request)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		thinkingLevel, includeThoughts = suffix.apply(thinkingLevel, includeThoughts)
		thinkingExplicit = thinkingExplicit || suffix.level != 0

		bridge, err := responsesToolBridge(request)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		setUnsupportedParameters(c, unsupportedResponsesParameters(request))
		conversationID, err := responsesConversationID(request.Conversation)
		if err != nil {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		sessionKey := conversationKey(request.PreviousResponseID, conversationID, c.GetHeader("X-Conversation-ID"))
		var turns []historyTurn
		if sessionKey == "" {
			turns = responsesHistoryTurns(request.Input)
			sessionKey, request.toolsChanged = continuedHistoryMatch(c.Request.Context(), request.Instructions, bridge, turns)
		}
		rebuilt, instructionsChanged := rebuiltResponsesRequest(c.Request.Context(), store, request, conversationID)
		if rebuilt == nil && request.PreviousResponseID != "" && sessionKey == "" {
			writeResponseNotFound(c, request.PreviousResponseID)
			return
		}
		policy := previousResponsePolicy(request.PreviousResponseID)
		if rebuilt != nil {
			policy = sessionRebuild
			if instructionsChanged {
				sessionKey = ""
			}
		}
		responseID := fmt.Sprintf("resp_%d", time.Now().UnixNano())
		created := time.Now().Unix()
		media := generationMedia{requireImage: bridge.RequireImageGeneration, aspectRatio: bridge.AspectRatio, thinkingExplicit: thinkingExplicit}
		if request.Background && !request.Stream {
			startBackgroundResponse(c, pool, store, request, responsesRun{
				id: responseID, created: created, sessionKey: sessionKey, policy: policy, rebuilt: rebuilt, media: media,
				thinkingLevel: thinkingLevel, bridge: bridge, includeThoughts: includeThoughts, turns: turns,
			})
			return
		}
		ctx := c.Request.Context()

		if request.Stream {
			setSSEHeaders(c)
			if request.Background {
				var done func()
				ctx, done = detachStream(c, responseID)
				defer done()
				running := responseShell(responseID, publicModelID(pool, request.Model), created, "in_progress")
				applyRequestFields(running, request)
				saveResponse(ctx, store, request, responseID, created, running)
			}
			stream, stop := startStreamWriter(c, openAIKeepalive, !request.Background)
			defer stop()
			writer := responseSequenceWriter{writer: c.Writer}
			streamModel := publicModelID(pool, request.Model)
			startStatus := "in_progress"
			if request.Background {
				startStatus = "queued"
			}
			if err := writer.startWith(responseID, streamModel, created, startStatus, request); err != nil {
				return
			}
			stream.setPulse(writer.progress)
			projection := newStreamProjection(bridge, includeThoughts)
			if isLocalMCPModel(request.Model) {
				projection.holdForLocalMCP()
			}
			result, accountID, err := runGeneration(
				ctx, pool, sessionKey, policy, request.Model, responseID, media, thinkingLevel, bridge,
				responsesPrompt(c, request, rebuilt, sessionKey, bridge), func(event gemini.Event) error {
					if !usageOnly(event) {
						stream.release()
					}
					if event.Kind == gemini.EventImageProgress {
						projection.bufferText = true
						if bridge.disallowsHostedTools() {
							projection.bufferThought = true
							return nil
						}
						return writer.imageProgress(event.Phase)
					}
					return projection.project(event, func(event gemini.Event) error {
						return writer.live(event)
					})
				},
				projection,
			)
			c.Set("account_id", accountID)
			if err != nil {
				if stream.reject() {
					writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
					return
				}
				saveFailedResponse(ctx, store, request, responseID, created, writer.fail(c, err))
				return
			}
			if err := inlineResultMedia(ctx, &result); err != nil {
				saveFailedResponse(ctx, store, request, responseID, created, writer.fail(c, err))
				return
			}
			response, err := buildResponsesObject(responseID, created, request.PreviousResponseID, result, bridge, includeThoughts)
			if err != nil {
				saveFailedResponse(ctx, store, request, responseID, created, writer.fail(c, err))
				return
			}
			rememberHistory(c.Request.Context(), pool, result, request.Instructions, bridge, turns, projection)
			applyRequestFields(response, request)
			err = writer.settleOutput(response, result.Accumulator, projection)
			if !finishResponseJob(responseID) {
				saveResponse(ctx, store, request, responseID, created, response)
			}
			if err == nil {
				err = writer.finishOutput(response)
			}
			if err != nil {
				writer.fail(c, err)
			}
			return
		}

		defer startNonstreamKeepalive(c)()
		result, accountID, err := runGeneration(
			ctx, pool, sessionKey, policy, request.Model, responseID, media, thinkingLevel, bridge,
			responsesPrompt(c, request, rebuilt, sessionKey, bridge), nil, nil,
		)
		c.Set("account_id", accountID)
		if err != nil {
			writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
			return
		}

		if err := inlineResultMedia(c.Request.Context(), &result); err != nil {
			writeOpenAIError(c, http.StatusBadGateway, "media_download_error", err.Error())
			return
		}
		response, err := buildResponsesObject(responseID, created, request.PreviousResponseID, result, bridge, includeThoughts)
		if err != nil {
			writeOpenAIError(c, http.StatusBadGateway, "output_validation_error", err.Error())
			return
		}
		rememberHistory(c.Request.Context(), pool, result, request.Instructions, bridge, turns, nil)
		applyRequestFields(response, request)
		saveResponse(ctx, store, request, responseID, created, response)
		c.Header("X-Response-ID", responseID)
		c.Header("X-Conversation-ID", result.ConversationID)
		c.Header("X-Provider-Model", result.ProviderModel)
		c.JSON(http.StatusOK, fieldorder.Official("responses", response))
	}
}

// responsesPrompt 返回 Responses 请求的提示词构造函数：请求可由响应链重建时用重建后的完整输入
func responsesPrompt(c *gin.Context, request ResponsesRequest, rebuilt *ResponsesRequest, sessionKey string, bridge ToolBridge) func(*gemini.Client, bool) (string, []gemini.FileData, error) {
	if rebuilt != nil {
		request = *rebuilt
	}
	return func(client *gemini.Client, continuation bool) (string, []gemini.FileData, error) {
		return buildResponsesPrompt(c, client, request, continuation, bridge.declared(historyToolsDeclared(continuation, sessionKey, request.toolsChanged)))
	}
}

func buildResponsesPrompt(c *gin.Context, client *gemini.Client, request ResponsesRequest, continuation bool, bridge ToolBridge) (string, []gemini.FileData, error) {
	input, err := expandCompaction(request.Input)
	if err != nil {
		return "", nil, err
	}
	messages, err := responsesMessages(input, bridge.Definitions)
	if err != nil {
		return "", nil, err
	}
	if request.Instructions != "" && !continuation {
		instructions, _ := json.Marshal(request.Instructions)
		messages = append([]ChatMessage{{Role: "system", Content: instructions}}, messages...)
	}
	chatRequest := ChatRequest{Messages: messages, Model: request.Model}
	if request.Truncation == "auto" && !continuation && client != nil {
		chatRequest.TruncateTo = client.ContextWindow()
	}
	return buildOpenAIChatPrompt(c, client, chatRequest, continuation, bridge)
}

func responsesMessages(raw json.RawMessage, definitions []ToolDefinition) ([]ChatMessage, error) {
	qualified := func(namespace, name string) string {
		if full := namespace + "." + name; namespace != "" && slices.ContainsFunc(definitions, func(tool ToolDefinition) bool { return tool.Name == full }) {
			return full
		}
		return name
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		content, _ := json.Marshal(text)
		return []ChatMessage{{Role: "user", Content: content}}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("input 必须是字符串或输入项数组")
	}
	messages := make([]ChatMessage, 0, len(items))
	for index, item := range items {
		var envelope struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ID        string          `json:"id"`
			CallID    string          `json:"call_id"`
			Output    json.RawMessage `json:"output"`
			Name      string          `json:"name"`
			Namespace string          `json:"namespace"`
			Arguments json.RawMessage `json:"arguments"`
			Result    string          `json:"result"`
			Input     string          `json:"input"`
			Action    json.RawMessage `json:"action"`
			Actions   json.RawMessage `json:"actions"`
			Operation json.RawMessage `json:"operation"`
			Status    string          `json:"status"`
		}
		if err := json.Unmarshal(item, &envelope); err != nil {
			return nil, err
		}
		switch envelope.Type {
		case "", "message":
			messages = append(messages, ChatMessage{Role: envelope.Role, Content: envelope.Content})
		case "function_call_output":
			messages = append(messages, ChatMessage{Role: "tool", Content: envelope.Output, ToolCallID: envelope.CallID})
		case "function_call":
			var arguments string
			if len(envelope.Arguments) > 0 {
				if err := json.Unmarshal(envelope.Arguments, &arguments); err != nil {
					return nil, fmt.Errorf("function_call.arguments: %w", err)
				}
			}
			messages = append(messages, ChatMessage{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall(envelope.CallID, qualified(envelope.Namespace, envelope.Name), arguments)}})
		case "custom_tool_call", "local_shell_call", "shell_call", "apply_patch_call":
			name, arguments := responsesClientCall(envelope.Type, envelope.Input, envelope.Action, envelope.Operation)
			if name == "" {
				name = envelope.Name
			}
			messages = append(messages, ChatMessage{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall(cmp.Or(envelope.CallID, envelope.ID), qualified(envelope.Namespace, name), arguments)}})
		case "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output":
			output := envelope.Output
			if envelope.Type == "apply_patch_call_output" {
				output, _ = json.Marshal(gin.H{"status": envelope.Status, "output": json.RawMessage(rawObject(envelope.Output))})
			}
			messages = append(messages, ChatMessage{Role: "tool", Content: toolOutputContent(output), ToolCallID: cmp.Or(envelope.CallID, envelope.ID)})
		case "agent_message":
			content, err := agentMessageContent(envelope.Content)
			if err != nil {
				return nil, fmt.Errorf("agent_message: %w", err)
			}
			messages = append(messages, ChatMessage{Role: "user", Content: content})
		case "computer_call":
			arguments := rawObject(envelope.Action)
			if len(envelope.Actions) > 0 && string(envelope.Actions) != "null" {
				encoded, _ := json.Marshal(map[string]json.RawMessage{"actions": envelope.Actions})
				arguments = string(encoded)
			}
			messages = append(messages, ChatMessage{Role: "assistant", ToolCalls: []OpenAIToolCall{responsesPriorToolCall(cmp.Or(envelope.CallID, envelope.ID), "computer", arguments)}})
		case "computer_call_output":
			content, err := computerScreenshotContent(envelope.Output)
			if err != nil {
				return nil, err
			}
			messages = append(messages, ChatMessage{Role: "tool", Content: content, ToolCallID: envelope.CallID})
		case "reasoning", "configuration_update", "additional_tools":
		case "compaction_trigger":
			if index != len(items)-1 {
				return nil, fmt.Errorf("compaction_trigger 必须是最后一个输入项")
			}
		case "code_interpreter_call", "web_search_call", "file_search_call", "mcp_call", "mcp_list_tools", "mcp_approval_request", "tool_search_call", "tool_search_output", "program", "program_output":
			messages = append(messages, ChatMessage{Role: "assistant", TranscriptItems: []json.RawMessage{append(json.RawMessage(nil), item...)}})
		case "mcp_approval_response":
			messages = append(messages, ChatMessage{Role: "user", TranscriptItems: []json.RawMessage{append(json.RawMessage(nil), item...)}})
		case "image_generation_call":
			content, err := responseImageContent(envelope.Result)
			if err != nil {
				return nil, err
			}
			messages = append(messages, ChatMessage{Role: "assistant", Content: content})
		default:
			return nil, fmt.Errorf("不支持的 input item 类型 %q", envelope.Type)
		}
	}
	return messages, nil
}

// agentMessageContent 把 Codex 智能体间消息的内容转为 input_text 片段，encrypted_content 中是本服务模型写出的消息原文
func agentMessageContent(raw json.RawMessage) (json.RawMessage, error) {
	var content []struct {
		Type             string `json:"type"`
		Text             string `json:"text"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, err
	}
	parts := make([]gin.H, 0, len(content))
	for _, part := range content {
		switch part.Type {
		case "input_text":
			parts = append(parts, gin.H{"type": "input_text", "text": part.Text})
		case "encrypted_content":
			parts = append(parts, gin.H{"type": "input_text", "text": part.EncryptedContent})
		default:
			return nil, fmt.Errorf("不支持的内容类型 %q", part.Type)
		}
	}
	return json.Marshal(parts)
}

// computerScreenshotContent 把 computer_call_output 的截图转为 input_image 内容段
func computerScreenshotContent(output json.RawMessage) (json.RawMessage, error) {
	var screenshot struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url,omitempty"`
		FileID   string `json:"file_id,omitempty"`
	}
	if err := json.Unmarshal(output, &screenshot); err != nil {
		return nil, fmt.Errorf("computer_call_output.output: %w", err)
	}
	screenshot.Type = "input_image"
	return json.Marshal([]any{screenshot})
}

func responseImageContent(result string) (json.RawMessage, error) {
	if strings.TrimSpace(result) == "" {
		return nil, fmt.Errorf("image_generation_call 缺少 result")
	}
	data, err := decodeBase64(result)
	if err != nil {
		return nil, fmt.Errorf("image_generation_call.result 不是有效 base64: %w", err)
	}
	mimeType := http.DetectContentType(data)
	return json.Marshal([]gin.H{
		{"type": "input_text", "text": "Previous generated image"},
		{"type": "input_image", "image_url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)},
	})
}

func responsesPriorToolCall(id string, name string, arguments string) OpenAIToolCall {
	call := OpenAIToolCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Arguments = name, arguments
	return call
}

func responsesToolBridge(request ResponsesRequest) (ToolBridge, error) {
	bridge := ToolBridge{Choice: openAIToolChoice(request.ToolChoice), SingleCall: request.ParallelToolCalls != nil && !*request.ParallelToolCalls}
	if request.MaxOutputTokens != nil {
		bridge.MaxTokens = *request.MaxOutputTokens
	}
	addFunction := func(tool ResponsesTool, namespace string) error {
		if tool.Name == "" {
			return fmt.Errorf("function 工具 name 不能为空")
		}
		if tool.Type == "custom" {
			bridge.Definitions = append(bridge.Definitions, customToolDefinition(tool, namespace))
			return nil
		}
		parameters := tool.Parameters
		if len(parameters) == 0 {
			parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		bridge.Definitions = append(bridge.Definitions, ToolDefinition{Name: tool.Name, Description: tool.Description, Parameters: parameters, Namespace: namespace})
		return nil
	}
	for _, tool := range slices.Concat(request.Tools, additionalTools(request.Input)) {
		switch tool.Type {
		case "function", "custom":
			if err := addFunction(tool, ""); err != nil {
				return ToolBridge{}, err
			}
		case "local_shell", "shell", "apply_patch":
			bridge.Definitions = append(bridge.Definitions, responsesClientTools[tool.Type])
		case "computer", "computer_use_preview":
			bridge.Definitions = append(bridge.Definitions, computerToolDefinition(tool))
		case "namespace":
			for _, inner := range tool.Tools {
				if inner.Type != "function" && inner.Type != "custom" {
					return ToolBridge{}, fmt.Errorf("namespace %q 中不支持的工具 %q", tool.Name, inner.Type)
				}
				if err := addFunction(inner, tool.Name); err != nil {
					return ToolBridge{}, err
				}
			}
		case "code_interpreter":
			bridge.CodeExecution = true
		case "web_search", "web_search_preview", "web_search_2025_08_26", "web_search_preview_2025_03_11":
			var filters struct {
				AllowedDomains []string `json:"allowed_domains"`
			}
			_ = json.Unmarshal(tool.Filters, &filters)
			bridge.WebSearch, bridge.SearchDomains, bridge.SearchLocation = true, filters.AllowedDomains, searchLocation(tool.UserLocation)
		case "image_generation":
			bridge.ImageGeneration = true
			bridge.AspectRatio = tool.Size
		case "file_search", "mcp", "tool_search", "programmatic_tool_calling":
		default:
			return ToolBridge{}, fmt.Errorf("不支持的 Responses 工具 %q", tool.Type)
		}
	}
	if len(request.Text) > 0 && string(request.Text) != "null" {
		var textConfig struct {
			Format struct {
				Type   string          `json:"type"`
				Schema json.RawMessage `json:"schema"`
				Strict *bool           `json:"strict"`
			} `json:"format"`
		}
		if err := json.Unmarshal(request.Text, &textConfig); err != nil {
			return ToolBridge{}, err
		}
		switch textConfig.Format.Type {
		case "json_schema":
			bridge.JSONSchema = textConfig.Format.Schema
			if len(bridge.JSONSchema) == 0 || string(bridge.JSONSchema) == "null" {
				return ToolBridge{}, fmt.Errorf("text.format.schema 不能为空")
			}
			bridge.SchemaUnchecked = textConfig.Format.Strict == nil || !*textConfig.Format.Strict
		case "json_object":
			bridge.JSONSchema = json.RawMessage(`{"type":"object"}`)
		case "", "text":
		default:
			return ToolBridge{}, fmt.Errorf("不支持的 text.format.type %q", textConfig.Format.Type)
		}
	}
	if err := restrictAllowedTools(&bridge, request.ToolChoice); err != nil {
		return ToolBridge{}, err
	}
	qualifyNamespaces(bridge.Definitions)
	if bridge.hasTool(bridge.explicitTool()) {
		return bridge, nil
	}
	choice := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(bridge.Choice), explicitChoicePrefix))
	hostedChoice := false
	switch choice {
	case "image_generation":
		if !bridge.ImageGeneration {
			return ToolBridge{}, fmt.Errorf("tool_choice 选择了未声明的 image_generation")
		}
		bridge.RequireImageGeneration = true
		hostedChoice = true
	case "code_interpreter":
		if !bridge.CodeExecution {
			return ToolBridge{}, fmt.Errorf("tool_choice 选择了未声明的 code_interpreter")
		}
		bridge.RequireCodeExecution = true
		hostedChoice = true
	case "web_search", "web_search_preview":
		if !bridge.WebSearch {
			return ToolBridge{}, fmt.Errorf("tool_choice 选择了未声明的 web_search")
		}
		bridge.RequireWebSearch = true
		hostedChoice = true
	case "required", "any":
		hosted := 0
		for _, declared := range []bool{bridge.ImageGeneration, bridge.CodeExecution, bridge.WebSearch} {
			if declared {
				hosted++
			}
		}
		hostedChoice = hosted > 0 && len(bridge.Definitions) == 0
		if hostedChoice && hosted == 1 {
			bridge.RequireImageGeneration = bridge.ImageGeneration
			bridge.RequireCodeExecution = bridge.CodeExecution
			bridge.RequireWebSearch = bridge.WebSearch
		}
		bridge.RequireHostedTool = hostedChoice && hosted > 1
	}
	if hostedChoice {
		bridge.Choice = "auto"
	}
	return bridge, bridge.checkExplicitTool()
}

func buildResponsesObject(id string, created int64, previousResponseID string, result generationResult, bridge ToolBridge, includeThoughts bool) (gin.H, error) {
	primary := result.Accumulator.Primary()
	if err := validateHostedOutput(primary, bridge); err != nil {
		return nil, err
	}
	content, calls, err := bridge.truncated(result.Truncated).Parse(primary.Text)
	if err != nil {
		return nil, err
	}
	calls = assignToolCallIDs(calls, id)
	output := make([]gin.H, 0)
	if includeThoughts && primary.Thought != "" {
		output = append(output, gin.H{"id": "rs_" + id, "type": "reasoning", "summary": []gin.H{{"type": "summary_text", "text": primary.Thought}}})
	}
	if len(primary.Citations) > 0 {
		unique, _ := citationSources(primary.Citations)
		sources := make([]gin.H, len(unique))
		for index, citation := range unique {
			sources[index] = gin.H{"type": "url", "url": citation.URL}
		}
		output = append(output, gin.H{
			"id": "ws_" + id, "type": "web_search_call", "status": "completed",
			"action": gin.H{"type": "search", "query": "", "sources": sources},
		})
	}
	output = append(output, responseCodeInterpreterItems(primary, id)...)
	output = append(output, responseImageGenerationItems(primary, id)...)
	output = append(output, responsesMCPCallItems(result.MCPCalls)...)
	markdownOutput := responsesMarkdownOutput(primary)
	content = renderCandidateMarkdown(content, markdownOutput, 0)
	if strings.TrimSpace(content) != "" {
		parts := []gin.H{{"type": "output_text", "text": content, "annotations": responsesCitationAnnotations(content, primary.Citations)}}
		output = append(output, gin.H{"id": "msg_" + id, "type": "message", "status": "completed", "role": "assistant", "content": parts})
	}
	for _, call := range calls {
		output = append(output, responsesCallItem(call, bridge))
	}
	response := responseShell(id, result.Model, created, "completed")
	if previousResponseID != "" {
		response["previous_response_id"] = previousResponseID
	}
	response["completed_at"] = time.Now().Unix()
	if result.Truncated && len(calls) == 0 {
		response["status"], response["completed_at"], response["incomplete_details"] = "incomplete", nil, gin.H{"reason": "max_output_tokens"}
	}
	response["output"], response["provider_model"] = output, result.ProviderModel
	if result.ConversationID != "" {
		response["conversation_id"] = result.ConversationID
	}
	usage := result.Accumulator.Usage
	response["usage"] = gin.H{
		"input_tokens": usage.PromptTokens, "output_tokens": usage.OutputTokens(), "total_tokens": usage.PromptTokens + usage.OutputTokens(),
		"input_tokens_details": gin.H{"cached_tokens": 0}, "output_tokens_details": gin.H{"reasoning_tokens": usage.ThoughtTokens},
	}
	return response, nil
}

func responseImageGenerationItems(output CandidateOutput, responseID string) []gin.H {
	items := make([]gin.H, 0)
	for _, media := range output.Media {
		if media.Type != gemini.MediaGeneratedImage {
			continue
		}
		mimeType, data, ok := splitDataURL(media.URL)
		if !ok {
			continue
		}
		item := gin.H{
			"id": fmt.Sprintf("ig_%s_%d", responseID, len(items)), "type": "image_generation_call",
			"status": "completed", "result": data,
		}
		if format, ok := strings.CutPrefix(strings.ToLower(mimeType), "image/"); ok && format != "" {
			item["output_format"] = format
		}
		items = append(items, item)
	}
	return items
}

func responsesMarkdownOutput(output CandidateOutput) CandidateOutput {
	output.Codes = nil
	media := make([]gemini.Media, 0, len(output.Media))
	for _, item := range output.Media {
		if item.Type != gemini.MediaGeneratedImage {
			media = append(media, item)
		}
	}
	output.Media = media
	return output
}

func responseCodeInterpreterItems(output CandidateOutput, responseID string) []gin.H {
	type codeCall struct {
		index  int
		code   string
		logs   []gin.H
		failed bool
	}
	calls := make([]codeCall, 0)
	indexes := make(map[int]int)
	for _, event := range output.Codes {
		position, ok := indexes[event.Index]
		if !ok {
			position = len(calls)
			indexes[event.Index] = position
			calls = append(calls, codeCall{index: event.Index})
		}
		call := &calls[position]
		switch event.Type {
		case gemini.CodeReference:
			call.code = event.Content
		case gemini.CodeStdout:
			call.logs = append(call.logs, gin.H{"type": "logs", "logs": event.Content})
		case gemini.CodeStderr:
			call.logs = append(call.logs, gin.H{"type": "logs", "logs": "stderr:\n" + event.Content})
			call.failed = true
		}
	}
	items := make([]gin.H, 0, len(calls))
	for _, call := range calls {
		status := "completed"
		if call.failed {
			status = "failed"
		}
		items = append(items, gin.H{
			"id": fmt.Sprintf("ci_%s_%d", responseID, call.index), "type": "code_interpreter_call",
			"status": status, "code": call.code, "container_id": "gemini_web", "outputs": call.logs,
		})
	}
	return items
}

func responsesCitationAnnotations(text string, citations []gemini.Citation) []gin.H {
	annotations := make([]gin.H, 0, len(citations))
	for _, citation := range citations {
		start, end := citationRange(text, citation)
		annotations = append(annotations, gin.H{
			"type": "url_citation", "start_index": start, "end_index": end,
			"title": citation.Title, "url": citation.URL,
		})
	}
	return annotations
}

func responsesConversationID(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return id, nil
	}
	var reference struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &reference); err != nil || reference.ID == "" {
		return "", fmt.Errorf("conversation 必须是字符串或包含 id 的对象")
	}
	return reference.ID, nil
}

func responseShell(id string, model string, created int64, status string) gin.H {
	return gin.H{
		"id": id, "object": "response", "created_at": created, "completed_at": nil, "status": status, "model": model,
		"output": []interface{}{}, "error": nil, "incomplete_details": nil, "instructions": nil, "metadata": gin.H{},
		"parallel_tool_calls": true, "previous_response_id": nil, "reasoning": nil,
		"temperature": 1, "text": gin.H{"format": gin.H{"type": "text"}}, "tool_choice": "auto", "tools": []interface{}{},
		"top_p": 1, "truncation": "disabled", "usage": nil,
	}
}

type responseSequenceWriter struct {
	// mu 串行化处理函数与保活协程的事件写出，保证序号连续
	mu       sync.Mutex
	writer   http.ResponseWriter
	sequence int
	// startAt 是开始写出的事件序号，流式取回保存的响应时为 starting_after 加 1
	startAt          int
	responseID       string
	model            string
	created          int64
	outputOrder      []string
	outputIndexes    map[string]int
	reasoningStarted bool
	// reasoningText 是已发出的思考摘要，reasoningDone 表示正文开始前已结束思考项，之后到达的思考不再发出
	reasoningText      strings.Builder
	reasoningDone      bool
	messagePartStarted bool
	imageStarted       bool
	imageGenerating    bool
	failed             bool
}

func (w *responseSequenceWriter) emit(eventType string, payload gin.H) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	payload["type"] = eventType
	payload["sequence_number"] = w.sequence
	w.sequence++
	if w.sequence <= w.startAt {
		return nil
	}
	data, err := json.Marshal(fieldorder.Official("responses", payload))
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w.writer, "event: %s\ndata: %s\n\n", eventType, data); err != nil {
		return err
	}
	return streamio.Flush(w.writer)
}

// startWith 发送 response.created 与 response.in_progress，后台响应的 created 状态为 queued
func (w *responseSequenceWriter) startWith(responseID string, model string, created int64, status string, request ResponsesRequest) error {
	w.responseID = responseID
	w.model = model
	w.created = created
	w.outputIndexes = make(map[string]int)
	shell := responseShell(responseID, model, created, status)
	applyRequestFields(shell, request)
	if err := w.emit("response.created", gin.H{"response": shell}); err != nil {
		return err
	}
	running := responseShell(responseID, model, created, "in_progress")
	applyRequestFields(running, request)
	return w.emit("response.in_progress", gin.H{"response": running})
}

// progress 在上游静默时以下一个序号重发 response.in_progress
func (w *responseSequenceWriter) progress() {
	_ = w.emit("response.in_progress", gin.H{"response": responseShell(w.responseID, w.model, w.created, "in_progress")})
}

func (w *responseSequenceWriter) live(event gemini.Event) error {
	if event.Kind == gemini.EventThought {
		return w.reasoningDelta(event.Delta)
	}
	return w.textDelta(event.Delta)
}

func (w *responseSequenceWriter) imageProgress(phase gemini.Phase) error {
	id := "ig_" + w.responseID + "_0"
	index, err := w.ensureOutputItem(id, gin.H{"id": id, "type": "image_generation_call", "status": "in_progress", "result": nil})
	if err != nil {
		return err
	}
	if !w.imageStarted {
		if err := w.emit("response.image_generation_call.in_progress", gin.H{"item_id": id, "output_index": index}); err != nil {
			return err
		}
		w.imageStarted = true
	}
	if phase == gemini.PhaseToolComplete && !w.imageGenerating {
		if err := w.emit("response.image_generation_call.generating", gin.H{"item_id": id, "output_index": index}); err != nil {
			return err
		}
		w.imageGenerating = true
	}
	return nil
}

// reasoningDelta 发出一段思考摘要；正文已开始后到达的思考不再发出，与官方一样一项结束后才开始下一项
func (w *responseSequenceWriter) reasoningDelta(delta string) error {
	if w.reasoningDone || w.messagePartStarted {
		return nil
	}
	w.reasoningText.WriteString(delta)
	id := "rs_" + w.responseID
	index, err := w.ensureOutputItem(id, gin.H{"id": id, "type": "reasoning", "status": "in_progress", "summary": []interface{}{}})
	if err != nil {
		return err
	}
	if !w.reasoningStarted {
		if err := w.emit("response.reasoning_summary_part.added", gin.H{"item_id": id, "output_index": index, "summary_index": 0, "part": gin.H{"type": "summary_text", "text": ""}}); err != nil {
			return err
		}
		w.reasoningStarted = true
	}
	return w.emit("response.reasoning_summary_text.delta", gin.H{"item_id": id, "output_index": index, "summary_index": 0, "delta": delta})
}

// textDelta 发出一段正文，正文开始前先结束已发出的思考项
func (w *responseSequenceWriter) textDelta(delta string) error {
	if w.reasoningStarted && !w.reasoningDone {
		if err := w.closeReasoning(); err != nil {
			return err
		}
	}
	id := "msg_" + w.responseID
	index, err := w.ensureOutputItem(id, gin.H{"id": id, "type": "message", "status": "in_progress", "role": "assistant", "content": []interface{}{}})
	if err != nil {
		return err
	}
	if !w.messagePartStarted {
		if err := w.emit("response.content_part.added", gin.H{"item_id": id, "output_index": index, "content_index": 0, "part": gin.H{"type": "output_text", "text": "", "annotations": []interface{}{}}}); err != nil {
			return err
		}
		w.messagePartStarted = true
	}
	return w.emit("response.output_text.delta", gin.H{"item_id": id, "output_index": index, "content_index": 0, "delta": delta, "logprobs": []interface{}{}})
}

// closeReasoning 以已发出的思考摘要结束思考项
func (w *responseSequenceWriter) closeReasoning() error {
	w.reasoningDone = true
	id := "rs_" + w.responseID
	index := w.outputIndexes[id]
	item := gin.H{"id": id, "type": "reasoning", "summary": []gin.H{{"type": "summary_text", "text": w.reasoningText.String()}}}
	if err := w.finishReasoning(index, item); err != nil {
		return err
	}
	return w.emit("response.output_item.done", gin.H{"output_index": index, "item": item})
}

func (w *responseSequenceWriter) ensureOutputItem(id string, item gin.H) (int, error) {
	if index, ok := w.outputIndexes[id]; ok {
		return index, nil
	}
	index := len(w.outputOrder)
	w.outputOrder = append(w.outputOrder, id)
	w.outputIndexes[id] = index
	if err := w.emit("response.output_item.added", gin.H{"output_index": index, "item": item}); err != nil {
		return 0, err
	}
	return index, nil
}

// fail 写出 response.failed 并返回其 error 对象
func (w *responseSequenceWriter) fail(c *gin.Context, err error) gin.H {
	failure := responsesFailure(c, err)
	if !w.failed {
		w.failed = true
		response := responseShell(w.responseID, w.model, w.created, "failed")
		response["error"] = failure
		_ = w.emit("response.failed", gin.H{"response": response})
	}
	return failure
}

// settleOutput 补发暂缓的思考与正文，再按已发出的事件确定最终输出：输出项按发出顺序排列，正文开始前已结束的思考项只保留已发出的摘要；保存与 finishOutput 写出的都是这一对象
func (w *responseSequenceWriter) settleOutput(response gin.H, accumulator *EventAccumulator, projection *streamProjection) error {
	primary := accumulator.Primary()
	if projection.includeThought && projection.bufferThought && primary.Thought != "" {
		if err := w.reasoningDelta(primary.Thought); err != nil {
			return err
		}
	}
	output, _ := response["output"].([]gin.H)
	if projection.bufferText && projection.sentText.Len() > 0 {
		for _, item := range output {
			if item["type"] != "message" {
				continue
			}
			parts, _ := item["content"].([]gin.H)
			if len(parts) > 0 {
				text, _ := parts[0]["text"].(string)
				if runes := []rune(text); projection.textRunes < len(runes) {
					if err := w.textDelta(string(runes[projection.textRunes:])); err != nil {
						return err
					}
				}
			}
			break
		}
	}
	output = w.orderOutput(output)
	for _, item := range output {
		if item["type"] == "reasoning" && w.reasoningDone {
			item["summary"] = []gin.H{{"type": "summary_text", "text": w.reasoningText.String()}}
		}
	}
	response["output"] = output
	return nil
}

// finishOutput 写出各输出项的其余事件与 response.completed 或 response.incomplete，正文开始前已结束的思考项不再写出
func (w *responseSequenceWriter) finishOutput(response gin.H) error {
	output, _ := response["output"].([]gin.H)
	for _, item := range output {
		id, _ := item["id"].(string)
		if item["type"] == "reasoning" && w.reasoningDone {
			continue
		}
		index, err := w.ensureOutputItem(id, addedResponseItem(item))
		if err != nil {
			return err
		}
		switch item["type"] {
		case "reasoning":
			if err := w.finishReasoning(index, item); err != nil {
				return err
			}
		case "message":
			if err := w.finishMessage(index, item); err != nil {
				return err
			}
		case "function_call":
			arguments, _ := item["arguments"].(string)
			if err := w.emit("response.function_call_arguments.delta", gin.H{"item_id": id, "output_index": index, "delta": arguments}); err != nil {
				return err
			}
			if err := w.emit("response.function_call_arguments.done", gin.H{"item_id": id, "output_index": index, "arguments": arguments, "name": item["name"]}); err != nil {
				return err
			}
		case "custom_tool_call":
			input, _ := item["input"].(string)
			if err := w.emit("response.custom_tool_call_input.delta", gin.H{"item_id": id, "output_index": index, "delta": input}); err != nil {
				return err
			}
			if err := w.emit("response.custom_tool_call_input.done", gin.H{"item_id": id, "output_index": index, "input": input}); err != nil {
				return err
			}
		case "mcp_call":
			arguments, _ := item["arguments"].(string)
			if err := w.emit("response.mcp_call.in_progress", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
			if err := w.emit("response.mcp_call_arguments.delta", gin.H{"item_id": id, "output_index": index, "delta": arguments}); err != nil {
				return err
			}
			if err := w.emit("response.mcp_call_arguments.done", gin.H{"item_id": id, "output_index": index, "arguments": arguments}); err != nil {
				return err
			}
			if item["error"] != nil {
				if err := w.emit("response.mcp_call.failed", gin.H{"item_id": id, "output_index": index}); err != nil {
					return err
				}
			} else {
				if err := w.emit("response.mcp_call.completed", gin.H{"item_id": id, "output_index": index}); err != nil {
					return err
				}
			}
		case "code_interpreter_call":
			code, _ := item["code"].(string)
			if err := w.emit("response.code_interpreter_call.in_progress", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
			if code != "" {
				if err := w.emit("response.code_interpreter_call_code.delta", gin.H{"item_id": id, "output_index": index, "delta": code}); err != nil {
					return err
				}
				if err := w.emit("response.code_interpreter_call_code.done", gin.H{"item_id": id, "output_index": index, "code": code}); err != nil {
					return err
				}
			}
			if err := w.emit("response.code_interpreter_call.interpreting", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
			if err := w.emit("response.code_interpreter_call.completed", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
		case "web_search_call":
			if err := w.emit("response.web_search_call.in_progress", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
			if err := w.emit("response.web_search_call.searching", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
			if err := w.emit("response.web_search_call.completed", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
		case "image_generation_call":
			if !w.imageStarted {
				if err := w.emit("response.image_generation_call.in_progress", gin.H{"item_id": id, "output_index": index}); err != nil {
					return err
				}
				w.imageStarted = true
			}
			if !w.imageGenerating {
				if err := w.emit("response.image_generation_call.generating", gin.H{"item_id": id, "output_index": index}); err != nil {
					return err
				}
				w.imageGenerating = true
			}
			if err := w.emit("response.image_generation_call.completed", gin.H{"item_id": id, "output_index": index}); err != nil {
				return err
			}
		}
		if err := w.emit("response.output_item.done", gin.H{"output_index": index, "item": item}); err != nil {
			return err
		}
	}
	if response["status"] == "incomplete" {
		return w.emit("response.incomplete", gin.H{"response": response})
	}
	return w.emit("response.completed", gin.H{"response": response})
}

func (w *responseSequenceWriter) finishReasoning(index int, item gin.H) error {
	id, _ := item["id"].(string)
	summaries, _ := item["summary"].([]gin.H)
	for summaryIndex, summary := range summaries {
		text, _ := summary["text"].(string)
		if !w.reasoningStarted {
			if err := w.emit("response.reasoning_summary_part.added", gin.H{"item_id": id, "output_index": index, "summary_index": summaryIndex, "part": gin.H{"type": "summary_text", "text": ""}}); err != nil {
				return err
			}
			if err := w.emit("response.reasoning_summary_text.delta", gin.H{"item_id": id, "output_index": index, "summary_index": summaryIndex, "delta": text}); err != nil {
				return err
			}
			w.reasoningStarted = true
		}
		if err := w.emit("response.reasoning_summary_text.done", gin.H{"item_id": id, "output_index": index, "summary_index": summaryIndex, "text": text}); err != nil {
			return err
		}
		if err := w.emit("response.reasoning_summary_part.done", gin.H{"item_id": id, "output_index": index, "summary_index": summaryIndex, "part": summary}); err != nil {
			return err
		}
	}
	return nil
}

func (w *responseSequenceWriter) finishMessage(index int, item gin.H) error {
	id, _ := item["id"].(string)
	parts, _ := item["content"].([]gin.H)
	for contentIndex, part := range parts {
		text, _ := part["text"].(string)
		if contentIndex != 0 || !w.messagePartStarted {
			emptyPart := gin.H{"type": "output_text", "text": "", "annotations": []interface{}{}}
			if err := w.emit("response.content_part.added", gin.H{"item_id": id, "output_index": index, "content_index": contentIndex, "part": emptyPart}); err != nil {
				return err
			}
			if err := w.emit("response.output_text.delta", gin.H{"item_id": id, "output_index": index, "content_index": contentIndex, "delta": text, "logprobs": []interface{}{}}); err != nil {
				return err
			}
		}
		annotations, _ := part["annotations"].([]gin.H)
		for annotationIndex, annotation := range annotations {
			if err := w.emit("response.output_text.annotation.added", gin.H{
				"item_id": id, "output_index": index, "content_index": contentIndex,
				"annotation_index": annotationIndex, "annotation": annotation,
			}); err != nil {
				return err
			}
		}
		if err := w.emit("response.output_text.done", gin.H{"item_id": id, "output_index": index, "content_index": contentIndex, "text": text, "logprobs": []interface{}{}}); err != nil {
			return err
		}
		if err := w.emit("response.content_part.done", gin.H{"item_id": id, "output_index": index, "content_index": contentIndex, "part": part}); err != nil {
			return err
		}
	}
	return nil
}

func (w *responseSequenceWriter) orderOutput(output []gin.H) []gin.H {
	byID := make(map[string]gin.H, len(output))
	for _, item := range output {
		id, _ := item["id"].(string)
		byID[id] = item
	}
	ordered := make([]gin.H, 0, len(output))
	for _, id := range w.outputOrder {
		if item, ok := byID[id]; ok {
			ordered = append(ordered, item)
			delete(byID, id)
		}
	}
	for _, item := range output {
		id, _ := item["id"].(string)
		if _, ok := byID[id]; ok {
			ordered = append(ordered, item)
			delete(byID, id)
		}
	}
	return ordered
}

func addedResponseItem(item gin.H) gin.H {
	added := gin.H{}
	for key, value := range item {
		added[key] = value
	}
	added["status"] = "in_progress"
	switch added["type"] {
	case "message":
		added["content"] = []interface{}{}
	case "reasoning":
		added["summary"] = []interface{}{}
	case "function_call":
		added["arguments"] = ""
	case "custom_tool_call":
		added["input"] = ""
	case "mcp_call":
		delete(added, "status")
		added["arguments"] = ""
		added["output"] = nil
		added["error"] = nil
	case "code_interpreter_call":
		added["code"] = ""
		added["outputs"] = nil
	case "image_generation_call":
		added["result"] = nil
	}
	return added
}

func unsupportedResponsesParameters(request ResponsesRequest) []string {
	var fields []string
	if request.Temperature != nil {
		fields = append(fields, "temperature")
	}
	if request.TopP != nil {
		fields = append(fields, "top_p")
	}
	for index, tool := range request.Tools {
		if tool.Type != "image_generation" {
			continue
		}
		prefix := fmt.Sprintf("tools[%d].", index)
		if tool.Action != "" {
			fields = append(fields, prefix+"action")
		}
		if tool.Background != "" {
			fields = append(fields, prefix+"background")
		}
		if tool.InputFidelity != "" {
			fields = append(fields, prefix+"input_fidelity")
		}
		if len(tool.InputImageMask) > 0 && string(tool.InputImageMask) != "null" {
			fields = append(fields, prefix+"input_image_mask")
		}
		if tool.ImageModel != "" {
			fields = append(fields, prefix+"model")
		}
		if tool.Moderation != "" {
			fields = append(fields, prefix+"moderation")
		}
		if tool.OutputCompression != nil {
			fields = append(fields, prefix+"output_compression")
		}
		if tool.OutputFormat != "" {
			fields = append(fields, prefix+"output_format")
		}
		if tool.PartialImages != nil {
			fields = append(fields, prefix+"partial_images")
		}
		if tool.Quality != "" {
			fields = append(fields, prefix+"quality")
		}
	}
	return fields
}
