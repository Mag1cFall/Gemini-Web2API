package browserchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Read only this process's announcement. DevToolsActivePort can be stale or
// belong to another browser that still owns the profile.
type runtimeEndpoint struct {
	ready chan string
	line  string
}

var runtimeWS = regexp.MustCompile(`DevTools listening on (ws://127.0.0.1:[0-9]+/devtools/browser/[a-fA-F0-9-]+)`)

func (w *runtimeEndpoint) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			if m := runtimeWS.FindStringSubmatch(w.line); m != nil {
				select {
				case w.ready <- m[1]:
				default:
				}
			}
			w.line = ""
		} else if len(w.line) < 256 {
			w.line += string(b)
		}
	}
	return len(p), nil
}

func runtimeProxy(raw string) (string, error) {
	if raw == "" {
		return "--no-proxy-server", nil
	}
	u, err := url.Parse(raw)
	invalid := errors.New("invalid browser proxy")
	if err != nil || (u.Scheme != "http" && u.Scheme != "socks5") || u.User != nil || u.Hostname() == "" || strings.ContainsAny(raw, ";,#?%\\") || strings.HasSuffix(u.Host, ":") || (u.Path != "" && u.Path != "/") {
		return "", invalid
	}
	if port := u.Port(); port != "" {
		n, e := strconv.ParseUint(port, 10, 16)
		if e != nil || n == 0 {
			return "", invalid
		}
	}
	return "--proxy-server=" + u.Scheme + "://" + u.Host, nil
}

type runtimePage struct {
	early                         *earlyStream
	managed, prepared             bool
	pipe                          *pagePipe
	authUser                      int
	workspace, expectedWorkspace  string
	conn                          *websocket.Conn
	session, origin, frame, world string
	seq                           int
}

func (r Runtime) withPage(ctx context.Context, address string, fn func(*runtimePage) error) error {
	if !filepath.IsAbs(r.Profile) || filepath.Dir(r.Profile) == r.Profile || r.Executable == "" {
		return errors.New("dedicated Chromium profile and executable required")
	}
	release, err := lockProfile(ctx, r.Profile)
	if err != nil {
		return err
	}
	defer release()
	if info, err := os.Stat(r.Profile); err != nil || !info.IsDir() {
		return errors.New("missing Chromium profile")
	}
	proxy, err := runtimeProxy(r.Proxy)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	endpoint := &runtimeEndpoint{ready: make(chan string, 1)}
	args := []string{"--user-data-dir=" + filepath.Clean(r.Profile), "--remote-debugging-address=127.0.0.1", "--remote-debugging-port=0", "--disable-background-networking", "--disable-dev-shm-usage", "--disable-component-update", "--disable-sync", "--disable-extensions", "--no-first-run", "--no-default-browser-check", proxy}
	// Chromium drops session-only sign-in state on a normal cold launch.
	// Let the browser restore it only for profiles owned by this service.
	restore := ValidProfile(r.Profile)
	if restore {
		args = append(args, "--restore-last-session")
	}
	args = append(args, "--headless=new")
	cmd := exec.Command(r.Executable, append(args, "about:blank")...)
	configureRuntime(cmd, r.Profile)
	cmd.Stderr = endpoint
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Chromium: %w", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	p := &runtimePage{expectedWorkspace: r.workspace}
	defer func() {
		if p.conn != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			p.session = ""
			_ = p.call(closeCtx, "Browser.close", nil, nil)
			cancel()
			_ = p.conn.CloseNow()
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			stopProcess(cmd, done)
		}
	}()
	var ws string
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return errors.New("Chromium exited before startup; check profile lock")
	case <-time.After(15 * time.Second):
		return errors.New("Chromium startup timed out")
	case ws = <-endpoint.ready:
	}
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p.conn, _, err = websocket.Dial(ctx, ws, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return errors.New("cannot connect to local Chromium")
	}
	p.conn.SetReadLimit(16 << 20)
	var tab struct{ TargetID, SessionID string }
	if err = p.call(ctx, "Target.createTarget", map[string]any{"url": "about:blank"}, &tab); err != nil {
		return err
	}
	if restore {
		// Restore the session, but never attach to a previous conversation or keep
		// appending tabs on every request. This browser is dedicated to one profile.
		var tabs struct {
			TargetInfos []struct{ Type, TargetID string }
		}
		if err = p.call(ctx, "Target.getTargets", nil, &tabs); err != nil {
			return err
		}
		for _, old := range tabs.TargetInfos {
			if old.Type == "page" && old.TargetID != "" && old.TargetID != tab.TargetID {
				_ = p.call(ctx, "Target.closeTarget", map[string]any{"targetId": old.TargetID}, nil)
			}
		}
	}
	if err = p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": tab.TargetID, "flatten": true}, &tab); err != nil {
		return err
	}
	p.session = tab.SessionID
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	p.origin = u.Scheme + "://" + u.Host
	if err = p.call(ctx, "Page.navigate", map[string]any{"url": address}, nil); err != nil {
		return err
	}
	return fn(p)
}

