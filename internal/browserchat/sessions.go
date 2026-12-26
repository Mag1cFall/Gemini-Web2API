package browserchat

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Only idle instances belong to the pool. Login, requests and deletion hold
// the profile lock while using an instance. No tab or process is shared by accounts.
const maxIdleBrowsers = 2

type managedBrowser struct {
	window                      *Window
	profile, target, proxy, tab string
	prepared                    preparedPage
}

type workerSessions struct {
	ctx      context.Context
	login    sync.Map
	mu       sync.Mutex
	idle     []*managedBrowser
	stopping bool
	warming  sync.WaitGroup
}

func (s *workerSessions) take(profile string) *managedBrowser {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, b := range s.idle {
		if b.profile == profile {
			s.idle = append(s.idle[:i], s.idle[i+1:]...)
			return b
		}
	}
	return nil
}
func (s *workerSessions) put(b *managedBrowser) {
	if b.window.Closed() || s.ctx.Err() != nil {
		b.window.Close()
		return
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		b.window.Close()
		return
	}
	defer s.mu.Unlock()
	// Finish closing an evicted profile before a different request can reclaim it.
	if len(s.idle) >= maxIdleBrowsers {
		old := s.idle[0]
		s.idle = s.idle[1:]
		old.window.Close()
	}
	s.idle = append(s.idle, b)
}
func (s *workerSessions) close() {
	s.mu.Lock()
	s.stopping = true
	idle := s.idle
	s.idle = nil
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, b := range idle {
		wg.Go(b.window.Close)
	}
	wg.Wait()
	s.warming.Wait()
}

func (s *workerSessions) run(ctx context.Context, r Runtime, fn func(*runtimePage) error) error {
	release, err := lockProfile(ctx, r.Profile)
	if err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if !ValidProfile(r.Profile) {
		return errors.New("missing browser profile")
	}
	if r.Target == Enterprise {
		r.workspace, err = readWorkspace(r.Profile)
		if err != nil {
			return err
		}
	}
	address, err := r.address()
	if err != nil {
		return err
	}
	b := s.take(r.Profile)
	if b != nil && (b.target != r.Target || b.proxy != r.Proxy || b.window.Closed()) {
		b.window.Close()
		b = nil
	}
	if b == nil {
		w, err := openLocal(s.ctx, r.Profile, r.Target, "remote", r.Proxy, "", false)
		if err != nil {
			return err
		}
		b = &managedBrowser{window: w, profile: r.Profile, target: r.Target, proxy: r.Proxy}
	}
	err = b.usePage(ctx, r, address, fn)
	if errors.Is(err, ErrLoginRequired) || b.window.Closed() {
		b.window.Close()
	} else if err == nil && ctx.Err() == nil && r.Target == Enterprise && s.ctx.Err() == nil {
		// 在响应结束后预载下一轮入口。锁交给预载任务，避免与删除或新请求同时操作页面。
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			b.window.Close()
			return context.Canceled
		}
		s.warming.Add(1)
		s.mu.Unlock()
		unlock := release
		release = nil
		go func() {
			defer s.warming.Done()
			defer unlock()
			defer s.put(b)
			warm, cancel := context.WithTimeout(s.ctx, 4*time.Second)
			defer cancel()
			b.prepare(warm, address)
		}()
	} else {
		s.put(b)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Reuse the verified tab's storage partition. Each new generation starts at
// the fixed site entry. A live login may be inspected without navigating.
func (b *managedBrowser) usePage(ctx context.Context, r Runtime, address string, fn func(*runtimePage) error) error {
	c := b.window.pipe
	c.mu.Lock()
	defer c.mu.Unlock()
	origin, err := targetOrigin(r.Target)
	if err != nil {
		return err
	}
	p := &runtimePage{pipe: c, origin: origin, expectedWorkspace: r.workspace, seq: c.seq, managed: true}
	defer func() { c.seq = p.seq }()
	var targets struct{ TargetInfos []browserTab }
	if err = p.call(ctx, "Target.getTargets", nil, &targets); err != nil {
		return err
	}
	var tab struct{ TargetID, SessionID string }
	for _, row := range targets.TargetInfos {
		if row.Type == "page" && row.TargetID == b.tab && b.tab != "" {
			tab.TargetID = b.tab
			break
		}
	}
	// A native session restore may already have the authenticated tab. Keep
	// its storage partition for inspection instead of closing it at startup.
	if b.tab == "" && r.inspectLive && r.Target == Enterprise && r.workspace != "" {
		end := time.Now().Add(3 * time.Second)
		for {
			id, ambiguous := restoredWorkspaceTab(targets.TargetInfos, origin, r.workspace, r.AuthUser)
			if ambiguous || id != "" || time.Now().After(end) {
				tab.TargetID = id
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			if err = p.call(ctx, "Target.getTargets", nil, &targets); err != nil {
				return err
			}
		}
		if tab.TargetID != "" {
			b.tab = tab.TargetID
			if err = p.call(ctx, "Target.activateTarget", map[string]any{"targetId": tab.TargetID}, nil); err != nil {
				return err
			}
		}
	}
	current := tab.TargetID != ""
	if !current {
		if err = p.call(ctx, "Target.createTarget", map[string]any{"url": "about:blank"}, &tab); err != nil {
			return err
		}
		if tab.TargetID == "" {
			return ErrPagePending
		}
		b.tab = tab.TargetID
	}
	for _, row := range targets.TargetInfos {
		if row.Type == "page" && row.TargetID != "" && row.TargetID != tab.TargetID {
			_ = p.call(ctx, "Target.closeTarget", map[string]any{"targetId": row.TargetID}, nil)
		}
	}
	if err = p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": tab.TargetID, "flatten": true}, &tab); err != nil {
		return err
	}
	p.session = tab.SessionID
	defer func() {
		p.session = ""
		end, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.call(end, "Target.detachFromTarget", map[string]any{"sessionId": tab.SessionID}, nil)
	}()
	warm := b.prepared
	b.prepared = preparedPage{}
	if !current || !r.inspectLive {
		reused := current && !r.inspectLive && warm.address == address && warm.valid(ctx, p)
		if !reused {
			if _, err := p.navigateFresh(ctx, address, current); err != nil {
				return err
			}
		} else {
			p.prepared = true
		}
	}
	return fn(p)
}

func restoredWorkspaceTab(tabs []browserTab, origin, workspace string, slot int) (string, bool) {
	if workspace == "" {
		return "", false
	}
	id := ""
	for _, t := range tabs {
		if t.Type != "page" || t.TargetID == "" || !strings.HasPrefix(t.URL, origin+"/") || !strings.EqualFold(workspaceFromURL(t.URL), workspace) || accountSlot(t.URL) != slot {
			continue
		}
		if id != "" {
			return "", true
		}
		id = t.TargetID
	}
	return id, false
}

func (p *runtimePage) checkWorkspace() error {
	if p.expectedWorkspace != "" && !strings.EqualFold(p.workspace, p.expectedWorkspace) {
		return errors.New("unverified Gemini workspace")
	}
	return nil
}
