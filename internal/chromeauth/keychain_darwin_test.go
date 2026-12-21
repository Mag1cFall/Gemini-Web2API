//go:build darwin

package chromeauth

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha1"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeriveMacOSKey(t *testing.T) {
	got, err := deriveMacOSKey("test-password")
	if err != nil {
		t.Fatalf("deriveMacOSKey: %v", err)
	}
	want, err := pbkdf2.Key(sha1.New, "test-password", []byte("saltysalt"), 1003, 16)
	if err != nil {
		t.Fatalf("pbkdf2.Key: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

func TestDefaultChromeRootDarwin(t *testing.T) {
	root, err := DefaultChromeRoot()
	if err != nil {
		t.Fatalf("DefaultChromeRoot: %v", err)
	}
	suffix := filepath.Join("Library", "Application Support", "Google", "Chrome")
	if !strings.HasSuffix(root, suffix) {
		t.Fatalf("got %q, want suffix %q", root, suffix)
	}
}
