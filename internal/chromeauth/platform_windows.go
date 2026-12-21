//go:build windows

package chromeauth

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	_ "modernc.org/sqlite"
)

// DefaultChromeRoot 返回本机 Chrome User Data 目录
func DefaultChromeRoot() (string, error) {
	localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if localAppData == "" {
		return "", fmt.Errorf("环境变量 LOCALAPPDATA 为空")
	}
	return filepath.Join(localAppData, "Google", "Chrome", "User Data"), nil
}

const discoverConcurrency = 8

// Discover 只读列出本机 Chrome Google 账号
// 按自然序排列 Profile，并发读取各 Profile 的 Preferences 与 Web Data 副本
func Discover(chromeRoot string) ([]Account, error) {
	data, err := os.ReadFile(filepath.Join(chromeRoot, "Local State"))
	if err != nil {
		return nil, fmt.Errorf("读取 Chrome Local State: %w", err)
	}
	var state struct {
		Profile struct {
			InfoCache map[string]struct {
				Name     string `json:"name"`
				UserName string `json:"user_name"`
			} `json:"info_cache"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("解析 Chrome Local State: %w", err)
	}
	if state.Profile.InfoCache == nil {
		return nil, fmt.Errorf("Chrome Local State 缺少 profile.info_cache")
	}

	profiles := make([]string, 0, len(state.Profile.InfoCache))
	for profile := range state.Profile.InfoCache {
		profiles = append(profiles, profile)
	}
	sort.Slice(profiles, func(i int, j int) bool {
		return naturalLess(profiles[i], profiles[j])
	})
	perProfile := make([][]Account, len(profiles))
	workers := min(discoverConcurrency, len(profiles))
	jobs := make(chan int, len(profiles))
	for index := range profiles {
		jobs <- index
	}
	close(jobs)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for index := range jobs {
				profile := profiles[index]
				info := state.Profile.InfoCache[profile]
				identities, acceptLanguage, err := profilePreferences(chromeRoot, profile)
				if err != nil || len(identities) == 0 {
					perProfile[index] = []Account{{Profile: profile, DisplayName: info.Name, Email: info.UserName}}
					continue
				}
				records, recordsErr := readTokenServices(chromeRoot, profile)
				seen := make(map[string]bool, len(identities))
				var items []Account
				for _, identity := range identities {
					if identity.GaiaID == "" || seen[identity.GaiaID] {
						continue
					}
					seen[identity.GaiaID] = true
					record, found := records[identity.GaiaID]
					account := Account{Profile: profile, GaiaID: identity.GaiaID, DisplayName: info.Name, Email: identity.Email, acceptLanguage: acceptLanguage}
					switch {
					case recordsErr != nil:
						account.Reason = ReasonReadFailed
					case found && !strings.HasPrefix(string(record.encryptedToken), "v20"):
						account.Reason = ReasonNeedsReauth
					default:
						account.Importable, account.token = found, record
					}
					items = append(items, account)
				}
				perProfile[index] = items
			}
		})
	}
	group.Wait()
	accounts := make([]Account, 0, len(profiles))
	for _, items := range perProfile {
		accounts = append(accounts, items...)
	}
	return accounts, nil
}

// profileIdentity 是 Preferences.account_info 中的一个 Google 账号
type profileIdentity struct {
	GaiaID string `json:"gaia"`
	Email  string `json:"email"`
}

// profilePreferences 读取 Profile 中登录的全部 Google 账号与 Accept-Language
func profilePreferences(chromeRoot string, profile string) ([]profileIdentity, string, error) {
	data, err := os.ReadFile(filepath.Join(chromeRoot, profile, "Preferences"))
	if err != nil {
		return nil, "", fmt.Errorf("读取 %s Preferences: %w", profile, err)
	}
	var preferences struct {
		Accounts []profileIdentity `json:"account_info"`
		Intl     struct {
			AcceptLanguages   string `json:"accept_languages"`
			SelectedLanguages string `json:"selected_languages"`
		} `json:"intl"`
	}
	if err := json.Unmarshal(data, &preferences); err != nil {
		return nil, "", fmt.Errorf("解析 %s Preferences: %w", profile, err)
	}
	languages := strings.TrimSpace(preferences.Intl.AcceptLanguages)
	if languages == "" {
		languages = strings.TrimSpace(preferences.Intl.SelectedLanguages)
	}
	acceptLanguage := ""
	if languages != "" {
		acceptLanguage = chromeAcceptLanguage(languages)
	}
	return preferences.Accounts, acceptLanguage, nil
}

// copyFile 把 src 复制为 dst
func copyFile(src string, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// openWebData 把 Profile 的 Web Data 与其 WAL 日志复制到临时目录后只读打开，绕过运行中 Chrome 的排他锁并包含尚未检查点的写入
func openWebData(chromeRoot string, profile string) (database *sql.DB, closeDatabase func(), err error) {
	tempDir, err := os.MkdirTemp("", "gemini-web2api-webdata-*")
	if err != nil {
		return nil, nil, fmt.Errorf("创建 Web Data 临时目录: %w", err)
	}
	defer func() {
		if err != nil {
			os.RemoveAll(tempDir)
		}
	}()
	databasePath := filepath.Join(chromeRoot, profile, "Web Data")
	copyPath := filepath.Join(tempDir, "Web Data")
	if err = copyFile(databasePath, copyPath); err != nil {
		return nil, nil, fmt.Errorf("复制 %s Web Data: %w", profile, err)
	}
	if err = copyFile(databasePath+"-wal", copyPath+"-wal"); err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("复制 %s Web Data-wal: %w", profile, err)
	}
	uri := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(copyPath), RawQuery: "mode=ro"}
	if database, err = sql.Open("sqlite", uri.String()); err != nil {
		return nil, nil, fmt.Errorf("打开 %s Web Data: %w", profile, err)
	}
	database.SetMaxOpenConns(1)
	return database, func() {
		database.Close()
		os.RemoveAll(tempDir)
	}, nil
}

// readTokenServices 读取 Profile 中全部 Google 账号的 token_service 记录，键为 Gaia ID
func readTokenServices(chromeRoot string, profile string) (map[string]tokenRecord, error) {
	database, closeDatabase, err := openWebData(chromeRoot, profile)
	if err != nil {
		return nil, err
	}
	defer closeDatabase()
	rows, err := database.Query("SELECT service, encrypted_token, binding_key FROM token_service WHERE service LIKE 'AccountId-%'")
	if err != nil {
		return nil, fmt.Errorf("读取 %s token_service: %w", profile, err)
	}
	defer rows.Close()
	records := map[string]tokenRecord{}
	for rows.Next() {
		var service string
		var record tokenRecord
		if err := rows.Scan(&service, &record.encryptedToken, &record.bindingKey); err != nil {
			return nil, fmt.Errorf("解析 %s token_service: %w", profile, err)
		}
		records[strings.TrimPrefix(service, "AccountId-")] = record
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 %s token_service: %w", profile, err)
	}
	return records, nil
}

func readProfileLanguage(chromeRoot string, profile string) (string, error) {
	data, err := os.ReadFile(filepath.Join(chromeRoot, profile, "Preferences"))
	if err != nil {
		return "", fmt.Errorf("读取 %s Preferences: %w", profile, err)
	}
	var preferences struct {
		Intl struct {
			AcceptLanguages   string `json:"accept_languages"`
			SelectedLanguages string `json:"selected_languages"`
		} `json:"intl"`
	}
	if err := json.Unmarshal(data, &preferences); err != nil {
		return "", fmt.Errorf("解析 %s Preferences: %w", profile, err)
	}
	languages := strings.TrimSpace(preferences.Intl.AcceptLanguages)
	if languages == "" {
		languages = strings.TrimSpace(preferences.Intl.SelectedLanguages)
	}
	if languages == "" {
		return "", fmt.Errorf("%s Preferences 缺少语言偏好", profile)
	}
	return chromeAcceptLanguage(languages), nil
}

// chromeAcceptLanguage 按 Chrome 规则在地区语言后补充基础语言，并按 0.1 递减写入 q 值
func chromeAcceptLanguage(preference string) string {
	parts := strings.Split(preference, ",")
	languages := make([]string, 0, len(parts)*2)
	seen := make(map[string]bool, len(parts)*2)
	add := func(language string) {
		if language != "" && !seen[language] {
			seen[language] = true
			languages = append(languages, language)
		}
	}
	for index, part := range parts {
		language := strings.TrimSpace(part)
		add(language)
		base, _, regional := strings.Cut(language, "-")
		if !regional {
			continue
		}
		if index+1 < len(parts) {
			if next, _, _ := strings.Cut(strings.TrimSpace(parts[index+1]), "-"); next == base {
				continue
			}
		}
		add(base)
	}
	header := make([]string, 0, len(languages))
	quality := 10
	for index, language := range languages {
		if index == 0 {
			header = append(header, language)
		} else {
			header = append(header, fmt.Sprintf("%s;q=0.%d", language, quality))
		}
		if quality > 1 {
			quality--
		}
	}
	return strings.Join(header, ",")
}

func naturalLess(left string, right string) bool {
	leftParts := splitNatural(left)
	rightParts := splitNatural(right)
	for index := 0; index < len(leftParts) && index < len(rightParts); index++ {
		leftNumber, leftErr := strconv.Atoi(leftParts[index])
		rightNumber, rightErr := strconv.Atoi(rightParts[index])
		if leftErr == nil && rightErr == nil {
			if leftNumber != rightNumber {
				return leftNumber < rightNumber
			}
			continue
		}
		comparison := strings.Compare(strings.ToLower(leftParts[index]), strings.ToLower(rightParts[index]))
		if comparison != 0 {
			return comparison < 0
		}
	}
	return len(leftParts) < len(rightParts)
}

func splitNatural(value string) []string {
	if value == "" {
		return nil
	}
	parts := make([]string, 0)
	start := 0
	lastDigit := unicode.IsDigit(rune(value[0]))
	for index, character := range value {
		isDigit := unicode.IsDigit(character)
		if index != 0 && isDigit != lastDigit {
			parts = append(parts, value[start:index])
			start = index
		}
		lastDigit = isDigit
	}
	return append(parts, value[start:])
}
