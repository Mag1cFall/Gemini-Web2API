//go:build (!windows || !amd64) && !darwin

package chromeauth

import "fmt"

// Supported 表示本平台能从本机 Chrome 导入账号
const Supported = false

func retrieveTokenKey(string) ([]byte, error) {
	return nil, fmt.Errorf("自动读取 Chrome 主密钥仅支持 Windows amd64 和 macOS")
}
