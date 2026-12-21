package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

const (
	customMCPSourcePath      = "/customize/connectors"
	customMCPLanguage        = "en"
	customMCPExtensionPrefix = "custom_mcp__"

	customMCPGraphQLURL      = "https://gemini.google.com/_/BardChatUi/graphql/schemas/GEMINI_WEB_GRAPHQL/executeQuery"
	customMCPAuthQuerySig    = "2/dLpopBXcZufsjzht9BDN+Ds6n3LMI4cYUod/6xMm6j8="
	customMCPDetailsQuerySig = "2/LcH7HIOmEAF0OA2/LBMuOCEHOzWfzD/gYIczuIWt0x0="
	customMCPCreateQuerySig  = "2/bk2VQpongA6oVovsRFmUx7lJhr/WT6Ax6WiGNL2F7s4="

	customMCPEligibleRPC   = "YR47f"
	customMCPListRPC       = "SFvMZb"
	customMCPGetRPC        = "PXXNzd"
	customMCPDeleteRPC     = "CXdTEd"
	customMCPPermissionRPC = "QOyZyd"
)

// 官网自定义应用工具权限策略枚举，对应 BatchWriteToolPermissions（QOyZyd）
const (
	ToolPermissionAlwaysAllow  = 1
	ToolPermissionAskEveryTime = 2
	ToolPermissionDontAllow    = 3
)

// ErrCustomMCPOAuthRequired 表示该 MCP 端点被官网识别为需要 OAuth 2.1 绑定，不能以无认证密钥路径自动登记
var ErrCustomMCPOAuthRequired = errors.New("MCP 端点返回了 OAuth 发现或认证要求，不能以无认证模式登记")

// CustomApp 表示在 Gemini 官网登记的一个自定义 MCP 应用
type CustomApp struct {
	ID       string
	URL      string
	Name     string
	State    int
	SubState int
	OAuth    bool
}

// CustomMCPTool 表示官网通过 zNDWgf 从自定义 MCP 服务发现的工具摘要
type CustomMCPTool struct {
	Name        string
	Description string
	Title       string
	ReadOnly    bool
	Destructive bool
	Idempotent  bool
	OpenWorld   bool
}

// SetLocalMCPApp 设置该账号的官网自定义 MCP 应用，并即时为当前模型目录的 Task 模型派生或更新 -task-local 条目
func (c *Client) SetLocalMCPApp(app CustomApp) {
	if c.guest {
		return
	}
	c.bootstrapMu.Lock()
	defer c.bootstrapMu.Unlock()
	c.localMCP = app
	if c.bootstrap == nil {
		return
	}
	next := *c.bootstrap
	next.Catalog = next.Catalog.withCustomApp(app)
	c.bootstrap = &next
}

// ClearLocalMCPApp 清除该账号挂载的官网自定义 MCP 应用，并从模型目录移除所有 -task-local 派生条目
func (c *Client) ClearLocalMCPApp() {
	c.SetLocalMCPApp(CustomApp{})
}

// CheckCustomMCPEligible 调用 YR47f 检查当前账号是否具备 Gemini 官网自定义应用能力
func (c *Client) CheckCustomMCPEligible(ctx context.Context) (bool, error) {
	if c.guest {
		return false, nil
	}
	// 对齐官网 /customize/connectors 首波读取请求的 ext730=[] 与 ext525[14]=null
	payload, err := c.customMCPBatchWith(ctx, customMCPEligibleRPC, []any{}, "[]", 0)
	if err != nil {
		return false, err
	}
	return parseCustomMCPEligible(payload), nil
}

// ProbeCustomMCP 调用官网 GraphQL initiateCustomMcpAuth 探测 endpointURL 是否需要 OAuth 认证，返回 true 表示官网要求 OAuth 绑定
func (c *Client) ProbeCustomMCP(ctx context.Context, endpointURL string) (bool, error) {
	data, err := c.customMCPGraphQLPost(ctx, "initiateCustomMcpAuth", customMCPAuthQuerySig, map[string]any{
		"request": map[string]any{"url": endpointURL},
	})
	if err != nil {
		return false, err
	}
	return parseCustomMCPAuthRequired(data), nil
}

