package gemini

import (
	"context"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

const (
	maxMediaRedirects = 5
	// mediaPartialMaxAttempts 是媒体下载连续返回 206（仍在转码）时的最大请求次数，含首次请求
	mediaPartialMaxAttempts = 12
)

// mediaPartialPollInterval 是媒体下载返回 206 时的轮询等待间隔
var mediaPartialPollInterval = 10 * time.Second

// remoteMediaHeaderTimeout 是下载客户端给出的媒体地址时等待响应头的上限，收到响应头后正文按空闲超时计
var remoteMediaHeaderTimeout = 30 * time.Second

// FetchMedia 使用账号固定身份和 Cookie 下载媒体内容，生成媒体的首跳地址带上账号在多账号 Cookie 中的序号；遇 206 转码中按间隔轮询直到 200 或达到次数上限
func (c *Client) FetchMedia(ctx context.Context, mediaURL string) ([]byte, error) {
	initialURL, err := url.Parse(mediaURL)
	if err != nil {
		return nil, err
	}
	generatedMedia := prepareGeneratedMediaURL(initialURL)
	if generatedMedia && c.authUser > 0 {
		initialURL.RawQuery = strings.TrimPrefix(initialURL.RawQuery+"&authuser="+strconv.Itoa(c.authUser), "&")
	}
	for attempt := 1; ; attempt++ {
		body, partial, err := c.fetchMediaOnce(ctx, initialURL, generatedMedia)
		if !partial {
			return body, err
		}
		if attempt >= mediaPartialMaxAttempts {
			return nil, retryableProtocolError(fmt.Sprintf("官网生成的媒体仍在转码（连续 %d 次返回 HTTP 206），暂无法下载，请稍后重试", mediaPartialMaxAttempts), nil)
		}
		logging.FromContext(ctx).Stage("生成媒体仍在转码，等待重试下载", "次数", attempt)
		timer := time.NewTimer(mediaPartialPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// fetchMediaOnce 沿重定向与中继链下载一次媒体内容，响应为 206 时关闭连接并返回 partial 为真
func (c *Client) fetchMediaOnce(ctx context.Context, initialURL *url.URL, generatedMedia bool) ([]byte, bool, error) {
	currentURL := initialURL
	for redirects := 0; redirects <= maxMediaRedirects; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, false, err
		}
		if generatedMedia {
			c.applyChromeHeaders(req, true)
			req.Header.Set("accept", "*/*")
			req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
			req.Header.Set("origin", "https://gemini.google.com")
			req.Header.Set("referer", "https://gemini.google.com/")
			req.Header.Set("sec-fetch-mode", "cors")
			req.Header.Set("sec-fetch-dest", "empty")
			req.Header.Set("priority", "u=1, i")
			if strings.HasSuffix(currentURL.Hostname(), ".usercontent.google.com") {
				req.Header.Set("sec-fetch-site", "same-site")
			} else {
				req.Header.Set("sec-fetch-site", "cross-site")
				req.Header.Set("sec-fetch-storage-access", "active")
			}
			req.Header[http.HeaderOrderKey] = generatedMediaHeaderOrder
		} else {
			c.applyChromeHeaders(req, false)
			req.Header.Set("Referer", "https://gemini.google.com/")
			req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
			req.Header[http.HeaderOrderKey] = xhrHeaderOrder
		}
		req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, false, transportProtocolError("下载媒体", err)
		}
		if err := c.absorbResponseCookies(req.URL, resp); err != nil {
			resp.Body.Close()
			return nil, false, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			resp.Body.Close()
			if location == "" {
				return nil, false, fmt.Errorf("下载媒体时重定向没有目标地址")
			}
			nextURL, err := currentURL.Parse(location)
			if err != nil {
				return nil, false, err
			}
			currentURL = nextURL
			continue
		}
		if resp.StatusCode == http.StatusPartialContent {
			resp.Body.Close()
			return nil, true, nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, false, responseStatusError(resp, "下载媒体")
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, false, retryableProtocolError("下载媒体时读取内容失败", err)
		}
		contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if generatedMedia && contentType == "text/plain" {
			nextURL, err := parseGeneratedMediaRelay(body)
			if err != nil {
				return nil, false, err
			}
			currentURL = nextURL
			continue
		}
		return body, false, nil
	}
	return nil, false, fmt.Errorf("下载媒体时重定向次数过多")
}

// FetchRemoteMedia 以账号的浏览器身份与出口、不带账号 Cookie 下载客户端给出的媒体地址，每条连接只连向解析后检查过的公网地址，声明或读到的大小超过 limit 时返回错误
func (c *Client) FetchRemoteMedia(ctx context.Context, mediaURL string, limit int64) ([]byte, error) {
	currentURL, err := url.Parse(mediaURL)
	if err != nil {
		return nil, err
	}
	for redirects := 0; redirects <= maxMediaRedirects; redirects++ {
		requestCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, err
		}
		c.applyChromeHeaders(req, false)
		req.Header.Set("Referer", "https://gemini.google.com/")
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
		req.Header[http.HeaderOrderKey] = xhrHeaderOrder
		req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
		headerTimer := time.AfterFunc(remoteMediaHeaderTimeout, func() {
			cancel(fmt.Errorf("%s 内没有收到 %s 的响应头", remoteMediaHeaderTimeout, currentURL.Host))
		})
		resp, err := c.mediaClient.Do(req)
		headerTimer.Stop()
		if err != nil {
			if cause := context.Cause(requestCtx); cause != nil && ctx.Err() == nil {
				return nil, cause
			}
			return nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			resp.Body.Close()
			if currentURL, err = currentURL.Parse(location); err != nil || location == "" {
				return nil, fmt.Errorf("重定向没有有效的 Location: %q", location)
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %s", resp.Status)
		}
		if resp.ContentLength > limit {
			return nil, fmt.Errorf("文件超过 %d 字节", limit)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > limit {
			return nil, fmt.Errorf("文件超过 %d 字节", limit)
		}
		return data, nil
	}
	return nil, fmt.Errorf("重定向超过 %d 次", maxMediaRedirects)
}

// newMediaClient 创建下载客户端给出的媒体地址的客户端：请求身份与代理和账号相同，不带 Cookie，建立连接前解析目标主机，只连接检查过的公网地址，经代理时按该地址建隧道
func newMediaClient(idle time.Duration, proxyURL string, major int) (tls_client.HttpClient, error) {
	tunnel, err := NewHTTPClient(idle, proxyURL, major)
	if err != nil {
		return nil, err
	}
	build, err := chromeBuildFor(major)
	if err != nil {
		return nil, err
	}
	dialer := tunnel.GetDialer()
	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(),
		tls_client.WithTimeoutSeconds(0),
		tls_client.WithClientProfile(build.clientProfile()),
		tls_client.WithRandomTLSExtensionOrder(),
		tls_client.WithNotFollowRedirects(),
		tls_client.WithCookieJar(newCookieJar()),
		tls_client.WithDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			checked, err := publicAddress(ctx, host)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(checked.String(), port))
		}),
	)
	if err != nil {
		return nil, err
	}
	return &idleClient{HttpClient: client, idle: idle}, nil
}

