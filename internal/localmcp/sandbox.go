package localmcp

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const maxSymlinkDepth = 40

// blockedExactNames 是工作区内禁止访问的精确路径段（小写）
var blockedExactNames = map[string]bool{
	".ssh":               true,
	"auth":               true,
	"storage-state.json": true,
	"id_rsa":             true,
	"id_ed25519":         true,
	"credentials.json":   true,
}

// isBlockedSegment 判断单个路径段是否命中敏感文件或目录屏蔽规则
func isBlockedSegment(seg string) bool {
	lower := strings.ToLower(strings.TrimSpace(seg))
	if lower == "" || lower == "." {
		return false
	}
	if blockedExactNames[lower] {
		return true
	}
	if strings.HasPrefix(lower, ".env") {
		return true
	}
	if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") {
		return true
	}
	return false
}

// sandbox 使用 os.Root 将全部文件操作约束在授权根目录句柄内，并叠加敏感路径规则
type sandbox struct {
	rootPath string
	root     *os.Root
}

// openSandbox 校验工作目录并打开受根目录约束的 os.Root 句柄
func openSandbox(dir string) (*sandbox, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("workspace directory is not set")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace directory: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("workspace directory inaccessible: %w", err)
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("invalid workspace directory: %s", dir)
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	return &sandbox{rootPath: real, root: root}, nil
}

func (sb *sandbox) Close() error {
	if sb == nil || sb.root == nil {
		return nil
	}
	return sb.root.Close()
}

// resolve 校验 rawPath 位于根目录内且不经过敏感路径段或越界符号链接，返回可供 os.Root 使用的相对 slash 路径
func (sb *sandbox) resolve(rawPath string) (string, error) {
	clean := strings.TrimSpace(rawPath)
	if clean == "" || clean == "." {
		return ".", nil
	}

	var candidate string
	if filepath.IsAbs(clean) {
		candidate = filepath.Clean(clean)
	} else {
		candidate = filepath.Join(sb.rootPath, clean)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("access denied: %w", err)
	}
	origRel, err := relWithinRoot(sb.rootPath, abs)
	if err != nil {
		return "", fmt.Errorf("access denied: path outside workspace (%s)", rawPath)
	}
	slash := path.Clean(filepath.ToSlash(origRel))
	if slash == "" {
		slash = "."
	}
	if err := checkBlockedSegments(slash); err != nil {
		return "", err
	}
	if err := sb.checkSymlinks(slash, 0); err != nil {
		return "", err
	}
	return slash, nil
}

// checkSymlinks 沿根目录句柄逐级检查符号链接目标是否越界或指向敏感路径，最终边界仍由 os.Root 的实际打开与写入系统调用保证
func (sb *sandbox) checkSymlinks(rel string, depth int) error {
	if depth > maxSymlinkDepth {
		return errors.New("access denied: too many levels of symbolic links")
	}
	if rel == "." || rel == "" {
		return nil
	}
	parts := strings.Split(rel, "/")
	current := "."
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if isBlockedSegment(part) {
			return fmt.Errorf("access denied: protected path (%s)", part)
		}
		next := part
		if current != "." {
			next = current + "/" + part
		}
		info, err := sb.root.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("access denied: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := sb.root.Readlink(next)
			if err != nil {
				return fmt.Errorf("access denied: %w", err)
			}
			if filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
				return fmt.Errorf("access denied: symlink escapes workspace (%s)", part)
			}
			joined := path.Clean(path.Join(path.Dir(next), filepath.ToSlash(target)))
			if joined == ".." || strings.HasPrefix(joined, "../") {
				return fmt.Errorf("access denied: symlink escapes workspace (%s)", part)
			}
			if err := checkBlockedSegments(joined); err != nil {
				return err
			}
			if i+1 < len(parts) {
				rest := strings.Join(parts[i+1:], "/")
				if joined == "." {
					joined = rest
				} else {
					joined = joined + "/" + rest
				}
			}
			return sb.checkSymlinks(joined, depth+1)
		}
		current = next
	}
	return nil
}

// relWithinRoot 计算 target 相对 root 的路径，target 在 root 之外时返回错误
func relWithinRoot(root, target string) (string, error) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", errors.New("path outside root")
	}
	return rel, nil
}

// checkBlockedSegments 检查相对路径中的每个段是否命中屏蔽列表
func checkBlockedSegments(rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if isBlockedSegment(seg) {
			return fmt.Errorf("access denied: protected path (%s)", seg)
		}
	}
	return nil
}
