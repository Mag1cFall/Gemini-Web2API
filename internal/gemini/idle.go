package gemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// upstreamIdleTimeout 是上游请求连续没有收发数据的最长时长，等待响应头同样计入，收到响应头重新计时，持续收发数据的请求不限总时长
var upstreamIdleTimeout = 600 * time.Second

// errUpstreamIdle 表示上游请求长时间没有收发数据
var errUpstreamIdle = errors.New("官网连接长时间没有收发数据")

// doIdle 以 do 发出请求，请求连续 idle 没有收发数据时取消
func doIdle(do func(*http.Request) (*http.Response, error), req *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(idle, func() { cancel(errUpstreamIdle) })
	req = req.WithContext(ctx)
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &idleReader{ReadCloser: req.Body, ctx: ctx, timer: timer, idle: idle}
	}
	resp, err := do(req)
	if err != nil {
		timer.Stop()
		cancel(nil)
		return nil, idleError(ctx, idle, err)
	}
	timer.Reset(idle)
	resp.Body = &idleReader{ReadCloser: resp.Body, ctx: ctx, timer: timer, idle: idle, done: func() {
		timer.Stop()
		cancel(nil)
	}}
	return resp, nil
}

// idleReader 是每读到数据就重新计时的请求或响应正文，done 在响应正文关闭时结束计时
type idleReader struct {
	io.ReadCloser
	ctx   context.Context
	timer *time.Timer
	idle  time.Duration
	done  func()
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	if err != nil && err != io.EOF {
		err = idleError(r.ctx, r.idle, err)
	}
	return n, err
}

func (r *idleReader) Close() error {
	if r.done != nil {
		r.done()
	}
	return r.ReadCloser.Close()
}

// idleError 在请求因长时间没有收发数据被取消时返回写明时长的错误，其余错误原样返回
func idleError(ctx context.Context, idle time.Duration, err error) error {
	if !errors.Is(context.Cause(ctx), errUpstreamIdle) {
		return err
	}
	return fmt.Errorf("%w（%s）", errUpstreamIdle, idle)
}

// rpcTimeout 是单个 batchexecute RPC 的时限
const rpcTimeout = 600 * time.Second

// streamFirstEventTimeout 是生成流收到首个内容事件前的最长等待，心跳与非内容事件不算进展
var streamFirstEventTimeout = 600 * time.Second

// streamIdleTimeout 是生成流收到首个内容事件后距上一个内容事件的最长等待，心跳与非内容事件不算进展
var streamIdleTimeout = 600 * time.Second

// errStreamIdle 表示生成流长时间没有语义事件
var errStreamIdle = errors.New("官网的回答长时间没有新内容")

// streamIdleCause 记录实际触发生成流空闲超时的等待上限
type streamIdleCause struct {
	timeout time.Duration
}

func (e *streamIdleCause) Error() string {
	return fmt.Sprintf("官网的回答 %s 没有新内容", e.timeout)
}

func (e *streamIdleCause) Is(target error) bool {
	return target == errStreamIdle
}

// idleKey 是生成流上下文中空闲检测状态的键
type idleKey struct{}

// idleState 保存生成流最近一次内容进展的时间、是否已收到内容事件与超时定时器
type idleState struct {
	mu      sync.Mutex
	last    time.Time
	started bool
	stopped bool
	timer   *time.Timer
}

// watchStreamIdle 返回在首个内容前超过 streamFirstEventTimeout、首个内容后超过 streamIdleTimeout 没有进展时取消的上下文
func watchStreamIdle(parent context.Context) (context.Context, func()) {
	state := &idleState{last: time.Now()}
	ctx, cancel := context.WithCancelCause(context.WithValue(parent, idleKey{}, state))
	var check func()
	check = func() {
		state.mu.Lock()
		if state.stopped {
			state.mu.Unlock()
			return
		}
		limit := streamFirstEventTimeout
		if state.started {
			limit = streamIdleTimeout
		}
		if remaining := limit - time.Since(state.last); remaining > 0 {
			state.timer.Reset(remaining)
			state.mu.Unlock()
			return
		}
		state.stopped = true
		state.mu.Unlock()
		cancel(&streamIdleCause{timeout: limit})
	}
	state.mu.Lock()
	state.timer = time.AfterFunc(streamFirstEventTimeout, check)
	state.mu.Unlock()
	return ctx, func() {
		state.mu.Lock()
		state.stopped = true
		state.timer.Stop()
		state.mu.Unlock()
		cancel(nil)
	}
}

// progress 记录生成流的一次内容进展，首个内容到达后将空闲上限切换为 streamIdleTimeout
func progress(ctx context.Context) {
	if state, ok := ctx.Value(idleKey{}).(*idleState); ok {
		state.mu.Lock()
		state.last = time.Now()
		if !state.started && !state.stopped {
			state.started = true
			state.timer.Reset(streamIdleTimeout)
		}
		state.mu.Unlock()
	}
}

// streamIdleError 在生成流因长时间没有进展被取消时返回可换号重试的上游错误
func streamIdleError(ctx context.Context) error {
	var cause *streamIdleCause
	if !errors.As(context.Cause(ctx), &cause) {
		return nil
	}
	return &ProtocolError{
		HTTPStatus: 504, Code: 504, Retryable: true, Cause: errStreamIdle,
		Message: cause.Error(),
	}
}
