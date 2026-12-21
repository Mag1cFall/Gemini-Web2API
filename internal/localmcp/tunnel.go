package localmcp

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/bdandy/go-socks4" // 注册 socks4 与 socks4a 拨号器
	"golang.org/x/crypto/ssh"
	xproxy "golang.org/x/net/proxy"
)

const (
	tunnelDialTimeout      = 10 * time.Second
	tunnelHandshakeTimeout = 12 * time.Second
	tunnelURLTimeout       = 15 * time.Second
	tunnelKeepalivePeriod  = 25 * time.Second
	tunnelReconnectMin     = 2 * time.Second
	tunnelReconnectMax     = 30 * time.Second
	tunnelRotateBefore     = 10 * time.Minute
	tunnelRotateGrace      = 2 * time.Second
)

type tunnelProvider struct {
	name     string
	addr     string
	user     string
	bindHost string
	bindPort uint32
	maxAge   time.Duration
	domains  []string
}

var defaultTunnelProviders = []tunnelProvider{
	{
		name:     "pinggy",
		addr:     "a.pinggy.io:443",
		user:     "qr",
		bindHost: "0.0.0.0",
		bindPort: 0,
		maxAge:   60 * time.Minute,
		domains:  []string{".pinggy-free.link", ".free.pinggy.net", ".pinggy.link"},
	},
	{
		name:     "serveo-443",
		addr:     "serveo.net:443",
		user:     "serveo",
		bindHost: "",
		bindPort: 80,
		domains:  []string{".serveousercontent.com", ".serveo.net"},
	},
	{
		name:     "serveo-22",
		addr:     "serveo.net:22",
		user:     "serveo",
		bindHost: "",
		bindPort: 80,
		domains:  []string{".serveousercontent.com", ".serveo.net"},
	},
}

var publicURLPattern = regexp.MustCompile(`https://[a-zA-Z0-9._-]+(?:\.[a-zA-Z]{2,})(?::\d+)?`)

type tunnelSession struct {
	url       string
	provider  string
	expiresAt time.Time
	wait      func() error
	close     func()
}

type tunnelConnector func(ctx context.Context, provider tunnelProvider, localAddr, proxyAddr string) (*tunnelSession, error)

func openTunnel(ctx context.Context, localAddr, proxyAddr string, onURL func(url string)) (*Tunnel, error) {
	return openTunnelWith(ctx, localAddr, proxyAddr, onURL, defaultTunnelProviders, connectSSHTunnel, tunnelReconnectMin, tunnelRotateBefore, tunnelRotateGrace)
}

