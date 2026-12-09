# 开发与贡献

Gemini-Web2API 以纯 Go 进程连接 Gemini Web，再将一条规范事件流投影为 OpenAI、Claude 和 Gemini API。协议结论来自实时网页请求与纯 HTTP 重放。

## 本地开发

源码构建需要 Go 1.27.4 或更新版本，以及构建管理端前端的 Node.js（22.22+ 或 24+）与 pnpm。发布版可执行文件可直接运行，开发时使用以下命令：

```powershell
pnpm -C web install
pnpm -C web build
go run ./cmd/gemini-web2api setup
go run ./cmd/gemini-web2api
```

修改源码后重建命令行版：

```powershell
go build -tags nomsgpack -o gemini-web2api.exe ./cmd/gemini-web2api
```

- build tag `nomsgpack` 去掉 gin 的 MsgPack 编解码，Release 与 Docker 镜像都按此构建
- 不带参数启动会打开浏览器，开发调试时加 `--open-ui=false`
- 程序从当前目录读取 `.env`；`setup` 与日常服务共同使用 `PROXY`，`setup --proxy` 为本次导入的账号指定代理，并写入认证文件作为该账号运行时的固定出口
- 认证状态保存在 `auth/`，运行数据与日志保存在 `data/`；这两个目录与 `.env` 都在 `.gitignore` 中，Cookie、refresh token、wrapped binding key、请求日志与账号信息只留在本机
- 无需读取本机 Chrome 时，用 `setup --cdp <地址>` 从开启远程调试端口的 Chromium 或 Firefox 浏览器仅读取 Google 的 Cookie 导入，或用 `setup --cookie "<Cookie value>"` 导入请求头中 `Cookie` 字段的一行值（不带 `--id` 时按首页邮箱生成账号名）；这两种状态只使用现有 Cookie，失效后重新导入

项目结构按职责划分：

```text
cmd/gemini-web2api/  命令入口
internal/app/        配置加载、实例锁、HTTP 路由与服务生命周期
internal/accounts/   账号初始化、续签、Cookie 轮换与运行期增删
internal/admin/      管理端 /api 接口、登录与 .env 写回
internal/chromeauth/ Chrome 账号发现、OAuthMultilogin、指纹浏览器读取、Cookie 导入与远程配对
internal/auth/       账号状态和原子写回
internal/config/     环境变量与 .env 的读取、默认值、取值校验与写回
internal/gemini/     Gemini Web 请求、解码与规范事件
internal/balancer/   账号能力调度、冷却与会话粘连
internal/proxypool/  代理池绑定、检测与系统代理
internal/adapter/    OpenAI、Claude 和 Gemini 协议投影
internal/claude/     Claude 协议类型与流式事件
internal/fieldorder/ 各公开协议输出对象按官方字段顺序编码
internal/tokencount/ Gemini tokenizer 本地计数
internal/logging/    运行日志与请求阶段跟踪
internal/i18n/       服务文案按界面语言翻译，读取系统界面语言
internal/mcp/        /mcp 的 MCP Streamable HTTP 服务，工具以进程内请求调用公开 API
internal/requestdb/  SQLite 请求账本、用量汇总与公开接口存储
internal/pricing/    Gemini API 等价单价
internal/streamio/   HTTP 流刷新与网络错误传播
internal/desktop/    桌面窗口与托盘（build tag desktop）
internal/webui/      管理端前端构建产物的内嵌与静态服务
web/                 管理端前端源码（React、TypeScript、Vite、Tailwind）
build/               桌面版图标、Windows 清单与版本信息、macOS 与 Linux 打包配置
```

## 管理端前端

管理端网页在 `web/` 用 pnpm 开发：

- **内嵌**：构建产物输出到 `internal/webui/dist`，由 `go:embed` 内嵌进可执行文件；除入口页外的静态资源以 gzip 构建产物内嵌，接受 gzip 的客户端直接收到压缩产物，其余客户端收到解压后的内容
- **路由回落**：`/api`、`/v1`、`/v1beta`、`/upload` 之外的 GET 请求回落到 `index.html`
- **子路径**：入口页的 `<base>` 按请求路径写成回到管理端根目录的相对地址，前端的资源、接口与路由都相对它解析，因此可挂在反向代理的子路径下

