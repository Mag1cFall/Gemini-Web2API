package adapter

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/gin-gonic/gin"
)

// taskThinking 是允许在 -task 模型上使用 Chat 思考强度的实验性开关
var taskThinking atomic.Bool

// SetTaskThinking 设置是否允许在 -task 模型上使用 Chat 思考强度
func SetTaskThinking(enabled bool) {
	taskThinking.Store(enabled)
}

// allowTaskThinking 返回传给上游生成请求的 ThinkingExplicit：仅在开启 TASK_THINKING 时放行
func allowTaskThinking(explicit bool) bool {
	return explicit && taskThinking.Load()
}

// effectiveModel 在开启 TASK_THINKING 时把 -task 条目的思考档位替换为同一模型的 Chat 策略档位
func effectiveModel(client *gemini.Client, model gemini.Model) gemini.Model {
	if !taskThinking.Load() || model.Feature != gemini.FeatureTask {
		return model
	}
	if levels := client.ChatThinkingLevels(model); len(levels) > 0 {
		model.ThinkingLevels = levels
	}
	return model
}

// CatalogModel 是公开目录中的一个模型及其在账号间的上下文窗口范围
type CatalogModel struct {
	gemini.Model
	MinInputTokenLimit int
	MaxInputTokenLimit int
	AccountCount       int
	// Accounts 为提供该模型的已就绪账号
	Accounts []string
	// AliasOf 为 MODEL_MAPPING 别名或改名前的旧 ID 指向的模型 ID
	AliasOf string
	// Hidden 表示该模型当前在设置中关闭、不在公开 API 开放
	Hidden bool
}

// Catalog 汇总已就绪或已读取目录的账号并在 API 中开放的模型目录，隐藏的模型不列出
func Catalog(pool *balancer.AccountPool) []CatalogModel {
	return visibleModels(AllCatalog(pool))
}

// requestCatalog 汇总请求 API key 可用账号中已就绪或已读取目录的账号并在 API 中开放的模型目录，隐藏的模型不列出
func requestCatalog(ctx context.Context, pool *balancer.AccountPool) []CatalogModel {
	return visibleModels(catalogOf(pool.CatalogAccountsFor(ctx)))
}

// visibleModels 返回 models 中没有在设置中关闭的模型
func visibleModels(models []CatalogModel) []CatalogModel {
	visible := make([]CatalogModel, 0, len(models))
	for _, model := range models {
		if !model.Hidden {
			visible = append(visible, model)
		}
	}
	return visible
}

// AllCatalog 汇总已就绪或已读取目录的账号的全部模型目录（含在设置中关闭的模型），追加 gemini-default、MODEL_MAPPING 中指向已有模型的别名与改名前的旧 ID
func AllCatalog(pool *balancer.AccountPool) []CatalogModel {
	return catalogOf(pool.CatalogAccounts())
}

// groupUsage 是同一模型分组（gemini.ModelGroup）在各账号目录中的就绪账号与上下文窗口范围
type groupUsage struct {
	accounts             []string
	minWindow, maxWindow int
}