// Commands are synchronous. Ignore unrelated events and never include raw
// protocol messages, page exceptions or redirect URLs in returned errors.
func (p *runtimePage) call(ctx context.Context, method string, params map[string]any, out any) error {
	p.seq++
	if params == nil {
		params = map[string]any{}
	}
	req := map[string]any{"id": p.seq, "method": method, "params": params}
	if p.session != "" {
		req["sessionId"] = p.session
	}
	var writeErr error
	if p.pipe != nil {
		writeErr = p.pipe.write(ctx, req)
	} else {
		writeErr = wsjson.Write(ctx, p.conn, req)
	}
	if writeErr != nil {
		return errors.New("Chromium connection closed")
	}
	for {
		var msg struct {
			ID                int
			Method, SessionID string
			Error, Result     json.RawMessage
			Params            json.RawMessage
		}
		var readErr error
		if p.pipe != nil {
			readErr = p.pipe.read(ctx, &msg)
		} else {
			readErr = wsjson.Read(ctx, p.conn, &msg)
		}
		if readErr != nil {
			return errors.New("Chromium connection interrupted")
		}
		if msg.ID != p.seq {
			if msg.SessionID != p.session {
				continue
			}
			if p.early != nil {
				p.early.event(msg.Method, msg.Params)
			}
			if method == "Runtime.enable" && msg.Method == "Runtime.executionContextCreated" {
				var event struct {
					Context struct {
						UniqueID, Origin string
						AuxData          struct {
							FrameID   string
							IsDefault bool
						}
					}
				}
				if json.Unmarshal(msg.Params, &event) == nil {
					c := event.Context
					if c.Origin == p.origin && c.AuxData.IsDefault && c.AuxData.FrameID == p.frame {
						p.world = c.UniqueID
					}
				}
			}
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("Chromium %s failed", method)
		}
		if out != nil {
			return json.Unmarshal(msg.Result, out)
		}
		return nil
	}
}

var errUnexpectedNavigation = errors.New("unexpected Gemini navigation")

func (p *runtimePage) validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err == nil && strings.EqualFold(u.Hostname(), "accounts.google.com") {
		return ErrLoginRequired
	}
	if err != nil || u.User != nil || u.Scheme+"://"+u.Host != p.origin {
		return errUnexpectedNavigation
	}
	return nil
}

func (p *runtimePage) checkOrigin(ctx context.Context) error {
	var tree struct {
		FrameTree struct{ Frame struct{ ID, URL string } }
	}
	if err := p.call(ctx, "Page.getFrameTree", nil, &tree); err != nil {
		return err
	}
	f := tree.FrameTree.Frame
	if f.URL == "about:blank" && p.world == "" {
		return nil
	}
	if err := p.validateURL(f.URL); err != nil {
		return err
	}
	p.authUser = accountSlot(f.URL)
	p.workspace = workspaceFromURL(f.URL)
	if p.expectedWorkspace != "" && p.workspace != "" && !strings.EqualFold(p.workspace, p.expectedWorkspace) {
		return errors.New("unexpected Gemini workspace")
	}
	if p.world != "" {
		return nil
	}
	// Bind every script to this document's unique context. A redirect between
	// the frame check and evaluation must never run code on the next page.
	p.frame = f.ID
	if err := p.call(ctx, "Runtime.enable", nil, nil); err != nil {
		return err
	}
	return p.call(ctx, "Runtime.disable", nil, nil)
}
