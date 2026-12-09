package requestdb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

func TestRecordBodyTruncatesOnUTF8Boundary(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "dir#1", "requests.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// 2 ASCII + 21845 个三字节中文字符 = 65537 字节，第 65536 字节落在最后一个中文字符中间
	raw := "ab" + strings.Repeat("中", 21845)
	if len(raw) != BodyLimit+1 {
		t.Fatalf("len(raw) = %d, want %d", len(raw), BodyLimit+1)
	}
	// 模拟 middleware.limitedBuffer 先按 65536 字节截断、再传原始总字节数
	prefixed := []byte(raw[:BodyLimit])
	info := logging.RequestInfo{
		ID:        "utf8-cut",
		State:     logging.StateCompleted,
		Method:    "POST",
		Path:      "/v1/chat/completions",
		Model:     "gemini-4-hydrogen",
		Status:    200,
		StartedAt: time.Now().UTC(),
	}
	store.Record(info, &Body{
		Request:      prefixed,
		RequestSize:  int64(len(raw)),
		Response:     []byte(raw),
		ResponseSize: int64(len(raw)),
	})

	got, err := store.RequestBody(context.Background(), info.ID)
	if err != nil {
		t.Fatalf("RequestBody: %v", err)
	}
	for name, text := range map[string]string{"request": got.Request, "response": got.Response} {
		if !utf8.ValidString(text) {
			t.Fatalf("%s is not valid UTF-8", name)
		}
		if strings.ContainsRune(text, utf8.RuneError) {
			t.Fatalf("%s contains U+FFFD", name)
		}
		if len(text) != BodyLimit-2 {
			t.Fatalf("len(%s) = %d, want %d", name, len(text), BodyLimit-2)
		}
	}
	if got.RequestSize != int64(len(raw)) || got.ResponseSize != int64(len(raw)) {
		t.Fatalf("sizes = (%d, %d), want (%d, %d)", got.RequestSize, got.ResponseSize, len(raw), len(raw))
	}
}