// catalogOf 汇总 accounts 的全部模型目录（含在设置中关闭的模型），追加 gemini-default、MODEL_MAPPING 中指向已有模型的别名与同一模型的其他公开 ID
//
// 账号数与上下文窗口按同一模型分组汇总，分组内各公开 ID 相同
func catalogOf(accounts []balancer.CatalogAccount) []CatalogModel {
	byID := make(map[string]CatalogModel)
	usage := make(map[string]*groupUsage)
	defaultVotes := make(map[string]int)
	defaults := CatalogModel{Model: gemini.Model{ID: gemini.DefaultModelID, DisplayName: "Default", Description: "Each account's official default model", Capabilities: []string{"generateContent", "streamGenerateContent"}}}
	hasOpenDefault := false
	for _, account := range accounts {
		client := account.Client
		contextWindow := client.ContextWindow()
		if def, err := client.ResolveModel(gemini.DefaultModelID); err == nil && !config.IsModelHidden(def.ID, def.PredefinedGem) {
			hasOpenDefault = true
			defaults.TextOnly = defaults.TextOnly || def.TextOnly
			if account.Ready {
				defaults.AccountCount++
				defaults.Accounts = append(defaults.Accounts, account.ID)
			}
			if defaults.MinInputTokenLimit == 0 || contextWindow < defaults.MinInputTokenLimit {
				defaults.MinInputTokenLimit = contextWindow
			}
			defaults.MaxInputTokenLimit = max(defaults.MaxInputTokenLimit, contextWindow)
		}
		counted := make(map[string]bool)
		for _, model := range client.Models() {
			model = effectiveModel(client, model)
			if model.Default {
				defaultVotes[model.ID]++
			}
			availability := byID[model.ID]
			textOnly := availability.TextOnly || model.TextOnly
			predefined := availability.PredefinedGem || model.PredefinedGem
			if availability.ID == "" || len(model.ThinkingLevels) > len(availability.ThinkingLevels) {
				availability.Model = model
				availability.AliasOf = model.AliasOf
			}
			// 同一公开 ID 可能由不同账号处理，公布所有候选均能接受的输入类型。
			availability.TextOnly = textOnly
			availability.PredefinedGem = predefined
			byID[model.ID] = availability
			group := gemini.ModelGroup(model.ID)
			if counted[group] {
				continue
			}
			counted[group] = true
			total := usage[group]
			if total == nil {
				total = &groupUsage{minWindow: contextWindow}
				usage[group] = total
			}
			if account.Ready {
				total.accounts = append(total.accounts, account.ID)
			}
			total.minWindow, total.maxWindow = min(total.minWindow, contextWindow), max(total.maxWindow, contextWindow)
		}
	}
	for id, model := range byID {
		total := usage[gemini.ModelGroup(id)]
		model.Accounts = slices.Clone(total.accounts)
		model.AccountCount = len(model.Accounts)
		model.MinInputTokenLimit, model.MaxInputTokenLimit = total.minWindow, total.maxWindow
		model.Hidden = config.IsModelHidden(model.ID, model.PredefinedGem)
		byID[id] = model
	}
	globalDefault := ""
	for id := range byID {
		if globalDefault == "" || defaultVotes[id] > defaultVotes[globalDefault] ||
			defaultVotes[id] == defaultVotes[globalDefault] && byID[id].AccountCount > byID[globalDefault].AccountCount ||
			defaultVotes[id] == defaultVotes[globalDefault] && byID[id].AccountCount == byID[globalDefault].AccountCount && id < globalDefault {
			globalDefault = id
		}
	}
	models := make([]CatalogModel, 0, len(byID))
	for id, model := range byID {
		model.Default = id == globalDefault
		models = append(models, model)
	}
	sort.Slice(models, func(left int, right int) bool {
		if models[left].Default != models[right].Default {
			return models[left].Default
		}
		return models[left].ID < models[right].ID
	})
	if _, exists := byID[gemini.DefaultModelID]; !exists && len(byID) > 0 {
		defaults.ThinkingLevels = byID[globalDefault].ThinkingLevels
		defaults.Hidden = config.IsModelHidden(defaults.ID, false) || !hasOpenDefault
		models = append(models, defaults)
	}
	aliases := config.ModelAliases()
	names := make([]string, 0, len(aliases))
	for alias := range aliases {
		names = append(names, alias)
	}
	sort.Strings(names)
	for _, alias := range names {
		if _, exists := byID[alias]; exists || alias == gemini.DefaultModelID {
			continue
		}
		mapped := aliases[alias]
		if gemini.NormalizeModelID(mapped) == gemini.DefaultModelID {
			if len(byID) == 0 {
				continue
			}
			target := defaults
			target.ID, target.AliasOf, target.Default = alias, gemini.DefaultModelID, false
			target.Hidden = defaults.Hidden || config.IsModelHidden(alias, false)
			models = append(models, target)
			continue
		}
		var target CatalogModel
		matched, hasOpen := false, false
		for _, account := range accounts {
			resolved, err := account.Client.ResolveModel(mapped)
			if err != nil {
				continue
			}
			resolved = effectiveModel(account.Client, resolved)
			matched = true
			if !config.IsModelHidden(resolved.ID, resolved.PredefinedGem) {
				hasOpen = true
			}
			predefined := target.PredefinedGem || resolved.PredefinedGem
			if target.ID == "" || len(resolved.ThinkingLevels) > len(target.ThinkingLevels) {
				target.Model = resolved
			}
			target.PredefinedGem = predefined
			contextWindow := account.Client.ContextWindow()
			if account.Ready {
				target.AccountCount++
				target.Accounts = append(target.Accounts, account.ID)
			}
			if target.MinInputTokenLimit == 0 || contextWindow < target.MinInputTokenLimit {
				target.MinInputTokenLimit = contextWindow
			}
			target.MaxInputTokenLimit = max(target.MaxInputTokenLimit, contextWindow)
		}
		if !matched {
			continue
		}
		target.ID, target.AliasOf, target.Default = alias, target.ID, false
		target.Hidden = config.IsModelHidden(alias, false) || !hasOpen
		models = append(models, target)
	}
	listed := make(map[string]bool)
	for _, model := range models {
		listed[model.ID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		for _, same := range gemini.SameModelIDs(id) {
			if listed[same] {
				continue
			}
			listed[same] = true
			target := byID[id]
			target.ID, target.AliasOf, target.Default = same, id, false
			target.Hidden = target.Hidden || config.IsModelHidden(same, false)
			models = append(models, target)
		}
	}
	return models
}

// findModel 在公开目录中查找模型 ID、别名或改名前的旧 ID，ID 可带 models/ 或 google/ 前缀
func findModel(pool *balancer.AccountPool, id string) (CatalogModel, bool) {
	return findIn(Catalog(pool), id)
}

// findIn 在 models 中查找模型 ID、别名或改名前的旧 ID，ID 可带 models/ 或 google/ 前缀
func findIn(models []CatalogModel, id string) (CatalogModel, bool) {
	id = gemini.NormalizeModelID(id)
	for _, model := range models {
		if strings.EqualFold(model.ID, id) {
			return model, true
		}
	}
	return CatalogModel{}, false
}

// lookupModel 在请求 API key 可用账号的公开目录中查找模型 ID 或别名，找不到时按 modelKnown 返回 503 或 404 错误
func lookupModel(ctx context.Context, pool *balancer.AccountPool, id string) (CatalogModel, error) {
	if model, ok := findIn(requestCatalog(ctx, pool), id); ok {
		return model, nil
	}
	if err := modelKnown(ctx, pool, id); err != nil {
		return CatalogModel{}, err
	}
	return CatalogModel{}, &gemini.ProtocolError{HTTPStatus: http.StatusNotFound, Message: modelNotFoundMessage(ctx, pool, id)}
}

// localModelNames 返回请求范围内已登记的本机工具模型名；尚无已登记条目时返回可派生的 Task 模型名加 -local 后缀
func localModelNames(ctx context.Context, pool *balancer.AccountPool) []string {
	models := requestCatalog(ctx, pool)
	var registered, candidates []string
	for _, model := range models {
		if model.CustomAppID != "" {
			registered = append(registered, model.ID)
		} else if model.Gem == "" && !model.TemporaryChat && model.Feature == gemini.FeatureTask {
			candidates = append(candidates, model.ID+gemini.LocalModelSuffix)
		}
	}
	if len(registered) > 0 {
		return registered
	}
	return candidates
}

// modelNotFoundMessage 返回模型不存在的说明并列出请求 API key 可用账号中的模型；非 Task 的 -local 名称说明本机工具只支持 Task 模型
func modelNotFoundMessage(ctx context.Context, pool *balancer.AccountPool, id string) string {
	if strings.HasSuffix(gemini.NormalizeModelID(config.MapModel(id)), gemini.LocalModelSuffix) {
		if names := localModelNames(ctx, pool); len(names) > 0 {
			return fmt.Sprintf("模型 %q 不可用：本机工具只支持 Task 模型，可用模型：%s", id, strings.Join(names, ", "))
		}
		return fmt.Sprintf("模型 %q 不可用：本机工具只支持 Task 模型（例如 gemini-helium-task-local）", id)
	}
	models := requestCatalog(ctx, pool)
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	if len(ids) == 0 {
		return fmt.Sprintf("model %q is unavailable: no account is ready", id)
	}
	return fmt.Sprintf("model %q is unavailable; available models: %s", id, strings.Join(ids, ", "))
}

func openAIModelObject(model CatalogModel) gin.H {
	owner := "google"
	if model.Feature != 0 || model.AliasOf != "" || model.CustomAppID != "" {
		owner = "gemini-web2api"
	}
	object := gin.H{
		"id": model.ID, "object": "model", "created": 0, "owned_by": owner, "default": model.Default,
		"display_name": model.DisplayName, "description": model.Description,
		"context_window": model.MaxInputTokenLimit, "context_length": model.MaxInputTokenLimit, "min_context_window": model.MinInputTokenLimit,
		"max_context_window": model.MaxInputTokenLimit, "available_account_count": model.AccountCount,
		"thinking_levels": thinkingLevelNames(model.ThinkingLevels), "input_modalities": inputModalities(model.Model),
	}
	if model.AliasOf != "" {
		object["alias_of"] = model.AliasOf
	}
	return object
}

// inputModalities 返回模型接受的输入类型：图片、视频与音乐工具接受文字与参考图，对话模型另接受音频、视频与文件附件
func inputModalities(model gemini.Model) []string {
	if model.TextOnly {
		return []string{"text"}
	}
	switch model.Feature {
	case gemini.FeatureImage, gemini.FeatureVideo, gemini.FeatureMusic:
		return []string{"text", "image"}
	}
	return []string{"text", "image", "audio", "video", "file"}
}

func claudeModelObject(model CatalogModel) gin.H {
	return gin.H{
		"id": model.ID, "type": "model", "display_name": model.DisplayName,
		"created_at": "1970-01-01T00:00:00Z", "default": model.Default,
		"context_window": model.MaxInputTokenLimit, "min_context_window": model.MinInputTokenLimit,
		"available_account_count": model.AccountCount, "thinking_levels": thinkingLevelNames(model.ThinkingLevels),
	}
}

func geminiModelObject(model CatalogModel) gin.H {
	return gin.H{
		"name": "models/" + model.ID, "displayName": model.DisplayName, "description": model.Description,
		"supportedGenerationMethods": model.Capabilities, "default": model.Default,
		"inputTokenLimit": model.MaxInputTokenLimit, "minInputTokenLimit": model.MinInputTokenLimit,
		"availableAccountCount": model.AccountCount, "thinking": len(model.ThinkingLevels) > 0,
		"thinkingLevels": thinkingLevelNames(model.ThinkingLevels),
	}
}

// ListModelsHandler 返回 OpenAI 模型目录，带 anthropic-version 头时返回 Anthropic 格式，没有任何目录时返回 503
func ListModelsHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(pool.CatalogAccountsFor(c.Request.Context())) == 0 {
			if c.GetHeader("anthropic-version") != "" {
				writeClaudeError(c, http.StatusServiceUnavailable, "overloaded_error", errCatalogNotReady.Message)
				return
			}
			writeOpenAIError(c, http.StatusServiceUnavailable, "upstream_error", errCatalogNotReady.Message)
			return
		}
		models := requestCatalog(c.Request.Context(), pool)
		if c.GetHeader("anthropic-version") != "" {
			data := make([]gin.H, 0, len(models))
			for _, model := range models {
				data = append(data, claudeModelObject(model))
			}
			firstID, lastID := "", ""
			if len(models) > 0 {
				firstID, lastID = models[0].ID, models[len(models)-1].ID
			}
			c.JSON(http.StatusOK, gin.H{"data": data, "has_more": false, "first_id": firstID, "last_id": lastID})
			return
		}
		data := make([]gin.H, 0, len(models))
		for _, model := range models {
			data = append(data, openAIModelObject(model))
		}
		c.JSON(http.StatusOK, gin.H{"object": "list", "data": data})
	}
}

