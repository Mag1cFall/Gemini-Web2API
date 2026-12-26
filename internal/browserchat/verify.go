package browserchat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrBrowserMismatch = errors.New("Google account or workspace mismatch")
	ErrMultiplePages   = errors.New("multiple Gemini tabs")
	ErrPagePending     = errors.New("Gemini page is not ready")
	accountRoute       = regexp.MustCompile(`^/u/([0-9]{1,4})(?:/|$)`)
)

// An inherited pipe limits access to this browser's parent process. No port is
// exposed. We do not attach to any page until the administrator requests verification.
type pagePipe struct {
	input, output *os.File
	reader        *bufio.Reader
	mu            sync.Mutex
	seq           int
	verifiedTab   string
}

func newPagePipe(cmd *exec.Cmd) (*pagePipe, func(), error) {
	childIn, write, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	read, childOut, err := os.Pipe()
	if err != nil {
		childIn.Close()
		write.Close()
		return nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{childIn, childOut}
	return &pagePipe{input: write, output: read, reader: bufio.NewReader(read)}, func() { childIn.Close(); childOut.Close() }, nil
}
func (c *pagePipe) close() { _ = c.input.Close(); _ = c.output.Close() }
func (c *pagePipe) write(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	if err = c.input.SetWriteDeadline(deadline); err != nil {
		return err
	}
	_, err = c.input.Write(append(b, 0))
	return err
}
func (c *pagePipe) read(ctx context.Context, value any) error {
	deadline, _ := ctx.Deadline()
	if err := c.output.SetReadDeadline(deadline); err != nil {
		return err
	}
	var buf bytes.Buffer
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fragment, err := c.reader.ReadSlice(0)
		if len(fragment)+buf.Len() > 16<<20 {
			return errors.New("browser response too large")
		}
		if err == nil {
			buf.Write(fragment[:len(fragment)-1])
			return json.Unmarshal(buf.Bytes(), value)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
		buf.Write(fragment)
	}
}

// Select only a unique Gemini tab, never a login URL, third-party IdP, iframe
// or extension. Retain only the numeric account slot, never the visited URL.
type browserTab struct{ Type, TargetID, URL string }

func selectGeminiTab(tabs []browserTab, origin string) (string, error) {
	id := ""
	for _, row := range tabs {
		if row.Type != "page" || row.TargetID == "" {
			continue
		}
		u, err := url.Parse(row.URL)
		if err != nil || u.User != nil || u.Scheme+"://"+u.Host != origin {
			continue
		}
		if id != "" {
			return "", ErrMultiplePages
		}
		id = row.TargetID
	}
	if id == "" {
		return "", ErrLoginRequired
	}
	return id, nil
}
func accountSlot(raw string) int {
	u, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	m := accountRoute.FindStringSubmatch(u.Path)
	if len(m) != 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func (c *pagePipe) inspect(ctx context.Context, origin string, enterprise bool) (Identity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &runtimePage{pipe: c, origin: origin, seq: c.seq}
	defer func() { c.seq = p.seq }()
	var targets struct{ TargetInfos []browserTab }
	if err := p.call(ctx, "Target.getTargets", nil, &targets); err != nil {
		return Identity{}, err
	}
	id, err := selectGeminiTab(targets.TargetInfos, origin)
	if err != nil {
		return Identity{}, err
	}
	var tab struct{ SessionID string }
	if err = p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}, &tab); err != nil {
		return Identity{}, err
	}
	p.session = tab.SessionID
	defer func() {
		p.session = ""
		end, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.call(end, "Target.detachFromTarget", map[string]any{"sessionId": tab.SessionID}, nil)
	}()
	identity, err := p.inspect(ctx, enterprise)
	if err == nil {
		c.verifiedTab = id
	}
	return identity, err
}
func (c *pagePipe) shutdown() {
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.seq++
	_ = c.write(ctx, map[string]any{"id": c.seq, "method": "Browser.close"})
}

// Inspect the live window when it is still open. A manually closed native
// window must be checked by reopening its dedicated profile.
func (w *Window) Verify(ctx context.Context, r Runtime) (Identity, error) {
	if w.Closed() {
		return r.Inspect(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	if w.workerCancel != nil {
		return r.workerInspect(ctx, "verify")
	}
	if w.pipe == nil {
		return Identity{}, ErrPagePending
	}
	origin, err := targetOrigin(r.Target)
	if err != nil {
		return Identity{}, err
	}
	identity, err := w.pipe.inspect(ctx, origin, r.Target == Enterprise)
	if err != nil {
		return Identity{}, err
	}
	// 在记录工作区前检查身份，输错邮箱后可在同一窗口重试。
	if err := r.checkRelogin(identity); err != nil {
		return Identity{}, err
	}
	if r.Target == Enterprise {
		if err := rememberWorkspace(r.Profile, identity.workspace); err != nil {
			return Identity{}, err
		}
	}
	return identity, nil
}

func (r Runtime) checkRelogin(identity Identity) error {
	if r.ExpectedEmail != "" && !strings.EqualFold(identity.Email, r.ExpectedEmail) {
		return ErrBrowserMismatch
	}
	if r.PreviousProfile != "" && r.Target == Enterprise {
		// 旧设备目录可能已经丢失。若保留了原工作区绑定，避免同邮箱切到其他组织。
		if _, err := os.Lstat(r.PreviousProfile); os.IsNotExist(err) {
			return nil
		}
		bound, err := readWorkspace(r.PreviousProfile)
		if err != nil || bound != "" && !strings.EqualFold(bound, identity.workspace) {
			return ErrBrowserMismatch
		}
	}
	return nil
}