// DiscoverCustomMCPTools 调用官网 GraphQL getCustomMcpServerDetails 触发官网回连 endpointURL 发现服务标题与工具清单
func (c *Client) DiscoverCustomMCPTools(ctx context.Context, endpointURL string) (string, []CustomMCPTool, error) {
	data, err := c.customMCPGraphQLGet(ctx, "getCustomMcpServerDetails", customMCPDetailsQuerySig, map[string]any{
		"request": map[string]any{"url": endpointURL},
	})
	if err != nil {
		return "", nil, err
	}
	title, tools := parseCustomMCPGraphQLDetails(data)
	return title, tools, nil
}

// RegisterCustomApp 调用官网 GraphQL createCustomMcpServer 在当前账号下登记自定义 MCP 应用并返回创建后的应用条目
func (c *Client) RegisterCustomApp(ctx context.Context, endpointURL, displayName string) (CustomApp, error) {
	data, err := c.customMCPGraphQLPost(ctx, "createCustomMcpServer", customMCPCreateQuerySig, map[string]any{
		"request": map[string]any{
			"customMcpServer": map[string]any{
				"url":         endpointURL,
				"displayName": displayName,
			},
		},
	})
	if err != nil {
		return CustomApp{}, err
	}
	app, ok := parseCustomMCPGraphQLCreated(data)
	if !ok {
		return CustomApp{}, fmt.Errorf("登记自定义 MCP 应用响应缺少应用 ID")
	}
	return app, nil
}

// ListCustomApps 调用 SFvMZb 列出当前账号在官网登记的全部自定义 MCP 应用
func (c *Client) ListCustomApps(ctx context.Context) ([]CustomApp, error) {
	payload, err := c.customMCPBatchWith(ctx, customMCPListRPC, []any{100, nil, 0, 0}, "[]", 0)
	if err != nil {
		return nil, err
	}
	return parseCustomMCPList(payload), nil
}

// RefreshCustomApps 在登记或删除后按交互态请求头刷新 SFvMZb 列表，对齐官网操作后的状态刷新
func (c *Client) RefreshCustomApps(ctx context.Context) ([]CustomApp, error) {
	payload, err := c.customMCPBatch(ctx, customMCPListRPC, []any{100, nil, 0, 0})
	if err != nil {
		return nil, err
	}
	return parseCustomMCPList(payload), nil
}

// CustomMCPToolPermission 是官网 PXXNzd 返回的单条工具权限记录，PermissionID 保留完整原始结构（含 operation_schema_hash）用于 QOyZyd 回写
type CustomMCPToolPermission struct {
	ToolName     string
	PermissionID []any
	Category     int
	State        int
	NoAlways     bool
}

// GetCustomAppToolPermissions 调用 PXXNzd 读取自定义应用在官网登记的工具权限列表（含每项工具的 operation_schema_hash）
func (c *Client) GetCustomAppToolPermissions(ctx context.Context, appID string) ([]CustomMCPToolPermission, error) {
	if strings.TrimSpace(appID) == "" {
		return nil, nil
	}
	// 对齐官网 /customize/connectors 详情页请求参数 [appID, 1, 1]
	payload, err := c.customMCPBatch(ctx, customMCPGetRPC, []any{appID, 1, 1})
	if err != nil {
		return nil, err
	}
	return parseCustomAppToolPermissions(payload), nil
}

// DeleteCustomApp 调用 CXdTEd 从当前账号删除指定 ID 的自定义 MCP 应用
func (c *Client) DeleteCustomApp(ctx context.Context, appID string) error {
	if strings.TrimSpace(appID) == "" {
		return nil
	}
	_, err := c.customMCPBatch(ctx, customMCPDeleteRPC, []any{appID})
	return err
}