func openTunnelWith(ctx context.Context, localAddr, proxyAddr string, onURL func(url string), providers []tunnelProvider, connect tunnelConnector, initialBackoff, rotateBefore, rotateGrace time.Duration) (*Tunnel, error) {
	runCtx, cancel := context.WithCancel(ctx)
	sess, idx, err := connectAnyProvider(runCtx, providers, 0, localAddr, proxyAddr, connect)
	if err != nil {
		cancel()
		return nil, err
	}
	if sess.provider == "" {
		sess.provider = providers[idx].name
	}
	if sess.expiresAt.IsZero() && providers[idx].maxAge > 0 {
		sess.expiresAt = time.Now().Add(providers[idx].maxAge)
	}

	t := &Tunnel{
		url:       sess.url,
		provider:  sess.provider,
		expiresAt: sess.expiresAt,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	if onURL != nil {
		onURL(sess.url)
	}

	go t.supervise(runCtx, sess, idx, providers, localAddr, proxyAddr, onURL, connect, initialBackoff, rotateBefore, rotateGrace)
	return t, nil
}

// nextRotateDelay 返回距下次预建轮换或失败退避重试的等待时长；第二个返回值为 false 时不启动轮换定时器
func nextRotateDelay(now, expiresAt, retryAt time.Time, rotateBefore time.Duration) (time.Duration, bool) {
	if !retryAt.IsZero() {
		return max(retryAt.Sub(now), 0), true
	}
	if !expiresAt.IsZero() {
		return max(expiresAt.Sub(now)-rotateBefore, 0), true
	}
	return 0, false
}

func (t *Tunnel) supervise(ctx context.Context, current *tunnelSession, providerIdx int, providers []tunnelProvider, localAddr, proxyAddr string, onURL func(url string), connect tunnelConnector, initialBackoff, rotateBefore, rotateGrace time.Duration) {
	defer close(t.done)
	if initialBackoff <= 0 {
		initialBackoff = tunnelReconnectMin
	}
	backoff := initialBackoff
	nextIdx := providerIdx
	var waitDone chan struct{}
	var waiting *tunnelSession
	var retryRotateAt time.Time

	for {
		if current != nil {
			if waiting != current {
				waiting = current
				waitDone = make(chan struct{})
				go func(s *tunnelSession, done chan struct{}) {
					_ = s.wait()
					close(done)
				}(current, waitDone)
			}

			var rotateCh <-chan time.Time
			var rotateTimer *time.Timer
			if delay, ok := nextRotateDelay(time.Now(), current.expiresAt, retryRotateAt, rotateBefore); ok {
				rotateTimer = time.NewTimer(delay)
				rotateCh = rotateTimer.C
			}

			rotated := false
			select {
			case <-ctx.Done():
				if rotateTimer != nil {
					rotateTimer.Stop()
				}
				current.close()
				<-waitDone
				return
			case <-waitDone:
				if rotateTimer != nil {
					rotateTimer.Stop()
				}
				current.close()
				current = nil
				waiting = nil
				retryRotateAt = time.Time{}
				// 断开后从下一个提供方开始重连，降低单家限流或维护导致连续失败的概率
				nextIdx = (nextIdx + 1) % len(providers)
			case <-rotateCh:
				// 到期前预建新隧道并同步回调切换，确认新入口就绪后再关闭旧隧道
				nextSess, idx, err := connectAnyProvider(ctx, providers, nextIdx, localAddr, proxyAddr, connect)
				if err != nil {
					if ctx.Err() != nil {
						current.close()
						<-waitDone
						return
					}
					// 预建失败时保留现有隧道与真实到期时间，独立记录退避后的重试时刻
					retry := min(backoff, tunnelReconnectMax)
					backoff = min(backoff*2, tunnelReconnectMax)
					nextIdx = (nextIdx + 1) % len(providers)
					retryRotateAt = time.Now().Add(retry)
					rotated = true
				} else {
					if nextSess.provider == "" {
						nextSess.provider = providers[idx].name
					}
					if nextSess.expiresAt.IsZero() && providers[idx].maxAge > 0 {
						nextSess.expiresAt = time.Now().Add(providers[idx].maxAge)
					}
					oldSess := current
					t.mu.Lock()
					changed := t.url != nextSess.url
					t.url = nextSess.url
					t.provider = nextSess.provider
					t.expiresAt = nextSess.expiresAt
					t.mu.Unlock()
					if changed && onURL != nil {
						onURL(nextSess.url)
					}
					if rotateGrace > 0 {
						grace := time.NewTimer(rotateGrace)
						select {
						case <-ctx.Done():
							grace.Stop()
							oldSess.close()
							nextSess.close()
							<-waitDone
							return
						case <-grace.C:
						}
					}
					oldSess.close()
					<-waitDone
					current = nextSess
					waiting = nil
					retryRotateAt = time.Time{}
					nextIdx = idx
					backoff = initialBackoff
					rotated = true
				}
			}
			if rotated {
				continue
			}
		}

		if ctx.Err() != nil {
			return
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		sess, idx, err := connectAnyProvider(ctx, providers, nextIdx, localAddr, proxyAddr, connect)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			backoff = min(backoff*2, tunnelReconnectMax)
			nextIdx = (nextIdx + 1) % len(providers)
			continue
		}
		if sess.provider == "" {
			sess.provider = providers[idx].name
		}
		if sess.expiresAt.IsZero() && providers[idx].maxAge > 0 {
			sess.expiresAt = time.Now().Add(providers[idx].maxAge)
		}

		current = sess
		nextIdx = idx
		backoff = initialBackoff

		t.mu.Lock()
		changed := t.url != sess.url
		t.url = sess.url
		t.provider = sess.provider
		t.expiresAt = sess.expiresAt
		t.mu.Unlock()
		if changed && onURL != nil {
			onURL(sess.url)
		}
	}
}

func connectAnyProvider(ctx context.Context, providers []tunnelProvider, startIdx int, localAddr, proxyAddr string, connect tunnelConnector) (*tunnelSession, int, error) {
	var errs []string
	n := len(providers)
	for offset := range n {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		idx := (startIdx + offset) % n
		provider := providers[idx]
		sess, err := connect(ctx, provider, localAddr, proxyAddr)
		if err == nil {
			return sess, idx, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", provider.name, err))
	}
	return nil, 0, fmt.Errorf("all tunnel providers failed: %s", strings.Join(errs, "; "))
}

// connectSSHTunnel 建立单次纯 Go SSH 反向隧道连接，返回分配的公网 HTTPS 地址与生命周期控制句柄
func connectSSHTunnel(ctx context.Context, provider tunnelProvider, localAddr, proxyAddr string) (*tunnelSession, error) {
	cfg := &ssh.ClientConfig{
		User:            provider.user,
		Auth:            buildSSHAuth(),
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         tunnelHandshakeTimeout,
	}

	rawConn, err := dialWithProxy(ctx, proxyAddr, provider.addr, tunnelDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	_ = rawConn.SetDeadline(time.Now().Add(tunnelHandshakeTimeout))
	cc, chans, reqs, err := ssh.NewClientConn(rawConn, provider.addr, cfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("ssh handshake: %w", err)
	}
	_ = rawConn.SetDeadline(time.Time{})
	client := ssh.NewClient(cc, chans, reqs)

	var closeOnce sync.Once
	stopKeepalive := make(chan struct{})
	closeAll := func() {
		closeOnce.Do(func() {
			close(stopKeepalive)
			_ = client.Close()
			_ = rawConn.Close()
		})
	}

	// 直接接管 forwarded-tcpip 通道，避免不同隧道服务回传 bindAddr 格式不一致导致转发拒绝
	fwdChans := client.HandleChannelOpen("forwarded-tcpip")
	go func() {
		for newChan := range fwdChans {
			rc, chReqs, err := newChan.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(chReqs)
			go forwardChannel(rc, localAddr)
		}
	}()

	type tcpipForwardRequest struct {
		BindAddr string
		BindPort uint32
	}
	ok, _, err := client.SendRequest("tcpip-forward", true, ssh.Marshal(&tcpipForwardRequest{
		BindAddr: provider.bindHost,
		BindPort: provider.bindPort,
	}))
	if err != nil || !ok {
		closeAll()
		return nil, fmt.Errorf("tcpip-forward(%s:%d) ok=%v err=%v", provider.bindHost, provider.bindPort, ok, err)
	}

	sess, err := client.NewSession()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("new session: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		closeAll()
		return nil, err
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		_ = sess.Close()
		closeAll()
		return nil, err
	}
	if err := sess.Shell(); err != nil {
		_ = sess.Close()
		closeAll()
		return nil, fmt.Errorf("shell: %w", err)
	}

	urlCh := make(chan string, 1)
	go scanAssignedURL(stdout, provider.domains, urlCh)
	go scanAssignedURL(stderr, provider.domains, urlCh)

	waitCtx, cancelWait := context.WithTimeout(ctx, tunnelURLTimeout)
	defer cancelWait()

	var assignedURL string
	select {
	case assignedURL = <-urlCh:
	case <-waitCtx.Done():
		_ = sess.Close()
		closeAll()
		return nil, fmt.Errorf("timed out waiting for tunnel public URL: %w", waitCtx.Err())
	}

	// 周期发送 SSH 保活，及时发现 NAT 或代理静默断链以触发重连
	go func() {
		ticker := time.NewTicker(tunnelKeepalivePeriod)
		defer ticker.Stop()
		for {
			select {
			case <-stopKeepalive:
				return
			case <-ticker.C:
				if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
					closeAll()
					return
				}
			}
		}
	}()

	return &tunnelSession{
		url: assignedURL,
		wait: func() error {
			err := client.Wait()
			_ = sess.Close()
			return err
		},
		close: func() {
			_ = sess.Close()
			closeAll()
		},
	}, nil
}

func buildSSHAuth() []ssh.AuthMethod {
	return []ssh.AuthMethod{
		ssh.Password(""),
		ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			return make([]string, len(questions)), nil
		}),
	}
}

