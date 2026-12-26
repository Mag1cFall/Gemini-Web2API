package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const enterpriseOrigin = "https://enterprise.gemini.google.com"

// 企业版项目和可用模型来自登录首页，与账户快照一起刷新，不从聊天 URL 猜测项目。
type enterprisePage struct {
	project string
}

var (
	enterpriseProject     = regexp.MustCompile(`"projectNumber"\s*:\s*"?([0-9]{1,24})"?\s*[,}]`)
	enterpriseModels      = regexp.MustCompile(`"resolvedModels"\s*:\s*\[`)
	enterpriseServerToken = regexp.MustCompile(`"iklPnb":"([^"]+)"`)
	enterpriseModelID     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
)

func isEnterpriseURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && u.Host == "enterprise.gemini.google.com"
}

// 部分双入口账号打开个人版不会跳转。只对指定的本地账号 ID 直接打开企业版。
func enterpriseAccount(id string) bool {
	if id == "" || id == GuestID {
		return false
	}
	for _, account := range strings.Split(os.Getenv("GEMINI_ENTERPRISE_ACCOUNTS"), ",") {
		if strings.TrimSpace(account) == id {
			return true
		}
	}
	return false
}

// 跨站跳转可能只给出企业版根路径，保留用户选择的 /u/N/。拒绝跳到其他登录槽。
func (c *Client) enterpriseRedirect(from, to *url.URL) (*url.URL, error) {
	if c.guest || !isEnterpriseURL(to) || !(from.Host == "gemini.google.com" || isEnterpriseURL(from) || from.Host == "accounts.google.com") {
		return nil, errors.New("Gemini Enterprise 跳转无效")
	}
	index := strconv.Itoa(c.authUser)
	if slot := to.Query().Get("authuser"); slot != "" && slot != index {
		return nil, errors.New("Gemini Enterprise 重定向切换了账号序号")
	}
	next := *to
	if rest, ok := strings.CutPrefix(next.Path, "/u/"); ok {
		slot, _, _ := strings.Cut(rest, "/")
		if slot != index {
			return nil, errors.New("Gemini Enterprise 账号序号不匹配")
		}
	} else if c.authUser > 0 {
		next.Path = c.pathPrefix + "/" + strings.TrimPrefix(next.Path, "/")
		next.RawPath = ""
	}
	return &next, nil
}

type enterpriseModelRow struct {
	ModelID     string
	DisplayName string
	Label       string
}

func parseEnterpriseBootstrap(page string) (Bootstrap, error) {
	b := Bootstrap{SNlM0e: firstMatch(page, snlM0ePattern), Email: firstMatch(page, emailPattern),
		BL: firstMatch(page, blPattern), FSID: firstMatch(page, fdrFJePattern, fsidPattern),
		Language: firstMatch(page, localePattern), ServerToken: firstMatch(page, enterpriseServerToken),
		AccountTier: AccountTier{Tier: "enterprise"},
	}
	if b.Email == "" || b.SNlM0e == "" {
		return Bootstrap{}, errBootstrapSignedOut
	}
	// 页面中既可能有原始对象，也可能有 JSON 字符串中的对象。只对嵌套表解开一层转义。
	normalized := strings.NewReplacer(`\"`, `"`, `\n`, " ", `\r`, " ", `\t`, " ").Replace(page)
	project := firstMatch(normalized, enterpriseProject)
	if project == "" {
		return Bootstrap{}, errors.New("Gemini Enterprise 首页缺少项目编号")
	}
	b.enterprise = &enterprisePage{project: project}
	for _, match := range enterpriseModels.FindAllStringIndex(normalized, -1) {
		var rows []enterpriseModelRow
		if err := json.NewDecoder(strings.NewReader(normalized[match[1]-1:])).Decode(&rows); err != nil {
			continue
		}
		cat := ModelCatalog{lookup: make(map[string]int)}
		for _, row := range rows {
			raw := strings.TrimPrefix(row.ModelID, "publishers/google/models/")
			if raw == "" && strings.EqualFold(row.DisplayName, "auto") {
				raw = "gemini-auto"
			}
			id := NormalizeModelID(raw)
			if _, exists := cat.lookup[id]; exists || !enterpriseModelID.MatchString(raw) {
				continue
			}
			name := row.DisplayName
			if name == "" {
				name = row.Label
			}
			if name == "" {
				name = raw
			}
			model := Model{ID: id, Hash: raw, DisplayName: name, ServedNames: []string{name}, TextOnly: true,
				Description: fmt.Sprintf("Gemini Enterprise · %s", name), Position: "enterprise/" + id,
				Capabilities: []string{"generateContent", "streamGenerateContent"}}
			if id == "gemini-auto" {
				cat.defaultIndex = len(cat.models)
			} else {
				model.ThinkingLevels = []ThinkingLevel{ThinkingLow, ThinkingMedium, ThinkingHigh}
			}
			cat.add(model)
		}
		if len(cat.models) > 0 {
			cat.models[cat.defaultIndex].Default = true
			b.Catalog = cat
			return b, nil
		}
	}
	return Bootstrap{}, errors.New("Gemini Enterprise 首页未提供可用的 resolvedModels 目录")
}
