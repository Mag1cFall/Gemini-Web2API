package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/admin"
	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
)

type fakeLocalMCPAccount struct {
	mu         sync.Mutex
	registerFn func(endpoint, name string) (gemini.CustomApp, error)
	permErr    error
	deleteErr  map[string]error
	deleted    []string
	mounted    gemini.CustomApp
}

func (f *fakeLocalMCPAccount) Guest() bool { return false }
func (f *fakeLocalMCPAccount) CheckCustomMCPEligible(context.Context) (bool, error) {
	return true, nil
}
func (f *fakeLocalMCPAccount) ListCustomApps(context.Context) ([]gemini.CustomApp, error) {
	return nil, nil
}
func (f *fakeLocalMCPAccount) ProbeCustomMCP(context.Context, string) (bool, error) {
	return false, nil
}
func (f *fakeLocalMCPAccount) DiscoverCustomMCPTools(context.Context, string) (string, []gemini.CustomMCPTool, error) {
	return "GeminiLocal", []gemini.CustomMCPTool{{Name: "read_file"}}, nil
}
func (f *fakeLocalMCPAccount) RegisterCustomApp(_ context.Context, endpoint, name string) (gemini.CustomApp, error) {
	if f.registerFn != nil {
		return f.registerFn(endpoint, name)
	}
	return gemini.CustomApp{ID: "new-app", URL: endpoint, Name: name, State: 1}, nil
}
func (f *fakeLocalMCPAccount) RefreshCustomApps(context.Context) ([]gemini.CustomApp, error) {
	return nil, nil
}
func (f *fakeLocalMCPAccount) SetCustomMCPToolPermissions(context.Context, string, []string, int) ([]any, error) {
	f.mu.Lock()
	err := f.permErr
	f.mu.Unlock()
	return nil, err
}
func (f *fakeLocalMCPAccount) DeleteCustomApp(_ context.Context, appID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.deleteErr[appID]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, appID)
	return nil
}
func (f *fakeLocalMCPAccount) SetLocalMCPApp(app gemini.CustomApp) {
	f.mu.Lock()
	f.mounted = app
	f.mu.Unlock()
}
func (f *fakeLocalMCPAccount) ClearLocalMCPApp() {
	f.mu.Lock()
	f.mounted = gemini.CustomApp{}
	f.mu.Unlock()
}

func TestLocalMCPOwnedAppRetainsPendingOnPermissionAndDeleteFailure(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	ctrl := newLocalMCPControllerWith(context.Background(), balancer.NewAccountPool(time.Minute, time.Minute), stateFile, nil)
	srv := localmcp.New(localmcp.Config{Dir: t.TempDir(), Mode: localmcp.ModeReadOnly})
	defer srv.Close()

	acc := &fakeLocalMCPAccount{
		permErr:   errors.New("permission denied"),
		deleteErr: map[string]error{"old-app": errors.New("delete failed")},
	}
	ctrl.accountFn = func(id string) localMCPAccount {
		if id == "acc-1" {
			return acc
		}
		return nil
	}
	ctrl.mu.Lock()
	ctrl.cfg = config.Config{LocalMCPEnabled: true, LocalMCPMode: localmcp.ModeReadOnly}
	ctrl.srv = srv
	ctrl.tunnelURL = "https://example.com"
	ctrl.generation = 1
	ctrl.ownedApps["acc-1"] = localMCPOwnedApp{AppID: "old-app", Token: "tok-old", URL: "https://old.example/tok-old"}
	ctrl.saveStateLocked()
	ctrl.mu.Unlock()

	// 1. 新应用创建成功但权限设置失败：old-app 必须保留在 Pending 并落盘，不得挂载新应用
	ctrl.syncAccount(context.Background(), 1, "acc-1", true)
	ctrl.mu.Lock()
	owned := ctrl.ownedApps["acc-1"]
	ctrl.mu.Unlock()
	if owned.AppID != "new-app" || !slices.Equal(owned.Pending, []string{"old-app"}) {
		t.Fatalf("expected AppID=new-app Pending=[old-app], got %+v", owned)
	}
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var persisted localMCPPersistedState
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(persisted.Apps["acc-1"].Pending, []string{"old-app"}) {
		t.Fatalf("persisted Pending mismatch: %+v", persisted.Apps["acc-1"])
	}
	if st := ctrl.Status().Accounts; len(st) != 1 || st[0].PermissionsOK || !st[0].Registered {
		t.Fatalf("account status mismatch: %+v", st)
	}

	// 2. 重试权限成功但旧应用删除仍失败：old-app 继续留在 Pending
	acc.mu.Lock()
	acc.permErr = nil
	acc.registerFn = func(endpoint, name string) (gemini.CustomApp, error) {
		return gemini.CustomApp{ID: "new-app", URL: endpoint, Name: name, State: 1}, nil
	}
	acc.mu.Unlock()
	ctrl.syncAccount(context.Background(), 1, "acc-1", false)
	ctrl.mu.Lock()
	owned = ctrl.ownedApps["acc-1"]
	ctrl.mu.Unlock()
	if owned.AppID != "new-app" || !slices.Equal(owned.Pending, []string{"old-app"}) {
		t.Fatalf("old-app lost after delete failure: %+v", owned)
	}

	// 3. 账号退出且删除恢复成功：当前应用与待清理应用全部删除并清空记录
	acc.mu.Lock()
	delete(acc.deleteErr, "old-app")
	acc.mu.Unlock()
	ctrl.onAccountDetach("acc-1", acc)
	ctrl.mu.Lock()
	_, exists := ctrl.ownedApps["acc-1"]
	ctrl.mu.Unlock()
	if exists {
		t.Fatal("expected ownedApps[acc-1] cleared after deleting both apps")
	}
	acc.mu.Lock()
	deleted := slices.Clone(acc.deleted)
	acc.mu.Unlock()
	if !slices.Contains(deleted, "new-app") || !slices.Contains(deleted, "old-app") {
		t.Fatalf("expected both new-app and old-app deleted, got %v", deleted)
	}
}