// SetCustomMCPToolPermissions 调用 QOyZyd 批量设置自定义应用下各工具在官网一侧的权限策略，写入后重新读取详情并逐个核验实际生效状态
func (c *Client) SetCustomMCPToolPermissions(ctx context.Context, appID string, toolNames []string, state int) ([]any, error) {
	if strings.TrimSpace(appID) == "" || len(toolNames) == 0 {
		return nil, nil
	}
	existing, err := c.GetCustomAppToolPermissions(ctx, appID)
	if err != nil {
		return nil, err
	}
	permIDs := make(map[string][]any, len(existing))
	noAlways := make(map[string]bool, len(existing))
	for _, item := range existing {
		if item.ToolName != "" && len(item.PermissionID) > 0 {
			permIDs[item.ToolName] = item.PermissionID
		}
		if item.NoAlways && item.ToolName != "" {
			noAlways[item.ToolName] = true
		}
	}
	filtered := make([]string, 0, len(toolNames))
	var blocked []string
	for _, name := range toolNames {
		if state == ToolPermissionAlwaysAllow && noAlways[name] {
			blocked = append(blocked, name+"（官网禁止设为始终允许）")
			continue
		}
		filtered = append(filtered, name)
	}
	var resp []any
	if len(filtered) == 0 {
		if len(blocked) > 0 {
			return nil, fmt.Errorf("以下工具权限未生效：%s", strings.Join(blocked, "、"))
		}
		return nil, nil
	}
	resp, err = c.customMCPBatch(ctx, customMCPPermissionRPC, buildCustomMCPPermissionsPayloadWithIDs(appID, filtered, permIDs, state))
	if err != nil {
		return nil, err
	}
	after, err := c.GetCustomAppToolPermissions(ctx, appID)
	if err != nil {
		return resp, fmt.Errorf("写入后读取工具权限详情失败：%w", err)
	}
	afterState := make(map[string]int, len(after))
	afterNoAlways := make(map[string]bool, len(after))
	for _, item := range after {
		if item.ToolName != "" {
			afterState[item.ToolName] = item.State
			if item.NoAlways {
				afterNoAlways[item.ToolName] = true
			}
		}
	}
	for _, name := range filtered {
		st, ok := afterState[name]
		if !ok {
			blocked = append(blocked, name+"（权限详情未返回该工具）")
			continue
		}
		if state == ToolPermissionAlwaysAllow && afterNoAlways[name] {
			blocked = append(blocked, name+"（官网禁止设为始终允许）")
			continue
		}
		if st != state {
			blocked = append(blocked, fmt.Sprintf("%s（实际状态=%d）", name, st))
		}
	}
	if len(blocked) > 0 {
		return resp, fmt.Errorf("以下工具权限未生效：%s", strings.Join(blocked, "、"))
	}
	return resp, nil
}

func (c *Client) customMCPGraphQLHeader(bootstrap Bootstrap) string {
	header := withVariantAndTimezone([]any{1, nil, nil, nil, nil, nil, customMCPLanguage, nil, c.features(), nil, nil, nil, nil, nil, nil, nil, c.clientID, []string{bootstrap.BL}}, "")
	return base64.StdEncoding.EncodeToString(encodeJSPB(header))
}

func (c *Client) customMCPGraphQLPost(ctx context.Context, opName, querySig string, variables map[string]any) (map[string]any, error) {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil, err
	}
	rawBody, err := encodeGraphQLRequest(querySig, variables)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, customMCPGraphQLURL, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "application/json")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("content-type", "application/json")
	req.Header.Set("origin", geminiOrigin)
	req.Header.Set("referer", geminiOrigin+"/")
	req.Header.Set("x-framework-xsrf-token", bootstrap.SNlM0e)
	req.Header.Set("x-goog-ext-525001261-bin", c.customMCPGraphQLHeader(bootstrap))
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("priority", "u=1, i")
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
	return c.doCustomMCPGraphQL(req, opName)
}

func (c *Client) customMCPGraphQLGet(ctx context.Context, opName, querySig string, variables map[string]any) (map[string]any, error) {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil, err
	}
	varsJSON, err := pageJSON(variables)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("query_signature", querySig)
	q.Set("variables", varsJSON)
	reqCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, customMCPGraphQLURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	c.applyChromeHeaders(req, true)
	req.Header.Set("accept", "application/json")
	req.Header.Set("accept-encoding", "gzip, deflate, br, zstd")
	req.Header.Set("referer", geminiOrigin+"/")
	req.Header.Set("x-goog-ext-525001261-bin", c.customMCPGraphQLHeader(bootstrap))
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("priority", "u=1, i")
	req.Header[http.PHeaderOrderKey] = pseudoHeaderOrder
	return c.doCustomMCPGraphQL(req, opName)
}

