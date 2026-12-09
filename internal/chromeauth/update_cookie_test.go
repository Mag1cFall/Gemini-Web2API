package chromeauth

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/auth"
	"github.com/Mag1cFall/Gemini-Web2API/internal/gemini"
)

type stubValidationClient struct {
	email string
	err   error
}

func (s *stubValidationClient) Init(context.Context) error { return s.err }
func (s *stubValidationClient) FetchUsage(context.Context) (gemini.UsageInfo, error) {
	return gemini.UsageInfo{}, gemini.ErrUsageUnavailable
}
func (s *stubValidationClient) Email() string { return s.email }
func (s *stubValidationClient) Models() []gemini.Model {
	return []gemini.Model{{ID: "gemini-3.8-flash"}}
}
func (s *stubValidationClient) CloseIdleConnections() {}

func TestUpdateAccountCookiesIdentityAndMultiAuthUser(t *testing.T) {
	origFactory := newValidationClient
	t.Cleanup(func() { newValidationClient = origFactory })

	dir := t.TempDir()
	id := "alice-gmail-com"
	statePath := filepath.Join(dir, id, storageFileName)
	initial := auth.StorageState{
		Cookies: []auth.StateCookie{
			{Name: "SAPISID", Value: "old-sapisid", Domain: ".google.com", Path: "/", Secure: true},
			{Name: "__Secure-1PSID", Value: "old-psid", Domain: ".google.com", Path: "/", Secure: true},
		},
		Metadata: auth.Metadata{
			ID:       id,
			Email:    "alice@gmail.com",
			Proxy:    "http://127.0.0.1:7890",
			Disabled: true,
			AuthUser: 0,
		},
	}
	f, err := auth.New(statePath, initial)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Write(); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	// 场景 1：粘贴其他账号（bob@gmail.com）的 Cookie 必须被拒，且原文件保持不变
	newValidationClient = func(source gemini.AccountSource, _ string) (validationClient, error) {
		if source.AuthUser == 0 {
			return &stubValidationClient{email: "bob@gmail.com"}, nil
		}
		return &stubValidationClient{email: "bob@gmail.com"}, nil
	}
	_, _, err = UpdateAccountCookies(context.Background(), CookieImportOptions{
		Cookies:       "SAPISID=bob-s; __Secure-1PSID=bob-p",
		ID:            id,
		ExpectedEmail: "alice@gmail.com",
		Output:        dir,
	})
	if err == nil || !strings.Contains(err.Error(), "这份 Cookie 不属于 alice@gmail.com") {
		t.Fatalf("wrong-account cookie err = %v, want error containing '这份 Cookie 不属于 alice@gmail.com'", err)
	}
	afterWrongBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterWrongBytes) {
		t.Fatal("original storage-state.json was modified on wrong-account cookie")
	}

	// 场景 2：多账号 Cookie 中原账号（alice@gmail.com）在第 1 位（/u/1），更新成功并记下 AuthUser=1，同时保留原代理与停用状态
	newValidationClient = func(source gemini.AccountSource, _ string) (validationClient, error) {
		switch source.AuthUser {
		case 0:
			return &stubValidationClient{email: "bob@gmail.com"}, nil
		case 1:
			return &stubValidationClient{email: "alice@gmail.com"}, nil
		default:
			return &stubValidationClient{email: "bob@gmail.com"}, nil
		}
	}
	writtenPath, _, err := UpdateAccountCookies(context.Background(), CookieImportOptions{
		Cookies:       "SAPISID=multi-s; __Secure-1PSID=multi-p",
		ID:            id,
		ExpectedEmail: "alice@gmail.com",
		Output:        dir,
	})
	if err != nil {
		t.Fatalf("multi-account update err = %v", err)
	}
	if writtenPath != statePath {
		t.Fatalf("writtenPath = %q, want %q", writtenPath, statePath)
	}
	reloaded, err := auth.Load(statePath)
	if err != nil {
		t.Fatal(err)
	}
	meta := reloaded.Metadata()
	if meta.AuthUser != 1 || meta.Email != "alice@gmail.com" || meta.Proxy != "http://127.0.0.1:7890" || !meta.Disabled {
		t.Fatalf("reloaded metadata = %+v, want AuthUser=1 Email=alice@gmail.com Proxy=http://127.0.0.1:7890 Disabled=true", meta)
	}

	// 场景 3：非 slug 账号 ID（如 Alice_Work）与扁平单文件认证路径就地更新时，直接更新原文件并保留原 ID，不在 AuthDir 下新建第二个账号文件
	flatPath := filepath.Join(dir, "Alice_Work.json")
	flatInitial := auth.StorageState{
		Cookies: []auth.StateCookie{
			{Name: "SAPISID", Value: "old-flat-s", Domain: ".google.com", Path: "/", Secure: true},
			{Name: "__Secure-1PSID", Value: "old-flat-p", Domain: ".google.com", Path: "/", Secure: true},
		},
		Metadata: auth.Metadata{
			ID:       "Alice_Work",
			Email:    "alice@gmail.com",
			Proxy:    "http://127.0.0.1:9999",
			Disabled: true,
		},
	}
	flatFile, err := auth.New(flatPath, flatInitial)
	if err != nil {
		t.Fatal(err)
	}
	if err := flatFile.Write(); err != nil {
		t.Fatal(err)
	}
	writtenFlat, _, err := UpdateAccountCookies(context.Background(), CookieImportOptions{
		Cookies:       "SAPISID=new-flat-s; __Secure-1PSID=new-flat-p",
		ID:            "Alice_Work",
		ExpectedEmail: "alice@gmail.com",
		Output:        dir,
		TargetPath:    flatPath,
	})
	if err != nil {
		t.Fatalf("non-slug flat update err = %v", err)
	}
	if writtenFlat != flatPath {
		t.Fatalf("writtenFlat = %q, want original flat path %q", writtenFlat, flatPath)
	}
	flatReloaded, err := auth.Load(flatPath)
	if err != nil {
		t.Fatal(err)
	}
	if flatReloaded.Metadata().ID != "Alice_Work" || flatReloaded.Metadata().Proxy != "http://127.0.0.1:9999" {
		t.Fatalf("flat reloaded metadata = %+v", flatReloaded.Metadata())
	}
}