func TestLocalMCPSyncAccountDetachedDuringRegistrationCleansUp(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	ctrl := newLocalMCPControllerWith(context.Background(), balancer.NewAccountPool(time.Minute, time.Minute), stateFile, nil)
	srv := localmcp.New(localmcp.Config{Dir: t.TempDir(), Mode: localmcp.ModeReadOnly})
	defer srv.Close()

	enteredRegister := make(chan struct{})
	releaseRegister := make(chan struct{})
	acc := &fakeLocalMCPAccount{
		registerFn: func(endpoint, name string) (gemini.CustomApp, error) {
			close(enteredRegister)
			<-releaseRegister
			return gemini.CustomApp{ID: "race-app", URL: endpoint, Name: name, State: 1}, nil
		},
	}
	ctrl.accountFn = func(id string) localMCPAccount {
		if id == "acc-race" {
			return acc
		}
		return nil
	}
	ctrl.mu.Lock()
	ctrl.cfg = config.Config{LocalMCPEnabled: true, LocalMCPMode: localmcp.ModeReadOnly}
	ctrl.srv = srv
	ctrl.tunnelURL = "https://example.com"
	ctrl.generation = 1
	ctrl.mu.Unlock()

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		ctrl.syncAccount(context.Background(), 1, "acc-race", true)
	}()

	<-enteredRegister
	detachDone := make(chan struct{})
	go func() {
		defer close(detachDone)
		ctrl.onAccountDetach("acc-race", acc)
	}()

	// 给 onAccountDetach 一点时间递增 detachedGen 并阻塞在 account 锁上
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ctrl.mu.Lock()
		dg := ctrl.detachedGen["acc-race"]
		ctrl.mu.Unlock()
		if dg > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseRegister)

	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("syncAccount did not finish after detach")
	}
	select {
	case <-detachDone:
	case <-time.After(2 * time.Second):
		t.Fatal("onAccountDetach did not finish after syncAccount released lock")
	}

	acc.mu.Lock()
	mounted := acc.mounted
	deleted := slices.Clone(acc.deleted)
	acc.mu.Unlock()
	if mounted.ID != "" {
		t.Fatalf("detached account should not keep mounted app, got %+v", mounted)
	}
	if !slices.Contains(deleted, "race-app") {
		t.Fatalf("expected race-app cleaned up after detach, deleted=%v", deleted)
	}
	if st := ctrl.Status().Accounts; len(st) != 0 {
		t.Fatalf("detached account reappeared in status: %+v", st)
	}
}

