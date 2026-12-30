package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
	"golang.org/x/sync/semaphore"
)

// conversationRegistry 保存不可变响应快照和线性会话锁，配置账本库后会话写入 sessions 表并在重启后恢复
type conversationRegistry struct {
	states map[string]conversationEntry
	locks  map[string]*conversationLock
	ttl    time.Duration
	lastGC time.Time
	store  *requestdb.Store
	// temporary 为不写入网页历史的账号以普通会话发送的会话，键为 CID，不再被续接后从网页历史删除
	temporary map[string]temporaryChat
	// active 记录正在处理中的 CID 引用计数，定时清理跳过进行中的会话
	active map[string]int
	// sending 只计已获准发送的续接，不包含准备阶段和本地拒绝的请求。
	sending map[string]int
	mu      sync.Mutex
}

// temporaryChat 是待删除的网页会话所属账号、模型信息与最近一次生成结束的时间
type temporaryChat struct {
	accountID string
	mode      int
	variant   string
	level     gemini.ThinkingLevel
	touched   time.Time
	retries   int
}

type conversationEntry struct {
	snapshot      gemini.ConversationSnapshot
	accountID     string
	contextTokens int
	hasTools      bool // 历史键对应的有效工具；仅用于限制 v3 的无工具续接
	expiresAt     time.Time
	pendingTip    *tipClaim // 只用于 CID 条目；nil 表示网页尾部已确认
}

type conversationLock struct {
	slot *semaphore.Weighted
	refs int
}

var conversations = conversationRegistry{
	states:    make(map[string]conversationEntry),
	locks:     make(map[string]*conversationLock),
	ttl:       30 * time.Minute,
	temporary: make(map[string]temporaryChat),
	active:    make(map[string]int),
	sending:   make(map[string]int),
}

// continueSession 是设置页的续接官网会话开关，关闭时每个请求新建网页会话
var continueSession atomic.Bool

// SetContinueSession 设置续接官网会话开关
func SetContinueSession(enabled bool) {
	continueSession.Store(enabled)
}

// ConfigureSessionTTL 设置显式会话状态的有效期
func ConfigureSessionTTL(ttl time.Duration) {
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	conversations.ttl = ttl
}

func (r *conversationRegistry) get(key string) (*gemini.ConversationState, string, int, bool) {
	entry, ok := r.lookup(key, false)
	if !ok {
		return nil, "", 0, false
	}
	return gemini.NewConversationStateFrom(entry.snapshot), entry.accountID, entry.contextTokens, true
}

