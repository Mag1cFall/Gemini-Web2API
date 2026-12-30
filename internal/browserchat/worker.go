package browserchat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"time"
)

// The optional browser worker runs without the API's credentials or data mount.
// Its private Unix socket accepts a closed set of operations, never commands or URLs.
const workerEnv = "GEMINI_BROWSER_SOCKET"

var profileID = regexp.MustCompile(`^browser-[0-9a-f]{32}$`)

// ValidProfileID 只接受由 NewProfile 生成的单个目录名。
func ValidProfileID(id string) bool { return profileID.MatchString(id) }

type workerRequest struct {
	Op, ID, Target, Proxy            string
	Email, Model, Prompt, PreviousID string
	AuthUser                         int
}
type workerReply struct {
	Identity         *Identity `json:",omitempty"`
	Snapshot         string    `json:",omitempty"`
	Window           bool      `json:",omitempty"`
	Done             bool      `json:",omitempty"`
	Login            bool      `json:",omitempty"`
	Multiple         bool      `json:",omitempty"`
	Pending          bool      `json:",omitempty"`
	Mismatch         bool      `json:",omitempty"`
	ComposerMismatch bool      `json:",omitempty"`
	FillFailed       bool      `json:",omitempty"`
	Error            string    `json:",omitempty"`
}

func workerSocket() string            { return os.Getenv(workerEnv) }
func browserID(profile string) string { return filepath.Base(filepath.Dir(profile)) }
func workerCall(ctx context.Context, req workerRequest, handle func(workerReply) error) error {
	if !profileID.MatchString(req.ID) {
		return errors.New("无效的浏览器账号 ID")
	}
	c, err := (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, "unix", workerSocket())
	if err != nil {
		return errors.New("无法连接独立浏览器服务")
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if until, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(until)
	}
	if err = json.NewEncoder(c).Encode(req); err != nil {
		return err
	}
	dec := json.NewDecoder(c)
	for {
		var reply workerReply
		if err := dec.Decode(&reply); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("独立浏览器服务连接中断")
		}
		if reply.FillFailed {
			return ErrComposerFill
		}
		if reply.ComposerMismatch {
			return ErrComposerMismatch
		}
		if reply.Mismatch {
			return ErrBrowserMismatch
		}
		if reply.Multiple {
			return ErrMultiplePages
		}
		if reply.Pending {
			return ErrPagePending
		}
		if reply.Login {
			return ErrLoginRequired
		}
		if reply.Error != "" {
			return errors.New(reply.Error)
		}
		if reply.Done {
			return nil
		}
		if handle != nil {
			if err := handle(reply); err != nil {
				return err
			}
		}
	}
}

type liveLogin struct {
	window   *Window
	target   string
	verified atomic.Bool
}

func (r Runtime) workerInspect(ctx context.Context, op string) (Identity, error) {
	var id Identity
	q := workerRequest{Op: op, ID: browserID(r.Profile), Target: r.Target, Proxy: r.Proxy, AuthUser: r.AuthUser}
	if op == "verify" && r.PreviousProfile != "" {
		q.PreviousID = browserID(r.PreviousProfile)
		q.Email = r.ExpectedEmail
	}
	err := workerCall(ctx, q, func(reply workerReply) error {
		if reply.Identity == nil {
			return ErrPagePending
		}
		id = *reply.Identity
		return nil
	})
	return id, err
}
func workerWindow(ctx context.Context, profile, target, proxy string) (*Window, error) {
	id := browserID(profile)
	workerCtx, cancel := context.WithCancel(ctx)
	w := &Window{done: make(chan struct{}), workerCancel: cancel, screen: display{socket: filepath.Join(filepath.Dir(workerSocket()), id+".rfb")}}
	ready := make(chan error, 1)
	go func() {
		defer close(w.done)
		defer cancel()
		started := false
		err := workerCall(workerCtx, workerRequest{Op: "login", ID: id, Target: target, Proxy: proxy}, func(r workerReply) error {
			if !r.Window || started {
				return errors.New("无效的窗口状态")
			}
			started = true
			ready <- nil
			return nil
		})
		if !started {
			if err == nil {
				err = errors.New("浏览器已退出")
			}
			ready <- err
		}
	}()
	select {
	case err := <-ready:
		if err != nil {
			return nil, err
		}
		return w, nil
	case <-time.After(20 * time.Second):
		cancel()
		return nil, errors.New("浏览器窗口启动超时")
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
}

// ServeWorker must only be used inside a dedicated container. The directory
// containing socket is writable only by the worker. API mounts it read-only.
func ServeWorker(ctx context.Context, socket, root string) error {
	if workerSocket() != "" || !filepath.IsAbs(socket) || !filepath.IsAbs(root) {
		return errors.New("invalid worker configuration")
	}
	if err := remoteSupported(); err != nil {
		return err
	}
	if _, err := Executable(); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		if c, e := net.DialTimeout("unix", socket, time.Second); e == nil {
			c.Close()
			return errors.New("worker already running")
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	sessions := &workerSessions{ctx: ctx}
	defer sessions.close()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go sessions.serveBrowser(ctx, conn, root, filepath.Dir(socket))
	}
}

func (s *workerSessions) serveBrowser(parent context.Context, c net.Conn, root, socketDir string) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	var req workerRequest
	if err := json.NewDecoder(io.LimitReader(c, 16<<20)).Decode(&req); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(parent, LoginLifetime)
	defer cancel()
	go func() { var b [1]byte; _, _ = c.Read(b[:]); cancel() }()
	enc := json.NewEncoder(c)
	send := func(msg workerReply) error {
		_ = c.SetWriteDeadline(time.Now().Add(30 * time.Second))
		return enc.Encode(msg)
	}
	err := s.performWorker(ctx, req, root, socketDir, send)
	result := workerReply{Done: true}
	if errors.Is(err, ErrLoginRequired) {
		// The outer API keeps the same error contract. Log no URL or identity.
		if req.Op == "inspect" || req.Op == "chat" {
			if errors.Is(err, errSignInLink) {
				log.Printf("browser %s: Gemini sign-in page", req.Op)
			} else {
				log.Printf("browser %s: Google account redirect", req.Op)
			}
		}
		result.Login = true
	} else if errors.Is(err, ErrComposerMismatch) {
		result.ComposerMismatch = true
		result.Error = "独立浏览器操作失败（send）：" + ErrComposerMismatch.Error()
	} else if errors.Is(err, ErrBrowserMismatch) {
		result.Mismatch = true
	} else if errors.Is(err, ErrMultiplePages) {
		result.Multiple = true
	} else if errors.Is(err, ErrPagePending) || (errors.Is(err, context.DeadlineExceeded) && req.Op != "chat") {
		if req.Op == "chat" || req.Op == "inspect" {
			op, cause := actionDiagnostic(err)
			log.Printf("browser %s: stage=%s reason=%s", req.Op, op, cause)
		}
		result.Pending = true
	} else if err != nil {
		op, cause := actionDiagnostic(err)
		if req.Op == "chat" || req.Op == "inspect" {
			log.Printf("browser %s: stage=%s reason=%s", req.Op, op, cause)
		}
		result.FillFailed = errors.Is(err, ErrComposerFill)
		result.Error = "独立浏览器操作失败（" + op + "）：" + cause
	}
	_ = send(result)
}

