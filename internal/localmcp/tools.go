package localmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// maxReadBytes 是 read_file 单次返回的最大字节数（32 KiB）
	maxReadBytes = 32 * 1024
	// maxSearchFileBytes 是 search_files 读取单个文件的大小上限
	maxSearchFileBytes = 512 * 1024
	// maxSearchMatches 是 search_files 最多返回的匹配行数
	maxSearchMatches = 100
	// maxSearchBytes 是 search_files 返回文本的最大字节数
	maxSearchBytes = 32 * 1024
	// maxCommandOutputBytes 是 run_command 合并输出的最大字节数
	maxCommandOutputBytes = 16 * 1024
	// defaultCommandTimeout 是 run_command 的默认执行超时
	defaultCommandTimeout = 30 * time.Second
	// maxCommandTimeout 是 run_command 允许的最大执行超时
	maxCommandTimeout = 120 * time.Second
)

type toolDef struct {
	Tool
	inputSchema     map[string]any
	destructiveHint bool
	idempotentHint  bool
	openWorldHint   bool
	prepare         func(args map[string]any) (parsed any, approvalArgs map[string]any, err error)
	summarize       func(args map[string]any) string
	run             func(ctx context.Context, sb *sandbox, args map[string]any, parsed any) (string, error)
}

var allToolDefs = []toolDef{
	{
		Tool: Tool{
			Name:        "list_dir",
			Title:       "List Directory",
			Description: "List files and subdirectories in a directory inside the authorized local workspace.",
			ReadOnly:    true,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative directory path inside the workspace (empty or '.' for workspace root)."},
			},
			"required": []string{},
		},
		idempotentHint: true,
		summarize: func(args map[string]any) string {
			p := argString(args, "path")
			if p == "" {
				p = "."
			}
			return fmt.Sprintf("path=%q", p)
		},
		run: runListDir,
	},
	{
		Tool: Tool{
			Name:        "read_file",
			Title:       "Read File",
			Description: "Read a UTF-8 text file inside the authorized local workspace with pagination (up to 32 KiB per call).",
			ReadOnly:    true,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "Relative file path inside the workspace."},
				"offset":     map[string]any{"type": "integer", "description": "Optional byte offset to start reading from (default 0)."},
				"limit":      map[string]any{"type": "integer", "description": "Optional maximum bytes to read (default and max 32768)."},
				"start_line": map[string]any{"type": "integer", "description": "Optional 1-based starting line number."},
				"end_line":   map[string]any{"type": "integer", "description": "Optional 1-based inclusive ending line number."},
			},
			"required": []string{"path"},
		},
		idempotentHint: true,
		summarize: func(args map[string]any) string {
			p := argString(args, "path")
			if start := argInt(args, "start_line"); start > 0 {
				if end := argInt(args, "end_line"); end > 0 {
					return fmt.Sprintf("path=%q lines=%d-%d", p, start, end)
				}
				return fmt.Sprintf("path=%q start_line=%d", p, start)
			}
			if off := argInt(args, "offset"); off > 0 {
				return fmt.Sprintf("path=%q offset=%d", p, off)
			}
			return fmt.Sprintf("path=%q", p)
		},
		run: runReadFile,
	},
	{
		Tool: Tool{
			Name:        "search_files",
			Title:       "Search Files",
			Description: "Search for a case-insensitive substring across text files inside the authorized local workspace.",
			ReadOnly:    true,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Substring to search for (case-insensitive)."},
				"path":  map[string]any{"type": "string", "description": "Optional relative subdirectory to restrict the search."},
			},
			"required": []string{"query"},
		},
		idempotentHint: true,
		summarize: func(args map[string]any) string {
			q := truncateSummary(argString(args, "query"), 80)
			if p := argString(args, "path"); p != "" {
				return fmt.Sprintf("query=%q path=%q", q, p)
			}
			return fmt.Sprintf("query=%q", q)
		},
		run: runSearchFiles,
	},
	{
		Tool: Tool{
			Name:        "write_file",
			Title:       "Write File",
			Description: "Create or overwrite a UTF-8 text file inside the authorized local workspace.",
			ReadOnly:    false,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative output file path inside the workspace."},
				"content": map[string]any{"type": "string", "description": "Full UTF-8 text content to write."},
			},
			"required": []string{"path", "content"},
		},
		destructiveHint: true,
		prepare:         parseWriteFileArgs,
		summarize: func(args map[string]any) string {
			return fmt.Sprintf("path=%q (%d bytes)", argString(args, "path"), len(argString(args, "content")))
		},
		run: runWriteFile,
	},
	{
		Tool: Tool{
			Name:        "edit_file",
			Title:       "Edit File",
			Description: "Replace one exact, uniquely matching substring in a UTF-8 text file inside the authorized local workspace.",
			ReadOnly:    false,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":     map[string]any{"type": "string", "description": "Relative file path inside the workspace."},
				"old_text": map[string]any{"type": "string", "description": "Exact existing text to replace; must match exactly once."},
				"new_text": map[string]any{"type": "string", "description": "Replacement text."},
			},
			"required": []string{"path", "old_text", "new_text"},
		},
		destructiveHint: true,
		prepare:         parseEditFileArgs,
		summarize: func(args map[string]any) string {
			return fmt.Sprintf("path=%q (-%d/+%d bytes)", argString(args, "path"), len(argString(args, "old_text")), len(argString(args, "new_text")))
		},
		run: runEditFile,
	},
	{
		Tool: Tool{
			Name:        "run_command",
			Title:       "Run Command",
			Description: "Run a shell command inside the authorized local workspace directory with timeout and truncated output.",
			ReadOnly:    false,
		},
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":         map[string]any{"type": "string", "description": "Shell command to execute in the workspace root."},
				"timeout_seconds": map[string]any{"type": "integer", "description": "Optional timeout in seconds (default 30, max 120)."},
			},
			"required": []string{"command"},
		},
		destructiveHint: true,
		openWorldHint:   true,
		prepare:         parseRunCommandArgs,
		summarize: func(args map[string]any) string {
			return fmt.Sprintf("command=%q", truncateSummary(argString(args, "command"), 120))
		},
		run: runCommand,
	},
}

