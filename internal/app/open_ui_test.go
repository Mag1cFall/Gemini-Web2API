package app

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadConfigOpenUIEnvAndFlags 验证 OPEN_UI（进程环境与 .env）控制无参启动是否打开管理页，显式 --open-ui 优先，未设置或无效时回退为无参打开
func TestLoadConfigOpenUIEnvAndFlags(t *testing.T) {
	t.Run("process env false disables default open", func(t *testing.T) {
		t.Setenv("OPEN_UI", "false")
		_, openUI, err := LoadConfig(nil)
		if err != nil {
			t.Fatal(err)
		}
		if openUI {
			t.Fatal("OPEN_UI=false 且无启动参数时仍打开管理页")
		}
	})

	t.Run("unset keeps default open without args and closed with args", func(t *testing.T) {
		if prev, ok := os.LookupEnv("OPEN_UI"); ok {
			_ = os.Unsetenv("OPEN_UI")
			t.Cleanup(func() { _ = os.Setenv("OPEN_UI", prev) })
		}
		_, openUI, err := LoadConfig(nil)
		if err != nil || !openUI {
			t.Fatalf("无参未设 OPEN_UI: openUI=%v err=%v", openUI, err)
		}
		_, openUI, err = LoadConfig([]string{"--listen", "127.0.0.1:18391"})
		if err != nil || openUI {
			t.Fatalf("带参数未设 OPEN_UI: openUI=%v err=%v", openUI, err)
		}
	})

	t.Run("process env true enables open even with args", func(t *testing.T) {
		t.Setenv("OPEN_UI", "true")
		_, openUI, err := LoadConfig([]string{"--listen", "127.0.0.1:18391"})
		if err != nil || !openUI {
			t.Fatalf("OPEN_UI=true 且带其他参数: openUI=%v err=%v", openUI, err)
		}
	})

	t.Run("explicit --open-ui flag overrides OPEN_UI", func(t *testing.T) {
		t.Setenv("OPEN_UI", "false")
		_, openUI, err := LoadConfig([]string{"--open-ui"})
		if err != nil || !openUI {
			t.Fatalf("OPEN_UI=false + --open-ui: openUI=%v err=%v", openUI, err)
		}
		_, openUI, err = LoadConfig([]string{"--open-ui=true"})
		if err != nil || !openUI {
			t.Fatalf("OPEN_UI=false + --open-ui=true: openUI=%v err=%v", openUI, err)
		}

		t.Setenv("OPEN_UI", "true")
		_, openUI, err = LoadConfig([]string{"--open-ui=false"})
		if err != nil || openUI {
			t.Fatalf("OPEN_UI=true + --open-ui=false: openUI=%v err=%v", openUI, err)
		}
	})

	t.Run("dotenv OPEN_UI=false disables default open and process env overrides dotenv", func(t *testing.T) {
		if prev, ok := os.LookupEnv("OPEN_UI"); ok {
			_ = os.Unsetenv("OPEN_UI")
			t.Cleanup(func() { _ = os.Setenv("OPEN_UI", prev) })
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("OPEN_UI=false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		savedKeys := dotenvKeys
		dotenvKeys = nil
		t.Cleanup(func() {
			unloadDotenv()
			dotenvKeys = savedKeys
		})

		loadDotenv()
		_, openUI, err := LoadConfig(nil)
		if err != nil || openUI {
			t.Fatalf(".env OPEN_UI=false 无参启动: openUI=%v err=%v", openUI, err)
		}

		unloadDotenv()
		dotenvKeys = nil
		t.Setenv("OPEN_UI", "true")
		loadDotenv()
		_, openUI, err = LoadConfig([]string{"--listen", "127.0.0.1:18391"})
		if err != nil || !openUI {
			t.Fatalf("进程环境 OPEN_UI=true 覆盖 .env false: openUI=%v err=%v", openUI, err)
		}
	})

	t.Run("invalid OPEN_UI falls back to default and records invalid", func(t *testing.T) {
		t.Setenv("OPEN_UI", "maybe")
		cfg, openUI, err := LoadConfig(nil)
		if err != nil || !openUI {
			t.Fatalf("无效 OPEN_UI 应回退默认无参打开: openUI=%v err=%v", openUI, err)
		}
		found := false
		for _, item := range cfg.Invalid {
			if item.Key == "OPEN_UI" {
				found = true
			}
		}
		if !found {
			t.Fatalf("无效 OPEN_UI 未记入 cfg.Invalid: %+v", cfg.Invalid)
		}
	})
}
