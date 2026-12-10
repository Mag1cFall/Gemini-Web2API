package gemini

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	tls "github.com/bogdanfinn/utls"
	"golang.org/x/net/proxy"
)

// chromeTLSHandshakeTimeout 是 Chromium SSLConnectJob 的 kSSLHandshakeTimeout
const chromeTLSHandshakeTimeout = 30 * time.Second

// chromeConnectTimeoutSeconds 是建立 TCP 连接与代理隧道的时限，单位秒
const chromeConnectTimeoutSeconds = 30

// chromeIdleConnTimeout 是空闲 HTTP/2 连接保留的时长，与 Chromium kUsedIdleSocketTimeout（300 秒）一致
const chromeIdleConnTimeout = 5 * time.Minute

// directIPv6FallbackTTL 是直连 IPv6 触发人机验证拦截后改走 IPv4 的持续时长
const directIPv6FallbackTTL = 2 * time.Hour

// directIPv6BlockedUntil 记录直连 IPv6 被人机验证拦截后优先走 IPv4 的截止时间（Unix 纳秒）
var directIPv6BlockedUntil atomic.Int64

func preferDirectIPv4(now time.Time) bool {
	return now.UnixNano() < directIPv6BlockedUntil.Load()
}

func markDirectIPv6Blocked(until time.Time) {
	target := until.UnixNano()
	for {
		current := directIPv6BlockedUntil.Load()
		if current >= target {
			return
		}
		if directIPv6BlockedUntil.CompareAndSwap(current, target) {
			return
		}
	}
}

func clearDirectIPv6Blocked() {
	directIPv6BlockedUntil.Store(0)
}

// chromeWeights 是 Chrome 按 priority 请求头的紧急度 u 写入 HEADERS 帧的权重减一，即 Chromium Spdy3PriorityToHttp2Weight(u) - 1
var chromeWeights = [8]uint8{255, 219, 182, 146, 109, 73, 36, 0}

// chromeStreamPriority 返回 Chrome 为 priority 请求头写入 HEADERS 帧的独占优先级，紧急度缺省为 3，依赖由传输按连接上仍打开的流选择
func chromeStreamPriority(priority string) http2.PriorityParam {
	urgency := 3
	for _, item := range strings.Split(priority, ",") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(item), "u="); ok {
			urgency, _ = strconv.Atoi(value)
		}
	}
	return http2.PriorityParam{Exclusive: true, Weight: chromeWeights[urgency]}
}

// atomicCookieJar 将可替换的 CookieJar 封装为并发安全的固定指针，避免续签替换时与并发请求读写 http.Client.Jar 竞争
type atomicCookieJar struct {
	current atomic.Pointer[http.CookieJar]
}

func newAtomicCookieJar(jar http.CookieJar) *atomicCookieJar {
	wrapped := &atomicCookieJar{}
	wrapped.swap(jar)
	return wrapped
}

func (a *atomicCookieJar) swap(jar http.CookieJar) {
	if jar == nil {
		a.current.Store(nil)
		return
	}
	a.current.Store(&jar)
}

func (a *atomicCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if current := a.current.Load(); current != nil {
		(*current).SetCookies(u, cookies)
	}
}

func (a *atomicCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if current := a.current.Load(); current != nil {
		return (*current).Cookies(u)
	}
	return nil
}

// chromeClient 是按 Chrome 网络栈发出请求的客户端：https 请求经 client 的 Chrome HTTP/2 连接池，明文 http 请求与 Chrome 一样以 HTTP/1.1 经内嵌的 tls-client 客户端发出，两者共用 Cookie jar 与代理拨号器，请求连续 idle 没有收发数据时取消
type chromeClient struct {
	tls_client.HttpClient
	jar            *atomicCookieJar
	client         http.Client
	noCookieClient http.Client
	idle           time.Duration
}

func (c *chromeClient) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" {
		return doIdle(c.HttpClient.Do, req, c.idle)
	}
	return doIdle(c.client.Do, req, c.idle)
}