// RetrieveModelHandler 返回单个模型，带 anthropic-version 头时返回 Anthropic 格式
func RetrieveModelHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		bindScope(c, pool, c.Param("model"))
		model, err := lookupModel(c.Request.Context(), pool, c.Param("model"))
		anthropic := c.GetHeader("anthropic-version") != ""
		switch {
		case err != nil && anthropic:
			writeClaudeError(c, upstreamStatus(err), claudeUpstreamType(err), err.Error())
		case err != nil:
			writeOpenAIError(c, upstreamStatus(err), openAIUpstreamCode(err), err.Error())
		case anthropic:
			c.JSON(http.StatusOK, claudeModelObject(model))
		default:
			c.JSON(http.StatusOK, openAIModelObject(model))
		}
	}
}

// GeminiListModelsHandler 按 pageSize 与 pageToken 分页返回 Gemini 模型目录，没有任何目录时返回 503
func GeminiListModelsHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(pool.CatalogAccountsFor(c.Request.Context())) == 0 {
			writeGeminiError(c, http.StatusServiceUnavailable, "UNAVAILABLE", errCatalogNotReady.Message)
			return
		}
		models, next, err := geminiPage(c, requestCatalog(c.Request.Context(), pool))
		if err != nil {
			writeGeminiError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		data := make([]gin.H, 0, len(models))
		for _, model := range models {
			data = append(data, geminiModelObject(model))
		}
		response := gin.H{"models": data}
		if next != "" {
			response["nextPageToken"] = next
		}
		c.JSON(http.StatusOK, response)
	}
}

