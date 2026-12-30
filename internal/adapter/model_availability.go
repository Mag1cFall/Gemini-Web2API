package adapter

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/gin-gonic/gin"
)

// modelRecoveryWindow 是全部账号冷却时请求排队等待的时限：最早恢复的账号在该时长内恢复时等待，否则返回 429
const modelRecoveryWindow = time.Minute

func recoveryWindow(pool *balancer.AccountPool) time.Duration {
	return max(modelRecoveryWindow, pool.CooldownDuration())
}

// errCatalogNotReady 是没有任何账号已就绪或已读取模型目录时的错误
var errCatalogNotReady = &gemini.ProtocolError{HTTPStatus: http.StatusServiceUnavailable, Message: "No model catalog is ready yet: accounts and the guest session are still loading"}

// localMCPReasonFn 返回请求 -local 派生模型不可用时的状态码与原因说明
var localMCPReasonFn atomic.Pointer[func() (int, string)]

// SetLocalMCPReason 登记检查 -local 派生模型不可用原因的函数
func SetLocalMCPReason(fn func() (int, string)) {
	if fn == nil {
		localMCPReasonFn.Store(nil)
		return
	}
	localMCPReasonFn.Store(&fn)
}

// localModelError 当请求的 -task-local 派生模型在请求范围及基础模型绑定内存在支持派生的 Task 基础模型、但当前不可用时返回写明原因的错误；其余 -local 名称返回 nil 以沿用 404 并说明只支持 Task 模型
func localModelError(ctx context.Context, pool *balancer.AccountPool, modelName string) error {
	id := gemini.NormalizeModelID(config.MapModel(modelName))
	if !strings.HasSuffix(id, gemini.LocalModelSuffix) {
		return nil
	}
	base := strings.TrimSuffix(id, gemini.LocalModelSuffix)
	if base == "" {
		return nil
	}
	if !pool.ModelAvailability(ctx, base).Known {
		return nil
	}
	derivable := false
	for _, account := range pool.CatalogAccountsFor(ctx) {
		model, err := account.Client.ResolveModel(base)
		if err != nil {
			continue
		}
		if model.Gem == "" && !model.TemporaryChat && model.Feature == gemini.FeatureTask {
			derivable = true
			break
		}
	}
	if !derivable {
		return nil
	}
	if fn := localMCPReasonFn.Load(); fn != nil {
		if status, reason := (*fn)(); reason != "" {
			return &gemini.ProtocolError{HTTPStatus: status, Message: fmt.Sprintf("模型 %q 不可用：%s", modelName, reason)}
		}
	}
	return &gemini.ProtocolError{HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("模型 %q 不可用：本机工具未开启", modelName)}
}

// hiddenModelError 在模型被设置在公开 API 中关闭时返回 403 错误，未关闭时返回 nil
func hiddenModelError(pool *balancer.AccountPool, modelName string) error {
	rawID := gemini.NormalizeModelID(modelName)
	mapped := config.MapModel(modelName)
	mappedID := gemini.NormalizeModelID(mapped)
	if config.IsModelHidden(rawID, false) || config.IsModelHidden(mappedID, false) {
		return &gemini.ProtocolError{HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("模型 %q 已在设置中关闭，未在 API 中开放", modelName)}
	}
	hidden := false
	for _, account := range pool.CatalogAccounts() {
		model, err := account.Client.ResolveModel(mapped)
		if err != nil {
			continue
		}
		if !config.IsModelHidden(model.ID, model.PredefinedGem) {
			return nil
		}
		hidden = true
	}
	if hidden {
		return &gemini.ProtocolError{HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("模型 %q 已在设置中关闭，未在 API 中开放", modelName)}
	}
	return nil
}

// modelKnown 判断模型能否识别：已在设置中关闭的模型为 403；请求账号范围与模型绑定无交集时为 403；没有任何模型目录时为 503；已读取的目录都没有该模型时，有账号尚未读取目录为 503 并写明其状态，只有更高订阅层级才有该模型时为 403，否则为 404
func modelKnown(ctx context.Context, pool *balancer.AccountPool, modelName string) error {
	if err := hiddenModelError(pool, modelName); err != nil {
		return err
	}
	availability := pool.ModelAvailability(ctx, config.MapModel(modelName))
	if availability.Known {
		return nil
	}
	if !availability.Catalog && availability.Scoped == 0 {
		keyScope := pool.ModelAvailability(ctx, "")
		if keyScope.Scoped > 0 {
			return &gemini.ProtocolError{HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("模型 %q 绑定的账号不在当前请求的可用账号范围内", modelName)}
		}
		if len(keyScope.Pending) > 0 {
			keyScope.Known = false
			return catalogError(modelName, keyScope, "")
		}
		return errCatalogNotReady
	}
	if !availability.Catalog || len(availability.Pending) > 0 {
		return catalogError(modelName, availability, "")
	}
	if err := tierError(ctx, pool, modelName); err != nil {
		return err
	}
	if err := localModelError(ctx, pool, modelName); err != nil {
		return err
	}
	return &gemini.ProtocolError{HTTPStatus: http.StatusNotFound, Message: modelNotFoundMessage(ctx, pool, modelName)}
}