func (c *Client) doCustomMCPGraphQL(req *http.Request, opName string) (map[string]any, error) {
	started := time.Now()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		logging.Debug(c.accountID, "上游 GraphQL 失败", "op", opName, "耗时", time.Since(started), "错误", err)
		return nil, transportProtocolError(opName, err)
	}
	logging.Debug(c.accountID, "上游 GraphQL", "op", opName, "状态", resp.StatusCode, "耗时", time.Since(started))
	if err := c.absorbResponseCookies(req.URL, resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, responseStatusError(resp, opName)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, transportProtocolError(opName, err)
	}
	return decodeGraphQLData(body, opName)
}

func encodeGraphQLRequest(querySig string, variables map[string]any) ([]byte, error) {
	return json.Marshal(struct {
		QuerySignature string         `json:"querySignature"`
		Variables      map[string]any `json:"variables"`
	}{
		QuerySignature: querySig,
		Variables:      variables,
	})
}

func decodeGraphQLData(raw []byte, opName string) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	var envelope map[string]any
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var list []map[string]any
		if err := json.Unmarshal(trimmed, &list); err != nil || len(list) == 0 {
			return nil, fmt.Errorf("解析 %s 响应失败: %v", opName, err)
		}
		envelope = list[0]
	} else {
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, fmt.Errorf("解析 %s 响应失败: %v", opName, err)
		}
	}
	if errs, ok := envelope["errors"].([]any); ok && len(errs) > 0 {
		msg := "GraphQL error"
		if first, ok := errs[0].(map[string]any); ok {
			if m, ok := first["message"].(string); ok && m != "" {
				msg = m
			}
		}
		return nil, &ProtocolError{HTTPStatus: 502, Message: fmt.Sprintf("%s 失败：%s", opName, msg)}
	}
	data, _ := envelope["data"].(map[string]any)
	if data == nil {
		return nil, fmt.Errorf("%s 响应缺少 data", opName)
	}
	return data, nil
}

func parseCustomMCPAuthRequired(data map[string]any) bool {
	auth, _ := data["initiateCustomMcpAuth"].(map[string]any)
	if auth == nil {
		return false
	}
	req, _ := auth["authRequired"].(bool)
	return req
}

func parseCustomMCPGraphQLDetails(data map[string]any) (string, []CustomMCPTool) {
	viewer, _ := data["viewer"].(map[string]any)
	rpcs, _ := viewer["rpcs"].(map[string]any)
	detailsResp, _ := rpcs["getCustomMcpServerDetails"].(map[string]any)
	details, _ := detailsResp["serverDetails"].(map[string]any)
	if details == nil {
		return "", nil
	}
	title, _ := details["serverDisplayName"].(string)
	ops, _ := details["operations"].([]any)
	tools := make([]CustomMCPTool, 0, len(ops))
	for _, raw := range ops {
		op, _ := raw.(map[string]any)
		name, _ := op["name"].(string)
		if name == "" {
			continue
		}
		tools = append(tools, CustomMCPTool{Name: name})
	}
	return title, tools
}

func parseCustomMCPGraphQLCreated(data map[string]any) (CustomApp, bool) {
	wrap, _ := data["createCustomMcpServer"].(map[string]any)
	srv, _ := wrap["customMcpServer"].(map[string]any)
	if srv == nil {
		return CustomApp{}, false
	}
	id, _ := srv["serverId"].(string)
	if strings.TrimSpace(id) == "" {
		return CustomApp{}, false
	}
	u, _ := srv["url"].(string)
	name, _ := srv["displayName"].(string)
	galID, _ := srv["galServiceId"].(string)
	state := 0
	if stObj, ok := srv["state"].(map[string]any); ok {
		if s, _ := stObj["state"].(string); s == "ENABLED" {
			state = 1
		}
	}
	return CustomApp{
		ID:    id,
		URL:   u,
		Name:  name,
		State: state,
		OAuth: galID != "",
	}, true
}