// idleClient 是请求连续 idle 没有收发数据时取消的 tls-client 客户端
type idleClient struct {
	tls_client.HttpClient
	idle time.Duration
}

func (c *idleClient) Do(req *http.Request) (*http.Response, error) {
	return doIdle(c.HttpClient.Do, req, c.idle)
}

// publicAddress 解析 host 并返回第一个地址，解析结果含本机、私网、链路本地、组播或未指定地址时返回错误
func publicAddress(ctx context.Context, host string) (netip.Addr, error) {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, address := range addresses {
		address = address.Unmap()
		if address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || address.IsMulticast() || address.IsUnspecified() {
			return netip.Addr{}, fmt.Errorf("主机 %s 解析到非公网地址 %s", host, address)
		}
	}
	return addresses[0].Unmap(), nil
}

// generatedMediaHeaderOrder 是 Chrome 稳定版页面 fetch 生成图下载链各跳的请求头顺序
var generatedMediaHeaderOrder = []string{
	"sec-ch-ua-full-version-list", "sec-ch-ua-platform", "sec-ch-ua", "sec-ch-ua-bitness",
	"sec-ch-ua-model", "sec-ch-ua-mobile", "sec-ch-ua-form-factors", "sec-ch-ua-wow64",
	"sec-ch-ua-arch", "sec-ch-ua-full-version", "user-agent", "sec-ch-ua-platform-version",
	"accept", "origin", "x-browser-channel", "x-browser-year", "x-browser-validation", "x-browser-copyright", "x-client-data", "x-sec-ch-ua-not-a-border",
	"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "sec-fetch-storage-access", "referer",
	"accept-encoding", "accept-language", "cookie", "priority",
}

// prepareGeneratedMediaURL 对齐 Gemini 页面生成媒体的 fetch 请求，生成图预览链补 =s1024-rj 尺寸
func prepareGeneratedMediaURL(mediaURL *url.URL) bool {
	if mediaURL.Scheme != "https" {
		return false
	}
	if mediaURL.Hostname() == "contribution.usercontent.google.com" {
		return true
	}
	if mediaURL.Hostname() != "lh3.googleusercontent.com" || !strings.HasPrefix(mediaURL.Path, "/gg-dl/") && !strings.HasPrefix(mediaURL.Path, "/gg/") {
		return false
	}
	if !strings.Contains(mediaURL.Path[strings.LastIndex(mediaURL.Path, "/")+1:], "=") {
		mediaURL.Path += "=s1024-rj"
	}
	query := mediaURL.Query()
	query.Set("alr", "yes")
	mediaURL.RawQuery = query.Encode()
	return true
}