// delete 驱逐会话键及指向同一网页会话（CID）的全部键与别名，防止已输出的错误回答继续被续接。
func (r *conversationRegistry) delete(key string) {
	if key == "" {
		return
	}
	lookup, _ := r.resolveAlias(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.states[lookup]
	if !ok {
		entry, ok = r.states[key]
	}
	delete(r.states, lookup)
	delete(r.states, key)
	if !ok || entry.snapshot.CID == "" {
		return
	}
	for k, value := range r.states {
		if value.snapshot.CID == entry.snapshot.CID {
			delete(r.states, k)
		}
	}
}

// 验证历史工具和续期在同一把锁内完成；不让被拒绝的压缩请求刷新会话。
func (r *conversationRegistry) lookup(key string, rejectToolHistory bool) (conversationEntry, bool) {
	if key == "" {
		return conversationEntry{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.states[key]
	now := time.Now()
	if !ok || now.After(entry.expiresAt) {
		delete(r.states, key)
		return conversationEntry{}, false
	}
	if rejectToolHistory && entry.hasTools {
		return conversationEntry{}, false
	}
	entry.expiresAt = now.Add(r.ttl)
	r.states[key] = entry
	return entry, true
}

// tipClaim 同时是发送次序的唯一凭据；有重叠请求时，单个成功不能证明网页的最终次序。
type tipClaim struct{ solo bool }

var uncertainTip = &tipClaim{}

// beginContinuation 仅从已确认的网页尾部线性续接。发送后上游可能已前进，即使客户端取消；只有下一次成功登记的回答才能重新确认尾部。
func (r *conversationRegistry) beginContinuation(parent gemini.ConversationSnapshot, allowBranch bool) (branch bool, claim *tipClaim, release func(), err error) {
	cid := parent.CID
	if cid == "" {
		return false, nil, nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tip, known := r.states[cid]
	solo := r.sending[cid] == 0
	linear := known && tip.pendingTip == nil && time.Now().Before(tip.expiresAt) && solo &&
		tip.snapshot.RID == parent.RID && tip.snapshot.RCID == parent.RCID
	if !linear && !allowBranch {
		return false, nil, nil, &gemini.ProtocolError{HTTPStatus: 409, Message: "Task 不支持从旧回答分支续接，请重建会话", Cause: gemini.ErrConversationLost}
	}
	if !linear && (parent.RID == "" || parent.RCID == "") {
		return false, nil, nil, &gemini.ProtocolError{HTTPStatus: 409, Message: "无法确认上一轮回答，请发送完整对话重建会话", Cause: gemini.ErrConversationLost}
	}
	claim = &tipClaim{solo: solo}
	if known {
		tip.pendingTip = claim
		r.states[cid] = tip
	}
	r.sending[cid]++
	return !linear, claim, sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.sending[cid]--
		if r.sending[cid] == 0 {
			delete(r.sending, cid)
		}
	}), nil
}

// rememberWinner 在请求成功后登记最终被采用的回答。显式线性会话名每轮前移，历史键和前序响应 ID 仍指向原快照。
func (r *conversationRegistry) rememberWinner(pool *balancer.AccountPool, result generationResult, accountID, alias string) {
	if result.ConversationID == "" { // 续接关闭、访客或上游未给会话 ID
		return
	}
	keys := []string{result.ResponseID, result.ConversationID}
	if alias != "" {
		keys = append(keys, alias)
	}
	usage := result.Accumulator.Usage
	r.putClaim(gemini.NewConversationStateFrom(result.Accumulator.Session), accountID, usage.PromptTokens+usage.CompletionTokens+1, result.claim, keys...)
	for _, key := range keys {
		pool.BindSession(key, accountID)
	}
}

func (r *conversationRegistry) put(state *gemini.ConversationState, accountID string, contextTokens int, keys ...string) {
	r.putClaim(state, accountID, contextTokens, nil, keys...)
}

func (r *conversationRegistry) putClaim(state *gemini.ConversationState, accountID string, contextTokens int, claim *tipClaim, keys ...string) {
	r.putEntry(conversationEntry{snapshot: state.Snapshot(), accountID: accountID, contextTokens: contextTokens}, claim, keys...)
}

func (r *conversationRegistry) putEntry(entry conversationEntry, claim *tipClaim, keys ...string) {
	r.mu.Lock()
	now := time.Now()
	r.cleanupLocked(now)
	entry.expiresAt = now.Add(r.ttl)
	for _, key := range keys {
		if key != "" {
			v := entry
			if key == entry.snapshot.CID {
				current := r.states[key].pendingTip
				if claim != current || claim != nil && !claim.solo {
					v.pendingTip = uncertainTip
				}
			}
			r.states[key] = v
		}
	}
	store := r.store
	_, temporary := r.temporary[entry.snapshot.CID]
	r.mu.Unlock()
	if temporary {
		return
	}
	sessions := make([]requestdb.StoredSession, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			sessions = append(sessions, requestdb.StoredSession{
				Key: key, CID: entry.snapshot.CID, RID: entry.snapshot.RID, RCID: entry.snapshot.RCID, Token: entry.snapshot.Token,
				ModelMode: entry.snapshot.ModelMode, Turns: entry.snapshot.Turns, Account: entry.accountID, ContextTokens: entry.contextTokens, ExpiresAt: entry.expiresAt,
			})
		}
	}
	store.SaveSessions(sessions)
}

// markTemporary 登记一个结束生成后需要从网页历史删除的会话
func (r *conversationRegistry) markTemporary(snapshot gemini.ConversationSnapshot, accountID string) {
	r.markTemporaryChat(snapshot, accountID, "", 0)
}

// MarkTemporaryChat 登记一个需要从网页历史删除的普通会话并写入账本库的待删除表，同一 CID 再次登记时保留已有的非零模型信息
func MarkTemporaryChat(snapshot gemini.ConversationSnapshot, accountID string, variant string, level gemini.ThinkingLevel) {
	conversations.markTemporaryChat(snapshot, accountID, variant, level)
}

// markTemporaryChat 登记一个结束生成后需要从网页历史删除的会话并写入账本库的待删除表，同一 CID 再次登记时保留已有的非零模型信息
func (r *conversationRegistry) markTemporaryChat(snapshot gemini.ConversationSnapshot, accountID string, variant string, level gemini.ThinkingLevel) {
	if snapshot.CID == "" {
		return
	}
	r.mu.Lock()
	existing := r.temporary[snapshot.CID]
	mode := snapshot.ModelMode
	if mode == 0 {
		mode = existing.mode
	}
	if variant == "" {
		variant = existing.variant
	}
	if level == 0 {
		level = existing.level
	}
	r.temporary[snapshot.CID] = temporaryChat{
		accountID: accountID,
		mode:      mode,
		variant:   variant,
		level:     level,
		touched:   time.Now(),
	}
	store := r.store
	r.mu.Unlock()
	if store == nil {
		return
	}
	if err := store.SavePendingChat(context.Background(), requestdb.PendingChat{CID: snapshot.CID, Account: accountID, Mode: mode, Variant: variant, Level: int(level)}); err != nil {
		logging.Warn(accountID, "记录待删除网页会话失败", "会话", snapshot.CID, "错误", err)
	}
}

// isTemporary 报告会话是否已登记为待删除的临时普通会话
func (r *conversationRegistry) isTemporary(cid string) bool {
	if cid == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.temporary[cid]
	return ok
}

// hold 标记 CID 正有生成请求使用，返回的释放函数在请求退出时递减引用计数
func (r *conversationRegistry) hold(cid string) func() {
	if cid == "" {
		return func() {}
	}
	r.mu.Lock()
	if r.active == nil {
		r.active = make(map[string]int)
	}
	r.active[cid]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.active[cid] <= 1 {
			delete(r.active, cid)
		} else {
			r.active[cid]--
		}
		r.mu.Unlock()
	}
}