func (s *Server) activeToolDefs() []toolDef {
	defs := make([]toolDef, 0, len(allToolDefs))
	for _, def := range allToolDefs {
		if !def.ReadOnly && s.cfg.Mode == ModeReadOnly {
			continue
		}
		if def.Name == "run_command" && !s.cfg.AllowCommand {
			continue
		}
		defs = append(defs, def)
	}
	return defs
}

func (s *Server) visibleTools() []Tool {
	defs := s.activeToolDefs()
	tools := make([]Tool, 0, len(defs))
	for _, def := range defs {
		tools = append(tools, def.Tool)
	}
	return tools
}

func (s *Server) findTool(name string) (toolDef, bool) {
	for _, def := range s.activeToolDefs() {
		if def.Name == name {
			return def, true
		}
	}
	return toolDef{}, false
}

func runListDir(_ context.Context, sb *sandbox, args map[string]any, _ any) (string, error) {
	rel, err := sb.resolve(argString(args, "path"))
	if err != nil {
		return "", err
	}
	entries, err := fs.ReadDir(sb.root.FS(), rel)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, entry := range entries {
		name := entry.Name()
		if isBlockedSegment(name) {
			continue
		}
		childRel := name
		if rel != "." {
			childRel = rel + "/" + name
		}
		// 跳过指向工作区外或敏感文件的符号链接，避免目录枚举泄露
		if entry.Type()&os.ModeSymlink != 0 {
			if err := sb.checkSymlinks(childRel, 0); err != nil {
				continue
			}
		}
		info, _ := entry.Info()
		if entry.IsDir() {
			lines = append(lines, fmt.Sprintf("[DIR]  %s/", name))
		} else if info != nil {
			lines = append(lines, fmt.Sprintf("[FILE] %s (%d bytes)", name, info.Size()))
		} else {
			lines = append(lines, fmt.Sprintf("[FILE] %s", name))
		}
	}
	if len(lines) == 0 {
		return "(empty directory)", nil
	}
	return strings.Join(lines, "\n"), nil
}