func (s *workerSessions) performWorker(ctx context.Context, q workerRequest, root, socketDir string, send func(workerReply) error) error {
	if !profileID.MatchString(q.ID) || (q.Op != "discard" && !ValidTarget(q.Target)) {
		return errors.New("invalid worker request")
	}
	dir := filepath.Join(root, q.ID)
	profile := filepath.Join(dir, "profile")
	if q.Op == "login" {
		// A login may only create a fresh profile. It must never open an existing account.
		release, err := lockProfile(ctx, profile)
		if err != nil {
			return err
		}
		defer release()
		if err = os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err = os.Mkdir(profile, 0700); err != nil {
			_ = os.Remove(dir)
			return err
		}
		displayPath := filepath.Join(socketDir, q.ID+".rfb")
		w, err := openLocal(s.ctx, profile, q.Target, "remote", q.Proxy, displayPath, true)
		if err != nil {
			return err
		}
		active := &liveLogin{window: w, target: q.Target}
		s.login.Store(q.ID, active)
		defer func() {
			s.login.Delete(q.ID)
			// Removing the private display socket ends viewing; only the worker
			// may continue to drive the verified profile, through its pipe.
			err := os.Remove(displayPath)
			if active.verified.Load() && (err == nil || os.IsNotExist(err)) && !w.Closed() {
				w.pipe.mu.Lock()
				tab := w.pipe.verifiedTab
				w.pipe.mu.Unlock()
				s.put(&managedBrowser{window: w, tab: tab, profile: profile, target: q.Target, proxy: q.Proxy})
			} else {
				w.Close()
			}
		}()
		if err = send(workerReply{Window: true}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.Done():
			return nil
		}
	}
	if q.Op == "verify" {
		v, ok := s.login.Load(q.ID)
		if !ok {
			return ErrPagePending
		}
		active := v.(*liveLogin)
		if active.target != q.Target || active.window.Closed() {
			return ErrPagePending
		}
		check := Runtime{Profile: profile, Target: active.target, ExpectedEmail: q.Email}
		if q.PreviousID != "" {
			if !ValidProfileID(q.PreviousID) || q.PreviousID == q.ID || q.Email == "" {
				return ErrBrowserMismatch
			}
			check.PreviousProfile = filepath.Join(root, q.PreviousID, "profile")
		}
		id, err := active.window.Verify(ctx, check)
		if err != nil {
			return err
		}
		active.verified.Store(true)
		return send(workerReply{Identity: &id})
	}
	if q.Op == "discard" {
		release, err := lockProfile(ctx, profile)
		if err != nil {
			return err
		}
		defer release()
		if b := s.take(profile); b != nil {
			b.window.Close()
		}
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return nil
		}
		return discardLocked(profile)
	}
	if !ValidProfile(profile) {
		return errors.New("missing profile")
	}
	exe, err := Executable()
	if err != nil {
		return err
	}
	r := Runtime{Executable: exe, Profile: profile, Target: q.Target, Proxy: q.Proxy, AuthUser: q.AuthUser, sessions: s}
	switch q.Op {
	case "inspect":
		id, err := r.Inspect(ctx)
		if err != nil {
			return err
		}
		return send(workerReply{Identity: &id})
	case "chat":
		return r.Chat(ctx, q.Email, q.Model, q.Prompt, func(s string) error { return send(workerReply{Snapshot: s}) })
	default:
		return errors.New("unknown operation")
	}
}