开发用以下命令：

```powershell
cd web
pnpm install
pnpm dev          # 开发服务器，/api、/v1、/v1beta 代理到 127.0.0.1:8007
pnpm test         # vitest 单元测试
pnpm lint         # eslint
pnpm build        # 构建到 ../internal/webui/dist
```

改动前端后运行 `pnpm build` 再重建 Go 可执行文件，内嵌资源才会更新。桌面壳用 `?shell=desktop` 显示自绘标题栏的窗口按钮。

前端源码的组织方式：

| 目录 | 内容 |
| --- | --- |
| `src/app/` | 路由、布局、顶栏、实时事件订阅 |
| `src/components/ui/` | 按钮、表格、对话框等基础组件 |
| `src/features/<功能>/` | 各页面组件与该功能的查询、类型、文案 |
| `src/lib/` | 接口请求、多语言、格式化、桌面壳工具 |
| `src/index.css` | `@theme` 设计 token 与全局样式 |

- **接口调用**：页面只调用管理端 `/api/*`，统一经 `src/lib/api.ts` 的 `api()` 发出，数据查询与缓存用 TanStack Query，写在各功能的 `queries.ts`
- **接口类型**：各功能的 `types.ts` 按 `internal/admin` 与 `internal/requestdb` 返回的 JSON 手写，后端字段变化时同步修改
- **实时数据**：`src/app/events.ts` 用 `EventSource` 订阅 `/api/events`，接收服务状态、账号、模型、冷却、进行中与最近结束的 20 个生成请求以及日志，再更新查询缓存
  - 连接建立时先以一条 `logs` 事件回放最近 2000 条日志，再推送进行中请求的快照，之后的日志逐条以 `log` 事件推送
  - 日志缓存（`logsKey`）关闭 TanStack Query 的结构共享，日志页的每一行在最新事件与事件数不变时不重新渲染
- **多语言**：每个功能的 `messages.ts` 用 `src/lib/i18n.tsx` 的 `defineMessages` 声明 zh-CN、zh-TW、en、ja、ko、fr、de 七种语言，键以简体中文为准，类型检查要求七种语言的键一致；页面用 `useMessages` 取当前语言的文案
- **样式**：颜色、间距、字号、圆角、阴影与动效只在 `src/index.css` 的 `@theme` 中定义，组件只使用这些 token
- **提交前检查**：`pnpm lint`、`pnpm format:check`、`pnpm typecheck`、`pnpm test`、`pnpm build`，与 CI 的 `web` 与 `web-checks` 任务相同

## 桌面版

桌面版与命令行版是同一程序，以 build tag `desktop` 编译 Wails v3 窗口与托盘。数据目录在 Windows 上为可执行文件所在目录，其他系统为用户配置目录下的 `Gemini-Web2API`。Windows 本地构建（`wails3` 的版本与 `go.mod` 中的 `github.com/wailsapp/wails/v3` 相同）：

```powershell
go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
wails3 generate syso -arch amd64 -icon build/windows/icon.ico -manifest build/windows/wails.exe.manifest -info build/windows/info.json -out cmd/gemini-web2api/wails_windows_amd64.syso
go build -tags desktop,production,nomsgpack -ldflags="-H windowsgui" -o bin/gemini-web2api.exe ./cmd/gemini-web2api
```

生成的 `wails_windows_amd64.syso` 同样作用于命令行版：保留该文件执行 `go build -tags nomsgpack -o gemini-web2api.exe ./cmd/gemini-web2api`，Windows 可执行文件即带应用图标与版本信息。

发布包与构建条件：

- Release 的 Windows 包是只含桌面版 `gemini-web2api.exe` 的 zip，`setup`、`version` 与 `--help` 附加到启动它的控制台，没有控制台时新建一个
- Linux 与 macOS 的命令行包是只含 `gemini-web2api` 的 tar.gz；Linux 桌面版便携包同样只含可执行文件，macOS 便携包为通用 `Gemini-Web2API.app` 的 tar.gz
- macOS 与 Linux 需要 CGO；Linux 桌面版在 Ubuntu 22.04 上加 build tag `gtk3` 构建，依赖 `libgtk-3-dev` 与 `libwebkit2gtk-4.1-dev`，WebView 关闭 GPU 加速合成；完整打包步骤见 `.github/workflows/build.yml`
- `--hidden` 启动时只显示托盘图标，开机启动使用该参数

