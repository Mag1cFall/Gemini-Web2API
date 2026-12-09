package app

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/bdandy/go-socks4" // go-socks4 向 x/net/proxy 注册 socks4 与 socks4a
	"golang.org/x/mod/semver"
	xproxy "golang.org/x/net/proxy"

	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

// releaseRepo 是 GitHub 仓库网页根地址，在线更新的跳转、Atom 订阅与发行包下载均基于此地址
const releaseRepo = "https://github.com/Mag1cFall/Gemini-Web2API"

// releaseCheckInterval 是成功读取最新发行版本后的缓存时长
const releaseCheckInterval = time.Hour

// releaseRetryInterval 是检查失败且上游未给出恢复时刻时的自动重查间隔
const releaseRetryInterval = 5 * time.Minute

// releaseCheckTimeout 是读取一次最新发行版本的总时限
const releaseCheckTimeout = 10 * time.Second

// githubRelease 是 GitHub 最新正式发行版本中用到的字段
type githubRelease struct {
	TagName     string
	Body        string
	HTMLURL     string
	PublishedAt time.Time
}

// updateHTTPError 表示访问 GitHub 返回了非预期 HTTP 状态
type updateHTTPError struct {
	status      int
	rateLimited bool
	retryAt     time.Time
}

func (err *updateHTTPError) Error() string {
	if err.rateLimited {
		return fmt.Sprintf("GitHub 访问频率受限（HTTP %d）", err.status)
	}
	if text := http.StatusText(err.status); text != "" {
		return fmt.Sprintf("HTTP %d %s", err.status, text)
	}
	return fmt.Sprintf("HTTP %d", err.status)
}

// selfUpdater 读取最新发行版本、下载发行包并安装到当前可执行文件
type selfUpdater struct {
	version      string
	mode         string
	releaseURL   string
	checkTimeout time.Duration
	executable   string
	proxy        func() string
	restart      func()
	now          func() time.Time
	mu           sync.Mutex
	release      *githubRelease
	checked      time.Time
	checkErr     error
	retryAt      time.Time
	updating     bool
	progress     admin.UpdateProgress
}

// newSelfUpdater 按构建版本创建更新器，proxy 返回下载使用的代理，restart 在安装完成后重启到新版本
func newSelfUpdater(version string, executable string, proxy func() string, restart func()) *selfUpdater {
	return &selfUpdater{
		version: version, mode: updateMode(version), releaseURL: releaseRepo, checkTimeout: releaseCheckTimeout,
		executable: executable, proxy: proxy, restart: restart, now: time.Now,
	}
}

func (u *selfUpdater) currentTime() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

func (u *selfUpdater) repoURL() string {
	return strings.TrimRight(u.releaseURL, "/")
}

func (u *selfUpdater) timeout() time.Duration {
	if u.checkTimeout > 0 {
		return u.checkTimeout
	}
	return releaseCheckTimeout
}

// updateMode 返回更新方式：development 为源码构建，container 随镜像更新，binary 可原地替换
func updateMode(version string) string {
	if !semver.IsValid(version) || semver.Prerelease(version) != "" || semver.Build(version) != "" {
		return "development"
	}
	if proxypool.InContainer() {
		return "container"
	}
	return "binary"
}

// updateProxy 返回下载更新使用的代理：配置的第一个代理，未配置时为系统代理
func updateProxy(configured string) string {
	if proxies := config.SplitList(configured); len(proxies) > 0 {
		return proxies[0]
	}
	return proxypool.System()
}