func (c *Client) customMCPBatch(ctx context.Context, rpcID string, data any) ([]any, error) {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil, err
	}
	mode := 1
	if def, err := bootstrap.Catalog.Default(); err == nil && def.Mode > 0 {
		mode = def.Mode
	}
	return c.customMCPBatchWithBootstrap(ctx, bootstrap, rpcID, data, "[0]", mode)
}

func (c *Client) customMCPBatchWith(ctx context.Context, rpcID string, data any, extension string, mode int) ([]any, error) {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return nil, err
	}
	return c.customMCPBatchWithBootstrap(ctx, bootstrap, rpcID, data, extension, mode)
}

func (c *Client) customMCPBatchWithBootstrap(ctx context.Context, bootstrap Bootstrap, rpcID string, data any, extension string, mode int) ([]any, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return c.batchExecute(ctx, bootstrap, batchRequest{
		rpcID:      rpcID,
		payload:    string(encoded),
		sourcePath: customMCPSourcePath,
		language:   customMCPLanguage,
		extension:  extension,
		mode:       mode,
	})
}

// formatCustomAppPrompt 在发送给 processSession 的正文前加上官网 @<应用名> 前缀，已有同一前缀时不重复添加
func formatCustomAppPrompt(displayName, prompt string) string {
	prefix := "@" + displayName + "  "
	if strings.HasPrefix(prompt, prefix) || strings.HasPrefix(prompt, "@"+displayName+" ") {
		return prompt
	}
	return prefix + prompt
}

func buildCustomMCPPermissionsPayloadWithIDs(appID string, toolNames []string, existing map[string][]any, state int) []any {
	items := make([]any, 0, len(toolNames))
	extensionID := customMCPExtensionPrefix + appID
	for _, name := range toolNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		permID := existing[name]
		if len(permID) == 0 {
			permID = []any{[]any{extensionID, name}}
		}
		items = append(items, []any{nil, permID, state})
	}
	return []any{items}
}

// parseCustomAppToolPermissions 解析 PXXNzd 响应第 14 项（下标 13）中的各工具权限条目
func parseCustomAppToolPermissions(payload []any) []CustomMCPToolPermission {
	rows, ok := arrayAt(payload, 13)
	if !ok {
		return nil
	}
	perms := make([]CustomMCPToolPermission, 0, len(rows))
	for _, raw := range rows {
		row, ok := raw.([]any)
		if !ok {
			continue
		}
		permID, ok := arrayAt(row, 0)
		if !ok {
			continue
		}
		toolName, _ := stringAt(permID, 0, 1)
		if toolName == "" {
			continue
		}
		category, _ := intAt(row, 4, 4)
		state, _ := intAt(row, 5)
		noAlways, _ := boolAt(row, 6)
		perms = append(perms, CustomMCPToolPermission{
			ToolName:     toolName,
			PermissionID: permID,
			Category:     category,
			State:        state,
			NoAlways:     noAlways,
		})
	}
	return perms
}

func parseCustomMCPEligible(payload []any) bool {
	eligible, _ := boolAt(payload, 0)
	return eligible
}

func parseCustomAppRow(row []any) (CustomApp, bool) {
	id, _ := stringAt(row, 0)
	if strings.TrimSpace(id) == "" {
		return CustomApp{}, false
	}
	url, _ := stringAt(row, 1)
	name, _ := stringAt(row, 2)
	state, _ := intAt(row, 6, 0)
	subState, _ := intAt(row, 6, 1)
	galID, _ := stringAt(row, 10)
	return CustomApp{
		ID:       id,
		URL:      url,
		Name:     name,
		State:    state,
		SubState: subState,
		OAuth:    galID != "",
	}, true
}

func parseCustomMCPList(payload []any) []CustomApp {
	rows, ok := arrayAt(payload, 0)
	if !ok {
		return nil
	}
	apps := make([]CustomApp, 0, len(rows))
	for _, item := range rows {
		row, ok := item.([]any)
		if !ok {
			continue
		}
		if app, ok := parseCustomAppRow(row); ok {
			apps = append(apps, app)
		}
	}
	return apps
}