桌面窗口加载服务的管理端页面：

- **窗口进程**：Windows 上管理窗口运行在同一可执行文件以 `--desktop-window` 启动的子进程中（`internal/desktop/window_windows.go`），macOS 与 Linux 的窗口在主进程中（`internal/desktop/window_other.go`）
  - 主进程承载 API 服务、托盘、单实例锁、开机启动与在线更新
  - 主进程经子进程的标准输入发送窗口配置与显示、退出指令，经标准输出接收页面消息、窗口位置与关闭状态，并从子进程的标准错误读取 `[WebView2 Error]`
  - 子进程加入关闭即结束的 Job Object，主进程退出时随之结束
  - WebView2 初始化失败或超时只结束窗口子进程，API 与托盘照常运行
- **页面脚本**：注入脚本 `internal/desktop/page.js` 把外链交给系统浏览器、拦截页面未处理的拖放，并在 `<html lang>` 变化时把界面语言报给桌面壳，托盘菜单与 macOS 应用菜单随之换成该语言（`internal/desktop/menu.go`）
- **标题栏**：macOS 与 Linux 上由页面脚本实现标题栏拖动，Linux 另有无边框窗口的边缘缩放；Windows 上页面脚本把标题栏中控件以外的部分与带 `--wails-non-client-region` 的三个窗口按钮报给宿主（WebView2 以 `WebView2CompositionHosting` 组合承载），由系统做标题栏拖动、系统菜单、边缘缩放与最大化按钮的贴靠布局
- **关闭与唤回**：窗口按服务实际监听的地址打开；Windows 与 macOS 关闭窗口后留在托盘，macOS 同时隐藏 Dock 图标，Linux 关闭窗口即退出
- **关闭到托盘**：窗口与 WebView 一并销毁（Windows 上窗口子进程与 WebView2 进程退出），唤回时按上次的位置、大小、最大化状态与页面重建；页面有进行中的生成或未保存的修改时（`web/src/lib/desktop.ts` 的 `useKeepPage`）关闭窗口只隐藏，空闲后再销毁

桌面壳的各项位置与消息：

