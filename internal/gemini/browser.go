package gemini

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/browserchat"
)

// 独立浏览器保留自己的登录状态。HTTP 客户端不读取配置目录中的任何凭据。
type browserSession interface {
	Inspect(context.Context) (browserchat.Identity, error)
	Chat(context.Context, string, string, string, func(string) error) error
}

func openBrowserSession(src AccountSource, proxy string) (browserSession, error) {
	if !browserchat.ValidProfile(src.BrowserProfile) || !browserchat.ValidTarget(src.BrowserTarget) || src.ExpectedEmail == "" || len(src.Cookies) != 0 {
		return nil, errors.New("浏览器账号配置不完整")
	}
	executable, err := browserchat.Executable()
	if err != nil {
		return nil, err
	}
	return browserchat.Runtime{Executable: executable, Profile: src.BrowserProfile, Target: src.BrowserTarget, Proxy: proxy, AuthUser: src.AuthUser}, nil
}

func browserError(err error) error {
	if errors.Is(err, browserchat.ErrComposerFill) {
		return &ProtocolError{HTTPStatus: 502, Code: 502, Cause: browserchat.ErrComposerFill, Message: "浏览器填入内容失败，请求尚未发送（Gemini composer fill failed）"}
	}
	if errors.Is(err, browserchat.ErrComposerMismatch) {
		// 输入尚未提交，切换相同浏览器的其他账号会重复触发同一错误。
		return &ProtocolError{HTTPStatus: 502, Code: 502, Cause: browserchat.ErrComposerMismatch, Message: "浏览器输入框内容与请求不一致，已停止发送（Gemini composer text mismatch）"}
	}
	if errors.Is(err, browserchat.ErrLoginRequired) {
		return &ProtocolError{HTTPStatus: 401, Code: 401, Message: "浏览器登录已失效，请重新执行浏览器登录", Cause: ErrSignedOut}
	}
	return err
}

func (c *Client) initBrowser(ctx context.Context) error {
	identity, err := c.browser.Inspect(ctx)
	if err != nil {
		return browserError(err)
	}
	if identity.Email == "" || !strings.EqualFold(identity.Email, c.expectedEmail) {
		return errors.New("浏览器中的账号已变更，请重新登录并核对邮箱")
	}
	b, err := browserBootstrap(identity)
	if err != nil {
		return err
	}
	c.bootstrapMu.Lock()
	c.bootstrap = &b
	c.bootstrapMu.Unlock()
	return nil
}

func browserBootstrap(identity browserchat.Identity) (Bootstrap, error) {
	catalog := ModelCatalog{lookup: make(map[string]int)}
	label, tier := "Gemini", ""
	if identity.Enterprise {
		label, tier = "Gemini Enterprise", "enterprise"
	}
	for _, row := range identity.Models {
		id := NormalizeModelID(row.ID)
		if _, ok := catalog.lookup[id]; ok || !enterpriseModelID.MatchString(id) || id == DefaultModelID {
			continue
		}
		if id == "gemini-auto" {
			catalog.defaultIndex = len(catalog.models)
		}
		catalog.add(Model{ID: id, DisplayName: row.Name, TextOnly: true, Description: label + " · 浏览器对话", Position: "browser/" + id, Capabilities: []string{"generateContent", "streamGenerateContent"}})
	}
	if len(catalog.models) == 0 {
		return Bootstrap{}, errors.New("浏览器未发现可用的对话模型")
	}
	catalog.models[catalog.defaultIndex].Default = true
	return Bootstrap{Email: identity.Email, AccountTier: AccountTier{Tier: tier}, Catalog: catalog}, nil
}

func (c *Client) streamBrowser(ctx context.Context, model Model, req GenerateRequest, emit func(Event) error) error {
	if len(req.Files) != 0 || req.Feature != 0 || req.Gem != "" || req.Branch || req.Conversation.Snapshot().CID != "" || req.CustomAppID != "" || req.FormatOption != 0 {
		return &ProtocolError{HTTPStatus: 400, Code: 400, Message: "浏览器账号仅支持文本对话，请传入完整历史"}
	}
	if utf8.RuneCountInString(req.Prompt) > MaxPromptLength {
		return &ProtocolError{HTTPStatus: 413, Code: 413, Message: "浏览器请求过长"}
	}
	guard := newFailureTextGuard(emit)
	previous := ""
	publish := func(snapshot string) error {
		event, changed := diffSnapshot(EventText, 0, previous, snapshot)
		if !changed {
			return nil
		}
		previous = snapshot
		event.Phase = PhaseGenerating
		return guard.Emit(event)
	}
	enterprise := c.Tier() == "enterprise"
	chat := func(ctx context.Context, update func(string) error) error {
		if enterprise && req.ClientTools {
			publishSnapshot := update
			update = func(text string) error { return publishSnapshot(browserToolSnapshot(text)) }
		}
		return c.browser.Chat(ctx, c.expectedEmail, model.ID, req.Prompt, update)
	}
	var err error
	if enterprise {
		err = stableBrowserChat(ctx, chat, publish)
	} else {
		err = chat(ctx, publish)
	}
	if err != nil {
		return browserError(err)
	}
	if strings.TrimSpace(previous) == "" {
		return errors.New("浏览器没有返回正文")
	}
	return guard.Emit(Event{Kind: EventDone, Phase: PhaseComplete, FinishReason: FinishStop})
}