func scanAssignedURL(r io.Reader, domains []string, out chan<- string) {
	buf := make([]byte, 4096)
	var carry string
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := carry + string(buf[:n])
			for _, candidate := range publicURLPattern.FindAllString(chunk, -1) {
				if isTunnelPublicURL(candidate, domains) {
					select {
					case out <- strings.TrimRight(candidate, "/"):
					default:
					}
				}
			}
			// 保留末尾片段避免 URL 跨 Read 边界被切开
			if len(chunk) > 256 {
				carry = chunk[len(chunk)-256:]
			} else {
				carry = chunk
			}
		}
		if err != nil {
			return
		}
	}
}

func isTunnelPublicURL(raw string, domains []string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasPrefix(host, "dashboard.") || strings.HasPrefix(host, "admin.") || strings.HasPrefix(host, "www.") {
		return false
	}
	for _, suffix := range domains {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

func forwardChannel(remote io.ReadWriteCloser, localAddr string) {
	defer remote.Close()
	local, err := net.DialTimeout("tcp", localAddr, 5*time.Second)
	if err != nil {
		return
	}
	defer local.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(local, remote)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(remote, local)
		done <- struct{}{}
	}()
	<-done
}

// dialWithProxy 按 proxyAddr（空直连、http/https CONNECT、socks4/socks4a、socks5/socks5h）拨号到目标地址
func dialWithProxy(ctx context.Context, proxyAddr, targetAddr string, timeout time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	proxyAddr = strings.TrimSpace(proxyAddr)
	if proxyAddr == "" {
		return dialer.DialContext(ctx, "tcp", targetAddr)
	}
	u, err := url.Parse(proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return dialViaHTTPConnect(ctx, dialer, u, targetAddr, timeout)
	case "socks4", "socks4a", "socks5", "socks5h":
		socksDialer, err := xproxy.FromURL(u, dialer)
		if err != nil {
			return nil, err
		}
		if ctxDialer, ok := socksDialer.(xproxy.ContextDialer); ok {
			return ctxDialer.DialContext(ctx, "tcp", targetAddr)
		}
		return socksDialer.Dial("tcp", targetAddr)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
}

func dialViaHTTPConnect(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, targetAddr string, timeout time.Duration) (net.Conn, error) {
	host := proxyURL.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		defaultPort := "80"
		if strings.EqualFold(proxyURL.Scheme, "https") {
			defaultPort = "443"
		}
		host = net.JoinHostPort(host, defaultPort)
	}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	_ = conn.SetDeadline(time.Now().Add(timeout))
	var req strings.Builder
	req.WriteString("CONNECT ")
	req.WriteString(targetAddr)
	req.WriteString(" HTTP/1.1\r\nHost: ")
	req.WriteString(targetAddr)
	req.WriteString("\r\n")
	if proxyURL.User != nil {
		pw, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pw))
		req.WriteString("Proxy-Authorization: Basic ")
		req.WriteString(cred)
		req.WriteString("\r\n")
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT status %s (%s)", strconv.Itoa(resp.StatusCode), resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}