// DoNoCookie 按与账号相同的 Chrome HTTP/2 传输与代理发出请求，不附带 Cookie jar
func (c *chromeClient) DoNoCookie(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" {
		return doIdle(c.HttpClient.Do, req, c.idle)
	}
	return doIdle(c.noCookieClient.Do, req, c.idle)
}

func (c *chromeClient) CloseIdleConnections() {
	c.client.CloseIdleConnections()
	c.noCookieClient.CloseIdleConnections()
	c.HttpClient.CloseIdleConnections()
}

func (c *chromeClient) SetCookieJar(jar http.CookieJar) {
	if c.jar != nil {
		c.jar.swap(jar)
		return
	}
	c.HttpClient.SetCookieJar(jar)
	c.client.Jar = jar
}

type h2Transport interface {
	RoundTrip(*fhttp.Request) (*fhttp.Response, error)
	CloseIdleConnections()
}

type forcedNetworkDialer struct {
	dialer  proxy.ContextDialer
	network string
}

func (d forcedNetworkDialer) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	return d.dialer.DialContext(ctx, d.network, address)
}

func isIPv6Conn(conn net.Conn) bool {
	if conn == nil {
		return false
	}
	addr, ok := conn.RemoteAddr().(*net.TCPAddr)
	return ok && addr.IP != nil && addr.IP.To4() == nil
}

func isSorryRedirect(resp *http.Response) bool {
	if resp == nil || resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return false
	}
	location, err := resp.Location()
	return err == nil && strings.HasSuffix(location.Hostname(), "google.com") && strings.HasPrefix(location.Path, "/sorry")
}

func cloneReplayableRequest(req *http.Request) (*http.Request, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return req.Clone(req.Context()), true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	cloned := req.Clone(req.Context())
	cloned.Body = body
	return cloned, true
}

// chromeTransport 把请求转为 Mag1cFall/fhttp 请求，以 Chrome 的 TLS 握手、HTTP/2 设置与按请求的 HEADERS 优先级发出；直连模式下若 IPv6 出口被人机验证拦截而 IPv4 正常，自动回退 IPv4
type chromeTransport struct {
	transport     h2Transport
	ipv4Transport h2Transport
	direct        bool
	usedIPv6      atomic.Bool
}

// newChromeTransport 创建经 dialer 建立 TCP 连接、以 profile 的 ClientHello 与 HTTP/2 设置建立连接的传输，HEADERS 帧按 Chrome 网络栈依赖于连接上仍打开的流
func newChromeTransport(dialer proxy.ContextDialer, profile profiles.ClientProfile, direct bool) *chromeTransport {
	settings := make(map[http2.SettingID]uint32, len(profile.GetSettings()))
	for id, value := range profile.GetSettings() {
		settings[http2.SettingID(id)] = value
	}
	order := make([]http2.SettingID, 0, len(profile.GetSettingsOrder()))
	for _, id := range profile.GetSettingsOrder() {
		order = append(order, http2.SettingID(id))
	}
	hello := profile.GetClientHelloId()
	ct := &chromeTransport{direct: direct}
	newH2 := func(d proxy.ContextDialer, onDial func(net.Conn)) *http2.Transport {
		sessions := tls.NewLRUClientSessionCache(32)
		return &http2.Transport{
			DialTLS: func(network, address string, _ *tls.Config) (net.Conn, error) {
				return dialChromeTLS(d, sessions, hello, network, address, onDial)
			},
			Settings:             settings,
			SettingsOrder:        order,
			PseudoHeaderOrder:    profile.GetPseudoHeaderOrder(),
			ConnectionFlow:       profile.GetConnectionFlow(),
			IdleConnTimeout:      chromeIdleConnTimeout,
			PriorityDependencies: true,
		}
	}
	ct.transport = newH2(dialer, func(conn net.Conn) {
		ct.usedIPv6.Store(isIPv6Conn(conn))
	})
	if direct {
		ct.ipv4Transport = newH2(forcedNetworkDialer{dialer: dialer, network: "tcp4"}, nil)
	}
	return ct
}

