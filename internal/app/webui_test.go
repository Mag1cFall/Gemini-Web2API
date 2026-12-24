package app

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/Gemini-Web2API/internal/balancer"
	"github.com/Mag1cFall/Gemini-Web2API/internal/requestdb"
)

// 经由真实 NoRoute 路径访问构建产物：资源内容正确也不能带着 Gin 预置的 404。
func TestWebUIAssetStatus(t *testing.T) {
	store, err := requestdb.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	router := NewRouter(Deps{Pool: &balancer.AccountPool{}, Store: store})
	get := func(method, path, encoding string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Accept-Encoding", encoding)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	for _, path := range []string{"/assets/not-present.js", "/api/not-present", "/v1/not-present"} {
		if got := get(http.MethodGet, path, "identity").Code; got != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, got)
		}
	}
	if got := get(http.MethodPost, "/assets/not-present.js", "identity").Code; got != http.StatusMethodNotAllowed {
		t.Errorf("POST asset: status = %d, want 405", got)
	}
	index := get(http.MethodGet, "/", "identity")
	if index.Code != http.StatusOK {
		t.Fatalf("index: status = %d", index.Code)
	}
	if index.Body.Len() == 0 {
		t.Skip("Go-only CI uses an empty index.html; run the frontend build to test embedded assets")
	}
	entry := regexp.MustCompile(`src="\.(/assets/[^"]+\.js)"`).FindStringSubmatch(index.Body.String())
	if entry == nil {
		t.Fatal("missing hashed entry script")
	}
	for _, encoding := range []string{"identity", "gzip"} {
		rec := get(http.MethodGet, entry[1], encoding)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
			t.Errorf("%s: status = %d, bytes = %d, type = %s", encoding, rec.Code, rec.Body.Len(), rec.Header().Get("Content-Type"))
		}
		if (rec.Header().Get("Content-Encoding") == "gzip") != (encoding == "gzip") {
			t.Errorf("%s: Content-Encoding = %q", encoding, rec.Header().Get("Content-Encoding"))
		}
	}
}