func TestLocalMCPSchemaChangeClearsReadyStateAndKeepsPendingOnFailure(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "local-mcp-apps.json")
	ctrl := newLocalMCPControllerWith(context.Background(), balancer.NewAccountPool(time.Minute, time.Minute), stateFile, nil)
	defer ctrl.Shutdown(context.Background())

	var mu sync.Mutex
	var regCalls int
	var failRegister bool
	releaseReg := make(chan struct{})
	acc := &fakeLocalMCPAccount{
		registerFn: func(endpoint, name string) (gemini.CustomApp, error) {
			mu.Lock()
			regCalls++
			n := regCalls
			fail := failRegister
			mu.Unlock()
			<-releaseReg
			if fail {
				return gemini.CustomApp{}, errors.New("register failed")
			}
			return gemini.CustomApp{ID: "app-" + string(rune('0'+n)), URL: endpoint, Name: name, State: 1}, nil
		},
	}
	ctrl.accountFn = func(id string) localMCPAccount {
		if id == "acc-1" {
			return acc
		}
		return nil
	}
	// 使用自定义公网地址，让 Apply 直接走 syncAllAccounts
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddr := ln.Addr().String()
	_ = ln.Close()

	cfg := config.Config{
		LocalMCPEnabled:    true,
		LocalMCPDir:        dir,
		LocalMCPMode:       localmcp.ModeReadOnly,
		LocalMCPPublicURL:  "https://mcp.example.com",
		LocalMCPListenAddr: listenAddr,
	}
	ctrl.mu.Lock()
	ctrl.cfg = cfg
	ctrl.srv = localmcp.New(localmcp.Config{Dir: dir, Mode: localmcp.ModeReadOnly})
	ctrl.tunnelMode = "custom"
	ctrl.tunnelURL = "https://mcp.example.com"
	ctrl.listenTarget = listenAddr
	ctrl.boundAddr = listenAddr
	ctrl.listener, err = net.Listen("tcp", listenAddr)
	if err != nil {
		ctrl.mu.Unlock()
		t.Fatal(err)
	}
	ctrl.ownedApps["acc-1"] = localMCPOwnedApp{AppID: "old-app", Token: "tok-old", URL: "https://mcp.example.com/old"}
	ctrl.accounts["acc-1"] = admin.LocalMCPAccountStatus{AccountID: "acc-1", Eligible: true, Registered: true, PermissionsOK: true, AppID: "old-app"}
	ctrl.mu.Unlock()
	acc.SetLocalMCPApp(gemini.CustomApp{ID: "old-app", Name: "GeminiLocal"})

	// 1. readonly -> confirm 触发重新登记：同步完成前状态不得误报 registered/permissions_ok，且挂载的应用必须立即清除
	cfgConfirm := cfg
	cfgConfirm.LocalMCPMode = localmcp.ModeConfirm
	mu.Lock()
	failRegister = true
	mu.Unlock()
	ctrl.Apply(cfgConfirm)

	st := ctrl.Status().Accounts
	if len(st) != 1 || st[0].Registered || st[0].PermissionsOK || st[0].AppID != "" {
		t.Fatalf("schema change must clear ready state immediately before re-register completes, got %+v", st)
	}
	acc.mu.Lock()
	mountedID := acc.mounted.ID
	acc.mu.Unlock()
	if mountedID != "" {
		t.Fatalf("schema change must unmount stale app immediately, got %q", mountedID)
	}

	// 同步执行一次 forceRegister=true 的 syncAccount 并让 RegisterCustomApp 失败：old-app 必须移入 Pending 且不留在 AppID，避免下次 syncAccount(false) 误复用旧工具列表
	ctrl.mu.Lock()
	gen1 := ctrl.generation
	ctrl.mu.Unlock()
	close(releaseReg)
	ctrl.syncAccount(context.Background(), gen1, "acc-1", true)
	ctrl.mu.Lock()
	owned := ctrl.ownedApps["acc-1"]
	ctrl.mu.Unlock()
	if owned.AppID != "" || !slices.Equal(owned.Pending, []string{"old-app"}) {
		t.Fatalf("failed schema-change register must move old-app to Pending and clear AppID, got %+v", owned)
	}
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var persisted localMCPPersistedState
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Apps["acc-1"].AppID != "" || !slices.Equal(persisted.Apps["acc-1"].Pending, []string{"old-app"}) {
		t.Fatalf("persisted state after failed schema-change register mismatch: %+v", persisted.Apps["acc-1"])
	}

	// 2. confirm -> auto 不改变工具列表：不应触发重新登记，也不得清除已就绪状态
	mu.Lock()
	regCalls = 0
	mu.Unlock()
	ctrl.mu.Lock()
	ctrl.cfg = cfgConfirm
	ctrl.ownedApps["acc-1"] = localMCPOwnedApp{AppID: "app-ok", Token: "tok-ok", URL: "https://mcp.example.com/" + ctrl.srv.Secret() + "/tok-ok"}
	ctrl.accounts["acc-1"] = admin.LocalMCPAccountStatus{AccountID: "acc-1", Eligible: true, Registered: true, PermissionsOK: true, AppID: "app-ok"}
	ctrl.mu.Unlock()
	acc.SetLocalMCPApp(gemini.CustomApp{ID: "app-ok", Name: "GeminiLocal"})

	cfgAuto := cfgConfirm
	cfgAuto.LocalMCPMode = localmcp.ModeAuto
	ctrl.Apply(cfgAuto)
	st = ctrl.Status().Accounts
	if len(st) != 1 || !st[0].Registered || !st[0].PermissionsOK || st[0].AppID != "app-ok" {
		t.Fatalf("confirm -> auto must keep ready state, got %+v", st)
	}
	mu.Lock()
	gotReg := regCalls
	mu.Unlock()
	if gotReg != 0 {
		t.Fatalf("confirm -> auto must not re-register, regCalls=%d", gotReg)
	}
}