// geminiPage 按 Gemini API 的 pageSize（默认 50、最多 1000）与 pageToken（下一页的起始位置）返回一页与下一页令牌
func geminiPage(c *gin.Context, items []CatalogModel) ([]CatalogModel, string, error) {
	size, offset := 50, 0
	if value := c.Query("pageSize"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return nil, "", fmt.Errorf("invalid pageSize %q", value)
		}
		if parsed > 0 {
			size = min(parsed, 1000)
		}
	}
	if token := c.Query("pageToken"); token != "" {
		parsed, err := strconv.Atoi(token)
		if err != nil || parsed < 0 || parsed > len(items) {
			return nil, "", fmt.Errorf("invalid pageToken %q", token)
		}
		offset = parsed
	}
	end := min(offset+size, len(items))
	if end < len(items) {
		return items[offset:end], strconv.Itoa(end), nil
	}
	return items[offset:end], "", nil
}

// GeminiGetModelHandler 返回单个 Gemini 模型
func GeminiGetModelHandler(pool *balancer.AccountPool) gin.HandlerFunc {
	return func(c *gin.Context) {
		bindScope(c, pool, c.Param("model"))
		model, err := lookupModel(c.Request.Context(), pool, c.Param("model"))
		if err != nil {
			writeGeminiError(c, upstreamStatus(err), geminiUpstreamStatus(err), err.Error())
			return
		}
		c.JSON(http.StatusOK, geminiModelObject(model))
	}
}

// WriteOpenAINotFound 以 OpenAI 错误体返回未知路由
func WriteOpenAINotFound(c *gin.Context) {
	writeOpenAIError(c, http.StatusNotFound, "unknown_url", fmt.Sprintf("Unknown request URL: %s %s", c.Request.Method, c.Request.URL.Path))
}

// WriteGeminiNotFound 以 Google 错误体返回未知路由
func WriteGeminiNotFound(c *gin.Context) {
	writeGeminiError(c, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Unknown request URL: %s %s", c.Request.Method, c.Request.URL.Path))
}