// takeTemporary 取出不再被续接的待删除会话：生成结束超过一分钟、没有进行中的请求且没有未过期的续接条目指向它，all 为真时取出全部
func (r *conversationRegistry) takeTemporary(now time.Time, all bool) map[string]temporaryChat {
	r.mu.Lock()
	defer r.mu.Unlock()
	live := make(map[string]bool)
	for _, entry := range r.states {
		if now.Before(entry.expiresAt) {
			live[entry.snapshot.CID] = true
		}
	}
	taken := make(map[string]temporaryChat)
	for cid, chat := range r.temporary {
		if all || !live[cid] && r.active[cid] == 0 && now.Sub(chat.touched) > time.Minute {
			taken[cid] = chat
			delete(r.temporary, cid)
		}
	}
	return taken
}

// deleteChats 按官网侧栏删除流程从各会话所属账号的网页历史中删除会话（GzXR5e、qWymEb 及关联异步任务的 Q4Gw3c），删除成功后去掉账本库中的待删除记录；非退出清理遇错误或账号尚未就绪时最多重试三次，仍未删除的会话留待下次启动
func deleteChats(ctx context.Context, pool *balancer.AccountPool, chats map[string]temporaryChat, retryOnFailure bool) {
	conversations.mu.Lock()
	store := conversations.store
	conversations.mu.Unlock()
	for cid, chat := range chats {
		err := errAccountNotReady
		if client := pool.Client(chat.accountID); client != nil {
			err = client.DeleteConversation(ctx, cid, chat.mode, chat.variant, chat.level)
		}
		if err != nil {
			logging.Warn(chat.accountID, "删除网页会话失败", "会话", cid, "错误", err)
			if retryOnFailure && ctx.Err() == nil && chat.retries < 3 {
				conversations.mu.Lock()
				if _, exists := conversations.temporary[cid]; !exists {
					chat.retries++
					conversations.temporary[cid] = chat
				}
				conversations.mu.Unlock()
			}
			continue
		}
		if store != nil {
			if err := store.RemovePendingChat(ctx, cid); err != nil {
				logging.Warn(chat.accountID, "去掉待删除网页会话记录失败", "会话", cid, "错误", err)
			}
		}
		logging.Info(chat.accountID, "已删除网页会话", "会话", cid)
	}
}

