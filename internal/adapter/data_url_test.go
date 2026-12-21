package adapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// samplePNG 是 PNG 文件签名与 IHDR 块开头
var samplePNG = base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"))

// TestDataURLParameters 验证 base64 data URL 在 MIME 与 ;base64 之间带 charset 等参数时，图片、文件与 Markdown 内嵌图片都解析出不含参数的 MIME（RFC 2397）
func TestDataURLParameters(t *testing.T) {
	url := "data:image/png;charset=utf-8;base64," + samplePNG
	quoted, _ := json.Marshal(url)
	_, image, err := decodeImagePart(context.Background(), map[string]json.RawMessage{"image_url": quoted}, nil)
	if err != nil || image.MimeType != "image/png" || !strings.HasSuffix(image.FileName, ".png") {
		t.Errorf("image part = %+v, %v", image, err)
	}
	_, file, err := decodeFilePart(context.Background(), map[string]json.RawMessage{"file_data": quoted}, nil)
	if err != nil || file.MimeType != "image/png" || !strings.HasSuffix(file.FileName, ".png") {
		t.Errorf("file part = %+v, %v", file, err)
	}
	text, files, err := decodeMarkdownImages(context.Background(), "see ![cube]("+url+") here", nil)
	if err != nil || text != "see [Image] here" || len(files) != 1 || files[0].MimeType != "image/png" {
		t.Errorf("markdown = %q %+v, %v", text, files, err)
	}
	if mimeType, data, ok := splitDataURL(url); !ok || mimeType != "image/png" || data != samplePNG {
		t.Errorf("splitDataURL = %q %q %v", mimeType, data, ok)
	}
}

// TestDataURLWithoutMIME 验证没有声明 MIME 的图片与文件按内容取扩展名
func TestDataURLWithoutMIME(t *testing.T) {
	quoted, _ := json.Marshal("data:;base64," + samplePNG)
	_, image, err := decodeImagePart(context.Background(), map[string]json.RawMessage{"image_url": quoted}, nil)
	if err != nil || !strings.HasSuffix(image.FileName, ".png") {
		t.Errorf("image part = %+v, %v", image, err)
	}
	_, file, err := decodeFilePart(context.Background(), map[string]json.RawMessage{"file_data": quoted}, nil)
	if err != nil || !strings.HasSuffix(file.FileName, ".png") {
		t.Errorf("file part = %+v, %v", file, err)
	}
	source, _ := json.Marshal(map[string]string{"type": "base64", "data": samplePNG})
	_, image, err = decodeImagePart(context.Background(), map[string]json.RawMessage{"source": source}, nil)
	if err != nil || !strings.HasSuffix(image.FileName, ".png") {
		t.Errorf("source without media_type = %+v, %v", image, err)
	}
}

// TestGeneratedFileNameUnique 验证连续解码相同图片时自动生成的文件名互不重复
func TestGeneratedFileNameUnique(t *testing.T) {
	quoted, _ := json.Marshal("data:image/png;base64," + samplePNG)
	seen := make(map[string]bool)
	for range 16 {
		_, image, err := decodeImagePart(context.Background(), map[string]json.RawMessage{"image_url": quoted}, nil)
		if err != nil {
			t.Fatalf("decodeImagePart failed: %v", err)
		}
		if seen[image.FileName] {
			t.Fatalf("重复文件名: %s", image.FileName)
		}
		seen[image.FileName] = true
	}
}