// dialChromeTLS 建立 TLS 连接并要求协商 HTTP/2，扩展顺序与 Chrome 一样每条连接随机排列
func dialChromeTLS(dialer proxy.ContextDialer, sessions tls.ClientSessionCache, hello tls.ClientHelloID, network, address string, onDial func(net.Conn)) (net.Conn, error) {
	raw, err := dialer.DialContext(context.Background(), network, address)
	if err != nil {
		return nil, err
	}
	if onDial != nil {
		onDial(raw)
	}
	host, _, _ := net.SplitHostPort(address)
	conn := tls.UClient(raw, &tls.Config{ServerName: host, ClientSessionCache: sessions, OmitEmptyPsk: true}, hello, true, false, false)
	ctx, cancel := context.WithTimeout(context.Background(), chromeTLSHandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if protocol := conn.ConnectionState().NegotiatedProtocol; protocol != http2.NextProtoTLS {
		_ = conn.Close()
		return nil, fmt.Errorf("连接 %s 没有协商出 HTTP/2（实际为 %q），代理需要原样转发 HTTPS 连接", address, protocol)
	}
	return conn, nil
}

func (t *chromeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.direct || t.ipv4Transport == nil {
		return t.roundTrip(t.transport, req)
	}
	if preferDirectIPv4(time.Now()) {
		resp, err := t.roundTrip(t.ipv4Transport, req)
		if err == nil {
			return resp, nil
		}
		if req.Context().Err() == nil {
			if retryReq, ok := cloneReplayableRequest(req); ok {
				clearDirectIPv6Blocked()
				return t.roundTrip(t.transport, retryReq)
			}
		}
		return nil, err
	}
	resp, err := t.roundTrip(t.transport, req)
	if err != nil {
		return nil, err
	}
	if !isSorryRedirect(resp) || !t.usedIPv6.Load() {
		return resp, nil
	}
	retryReq, ok := cloneReplayableRequest(req)
	if !ok {
		return resp, nil
	}
	v4Resp, v4Err := t.roundTrip(t.ipv4Transport, retryReq)
	if v4Err != nil || isSorryRedirect(v4Resp) {
		if v4Resp != nil {
			v4Resp.Body.Close()
		}
		return resp, nil
	}
	resp.Body.Close()
	markDirectIPv6Blocked(time.Now().Add(directIPv6FallbackTTL))
	t.transport.CloseIdleConnections()
	return v4Resp, nil
}

func (t *chromeTransport) roundTrip(rt h2Transport, req *http.Request) (*http.Response, error) {
	body := req.Body
	if body == http.NoBody {
		body = nil
	}
	upstream := (&fhttp.Request{
		Method:        req.Method,
		URL:           req.URL,
		Header:        fhttp.Header(req.Header),
		Body:          body,
		GetBody:       req.GetBody,
		ContentLength: req.ContentLength,
		Host:          req.Host,
	}).WithContext(http2.WithHeaderPriority(req.Context(), chromeStreamPriority(req.Header.Get("priority"))))
	resp, err := rt.RoundTrip(upstream)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status:        resp.Status,
		StatusCode:    resp.StatusCode,
		Proto:         resp.Proto,
		ProtoMajor:    resp.ProtoMajor,
		ProtoMinor:    resp.ProtoMinor,
		Header:        http.Header(resp.Header),
		Body:          resp.Body,
		ContentLength: resp.ContentLength,
		Uncompressed:  resp.Uncompressed,
		Request:       req,
		TLS:           resp.TLS,
	}, nil
}

func (t *chromeTransport) CloseIdleConnections() {
	t.transport.CloseIdleConnections()
	if t.ipv4Transport != nil {
		t.ipv4Transport.CloseIdleConnections()
	}
}