func TestLocalMCPStaleGenerationDoesNotDeleteReusedApp(t *testing.T) {
	ctrl := newLocalMCPControllerWith(context.Background(), balancer.NewAccountPool(time.Minute, time.Minute), filepath.Join(t.TempDir(), "apps.json"), nil)
	srv := localmcp.New(localmcp.Config{Dir: t.TempDir(), Mode: localmcp.ModeConfirm})
	defer srv.Close()

	enteredPerm := make(chan struct{})
	releasePerm := make(chan struct{})
	acc := &permHookLocalMCPAccount{
		app: gemini.CustomApp{ID: "reused-app", Name: "GeminiLocal", State: 1},
		permFn: func(ctx context.Context) error {
			close(enteredPerm)
			<-releasePerm
			return errors.New("canceled")
		},
	}
	ctrl.accountFn = func(id string) localMCPAccount {
		if id == "acc-1" {
			return acc
		}
		return nil
	}
	urlStr := "https://example.com/" + srv.Secret() + "/tok-1"
	acc.app.URL = urlStr
	ctrl.mu.Lock()
	ctrl.cfg = config.Config{LocalMCPEnabled: true, LocalMCPMode: localmcp.ModeConfirm}
	ctrl.srv = srv
	ctrl.tunnelURL = "https://example.com"
	ctrl.generation = 1
	ctrl.ownedApps["acc-1"] = localMCPOwnedApp{AppID: "reused-app", Token: "tok-1", URL: urlStr}
	ctrl.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.syncAccount(context.Background(), 1, "acc-1", false)
	}()
	<-enteredPerm
	ctrl.mu.Lock()
	ctrl.generation = 2
	ctrl.mu.Unlock()
	close(releasePerm)
	<-done

	acc.mu.Lock()
	deleted := slices.Clone(acc.deleted)
	acc.mu.Unlock()
	if len(deleted) != 0 {
		t.Fatalf("stale generation must not delete reused app, deleted=%v", deleted)
	}
}

type permHookLocalMCPAccount struct {
	mu      sync.Mutex
	app     gemini.CustomApp
	permFn  func(ctx context.Context) error
	deleted []string
}

func (f *permHookLocalMCPAccount) Guest() bool { return false }
func (f *permHookLocalMCPAccount) CheckCustomMCPEligible(context.Context) (bool, error) {
	return true, nil
}
func (f *permHookLocalMCPAccount) ListCustomApps(context.Context) ([]gemini.CustomApp, error) {
	return []gemini.CustomApp{f.app}, nil
}
func (f *permHookLocalMCPAccount) ProbeCustomMCP(context.Context, string) (bool, error) {
	return false, nil
}
func (f *permHookLocalMCPAccount) DiscoverCustomMCPTools(context.Context, string) (string, []gemini.CustomMCPTool, error) {
	return "GeminiLocal", []gemini.CustomMCPTool{{Name: "read_file"}}, nil
}
func (f *permHookLocalMCPAccount) RegisterCustomApp(context.Context, string, string) (gemini.CustomApp, error) {
	return f.app, nil
}
func (f *permHookLocalMCPAccount) RefreshCustomApps(context.Context) ([]gemini.CustomApp, error) {
	return []gemini.CustomApp{f.app}, nil
}
func (f *permHookLocalMCPAccount) SetCustomMCPToolPermissions(ctx context.Context, _ string, _ []string, _ int) ([]any, error) {
	return nil, f.permFn(ctx)
}
func (f *permHookLocalMCPAccount) DeleteCustomApp(_ context.Context, appID string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, appID)
	f.mu.Unlock()
	return nil
}
func (f *permHookLocalMCPAccount) SetLocalMCPApp(gemini.CustomApp) {}
func (f *permHookLocalMCPAccount) ClearLocalMCPApp()               {}