// errAccountNotReady 表示待删除会话所属的账号还没有可用的客户端
var errAccountNotReady = errors.New("账号尚未就绪")

// restorePendingChats 把上次运行没有删除的网页会话重新登记为待删除，由定时清理在账号就绪后删除
func restorePendingChats(store *requestdb.Store) {
	chats, err := store.PendingChats(context.Background())
	if err != nil {
		logging.Warn(logging.SourceService, "读取待删除网页会话失败", "错误", err)
		return
	}
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	for _, chat := range chats {
		if _, exists := conversations.temporary[chat.CID]; !exists {
			conversations.temporary[chat.CID] = temporaryChat{accountID: chat.Account, mode: chat.Mode, variant: chat.Variant, level: gemini.ThinkingLevel(chat.Level)}
		}
	}
	if len(chats) > 0 {
		logging.Info(logging.SourceService, "恢复待删除网页会话", "数量", len(chats))
	}
}

// CleanupTemporaryChats 每分钟从网页历史删除不再被续接的临时会话，直到 ctx 结束
func CleanupTemporaryChats(ctx context.Context, pool *balancer.AccountPool) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			deleteChats(ctx, pool, conversations.takeTemporary(now, false), true)
		}
	}
}

// DeleteTemporaryChats 从网页历史删除全部临时会话，服务停止时调用
func DeleteTemporaryChats(ctx context.Context, pool *balancer.AccountPool) {
	deleteChats(ctx, pool, conversations.takeTemporary(time.Now(), true), false)
}

// configureCooldownStore 让账号与模型冷却写入账本库，并恢复上次运行保存的未结束冷却
func configureCooldownStore(pool *balancer.AccountPool, store *requestdb.Store) {
	stored, err := store.Cooldowns(context.Background(), time.Now())
	if err != nil {
		logging.Warn(logging.SourceService, "读取冷却失败", "错误", err)
	}
	cooldowns := make([]balancer.Cooldown, 0, len(stored))
	for _, value := range stored {
		cooldowns = append(cooldowns, balancer.Cooldown{Account: value.Account, Model: value.Model, Until: value.Until, Reason: value.Reason})
	}
	pool.RestoreCooldowns(cooldowns)
	pool.OnCooldownChange(func(cooldowns []balancer.Cooldown) {
		values := make([]requestdb.StoredCooldown, 0, len(cooldowns))
		for _, value := range cooldowns {
			values = append(values, requestdb.StoredCooldown{Account: value.Account, Model: value.Model, Until: value.Until, Reason: value.Reason})
		}
		if err := store.SaveCooldowns(context.Background(), values); err != nil {
			logging.Warn(logging.SourceService, "保存冷却失败", "错误", err)
		}
	})
	if len(cooldowns) > 0 {
		logging.Info(logging.SourceService, "恢复冷却", "数量", len(cooldowns))
	}
}

// configureSessionStore 让会话登记写入账本库，并恢复上次运行保存的未过期会话
func configureSessionStore(pool *balancer.AccountPool, store *requestdb.Store) {
	conversations.mu.Lock()
	conversations.store = store
	conversations.mu.Unlock()
	if !continueSession.Load() {
		return
	}
	sessions, err := store.Sessions(context.Background(), time.Now())
	if err != nil {
		logging.Warn(logging.SourceService, "读取会话失败", "错误", err)
		return
	}
	conversations.mu.Lock()
	for _, session := range sessions {
		conversations.states[session.Key] = conversationEntry{
			snapshot: gemini.ConversationSnapshot{
				CID: session.CID, RID: session.RID, RCID: session.RCID, Token: session.Token, ModelMode: session.ModelMode, Turns: session.Turns,
			},
			accountID: session.Account, contextTokens: session.ContextTokens, expiresAt: session.ExpiresAt,
			// 账本不存工具信息。恢复后无工具请求须命中 v2/v4，不能只凭 v3 续接。
			hasTools:   isHistoryKey(session.Key),
			pendingTip: uncertainTip, // 对 CID 条目，磁盘不证明上游没有已取消的轮次。
		}
	}
	conversations.mu.Unlock()
	if len(sessions) > 0 {
		logging.Info(logging.SourceService, "恢复会话", "数量", len(sessions))
		go bindRestoredSessions(pool, sessions)
	}
}