// tierError 返回模型只在更高订阅层级可用时的 403 错误：请求范围内账号目录中该模型为上锁的升级项，或它只出现在请求范围外其他层级账号最近一次读取的目录中；都不是时返回 nil
func tierError(ctx context.Context, pool *balancer.AccountPool, modelName string) error {
	id := gemini.ModelGroup(config.MapModel(modelName))
	catalogs := gemini.AccountCatalogs()
	counts := make(map[string]int)
	scoped := make(map[string]bool)
	for _, account := range pool.CatalogAccountsFor(ctx) {
		scoped[account.ID] = true
		if catalog, ok := catalogs[account.ID]; ok {
			counts[cmp.Or(catalog.Tier, "guest")]++
		}
	}
	var current []string
	for _, tier := range slices.Sorted(maps.Keys(counts)) {
		current = append(current, fmt.Sprintf("%s %d 个", tier, counts[tier]))
	}
	locked := false
	var required []string
	for _, account := range slices.Sorted(maps.Keys(catalogs)) {
		catalog := catalogs[account]
		tier := cmp.Or(catalog.Tier, "guest")
		if scoped[account] {
			locked = locked || slices.ContainsFunc(catalog.Locked, func(lockedID string) bool { return gemini.ModelGroup(lockedID) == id })
		}
		if _, sameTier := counts[tier]; sameTier {
			continue
		}
		if slices.ContainsFunc(catalog.Entries, func(entry gemini.CatalogEntry) bool { return gemini.ModelGroup(entry.ID) == id }) && !slices.Contains(required, tier) {
			required = append(required, tier)
		}
	}
	switch {
	case len(required) > 0:
		return &gemini.ProtocolError{HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("模型 %q 需要 %s 订阅层级的账号，当前账号层级：%s", modelName, strings.Join(required, "、"), strings.Join(current, "、"))}
	case locked:
		return &gemini.ProtocolError{HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("模型 %q 需要更高的订阅层级，官网对当前账号显示为升级项，当前账号层级：%s", modelName, strings.Join(current, "、"))}
	}
	return nil
}

// catalogError 按模型目录情况返回模型不能识别的错误，能识别时为空，已读取的目录都没有该模型时以 notFound 为 404 说明
func catalogError(modelName string, availability balancer.ModelAvailability, notFound string) error {
	switch {
	case availability.Known:
		return nil
	case !availability.Catalog:
		return errCatalogNotReady
	case len(availability.Pending) > 0:
		return &gemini.ProtocolError{HTTPStatus: http.StatusServiceUnavailable, Message: fmt.Sprintf("Model %q is not in the model catalogs read so far; %s not loaded the catalog yet (%s)", modelName, accountCount(len(availability.Pending), "has", "have"), strings.Join(slices.Compact(slices.Sorted(slices.Values(availability.PendingStates))), ", "))}
	}
	return &gemini.ProtocolError{HTTPStatus: http.StatusNotFound, Message: notFound}
}

// accountCount 返回“n account(s) <动词>”的英文短语，single 与 plural 为单复数动词
func accountCount(n int, single string, plural string) string {
	if n == 1 {
		return "1 account " + single
	}
	return fmt.Sprintf("%d accounts %s", n, plural)
}

// withCauses 在 message 末尾以括号列出公开原因
func withCauses(message string, causes []string) string {
	if len(causes) == 0 {
		return message
	}
	return message + " (" + strings.Join(causes, "; ") + ")"
}

// cooldownError 是支持该模型的账号全部冷却时的 429 错误，恢复时间只由 Retry-After 与消息末尾的重试秒数给出
func cooldownError(modelName string, causes []string) error {
	return &gemini.ProtocolError{HTTPStatus: http.StatusTooManyRequests, Message: withCauses(fmt.Sprintf("Rate limit exceeded: every Gemini Web account that serves model %q is cooling down", modelName), causes)}
}

// noAccountError 返回没有账号可用时的错误：全部冷却时为 429，否则为可重试的 503
func noAccountError(ctx context.Context, pool *balancer.AccountPool, modelName string) error {
	if pool.RetryAfter(ctx, modelName).IsZero() {
		return &gemini.ProtocolError{HTTPStatus: http.StatusServiceUnavailable, Message: "No Gemini Web account is available", Retryable: true}
	}
	return cooldownError(modelName, pool.ModelAvailability(ctx, modelName).Causes)
}

// awaitModel 判断模型能否调度：已在设置中关闭或识别失败按 modelKnown，支持该模型的账号都未就绪时为 503 并列出原因，全部冷却时最早恢复的账号在 modelRecoveryWindow 内恢复则等待，否则为 429
func awaitModel(c *gin.Context, pool *balancer.AccountPool, modelName string) error {
	if err := hiddenModelError(pool, modelName); err != nil {
		return err
	}
	modelID := config.MapModel(modelName)
	for {
		changed := pool.Changed()
		availability := pool.ModelAvailability(c.Request.Context(), modelID)
		switch {
		case availability.Ready:
			return nil
		case !availability.Catalog || !availability.Known:
			if err := modelKnown(c.Request.Context(), pool, modelName); err != nil {
				return err
			}
			return catalogError(modelName, availability, fmt.Sprintf("模型 %q 不在当前 API key 绑定账号的模型目录中", modelName))
		}
		recoverAt := pool.RetryAfter(c.Request.Context(), modelID)
		if recoverAt.IsZero() {
			return &gemini.ProtocolError{HTTPStatus: http.StatusServiceUnavailable, Message: withCauses(fmt.Sprintf("No Gemini Web account can serve model %q right now", modelName), availability.Causes)}
		}
		wait := time.Until(recoverAt)
		if wait > recoveryWindow(pool) {
			return cooldownError(modelName, availability.Causes)
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.Request.Context().Done():
			timer.Stop()
			return &gemini.ProtocolError{HTTPStatus: logging.StatusClientClosed, Message: "客户端在等待账号恢复时断开"}
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
	}
}
