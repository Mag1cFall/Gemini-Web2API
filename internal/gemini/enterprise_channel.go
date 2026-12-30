package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/enterprisewire"
	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	http "github.com/bogdanfinn/fhttp"
)

const (
	enterpriseBidi   = enterprisewire.Endpoint
	enterpriseAgents = "https://discoveryengine.clients6.google.com/v1alpha/managed/projects/%s/locations/global/collections/default_collection/engines/global-gemini-enterprise/assistants/default_assistant:listAvailableAgentViews"
)

// 一个通道只负责一次文本生成。轮询可以重开，但不能重新提交同一个任务。
type enterpriseChannel struct {
	client       *Client
	bootstrap    Bootstrap
	sid, session string
	rid, aid     int
}

func enterpriseStatus(status int) error {
	if status == http.StatusForbidden {
		return &ProtocolError{HTTPStatus: status, Code: status, Message: "Gemini Enterprise 拒绝访问，请核对账号的项目、模型与组织授权"}
	}
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	return httpStatusError(status, "访问 Gemini Enterprise")
}

func (ch *enterpriseChannel) send(ctx context.Context, method, endpoint, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	c := ch.client
	auth := c.originAuthorization(time.Now(), enterpriseOrigin)
	if auth == "" {
		return nil, enterpriseStatus(http.StatusUnauthorized)
	}
	c.applyChromeHeaders(req, false)
	req.Header.Set("Origin", enterpriseOrigin)
	req.Header.Set("Referer", enterpriseOrigin+"/")
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-Goog-AuthUser", strconv.Itoa(c.authUser))
	req.Header.Set("X-Goog-Api-Client", "gemini-enterprise-next/1.0.0")
	req.Header.Set("Accept-Encoding", "identity")
	if strings.HasPrefix(endpoint, enterpriseBidi+"?") {
		if token := ch.bootstrap.ServerToken; token != "" {
			req.Header.Set("X-Server-Token", token)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if body == "count=0" {
			req.Header.Set("X-WebChannel-Content-Type", "application/x-protobuf")
		}
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, transportProtocolError("连接 Gemini Enterprise", err)
	}
	if err := c.absorbResponseCookies(req.URL, resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, enterpriseStatus(resp.StatusCode)
	}
	return resp, nil
}

// 不跨账号缓存默认 agent。同项目不同成员可见的 agent 可能不同。
func (ch *enterpriseChannel) defaultAgent(ctx context.Context) (string, error) {
	project := ch.bootstrap.enterprise.project
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := ch.send(ctx, http.MethodPost, fmt.Sprintf(enterpriseAgents, project), `{"filter":"agent_type=LONG_RUNNING_AGENT AND metadata.agent_type = \"default_agent\"","pageSize":10}`)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct{ AgentViews []struct{ Name string } }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result); err != nil {
		return "", errors.New("无法解析 Gemini Enterprise 默认助手列表")
	}
	for _, view := range result.AgentViews {
		_, id, ok := strings.Cut(view.Name, "/agents/")
		if ok && enterpriseModelID.MatchString(id) {
			return "projects/" + project + "/locations/global/agents/" + id, nil
		}
	}
	return "", errors.New("Gemini Enterprise 未返回当前项目的默认助手")
}

func (ch *enterpriseChannel) endpoint(rid string, q url.Values) string {
	q.Set("VER", "8")
	q.Set("RID", rid)
	q.Set("zx", channelZX())
	q.Set("t", "1")
	if ch.sid != "" {
		q.Set("gsessionid", ch.session)
		q.Set("SID", ch.sid)
		q.Set("AID", strconv.Itoa(ch.aid))
	}
	return enterpriseBidi + "?" + q.Encode()
}

func (ch *enterpriseChannel) post(ctx context.Context, q url.Values, body string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	endpoint := ch.endpoint(strconv.Itoa(ch.rid), q)
	ch.rid++
	resp, err := ch.send(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return transportProtocolError("读取 Gemini Enterprise 响应", err)
	}
	if ch.sid != "" {
		return nil
	}
	ch.session = strings.TrimSpace(resp.Header.Get("X-HTTP-Session-Id"))
	match := channelSessionPattern.FindSubmatch(data)
	if len(match) < 2 || ch.session == "" {
		return errors.New("Gemini Enterprise 握手缺少会话标识")
	}
	ch.sid = string(match[1])
	return nil
}

// 只结束本次 WebChannel，不删除用户的企业版任务或现存会话。
func (ch *enterpriseChannel) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	endpoint := ch.endpoint(strconv.Itoa(ch.rid), url.Values{"TYPE": {"terminate"}})
	if resp, err := ch.send(ctx, http.MethodPost, endpoint, ""); err == nil {
		resp.Body.Close()
	}
}

func (c *Client) streamEnterprise(ctx context.Context, b Bootstrap, model Model, request GenerateRequest, emit func(Event) error) error {
	if len(request.Files) > 0 || request.Feature != 0 || request.FormatOption != 0 || request.Gem != "" || request.CustomAppID != "" || request.Conversation.Snapshot().CID != "" || request.Branch {
		return &ProtocolError{HTTPStatus: 400, Code: 400, Message: "Gemini Enterprise 暂只支持文本对话，请传入完整消息历史并移除附件、官网工具或网页会话 ID"}
	}
	if utf8.RuneCountInString(request.Prompt) > MaxPromptLength {
		return &ProtocolError{HTTPStatus: 413, Code: 413, Message: "Gemini Enterprise 请求过长，请压缩历史后重试"}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	ch := &enterpriseChannel{client: c, bootstrap: b, rid: 10000 + rand.IntN(80000)}
	agent, err := ch.defaultAgent(ctx)
	if err != nil {
		return err
	}
	id, err := newContextID()
	if err != nil {
		return err
	}
	token := "u_" + path.Base(agent) + "_" + id[:30]
	effort := request.ThinkingLevel.String()
	logging.FromContext(ctx).SetThinking(effort)
	task := encodeEnterpriseTask(agent, request.Prompt, model.Hash, effort, localTimezone(), token)
	if err := ch.post(ctx, url.Values{"CVER": {"22"}, "X-HTTP-Session-Id": {"gsessionid"}}, "count=0"); err != nil {
		return err
	}
	defer ch.close()
	form := url.Values{"count": {"1"}, "ofs": {"0"}, "req0___data__": {base64.StdEncoding.EncodeToString(task)}}
	if err := ch.post(ctx, url.Values{}, form.Encode()); err != nil {
		return err
	}
	guard := newFailureTextGuard(emit)
	stream := enterpriseStream{emit: guard.Emit}
	return ch.poll(ctx, &stream)
}