// bindRestoredSessions 在所属账号的客户端创建后把恢复的会话绑定回该账号，会话到期后不再等待
func bindRestoredSessions(pool *balancer.AccountPool, sessions []requestdb.StoredSession) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for len(sessions) > 0 {
		now := time.Now()
		pending := sessions[:0]
		for _, session := range sessions {
			switch {
			case now.After(session.ExpiresAt):
			case pool.Client(session.Account) != nil:
				pool.BindSession(session.Key, session.Account)
			default:
				pending = append(pending, session)
			}
		}
		sessions = pending
		if len(sessions) > 0 {
			<-ticker.C
		}
	}
}

// acquire 在请求生命周期内取得线性会话的独占权
func (r *conversationRegistry) acquire(ctx context.Context, key string) (func(), error) {
	if key == "" {
		return func() {}, nil
	}

	r.mu.Lock()
	lock := r.locks[key]
	if lock == nil {
		lock = &conversationLock{slot: semaphore.NewWeighted(1)}
		r.locks[key] = lock
	}
	lock.refs++
	r.mu.Unlock()

	releaseReference := func() {
		r.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(r.locks, key)
		}
		r.mu.Unlock()
	}
	if err := lock.slot.Acquire(ctx, 1); err != nil {
		releaseReference()
		return nil, err
	}
	return func() {
		lock.slot.Release(1)
		releaseReference()
	}, nil
}

func (r *conversationRegistry) cleanupLocked(now time.Time) {
	if !r.lastGC.IsZero() && now.Sub(r.lastGC) < time.Minute {
		return
	}
	for key, entry := range r.states {
		if now.After(entry.expiresAt) {
			delete(r.states, key)
		}
	}
	r.lastGC = now
	if store := r.store; store != nil {
		go func() {
			if err := store.PruneSessions(context.Background(), now); err != nil {
				logging.Warn(logging.SourceService, "清理会话失败", "错误", err)
			}
		}()
	}
}

// continuationInputError 返回续接官网会话开关关闭时请求所带扩展续接输入的错误，fields 依次为输入名称与值，开关打开或输入都为空时为 nil
func continuationInputError(fields ...string) error {
	if continueSession.Load() {
		return nil
	}
	for index := 0; index+1 < len(fields); index += 2 {
		if fields[index+1] != "" {
			return fmt.Errorf("%s 需要续接官网会话：在设置中打开“续接官网会话”（GEMINI_CONTINUE_SESSION=true），或每轮发送完整对话", fields[index])
		}
	}
	return nil
}

// 使用内部命名空间，避免同名的可变别名覆盖不可变的响应快照。
const sessionAliasPrefix = "\x1falias:"

// resolveAlias 返回本次读取的键与成功后更新的别名。旧版本的裸键只作为迁移起点；真实 CID 始终读写其原键。
func (r *conversationRegistry) resolveAlias(key string) (lookup, alias string) {
	raw, isAlias := strings.CutPrefix(key, sessionAliasPrefix)
	if !isAlias {
		return key, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if old, ok := r.states[raw]; ok && now.Before(old.expiresAt) && !strings.HasPrefix(raw, sessionAliasPrefix) {
		if old.snapshot.CID == raw {
			return raw, ""
		}
		if current, ok := r.states[key]; !ok || !now.Before(current.expiresAt) {
			return raw, key
		}
	}
	return key, key
}

// conversationKey 返回请求续接的网页会话键，续接官网会话开关关闭时为空
func conversationKey(previousResponseID string, conversationID string, headerValue string) string {
	if !continueSession.Load() {
		return ""
	}
	if previousResponseID != "" {
		return previousResponseID
	}
	if conversationID != "" {
		return sessionAliasPrefix + conversationID
	}
	if headerValue != "" {
		return sessionAliasPrefix + headerValue
	}
	return ""
}