func runReadFile(_ context.Context, sb *sandbox, args map[string]any, _ any) (string, error) {
	relPath := argString(args, "path")
	if relPath == "" {
		return "", errors.New("path is required")
	}
	rel, err := sb.resolve(relPath)
	if err != nil {
		return "", err
	}
	f, err := sb.root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("path is a directory: %s", relPath)
	}

	startLine := argInt(args, "start_line")
	endLine := argInt(args, "end_line")
	if startLine > 0 || endLine > 0 {
		if startLine <= 0 {
			startLine = 1
		}
		if endLine > 0 && endLine < startLine {
			return "", fmt.Errorf("end_line (%d) must be >= start_line (%d)", endLine, startLine)
		}
		br := bufio.NewReader(f)
		var buf strings.Builder
		var bytePos int64
		lineNo := 0
		included := 0
		firstIncluded := 0
		lastIncluded := 0
		truncated := false
		oversizedOffset := int64(-1)
		for {
			rawLine, readErr := br.ReadString('\n')
			if len(rawLine) == 0 && errors.Is(readErr, io.EOF) {
				break
			}
			lineStartByte := bytePos
			bytePos += int64(len(rawLine))
			lineNo++
			line := strings.TrimSuffix(rawLine, "\n")
			if lineNo < startLine {
				if readErr != nil {
					if errors.Is(readErr, io.EOF) {
						break
					}
					return "", readErr
				}
				continue
			}
			if endLine > 0 && lineNo > endLine {
				truncated = true
				break
			}
			sep := 0
			if included > 0 {
				sep = 1
			}
			if buf.Len()+sep+len(line) > maxReadBytes {
				if included == 0 {
					piece := trimUTF8Prefix(line, maxReadBytes)
					if len(piece) == 0 {
						return "", fmt.Errorf("line %d starts with a character exceeding %d bytes", lineNo, maxReadBytes)
					}
					buf.WriteString(piece)
					firstIncluded = lineNo
					lastIncluded = lineNo
					oversizedOffset = lineStartByte + int64(len(piece))
				}
				truncated = true
				break
			}
			if sep == 1 {
				buf.WriteByte('\n')
			}
			buf.WriteString(line)
			if included == 0 {
				firstIncluded = lineNo
			}
			lastIncluded = lineNo
			included++
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				return "", readErr
			}
		}
		total := lineNo
		if startLine > total && included == 0 {
			return fmt.Sprintf("(EOF: file has %d lines)", total), nil
		}
		if oversizedOffset >= 0 {
			return fmt.Sprintf("%s\n... (line %d truncated at %d bytes; pass offset=%d to read more)", buf.String(), firstIncluded, buf.Len(), oversizedOffset), nil
		}
		if truncated {
			return fmt.Sprintf("%s\n... (lines %d-%d; pass start_line=%d to read more)", buf.String(), firstIncluded, lastIncluded, lastIncluded+1), nil
		}
		return buf.String(), nil
	}

	offset := int64(argInt(args, "offset"))
	if offset < 0 {
		return "", errors.New("offset must be >= 0")
	}
	limit := int64(argInt(args, "limit"))
	if limit <= 0 || limit > maxReadBytes {
		limit = maxReadBytes
	}
	total := info.Size()
	if offset >= total {
		if total == 0 {
			return "", nil
		}
		return fmt.Sprintf("(EOF: file has %d bytes)", total), nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	chunk, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", err
	}
	if offset+int64(len(chunk)) < total {
		trimmed := trimUTF8Tail(chunk)
		if len(trimmed) == 0 {
			return "", fmt.Errorf("limit (%d) is smaller than one UTF-8 character at offset %d", limit, offset)
		}
		end := offset + int64(len(trimmed))
		return fmt.Sprintf("%s\n... (truncated at %d bytes; bytes %d-%d of %d; pass offset=%d to read more)", string(trimmed), len(trimmed), offset, end, total, end), nil
	}
	return string(chunk), nil
}