// parseGeneratedMediaRelay 解析生成图下载链返回的下一跳
func parseGeneratedMediaRelay(body []byte) (*url.URL, error) {
	nextURL, err := url.Parse(strings.TrimSpace(string(body)))
	if err != nil {
		return nil, fmt.Errorf("解析生成媒体的地址: %w", err)
	}
	host := nextURL.Hostname()
	allowedHost := host == "lh3.googleusercontent.com" || host == "lh3.google.com" || strings.HasSuffix(host, ".usercontent.google.com")
	if nextURL.Scheme != "https" || !allowedHost || !strings.HasPrefix(nextURL.Path, "/rd-gg-dl/") && !strings.HasPrefix(nextURL.Path, "/rd-gg/") {
		return nil, fmt.Errorf("官网返回的生成媒体地址无法识别")
	}
	return nextURL, nil
}

// imageDownload 是官网“下载原图”请求 c8o8Fe 所需的生成图条目、会话标识与页面状态
type imageDownload struct {
	entry         []any
	cid           string
	rid           string
	rcid          string
	index         int
	mode          int
	variant       string
	level         ThinkingLevel
	temporaryChat bool
}

// FetchMediaContent 下载媒体内容，生成图片按官网“下载原图”取推荐尺寸原图
func (c *Client) FetchMediaContent(ctx context.Context, media Media) ([]byte, error) {
	if media.download == nil {
		return c.FetchMedia(ctx, media.URL)
	}
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil, err
	}
	payload, err := media.download.payload()
	if err != nil {
		return nil, err
	}
	result, err := c.batchExecute(ctx, bootstrap, batchRequest{
		rpcID: "c8o8Fe", payload: payload, sourcePath: "/app", language: bootstrap.Language, extension: "[0]",
		mode: media.download.mode, variant: media.download.variant, level: media.download.level, conversation: true, temporaryChat: media.download.temporaryChat,
	})
	if err != nil {
		return nil, err
	}
	downloadURL, ok := stringAt(result, 0)
	if !ok || downloadURL == "" {
		return nil, fmt.Errorf("官网没有返回原图下载地址")
	}
	return c.FetchMedia(ctx, downloadURL+"=d-I")
}

// payload 按页面逐字段重建图片条目：令牌、占位链接与变体号、类别与名称与标志与生成器与思维签名、artifact ID 与图片 ID，末尾为网页来源、Temporary Chat 状态与推荐尺寸
func (d imageDownload) payload() (string, error) {
	token, _ := stringAt(d.entry, 0, 3, 5)
	placeholder, _ := stringAt(d.entry, 1, 0)
	variant, _ := intAt(d.entry, 1, 1)
	source, _ := arrayAt(d.entry, 3)
	details := make([]any, 23)
	details[0], details[1], details[16] = 0, "", 0
	if category, ok := intAt(source, 0); ok {
		details[0] = category
	}
	if name, ok := stringAt(source, 1); ok {
		details[1] = name
	}
	if flag, _ := valueAt(source, 16); flag == true {
		details[16] = 1
	}
	details[18], _ = valueAt(source, 18)
	signature, _ := valueAt(source, 22)
	details[22] = jspbBooleans(signature)
	for len(details) > 0 && details[len(details)-1] == nil {
		details = details[:len(details)-1]
	}
	artifactID, _ := stringAt(d.entry, 8)
	imageID, _ := stringAt(d.entry, 9)
	if imageID == "" {
		imageID = generatedImageID(d.rcid, variant, d.index)
	}
	image := []any{
		[]any{nil, nil, nil, []any{nil, nil, nil, nil, nil, token}}, []any{placeholder, variant}, nil, details,
		nil, nil, nil, nil, artifactID, imageID,
	}
	temporaryChat := 0
	if d.temporaryChat {
		temporaryChat = 1
	}
	return pageJSON([]any{image, []any{d.rid, d.rcid, d.cid, nil, imageID}, 1, temporaryChat, 1})
}

// jspbBooleans 返回把布尔值序列化为 1、0 的副本，与页面 JSPB 序列化一致
func jspbBooleans(value any) any {
	switch typed := value.(type) {
	case bool:
		if typed {
			return 1
		}
		return 0
	case []any:
		copied := make([]any, len(typed))
		for index, item := range typed {
			copied[index] = jspbBooleans(item)
		}
		return copied
	default:
		return value
	}
}

// generatedImageID 按页面规则由 RCID、变体号与图片序号算出 16 位图片 ID，也用于下载文件名
func generatedImageID(rcid string, variant, index int) string {
	var hash int32
	for _, unit := range utf16.Encode([]rune(fmt.Sprintf("%s_%d_%d", rcid, variant, index))) {
		hash = hash<<5 - hash + int32(unit)
	}
	encoded := strconv.FormatInt(int64(math.Abs(float64(hash))), 36)
	encoded = encoded[max(0, len(encoded)-12):]
	return strings.Repeat(encoded, 8)[:16]
}
