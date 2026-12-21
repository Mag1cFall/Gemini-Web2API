//go:build darwin

package chromeauth

import (
	"crypto/pbkdf2"
	"crypto/sha1"
	"fmt"
	"os/exec"
	"strings"
)

// Supported 表示本平台能从本机 Chrome 导入账号
const Supported = true

const (
	macOSKeychainService = "Chrome Safe Storage"
	macOSKeychainAccount = "Chrome"
	macOSOSCryptSalt     = "saltysalt"
	macOSOSCryptIter     = 1003
	macOSOSCryptKeyLen   = 16
)

// retrieveTokenKey 从 macOS 钥匙串读取 Chrome Safe Storage 并派生 OSCrypt v10 AES-128 密钥
func retrieveTokenKey(string) ([]byte, error) {
	output, err := exec.Command("/usr/bin/security", "find-generic-password", "-w", "-s", macOSKeychainService, "-a", macOSKeychainAccount).Output()
	if err != nil {
		return nil, fmt.Errorf("读取 macOS 钥匙串 %q 失败: %w", macOSKeychainService, err)
	}
	password := strings.TrimSpace(string(output))
	if password == "" {
		return nil, fmt.Errorf("macOS 钥匙串 %q 密码为空", macOSKeychainService)
	}
	return deriveMacOSKey(password)
}

func deriveMacOSKey(password string) ([]byte, error) {
	key, err := pbkdf2.Key(sha1.New, password, []byte(macOSOSCryptSalt), macOSOSCryptIter, macOSOSCryptKeyLen)
	if err != nil {
		return nil, fmt.Errorf("派生 Chrome Safe Storage 密钥: %w", err)
	}
	return key, nil
}