func runSearchFiles(_ context.Context, sb *sandbox, args map[string]any, _ any) (string, error) {
	query := strings.ToLower(strings.TrimSpace(argString(args, "query")))
	if query == "" {
		return "", errors.New("query is required")
	}
	searchRoot, err := sb.resolve(argString(args, "path"))
	if err != nil {
		return "", err
	}
	rootInfo, err := sb.root.Stat(searchRoot)
	if err != nil {
		return "", err
	}
	if !rootInfo.IsDir() {
		return "", fmt.Errorf("path is not a directory: %s", searchRoot)
	}
	var matches []string
	totalBytes := 0
	truncated := false
	err = fs.WalkDir(sb.root.FS(), searchRoot, func(entryPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if entryPath == searchRoot {
				return walkErr
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if entryPath != searchRoot && (isBlockedSegment(name) || name == ".git") {
				return fs.SkipDir
			}
			return nil
		}
		if isBlockedSegment(name) {
			return nil
		}
		cleanRel, err := sb.resolve(entryPath)
		if err != nil {
			return nil
		}
		info, err := sb.root.Stat(cleanRel)
		if err != nil || info.IsDir() || info.Size() > maxSearchFileBytes {
			return nil
		}
		data, err := sb.root.ReadFile(cleanRel)
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		for idx, line := range strings.Split(string(data), "\n") {
			lower := strings.ToLower(line)
			matchIdx := strings.Index(lower, query)
			if matchIdx < 0 {
				continue
			}
			if len(matches) >= maxSearchMatches {
				truncated = true
				return io.EOF
			}
			prefix := fmt.Sprintf("%s:%d: ", cleanRel, idx+1)
			remain := maxSearchBytes - totalBytes - len(prefix) - 1
			if remain <= 0 {
				truncated = true
				return io.EOF
			}
			snippet := strings.TrimSpace(line)
			if len(snippet) > remain {
				snippet = truncateAroundMatch(line, matchIdx, len(query), remain)
				truncated = true
			}
			entry := prefix + snippet
			matches = append(matches, entry)
			totalBytes += len(entry) + 1
		}
		return nil
	})
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if len(matches) == 0 {
		return "(no matches)", nil
	}
	out := strings.Join(matches, "\n")
	if truncated {
		out += "\n... (more matches truncated)"
	}
	return out, nil
}

type writeFileArgs struct {
	path    string
	content string
}

type editFileArgs struct {
	path    string
	oldText string
	newText string
}

type runCommandArgs struct {
	command        string
	timeoutSeconds int
}

func parseWriteFileArgs(args map[string]any) (any, map[string]any, error) {
	p, err := requireStringArg(args, "path")
	if err != nil {
		return nil, nil, err
	}
	if p == "" {
		return nil, nil, errors.New("path is required")
	}
	content, err := requireStringArg(args, "content")
	if err != nil {
		return nil, nil, err
	}
	return writeFileArgs{path: p, content: content}, map[string]any{
		"path":    p,
		"content": content,
	}, nil
}

func parseEditFileArgs(args map[string]any) (any, map[string]any, error) {
	p, err := requireStringArg(args, "path")
	if err != nil {
		return nil, nil, err
	}
	if p == "" {
		return nil, nil, errors.New("path is required")
	}
	oldText, err := requireStringArg(args, "old_text")
	if err != nil {
		return nil, nil, err
	}
	if oldText == "" {
		return nil, nil, errors.New("old_text is required and must be non-empty")
	}
	newText, err := requireStringArg(args, "new_text")
	if err != nil {
		return nil, nil, err
	}
	return editFileArgs{path: p, oldText: oldText, newText: newText}, map[string]any{
		"path":     p,
		"old_text": oldText,
		"new_text": newText,
	}, nil
}

func parseRunCommandArgs(args map[string]any) (any, map[string]any, error) {
	raw, err := requireStringArg(args, "command")
	if err != nil {
		return nil, nil, err
	}
	command := strings.TrimSpace(raw)
	if command == "" {
		return nil, nil, errors.New("command is required")
	}
	secs := argInt(args, "timeout_seconds")
	approvalArgs := map[string]any{"command": command}
	if secs > 0 {
		approvalArgs["timeout_seconds"] = secs
	}
	return runCommandArgs{command: command, timeoutSeconds: secs}, approvalArgs, nil
}

