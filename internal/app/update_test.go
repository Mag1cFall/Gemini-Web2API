package app

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFetchReleaseRedirectAndAtom(t *testing.T) {
	var seen []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/releases/latest":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Location", server.URL+"/releases/tag/v0.2.3")
			w.WriteHeader(http.StatusFound)
		case "/releases.atom":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Repository/1/v0.2.3</id>
    <updated>2026-12-09T03:00:00Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/Mag1cFall/Gemini-Web2API/releases/tag/v0.2.3"/>
    <content type="html">&lt;p&gt;v0.2.3 更新说明&lt;/p&gt;</content>
  </entry>
</feed>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	updater := newSelfUpdater("v0.2.2", "", func() string { return "" }, func() {})
	updater.releaseURL = server.URL

	status, err := updater.UpdateStatus(context.Background(), true)
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if !status.Available || status.Latest != "v0.2.3" {
		t.Fatalf("status = %+v, want Available=true Latest=v0.2.3", status)
	}
	if status.Notes != "<p>v0.2.3 更新说明</p>" {
		t.Fatalf("Notes = %q", status.Notes)
	}
	if status.URL != server.URL+"/releases/tag/v0.2.3" {
		t.Fatalf("URL = %q", status.URL)
	}
	if status.PublishedAt.UTC().Format(time.RFC3339) != "2026-12-09T03:00:00Z" {
		t.Fatalf("PublishedAt = %v", status.PublishedAt)
	}
	wantSeen := []string{"HEAD /releases/latest", "GET /releases/latest", "GET /releases.atom"}
	if strings.Join(seen, ",") != strings.Join(wantSeen, ",") {
		t.Fatalf("requests = %v, want %v", seen, wantSeen)
	}
}

func TestFetchReleaseTotalTimeout(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	updater := newSelfUpdater("v0.2.2", "", func() string { return "" }, func() {})
	updater.releaseURL = server.URL
	updater.checkTimeout = 150 * time.Millisecond

	start := time.Now()
	status, err := updater.UpdateStatus(context.Background(), true)
	if err != nil {
		t.Fatalf("UpdateStatus returned err = %v", err)
	}
	if status.Error == "" || !strings.Contains(status.Error, "没有响应") {
		t.Fatalf("status.Error = %q, want timeout message", status.Error)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v, expected bounded timeout", elapsed)
	}
}

func TestRemoveReplacedExecutablesInBracketDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app [v0.2.2]")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	exe := filepath.Join(dir, "gemini-web2api.exe")
	old1 := filepath.Join(dir, "gemini-web2api.exe.old.20261209")
	old2 := filepath.Join(dir, ".gemini-web2api.exe.old")
	keep := filepath.Join(dir, "other.txt")
	for _, path := range []string{exe, old1, old2, keep} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", path, err)
		}
	}
	if err := removeReplacedExecutables(exe); err != nil {
		t.Fatalf("removeReplacedExecutables: %v", err)
	}
	for _, removed := range []string{old1, old2} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err = %v", removed, err)
		}
	}
	for _, kept := range []string{exe, keep} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain: %v", kept, err)
		}
	}
}

// TestRemoveLegacyWebviewData 验证启动清理删除早期桌面版写在数据目录里的 webview 目录，数据目录中的其余文件不动
func TestRemoveLegacyWebviewData(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	legacy := filepath.Join(data, "webview", "EBWebView", "Default")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	kept := []string{filepath.Join(data, "requests.db"), filepath.Join(data, "window.json"), filepath.Join(data, "webview.json")}
	for _, path := range append([]string{filepath.Join(legacy, "Cookies")}, kept...) {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := removeLegacyWebviewData(data); err != nil {
			t.Fatalf("removeLegacyWebviewData: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "webview")); !os.IsNotExist(err) {
		t.Errorf("legacy webview directory still exists: %v", err)
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s should remain: %v", path, err)
		}
	}
}

func TestOpenArchiveExecutableZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("gemini-web2api-v0.2.3-windows-amd64/gemini-web2api.exe")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, _ = f.Write([]byte("binary-payload"))
	_ = zw.Close()

	rc, size, err := openArchiveExecutable(buf.Bytes(), "pkg.zip", "gemini-web2api.exe")
	if err != nil {
		t.Fatalf("openArchiveExecutable: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if size != int64(len("binary-payload")) || string(data) != "binary-payload" {
		t.Fatalf("got (%d, %q)", size, string(data))
	}
}
