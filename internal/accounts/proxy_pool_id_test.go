package accounts

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
)

// TestSetProxyResolvesPoolProxyPassword 验证选中代理池中带密码的代理后，账号文件保存的是真实密码地址而非脱敏的 xxxxx
func TestSetProxyResolvesPoolProxyPassword(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "acc", "storage-state.json")
	state := auth.StorageState{
		Cookies: []auth.StateCookie{
			{Name: "SAPISID", Value: "s", Domain: ".google.com", Path: "/", Secure: true},
			{Name: "__Secure-1PSID", Value: "p", Domain: ".google.com", Path: "/", Secure: true},
		},
		Metadata: auth.Metadata{ID: "acc", Disabled: true},
	}
	f, err := auth.New(statePath, state)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Write(); err != nil {
		t.Fatal(err)
	}
	loaded, err := auth.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}

	rawProxy := "http://alice:real-secret@127.0.0.1:18081"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := balancer.NewAccountPool(time.Minute, time.Hour)
	mgr := New(ctx, pool, Settings{
		InitTimeout:   time.Second,
		RetryInterval: time.Minute,
		Proxy:         rawProxy,
		AuthDir:       dir,
	})
	mgr.Start([]auth.LoadedAccount{loaded.Account()})

	statuses := mgr.ProxyStatus()
	if len(statuses) != 1 {
		t.Fatalf("statuses = %+v", statuses)
	}
	// 前端下拉传唯一标识 statuses[0].ID，由服务端解析为真实地址并写入账号文件
	selected := statuses[0].ID
	if selected == "" || selected == statuses[0].URL {
		t.Fatalf("expected opaque pool proxy ID, got %+v", statuses[0])
	}
	if err := mgr.SetProxy("acc", selected); err != nil {
		t.Fatalf("SetProxy err = %v", err)
	}
	reloaded, err := auth.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Metadata().Proxy; got != rawProxy {
		t.Fatalf("saved proxy = %q, want real proxy %q", got, rawProxy)
	}
}
