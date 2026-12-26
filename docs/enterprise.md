# Gemini-Web2API 企业版文本通道

基于 [Mag1cFall/Gemini-Web2API](https://github.com/Mag1cFall/Gemini-Web2API/tree/6d24335cb1a4a56612179e9b01f2b73425b8b1e0) 的本地修改版 v0.2.4-enterprise.1。协议对照了 [Magpie 的 Enterprise 适配](https://github.com/magpie-community/plugins/pull/2775)和[公开测试样本](https://github.com/magpie-community/plugins/blob/main/packages/gemini-web/enterprise-http.test.mjs)。本版为非官方实验性客户端，企业网站调整可能导致失效。

## Windows 首次验证

1. 将程序包完整解压到独立目录。运行 `start-enterprise.cmd`，保持控制台打开。启动器使用该目录保存数据，只监听本机 `127.0.0.1:18007`。端口被占用时检查启动日志中的实际地址。程序可用 Ctrl+C 退出。
2. 在 [本机管理页](http://127.0.0.1:18007/) 设置独立的 API 访问密钥。通过原项目的账号管理功能加入已获组织授权的账号，核对最终邮箱。多账号浏览器网址中的 `/u/2/` 表示当前会话的第 3 个登录位置，重新登录后顺序可能改变。请勿分享 Google 登录信息或整个运行目录。
3. 上游从个人入口跳转到企业站时自动识别。启动日志中查看 `层级 enterprise`。若同一账号有个人和企业两个入口，未自动跳转，可在程序目录的 `.env` 中单独写一行 `GEMINI_ENTERPRISE_ACCOUNTS=管理页中显示的本地账号ID` 后重启。多个 ID 以英文逗号分隔。这个选项只指定上游入口，不会改变授权，也不会绑定业务请求。
4. 先只使用一个企业账号，或通过 `X-Gemini-Web2API-Account` 请求头指定账号 ID，以免同名模型由其他账号应答。多个账号长期共用时，建议按原项目的 `API_KEY_ACCOUNTS` 把工作请求限制在获准处理这些数据的账号内。以 `GET /v1/models` 实际返回的模型 ID 为准。先发“只回复 OK”检查短回答，再测试连续两轮和长提示。若请求未完成，记录客户端耗时和脱敏错误阶段，不要提交请求头和完整日志。

## 接口与限制

- OpenAI 客户端使用 `http://127.0.0.1:18007/v1`，支持 Chat Completions 与 Responses。Anthropic Messages 与 Gemini SDK 的基础地址用 `http://127.0.0.1:18007`。
- 文本任务支持流式回答、网站返回的可见思考摘要与用量。客户端函数工具沿用原有的提示词桥接，工具执行仍由客户端负责。模型是否按格式返回工具调用需实测。本版不新增浏览器扩展，也不会启用本机 MCP。
- 每次请求新建企业任务。多轮请由客户端发送完整历史，跨请求复用原网页任务尚未实现。长回答断流时按已读序号重开同一任务的长轮询。客户端读取超时会影响长回答。结束通道不保证上游立即停止计费或执行。
- 企业版当前仅接受文本。文件、图片、音视频及个人版专用工具请求会报错。企业版没有接入个人版剩余配额查询。页面目录中的模型受组织许可和实际授权限制。
- **数据保留** 企业任务可能出现在企业网页历史里。`GEMINI_SAVE_HISTORY=false` 不会清理这些任务，需遵守组织留存策略。原有 Responses 接口可能在本地存储对话，测试可指定 `store: false`。使用前确认组织允许第三方接入。程序目录下的认证与业务数据按敏感数据保管。
- 不要在此版本里直接安装上游在线更新，更新会覆盖本地修改。回退时退出测试程序，继续使用原部署即可。

## 源码验证

在源码根目录执行以下命令。测试使用模拟服务及经过精简的公开响应样本，不能代替实际组织登录和实机通话验收。

```powershell
pnpm -C web install --frozen-lockfile
pnpm -C web build
go test -mod=readonly -tags nomsgpack ./...
go vet -mod=readonly -tags nomsgpack ./...
go build -mod=readonly -tags nomsgpack -trimpath -ldflags '-s -w -X github.com/Mag1cFall/Gemini-Web2API/internal/app.version=v0.2.4-enterprise.1' -o dist/enterprise-windows-amd64/gemini-web2api-enterprise.exe ./cmd/gemini-web2api
```
