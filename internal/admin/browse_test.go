package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestPickPathHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("非桌面版返回404", func(t *testing.T) {
		router := gin.New()
		h := &handler{}
		router.POST("/api/paths/pick", h.pickPath)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/paths/pick", nil)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("期望 404，实际 %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("桌面版调用PickPath并回退到最近的已存在目录", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "does-not-exist", "nested")
		var gotStart string
		router := gin.New()
		h := &handler{Deps: Deps{PickPath: func(start string) (string, error) {
			gotStart = start
			return dir, nil
		}}}
		router.POST("/api/paths/pick", h.pickPath)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/paths/pick?path="+missing, nil)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		if gotStart != dir {
			t.Fatalf("期望起始目录回退到 %q，实际 %q", dir, gotStart)
		}
		var body struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Path != dir {
			t.Fatalf("期望返回路径 %q，实际 %q", dir, body.Path)
		}
	})
}
