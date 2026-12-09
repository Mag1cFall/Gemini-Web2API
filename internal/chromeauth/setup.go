package chromeauth

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/config"
	"github.com/Mag1cFall/Gemini-Web2API/internal/proxypool"
)

type stringList []string

func (values *stringList) String() string {
	return strings.Join(*values, ",")
}

func (values *stringList) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("参数值不能为空")
	}
	*values = append(*values, value)
	return nil
}

// RunSetup 执行账号配置，servedAuth 是同一数据目录中运行的服务使用的认证路径，没有服务在运行时为空
func RunSetup(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer, interactive bool, servedAuth []string) error {
	stdin = bufio.NewReader(stdin)
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var profiles stringList
	var emails stringList
	flags.Var(&profiles, "profile", "要导入的 Chrome Profile，可重复")
	flags.Var(&emails, "email", "要导入的 Google 邮箱，可重复")
	chromeRoot := flags.String("chrome-root", "", "Chrome User Data 目录")
	output := flags.String("output", "auth", "认证状态输出目录")
	remote := flags.String("remote", "", "把导入的账号上传到远程实例，例如 https://example.com，配对令牌从标准输入读取")
	renew := flags.Bool("renew", false, "恢复本机已保存的远程配对账号持续续签")
	proxy := flags.String("proxy", "", "账号固定代理 URL")
	cookieHeader := flags.String("cookie", "", "从一行 Cookie Header 导入账号")
	cookieFile := flags.String("cookie-file", "", "从 Playwright storage-state.json、浏览器导出的 Cookie JSON 或 Netscape cookies.txt 文件导入账号")
	cdpAddress := flags.String("cdp", "", "从开启远程调试端口的浏览器（Chromium CDP 或 Firefox WebDriver BiDi）导入账号，例如 127.0.0.1:9222")
	accountID := flags.String("id", "", "Cookie 或浏览器导入使用的账号名称，留空时按首页邮箱自动生成")
	authUser := flags.Int("authuser", 0, "Cookie 中目标账号的序号，即官网地址 gemini.google.com/u/N/app 中的 N")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("setup 不接受位置参数")
	}
	proxyURL := strings.TrimSpace(*proxy)
	requestProxy := proxypool.System()
	if pool := config.SplitList(os.Getenv("PROXY")); len(pool) != 0 {
		requestProxy = pool[0]
	}

	outputPath, err := filepath.Abs(strings.TrimSpace(*output))
	if err != nil {
		return fmt.Errorf("解析输出目录: %w", err)
	}
	if *renew {
		origin, err := RemoteOrigin(*remote)
		if err != nil {
			return err
		}
		renewals, err := originRemoteRenewals(remoteRenewalsFile, origin)
		if err != nil {
			return err
		}
		return renewRemoteStates(ctx, remoteRenewalsFile, renewals, 0, stderr)
	}
	origin := ""
	if strings.TrimSpace(*remote) != "" {
		if origin, err = RemoteOrigin(*remote); err != nil {
			return err
		}
		if outputPath, err = os.MkdirTemp("", "gemini-web2api-setup-"); err != nil {
			return fmt.Errorf("创建临时目录: %w", err)
		}
		defer os.RemoveAll(outputPath)
	} else if slices.ContainsFunc(servedAuth, func(served string) bool { return sameDirectory(outputPath, served) }) {
		return fmt.Errorf("服务正在运行并使用认证目录 %s：在管理端“导入账号”页导入，或停止服务后再运行 setup", outputPath)
	}
	finish := func(paths []string, modelCount int) error {
		if origin == "" {
			return writeJSON(stdout, map[string]any{"setup": true, "accounts": len(paths), "models": modelCount, "output": outputPath})
		}
		token, err := readPairingToken(stdin, stderr)
		if err != nil {
			return err
		}
		ids, renewals, err := uploadStates(ctx, origin, token, paths, requestProxy)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(outputPath); err != nil {
			return err
		}
		if err := writeJSON(stdout, map[string]any{"setup": true, "accounts": len(ids), "remote": origin, "ids": ids}); err != nil {
			return err
		}
		if len(renewals) == 0 {
			return nil
		}
		if err := saveRemoteRenewals(remoteRenewalsFile, renewals); err != nil {
			return err
		}
		return renewRemoteStates(ctx, remoteRenewalsFile, renewals, remoteRenewalInterval, stderr)
	}
	cookies := strings.TrimSpace(*cookieHeader)
	filePath := strings.TrimSpace(*cookieFile)
	browserAddr := strings.TrimSpace(*cdpAddress)
	cookieSources := 0
	for _, value := range []string{cookies, filePath, browserAddr} {
		if value != "" {
			cookieSources++
		}
	}
	if cookieSources > 1 {
		return fmt.Errorf("--cookie、--cookie-file 与 --cdp 只能选一个")
	}
	if cookieSources == 1 {
		if len(profiles) != 0 || len(emails) != 0 || strings.TrimSpace(*chromeRoot) != "" {
			return fmt.Errorf("--cookie、--cookie-file、--cdp 不能与 Chrome 账号选择参数同时使用")
		}
		switch {
		case filePath != "":
			data, err := os.ReadFile(filePath)
			if err != nil {
				return fmt.Errorf("读取 Cookie 文件: %w", err)
			}
			cookies = string(data)
		case browserAddr != "":
			browser, err := ReadBrowserCookies(ctx, browserAddr)
			if err != nil {
				return err
			}
			cookies = browser.Cookies
		}
		path, modelCount, err := ImportCookies(ctx, CookieImportOptions{
			Cookies: cookies, ID: *accountID, Output: outputPath, Proxy: proxyURL, RequestProxy: requestProxy, AuthUser: *authUser,
		})
		if err != nil {
			return err
		}
		return finish([]string{path}, modelCount)
	}
	if strings.TrimSpace(*accountID) != "" || *authUser != 0 {
		return fmt.Errorf("--id、--authuser 只与 --cookie、--cookie-file 或 --cdp 一起使用")
	}

	selecting := len(profiles) == 0 && len(emails) == 0
	if selecting && !interactive {
		return fmt.Errorf("非交互模式请通过 --profile 或 --email 选择账号")
	}
	root, err := resolveChromeRoot(*chromeRoot)
	if err != nil {
		return err
	}
	chrome, err := OpenChrome(root)
	if err != nil {
		return err
	}
	if selecting {
		if emails, err = promptAccounts(chrome.Accounts(), stdin, stderr); err != nil {
			return err
		}
	}
	paths, modelCount, err := chrome.Import(ctx, ImportOptions{
		Output: outputPath, Proxy: proxyURL, RequestProxy: requestProxy, Profiles: profiles, Emails: emails,
	})
	if err != nil {
		return err
	}
	return finish(paths, modelCount)
}