// UpdateStatus 返回当前版本与最新发行版本，refresh 为 true、成功缓存过期或到达失败重查时刻时重新读取
func (u *selfUpdater) UpdateStatus(ctx context.Context, refresh bool) (admin.UpdateStatus, error) {
	now := u.currentTime()
	u.mu.Lock()
	stale := false
	switch {
	case refresh || u.checked.IsZero():
		stale = true
	case u.checkErr != nil:
		if !u.retryAt.IsZero() {
			stale = !now.Before(u.retryAt)
		} else {
			stale = now.Sub(u.checked) >= releaseRetryInterval
		}
	default:
		stale = now.Sub(u.checked) >= releaseCheckInterval
	}
	u.mu.Unlock()
	if stale {
		release, retryAt, err := u.fetchRelease(ctx)
		if ctx.Err() != nil {
			return admin.UpdateStatus{}, ctx.Err()
		}
		u.mu.Lock()
		u.checked, u.checkErr, u.retryAt = u.currentTime(), err, retryAt
		if err == nil {
			u.release = release
		}
		u.mu.Unlock()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.statusLocked(), nil
}

// ApplyUpdate 下载最新发行包并安装、重启到新版本
func (u *selfUpdater) ApplyUpdate(ctx context.Context) (admin.UpdateStatus, error) {
	u.mu.Lock()
	switch {
	case u.mode == "container":
		u.mu.Unlock()
		return admin.UpdateStatus{}, admin.UpdateConflict("Docker 部署随镜像更新")
	case u.mode != "binary":
		u.mu.Unlock()
		return admin.UpdateStatus{}, admin.UpdateConflict("源码构建不支持在线更新")
	case u.updating:
		u.mu.Unlock()
		return admin.UpdateStatus{}, admin.UpdateConflict("更新正在进行")
	}
	u.updating = true
	u.progress = admin.UpdateProgress{Stage: "download"}
	u.mu.Unlock()
	release, _, err := u.fetchRelease(ctx)
	if err == nil && semver.Compare(release.TagName, u.version) <= 0 {
		err = admin.UpdateConflict("当前已是最新版本 " + u.version)
	}
	if err == nil {
		logging.Info(logging.SourceService, "在线更新", "阶段", "1/2 下载发行包", "版本", release.TagName)
		err = u.install(ctx, release)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		u.updating = false
		logging.Error(logging.SourceService, "在线更新失败", "错误", err)
		return admin.UpdateStatus{}, err
	}
	u.release, u.checked, u.checkErr, u.retryAt = release, u.currentTime(), nil, time.Time{}
	u.progress.Stage = "restart"
	logging.Info(logging.SourceService, "在线更新完成", "版本", release.TagName)
	status := u.statusLocked()
	u.restart()
	return status, nil
}

// statusLocked 在持有锁时生成更新状态
func (u *selfUpdater) statusLocked() admin.UpdateStatus {
	status := admin.UpdateStatus{Current: u.version, Mode: u.mode, CheckedAt: u.checked, Updating: u.updating}
	if u.updating {
		progress := u.progress
		status.Progress = &progress
	}
	if u.checkErr != nil {
		status.Error = u.checkErr.Error()
	}
	if release := u.release; release != nil {
		status.Latest, status.Notes, status.URL, status.PublishedAt = release.TagName, release.Body, release.HTMLURL, release.PublishedAt
		status.Available = semver.Compare(release.TagName, u.version) > 0
	} else {
		status.URL = u.repoURL() + "/releases/latest"
	}
	return status
}

// fetchRelease 经 releases/latest 跳转与 releases.atom 读取最新正式发行版本，总时限 releaseCheckTimeout，不调用 api.github.com
func (u *selfUpdater) fetchRelease(ctx context.Context) (*githubRelease, time.Time, error) {
	timeout := u.timeout()
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	transport, err := u.newTransport()
	if err != nil {
		return nil, u.currentTime().Add(releaseRetryInterval).UTC(), fmt.Errorf("读取最新发行版本: %w", err)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	noRedirect := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	tag, htmlURL, err := u.fetchLatestTag(fetchCtx, noRedirect)
	var notes string
	var publishedAt time.Time
	if err == nil {
		notes, publishedAt, err = u.fetchReleaseNotes(fetchCtx, client, tag)
	}
	if err != nil {
		now := u.currentTime()
		retryAt := now.Add(releaseRetryInterval).UTC()
		if errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("GitHub 在 %d 秒内没有响应", max(int(timeout/time.Second), 1))
			return nil, retryAt, fmt.Errorf("读取最新发行版本: %w", err)
		}
		var httpErr *updateHTTPError
		if errors.As(err, &httpErr) && httpErr.rateLimited && !httpErr.retryAt.IsZero() && httpErr.retryAt.After(now) {
			retryAt = httpErr.retryAt
		}
		return nil, retryAt, fmt.Errorf("读取最新发行版本: %w", err)
	}
	return &githubRelease{TagName: tag, Body: notes, HTMLURL: htmlURL, PublishedAt: publishedAt}, time.Time{}, nil
}

// fetchLatestTag 请求 releases/latest 跳转并从 Location 提取最新正式版版本号与页面地址
func (u *selfUpdater) fetchLatestTag(ctx context.Context, client *http.Client) (string, string, error) {
	address := u.repoURL() + "/releases/latest"
	response, err := u.doRequest(ctx, client, http.MethodHead, address, "text/html")
	if err != nil {
		return "", "", err
	}
	if response.StatusCode == http.StatusMethodNotAllowed {
		response.Body.Close()
		response, err = u.doRequest(ctx, client, http.MethodGet, address, "text/html")
		if err != nil {
			return "", "", err
		}
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		location := strings.TrimSpace(response.Header.Get("Location"))
		resolved, parseErr := response.Request.URL.Parse(location)
		if location == "" || parseErr != nil {
			return "", "", errors.New("最新发行版本跳转缺少版本号")
		}
		tag := tagFromReleasePath(resolved.Path)
		if tag == "" {
			return "", "", errors.New("最新发行版本跳转缺少版本号")
		}
		return tag, resolved.String(), nil
	}
	return "", "", readUpdateHTTPError(response, u.currentTime())
}

// fetchReleaseNotes 从 releases.atom 中精确匹配 tag 条目，返回 GitHub 渲染后的 HTML 说明与发布时间
func (u *selfUpdater) fetchReleaseNotes(ctx context.Context, client *http.Client, tag string) (string, time.Time, error) {
	response, err := u.doRequest(ctx, client, http.MethodGet, u.repoURL()+"/releases.atom", "application/atom+xml, application/xml;q=0.9")
	if err != nil {
		return "", time.Time{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", time.Time{}, readUpdateHTTPError(response, u.currentTime())
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	return parseReleaseAtom(body, tag)
}

// download 经 releases/download 直链下载名为 name 的发行包
func (u *selfUpdater) download(ctx context.Context, release *githubRelease, name string) ([]byte, error) {
	transport, err := u.newTransport()
	if err != nil {
		return nil, fmt.Errorf("下载 %s: %w", name, err)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	assetURL := fmt.Sprintf("%s/releases/download/%s/%s", u.repoURL(), url.PathEscape(release.TagName), url.PathEscape(name))
	response, err := u.doRequest(ctx, client, http.MethodGet, assetURL, "application/octet-stream")
	if err != nil {
		return nil, fmt.Errorf("下载 %s: %w", name, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载 %s: %w", name, readUpdateHTTPError(response, u.currentTime()))
	}
	u.mu.Lock()
	u.progress = admin.UpdateProgress{Stage: "download", Total: max(response.ContentLength, 0)}
	u.mu.Unlock()
	var archive bytes.Buffer
	archive.Grow(int(max(response.ContentLength, 0)))
	if _, err := io.Copy(&archive, io.TeeReader(response.Body, downloadCounter{u})); err != nil {
		return nil, fmt.Errorf("下载 %s: %w", name, err)
	}
	return archive.Bytes(), nil
}

// setStage 记录在线更新进入的阶段
func (u *selfUpdater) setStage(stage string) {
	u.mu.Lock()
	u.progress.Stage = stage
	u.mu.Unlock()
}

// downloadCounter 把流经的字节数计入在线更新的已下载字节数
type downloadCounter struct{ updater *selfUpdater }

// Write 累加 p 的字节数
func (c downloadCounter) Write(p []byte) (int, error) {
	c.updater.mu.Lock()
	c.updater.progress.Downloaded += int64(len(p))
	c.updater.mu.Unlock()
	return len(p), nil
}

// removeReplacedExecutables 删除在线更新替换后留在可执行文件旁的旧版本：先解析符号链接定位真实可执行文件，再清理 Wails 更新器改名的 <文件名>.old.<时间> 与隐藏的 .<文件名>.old
func removeReplacedExecutables(executable string) error {
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	directory, name := filepath.Split(executable)
	if directory == "" {
		directory = "."
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	prefix := name + ".old."
	hidden := "." + name + ".old"
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		entryName := entry.Name()
		if entryName != hidden && !strings.HasPrefix(entryName, prefix) {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entryName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeLegacyWebviewData 删除 v0.1.3 至 v0.1.9 的 Windows 桌面版写在数据目录 directory 里的 WebView2 数据目录 webview
func removeLegacyWebviewData(directory string) error {
	return os.RemoveAll(filepath.Join(directory, "webview"))
}

// newTransport 创建走下载代理的 HTTP Transport：SOCKS4 与 SOCKS4a 代理经 go-socks4 拨号，其他代理交给 http.Transport
func (u *selfUpdater) newTransport() (*http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if proxy := u.proxy(); proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("解析代理: %w", err)
		}
		switch proxyURL.Scheme {
		case "socks4", "socks4a":
			dialer, err := xproxy.FromURL(proxyURL, xproxy.Direct)
			if err != nil {
				return nil, fmt.Errorf("解析代理: %w", err)
			}
			transport.DialContext = func(_ context.Context, network, target string) (net.Conn, error) {
				return dialer.Dial(network, target)
			}
		default:
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	}
	return transport, nil
}

func (u *selfUpdater) doRequest(ctx context.Context, client *http.Client, method, address, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("User-Agent", "Gemini-Web2API")
	return client.Do(request)
}

// readUpdateHTTPError 把非预期 HTTP 响应转为结构化错误：识别限流与恢复时刻，不把原始 HTML 或 JSON 暴露到错误文本
func readUpdateHTTPError(response *http.Response, now time.Time) *updateHTTPError {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	rateLimited := response.StatusCode == http.StatusTooManyRequests ||
		(response.StatusCode == http.StatusForbidden && (strings.TrimSpace(response.Header.Get("X-RateLimit-Remaining")) == "0" ||
			strings.TrimSpace(response.Header.Get("Retry-After")) != "" ||
			strings.Contains(strings.ToLower(string(body)), "rate limit")))
	return &updateHTTPError{
		status:      response.StatusCode,
		rateLimited: rateLimited,
		retryAt:     parseRetryAt(response.Header, now),
	}
}

// parseRetryAt 优先从 Retry-After、其次从 X-RateLimit-Reset 解析未来恢复时刻（UTC）
func parseRetryAt(header http.Header, now time.Time) time.Time {
	if value := strings.TrimSpace(header.Get("Retry-After")); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
			return now.Add(time.Duration(seconds) * time.Second).UTC()
		}
		if parsed, err := http.ParseTime(value); err == nil && parsed.After(now) {
			return parsed.UTC()
		}
	}
	if value := strings.TrimSpace(header.Get("X-RateLimit-Reset")); value != "" {
		if unix, err := strconv.ParseInt(value, 10, 64); err == nil && unix > 0 {
			if parsed := time.Unix(unix, 0).UTC(); parsed.After(now) {
				return parsed
			}
		}
	}
	return time.Time{}
}

// tagFromReleasePath 从 /.../releases/tag/<tag> 路径中取出 tag
func tagFromReleasePath(rawPath string) string {
	const marker = "/releases/tag/"
	index := strings.Index(rawPath, marker)
	if index < 0 {
		return ""
	}
	rest := strings.Trim(rawPath[index+len(marker):], "/")
	if rest == "" || strings.Contains(rest, "/") {
		return ""
	}
	tag, err := url.PathUnescape(rest)
	if err != nil {
		return rest
	}
	return strings.TrimSpace(tag)
}

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID      string     `xml:"id"`
	Updated string     `xml:"updated"`
	Links   []atomLink `xml:"link"`
	Content string     `xml:"content"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
}

// parseReleaseAtom 在 releases.atom 中精确匹配 tag 对应的条目，原样返回 GitHub 渲染后的 HTML 说明与发布时间
func parseReleaseAtom(data []byte, tag string) (string, time.Time, error) {
	var feed atomFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return "", time.Time{}, err
	}
	for _, entry := range feed.Entries {
		if !atomEntryMatchesTag(entry, tag) {
			continue
		}
		var publishedAt time.Time
		if ts := strings.TrimSpace(entry.Updated); ts != "" {
			if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
				publishedAt = parsed.UTC()
			}
		}
		return strings.TrimSpace(entry.Content), publishedAt, nil
	}
	return "", time.Time{}, nil
}

func atomEntryMatchesTag(entry atomEntry, tag string) bool {
	for _, link := range entry.Links {
		if parsed, err := url.Parse(strings.TrimSpace(link.Href)); err == nil && tagFromReleasePath(parsed.Path) == tag {
			return true
		}
	}
	return strings.HasSuffix(strings.TrimSpace(entry.ID), "/"+tag)
}

// openArchiveExecutable 从 zip 或 tar.gz 发行包中打开目标可执行文件条目并返回其读取器与未压缩大小
func openArchiveExecutable(archive []byte, name, binary string) (io.ReadCloser, int64, error) {
	if strings.HasSuffix(name, ".zip") {
		reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, 0, fmt.Errorf("读取发行包: %w", err)
		}
		for _, file := range reader.File {
			if path.Base(file.Name) != binary {
				continue
			}
			opened, err := file.Open()
			if err != nil {
				return nil, 0, fmt.Errorf("读取发行包: %w", err)
			}
			return opened, int64(file.UncompressedSize64), nil
		}
		return nil, 0, fmt.Errorf("发行包中没有 %s", binary)
	}
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, 0, fmt.Errorf("读取发行包: %w", err)
	}
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			_ = compressed.Close()
			return nil, 0, fmt.Errorf("发行包中没有 %s", binary)
		}
		if err != nil {
			_ = compressed.Close()
			return nil, 0, fmt.Errorf("读取发行包: %w", err)
		}
		if header.Typeflag == tar.TypeReg && path.Base(header.Name) == binary {
			return struct {
				io.Reader
				io.Closer
			}{reader, compressed}, header.Size, nil
		}
	}
}