func runWriteFile(_ context.Context, sb *sandbox, _ map[string]any, parsed any) (string, error) {
	in := parsed.(writeFileArgs)
	cleanRel, err := sb.resolve(in.path)
	if err != nil {
		return "", err
	}
	if cleanRel == "." {
		return "", errors.New("cannot overwrite workspace root directory")
	}
	if parent := path.Dir(cleanRel); parent != "." {
		if err := sb.root.MkdirAll(parent, 0o755); err != nil {
			return "", err
		}
	}
	if err := sb.root.WriteFile(cleanRel, []byte(in.content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(in.content), cleanRel), nil
}

func runEditFile(_ context.Context, sb *sandbox, _ map[string]any, parsed any) (string, error) {
	in := parsed.(editFileArgs)
	cleanRel, err := sb.resolve(in.path)
	if err != nil {
		return "", err
	}
	data, err := sb.root.ReadFile(cleanRel)
	if err != nil {
		return "", err
	}
	text := string(data)
	count := strings.Count(text, in.oldText)
	if count == 0 {
		return "", fmt.Errorf("old_text not found in %s", cleanRel)
	}
	if count > 1 {
		return "", fmt.Errorf("old_text matched %d times in %s; provide more surrounding context for a unique match", count, cleanRel)
	}
	updated := strings.Replace(text, in.oldText, in.newText, 1)
	if err := sb.root.WriteFile(cleanRel, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("edited %s (replaced 1 match, %d -> %d bytes)", cleanRel, len(text), len(updated)), nil
}

func runCommand(ctx context.Context, sb *sandbox, _ map[string]any, parsed any) (string, error) {
	in := parsed.(runCommandArgs)
	timeout := defaultCommandTimeout
	if in.timeoutSeconds > 0 {
		timeout = min(time.Duration(in.timeoutSeconds)*time.Second, maxCommandTimeout)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/C", in.command)
	} else {
		cmd = exec.Command("sh", "-c", in.command)
	}
	cmd.Dir = sb.rootPath
	cmd.WaitDelay = 500 * time.Millisecond
	prepareCommand(cmd, in.command)

	var out limitedBuffer
	out.limit = maxCommandOutputBytes
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := runCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("command timed out after %s", timeout)
		}
		return "", fmt.Errorf("command canceled (%w)", err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("command failed (%v)", err)
	}
	killTree, cleanupTree, err := attachProcessTree(cmd)
	if err != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return "", fmt.Errorf("command failed (%v)", err)
	}
	defer cleanupTree()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var canceledErr error
	timedOut := false
	select {
	case err = <-waitDone:
	case <-runCtx.Done():
		canceledErr = runCtx.Err()
		timedOut = errors.Is(canceledErr, context.DeadlineExceeded)
		killTree()
		select {
		case err = <-waitDone:
		case <-time.After(time.Second):
		}
	}
	result, truncated := out.result()
	if truncated {
		result += "\n... (output truncated at 16 KiB)"
	}
	if timedOut {
		return "", fmt.Errorf("command timed out after %s\n%s", timeout, result)
	}
	if canceledErr != nil {
		return "", fmt.Errorf("command canceled (%w)\n%s", canceledErr, result)
	}
	if err != nil {
		return "", fmt.Errorf("command failed (%v)\n%s", err, result)
	}
	return result, nil
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) result() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(trimUTF8Tail(b.buf.Bytes())), b.truncated
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return string(trimUTF8Tail([]byte(s[:maxBytes])))
}

// trimUTF8Tail 仅裁掉末尾最多 3 个不完整的 UTF-8 续字节，避免破坏合法的较前内容或清空非 UTF-8 字节段
func trimUTF8Tail(b []byte) []byte {
	for i := 0; i < 3 && len(b) > 0; i++ {
		if utf8.Valid(b) {
			return b
		}
		b = b[:len(b)-1]
	}
	return b
}

func truncateAroundMatch(line string, matchIdx, matchLen, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes <= 16 {
		end := min(matchIdx+maxBytes, len(line))
		return line[matchIdx:end]
	}
	budget := maxBytes - 6
	start := max(0, matchIdx-(budget-min(matchLen, budget))/2)
	end := min(len(line), start+budget)
	if end == len(line) {
		start = max(0, end-budget)
	}
	for start > 0 && start < len(line) && !utf8.RuneStart(line[start]) {
		start++
	}
	snippet := string(trimUTF8Tail([]byte(line[start:end])))
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(line) {
		snippet += "..."
	}
	return snippet
}

func requireStringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("%s is required", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return s, nil
}

func argString(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func argInt(args map[string]any, key string) int {
	v, ok := args[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func truncateSummary(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "..."
}
