# Gemini-Web2API

[简体中文](README.md) | [English](README.en.md)

将 Google Gemini Web 网页版转换为 OpenAI、Claude 和 Gemini 兼容 API。

## 特性

- **OpenAI 兼容**：`/v1/chat/completions`、`/v1/completions`、`/v1/responses`、`/v1/files`、`/v1/audio/*`、`/v1/videos`、`/v1/models`
- **Claude 兼容**：`/v1/messages`、Files API
- **Gemini 兼容**：`/v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:predictLongRunning`、Files API
- **流式输出**：文本与思考内容实时增量返回，各协议的思考强度映射到官网 Low、Medium、High，模型名也可带 `(high)`、`(low)`、`(-1)` 等后缀或 `@think=high` 指定思考强度
- **结构化输出**：OpenAI `response_format`、Anthropic `output_format`、Gemini `responseSchema` 与 `responseFormat`（含 `text/x.enum` 枚举）按 JSON Schema 约束回答
- **函数工具**：四种协议的函数工具经网页提示词桥接，模型在调用前写的说明随调用一起返回，调用无法解析时在首个可见输出前换账号重试
- **图片能力**：支持多模态输入、图片生成和图片编辑，生成图返回官网“下载原图”的原尺寸图片
- **官网工具**：Create video、Create music、Canvas、Deep Research、Guided Learning 与 Task 模式以独立模型 ID 提供
- **多账户负载均衡**：按模型可用性调度多个 Google 账户，用量上限只冷却对应模型，频率限制冷却整个账号，并发数与调度策略可配置
- **访客会话**：没有可用账号时以 Gemini 网页的未登录会话提供官网未登录可用的模型（不含官网工具与附件上传），账号就绪后优先使用账号
- **管理端与桌面版**：网页管理端提供各客户端的接入配置、实时日志、活动请求、用量与费用统计、账号导入与管理、模型目录、设置与 API 试用；Windows、macOS、Linux 桌面版带托盘、单实例与开机启动
- **运行日志**：彩色分列控制台日志，逐请求记录开始、选号、上传、首个输出、换号、等待与结束
- **请求账本**：SQLite 保存每个请求的用量，按模型、账号与协议统计并按 Gemini API 单价估算费用
- **Gems**：账号自建的 Gem 与 Google 预置 Gem 以 `gem-<Gem ID>` 模型 ID 提供
- **代理池**：多个 HTTP、HTTPS、SOCKS4、SOCKS5 代理组成代理池，每个账号固定绑定其中一个，定时检测并在代理不可用时自动改绑；支持每账号固定代理、直连与系统代理
- **本机工具**：在管理端“本机工具”页开启后，客户端选用 `-task-local` 模型（如 `gemini-helium-task-local`），Gemini 网页上的模型就能列出、读取、搜索、写入与编辑你选定的本机文件夹，见[本机工具](#本机工具)
- **模型映射**：支持将外部模型名映射到当前 Gemini 模型
- **纯协议运行**：完成账号配置后无需浏览器和前端脚本

## 支持的模型

| 模型 ID | 名称 | 官网说明 / 能力 | 输入窗口 | 默认 |
| --- | --- | --- | ---: | --- |
| `gemini-4-hydrogen` | 4 Hydrogen | All-around help | 32,768–1,048,576 | 是 |
| `gemini-4-carbon` | 4 Carbon | Most complex work | 32,768–1,048,576 |  |
| `gemini-4-neon` | 4 Neon | Deeper analysis | 32,768–1,048,576 |  |
| `gemini-auto` | Auto | Adapts to your needs | 32,768–1,048,576 |  |
| `gemini-3.5-flash-lite` | 3.5 Flash-Lite | 官网临时对话模型（不进官网历史，当前与 `gemini-auto` 同路径，核对上游回报名） | 32,768–1,048,576 |  |
| `gemini-4-hydrogen-task`、`gemini-4-carbon-task`、`gemini-4-neon-task` | Task | 代为执行任务 |  |  |
| `gemini-default` | Default | 各账号的官方默认模型 |  |  |
| `gemini-3.1-flash-image` | Nano Banana 2 | 图片生成与编辑 |  |  |
| `gemini-gif` | GIF | 动图生成与编辑（Create image） |  |  |
| `gemini-video-gif` | Video GIF | 动图生成（Create video） |  |  |
| `gemini-video` | Video | 视频生成 |  |  |
| `gemini-music` | Music | 音乐生成 |  |  |
| `gemini-canvas` | Canvas | 文档与代码（默认关闭，可在模型页开启） |  |  |
| `gemini-deep-research`、`gemini-<模型>-deep-research` | Deep Research | 研究报告（可按账号目录选用底层模型） |  |  |
| `gemini-guided-learning` | Guided Learning | 引导式学习（默认关闭，可在模型页开启） |  |  |

- **模型目录**：服务启动时读取各账号的 Gemini Web 模型目录与官网工具，运行后以 `/v1/models` 为准；模型 ID 由官网菜单的型号名生成，官网的用途说明作为 `description`，账号收到新模型后自动公开；模型 ID 可带 `models/` 或 `google/` 前缀。临时对话模型条目按各账号最近一次临时对话实际回报的型号名派生（初始为 `3.5 Flash-Lite`），持久化到 `data/requests.db`；回报名变化时该次请求报错并更新条目名，与账号菜单模型同名时不再列出
- **开放模型**：管理端“模型”页可逐个选择模型是否在 API 中开放，保存为 `HIDDEN_MODELS` 写回 `.env` 并立即生效；默认隐藏 `gemini-canvas`、`gemini-guided-learning` 与 Google 预置 Gem（`predefined-gems`），账号自建 Gem、普通模型与上游新增模型默认开放；隐藏的模型不出现在 `/v1/models`，请求时返回 403 说明已在设置中关闭
- **模型改名**：官网改名后旧 ID 继续可用，跟随改名后的 ID 解析到官网当前的模型（不同订阅层级、改名前后才导入的账号同样适用）；新 ID 在还没读到新目录的账号上也可用；`/v1/models` 以 `alias_of` 写明另一个名字对应的 ID；同一位置名字与模型都换掉的才算下架，原 ID 不指向别的模型。改名记录保存在 `data/requests.db`，重启后仍然有效，`MODEL_MAPPING`、`MODEL_ACCOUNTS` 与 `FIRST_EVENT_HEDGE_MODELS` 中的旧 ID 同样生效
- **订阅层级**：只有更高订阅层级才有的模型返回 403，写明所需层级与当前账号的层级
- **目录字段**：`available_account_count` 是可用账号数，`default` 标出默认模型，`thinking_levels` 列出可选思考强度
- **工具模型**：工具 ID 只在账号具备对应官网工具时出现，由该账号的官网默认模型执行
- **图片**：图片 ID 用于对话生图和 `/v1/images/*`（`n` 支持 1 至 10 张），`size` 与 `imageConfig.aspectRatio` 支持 1:1、9:16、3:4、4:3、16:9、2:3、21:9、1:8、8:1（`gemini-gif` 与 `gemini-video-gif` 动图对齐到官网 16:9 或 9:16）
- **视频**：视频 ID 的 `imageConfig.aspectRatio` 支持横向 16:9 与竖向 9:16
- **会话历史**：Helium、Neon、Carbon 这类可选思考强度的对话模型，以及 Task、Deep Research、GIF 动图、音乐与视频请求使用普通会话（官网的临时对话会把可选思考强度的模型换成 3.5 Flash-Lite 回答），`gemini-auto` 与生图请求使用临时对话（官网目前以 3.5 Flash-Lite 回答 `gemini-auto`）；`GEMINI_SAVE_HISTORY=false`（默认）时，普通会话先出现在官网历史里，在生成结束超过一分钟、没有进行中的请求且续接已过期（`GEMINI_CONTINUE_SESSION=true` 时按 `SESSION_TTL`）后自动删除，服务停止时全部删除，没删成的在下次启动后删除，重启后不能续接（Task 会话同时删除关联任务记录）
- **Deep Research**：研究计划与进度作为思考内容返回，报告作为正文返回，报告中的引用以各协议的引用字段给出网页来源；一次通常需要十几分钟，客户端请求超时要设得更长；`/v1beta/interactions` 中的 `deep-research*` 代理映射到 `gemini-deep-research`（网页端没有独立的 Deep Research Max 档位）
- **配额**：上下文窗口、模型权限和配额由账号的套餐与地区决定，账号用量在管理端账号页查看
- **token usage**：文本输入、可见输出和思考摘要按 Gemini tokenizer 计算；计数接口中的图片、音频、视频与 PDF 按 Gemini API 计数规则估算

## 快速开始

### 系统要求

- **Windows 桌面版**：Windows 10 或更高版本（64 位）；窗口使用系统的 WebView2 运行时，没有 WebView2 时服务照常运行、管理端在默认浏览器中打开
- **macOS 桌面版**：macOS 13 或更高版本，Apple 芯片与 Intel 通用
- **Linux 桌面版**：x86_64 或 arm64，需要 GTK 3 与 WebKitGTK 4.1：Ubuntu 22.04 先执行 `sudo apt install libwebkit2gtk-4.1-0`，Ubuntu 24.04、Debian 12 及更新的桌面系统自带
- **命令行版与 Docker**：没有额外依赖
- **源码运行**：Go 1.27.4 或更新版本，Node.js 22.22+ 或 24+，pnpm

### Windows 一键启动

从 [Releases](https://github.com/Mag1cFall/Gemini-Web2API/releases) 下载 `windows-amd64.zip` 发布包，解压后双击 `gemini-web2api.exe`：

- 管理端在桌面窗口中打开，窗口使用系统的 WebView2 运行时；关闭窗口后留在托盘，托盘菜单可复制 API 地址、设置开机启动
- 窗口在独立进程中运行，窗口出错退出时 API 与托盘照常运行，从托盘可重新打开窗口
- 再次双击 `gemini-web2api.exe` 唤回已运行的窗口
- 账号在管理端的“导入账号”页从本机 Chrome、指纹浏览器、Cookie 或远程配对导入
- `.env`、`auth/` 与 `data/` 都在 `gemini-web2api.exe` 所在目录

在 cmd 或 PowerShell 中运行命令时写作 `cmd /c start /wait gemini-web2api.exe <参数>`，命令行等程序结束后返回：

```powershell
cmd /c start /wait gemini-web2api.exe --help
cmd /c start /wait gemini-web2api.exe setup --email "name@example.com"
```

### macOS 与 Linux 桌面版

从 [Releases](https://github.com/Mag1cFall/Gemini-Web2API/releases) 下载对应系统的桌面版：

| 系统 | 下载 | 数据目录 |
| --- | --- | --- |
| macOS | `desktop-…-darwin-universal.tar.gz` | `~/Library/Application Support/Gemini-Web2API` |
| Linux | `desktop-…-linux-amd64.tar.gz` 或 `desktop-…-linux-arm64.tar.gz` | `~/.config/Gemini-Web2API` |

- 桌面版都是便携包：macOS 解压后打开 `Gemini-Web2API.app`；Linux 解压后运行 `gemini-web2api`，Ubuntu 22.04 先安装 `libwebkit2gtk-4.1-0`
- macOS 应用使用 ad-hoc 签名，首次打开被系统拦截时，在“系统设置 → 隐私与安全性”中点击“仍要打开”，或在终端执行 `xattr -dr com.apple.quarantine Gemini-Web2API.app` 后再打开
- 桌面版在窗口中打开管理端；macOS 关闭窗口后只留菜单栏图标，Dock 图标随之隐藏，菜单栏图标或再次打开应用唤回窗口；Linux 关闭窗口即退出
- 托盘与菜单栏菜单可复制 API 地址、设置开机启动，菜单文字随管理端的界面语言切换
- 账号在管理端的“导入账号”页从本机 Chrome、指纹浏览器、Cookie 或远程配对导入
- `.env`、`auth/` 与 `data/` 都在上表的数据目录中

### 手动启动

先构建管理端前端，再编译程序：

```bash
pnpm -C web install
pnpm -C web build
go build -tags nomsgpack -o gemini-web2api.exe ./cmd/gemini-web2api
```

Windows 首次使用时，运行交互式配置，从本机 Chrome 选择已登录的账号导入；其他导入方式见下一节：

```powershell
.\gemini-web2api.exe setup
```

日常启动只需运行：

```powershell
.\gemini-web2api.exe
```

默认读取 `auth` 目录并监听 `127.0.0.1:8007`。服务已在运行时，账号从管理端“导入账号”页导入；`setup` 要写入的 `auth` 目录正被运行中的服务使用时，`setup` 退出并给出提示。

### 命令行导入账号

`setup` 把账号写入 `auth/<账号>/storage-state.json` 并验证模型目录。各导入方式的续签能力见 [账号与登录状态](#账号与登录状态)。

直接指定 Chrome 中已登录的账号；同一 Profile 登录了多个 Google 账号时，每个账号单独列出、单独导入：

```powershell
.\gemini-web2api.exe setup --email "name@example.com"
```

粘贴浏览器请求头中 `Cookie` 字段的一行值：

```powershell
.\gemini-web2api.exe setup --cookie "SAPISID=...; __Secure-1PSID=..."
```

Playwright `storage-state.json`、浏览器扩展导出的 Cookie JSON 与 Netscape `cookies.txt` 文件用 `--cookie-file` 导入，也可以在管理端“从 Cookie 导入”中粘贴、选择文件或把文件拖进输入框，开发者工具的 Copy as cURL 命令同样可以直接粘贴：

```powershell
.\gemini-web2api.exe setup --cookie-file storage-state.json
```

从开启远程调试端口的浏览器（Chromium CDP 或 Firefox WebDriver BiDi，如指纹浏览器）直接导入，只读取 Google 的 Cookie，地址支持 `host:port`、`http(s)://` 或 `ws(s)://`：

```powershell
.\gemini-web2api.exe setup --cdp 127.0.0.1:9222
```

- `--cookie`、`--cookie-file` 与 `--cdp` 不带 `--id` 时，按首页邮箱自动生成账号名
- 包含 `accounts.google.com` 登录 Cookie 的 `storage-state.json` 在初始化时自动补齐 `gemini.google.com` 的 `OSID`

Cookie 来自登录了多个 Google 账号的浏览器时，用 `--authuser` 指定要使用的账号，取值为官网地址 `gemini.google.com/u/N/app` 中的 `N`，默认 0；管理端指纹浏览器与 Cookie 导入自动列出其中登录的账号：

```powershell
.\gemini-web2api.exe setup --cookie-file cookies.txt --id account-name --authuser 1
```

> **同一份登录 Cookie 只交给一个服务**：服务运行期间每 10 分钟轮换登录 Cookie（`__Secure-1PSIDTS`），同一份登录会话 Cookie 同时用于其他仍在运行的服务时，轮换后另一方会掉线。迁移会话，或单独登录取得一份独立会话后再导入。

服务部署在没有 Chrome 的服务器上时，在管理端“导入账号”页生成配对令牌，然后在登录了 Chrome 的电脑上运行以下命令，把账号上传到服务器：

```powershell
.\gemini-web2api.exe setup --email "name@example.com" --remote https://example.com
```

- 令牌从标准输入读取
- 非本机地址需要 HTTPS，也可经 SSH 隧道 `ssh -L 8007:127.0.0.1:8007 <服务器>` 使用 `http://127.0.0.1:8007`
- Chrome 导入的账号上传后，`setup --remote` 留在源电脑按时续签并上传新会话；关闭窗口后用 `setup --remote <地址> --renew` 恢复续签

### 可选配置

程序启动时自动读取当前目录的 `.env`，setup 与日常服务使用同一个 `PROXY`。默认配置可以直接使用；需要调整时参照仓库中的 [`.env.example`](.env.example) 编写 `.env`。

```dotenv
# 默认使用 Gemini Temporary Chat，必须使用普通会话的请求结束后从官网历史删除
GEMINI_SAVE_HISTORY=false

# 本地 2API 访问密钥，多个 key 用逗号分隔
PROXY_API_KEY=

# 代理池，多个代理用逗号分隔，支持 HTTP、HTTPS、SOCKS4、SOCKS5
PROXY=
```

### Docker

```bash
docker compose up -d
```

- `docker-compose.yml` 使用 `ghcr.io/mag1cfall/gemini-web2api:latest`，数据目录挂载到 `./data`，其中放 `.env`、`auth/` 与请求账本
- 端口对外开放时设置 `PROXY_API_KEY`；从容器外打开管理端需要 `ADMIN_AUTH_ENABLED=true` 与 `ADMIN_PASSWORD`
- 账号用管理端的 Cookie 导入、远程配对，或把其他电脑上的 `auth/<账号>/` 复制到 `data/auth/`
- 修改 `data/.env` 后执行 `docker compose restart`；写在 `docker-compose.yml` 的 `environment` 中的配置项由容器环境决定，设置页中对应的项不可修改
- 容器时区默认为 UTC，日志时间与用量的按日汇总都按容器时区；需要本地时区时在 `docker-compose.yml` 的 `environment` 中加 `TZ: Asia/Shanghai` 这样的时区名

## 账号与登录状态

- **Chrome 导入**：`setup` 扫描本机 Chrome 账号，并短暂启动独立的临时 Chrome 进程读取 App-Bound 主密钥，现有 Chrome 窗口与 Profile 保持原状；导入时保存浏览器退出后续签所需的 OAuth 续签材料与设备绑定会话参数，账号在登录态失效时自动续签
- **指纹浏览器导入**：连接开启远程调试端口的 Chromium 或 Firefox 内核浏览器，只读取 Google 的 Cookie；在现有 Cookie 有效期内使用，不具备 OAuth 续签能力，失效后重新导入
- **Cookie 导入**：在现有 Cookie 有效期内使用，不具备 OAuth 续签能力，失效后重新导入
- **Cookie 轮换**：服务运行期间每 10 分钟为每个账号轮换一次登录 Cookie，与 Gemini 网页相同；Chrome 导入的账号另在设备绑定 Cookie 到期前用本机设备密钥刷新设备绑定会话。响应中变化的 Cookie 写回 `auth/<账号>/storage-state.json`，重启后直接沿用
- **Linux 与 macOS**：可以使用已经生成的 `auth` 目录。`storage-state.json` 带 `wrappedBindingKey`（续签材料绑定在原设备上）的账号在现有 Cookie 有效期内使用，可由原 Windows 设备经 `setup --remote` 持续续签；其余 Chrome 导入的账号在任何系统上自动续签

## 代理

`PROXY` 是代理池，多个代理用逗号分隔，例如 `PROXY=socks5://127.0.0.1:1080,http://user:pass@10.0.0.2:7890`，支持 `http`、`https`、`socks4`、`socks4a`、`socks5`、`socks5h`。管理端“设置 → 服务 → 出口代理”按行编辑，保存后生效。

- **分配**：没有固定代理的账号与访客会话各绑定一个代理并一直使用它，新账号分到使用账号最少的代理，账号数相同时取列表中靠前的一个；代理列表变化时以最少的改绑重新均衡
- **检测**：服务启动时、每 5 分钟、账号连接失败时以及在管理端点击“立即检测”时，经每个代理请求 Gemini 首页；被 Google 人机验证页拦截的代理停用 2 小时，停用期内跳过检测
- **故障切换**：不可用代理上的账号改绑到可用代理并重新初始化；全部代理不可用时账号保持原代理
- **状态**：设置页的代理池卡片显示每个代理的状态、延迟与使用它的账号
- **系统代理**：`PROXY` 为空时使用环境变量 `HTTPS_PROXY`，未设置时在 Windows 上使用系统代理设置（按协议分列时依次取 https、http 与 socks，socks 为 SOCKS4），都没有时直连

账号也可以设置固定代理，固定代理优先于代理池，填 `direct` 表示该账号直连。在管理端账号页“修改代理”中填写，或在导入时指定：

```powershell
.\gemini-web2api.exe setup --email "name@example.com" --proxy "socks5://127.0.0.1:1080"
```

`setup --proxy` 与管理端导入时填写的代理写入账号认证文件 `auth/<账号>/storage-state.json` 的 `geminiWeb2api.proxy`；不填时导入请求经 `PROXY` 中的一个代理发出，账号运行时从代理池分配。代理出口需要位于 Gemini 支持的地区。

## 本机工具

- **开启**：在管理端侧栏“本机工具”页打开开关、选择工作目录并保存。服务在本机启动 MCP 服务，经公网入口为每个可用的账号在官网登记一个自定义应用，`/v1/models` 随即出现 Task 模型的 `-task-local` 条目（如 `gemini-helium-task-local`），本机工具只在 Task 模型上可用
- **工具**：`list_dir`、`read_file`、`search_files`、`write_file` 与 `edit_file` 只访问工作目录内的文件，`.env*`、`.ssh`、`*.pem`、`*.key` 与本服务的 `auth` 目录不可访问；打开“允许执行命令”后另有 `run_command`，命令从工作目录启动，能访问工作目录以外的文件
- **权限**：只读（列目录、读取与搜索）、写入需确认（写操作在本机工具页排队，逐条展开全文后允许或拒绝）、自动允许写入
- **公网入口**：默认使用内置的免费 SSH 反向隧道，到期前自动切换，工具请求与返回内容经隧道转发到 Google；工作目录内容敏感时，在“自定义公网地址”填自有的 HTTPS 入口，并把它反向代理到“本机监听地址”（默认 `127.0.0.1:8018`）
- **输出**：工具由官网调用，调用与结果按协议输出：Chat Completions 的 `mcp_calls`、Responses 的 `mcp_call`、Anthropic Messages 的 `mcp_tool_use` 与 `mcp_tool_result`、Gemini 的 `mcpCalls`；`-task-local` 请求可以同时带客户端的函数工具
- **账号**：官网开放了自定义应用的账号才能使用，本机工具页列出每个账号的登记状态与不可用原因、最近的调用与失败原因；`-task-local` 请求只由登记了应用的账号处理，同一账号同时只处理一个，不发首个输出备用请求；关闭本机工具或删除账号时从官网删除该账号的应用

## API 端点

### OpenAI 兼容

```text
POST   /v1/chat/completions
POST   /v1/completions
POST   /v1/responses
GET    /v1/responses/{id}
DELETE /v1/responses/{id}
GET    /v1/responses/{id}/input_items
POST   /v1/responses/{id}/cancel
POST   /v1/responses/input_tokens
POST   /v1/responses/compact
POST   /v1/images/generations
POST   /v1/images/edits
POST   /v1/audio/speech
POST   /v1/audio/transcriptions
POST   /v1/audio/translations
POST   /v1/videos
GET    /v1/videos
GET    /v1/videos/{id}
GET    /v1/videos/{id}/content
DELETE /v1/videos/{id}
POST   /v1/videos/{id}/remix
POST   /v1/videos/extensions
POST   /v1/files
GET    /v1/files
GET    /v1/files/{id}
GET    /v1/files/{id}/content
DELETE /v1/files/{id}
GET    /v1/models
```

- **Responses**：默认保存到 `data/requests.db` 30 天，可读取、列出输入与删除，`store: false` 不保存；`background: true` 立即返回 `queued`，之后轮询或取消
- **续接**：
  - 每个请求默认新建网页会话并发送完整对话：Responses 的 `previous_response_id` 由已保存的响应链补全前文，指向的响应没有保存时返回 404；`conversation` 由该 ID 已保存的响应补全前文，没有已保存的响应时开始新对话；其余续接字段（Chat、Anthropic 与 Gemini 的 `previous_response_id` 与会话 ID、`X-Conversation-ID` 请求头）返回 400
  - `GEMINI_CONTINUE_SESSION=true`（实验性）时多轮对话续接上一轮所在的网页会话，只发送新消息，响应带会话 ID：`previous_response_id` 与会话 ID 在服务重启后的 `SESSION_TTL` 内仍可续接，每轮发送完整历史的客户端在历史与上一轮回答一致时续接同一网页会话
- **文件**：上传的文件保存在 `data/files/`，生成请求以 `file_id` 引用；`expires_after` 按 OpenAI 规则设置到期时间，`purpose=batch` 的文件默认 30 天后删除；文件总量超过 4 GiB 时从最早的文件起删除
- **朗读**：`/v1/audio/speech` 使用官网回答的朗读功能，输出 mp3、opus、wav、flac 或 pcm，`voice` 与 `speed` 不生效
- **转写与翻译**：由所选对话模型完成
- **视频**：
  - `/v1/videos` 使用 `gemini-video`，JSON 请求的 `input_reference`（`image_url` 或 `file_id`）作为首帧
  - 生成的视频与缩略图保存 48 小时，视频对象的 `expires_at` 为到期时间
  - `remix` 与 `extensions` 在本服务生成的已完成视频的网页会话中继续生成，`extensions` 的成品是拼接后的完整视频，`seconds` 为实际时长
- **官网没有的能力**：Embeddings、Moderations 与 Realtime 端点返回 404 `model_not_found`

### Claude 兼容

```text
POST   /v1/messages
POST   /v1/messages/count_tokens
POST   /v1/files
GET    /v1/files
GET    /v1/files/{id}
DELETE /v1/files/{id}
GET    /v1/models
```

带 `anthropic-version` 或 `anthropic-beta` 请求头的 `/v1/files` 请求按 Anthropic Files API 返回，消息中以 `source.file_id` 引用。

`/v1/messages` 支持 `context_management` 的 `clear_tool_uses_20250919`、`clear_thinking_20251015` 与 `compact_20260112`；压缩时由同一模型生成摘要并替换全部历史。

### Gemini 兼容

```text
POST   /v1beta/models/{model}:generateContent
POST   /v1beta/models/{model}:streamGenerateContent?alt=sse
POST   /v1beta/models/{model}:countTokens
POST   /v1beta/models/{model}:predictLongRunning
GET    /v1beta/operations/{id}
POST   /v1beta/interactions
GET    /v1beta/interactions/{id}
DELETE /v1beta/interactions/{id}
POST   /v1beta/interactions/{id}/cancel
POST   /v1beta/cachedContents
GET    /v1beta/cachedContents
GET    /v1beta/cachedContents/{name}
PATCH  /v1beta/cachedContents/{name}
DELETE /v1beta/cachedContents/{name}
POST   /upload/v1beta/files
GET    /v1beta/files
GET    /v1beta/files/{name}
DELETE /v1beta/files/{name}
GET    /v1beta/models
```

`/v1/models/{model}:generateContent` 等路径与 `/v1beta` 相同（google-genai 3.x 的默认路径），`GET /v1/models` 与 `/v1/files` 带 `x-goog-api-key` 或不带 `Authorization` 的 `?key=` 时按 Gemini 形状返回。

Interactions 与 Responses 一样保存到 `data/requests.db` 30 天，`background: true` 在后台运行，可流式取回、取消与删除。`cachedContents` 保存在服务内存中，默认 1 小时到期，服务重启后清空；生成与计数请求以 `cachedContent` 引用。

`streamGenerateContent` 不带 `alt=sse` 时返回 JSON 数组。上传的文件以 `fileData.fileUri` 引用，YouTube 链接按官网读取视频内容。`predictLongRunning` 使用 `gemini-video`。

[Antigravity CLI](https://antigravity.google/docs/install?tab=cli)（`agy`）使用 Gemini 接口。在 `~/.gemini/antigravity-cli/settings.json` 中写入 `{"modelProvider": "gemini"}`，设置以下环境变量后运行 `agy`，模型在 agy 中用 `/model` 选择：

```powershell
$env:GEMINI_API_KEY = "<PROXY_API_KEY>"
$env:GOOGLE_GEMINI_BASE_URL = "http://127.0.0.1:8007"
agy
```

### MCP

```text
POST   /mcp
```

MCP 客户端以 Streamable HTTP 连接 `http://127.0.0.1:8007/mcp`，认证方式与 API 相同。工具：`web_search`（Google 搜索后作答并列出来源）、`generate_image`（生成或修改图片）、`generate_music`、`create_video_task` 与 `get_video_status`、`start_deep_research` 与 `get_deep_research`；各工具的 `model` 参数可选模型目录中对应功能的模型；Deep Research 的两个工具在调用带 `progressToken` 时等到报告完成再返回，期间推送进度通知。

### 服务状态

```text
GET  /readyz
```

### 认证与指定账号

认证支持 `Authorization: Bearer xxx`、`?key=xxx`、`x-goog-api-key` 和 `x-api-key`。未设置 `PROXY_API_KEY` 时，浏览器中只有本机地址打开的网页可以调用接口，其他网站的网页需要服务设置 key 并在请求中携带。

请求头 `X-Gemini-Web2API-Account: <账号 ID>` 指定只由这个账号处理本次请求，账号 ID 即管理端“全部账号”页显示的 ID，与 API key 可用的账号取交集：账号不存在返回 400，不在 API key 可用范围内返回 403，账号冷却或不可用时返回说明原因的错误。

### 管理端

浏览器打开 `http://127.0.0.1:8007/` 进入管理端，页面使用 `/api/*` 接口。

- **接入**：“接入”页列出三种协议的 base URL，并按所选模型给出 Claude Code、Codex、OpenCode、OpenClaw、omp、Magpie、Cherry Studio、SillyTavern 与 curl 的现成配置，以及可以直接复制给 Claude Code、Codex 等 AI 代理的接入指令；“连通测试”用所选 API key 读取模型列表并向所选模型发一条最短的请求，逐条显示结果、耗时与错误原因
- **导入账号**：支持从本机 Chrome、开启远程调试端口的指纹浏览器（自动扫描本机端口或手动填写地址，兼容 Chromium CDP 与 Firefox WebDriver BiDi，只读取 Google 的 Cookie）、粘贴 Cookie 或远程配对导入；指纹浏览器与 Cookie 导入自动识别其中登录的账号，勾选后导入；导入在服务端后台运行，离开页面后继续，页面显示每个账号的进度与失败原因；已导入的账号重新导入时沿用停用状态，代理一栏留空时沿用原有固定代理
- **预热**：“全部账号”页的“预热”对选中的账号与模型各发一条最小生成请求，逐行显示结果、耗时与失败原因，请求计入请求记录；停用的账号也可预热，预热后仍为停用
- **监听端口**：配置的端口落在 Windows 的系统保留端口段（Hyper-V、WSL2、Docker）时，服务改用其后第一个可用端口，管理端顶部显示实际地址
- **远程访问**：默认只接受本机访问；设置 `ADMIN_AUTH_ENABLED=true` 与 `ADMIN_PASSWORD`，并让 `LISTEN_ADDR` 监听对外地址后，可从其他设备登录；同一客户端登录连续失败 5 次后，60 秒内它的登录返回 429 并带 `Retry-After`
- **反向代理**：代理需把浏览器请求的原始 `Host` 头透传给服务，并以 `X-Forwarded-For` 转发客户端地址；本机反向代理转发的客户端地址用于本机访问判定、登录限流与请求记录。也可挂在子路径下，管理端从该子路径打开，客户端的 Base URL 带上同一前缀；代理以 `X-Forwarded-Prefix` 声明子路径后，文件地址、视频下载地址与上传地址带上这段前缀，nginx 示例：

  ```nginx
  location /gemini/ {
      proxy_pass http://127.0.0.1:8007/;
      proxy_set_header Host $http_host;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Prefix /gemini;
      proxy_buffering off;
  }
  ```

- **设置生效**：
  - 设置页修改的配置写回 `.env`，与默认值相同的项从 `.env` 中删去
  - 监听地址、认证路径与日志格式重启后生效，其余立即生效
  - `.env` 中取值无效的项按默认值运行并在设置页顶部列出
  - 由进程环境变量或 `--auth`、`--listen` 决定的项在设置页标出来源且不可修改
- **在线更新**：
  - “关于”页显示 GitHub 最新发行版本与更新内容，命令行版与桌面版确认后下载当前平台的发行包、替换可执行文件并重启到新版本，更新期间显示下载进度，新版本启动时删除被替换的旧文件
  - 下载经 `PROXY` 的第一个代理发出，未设置时使用系统代理
  - Docker 部署随镜像更新

## 使用示例

```bash
curl http://127.0.0.1:8007/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "从 /v1/models 获取的模型 ID",
    "messages": [{"role": "user", "content": "Hello"}],
    "reasoning_effort": "medium",
    "stream": true
  }'
```

OpenAI SDK 的 base URL 使用 `http://127.0.0.1:8007/v1`；Claude 和 Google GenAI SDK 使用 `http://127.0.0.1:8007`。常用客户端的配置在管理端“接入”页复制。

## 环境变量

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `GEMINI_SAVE_HISTORY` | 是否写入 Gemini 官网历史记录 | `false` |
| `GEMINI_CONTINUE_SESSION` | 多轮对话续接上一轮所在的 Gemini 官网会话，只发送新消息（实验性） | `false` |
| `TASK_THINKING` | 为 `-task` 模型列出同一模型的 Chat 思考强度，并允许在请求上显式指定这些档位（实验性，偏离官网 Task 策略） | `false` |
| `NONSTREAM_KEEPALIVE` | 非流式请求等待结果期间每 10 秒写出一个换行 | `true` |
| `FAKE_STREAM` | 流式请求收齐完整结果后再按流式输出 | `false` |
| `GEMINI_AUTH_STATES` | 认证文件或目录，多个路径用逗号分隔 | `auth` |
| `LISTEN_ADDR` | 服务监听地址 | `127.0.0.1:8007` |
| `OPEN_UI` | 命令行版启动后是否用系统浏览器打开管理页（`true` 或 `false`，显式 `--open-ui` 优先） | 未设置（无启动参数时打开） |
| `PROXY_API_KEY` | 本地 2API 访问密钥，多个 key 用逗号分隔 | 空 |
| `PROXY` | 代理池，多个代理用逗号分隔 | 空 |
| `MODEL_MAPPING` | 外部模型名到当前模型 ID 的映射 | 空 |
| `HIDDEN_MODELS` | 不在 API 中开放的模型 ID（逗号分隔，`predefined-gems` 表示全部 Google 预置 Gem；设为空值时全部开放） | `gemini-canvas,gemini-guided-learning,predefined-gems` |
| `ACCOUNT_COOLDOWN` | 账号失败后的冷却时间，上游频率限制从 1 分钟起连续翻倍，最长 10 分钟 | `2m` |
| `SESSION_TTL` | 显式会话状态的存活时间 | `30m` |
| `INIT_TIMEOUT` | 单账号启动初始化超时 | `20s` |
| `PER_ACCOUNT_CONCURRENCY` | 每个账号同时进行的上游请求数；等待上游首个输出满 1 分钟的请求让出名额，每个账号同时让出一个 | `1` |
| `ROUTING_STRATEGY` | 无会话请求的调度策略 | `round-robin` |
| `LOG_LEVEL` | 日志级别：`debug`、`info`、`warn`、`error` | `info` |
| `LOG_FORMAT` | 控制台日志格式：`text` 或 `json` | `text` |
| `REQUEST_BODY_LOG` | 是否在请求账本中保存最近 1000 条请求与响应正文 | `false` |
| `LOG_FILE` | 同时把日志写入 `data/logs/gemini-web2api.log`，单文件 10 MB 轮转 | `true` |
| `LOG_MAX_TOTAL_MB` | 日志目录总量上限（MB），超出时删除最旧的文件，不小于 20 | `500` |
| `ADMIN_AUTH_ENABLED` | 管理端登录 | `false` |
| `ADMIN_USERNAME` | 管理端用户名 | `admin` |
| `ADMIN_PASSWORD` | 管理端密码 | 空 |
| `API_KEY_ACCOUNTS` | API key 可用的账号，每项 `key:账号\|账号`，多项用逗号分隔 | 空 |
| `ACCOUNT_ORDER` | `fill-first` 在上下文窗口相同的账号中依次使用的账号 ID，多个用逗号分隔 | 空 |
| `MODEL_ACCOUNTS` | 模型可用的账号，每项 `模型 ID:账号\|账号`，多项用逗号分隔 | 空 |
| `FIRST_EVENT_HEDGE` | 首个输出备用请求：`auto`、等待秒数或 `off` | `off` |
| `FIRST_EVENT_HEDGE_MODELS` | 发起首个输出备用请求的模型 ID，多个用逗号分隔 | `gemini-4-carbon` |
| `FIRST_EVENT_TIMEOUT` | 单次尝试从取得账号起等待首个上游事件的最长时间，到时取消并换号：`off` 或正整数秒 | `off` |
| `MAX_ACCOUNT_SWITCHES` | 上游返回 5xx、断流等非额度错误时一个请求最多换几次账号，`0` 为不换号 | 空（每个可用账号各试一次） |
| `MAX_QUOTA_SWITCHES` | 同一请求内因额度用尽或频率限制（429）切换账号的次数上限：`off` 不限、`0` 不换号或正整数 | `off` |
| `ACCOUNT_SWITCH_INTERVAL` | 同一请求内前一个账号失败后，换到下一个账号前从上次失败起等待的最短秒数：`off` 或正整数秒 | `off` |
| `LOCAL_MCP_ENABLED` | 开启本机工具 | `false` |
| `LOCAL_MCP_DIR` | 本机工具可以访问的工作目录 | 空 |
| `LOCAL_MCP_MODE` | 本机工具权限：`readonly` 只读、`confirm` 写入需确认、`auto` 自动允许写入 | `confirm` |
| `LOCAL_MCP_ALLOW_COMMAND` | 在 `confirm` 与 `auto` 下提供 `run_command` | `false` |
| `LOCAL_MCP_PUBLIC_URL` | 自有的 HTTPS 公网入口，填写后不使用内置隧道 | 空 |
| `LOCAL_MCP_LISTEN_ADDR` | 本机工具服务的本地监听地址（`主机:端口`），保存后立即切换监听；新地址无法监听时记录错误并保留原监听 | 空（自定义公网入口用 `127.0.0.1:8018`，内置隧道用随机回环端口） |

- `MODEL_MAPPING` 的格式为 `别名:模型 ID`，多项用逗号分隔
- 启动初始化失败的账号按 `ACCOUNT_COOLDOWN` 间隔重试
- `ROUTING_STRATEGY` 为 `round-robin` 时从随机位置开始在账号间轮流分配；为 `fill-first` 时优先使用排在前面的空闲账号：先用上下文窗口最大的账号，窗口相同的账号按 `ACCOUNT_ORDER` 的顺序使用，未列出的账号按导入顺序排在后面
- `API_KEY_ACCOUNTS` 未列出的 key 可用全部账号，列出的 key 只用指定账号且不使用访客会话
- `MODEL_ACCOUNTS` 未列出的模型可用全部账号，列出的模型只在指定账号中选号，与 `API_KEY_ACCOUNTS` 同时生效；也可在管理端“模型”页的模型详情中勾选
- `MAX_ACCOUNT_SWITCHES` 不计额度用尽与频率限制（由 `MAX_QUOTA_SWITCHES` 单独控制，默认不限）；换号次数用尽后，首个输出之前的断流与 5xx 仍在同一账号上最多重新生成 3 次
- `ACCOUNT_SWITCH_INTERVAL` 仅在切换到另一个账号前生效，等待期间客户端断开即结束，同号重新生成不等待
- `FIRST_EVENT_HEDGE` 在原请求迟迟没有首个输出时用另一个空闲账号发出同一请求，采用先返回的一个；`auto` 按各模型近 24 小时首个输出等待的 p95 发起
- `FIRST_EVENT_TIMEOUT` 每次尝试从取得账号起独立计时，收到首个内容事件即停止；到时取消本次尝试并换号，计入 `MAX_ACCOUNT_SWITCHES`、不冷却账号，没有可换账号或换号用尽时返回 504；排除 `background: true` 后台请求，与 `FIRST_EVENT_HEDGE` 同开时原请求与备用请求各自计时，建议大于备用请求等待秒数

命令行 `--auth` 和 `--listen` 可以覆盖认证路径与监听地址；`--open-ui` 优先于 `OPEN_UI`，控制启动后是否在浏览器中打开管理端，两者都未设置时不带参数启动默认打开。

## 详细文档

- [开发与贡献](docs/development.md)
- [Gemini Web 协议参考](docs/protocol.md)
- [官网采集与重新对齐](docs/upstream.md)
- [运行日志与请求账本](docs/logging.md)

## 📈 Star History

<a href="https://star-history.com/#Mag1cFall/Gemini-Web2API&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date" />
  </picture>
</a>
