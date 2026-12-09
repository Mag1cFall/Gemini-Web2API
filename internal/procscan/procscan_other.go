//go:build !windows && !linux && !darwin

package procscan

import (
	"context"
	"errors"
)

// List 在未实现的平台上返回不支持错误
func List(context.Context) ([]Entry, error) {
	return nil, errors.New("当前平台不支持枚举进程")
}
