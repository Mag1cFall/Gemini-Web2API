package browserchat

import (
	"context"
	"errors"
	"time"
)

// 仅缓存本账号最近一次主动导航的文档编号，不缓存提示词、回答或模型选择。
type preparedPage struct {
	address, loader string
	created         time.Time
}

type mainFrameTree struct {
	FrameTree struct {
		Frame struct{ URL, LoaderID string }
	}
}

func (w preparedPage) valid(ctx context.Context, p *runtimePage) bool {
	if w.loader == "" || time.Since(w.created) > 2*time.Minute {
		return false
	}
	var tree mainFrameTree
	if p.call(ctx, "Page.getFrameTree", nil, &tree) != nil {
		return false
	}
	f := tree.FrameTree.Frame
	return w.matches(p, f.LoaderID, f.URL)
}

func (w preparedPage) matches(p *runtimePage, loader, address string) bool {
	return w.loader != "" && loader == w.loader && address == w.address && p.validateURL(address) == nil
}

func (p *runtimePage) navigateFresh(ctx context.Context, address string, current bool) (string, error) {
	// 先切断上个对话文档，避免在迟到的旧页面中输入消息。
	if current {
		if err := p.call(ctx, "Page.navigate", map[string]any{"url": "about:blank"}, nil); err != nil {
			return "", err
		}
		var tree mainFrameTree
		if err := p.call(ctx, "Page.getFrameTree", nil, &tree); err != nil {
			return "", err
		}
		if tree.FrameTree.Frame.URL != "about:blank" {
			return "", ErrPagePending
		}
	}
	var nav struct{ ErrorText, LoaderID string }
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": address}, &nav); err != nil {
		return "", err
	}
	if nav.ErrorText != "" {
		return "", errors.New("Gemini navigation failed")
	}
	return nav.LoaderID, nil
}

// 仅加载运行时构造的固定站点首页。失败时不重试，下一次请求走普通导航。
func (b *managedBrowser) prepare(ctx context.Context, address string) {
	b.prepared = preparedPage{}
	if b.tab == "" || b.window.Closed() || ctx.Err() != nil {
		return
	}
	c := b.window.pipe
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &runtimePage{pipe: c, seq: c.seq}
	defer func() { c.seq = p.seq }()
	var tab struct{ SessionID string }
	if p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": b.tab, "flatten": true}, &tab) != nil {
		return
	}
	p.session = tab.SessionID
	defer func() {
		p.session = ""
		end, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.call(end, "Target.detachFromTarget", map[string]any{"sessionId": tab.SessionID}, nil)
	}()
	loader, err := p.navigateFresh(ctx, address, true)
	if err == nil && loader != "" {
		b.prepared = preparedPage{address: address, loader: loader, created: time.Now()}
	}
}
