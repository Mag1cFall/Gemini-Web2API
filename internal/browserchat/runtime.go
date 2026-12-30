package browserchat

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrLoginRequired = errors.New("Gemini login required")

// ErrComposerMismatch 表示浏览器在点击发送前发现输入内容有变。
var ErrComposerMismatch = errors.New("Gemini composer text mismatch")
var errSignInLink = fmt.Errorf("Gemini sign-in link: %w", ErrLoginRequired)

type Model struct{ ID, Name string }
type Identity struct {
	Email      string
	Enterprise bool
	Models     []Model
	AuthUser   int
	workspace  string
}

// Runtime uses an already authenticated, dedicated Chromium user-data-dir.
// The owner must serialize access, including interactive login, per Profile.
type Runtime struct {
	Executable, Profile, Target, Proxy string
	AuthUser                           int
	ExpectedEmail, PreviousProfile     string
	sessions                           *workerSessions
	inspectLive                        bool
	workspace                          string
}

//go:embed runtime.js
var runtimeScript string

func targetOrigin(target string) (string, error) {
	switch target {
	case Enterprise:
		return "https://enterprise.gemini.google.com", nil
	case Personal:
		return "https://gemini.google.com", nil
	}
	return "", errors.New("invalid Gemini target")
}
func (r Runtime) address() (string, error) {
	origin, err := targetOrigin(r.Target)
	if err != nil {
		return "", err
	}
	if r.AuthUser < 0 || r.AuthUser > 9999 {
		return "", errors.New("invalid account slot")
	}
	if r.AuthUser > 0 {
		origin += fmt.Sprintf("/u/%d", r.AuthUser)
	}
	if r.Target == Personal {
		return origin + "/app", nil
	}
	if r.workspace != "" {
		if !workspaceID.MatchString(r.workspace) {
			return "", errors.New("invalid Gemini workspace identifier")
		}
		origin += "/cid/" + r.workspace
	}
	return origin + "/", nil
}
func (r Runtime) run(ctx context.Context, fn func(*runtimePage) error) error {
	if r.sessions != nil {
		return r.sessions.run(ctx, r, fn)
	}
	if r.Target == Enterprise && ValidProfile(r.Profile) {
		bound, err := readWorkspace(r.Profile)
		if err != nil {
			return err
		}
		r.workspace = bound
	}
	address, err := r.address()
	if err != nil {
		return err
	}
	err = r.withPage(ctx, address, fn)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (r Runtime) Inspect(ctx context.Context) (Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var id Identity
	r.inspectLive = true
	if workerSocket() != "" {
		return r.workerInspect(ctx, "inspect")
	}
	err := r.run(ctx, func(p *runtimePage) error {
		var err error
		id, err = p.inspect(ctx, r.Target == "enterprise")
		return err
	})
	if err != nil {
		return Identity{}, err
	}
	return id, nil
}

func (r Runtime) Chat(ctx context.Context, email, model, prompt string, update func(snapshot string) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if workerSocket() != "" {
		if update == nil {
			return errors.New("missing snapshot handler")
		}
		return workerCall(ctx, workerRequest{Op: "chat", ID: browserID(r.Profile), Target: r.Target, Proxy: r.Proxy, AuthUser: r.AuthUser, Email: email, Model: model, Prompt: prompt}, func(msg workerReply) error { return update(msg.Snapshot) })
	}
	return r.run(ctx, func(p *runtimePage) error { return p.chat(ctx, r.Target == "enterprise", email, model, prompt, update) })
}

type runtimeResult struct {
	Email, Name, Text, Error, Reason string
	Models                           []Model
	Wait, Login, Busy, Complete      bool
	Before                           int
}

type runtimeAction map[string]any

func isOpeningTransition(err error) bool {
	return errors.Is(err, ErrLoginRequired) || errors.Is(err, errUnexpectedNavigation)
}

func (p *runtimePage) action(ctx context.Context, a runtimeAction, op string) (runtimeResult, error) {
	result, err := p.performAction(ctx, a, op)
	if err != nil {
		return runtimeResult{}, &actionFailure{op, err}
	}
	return result, nil
}

func (p *runtimePage) performAction(ctx context.Context, a runtimeAction, op string) (runtimeResult, error) {
	a["origin"], a["op"] = p.origin, op
	data, err := json.Marshal(a)
	if err != nil {
		return runtimeResult{}, err
	}
	if op != "answer" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	// Native restoration may briefly show a loading or sign-in document. During
	// that transition only poll the main frame; no scripts run outside Gemini.
	grace := time.Now().Add(15 * time.Second)
	started := time.Now()
	rebinds := 0
	pending := ""
	interval := 200 * time.Millisecond
	if p.managed && (op == "open" || op == "choose" || op == "fill" || op == "send") {
		interval = 65 * time.Millisecond
	}
	for {
		originErr := p.checkOrigin(ctx)
		recovering := (p.pipe == nil || p.managed) && op == "open" && time.Now().Before(grace)
		if originErr != nil {
			if !recovering || !isOpeningTransition(originErr) {
				return runtimeResult{}, originErr
			}
			p.world = ""
		}
		if originErr == nil && p.world != "" {
			if err := p.checkWorkspace(); err != nil {
				if !recovering {
					return runtimeResult{}, err
				}
				p.world = ""
				select {
				case <-ctx.Done():
					return runtimeResult{}, ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			var eval struct {
				Result           struct{ Value *runtimeResult }
				ExceptionDetails json.RawMessage
			}
			err = p.call(ctx, "Runtime.evaluate", map[string]any{"uniqueContextId": p.world, "expression": runtimeScript + "(" + string(data) + ")", "returnByValue": true}, &eval)
			if err != nil || eval.ExceptionDetails != nil || eval.Result.Value == nil {
				if ctx.Err() != nil {
					return runtimeResult{}, ctx.Err()
				}
				if navErr := p.checkOrigin(ctx); navErr != nil && !(recovering && isOpeningTransition(navErr)) {
					return runtimeResult{}, navErr
				}
				// A page navigation replaces the execution context. Never repeat
				// input or submit, even if their acknowledgement was lost.
				if err != nil && rebinds < 3 && (op == "open" || op == "answer" || op == "list") {
					rebinds++
					p.world = ""
					continue
				}
				if err != nil {
					return runtimeResult{}, err
				}
				return runtimeResult{}, errors.New("Gemini page script error")
			}
			result := eval.Result.Value
			if result.Login {
				if !recovering {
					return runtimeResult{}, errSignInLink
				}
				p.world = ""
				result.Wait = true
			}
			if result.Error != "" {
				if op == "send" && result.Error == ErrComposerMismatch.Error() {
					return runtimeResult{}, ErrComposerMismatch
				}
				if op == "choose" && result.Error == "requested Gemini model unavailable" && time.Since(started) < 4*time.Second {
					result.Wait = true
				} else {
					return runtimeResult{}, errors.New(result.Error)
				}
			}
			if op == "answer" && p.early != nil && !result.Login && (!result.Wait || result.Reason == "Gemini answer not ready") {
				p.early.read(ctx, p, result)
				if p.early.failed && p.early.selected {
					return runtimeResult{}, errors.New("Gemini answer stream interrupted")
				}
			}
			pending = result.Reason
			if !result.Wait {
				return *result, nil
			}
		}
		select {
		case <-ctx.Done():
			if pending != "" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return runtimeResult{}, &pageWaitError{reason: pending}
			}
			return runtimeResult{}, fmt.Errorf("Gemini %s timed out: %w", op, ctx.Err())
		case <-time.After(interval):
		}
	}
}

func (p *runtimePage) inspect(ctx context.Context, enterprise bool) (Identity, error) {
	a := runtimeAction{"enterprise": enterprise}
	result, err := p.action(ctx, a, "open")
	if err != nil {
		return Identity{}, err
	}
	id := Identity{Email: result.Email, Enterprise: enterprise, Models: result.Models, AuthUser: p.authUser}
	if enterprise {
		a["email"] = id.Email
		items, err := p.action(ctx, a, "list")
		if err != nil {
			return Identity{}, err
		}
		id.Models = items.Models
		id.workspace = p.workspace
	}
	if id.Email == "" || len(id.Models) == 0 {
		return Identity{}, errors.New("no verified Gemini account or usable models")
	}
	return id, nil
}

func (p *runtimePage) chat(ctx context.Context, enterprise bool, email, model, prompt string, update func(string) error) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || strings.TrimSpace(prompt) == "" || update == nil {
		return errors.New("email, prompt and update required")
	}
	if model == "" {
		model = "gemini-auto"
	}
	if !enterprise && model != "gemini-auto" {
		return errors.New("personal Gemini only supports gemini-auto")
	}
	a := runtimeAction{"enterprise": enterprise, "email": email, "model": model, "prepared": p.prepared}
	if _, err := p.action(ctx, a, "open"); err != nil {
		return err
	}
	if enterprise {
		selected, err := p.action(ctx, a, "choose")
		if err != nil {
			return err
		}
		a["name"] = selected.Name
	}
	prompt = strings.ReplaceAll(strings.ReplaceAll(prompt, "\r\n", "\n"), "\r", "\n")
	a["prompt"] = prompt
	if _, err := p.action(ctx, a, "fill"); err != nil {
		return err
	}
	if enterprise && p.early == nil {
		stop := p.watchAnswer(ctx, prompt, model)
		defer stop()
	}
	sent, err := p.action(ctx, a, "send")
	if err != nil {
		return err
	}
	delete(a, "prompt")
	a["before"] = sent.Before
	var last string
	var idle time.Time
	for {
		result, err := p.action(ctx, a, "answer")
		if err != nil {
			return err
		}
		if result.Text != last || result.Busy || result.Text == "" {
			idle = time.Time{}
		}
		if result.Text != "" && result.Text != last {
			last = result.Text
			if err := update(last); err != nil {
				return err
			}
		}
		if result.Complete {
			return nil
		}
		if !result.Busy && result.Text != "" {
			if idle.IsZero() {
				idle = time.Now()
			} else if time.Since(idle) >= 2*time.Second {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
