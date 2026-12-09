package gemini

import (
	"net/url"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

// TestCookieSaveDoesNotBlockRead 验证 Cookie 落盘不阻塞内存读取与后续更新，保存回调按序串行执行，最终落盘快照与内存一致
func TestCookieSaveDoesNotBlockRead(t *testing.T) {
	saveEntered := make(chan struct{})
	releaseSave := make(chan struct{})
	var firstCall atomic.Bool
	var inSave atomic.Bool
	var saveCalls int
	// lastSaved 不额外加锁，配合 -race 同时验证保存回调（含导入路径写 item.state.Cookies）不会被并发调用
	var lastSaved []Cookie

	c := &Client{
		cookies: map[string]Cookie{
			cookieKey(Cookie{Name: "__Secure-1PSID", Domain: ".google.com", Path: "/"}): {
				Name: "__Secure-1PSID", Value: "sid", Domain: ".google.com", Path: "/", Secure: true, HTTPOnly: true,
			},
		},
		save: func(cookies []Cookie) error {
			if !inSave.CompareAndSwap(false, true) {
				t.Error("save 回调被并发调用")
			}
			defer inSave.Store(false)
			if firstCall.CompareAndSwap(false, true) {
				close(saveEntered)
				<-releaseSave
			}
			saveCalls++
			lastSaved = append([]Cookie(nil), cookies...)
			return nil
		},
	}

	u, _ := url.Parse("https://gemini.google.com/")
	respOne := &http.Response{
		Header: http.Header{
			"Set-Cookie": []string{"__Secure-1PSIDTS=one; Path=/; Domain=.google.com; Secure; HttpOnly"},
		},
	}
	respTwo := &http.Response{
		Header: http.Header{
			"Set-Cookie": []string{"__Secure-1PSIDTS=two; Path=/; Domain=.google.com; Secure; HttpOnly"},
		},
	}
	cookieVal := func(cookies []Cookie, name string) string {
		for _, cookie := range cookies {
			if cookie.Name == name {
				return cookie.Value
			}
		}
		return ""
	}

	doneOne := make(chan error, 1)
	go func() { doneOne <- c.absorbResponseCookies(u, respOne) }()
	<-saveEntered

	// save 阻塞期间直接读取内存快照：若读取等待保存锁则此处无法返回
	if got := cookieVal(c.cookieSnapshot(), "__Secure-1PSIDTS"); got != "one" {
		close(releaseSave)
		t.Fatalf("保存阻塞期间读到 __Secure-1PSIDTS = %q，期望 one", got)
	}

	// save 阻塞期间并发写入新 Cookie，内存更新与读取均不等磁盘写入
	doneTwo := make(chan error, 1)
	go func() { doneTwo <- c.absorbResponseCookies(u, respTwo) }()
	for cookieVal(c.cookieSnapshot(), "__Secure-1PSIDTS") != "two" {
		runtime.Gosched()
	}

	close(releaseSave)
	if err := <-doneOne; err != nil {
		t.Fatalf("第一次 absorbResponseCookies: %v", err)
	}
	if err := <-doneTwo; err != nil {
		t.Fatalf("第二次 absorbResponseCookies: %v", err)
	}

	mem := c.cookieSnapshot()
	if saveCalls != 2 {
		t.Fatalf("save 调用次数 = %d，期望 2", saveCalls)
	}
	if !slices.Equal(lastSaved, mem) {
		t.Fatalf("最后保存的快照 = %+v，与内存 %+v 不一致", lastSaved, mem)
	}
	if got := cookieVal(lastSaved, "__Secure-1PSIDTS"); got != "two" {
		t.Fatalf("最后保存的 __Secure-1PSIDTS = %q，期望 two", got)
	}
}