| 项目 | 位置 |
| --- | --- |
| 托盘菜单与 macOS 应用菜单文字 | `internal/desktop/menu.go` 的 `menuTexts`，按管理端界面语言给出七种语言的全部菜单项 |
| 对话框与启动错误消息框文案 | 中文原文经 `internal/i18n` 按系统语言翻译，译文表在 `internal/i18n/messages/` |
| Windows 开机启动 | `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 的值 `com.mag1cfall.gemini-web2api`（命令带 `--hidden`）；任务管理器的启用状态在 `HKCU\Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run` 的同名值，首字节 `02` 为启用、`03` 为已停用，托盘菜单的勾选按两处一起判断 |
| macOS 登录时打开 | `~/Library/LaunchAgents/com.mag1cfall.gemini-web2api.plist` |
| Linux 开机启动 | `~/.config/autostart/com.mag1cfall.gemini-web2api.desktop` |
| macOS 菜单栏图标 | 单色模板图标 `internal/desktop/tray-template.png` |
| Windows WebView2 数据 | `%LocalAppData%\Gemini-Web2API\WebView2` |
| 崩溃记录 | `data/logs/crash.log`，未恢复的 panic 与运行时致命错误连同全部 goroutine 栈追加写入 |
| 窗口与 WebView 的错误 | Wails 的错误与警告写入服务日志 `桌面窗口错误`、`桌面窗口警告`，Windows 窗口子进程的错误与警告经标准输出交给主进程记录；Wails 的 WebView2 层经标准库 `log` 输出的 `[WebView2 Error]` 也记为 `桌面窗口错误`；窗口子进程非正常退出且没有记下错误时记 `桌面窗口异常退出` |

Windows 托盘图标的消息在 `internal/desktop/menu_windows.go` 处理：

| 消息 | 处理 |
| --- | --- |
| `WM_USER+1` 低字 `WM_CONTEXTMENU` | 右键或键盘打开菜单，在托盘图标旁弹出自绘菜单（窗口类 `GeminiWeb2APITrayMenu`），配色随管理端深浅色 |
| 托盘双击 | 显示窗口，单击不做任何事 |
| 菜单 `WM_PAINT`、`WM_PRINTCLIENT`、`WM_ERASEBKGND` | 按 `menuPalette` 绘制各项与勾选 |
| 菜单 `WM_MOUSEMOVE`、`WM_MOUSELEAVE`、`WM_LBUTTONUP`、`WM_RBUTTONUP` | 悬停高亮与点击执行 |
| 菜单 `WM_KEYDOWN` | 方向键、Home、End 移动高亮，回车或空格执行，Esc 关闭 |
| 菜单 `WM_ACTIVATE` 失活 | 关闭菜单 |

在线更新在 `internal/app/update*.go`：

- **接口**：`GET /api/update` 经 GitHub 网页 `releases/latest` 跳转与 `releases.atom` 读取最新正式发行版本（缓存一小时，`?refresh=1` 重新读取），`POST /api/update` 经 `releases/download` 直链下载当前平台的发行包并安装
- **命令行版**：取 `gemini-web2api-<版本>-<系统>-<架构>` 包中的可执行文件，经 `minio/selfupdate` 替换后停机，以原参数加 `--open-ui=false` 启动新版本
- **桌面版**：Windows 上取同一个 Windows 包，macOS 与 Linux 上取 `gemini-web2api-desktop-<版本>-…` 包，经 Wails 更新器暂存，退出后由更新器的辅助进程替换文件并启动新版本，macOS 替换整个 `Gemini-Web2API.app`；Linux 与 macOS 上新版本暂存在被替换的可执行文件或 `.app` 所在目录，与替换目标位于同一文件系统；重启前先关闭窗口（`internal/desktop/update.go` 的 `beginRestart`），辅助进程启动失败时恢复开窗
- **环境变量**：重启前移除启动时从 `.env` 写入进程环境的变量，新版本按当前 `.env` 读取配置，启动前已有的环境变量保持优先
- **旧文件**：Windows 上运行中的可执行文件只能改名，替换后旧文件以 `.gemini-web2api.exe.old`（命令行版，隐藏文件）或 `gemini-web2api.exe.old.<时间戳>`（桌面版）留在同一目录，新版本启动时删除
- **进度**：安装期间 `GET /api/update` 的 `progress` 给出阶段（`download`、`install`、`restart`）与发行包的已下载、总字节数，“关于”页据此显示进度
- **其他运行方式**：版本号不是正式 semver 标签的构建按源码构建处理，在 Docker 容器中运行时随镜像更新，“关于”页对这两种运行方式显示对应的更新方法

## 请求链路

一条生成请求依次经过以下各层：

| 步骤 | 位置 | 作用 |
| --- | --- | --- |
| 路由 | `internal/app/router.go` | 注册公开端点与管理端 `/api` |
| 中间件 | `internal/adapter/middleware.go` | 跨域、请求 ID、跟踪、账本、鉴权 |
| 协议解析 | `internal/adapter` 各处理文件 | 请求转为统一生成参数 |
| 提示词 | `internal/adapter/prompt.go`、`tool_bridge.go` | 消息序列与工具契约 |
| 会话 | `internal/adapter/conversation.go`、`history.go` | 会话键、网页会话三元组与按历史续接的会话键 |
| 选号与重试 | `internal/adapter/stream.go` | 按模型选账号，可重试错误换号 |
| 调度 | `internal/balancer/balancer.go` | 账号状态、冷却、会话粘连 |
| 上游请求 | `internal/gemini/client.go`、`request.go`、`payload.go` | 请求槽、header、99 槽载荷 |
| 解码 | `internal/gemini/decoder.go`、`event.go` | 生成流帧转为规范事件 |
| 汇总 | `internal/adapter/events.go` | 规范事件累积为候选输出 |
| 输出 | `internal/adapter` 各处理文件、`keepalive.go` | 流式事件、完整响应、保活 |

- **入口函数**：OpenAI Chat 为 `ChatCompletionHandler`（`openai_chat.go`），Completions 为 `CompletionHandler`（`completions.go`），Responses 为 `ResponsesHandler`（`responses_handler.go`），Anthropic 为 `ClaudeMessagesHandler`（`claude_handler.go`），Gemini 原生入口由 `GeminiRouterHandler`（`gemini_handler.go`）按 `:action` 分发
- **中间件顺序**：`router.go` 的公开接口组依次挂 `CORSMiddleware`、`RequestMiddleware`、`AuthMiddleware`，未匹配的路径按前缀返回各协议的 404 或回落到管理端页面
- **生成执行**：处理函数调用 `runGeneration`，它经 `runGenerationAttempts` 用 `AccountPool.AcquireForModel` 取账号并经 `raceFirstEvent` 调用 `gemini.Client.Stream`；成功时 `ReportSuccess`，可重试错误时 `ReportFailure` 后换下一个账号；换号只发生在首个可见输出之前
  - **换号上限与间隔**：非额度失败的换号次数受 `MAX_ACCOUNT_SWITCHES` 控制（`SetAccountSwitches`），额度用尽与频率限制（429 与模型降级）的换号次数受 `MAX_QUOTA_SWITCHES` 控制（`SetQuotaSwitches`），达到上限后直接返回上游错误；换到另一个账号前按 `ACCOUNT_SWITCH_INTERVAL`（`SetAccountSwitchInterval`）从上次失败起等满最短间隔（同号重生成不等待，等待期间客户端断开即返回）
  - **首事件超时**：`FIRST_EVENT_TIMEOUT`（`SetFirstEventTimeout`）在 `startAttempt` 中按次独立计时，收到首个内容事件即停止；到时取消该尝试并换号，计入 `MAX_ACCOUNT_SWITCHES`、不冷却账号，无可用换号时返回 504；经 `withBackgroundJob` 排除 `background: true` 后台请求；三项均在设置保存后于下一次请求生效
- **账号顺序与模型绑定**：
  - `AccountPool.scopeExcluded`（`internal/balancer/apikey.go`）把请求 API key 在 `API_KEY_ACCOUNTS` 中的账号与目标模型在 `MODEL_ACCOUNTS` 中的账号取交集，范围之外的账号与访客会话不参与选号；模型的可用性、恢复时间、首事件备用请求与不可用原因只计绑定账号，未列出的模型可用全部账号
  - `fill-first` 先取上下文窗口最大的空闲账号，窗口相同时按 `SetAccountOrder` 排好的顺序取第一个：`ACCOUNT_ORDER` 列出的账号在前，其余按导入顺序排在后面
  - 两项在设置保存后经 `SetAccountOrder`、`SetModelAccounts` 立即生效；管理端“模型”页的模型详情勾选账号时改写 `MODEL_ACCOUNTS`
- **请求槽**：由 `gemini.Client` 的 `requestSlot`、`yieldSlot` 与 `internal/adapter/hedge.go` 的 `yieldingRelease` 实现，调度与让出规则见 [protocol.md](protocol.md#1-架构)
- **事件流**：`Client.Stream` 把 `decoder.go` 解出的 `gemini.Event` 交给回调，适配层用 `EventAccumulator.Apply` 累积；流式请求在回调中实时写出，非流式请求在结束后组装响应
- **非生成端点**：Files、Responses 读取与删除、视频任务查询只读写 `internal/requestdb`，不经过调度

## 账号生命周期

| 阶段 | 位置 | 行为 |
| --- | --- | --- |
| 加载 | `internal/auth` | 读取 `auth/<账号>/storage-state.json` |
| 初始化 | `accounts.Manager.Start` | 执行初始化链路，失败按间隔重试 |
| 轮换 | `internal/accounts`、`gemini/rotate.go` | 按官网周期轮换 Cookie 并重读目录 |
| 续签 | `internal/chromeauth` | Chrome 导入的账号在登录态失效时续签，带设备绑定密钥的材料在原 Windows 设备上签发，其余材料在任何系统上签发 |
| 冷却 | `AccountPool.ReportFailure` | 按模型或整个账号移出调度 |
| 运行期变更 | `Manager.ChromeImporter`、`ImportCookie`、`ImportState`、`Remove`、`SetEnabled`、`SetProxy`、`Verify` | 导入、删除、停用、改代理、重新连接；账号每次启动都取认证文件当前的 Cookie、续签材料与设置 |
| 代理 | `internal/accounts/proxies.go`、`internal/proxypool` | 分配代理，定时检测，故障时改绑 |
| 写回 | `internal/auth` | 变化的 Cookie 原子写回认证文件 |

- **启动**：`internal/app` 读取配置后创建 `AccountPool` 与 `accounts.Manager`，`Start` 为每个账号启动独立的初始化与轮换循环，并另建访客会话
- **管理端操作**：`internal/admin` 的账号接口调用 `Manager` 的对应方法
  - Chrome 导入、指纹浏览器导入、Cookie 导入与远程配对分别经 `ChromeImporter`、`ImportCookie`、`ImportState` 写入认证目录后加入调度；一次 Chrome 导入任务的各账号共用 `chromeauth.OpenChrome` 的账号发现结果与主密钥
  - 这些导入写入已导入的账号时都经 `auth.Inherit` 沿用原有的停用标记与未重新填写的固定代理
  - 已导入账号的重新导入与配对上传，以及修改代理、保存历史或单账号并发的设置保存，都以新客户端替换账号原有的客户端：新客户端首轮初始化结束前账号状态不变、由原客户端处理请求，结束后改用新客户端并停止原客户端的轮换
  - Chrome、指纹浏览器与 Cookie 导入是 `internal/admin/tasks.go` 的后台任务，发起请求结束后逐个账号继续，进度由 `GET /api/accounts/tasks` 读取
  - 粘贴的 Cookie 与从指纹浏览器经 CDP 或 WebDriver BiDi 仅读取的 Google Cookie 由 `DiscoverCookie` 按 authuser 读出登录邮箱
- **预热**：`POST /api/warmup`（`internal/admin/warmup.go`）占用选定账号的请求槽，对选定模型发一条最小生成请求，结果写入请求账本，协议记为 `warmup`
- **状态读取**：管理端读取 `AccountPool.Status` 并附上各账号首页 `oPEP7c` 的登录邮箱，账号用量读取 `AccountPool.Usage`；官网不提供用量的账号（如 Workspace）的 `FetchUsage` 返回 `gemini.ErrUsageUnavailable`，用量为空且不记为错误
- **冷却原因**：以代码记录，取值为 `usage_limit`、`rate_limited`、`model_mismatch`、`ip_restricted`、`captcha` 与 `upstream_error`，管理端按代码显示当前语言的文案

## 日志与请求账本

- **请求跟踪**：`RequestMiddleware` 用 `logging.NewRequest` 为每个公开请求创建跟踪对象并放进请求 context；处理函数用 `logging.FromContext` 取出，调用 `Begin` 标记为生成请求，之后在各阶段调用 `Stage`、`AccountReady`、`AttemptFailed`、`SetUsage`、`SetResult`、`Fail`
- **控制台与管理端**：`internal/logging` 把阶段与结果写到控制台，并经 `logging.Subscribe` 推送给管理端 `/api/events`；日志格式与各条消息见 [logging.md](logging.md)
- **账本写入**：请求结束时 `RequestMiddleware` 调用 `Finish` 取得结果，调用过 `Begin` 的请求由 `requestdb.Store.Record` 写入 `data/requests.db`；`REQUEST_BODY_LOG=true` 时同时把截断的请求与响应正文以 gzip 压缩写入 `request_bodies` 表；写入协程把 200 ms 内到达的记录与会话合并为一个事务，写入用单连接，查询用 4 个只读连接，查询前先提交排队的内容
- **其他数据**：同一数据库保存 Responses、文件、视频任务与会话登记，分别在 `internal/requestdb` 的 `responses.go`、`files.go`、`videos.go`、`sessions.go`；保存的 Responses 的响应与输入以 gzip 压缩写入 `stored_responses` 表
- **保留与收缩**：
  - `prune` 启动时与每小时删除过期的请求记录与汇总（90 天）、Responses（30 天）、视频任务与生成文件（48 小时）、到期的上传文件与文件总量超过 4 GiB 时最早的文件
  - 删除后以 `incremental_vacuum` 交还空闲页、`wal_checkpoint(PASSIVE)` 写回 WAL，WAL 达到 4096 帧且已全部写回时截短文件
  - `Open` 把非增量收缩的库整理为增量收缩，按 `schema` 补上缺少的列并删除定义之外的表、索引、视图与触发器（`schema.go`）
- **管理端查询**：`/api/usage`、`/api/usage/records`、`/api/usage/records.csv` 与 `/api/requests/:id/body` 由 `internal/requestdb/http.go` 提供，费用逐条按 `internal/pricing` 中实际回答的模型在请求时刻的单价计算；请求记录的用量为各次尝试之和
- **管理接口压缩**：`internal/app/router.go` 的 `compressAdmin` 把 `/api/` 下的 JSON、CSV 与事件流响应以 gzip 发给接受 gzip 的客户端，其余客户端收到原文

## 常见修改

增加公开端点或协议字段：

1. 在 `internal/app/router.go` 的公开接口组注册路由，使其经过鉴权与账本中间件
2. 在 `internal/adapter` 编写处理函数：解析请求，生成时调用 `runGeneration`，错误用 `errors.go` 中该协议的写出函数
3. 需要进入上游的字段加到 `internal/gemini/request.go` 的 `GenerateRequest`，并在 `payload.go` 写入对应载荷槽
4. 新的上游输出先在 `internal/gemini/event.go` 定义事件、由 `decoder.go` 产生，再在各协议的处理文件中输出
5. 同步更新 README 的端点列表与 [protocol.md](protocol.md)

增加官网工具：

1. 在 `internal/gemini/request.go` 定义该工具的 `Feature` 编号
2. 在 `internal/gemini/models.go` 的 `featureTools` 加一行：公开 ID、显示名称、说明、功能编号与账号能力表中需要的能力号
3. 在 `internal/gemini/payload.go` 写入该功能的载荷槽；成品不在生成流内的工具按 `research.go` 的方式轮询会话
4. 适配层按该工具的成品类型输出文本、图片、音频或视频

普通模型、思考强度与 Gem 都从账号的实时目录生成（`parseModelCatalog`、`policyLevels`、`gems.go`），不需要改代码。

增加配置项：

1. 在 `internal/config/config.go` 读取环境变量，默认值写入 `Defaults`；取值无效时记入 `Invalid` 并按默认值运行，不让启动失败
2. 在 `internal/admin/settings.go` 加入设置视图、校验与写回；`.env` 由 `internal/config/envfile.go` 写入，与 `Defaults` 相同的值从 `.env` 删去，需要重启生效的项加入 `restart_fields`；进程环境变量或启动参数决定的项记入 `Locked`，设置页拒绝修改
3. 在 `web/src/features/settings/` 加表单项、`envNames` 中的 `.env` 名与七种语言文案
4. 同步更新 `.env.example` 与 README 的环境变量表

## 修改协议

协议修改从一个最短真实场景开始：保存网页端成功请求，重放相同请求，逐项确认动态字段来源，再修改对应编码器或解码器。原始抓包只放在本地实验目录，提交内容只包含脱敏后的结构结论。

采集步骤、各请求对应的代码位置与对照顺序见 [官网采集与重新对齐](upstream.md)。抓包与重放：

1. 在已登录 Gemini 网页的 Chrome 中打开开发者工具的 Network 面板并勾选 Preserve log，完成一次最短操作
2. 右键目标请求选择 Copy as cURL (bash)，得到含 Cookie、header 与 `f.req` 载荷的完整请求
3. 在同一出口 IP 下执行这条 curl 即为纯 HTTP 重放；每次只改一个字段再执行，按响应变化确认该字段的作用

每个结论至少包含请求入口、必需 header、载荷位置、响应事件顺序、Cookie 变化、错误状态和实际模型，并附上页面结果、官方网络记录与纯 HTTP 重放结果。

遇到前端更新时，先重新采集首页、模型目录和一条最短文本流，然后只修改已经变化的字段。模型名称、路由 hash、build、动态 token 和账号能力始终从当前账号运行时获取。

## 验收修改

代码格式和静态检查使用：

```powershell
gofmt -w <修改的 Go 文件>
go vet ./...
go build ./cmd/gemini-web2api
```

GitHub Actions 的触发与产物：

- `main` 提交和 Pull Request：构建前端、运行前端检查，并按 `go.mod` 指定的 Go 版本执行 Go 检查
- 推送 `v*` 版本标签或手动运行：先执行同一组检查，再用同一 Go 版本构建上文“桌面版”一节所述的 Windows 包、Linux 与 macOS 命令行包及桌面版便携包
- 标签运行自动创建 Release 并上传这些包，含 `-` 的标签发布为预发布版本
- 普通构建产物保留七天，Release 附件长期保留

提交前在本地运行与 CI 相同的检查：

```powershell
go test ./...
go vet ./...
pnpm -C web lint
pnpm -C web format:check
pnpm -C web typecheck
pnpm -C web test
```

CI 由两个工作流定义：`.github/workflows/checks.yml` 由 Pull Request 与 `main` 提交触发；`.github/workflows/build.yml` 由 `v*` 标签与手动运行触发，经 `uses` 复用 `checks.yml`，检查通过后构建。

| 任务 | 工作流 | 触发 | 作用 |
| --- | --- | --- | --- |
| `web` | `checks.yml` | 全部 | 构建前端 |
| `web-checks` | `checks.yml` | 全部 | 前端 lint、格式、类型检查与单元测试 |
| `checks` | `checks.yml` | 全部 | 按 `go.mod` 指定的 Go 版本并行运行 Go 测试与静态检查 |
| `version` | `build.yml` | 标签与手动 | 解析版本号 |
| `headless` | `build.yml` | 标签与手动 | 按目标并行构建 Linux 与 macOS 命令行包 |
| `desktop-windows` | `build.yml` | 标签与手动 | 在 Linux 上交叉构建 Windows 包 |
| `desktop-macos` | `build.yml` | 标签与手动 | macOS 通用 `.app` 便携包 |
| `desktop-linux` | `build.yml` | 标签与手动 | 在 Ubuntu 22.04 上以 GTK 3 构建 Linux amd64/arm64 便携包 |
| `release` | `build.yml` | `v*` 标签 | 创建 Release 并上传全部包 |
| `docker` | `build.yml` | `v*` 标签 | 按架构在原生 runner 上把 `headless` 的 Linux 可执行文件打进镜像 |
| `docker-manifest` | `build.yml` | `v*` 标签 | 合并两种架构的镜像并推送 `ghcr.io` 标签 |

- **构建产物**：`web` 任务上传的前端产物由其余任务下载到 `internal/webui/dist` 后编译
- **编译缓存**：Go 任务按任务、Go 版本与 `go.sum` 恢复模块与编译缓存；检查任务只在 `main` 上保存，构建任务每次运行都保存
- **Docker 镜像**：`Dockerfile` 的 `release` 阶段复制 CI 构建的 `release/linux-<架构>/gemini-web2api`；本地 `docker build` 使用最后一个阶段，从源码构建前端与可执行文件
- **版本号**：标签构建取标签名，其余构建取提交号前 7 位，经 `-ldflags -X .../internal/app.version` 写入；本地构建未写入时显示 Go 模块版本与提交

功能验收直接运行服务，并按修改范围调用真实入口：

- 协议修改至少验证非流式、流式、取消和一次后续请求
- 认证修改至少验证首次导入、服务重启、Cookie 轮换和固定代理出口
- 适配器修改使用对应官方 SDK 或主流 Coding Agent 完成一轮真实请求

## 提交贡献

Issue 请提供入口协议、模型 ID、HTTP 状态、最短请求和已脱敏的响应形状。涉及账号或地区的问题，请同时说明代理协议、setup 与服务是否使用同一出口。不要上传 Cookie、token、邮箱、完整抓包或绝对路径。

Pull Request 应只处理一个完整能力组，并附上可重复的真实验收命令和结果。工具调用、图片、思考、引用等上游能力先进入 `internal/gemini` 的规范事件，再由适配器分别输出。

二次开发可以直接复用 `internal/gemini` 的 bootstrap、模型目录、请求编码和帧解码，也可以只使用某一个协议适配器。协议原理见 [protocol.md](protocol.md)。