// sameDirectory 报告两个路径是否为同一个已存在的目录
func sameDirectory(left string, right string) bool {
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	return leftErr == nil && rightErr == nil && os.SameFile(leftInfo, rightInfo)
}

// promptAccounts 列出可导入账号并按输入的编号返回选中账号的邮箱
func promptAccounts(accounts []Account, input io.Reader, output io.Writer) (stringList, error) {
	available := make([]Account, 0, len(accounts))
	for _, account := range accounts {
		if account.Importable {
			available = append(available, account)
		}
	}
	if len(available) == 0 {
		return nil, fmt.Errorf("本机 Chrome 没有可导入账号")
	}
	fmt.Fprintln(output, "可导入账号:")
	for index, account := range available {
		fmt.Fprintf(output, "%d. %s  %s  %s\n", index+1, account.Email, account.Profile, account.DisplayName)
	}
	fmt.Fprint(output, "请输入逗号分隔的编号: ")
	line, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("读取账号选择: %w", err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, fmt.Errorf("未选择账号")
	}
	selected := make(stringList, 0)
	seen := make(map[int]struct{})
	for _, raw := range strings.Split(line, ",") {
		index, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || index < 1 || index > len(available) {
			return nil, fmt.Errorf("账号编号 %q 无效", strings.TrimSpace(raw))
		}
		if _, exists := seen[index]; exists {
			continue
		}
		seen[index] = struct{}{}
		selected = append(selected, available[index-1].Email)
	}
	return selected, nil
}

func resolveChromeRoot(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return DefaultChromeRoot()
	}
	root, err := filepath.Abs(strings.TrimSpace(value))
	if err != nil {
		return "", fmt.Errorf("解析 Chrome User Data 目录: %w", err)
	}
	return root, nil
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("输出 JSON: %w", err)
	}
	return nil
}
