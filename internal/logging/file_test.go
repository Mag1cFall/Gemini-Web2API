package logging

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSetFileCompressesRotatedLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gemini-web2api.log")
	if err := SetFile(path, true, 30); err != nil {
		t.Fatalf("SetFile: %v", err)
	}
	t.Cleanup(func() {
		_ = SetFile(path, false, 30)
	})
	std.mu.Lock()
	logger := std.file
	std.mu.Unlock()
	if logger == nil || !logger.Compress {
		t.Fatalf("lumberjack Compress = false, want true")
	}
	if _, err := logger.Write([]byte("line-before-rotate\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := logger.Rotate(); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	// lumberjack 先创建 .gz 再写入，写完后才删除未压缩的轮转文件，等未压缩文件消失后再读
	var gzPath string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(dir)
		gzPath = ""
		pending := false
		for _, entry := range entries {
			switch name := entry.Name(); {
			case strings.HasSuffix(name, ".gz"):
				gzPath = filepath.Join(dir, name)
			case name != filepath.Base(path) && strings.HasSuffix(name, ".log"):
				pending = true
			}
		}
		if gzPath != "" && !pending {
			break
		}
		gzPath = ""
		time.Sleep(25 * time.Millisecond)
	}
	if gzPath == "" {
		t.Fatalf("expected rotated .gz archive in %s", dir)
	}
	f, err := os.Open(gzPath)
	if err != nil {
		t.Fatalf("Open %s: %v", gzPath, err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !strings.Contains(string(data), "line-before-rotate") {
		t.Fatalf("unexpected rotated content: %q", string(data))
	}
}
