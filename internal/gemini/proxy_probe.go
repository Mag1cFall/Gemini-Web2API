package gemini

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// exitIPServices 是手动单条测活查询代理出口 IP 的服务列表，并发查询取首个有效 IP
var exitIPServices = []string{
	"https://api.ipify.org",
	"https://checkip.amazonaws.com",
	"https://ifconfig.me/ip",
}

// exitIPTimeout 是单条测活查询出口 IP 的最长时间
const exitIPTimeout = 5 * time.Second

// ProbeProxyWithIP 经代理探测官网首页并返回耗时与出口 IP；首页可达但出口 IP 查询失败时出口 IP 返回空字符串
func ProbeProxyWithIP(ctx context.Context, proxyURL string) (time.Duration, string, error) {
	latency, err := ProbeProxy(ctx, proxyURL)
	if err != nil {
		return 0, "", err
	}
	return latency, fetchExitIP(ctx, proxyURL), nil
}

// fetchExitIP 经代理并发请求出口 IP 服务，取首个返回有效 IP 地址的结果后取消其余请求
func fetchExitIP(ctx context.Context, proxyURL string) string {
	client, err := NewHTTPClient(exitIPTimeout, proxyURL, 0)
	if err != nil {
		return ""
	}
	defer client.CloseIdleConnections()
	ipCtx, cancel := context.WithTimeout(ctx, exitIPTimeout)
	defer cancel()

	results := make(chan string, len(exitIPServices))
	var wg sync.WaitGroup
	for _, endpoint := range exitIPServices {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ipCtx, http.MethodGet, target, nil)
			if err != nil {
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128))
			resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK {
				return
			}
			candidate := strings.TrimSpace(string(body))
			if net.ParseIP(candidate) != nil {
				results <- candidate
			}
		}(endpoint)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	var ip string
	select {
	case ip = <-results:
		cancel()
		<-done
	case <-done:
		select {
		case ip = <-results:
		default:
		}
	}
	return ip
}
