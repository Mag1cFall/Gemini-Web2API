# Gemini Web 协议参考

Gemini-Web2API 复现 `gemini.google.com` 当前网页请求链，并将响应统一为内部事件后投影到 OpenAI、Claude 和 Gemini API。实现依据位于 `internal/gemini/`，协议入口位于 `internal/adapter/`。

| 项目 | 当前实现 |
| --- | --- |
| 网页入口 | `gemini.google.com/app` |
| 模型目录 | `otAQ7b` RPC 动态发现 |
| 生成接口 | `geminiweb-pa.clients6.google.com/v1/processSession`（WebChannel） |
| 默认会话 | 有思考档位的模型用普通会话并在结束后删除，“自动”与生图用 Temporary Chat |
| 运行依赖 | 完成 setup 后仅需 Go 服务进程 |
| 公开协议 | OpenAI Chat、Completions、Responses、Images、Files、Audio、Videos，Claude Messages 与 Files，Gemini GenerateContent、Files 与 predictLongRunning |

## 1. 架构

```text
Chrome / Cookie Header
        │
        ▼
认证状态 ──► Bootstrap ──► 模型目录 ──► 账号能力池
                                      │
API 请求 ──► 协议适配 ──► Gemini Web ─┤
                                      ▼
API 响应 ◄── 协议投影 ◄── 规范事件 ◄── 流式解码
```

| 层 | 目录 | 职责 |
| --- | --- | --- |
| 认证 | `internal/chromeauth` | Chrome 账号发现、DBSC、Cookie 导入与续签 |
| 状态 | `internal/auth` | 认证文件加载、Cookie 原子写回 |
| 网页协议 | `internal/gemini` | Bootstrap、模型、请求编码、流式解码、媒体上传 |
| 调度 | `internal/balancer` | 模型能力、上下文窗口、请求槽占用、冷却与会话粘连 |
| 适配 | `internal/adapter` | OpenAI、Claude 和 Gemini 请求与事件投影 |

每个账号有 `PER_ACCOUNT_CONCURRENCY` 个请求槽（默认 1），每个槽同一时间只执行一条上游请求链：

- **占用请求槽**：生成请求从上传、发送到流结束；管理端的用量读取；Cookie 轮换与续签。其余请求排队等待
- **让出请求槽**：视频与 Deep Research 的后台轮询阶段；等待上游首事件满 60 秒的生成请求（同一账号同时一个）
- **选号**：没有会话绑定的请求按 `ROUTING_STRATEGY` 选择有空闲请求槽的账号，上下文窗口最大的优先；`round-robin` 按轮询顺序，`fill-first` 优先选择排序靠前的账号；提示词超过所选账号窗口的请求在发送前换用其他账号
- **排队**：可用账号全部占用时排队；模型、会话所在账号与已尝试账号都相同的请求按到达顺序取得请求槽；任一账号空出请求槽、就绪或状态变化时由队首重新选号，跳过排队期间进入冷却或待认证的账号
- **续接**：依赖网页会话续接的请求只等待会话所在账号

## 2. Bootstrap 与模型目录

### 初始化链路

| 顺序 | 请求 | 读取内容 |
| ---: | --- | --- |
| 1 | `GET https://gemini.google.com/app` | `SNlM0e`、`cfb2h`、`FdrFJe`、`TuX5cc`、`oPEP7c` 登录邮箱、上传参数、响应 Cookie |
| 2 | `POST /_/BardChatUi/data/batchexecute?rpcids=otAQ7b` | 当前账号可见模型与思考强度 |
| 3 | `POST ...batchexecute?rpcids=ESY5D` | 账号偏好 |
| 4 | `POST ...batchexecute?rpcids=GPRiHf` | 账号《使用限制政策》警告状态 |
| 5 | `POST ...batchexecute?rpcids=jSf9Qc&source-path=/usage` | 套餐、用量窗口、重置时间 |

- **`GPRiHf`**：正常账号为 `[]`；有警告时 `payload[0][0]` 为签发时间（微秒时间戳），`payload[0][2][0]` 为违规类型码，两者都非零时记为异常标记，只用于日志与管理端账号页的警告提示；访客会话不读取
- **`jSf9Qc`**：Workspace 等不提供用量的账号返回空载荷，经 `ESY5D` 核验已登录后跳过用量，见[套餐与用量](#套餐与用量)

第 1 步按 Chrome 地址栏导航跟随重定向，每一跳带相同的导航请求头，途中的 `Set-Cookie` 一并写回：

| 重定向 | 处理 |
| --- | --- |
| 首页 → `accounts.google.com/ServiceLogin?...&osid=1` → `gemini.google.com/accounts/SetOSID?osidt=...` → `/app?pli=1` | 跟随；`SetOSID` 下发 `gemini.google.com` 的 `OSID` 与 `__Secure-OSID`，没有这两个 Cookie 的会话打开首页时都经过这一往返 |
| 首页 → 同一路径加查询串（如 `/app?hl=en_GB`） | 跟随 |
| `accounts.google.com` → 自身的登录页（`/v3/signin/...`） | 会话失效 |
| `/u/N` 首页 → 不带该前缀的页面 | 该序号的会话已失效 |
| → `www.google.com/sorry` | 人机验证 |

任一步失败的账号在启动时标为不可用，之后重新执行整条链路，连接失败与超时的重试间隔不超过 10 秒，其余错误按 `ACCOUNT_COOLDOWN`，成功后加入调度并开始轮换 Cookie。

### 多账号 Cookie

浏览器登录多个 Google 账号时，Cookie 中的会话按登录顺序编号，官网以路径前缀 `/u/N` 访问第 `N` 个账号，不带前缀时为第 0 个。`/u/N` 首页重定向到 `/u/0` 表示该序号的会话已失效。账号状态 `authUser` 为 `N` 时，服务按官网 `/u/N` 页面的请求发送：

| 请求 | 默认账号 | 第 N 个账号 |
| --- | --- | --- |
| 首页 | `/app` | `/u/N/app` |
| batchexecute、ProcessFile | `/_/BardChatUi/...` | `/u/N/_/BardChatUi/...` |
| 生成会话 `$httpHeaders` | `X-Goog-AuthUser:0` | `X-Goog-AuthUser:N` |
| batchexecute `source-path` | `/app`、`/usage` | `/u/N/app`、`/u/N/usage` |
| 附件上传开始 | `push.clients6.google.com/upload/` | `push.clients6.google.com/upload/?authuser=N` |

`Referer` 都为 `https://gemini.google.com/`，`gemini.google.com` 请求不带 `x-goog-authuser`；上传完成请求使用开始响应 `x-goog-upload-url` 给出的地址。首页 `oPEP7c` 为当前路径下的登录邮箱，服务在账号就绪日志中输出。

### 访客会话

服务启动时另建一个不带 Cookie 的访客会话，账号池中的 ID 为 `guest`。

- **初始化**：按官网未登录页面执行初始化链路的前两步，首页没有 `SNlM0e`；模型目录只有一行 `Auto`（mode `6`），目录形态见[动态模型字段](#动态模型字段)；不读取偏好、警告状态与用量；之后每 10 分钟重读首页与模型目录
- **能力**：官网访客页按首页 `Lz8rbb` 登录标志禁用全部输入框工具与上传入口，访客会话只公开对话模型；输入窗口按免费层 32K tokens 计算
- **附件**：带附件的请求在只有访客会话可调度时返回 503；续接访客会话的请求带附件且有可调度的账号时，按历史续接与 `previous_response_id` 续接的请求在账号上新建会话发送完整历史
- **调度**：先在账号中选择，没有可调度的账号时才使用访客会话；`/readyz` 与管理端在只有访客会话就绪时也报告服务可用，访客会话不计入账号数与官网用量

| 项 | 登录会话 | 访客会话 |
| --- | --- | --- |
| 表单 | `f.req=...&at=SNlM0e&` | `f.req=...&` |
| 扩展头第 8 槽 | `[4,33,22,5,6,8,16,19,20,38]` | `[4,33,22,6,16,19,20,38]` |
| Temporary Chat | 由 `GEMINI_SAVE_HISTORY` 与模型决定 | 不使用 |
| `inner[67]` | 模型目录 `payload[21]` 有 Personal Intelligence 时普通会话为 `1`、Temporary Chat 为 `0` | `null` |
| `inner[80]`、扩展头第 15 槽 | 思考强度编号 | 模型没有思考档位时为 `null` |

### Bootstrap 原始字段

首页解析以下形态：

| 运行参数 | 接受的首页形态 |
| --- | --- |
| `SNlM0e` | `"SNlM0e":"..."`，访客首页没有 |
| `bl` | `"cfb2h":"..."` |
| `f.sid` | `"FdrFJe":"..."`、`"f.sid":"..."` |
| 界面语言 | `"TuX5cc":"..."`，取自账号语言设置，与请求的 `Accept-Language` 无关 |
| 上传端点 | `"h1eoVe":"..."` |
| 上传 `push-id` | `"qKIAYe":"..."` |
| 上传 `x-client-pctx` | `"Ylro7b":"..."` |
| 上传条款有效期 | 实验 `"45725082":秒数`，当前为 15552000（180 天） |
| 服务条款同意令牌 | `"thykhd":"..."`，每次加载首页都不同 |
| 生成会话 `X-Goog-Api-Key` | `"d2zJAe":"..."` |
| 生成会话 `X-Server-Token` | `"PI9WOb":"..."` |
| Clearcut 实验令牌 | `"TSDtV":"{\"token\":\"...\"}"`，每次加载首页刷新 |
| Clearcut 产品标识 | `"S6lZl":数字` |
| GA4 账号匿名标识 | `"eVVd6e":"..."` |
| WIZ 脚本键 | 脚本 URL 中 `k=boq-gemini-web-uiserver.BardChatUi.<语言>.<哈希>.2018.O` |
| OneGoogleBar 配置 | 首页配置数组中的 `(国家码,语言,构建号,实验 ID 列表,事件 ID)` |

各值是首页脚本中的 JS 字符串，`\uXXXX` 转义还原后使用，例如 `PI9WOb` 末尾的 `\u003d\u003d` 为 `==`。

各 RPC 使用同一种 BatchExecute 信封，`REQUEST` 为下表请求的 JSON 字符串：

```json
[[["RPC_ID","REQUEST",null,"generic"]]]
```

| RPC | `rpcids` | `source-path` | `hl` | `x-goog-ext-73010989-jspb` | 请求 |
| --- | --- | --- | --- | --- | --- |
| 模型目录 | `otAQ7b` | `/app` | `en` | `[]` | `[1]` |
| 账号语言的模型目录 | `otAQ7b` | `/app` | 账号界面语言 | `[]` | `[1]`，账号界面语言不是 `en` 且目录中有核对型号名的模型时，在 `en` 目录之后读取，只取各 mode 与变体键的型号名 |
| 读取账号偏好 | `ESY5D` | `/app` | 账号界面语言 | `[0]` | `[null,[字段号...]]`，字段号为官网首页请求的 188 个 |
| 写入账号偏好 | `L5adhe` | `/app` | 账号界面语言 | `[0]` | `[偏好消息,null,[写入的字段号]]` |
| 官网用量 | `jSf9Qc` | `/usage` | 账号界面语言 | `[0]` | `[]` |
| 服务条款版本 | `F6qrid` | `/app` | 账号界面语言 | `[0]` | `[]`，响应 `payload[0]` 为条款版本 |
| 服务条款同意 | `UVb0T` | `/app` | 账号界面语言 | `[0]` | 账号条款为 `[条款版本,界面语言,thykhd]`；Task 首次使用为 `[0,界面语言,thykhd,null×10,12,null,null,2]` |
| 读取会话轮次 | `hNvQHb` | `/app/<CID 去掉 c_>` | 账号界面语言 | `[0]` | `["c_CID",10,null,1,[0],[4],null,1]` |
| 删除网页会话 | `GzXR5e` | `/app` | 账号界面语言 | `[0]` | `["c_CID"]` |
| 读取会话关联任务 | `qWymEb` | `/app` | 账号界面语言 | `[0]` | `["c_CID",[1,null,0,1]]`，响应 `payload[0][i][0]` 为关联异步任务 ID |
| 删除会话关联任务 | `Q4Gw3c` | `/app` | 账号界面语言 | `[0]` | `[null,["TASK_ID"]]`，仅当 `qWymEb` 返回非空任务列表时逐条发送 |
| 下载原图 | `c8o8Fe` | `/app` | 账号界面语言 | `[0]` | 见「图片生成」 |
| 停止回答 | `NkpXw` | `/app` | 账号界面语言 | `[0]` | `[["c_CID","r_RID"],["CONTROL"]]`，`CONTROL` 取自生成流首帧 `payload[20][0]` |
| Gem 列表 | `CNgdBe` | `/app` | 账号界面语言 | `[0]` | `[类型,[界面语言],0]`，页面加载时依次请求类型 `2`（账号自建）与 `1`，Gems 管理页请求类型 `2`、`3`（Google 预置）与 `6` |
| 回答回执 | `PCck7e` | `/app` | 账号界面语言 | `[0]` | `["r_RID"]`，收到生成流首帧的响应 ID 后异步发送 |

- **查询参数**：按 `rpcids`、`source-path`、`bl`、`f.sid`、`hl`、递增 `_reqid`、`rt=c` 的顺序发送；模型目录固定用 `hl=en` 请求，模型 ID 不随账号界面语言变化
- **表单**：按 `f.req=...&at=SNlM0e&` 的顺序与 `encodeURIComponent` 编码发送，末尾带 `&`，访客会话没有 `at`；`f.req` 各层 JSON 与页面 `JSON.stringify` 相同，`<`、`>`、`&` 保持原样

各 RPC 共用的扩展 header `x-goog-ext-525001261-jspb` 为：

```json
[1,null,null,null,null,null,"LANG",null,[4,33,22,5,6,8,16,19,20,38],null,null,null,null,null,MODE,LEVEL,"CLIENT_UUID",["BL"],null,null,null,null,null,null,VARIANT,null,null,"IANA_TIMEZONE"]
```

- **`MODE`、`LEVEL`**：页面加载阶段的模型目录与偏好读取写 `null`；选定模型后发出的 RPC（例如上传条款确认）写当前模型 mode 与思考强度；账号条款的 `F6qrid` 与 `UVb0T` 写目录默认模型的 mode，`LEVEL` 为 `null`
- **`LANG`**：首页 `TuX5cc` 的界面语言
- **第 18 至 26 槽**：没有计时槽，除第 24 槽外都为 `null`；第 24 槽 `VARIANT` 在选中策略变体模型后为变体键，其余为 `null`
- **第 27 槽**：本机 IANA 时区名，取法见[关键 header](#关键-header)
- **会话内请求头**：`c8o8Fe` 第 7 槽为 Temporary Chat 状态（`1` 或 `0`），第 8 槽功能编号重复两遍，第 4、11 槽为 `null`

响应记录形态为：

```json
["wrb.fr","RPC_ID","JSON_STRING_ENCODED_PAYLOAD"]
```

### 动态模型字段

| 字段 | 用途 |
| --- | --- |
| `hash` | 模型选择 header 与响应真实模型校验；策略变体模型为变体键 |
| `displayName` | 型号名，公开名称与模型 ID 来源 |
| `description` | 官网菜单的用途说明，作为 `/v1/models` 描述 |
| `mode` | 生成请求模型模式 |
| `variant` | 策略中与其他模型共用 mode 的模型的变体键 |
| `default` | 单账号官网默认聊天模型 |
| `thinkingLevels` | Chat 模式下可选的思考强度 |
| `position` | 位置键：Chat 模型为 `chat/<mode>`，策略变体为 `chat/<mode>/<变体键>`，Task 为 `task/...`，官网工具为 `tool/<功能编号>`；官网改名时不变 |

公开模型 ID 由型号名规范化得到，例如 `4 Hydrogen` 生成 `gemini-4-hydrogen`、`4 Carbon` 生成 `gemini-4-carbon`；官网菜单的用途说明（如 Adapts to your needs、Deeper analysis）只作为 `description`。官网更新显示名后，读取的新目录直接生成对应 ID；各账号可以同时处于不同模型版本。

账号每次读完目录（启动、重读与访客会话重读）都与该账号上次同层级的目录按位置键比较，记录改名：

- **记一条改名**：同一位置上模型 hash 不变、ID 由 A 变为 B，且 A 不在新目录、B 不在旧目录时，记一条改名 A → B，如 `gemini-3.8-flash` → `gemini-4-hydrogen`；已有指向 A 的改名改指 B
- **不改记录**：A 与 B 已改名到同一个当前 ID（含 B 已记为改名到 A 的名称交替）；ID 仍在新目录中；同位置换成不同 hash 的模型；旧目录缺少 hash
- **同一模型的名字**：改名记录两端，以及各账号最近一次目录中层级、位置与 hash 都相同的 ID，算作同一模型的名字。官网分批推送改名、或改名后才导入账号时，没有同一账号的前后对比也能互相解析；这类跨账号证据不决定新旧方向，不写改名记录，响应中的模型名仍是请求的名字
- **下架**：同一位置名字与 hash 都变时不算同一模型，原 ID 按目录中没有的模型处理（见下表）
- **保存**：各账号最近一次读取的目录（层级、位置键、ID 与 hash、上锁的升级项）与改名记录（`old`、`current`）保存在 `data/requests.db` 的 `model_catalogs`、`model_renames` 表

模型名按以下顺序解析：

1. 去掉首尾空白、`models/` 或 `google/` 前缀、`[1m]` 后缀与思考后缀，按 `MODEL_MAPPING` 映射
2. 映射前或映射后的 ID 已在设置中关闭（见下方 `HIDDEN_MODELS`）时返回 `403`，写明已在设置中关闭
3. 在账号当前目录中按公开 ID、显示名称或 hash 查找，找不到时依次查找同一模型的其他名字；`gemini-default` 取该账号的官网默认模型
4. 都没有时：某账号目录中该模型为上锁的升级项，或它只出现在其他层级账号保存的目录中，返回 `403`，写明所需层级与当前账号的层级；否则按下表处理

`HIDDEN_MODELS` 是不在 API 中开放的模型名单：

- **默认值**：`gemini-canvas,gemini-guided-learning,predefined-gems`；`predefined-gems` 表示 `CNgdBe` 类型 3 的全部 Google 预置 Gem；账号自建 Gem、其余模型与上游新增的模型默认开放；设为空值表示全部开放
- **范围**：隐藏的模型不出现在 `/v1/models` 与 `/v1beta/models`；`MODEL_MAPPING` 别名与改名前的旧 ID 跟随目标模型隐藏
- **设置**：管理端模型页逐个模型切换开放状态，即时写回 `.env` 并生效

`/v1/models` 另列出 `gemini-default` 与同一模型的其他名字，以 `alias_of` 写明目录中的 ID，账号数与上下文窗口按同一模型汇总；`MODEL_ACCOUNTS` 与 `FIRST_EVENT_HEDGE_MODELS` 按当前 ID 匹配，请求用量按当前 ID 的单价计价。模型是否存在按全部账号与访客会话已读取的目录判断：

| 情况 | 模型列表 | 生成请求 |
| --- | --- | --- |
| 还没有任何目录（启动初始化中） | `503`，说明目录尚未就绪 | `503` |
| 已读取的目录都没有该模型，有账号尚未读取目录 | 正常返回 | `503`，列出这些账号的状态 |
| 全部账号都已读取目录，都没有该模型 | 正常返回 | `404 model_not_found` |
| 只有未就绪账号的目录有该模型 | 正常返回 | `503`，列出各账号的状态 |
| 支持该模型的账号全部冷却 | 正常返回 | 最早恢复在 1 分钟内时排队等待，否则 `429` 与 `Retry-After`；`429`、`503` 的 `Retry-After` 为最早恢复时刻减去 1 分钟（至少 1 秒），按它重试的请求排队到恢复 |

模型行位于 `payload[15]`。解析器只赋予以下槽位语义，其他槽位保留为官网原始数据：

| 行槽位 | 解析结果 |
| ---: | --- |
| `0` | 模型 hash |
| `1` | 短名，例如 `Neon`、`Carbon`、`Auto` |
| `11` | 菜单标题 |
| `12` | 菜单副标题 |
| `17` | 模型 mode |
| `19` | 菜单标题回退 |

标题与副标题中含短名的一项是型号名，另一项是用途说明；副标题不含短名时标题是型号名。型号名与用途说明都随 `hl` 变化（如繁中目录的 Helium 为 `氦`、用途说明为 `全天候貼心協助`），模型 ID 取 `hl=en` 目录的型号名；生成流回报的是账号界面语言下的型号名。

账号默认模型是 mode 等于 `payload[0]` 的行；没有行匹配时取第一行。行槽 `7`、`15` 为界面上的 New 标记，`8`、`16` 为对应模型代号。

`payload[24]` 为模型策略 `[策略名,[项...]]`，每项为 `[HEADER, LEVELS, TASK, [SURFACE]]`。`HEADER` 的槽位：

| 槽位 | 内容 |
| ---: | --- |
| `1` | 模型 mode |
| `3` | 变体键，与其他模型共用 mode 时出现 |
| `4` | 短名 |
| `5` | 菜单副标题 |
| `12` | 菜单标题 |
| `14` | 升级入口 `[1,"<模型 ID>"]`：账号层级不含该模型，官网点击后弹出升级对话框 |

`SURFACE` 为 `1`（Chat）或 `2`（Task），没有 `SURFACE` 的项不对应界面。模型行之外，Chat 策略中带变体键、不是升级入口的项也是模型：型号名与说明按上述规则取自 `HEADER` 的短名、标题与副标题，hash 记为变体键，mode 与同 mode 的模型行相同。服务向这类模型发请求时，生成请求头第 4 槽与各请求头第 24 槽写变体键。多个账号的同一公开 ID 合并时，保留思考强度更多的一项。

Ultra 账号目录形态为（界面语言为繁体中文时的现场；能力数字数组记为 `CAPS`，模型 hash 列表记为 `HASHES`，选项正文省略）：

```jsonc
payload[0] = 1
payload[15] = [
  ["1d44b34bcaa1c04d","自動","根據需求調整回覆",CAPS,2,null,HASHES,false,"",1,"自動","自動","根據需求調整回覆",null,null,false,"",6,[ICON,true],"自動"],
  ["56fdd199312815e2","4 Hydrogen","4 Hydrogen",CAPS,2,null,HASHES,false,"",20,"4 Hydrogen","全天候貼心協助","4 Hydrogen",null,null,false,"",1,[ICON,true],"4 Hydrogen"],
  ["797f3d0293f288ad","Neon","4 Neon",CAPS,2,null,HASHES,true,"Neon4p0",4,"Neon","深入分析","4 Neon",null,null,true,"Neon4p0",3,[ICON,true],"4 Neon"],
  ["95a4c0abcba24364","Carbon","4 Carbon",CAPS,2,null,null,false,"",4,"Carbon","程式編寫與複雜任務","4 Carbon",null,null,false,"",8,[ICON,true],"4 Carbon"]
]
payload[24] = ["neon_launch_ultra_mode_quota_ultra_policy",[
  [["",6,false,null,"自動","根據需求調整回覆",null,false,null,null,false,null,"自動",CAPS,null,1],null,1,[1]],
  [["",1,false,null,"4 Hydrogen","4 Hydrogen","4 Hydrogen",false,null,null,false,null,"全天候貼心協助",CAPS,null,2,"思考程度"],[[1,...],[4,...],[2,...]],null,[1]],
  [["",1,false,null,"4 Hydrogen","4 Hydrogen","4 Hydrogen",false,null,null,false,null,"全天候貼心協助",CAPS,null,1],[[1,...]],1,[2]],
  [["",3,false,null,"Neon","4 Neon",null,false,null,null,false,null,"深入分析",CAPS,null,2,"思考程度"],[[1,...],[4,...],[2,...]],null,[1]],
  [["",3,false,null,"Neon","4 Neon",null,false,null,null,false,null,"深入分析",CAPS,null,1],[[1,...]],1,[2]],
  [["",8,false,null,"Carbon","4 Carbon",null,false,null,null,false,null,"程式編寫與複雜任務",CAPS,null,2,"思考程度"],[[1,...],[4,...],[2,...]],null,[1]],
  [["",8,false,null,"Carbon","4 Carbon",null,false,null,null,false,null,"程式編寫與複雜任務",CAPS,null,1],[[1,...]],1,[2]]
]]
```

服务以英文读取目录，该目录公开 `gemini-auto`、`gemini-4-hydrogen`（默认）、`gemini-4-neon`、`gemini-4-carbon` 与 `gemini-4-hydrogen-task`、`gemini-4-neon-task`、`gemini-4-carbon-task`。

免费账号目录只有一行 `cf41b0e0dd7d53e5`（mode `6`，标题 `Auto`、副标题 `Adapts to your needs`），公开 ID 为 `gemini-auto`；策略 `launch_free_policy` 中 4 Hydrogen、4 Neon 与 4 Carbon 的 Chat 项都带升级入口（如 `[1,"gemini-4-neon"]`），不进入目录。访客目录同样只有一行 `cf41b0e0dd7d53e5`（mode `6`，`Auto`），策略 `neon_launch_signed_out_policy` 各项没有 `SURFACE`。

`payload[14]` 为账号状态码，正常的登录账号为 `null`（即 `1000`），访客会话为 `1016`。登录账号的状态码在初始化与重读时按下表处理：

| 状态码 | 含义 | 处理 |
| ---: | --- | --- |
| `1016` | 会话失效 | 初始化时按会话失效续签并重新初始化，续签不可用时账号待认证；重读时账号待认证，下一轮 Cookie 轮换经 `ListAccounts` 续签 |
| `1014` | 访问暂时受限 | 账号不可用，原因中写明官网处理入口（该账号的 Gemini 首页 `https://gemini.google.com[/u/N]/app`）；初始化时按间隔重试，重读时在下一轮 Cookie 轮换再读 |
| `1021` | 账号访问被拒绝 | 同上 |
| `1033` | 账号未通过信任校验 | 同 `1014` |
| `1040`、`1042` | 需要同意最新的服务条款 | 按官网前端以 `F6qrid` 读取条款版本（读取失败时为 `0`），以 `UVb0T` 发送条款版本、界面语言与首页 `thykhd`，再重读模型目录；仍为该状态时同 `1014` |
| `1054`、`1057` | 家长或监护人阻止访问或需要批准 | 同 `1014` |
| `1060` | 所在国家或地区不支持 | 同 `1014` |

### 工具条目

官网输入框工具菜单写死在页面脚本中，账号可用的工具由 `payload[17]` 的账号能力号决定。目录为下列工具生成独立公开 ID，协调模型取账号默认模型，与在官网模型选择器选中默认模型后再选工具发送一致：

| 公开 ID | 官网工具 | featureMode | 能力号 |
| --- | --- | ---: | ---: |
| `gemini-3.1-flash-image` | Create image | `14` | `82` |
| `gemini-gif` | Create image（GIF，选项 `64`） | `14` | `82` |
| `gemini-video-gif` | Create video（GIF，选项 `66`） | `11` | `71`、`140` |
| `gemini-video` | Create video | `11` | `71`、`140` |
| `gemini-music` | Create music | `21` | `139` |
| `gemini-canvas` | Canvas | `2` | `51` |
| `gemini-deep-research` | Deep Research | `1` | `50` |
| `gemini-guided-learning` | Guided Learning | `24` | `117` |

`payload[24]` 中界面号为 `2` 的策略行是 Task 模式可选的模型与思考强度（Ultra 账号为 4 Hydrogen、4 Neon 与 4 Carbon，只有编号 `1`）。目录为这些模型生成 `<模型 ID>-task`，按 mode 与变体键对应 Chat 模型，生成请求写 featureMode `40`。

账号初始化时按官网页面加载顺序以 `CNgdBe` 读取类型 `2` 与 `1` 的 Gem 列表，再读取 Gems 管理页的类型 `3`（Google 预置 Gem，如 `gem-chess-champ`、`gem-coding-partner`）：

- **公开 ID**：每个 Gem 生成 `gem-<Gem ID>`，同一 Gem 出现在多个列表中时只按第一次出现生成一个模型；只出现在类型 3 列表中的 Gem 默认隐藏（见 `HIDDEN_MODELS`）
- **模型内容**：显示名称与说明取 Gem 行 `[ID,[名称,说明],[指令]]`，协调模型取账号默认模型，生成请求在 `inner[19]` 写 Gem ID
- **迁移与读取失败**：`CNgdBe` 列表迁移状态（`payload[4][0]` 为 `4` MIGRATED 或 `5` RETIRED）或单条 Gem 状态（`row[1][16][0]` 为 `3` MIGRATED、`4` RETIRED，自建 Gem 含 `2` READ_ONLY）表明官网已不能用该 Gem 对话，对应条目不加入目录；重读时 Gem 列表读取失败（如 `CNgdBe` 返回 1096“无法加载对话”）沿用上次目录中的 Gem，首次初始化就失败的账号不提供 Gem，其余模型照常可用

Task、Deep Research、音乐与 GIF 动图只在普通会话中提供，视频与 GIF 成品在生成流结束后从会话读取；这几类请求在 `GEMINI_SAVE_HISTORY=false` 时也使用普通会话，并在生成结束后从账号历史删除，见 [Task](#task) 的“不保存历史时的清理”。

`payload[19]` 是工具选项组。组槽 `0` 为 featureMode，`1` 为能力号门槛，`2` 为组类型（`1` 普通选项、`2` Sources、`3` Files），`3` 为组名，`7` 为选项；选项槽 `0` 为选项 ID，`2` 为默认选中，`3` 为显示名称。Ultra/Pro 账号的选项组为：

| featureMode | 组 | 能力号 | 选项 |
| ---: | --- | ---: | --- |
| `1` | Sources | `124` | `1` Search（默认）、`3` Gmail、`4` Drive、`12` Chat |
| `1` | Files | `133` | 会话内文件选择（空选项表） |
| `14` | Aspect ratio | `248` | `61` 1:1、`59` 9:16、`60` 3:4、`62` 4:3、`63` 16:9 |
| `14` | Count | `248` | `70`–`79` 对应 `1 image` 至 `10 images` |
| `14` | Format | `247` | `65` Image、`64` GIF |
| `11` | Duration（Ultra 账号） | `185` | `13` 10 seconds（默认）、`14` 15 seconds |
| `11` | Aspect ratio | `185` | `16` Landscape (16:9)（默认）、`17` Portrait (9:16) |
| `11` | Format | `246` | `67` Video、`66` GIF |
| `21` | Length、Vocals、Genre | `230` | `Length`（`42` Short、`43` Standard）、`Vocals`（`69` Custom、`27` Vocals on、`26` Instrumental）与 `Genre` 各曲风 |

生成请求按所选工具的选项组写入选项：

- **`inner[55]`**：`[[选项 ID,...]]`，即一条消息中所选工具各组默认项的 ID；Sources 组的选中项另以 `[[[[[选项 ID,...]]]]]` 写入 `inner[54]`
- **宽高比**：请求指定宽高比时，Aspect ratio 组取比例最接近的一项；OpenAI Images 的 `size`、Responses `image_generation` 工具的 `size` 与 Gemini `generationConfig.imageConfig.aspectRatio` 都按此映射
- **Create image 的比例标签**：另在 `inner[0]` 下标 9 写入 `[null×6,[null,[null,"<选项标签>"]]]`，例如 9:16 为 `[null×6,[null,[null,"9:16"]]]`；请求的比例为 2:3、21:9、1:8 或 8:1 时这里写请求的比例，上游按该比例生成

### 思考强度

`payload[24][1]` 的每一项为 `[HEADER, LEVELS, TASK, [SURFACE]]`：`HEADER[1]` 为模型 mode，`HEADER[3]` 为变体键，`SURFACE` 为 `1`（Chat）或 `2`（Task）。服务按 mode 与变体键读取 Chat 项：

| 强度 | 协议编号 |
| --- | ---: |
| Low | `1` |
| Medium | `4` |
| High | `2` |
| Standard（Task） | `1` |

请求的强度不在模型列表中时，取不高于请求的最强一档；没有这样的档位时取最弱一档。所选编号写入模型 header 第 15 槽与 `inner[80]`。

### 账号偏好

`ESY5D` 响应 `payload[0]` 是偏好消息：字段号 `n` 位于数组下标 `n-1`，超出数组的字段位于末尾稀疏对象，键为字段号。服务使用的字段：

| 字段 | 内容 | 用途 |
| ---: | --- | --- |
| `25` | 布尔 | `inner[41]`：真为 `[1]`，否则 `[2]` |
| `145` | 最近一次同意上传条款的 Unix 秒数 | 上传前判断条款确认是否过期 |
| `100` | 模型选择器当前选中模型的 hash（策略变体模型为变体键），官网页面打开时预选该模型 | 新会话 `inner[96]` 的上一轮模型 |
| `222` | 布尔，已完成 Task 首次使用确认 | 首次发送 Task 前写入 |
| `261` | 布尔 | `inner[91]`：真为 `1`，否则 `0` |

服务的全局 `default` 按当前 ready 账号的官网默认票数、模型覆盖账号数、公开 ID 字典序生成。各模型的账号覆盖数由 `available_account_count` 返回。

### 上下文窗口

| 套餐 | 输入窗口 |
| --- | ---: |
| Free | 32,768 |
| AI Plus | 131,072 |
| AI Pro / Ultra | 1,048,576 |

- **套餐来源**：账号的窗口按 `jSf9Qc` 返回的套餐取；没有用量数据的账号按模型目录推导的层级取，见[套餐与用量](#套餐与用量)；套餐未知时不在本地检查窗口
- **路由**：模型目录公开可用输入窗口范围；单次请求按实际账号窗口路由，窗口足够的账号失败时返回该账号的错误，全部账号窗口都不足时返回窗口错误
- **超长提示词**：官网输入框在高级模式下最多保留 1,000,000 个字符；上游按字符计数，对超过约 1,000,000 个字符的提示词返回没有候选的生成流。提示词超过 1,000,000 个字符时，服务把完整提示词作为 `message.txt`（`text/plain`）附件上传，生成请求的 `inner[0][0]` 只写读取该附件作答的指引；访客会话不能上传附件，这类请求落到访客会话时返回 503“访客会话不能上传附件，需要可用的登录账号”

### 套餐与用量

消费者账号由 `jSf9Qc` 返回套餐级别与用量窗口。Google Workspace（Dasher）等不提供 `/usage` 用量数据的账号在官网不发 `jSf9Qc`，调用时返回空载荷或状态 7。服务同时按官网前端规则，从模型目录 `otAQ7b` 的 `payload[16]`（账号标记列表）与 `payload[17]`（能力编号列表）推导账号层级与企业层级：

| 条件（按顺序取第一条） | 层级编号 |
| --- | ---: |
| 标记含 `16`，或能力含 `106` | `3`（Ultra） |
| 能力含 `198` | `6`（Ultra） |
| 标记含 `8`，或能力含 `19` | `2`（Pro） |
| 能力含 `115` | `4`（Plus） |
| 其余 | `1`（Free） |

- **企业与 Workspace**：标记含 `21`、`22` 时企业层级为 `1`、`2`，层级编号为 `1` 的企业账号按 Pro 计；标记含 `3` 为 Workspace
- **用量为空**：`jSf9Qc` 没有载荷（空载荷、状态 7 或没有该记录，不含非 7 的帧内错误状态）时，服务用当前 Cookie 发一次 `ESY5D` 核验会话。`ESY5D` 成功时视为账号不提供用量，跳过用量并清除旧缓存，导入、就绪与用量刷新照常完成，层级与上下文窗口取 `otAQ7b` 推导的结果；`ESY5D` 报未登录（如状态 7）时按会话失效续签，没有续签材料时账号待认证
- **模型头**：企业账号（层级编号不是 `3`、`6`）把企业层级写入下标 12（字段 13），下标 11 为 `null`；其余账号把层级编号写入下标 11（字段 12），与官网一致

`jSf9Qc` 的核心形态为：

```text
payload = [
  TIER_CODE,
  [
    [REMAINING, USED_RATIO, 1, [[UNIX_SECONDS, NANOS]], ...],
    [REMAINING, USED_RATIO, 2, [[UNIX_SECONDS, NANOS]], ...],
    [REMAINING_CREDITS, null, 3, ...]
  ],
  USE_OVERAGE_AI_CREDITS,
  [[SMART_MODEL_SELECTION]]
]
```

| 值 | 语义 |
| --- | --- |
| `kind=1` | 五小时用量窗口 |
| `kind=2` | 周用量窗口 |
| `kind=3` | 剩余 AI credits |
| `tier=1` | Free |
| `tier=2` | Pro |
| `tier=3/6` | Ultra |
| `tier=4` | Plus |

- `USED_RATIO` 为已用比例，页面乘 100 取整显示；`payload[1]` 为 `null` 或省略时按零个用量窗口解析并保留套餐与超额开关；`payload[3]` 为免费账号的“自动选取模型”设置
- 官网用量页在设置菜单的 “Usage limits” 入口内路由，发出 `jSf9Qc`；部分账号的 `/usage` 是服务端渲染页面，用量写在页面内嵌的 `getUsageInfo` 中，这些账号的 `jSf9Qc` 返回同样的数据

## 3. 认证与账号身份

### 导入方式

| 方式 | 输入 | 可自动续签 | 适用场景 |
| --- | --- | --- | --- |
| Chrome setup | Chrome Profile 中的一个 Google 账号 | 是 | Windows 日常运行 |
| 指纹浏览器导入 | 开启远程调试端口的 Chromium（CDP）或 Firefox（WebDriver BiDi）浏览器，仅读取 Google 的 Cookie | 否 | 指纹浏览器、远程调试浏览器直接导入 |
| Cookie 导入 | Cookie Header、Playwright `storage-state.json`、浏览器导出 JSON、Netscape `cookies.txt` 或开发者工具表格 | 否 | 快速导入、异机短期运行、会话迁移 |

同一 Profile 登录多个 Google 账号时，setup 逐个列出，选中的账号单独经 OAuthMultilogin 签发只含它自己的 Cookie。Cookie 来自登录多个账号的浏览器时，账号序号为官网地址 `gemini.google.com/u/N/app` 中的 `N`，服务按 [多账号 Cookie](#多账号-cookie) 访问该账号。`setup --cookie`、`setup --cookie-file` 与 `setup --cdp` 省略 `--id` 时在验证通过后按首页 `oPEP7c` 邮箱自动生成账号 ID。

- **补齐 `OSID`**：Cookie 含 `accounts.google.com` 的登录 Cookie（`LSID`、`__Host-1PLSID` 或 `__Host-3PLSID`）时，即使没有 `gemini.google.com` 的 `OSID`、`__Secure-OSID`，打开 `/app` 时也会经 `ServiceLogin -> SetOSID` 自动签发并写回，Playwright `storage-state.json` 通常属于这种情况
- **缺少 Cookie 的提示**：官网按未登录拒绝导入时，导入错误列出 Cookie 中缺少的 `OSID`、`__Secure-OSID`（含 `accounts.google.com` 登录 Cookie 时不检查这两项）与 `__Secure-1PSIDTS`，并提示复制完整 Cookie；只认发往 `gemini.google.com` 或 `.google.com` 的同名 Cookie

**同一份 Cookie 只能由一个服务使用：**

- 非 DBSC 登录会话在服务内每 10 分钟经 `RotateCookies` 轮换 `__Secure-1PSIDTS`；同一份登录会话 Cookie 同时在另一个运行中的服务使用且不同步写回时，两轮轮换（约 10 分钟）后另一方的旧副本被 Google 退出登录
- DBSC 会话只导入 Cookie（不含 OAuth 与设备密钥）时约 2 小时后失效

### Chrome DBSC 链路

```text
Local State ──► App-Bound 主密钥
Web Data   ──► v20 refresh token + wrapped binding key（可为空）
Preferences ─► Accept-Language
                       │
                       ├─ 有 binding key
                       │    ▼
                       │  OAuthMultilogin challenge
                       │    │ ES256 设备绑定断言
                       │    ▼
                       │  OAuthMultilogin directed response
                       │    │ 逐个 HPKE 解密 cookies[].value
                       │    ▼
                       └─ 没有 binding key：MultiBearer 头的 OAuthMultilogin 返回明文 Cookie
                       ▼
完整 Google Cookie
```

| 状态字段 | 内容 |
| --- | --- |
| `cookies` | 完整 Cookie、域、路径、到期时间与属性 |
| `geminiWeb2api.id` | 本地账号标识 |
| `proxy` | 账号固定出口，`direct` 为直连 |
| `language` | 请求的 `Accept-Language` |
| `oauth` | Gaia ID、refresh token、wrapped binding key（可为空） |
| `boundSession` | OAuthMultilogin 响应 `device_bound_session_info` 中 `GOOGLE_COM` 的设备绑定会话：会话 ID（`sidts_session`）、刷新地址与绑定 Cookie 名 |

### Chrome 本地材料

| 来源 | 原始字段 |
| --- | --- |
| `Local State` | `profile.info_cache`、`os_crypt.app_bound_encrypted_key` |
| Profile `Preferences` | `account_info[].gaia`、`account_info[].email`：Profile 中登录的全部账号 |
| Profile `Web Data` | `SELECT service, encrypted_token, binding_key FROM token_service WHERE service LIKE 'AccountId-%'` |
| Profile `Preferences` | `intl.accept_languages`，回退 `intl.selected_languages`；按 Chrome 规则在地区语言后补基础语言、q 值从 0.9 起逐项减 0.1（最低 0.1），得到 `Accept-Language` |

- **读取**：Chrome 运行期间以排他锁打开 `Web Data`，程序把每个 Profile 的 `Web Data` 与 `Web Data-wal` 复制到临时目录后只读打开，读取后删除副本
- **账号行**：`token_service` 每个登录账号一行，`service` 形态为 `AccountId-GAIA_ID`
- **不可导入**：`account_info` 中没有对应行的账号；`Web Data` 读取失败的 Profile 中的账号（列为读取失败）；refresh token 不以 `v20` 开头的账号需要在 Chrome 重新登录后导入

refresh token 密文形态为：

```text
"v20" || NONCE_12_BYTES || AES_256_GCM_CIPHERTEXT_AND_TAG
```

AES-GCM 使用 32 字节 App-Bound 主密钥和空 AAD。解密结果必须为 103 字节并以 `1//0` 开头。`app_bound_encrypted_key` 解码后的形态为：

```text
"APPB" || CHROME_IELEVATOR_CIPHERTEXT
```

实现启动本机 Chrome 的隐藏独立进程，向该进程载入 helper，通过 Chrome `IElevator::DecryptData` 取得 32 字节主密钥。现有 Chrome 进程与 Profile 不参与自动化操作。

### OAuthMultilogin 实现

```http
POST /oauth/multilogin?source=ChromiumAccountReconcilorDice&reuseCookies=0
Host: accounts.google.com
Authorization: MultiOAuth BASE64URL_PROTOBUF
Authorization: MultiBearer REFRESH_TOKEN:GAIA_ID
Content-Type: application/x-www-form-urlencoded
Sec-Fetch-Site: none
Sec-Fetch-Mode: no-cors
Sec-Fetch-Dest: empty
User-Agent: 账号所绑 Chrome 版本的 User-Agent
Accept-Encoding: gzip, deflate, br, zstd
Accept-Language: 认证状态的 language
Priority: u=4, i
Content-Length: 1
```

请求头顺序、TLS 与 HTTP/2 和 Chrome 浏览器进程同一类 GaiaAuthFetcher 请求（`ListAccounts`）一致：TLS 为账号所绑版本的档案，HTTP/2 HEADERS 帧权重为 110（`IDLE` 优先级）。

设备绑定的账号使用 `MultiOAuth` 头，`token_service.binding_key` 为空的账号使用 `MultiBearer` 头，一次请求返回明文 Cookie。`MultiOAuth` 的无填充 Base64URL protobuf 结构为：

```proto
message MultiOAuth {
  Account account = 1;
}
message Account {
  bytes gaia_id = 1;
  bytes refresh_token = 2;
  bytes assertion = 3;
}
```

第一轮 `assertion` 为 `DBSC_CHALLENGE_IF_REQUIRED`，响应挑战核心形态为：

```json
{
  "status": "RETRY",
  "failed_accounts": [{
    "token_binding_retry_response": {"challenge": "CHALLENGE"}
  }]
}
```

第二轮 assertion 是 ES256 紧凑 JWS：

```json
{"alg":"ES256","typ":"jwt","schema":"DEVICE_BOUND_SESSION_CREDENTIALS_ASSERTION"}
```

```json
{
  "sub": "77185425430.apps.googleusercontent.com",
  "aud": "https://accounts.google.com/accountmanager",
  "jti": "CHALLENGE",
  "iss": "BASE64URL_SHA256_DEVICE_SPKI",
  "namespace": "TokenBinding",
  "ephemeral_key": {
    "kty": "type.googleapis.com/google.crypto.tink.EciesAeadHkdfPublicKey",
    "TinkKeysetPublicKeyInfo": "BASE64URL_TINK_HPKE_KEYSET"
  }
}
```

设备键通过 Microsoft Platform Crypto Provider 导入并生成 P-256 ES256 签名；临时 HPKE 键使用 X25519。第二轮响应核心形态为：

```json
{
  "status": "OK",
  "cookies": [{
    "name": "SAPISID",
    "value": "BASE64URL_HPKE_CIPHERTEXT",
    "domain": ".google.com",
    "path": "/",
    "maxAge": 34560000,
    "isHttpOnly": false,
    "isSecure": true,
    "sameSite": "Lax"
  }],
  "token_binding_directed_response": {}
}
```

`token_binding_directed_response` 当前只检查存在。每个 `cookies[].value` 独立解密：

```text
BASE64URL(
  X25519_ENCAPSULATED_PUBLIC_KEY_32_BYTES ||
  AES_128_GCM_CIPHERTEXT_AND_TAG
)
```

HPKE 使用 Base mode、DHKEM(X25519, HKDF-SHA256)、HKDF-SHA256、AES-128-GCM、空 info 与空 AAD。结果必须至少包含 `SAPISID` 和 `__Secure-1PSID`。

### 认证状态

```json
{
  "cookies": [{
    "name": "...",
    "value": "...",
    "domain": ".google.com",
    "path": "/",
    "expires": 0,
    "httpOnly": false,
    "secure": true,
    "sameSite": "Lax"
  }],
  "origins": [],
  "geminiWeb2api": {
    "id": "ACCOUNT_ID",
    "proxy": "PROXY_URL",
    "source": {"browser":"chrome","profile":"Profile 1"},
    "language": "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7",
    "authUser": 1,
    "oauth": {
      "gaiaId": "GAIA_ID",
      "refreshToken": "1//0...",
      "wrappedBindingKey": "BASE64_BYTES"
    }
  }
}
```

Cookie Header 导入将 `OSID`、`__Secure-OSID` 与 `__Host-*` 绑定到 `gemini.google.com`，其余普通 Cookie 绑定到 `.google.com`，统一使用 `/` 与 Secure 属性，并要求 `SAPISID`、`__Secure-1PSID`。该方式没有 OAuth 续签材料。

服务吸收每次响应的 `Set-Cookie`，Cookie 有变化时原子写回。每条请求最多执行一次续签、重新初始化与原请求重试：

| 请求 | 自动续签条件 |
| --- | --- |
| Bootstrap | HTTP `401/403`；首页缺少 `SNlM0e`；登录服务转到登录页；重定向到 `www.google.com/sorry` |
| 模型目录、账号偏好 | HTTP `401/403`；模型目录 `payload[14]` 为 `1016`；重定向到 `accounts.google.com`；重定向到 `www.google.com/sorry` |
| Usage | HTTP `401/403`；登录页；空或缺失 `jSf9Qc` 且 `ESY5D` 报告未登录（`ESY5D` 正常时视为账号不提供用量，不续签）；重定向到 `www.google.com/sorry` |
| 生成会话 | HTTP `401/403`；长轮询返回状态 16；重定向到 `www.google.com/sorry`；免费账号生成前 `ListAccounts` 报告会话失效 |
| Cookie 轮换 | 轮换页或 `RotateCookies` 返回 HTTP `401/403`；轮换后 `ListAccounts` 报告会话失效 |
| 上传条款、上传、ProcessFile | HTTP `401/403`；`wrb.fr` 状态 7；已上传的附件在重试时不重传 |

OAuthMultilogin 连接或读取响应失败时按网络层失败处理：账号保持就绪并触发代理检测，下一条请求重新续签；OAuthMultilogin 返回其他失败时账号待认证。

保存的续签材料被 OAuthMultilogin 以 `INVALID_TOKENS` 拒绝时：

- **从 Chrome 重新导入**：服务从本机 Chrome 读取同一 Gaia ID 账号的 refresh token（同一账号登录多个 Profile 时优先原 Profile），解密后续签，成功后写回认证文件
- **等待 Chrome 更新**：Chrome 中的材料与被拒材料相同、同样被拒，或本机没有可用的 Chrome 材料时，账号待认证，只在检测到本机 Chrome 密文变化后才重新导入续签；检测只读本机文件，期间不调用 OAuthMultilogin
- **后台轮换**：跳过等待 Chrome 更新的待认证账号的网络轮换；没有 OAuth 材料的待认证账号按 1 小时退避
- **失败重试**：解密、续签或写回失败时下一次续签重新导入，其中续签连接失败按网络层失败处理

同一账号的续签串行执行：请求发出后已有其他请求续签成功时，该请求收到 `401/403` 后跳过 OAuthMultilogin，直接以新 Cookie 重新初始化并重试。

**设备绑定：**

- wrapped binding key 绑定原 Windows 用户密钥环境；异机复制的 Cookie 可使用至失效，设备绑定会话刷新在异机上失败一次后停止尝试
- `setup --remote` 上传后留在源电脑运行，每 100 分钟（短于会话约 2 小时的有效期）以 OAuthMultilogin 签发新会话，凭服务器为该账号返回的续签凭据上传
- 服务器以新 Cookie 重新初始化该账号，初始化完成前以原会话处理该账号的请求；服务器上已删除账号时返回 401，源电脑停止续签该账号
- 源电脑关闭后以 `setup --remote <地址> --renew` 恢复

**代理出口：**

- **账号代理**：OAuthMultilogin、模型验证和日常请求使用同一账号代理。账号状态中的固定代理优先，`direct` 为直连；没有固定代理的账号使用代理池为它绑定的代理，`PROXY` 为空时使用系统代理
- **导入请求**：使用填写的代理（`direct` 为直连），未填写时使用 `PROXY` 中的一个代理
- **代理检测**：账号的连接、TLS 或代理错误立即触发一次代理池检测；检测经代理以浏览器导航请求 `/app`，HTTP 200 为可用
- **人机验证停用**：处于 2 小时人机验证停用期的代理在停用期内跳过检测；检测本身重定向到 `www.google.com/sorry` 时该代理停用 2 小时，仍经该出口的账号冷却
- **容器内的环回代理**：在容器（`/.dockerenv` 或 `/run/.containerenv`）内代理指向 `127.0.0.1`、`localhost`、`::1` 等环回地址并发生网络连接或超时失败时，代理检测、导入与初始化错误末尾附加排障说明：改用 `host.docker.internal`（Linux 加 `--add-host=host.docker.internal:host-gateway`）、宿主机局域网地址或 `--network host`

### Cookie 轮换

官网首页嵌入轮换页 iframe，页面脚本按间隔调用 `RotateCookies`。服务为每个初始化成功的账号运行同样的循环（`internal/gemini/rotate.go` 的 `CookieRotator`），轮换、`ListAccounts` 与续签占用账号请求槽：

1. 初始化后加载一次轮换页，取页面脚本 `init('<会话值>', 658.0, 0.0, 0.0, 600.0)` 的参数
2. 立即发送一次 `RotateCookies`，之后按响应的 `identity.hfcr` 秒数（最少 60 秒）重复：
   - 不短于 10 分钟的周期附加 0 至 30 秒随机错峰，多个账号错开轮换时刻
   - 失败后按同一间隔重试
   - 该账号处于人机验证出口冷却期时暂停后台轮换与访客定期重读，冷却到期、手动清除冷却或改绑健康代理后立即恢复
3. 每次 `RotateCookies` 成功后，以 Chrome 浏览器进程的方式请求一次 `ListAccounts`，确认 Cookie 中该账号序号对应的会话有效
4. 会话有效时释放请求槽，重读首页、模型目录（`otAQ7b`）、偏好（`ESY5D`）与用量（`jSf9Qc`），模型目录、偏好与上下文窗口随账号套餐变化更新；启动或恢复初始化后的第一轮不重读；重读失败时保留上一次读到的参数，按轮换失败处理
5. 轮换页或 `RotateCookies` 返回 `401/403`，或 `ListAccounts` 报告会话失效时，带 OAuth 材料的账号在请求槽内经 OAuthMultilogin 续签并重读，下次轮换重新加载轮换页；没有 OAuth 材料的账号报告未登录。`ListAccounts` 请求本身失败按轮换失败处理；轮换任一步重定向到 `www.google.com/sorry` 时按人机验证处理，立即停用该出口
6. 带设备绑定会话的账号在每轮开始时取绑定 Cookie 中最早到期者的剩余寿命，不超过 120 秒（Chromium `kProactiveRefreshThreshold`）时按 Chrome 的流程刷新：
   - 先不带证明向刷新地址发送 POST；返回 403 与 `Secure-Session-Challenge` 时以设备绑定密钥签发 `dbsc+jwt` 证明（header `{"alg":"ES256","typ":"dbsc+jwt"}`，payload `{"jti":"<挑战>"}`）放入 `Secure-Session-Response` 重发，2xx 时吸收新的绑定 Cookie
   - 绑定 Cookie 先于轮换间隔到期时，下一轮提前到剩余寿命减 120 秒，这一轮只刷新绑定 Cookie
   - 刷新返回 5xx、429、重定向到 `www.google.com/sorry` 或连接失败时保留设备绑定登记并在恢复后重试，`/sorry` 同时触发人机验证出口冷却
   - 其余状态视为会话被拒，停止刷新；会话失效后按第 5 步续签并登记新的设备绑定会话

```text
GET  https://accounts.google.com/RotateCookiesPage?og_pid=658&rot=3&origin=https%3A%2F%2Fgemini.google.com&exp_id=0
sec-fetch-site: same-site / sec-fetch-mode: navigate / sec-fetch-dest: iframe
referer: https://gemini.google.com/

POST https://accounts.google.com/RotateCookies
content-type: application/json
origin: https://accounts.google.com
referer: <轮换页 URL>

[658,"<会话值>"]
```

```text
POST https://accounts.google.com/RotateBoundCookies
sec-fetch-mode: no-cors / sec-fetch-dest: empty / sec-fetch-site: same-site
origin: https://google.com
sec-secure-session-id: sidts_session
secure-session-response: <dbsc+jwt 证明，第二次请求才带>
priority: u=4, i（绑定 Cookie 已到期时为 u=0, i）
```

```text
POST https://accounts.google.com/ListAccounts?gpsia=1&source=ChromiumBrowser&json=standard&laf=b64bin
origin: https://www.google.com
content-type: application/x-www-form-urlencoded
sec-fetch-site: none / sec-fetch-mode: no-cors / sec-fetch-dest: empty
priority: u=4, i

<一个空格>
```

`init` 的第 1 个参数为会话值，是带符号的十进制整数（可为负），按字符串原样写入正文数组第 1 位；第 2、3、4 个参数依次写入第 0、2、3 位，零值省略；第 5 个参数为轮换间隔秒数。响应为 `)]}'` 前缀的 `[["identity.hfcr",600],["di",<n>]]`。每次响应都以 `Set-Cookie` 刷新 `SIDCC`、`__Secure-1PSIDCC`、`__Secure-3PSIDCC`；`__Secure-1PSIDTS` 与 `__Secure-3PSIDTS` 由服务端决定何时下发新值。

- **`__Secure-1PSIDTS` 的下发**：OAuthMultilogin 响应带 `__Secure-1PSIDTS` 与 `__Secure-1PSIDRTS`（同值，后者 10 分钟到期）时，`RotateCookies` 不下发新的 `__Secure-1PSIDTS`，会话在签发 2 小时后失效；响应不带这两项时，`RotateCookies` 下发并更新 `__Secure-1PSIDTS`
- **会话失效后的表现**：首页仍返回 200 但缺少 `SNlM0e`，轮换页与 `RotateCookies` 仍返回 200，只有 `ListAccounts` 反映会话状态
- **`ListAccounts` 响应**：`application/binary`，正文是 base64 编码的 protobuf，1 号字段为账号列表，按 Cookie 中的账号顺序排列；服务读取账号序号对应的一项，默认为第一项：

| 字段 | 有效会话 | 失效会话 |
| --- | --- | --- |
| 9（会话有效） | `1` | `0` |
| 14（已退出） | 缺省 | `1` |

9 号字段为 `1` 且 14 号字段不为 `1` 时会话有效，其余情况按失效续签。`ListAccounts` 只按 `accounts.google.com` 的主机 Cookie（`LSID`、`__Host-1PLSID`、`__Host-3PLSID`、`__Host-GAPS`、`ACCOUNT_CHOOSER`）列出账号，Cookie 中没有这组时返回 200 与空正文，即没有账号条目；Cookie Header 导入的账号属于这种情况。没有账号条目时服务不判断会话状态，照常重读账号状态，登录态由重读首页确认。

三类请求的请求头发送顺序：

```text
轮换页：sec-ch-ua, sec-ch-ua-mobile, sec-ch-ua-full-version, sec-ch-ua-arch, sec-ch-ua-platform,
sec-ch-ua-platform-version, sec-ch-ua-model, sec-ch-ua-bitness, sec-ch-ua-wow64,
sec-ch-ua-full-version-list, sec-ch-ua-form-factors, upgrade-insecure-requests, user-agent, accept,
x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, sec-fetch-site,
sec-fetch-mode, sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

RotateCookies：content-length, pragma, cache-control, sec-ch-ua-full-version-list, sec-ch-ua-platform,
sec-ch-ua, sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64,
sec-ch-ua-arch, sec-ch-ua-full-version, user-agent, content-type, sec-ch-ua-platform-version, accept,
origin, x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, sec-fetch-site,
sec-fetch-mode, sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

ListAccounts：content-length, origin, content-type, sec-fetch-site, sec-fetch-mode, sec-fetch-dest,
user-agent, accept-encoding, accept-language, cookie, priority
```

### 页面统计上报

登录账号在初始化与单轮对话期间，于主请求之外异步发送与官网页面同形的统计上报与界面事件；账号空闲时不发，上报失败仅记入 Debug 日志，不推迟首字、不影响生成。所有上报复用账号绑定的 Chrome 版本、TLS 与 HTTP/2 指纹及代理出口；带 Cookie 的响应同时吸收 `Set-Cookie`。

- **Clearcut 鉴权**：`play.google.com/log` 使用无时间戳前缀的 `SAPISIDHASH <sha1(SAPISID + " " + origin)>`，并附带同规则计算的 `SAPISID1PHASH`（`__Secure-1PAPISID`）与 `SAPISID3PHASH`（`__Secure-3PAPISID`）；`fetch`/`xhr` 形态写入 `authorization` 请求头与 `x-goog-authuser`，`ping`（`sendBeacon`）形态写入查询串 `&auth=`
- **Clearcut 编码与时区**：正文均为 Clearcut JSPB JSON 数组；`fetch`/`xhr` 形态以 gzip 压缩、`content-type: application/binary`、`sec-fetch-mode: cors`、`priority: u=1, i`（权重 220）发出，`ping` 形态以明文 JSON、`content-type: text/plain;charset=UTF-8`、`sec-fetch-mode: no-cors`、`priority: u=4, i`（权重 110）发出；时区槽位写与浏览器 `Date.getTimezoneOffset() * 60` 一致的负东偏移秒数（如 UTC+8 为 `-28800`）
- **第一方 GA4 / CCM / Conversion**：`www.google.com/ccm/collect`、`analytics.google.com/g/collect` 与 `www.google.com/measurement/conversion` 附带账号 Cookie，`www.google.com/g/collect`（`gaf=1`）复用同一 Chrome HTTP/2 传输但不附带 Cookie

| 阶段 | 端点 | `logSource` / 事件 | 编码与优先级 | 字段来源 |
| --- | --- | --- | --- | --- |
| 初始化完成后 | `POST play.google.com/log` | `2060`（Batch 1、2） | `fetch` gzip JSON，`u=1, i` | `cfb2h`、`TuX5cc`、`TSDtV`、`S6lZl`、Chrome 品牌与版本、会话 UUID、单调序号、时间戳 |
| 初始化完成后 | `POST play.google.com/log` | `373`（OGB `[1,179,130]`） | `xhr` gzip JSON，`u=1, i` | 首页 OGB 五元组、`TuX5cc`、Chrome 身份、`og-<uuid>`、`122505695` |
| 初始化完成后 | `POST www.google.com/ccm/collect` | `en=page_view` | `fetch` no-cors，`u=1, i` | 客户端持久 `auid`、随机 `rnd`、时间戳 |
| 初始化完成后 | `POST www.google.com/g/collect` | `G-WC57KJ50ZZ`（`173898` + `page_view`） | `fetch` no-cors 无 Cookie，`u=1, i` | `eVVd6e`、客户端持久 `cid`/`sid`、Chrome UACH、主语言 |
| 初始化完成后 | `POST analytics.google.com/g/collect` | `G-BF8Q35BMLM`（`page_view`） | `fetch` no-cors，`u=1, i` | `cid`/`sid`、Chrome UACH、主语言 |
| 发送提示词后 | `POST www.google.com/g/collect` | `G-WC57KJ50ZZ`（`356556`、`173899`） | `fetch` no-cors 无 Cookie，`u=1, i` | `eVVd6e`、`cid`/`sid`、递增 `_s`、耗时 `_et`/`tfd` |
| 发送提示词后 | `POST analytics.google.com/g/collect` | `G-BF8Q35BMLM`（`173899`） | `fetch` no-cors，`u=1, i` | `cid`/`sid`、`_prs=ok`、递增 `_s` |
| 发送提示词后 | `POST www.google.com/measurement/conversion` | `G-BF8Q35BMLM`（`173899`） | `fetch` no-cors，`u=1, i` | `cid`、`auid`、Chrome UACH、时间戳 |
| 发送提示词后 | `POST play.google.com/log` | `1957`（Boq WIZ 延迟） | `ping` 明文 JSON，`u=4, i` | `cfb2h`、`TuX5cc`、`k` 脚本键、`TSDtV`、`S6lZl`、64 位随机追踪 ID |
| 首帧拿到 `r_RID` | `POST /_/BardChatUi/data/batchexecute` | `PCck7e` | `fetch` cors form，`u=1, i` | 当前轮 `r_RID`、`SNlM0e`、当前模型与思考强度扩展头 |
| 发送提示词后 | `POST play.google.com/log` | `2060`（Batch 3） | `fetch` gzip JSON，`u=1, i` | 主界面 VE 树、`356556(16)`、`173899(5)` 与 `188689` 携带当前模型 `Hash`、`203402` 计时、回答容器 `268632` 子树 |
| 回答完成后 | `POST www.google.com/g/collect` | `G-WC57KJ50ZZ`（`current_conversation_mode`） | `fetch` no-cors 无 Cookie，`u=1, i` | 当前模型 `Mode`、`eVVd6e`、`cid`/`sid` |
| 回答完成后 | `POST play.google.com/log` | `2392`（BardChatUi Streamz） | `ping` 明文 JSON，`u=4, i` | 实际成功的 RPC 计数（`ESY5D`/`otAQ7b`/`GPRiHf`/`CNgdBe`/`jSf9Qc`/`L5adhe`）与初始化实测耗时 |

三类上报的请求头发送顺序：

```text
Clearcut fetch/xhr：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, authorization,
content-encoding, sec-ch-ua, sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors,
sec-ch-ua-wow64, sec-ch-ua-arch, sec-ch-ua-full-version, content-type, user-agent, x-goog-authuser,
sec-ch-ua-platform-version, accept, origin, x-browser-channel, x-browser-year, x-browser-validation,
x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode,
sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

Clearcut ping：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, sec-ch-ua, sec-ch-ua-bitness,
sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64, sec-ch-ua-arch,
sec-ch-ua-full-version, user-agent, content-type, sec-ch-ua-platform-version, accept, origin,
x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, x-client-data,
x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode, sec-fetch-dest, referer, accept-encoding,
accept-language, cookie, priority

第一方 GA4/CCM/Conversion：content-length, pragma, cache-control, sec-ch-ua-full-version-list,
sec-ch-ua-platform, sec-ch-ua, sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors,
sec-ch-ua-wow64, sec-ch-ua-arch, sec-ch-ua-full-version, user-agent, content-type（仅非空正文）,
sec-ch-ua-platform-version, accept, origin, x-browser-channel, x-browser-year, x-browser-validation,
x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode,
sec-fetch-dest, referer, accept-encoding, accept-language, cookie（www.google.com/g/collect 省略）, priority
```

## 4. 生成请求

### HTTP 请求

生成按官网页面经 WebChannel 会话发送，地址为 `https://geminiweb-pa.clients6.google.com/v1/processSession`，每次生成建立一个会话：

| 顺序 | 请求 | 内容 |
| ---: | --- | --- |
| 1 | 握手 `POST ?VER=8&RID=<随机>&CVER=22&X-HTTP-Session-Id=gsessionid&%24httpHeaders=<请求头>&zx=<随机>&t=1` | 正文 `count=0`；响应正文为长度行与 `[[0,["c","SID","",8,15,30000]]]`，响应头 `X-HTTP-Session-Id` 为 `gsessionid` |
| 2 | 上行 `POST ?VER=8&gsessionid=...&SID=...&RID=<递增>&AID=<已收到的最后数组 ID>&zx=...&t=1` | `count=2&ofs=0&req0___data__=<会话配置>&req1___data__=<输入>` |
| 3 | 长轮询 `GET ?gsessionid=...&VER=8&RID=rpc&SID=...&AID=...&CI=0&TYPE=xmlhttp&zx=...&t=1` | 与上行同时发出；下行帧，连接结束而本轮没有结束时以最新 `AID` 重新长轮询 |
| 4 | 上行结束消息，URL 与上行同形 | 与官网页面一样收到续接令牌帧后发送 `count=1&ofs=2&req0___data__=[null,null,null,[1]]`，服务端随后发出剩余帧与收尾帧；续接令牌帧在完成候选与标题帧之后单独下发，服务收到它即结束本轮输出，结束消息与关闭在后台发送 |
| 5 | 关闭 `POST ?VER=8&gsessionid=...&SID=...&RID=<递增>&TYPE=terminate&zx=...` | 空正文，官网页面以 `sendBeacon` 发送 |

握手的 `RID` 为小于 100000 的随机整数，之后的上行、结束消息与关闭依次加 1。`zx` 由每个请求重新生成，为 10 至 12 位小写字母与数字（多为 12 位）。

客户端在生成中断开或生成流停顿时，服务按官网点击停止的顺序发送结束消息与停止回答 `NkpXw`，再关闭会话。

会话配置与输入消息与官网页面的 protobuf 字段一一对应。官网页面以 `application/x-protobuf` 编码，服务以 `application/json+protobuf`（JSPB）编码，数组下标 `n` 对应字段 `n+1`；查询参数与表单值按 `encodeURIComponent` 编码。

### 关键 header

握手 URL 的 `$httpHeaders` 是作用于整个会话的请求头，每行以 `\r\n` 结尾（含最后一行）：

```text
Authorization:SAPISIDHASH <ts>_<hash> SAPISID1PHASH <ts>_<hash> SAPISID3PHASH <ts>_<hash>
X-Goog-AuthUser:<authUser>
X-Goog-Api-Key:<首页 d2zJAe>
X-Server-Token:<首页 PI9WOb>
x-goog-ext-525001261-bin:<模型头>
x-goog-ext-73010989-bin:CAA=
x-goog-ext-525005358-bin:<["REQUEST_UUID",1]>
x-goog-ext-73010990-bin:CAAQABgA
X-WebChannel-Content-Type:application/json+protobuf
```

`<hash>` 为 `sha1("<ts> <Cookie 值> https://gemini.google.com")` 的十六进制，`<ts>` 为 Unix 秒，三项依次取 `.google.com` 的 `SAPISID`、`__Secure-1PAPISID` 与 `__Secure-3PAPISID`；访客会话不带 `Authorization` 与 `X-Goog-AuthUser`。`-bin` 扩展头为 JSPB 数组按下标 `n` 对应字段 `n+1` 编码的 base64 protobuf：`null` 省略，整数（含 `0`）写 varint，字符串写长度字段，嵌套数组写子消息，模型头第 8 槽的功能编号写 packed 字段。

模型头与官网 Chrome 157 的 Temporary Chat 请求逐项一致，普通会话只有第 7 槽不同。JSPB 形态为：

```json
[1,null,null,null,"MODEL_HASH",null,"LANG",CHAT_MODE,[4,33,22,5,6,8,16,19,20,38],null,null,TIER,null,null,MODEL_MODE,THINKING_LEVEL,"CLIENT_UUID",["BL"],null,[[ELAPSED_SECONDS,ELAPSED_NANOS],[UNIX_SECONDS,NANOS],"IANA_TIMEZONE"],null,null,null,null,null,null,null,"IANA_TIMEZONE"]
```

| Header | 数组位置 | 内容 |
| --- | ---: | --- |
| `x-goog-ext-525001261-bin` | `4` | 模型 hash，策略变体模型为变体键 |
| 同上 | `6` | 首页 `TuX5cc` 的界面语言 |
| 同上 | `7` | Temporary Chat `1`，普通会话 `0`，确认 Deep Research 计划时为 `null` |
| 同上 | `8` | 功能编号 `[4,33,22,5,6,8,16,19,20,38]`，访客为 `[4,33,22,6,16,19,20,38]` |
| 同上 | `11` | 层级编号：`jSf9Qc` 的 `TIER_CODE`，没有用量数据时取模型目录推导的层级，访客为 `1`，企业非 Ultra 账号改写到第 `12` 槽 |
| 同上 | `12` | 企业账号（层级编号不是 `3`、`6`）的企业层级 `1` 或 `2`，其余为 `null` |
| 同上 | `14` | 模型 mode |
| 同上 | `15` | 思考强度编号 |
| 同上 | `16` | 协议客户端 UUID |
| 同上 | `17` | `[bl]` |
| 同上 | `19` | 距上一个生成会话的耗时、发送时间与本机 IANA 时区名，前两项为 `[秒,纳秒]`，发送时间精确到毫秒（仅生成会话模型头携带） |
| 同上 | `24` | 选中策略变体模型时为变体键，其余模型为 `null` |
| 同上 | `27` | 本机 IANA 时区名（protobuf 字段 28；所有 `batchexecute`、`ProcessFile` 与生成会话均携带） |
| `x-goog-ext-525005358-bin` | `0` | 本次生成 UUID |

- **UUID**：每个账号的 `gemini.Client` 在生命周期内保持自己的客户端 UUID；生成 UUID 每次请求重新创建，同时写入会话配置消息的 `[0][0][3]` 与 `inner[59]`；两种 UUID 都是大写的 UUID v4
- **第 19 槽耗时**：与官网页面的 TimeUsageTracker 相同，每个账号的 `gemini.Client` 从创建或上一个生成会话起累计，按 `performance.now` 的 0.1 ms 精度以毫秒浮点数计
- **`[秒,纳秒]`**：耗时与发送时间按页面规则拆分，秒为毫秒数除以 1000 的整数部分，纳秒为余下毫秒数乘 1e6 后截去小数（按双精度浮点计算，9829.4 ms 为 `[9,829399999]`）；值为 0 的项写 `null`，末尾的 `null` 省略，耗时为 0 时为 `[]`
- **时区名**：Windows 上由注册表 `TimeZoneKeyName` 经 CLDR `windowsZones` 对照表换算，其他系统依次取 `TZ`、`/etc/localtime` 的链接目标与 `/etc/timezone`，都读不到时为 `UTC`

batchexecute 与 ProcessFile 的查询参数按 `bl`、`f.sid`、`hl`、`_reqid`、`rt` 的顺序发送；`_reqid` 与官网页面脚本相同，为 1 加首个请求创建时本地时间的当日秒数，再加按请求创建顺序从 0 起的序号乘 `100000`，每个账号的 `gemini.Client` 一份，对应官网的一个页面。

### 请求身份

每个账号绑定版本池中的一个 Chrome 稳定版（Windows x64），访问 Google 的生成、轮换与续签请求都以该版本的身份发出。版本池为 Chrome 142 至 157 各主版本的一个构建，各项取自以该构建打开 Gemini 的官网现场（`internal/gemini/identity_builds.go`）。认证状态没有版本池中的版本时，服务按各版本的全球使用占比（caniuse-lite 的 StatCounter 数据）加权随机分配一个，写入认证状态的 `geminiWeb2api.chrome`，重启与重新导入沿用；访客会话与代理检测使用池中最新的版本。

TLS 与 HTTP/2 以 tls-client 的 `Chrome_152` 模板按版本调整，与同版本 Chrome 首次连接一致；ClientHello 扩展顺序与 Chrome 一样逐连接随机：

| 项目 | 142–149 | 150–151 | 152 | 153–157 |
| --- | --- | --- | --- | --- |
| JA4 | `t13d1516h2_8daaf6152771_d8a2da3f94cd` | `t13d1516h2_8daaf6152771_806a8c22fdea` | `t13d1517h2_8daaf6152771_cb7bf5808d99` | `t13d1517h2_8daaf6152771_cb7bf5808d99` |
| 签名算法 GREASE | 无 | 无 | 有 | 有 |
| ML-DSA（`0x0904`–`0x0906`） | 无 | 有 | 有 | 有 |
| trust_anchors（`0xca34`） | 无 | 无 | 206 字节 | 186 字节 |

- **HTTP/2 指纹**：各版本的 Akamai 指纹都为 `1:65536;2:0;4:6291456;6:262144\|15663105\|0\|m,a,s,p`；空闲连接保活 5 分钟，与 Chromium `kUsedIdleSocketTimeout = 300s` 相同
- **HEADERS 帧优先级**：与 Chrome 网络栈一样逐请求写入独占优先级。权重由 `priority` 请求头的紧急度 `u` 换算：`u=0` 为 256、`u=1` 为 220、`u=2` 为 183、未写 `u` 或没有该请求头为 147、`u=4` 为 110；依赖为同一连接上仍打开、权重不低于本请求的流中权重最低且最晚创建的一条，没有时为 0

所有版本共有的请求头：

| 项目 | 值 |
| --- | --- |
| `user-agent` | `Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/<主版本>.0.0.0 Safari/537.36` |
| `sec-ch-ua` | 该版本的 GREASE 品牌与顺序，157 为 `"Not-A.Brand";v="99", "Google Chrome";v="157", "Chromium";v="157"` |
| `sec-ch-ua-mobile` | `?0` |
| `sec-ch-ua-platform` | `"Windows"` |
| `accept-language` | 认证状态的 `language`，缺省 `en-US,en;q=0.9` |
| `accept-encoding` | `gzip, deflate, br, zstd` |

发往 Google 域的请求另带高熵 Client Hints 与 `x-browser-*`：

| 请求头 | 携带的版本 | 值 |
| --- | --- | --- |
| `sec-ch-ua-arch` | 全部 | `"x86"` |
| `sec-ch-ua-bitness` | 全部 | `"64"` |
| `sec-ch-ua-form-factors` | 全部 | `"Desktop"` |
| `sec-ch-ua-full-version` | 全部 | 157 为 `"157.0.8103.79"` |
| `sec-ch-ua-full-version-list` | 全部 | 157 为 `"Not-A.Brand";v="99.0.0.0", "Google Chrome";v="157.0.8103.79", "Chromium";v="157.0.8103.79"` |
| `sec-ch-ua-model` | 全部 | `""` |
| `sec-ch-ua-platform-version` | 全部 | `"10.0.0"` |
| `sec-ch-ua-wow64` | 全部 | `?0` |
| `x-browser-channel` | 全部 | `stable` |
| `x-browser-year` | 全部 | 构建年份 |
| `x-browser-validation` | 全部 | 每个构建一个固定值，157.0.8103.79 为 `T7uy7yaJWYF8ykZeHk3ejK6/q7U=` |
| `x-browser-copyright` | 142–146 | `Copyright <年份> Google LLC. All Rights reserved.`（142、143 的年份为 2025） |
| `x-browser-copyright` | 147 起 | `Copyright <年份> Google LLC. All Rights Reserved.` |
| `x-client-data` | 142–152 | 见下文 |
| `x-sec-ch-ua-not-a-border` | 156、157 | 见下文 |

首页导航的 `accept` 自 155 起含 `image/jxl`。

`x-client-data` 是 Chrome 全新 Profile 报告的单个变体 ID：protobuf 字段 1 的 varint 再 Base64，取值为 Chromium 低熵源（每个安装随机 0–7999）加 `kLowEntropySourceVariationIdRangeMin`（3320978）；服务以账号 ID 的 FNV-1a 哈希除以 8000 的余数作低熵源，同一账号固定。153 起 Chrome 全新 Profile 不发该请求头。

`x-sec-ch-ua-not-a-border` 与 `x-browser-validation` 出现在同一批请求中，由 Chrome 的 `chromecompaneros.dll`（`GetCompaneroValue`）计算：

1. 以 16 字符种子（随构建变化，156.0.8078.80 为 `25f19a0a21434856`，157.0.8103.79 为 `6cecde62598ac1bb`）的四个大端 32 位字为状态 `a,b,c,d`
2. 依次逐字节吸收 Chrome 内置的 API key `AIzaSyA2KlwBX3mkFo30om9LUFYQhpqLoa_BNhE`、User-Agent 与当前 Unix 毫秒数除以 300000 的十进制字符串；每个字节 `x` 执行 `r=rol32(x+a,7)`、`b^=r`、`c+=b`、`n=rol32(c,13)`、`t=d^n`、`a=b+t`、`b=n^r`、`c=t+r`、`d=n`
3. 把 `a,b,c,d` 各按小端逐字节、低半字节在前映射到字母表 `qazwsxedcrfvtgby`，得到 32 个字母

取值每 5 分钟变化一次，同一时段各域名相同；服务每个请求按当前时间计算。

Cookie 按 RFC 6265 与公共后缀表匹配域，以 `.` 开头的域为域 Cookie，其余为 host-only Cookie。

Chrome 的请求头发送顺序由请求头名称集合决定，每类请求使用官网现场的顺序：

```text
首页导航：sec-ch-ua, sec-ch-ua-mobile, sec-ch-ua-full-version, sec-ch-ua-arch, sec-ch-ua-platform,
sec-ch-ua-platform-version, sec-ch-ua-model, sec-ch-ua-bitness, sec-ch-ua-wow64,
sec-ch-ua-full-version-list, sec-ch-ua-form-factors, upgrade-insecure-requests, user-agent, accept,
x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site,
sec-fetch-mode, sec-fetch-user, sec-fetch-dest, accept-encoding, accept-language, cookie, priority

batchexecute：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform,
sec-ch-ua, sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, x-same-domain, sec-ch-ua-wow64,
sec-ch-ua-form-factors, sec-ch-ua-arch, x-goog-ext-73010989-jspb, sec-ch-ua-full-version,
content-type, x-goog-ext-525001261-jspb, x-goog-ext-525005358-jspb, x-goog-ext-73010990-jspb,
user-agent, sec-ch-ua-platform-version, accept, origin, x-browser-channel, x-browser-year,
x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode, sec-fetch-dest, referer,
accept-encoding, accept-language, cookie, priority

processSession：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, sec-ch-ua,
sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64,
sec-ch-ua-arch, sec-ch-ua-full-version, user-agent, content-type, sec-ch-ua-platform-version, accept,
origin, x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border,
sec-fetch-site, sec-fetch-mode, sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

ProcessFile：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, x-goog-ext-525001261-jspb,
sec-ch-ua, sec-ch-ua-bitness, sec-ch-ua-model, sec-ch-ua-mobile, x-same-domain, sec-ch-ua-wow64,
sec-ch-ua-form-factors, sec-ch-ua-arch, sec-ch-ua-full-version, user-agent, content-type,
sec-ch-ua-platform-version, accept, origin, x-browser-channel, x-browser-year, x-browser-validation,
x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode, sec-fetch-dest, referer, accept-encoding,
accept-language, cookie, priority

上传开始：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, sec-ch-ua, sec-ch-ua-bitness,
sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64, x-goog-upload-protocol,
sec-ch-ua-arch, sec-ch-ua-full-version, content-type, x-goog-upload-header-content-length, push-id,
x-client-pctx, x-goog-upload-command, user-agent, x-tenant-id, sec-ch-ua-platform-version, accept,
origin, x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site,
sec-fetch-mode, sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

上传完成：content-length, sec-ch-ua-full-version-list, sec-ch-ua-platform, sec-ch-ua, sec-ch-ua-bitness,
sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64, sec-ch-ua-arch,
sec-ch-ua-full-version, content-type, push-id, x-client-pctx, x-goog-upload-command,
x-goog-upload-offset, x-tenant-id, user-agent, sec-ch-ua-platform-version, accept, origin,
x-browser-channel, x-browser-year, x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site,
sec-fetch-mode, sec-fetch-dest, referer, accept-encoding, accept-language, cookie, priority

生成图下载：sec-ch-ua-full-version-list, sec-ch-ua-platform, sec-ch-ua, sec-ch-ua-bitness,
sec-ch-ua-model, sec-ch-ua-mobile, sec-ch-ua-form-factors, sec-ch-ua-wow64, sec-ch-ua-arch,
sec-ch-ua-full-version, user-agent, sec-ch-ua-platform-version, accept, origin, x-browser-channel,
x-browser-year, x-browser-validation, x-browser-copyright, x-client-data, x-sec-ch-ua-not-a-border, sec-fetch-site, sec-fetch-mode,
sec-fetch-dest, sec-fetch-storage-access, referer, accept-encoding, accept-language, cookie, priority
```

- **`priority`**：首页导航为 `u=0, i`，XHR 为 `u=1, i`
- **batchexecute**：`accept` 为 `*/*`，`content-type` 为 `application/x-www-form-urlencoded;charset=utf-8`，`origin` 为 `https://gemini.google.com`，`x-same-domain` 为 `1`，`sec-fetch-site`、`sec-fetch-mode`、`sec-fetch-dest` 为 `same-origin`、`cors`、`empty`
- **processSession**：各请求的 `accept` 为 `*/*`，`origin` 为 `https://gemini.google.com`，`sec-fetch-site` 为 `same-site`，`sec-fetch-dest` 为 `empty`，`referer` 为 `https://gemini.google.com/`
  - 握手、上行与结束消息的 `content-type` 为 `application/x-www-form-urlencoded`，`sec-fetch-mode` 为 `cors`
  - 长轮询为 GET，按上表顺序省去 `content-length` 与 `content-type`
  - 关闭请求为 `sendBeacon` 形态：`content-length` 为 `0`，`content-type` 为 `text/plain;charset=UTF-8`，`sec-fetch-mode` 为 `no-cors`，`priority` 为 `u=4, i`
- **HTTP/2 伪头**：顺序为 `:method, :authority, :scheme, :path`

### `inner` 关键槽位

`inner[N]` 指会话配置消息中 99 槽生成请求数组下标 `N` 的项。

| 槽位 | 内容 |
| ---: | --- |
| `0` | 正文槽（空串）与附件，提示词由输入消息发送；Create video 下标 9 为 `[null×6,[[null,null,null,方向]]]`（横向 1、竖向 2），Deep Research 为 `[null×6,[]]`，指定宽高比的 Create image 为 `[null×6,[null,[null,比例]]]` |
| `1` | 首页 `TuX5cc` 界面语言 |
| `2` | 从较早回答继续时为该回答的 `CID`、`RID`、`RCID`；其余为 `null` |
| `3` | 官网页面令牌；服务写 `null` |
| `4` | 每次请求随机的 32 位小写十六进制上下文 ID |
| `6` | 页面主题：浅色 `[0]`，深色 `[1]`；服务写 `[0]` |
| `17` | `[[N]]`，`N` 为会话中本轮之前的轮数：首轮 `0`，续接与从较早回答继续时为该回答所在轮数 |
| `19` | Gem 会话写 Gem ID；官网在笔记本会话中写账户保存的 bot 名，服务写 `null` |
| `30` | `[4,27,28,16,19,12]` |
| `41` | 账号偏好字段 25 为真时 `[1]`，否则 `[2]` |
| `45` | Temporary Chat 标记 `1` |
| `49` | 输入框工具 featureMode：普通提问 `0`，Deep Research `1`，Canvas `2`，Create video `11`，Create image `14`，Create music `21`，Guided Learning `24`，Task `40` |
| `54` | 工具有选项组时为空数组，Deep Research 为 Sources 选中项 `[[[[[1]]]]]` |
| `55` | 工具有选项组时为选中选项 `[[选项 ID,...]]` |
| `59` | 本次生成 UUID |
| `61` | 空数组 |
| `67` | 模型目录 `payload[21]` 提供 Personal Intelligence 开关时，普通会话为官网关闭该开关时的 `1`，Temporary Chat 为官网 Temporary Chat 的 `0`，两种会话的回答都不使用账号的历史对话、保存的信息与“給 Gemini 的指令”，上下文只来自客户端请求；没有该开关的账号与访客会话为 `null`；确认 Deep Research 计划时为 `null` |
| `68` | 页面主题：浅色 `1`，深色 `2`；服务写 `1` |
| `71` | 续接最新一轮时为 `[CID,null×6,TOKEN]`，`TOKEN` 为上一轮回答的 `payload[25]`，Temporary Chat 为空串 |
| `72` | 从较早回答继续时为 `2` |
| `79` | 模型 mode |
| `80` | 思考强度编号，模型没有思考档位时为 `null` |
| `83` | Task 为 `1` |
| `91` | 账号偏好字段 261 为真时 `1`，否则 `0` |
| `96` | 本轮模型与上一轮不同时为 `1`，新会话以官网预选的模型（偏好字段 `100`，缺失时为账号默认模型）为上一轮；官网在模型选择器点选模型后的下一次发送写 `1`，点选的模型与预选模型相同时也写 `1` |
| `97` | 确认 Deep Research 计划时为 `[0,0]` |
| `98` | `1` |

会话的选择与续接：

- **Temporary Chat 与普通会话**：官网的临时对话会把有思考档位的模型换成 3.5 Flash-Lite 回答，“自动”在临时对话中同样由 3.5 Flash-Lite 回答。服务另外从账号目录派生一个临时对话模型条目（初始型号名为 `DefaultTemporaryModelName = "3.5 Flash-Lite"`，与 `gemini-auto` 同请求形状并在 `/v1/models` 以 `alias_of` 指向 `gemini-auto`），无论 `GEMINI_SAVE_HISTORY` 取值如何都走 Temporary Chat（含带客户端工具的两轮请求，每轮独立临时会话并以完整历史回放）；该条目核对上游 `payload[42]` 回报名，回报名变化时该次请求返回换模型错误、立即按新名改名并持久化到 `data/requests.db` 的 `model_catalogs.temporary_model`，`gemini-auto` 收到新回报名时同样更新该字段而不报错，与该账号菜单中已有对话模型同名时不再列出。`GEMINI_SAVE_HISTORY=false` 时，没有思考档位的模型（“自动”、生图）使用 Temporary Chat；登录账号使用有思考档位的模型、带客户端工具定义或使用 Task、Deep Research、视频、音乐与 GIF 模型的请求使用普通会话，续接普通会话的请求同样使用普通会话；这些普通会话不写入账本库的会话表，生成结束后从账号历史删除，见 [Task](#task) 的“不保存历史时的清理”
- **显式 session**：`GEMINI_CONTINUE_SESSION=true` 时，显式网页 session 保存三元组与续接令牌并固定到产生它的账号
- **按历史续接的会话键**：`GEMINI_CONTINUE_SESSION=true` 时，不带 session 的 Chat、Anthropic Messages、Responses 与 Gemini `generateContent`、`streamGenerateContent` 请求以 system（Gemini 为 `systemInstruction`）、提示词中发送的函数定义（`tool_choice` 为 `none` 时不发送）、响应 JSON Schema 与最后一个 assistant 轮（Gemini 为 model 轮）及之前的消息计算会话键。该键由本服务上一轮回答登记且所属账号有空闲请求槽时续接该网页 session，只发送最后一个 assistant 轮之后的消息，续接失败时新建会话发送完整历史；其余无 session 请求相互独立
- **登记的键**：在生成媒体下载内联后，按回答正文、渲染后的正文、带来源链接的正文、Gemini 结构化内容段（`inlineData`、`executableCode`、`codeExecutionResult`，含流式正文在前的顺序）与 Responses `image_generation_call` 回传形态各算一次并去重；工具调用参数按键排序，工具调用 ID、思考块与 `cache_control` 不参与
- **回传内容的规范化**：Gemini `inlineData` 的 `data` 接受 URL-safe、无填充或 `data:` 前缀并规范为标准 Base64；连续的 model 内容按顺序直接拼接为一轮，google-genai SDK chats 把流式回答的每个分块记为一个 model 内容
- **继续较早的回答**：客户端从会话最新一轮回答继续时按官网追问编码；从较早的回答继续时按官网“编辑该回答之后的提问”编码，从该回答分叉

### 完整消息编码

上行的两条消息为：

```javascript
req0 = [[[1, MODEL_HASH, HL, REQUEST_UUID], 0, null, null, null, null, null, [null, null, null, null, [inner99, null, null, 1]]]]
req1 = [null, [1, null, null, null, null, null, null, null, [PROMPT]]]
end  = [null, null, null, [1]]
```

`MODEL_HASH` 与模型头第 4 槽相同，策略变体模型为变体键。

附件形态为：

```javascript
FILES = [
  [["UPLOAD_PATH", 1, null, "MIME_TYPE", "FILE_ID"], "FILE_NAME", null, null, null, null, null, null, [0]]
]
```

`UPLOAD_PATH` 为上传完成响应的路径，`FILE_ID` 为 ProcessFile 返回的文件 UUID。

服务编码器的完整 99 槽形态如下：

```jsonc
[
  /* 00 */ ["",0,null,FILES_OR_NULL,null,null,0,...(TOOL_ITEM ? [null,null,TOOL_ITEM] : [])],
  /* 01 */ [HL],
  /* 02 */ BRANCH ? [CID,RID,RCID,null,null,null,null,null,null,""] : null,
  /* 03 */ null,
  /* 04 */ CONTEXT_ID,
  /* 05 */ null,
  /* 06 */ [0],
  /* 07 */ 1,
  /* 08 */ null,
  /* 09 */ null,
  /* 10 */ 1,
  /* 11 */ 0,
  /* 12 */ null,
  /* 13 */ null,
  /* 14 */ null,
  /* 15 */ null,
  /* 16 */ null,
  /* 17 */ [[PREVIOUS_TURNS]],
  /* 18 */ 0,
  /* 19 */ null,
  /* 20 */ null,
  /* 21 */ null,
  /* 22 */ null,
  /* 23 */ null,
  /* 24 */ null,
  /* 25 */ null,
  /* 26 */ null,
  /* 27 */ 1,
  /* 28 */ null,
  /* 29 */ null,
  /* 30 */ [4,27,28,16,19,12],
  /* 31 */ null,
  /* 32 */ null,
  /* 33 */ null,
  /* 34 */ null,
  /* 35 */ null,
  /* 36 */ null,
  /* 37 */ null,
  /* 38 */ null,
  /* 39 */ null,
  /* 40 */ null,
  /* 41 */ PREFERENCE_25 ? [1] : [2],
  /* 42 */ null,
  /* 43 */ null,
  /* 44 */ null,
  /* 45 */ TEMPORARY_CHAT ? 1 : null,
  /* 46 */ null,
  /* 47 */ null,
  /* 48 */ null,
  /* 49 */ FEATURE_MODE,
  /* 50 */ null,
  /* 51 */ null,
  /* 52 */ null,
  /* 53 */ 0,
  /* 54 */ TOOL_OPTIONS ? [] : null,
  /* 55 */ TOOL_OPTIONS ? [[OPTION_ID],...] : null,
  /* 56 */ null,
  /* 57 */ null,
  /* 58 */ null,
  /* 59 */ REQUEST_UUID,
  /* 60 */ null,
  /* 61 */ [],
  /* 62 */ null,
  /* 63 */ null,
  /* 64 */ null,
  /* 65 */ null,
  /* 66 */ null,
  /* 67 */ PERSONAL_INTELLIGENCE && !RESEARCH_CONFIRM ? (TEMPORARY_CHAT ? 0 : 1) : null,
  /* 68 */ 1,
  /* 69 */ null,
  /* 70 */ null,
  /* 71 */ CONTINUE_LATEST ? [CID,null,null,null,null,null,null,TEMPORARY_CHAT ? "" : TOKEN] : null,
  /* 72 */ BRANCH ? 2 : null,
  /* 73 */ null,
  /* 74 */ null,
  /* 75 */ null,
  /* 76 */ null,
  /* 77 */ null,
  /* 78 */ null,
  /* 79 */ MODEL_MODE,
  /* 80 */ THINKING_LEVEL || null,
  /* 81 */ null,
  /* 82 */ null,
  /* 83 */ FEATURE_MODE === 40 ? 1 : null,
  /* 84 */ null,
  /* 85 */ null,
  /* 86 */ null,
  /* 87 */ null,
  /* 88 */ null,
  /* 89 */ null,
  /* 90 */ null,
  /* 91 */ PREFERENCE_261 ? 1 : 0,
  /* 92 */ null,
  /* 93 */ null,
  /* 94 */ null,
  /* 95 */ null,
  /* 96 */ MODEL_SWITCHED ? 1 : 0,
  /* 97 */ RESEARCH_CONFIRM ? [0,0] : null,
  /* 98 */ 1
]
```

官网 Chrome 157 Temporary Chat 首轮的非 `null` 槽完整集合为（选择有选项组的工具时另有 `54`、`55`）：

```text
0,1,3,4,6,7,10,11,17,18,27,30,41,45,49,53,59,61,67,68,79,80,91,96,98
```

`inner[3]` 是页面由 WAA 生成的以 `!` 开头、约 2000 字符的不透明令牌：页面加载时调用 `waa-pa.clients6.google.com/$rpc/google.internal.waa.v1.Waa/Create`（请求体 `["br1aemAN9owlYRs9NnsA"]`，带 `x-user-agent: grpc-web-javascript/0.1`）初始化，发送生成请求时对提示词与盐值快照生成令牌；WAA 不可用时页面写 `null` 照常发送，服务同样写 `null`。保存历史的首轮与 Temporary Chat 首轮的非 `null` 槽只差 `45`；续接最新一轮另有 `71`，从较早回答继续另有 `2`、`72`。官网“重新生成”另写 `inner[32]=1`、`inner[63]=[1001,null,0]`、`inner[72]=5`。

### 附件上传

带附件的生成请求在建立生成会话之前依次执行，多个附件的第 2 至 4 步与官网一样同时进行，同时进行的附件最多 10 个：

| 顺序 | 请求 | 内容 |
| ---: | --- | --- |
| 1 | `L5adhe` 写入账号偏好字段 145 | 仅在条款确认已过期时发送 |
| 2 | `POST` 首页 `h1eoVe` 端点 | 断点续传开始，响应头 `x-goog-upload-url` 给出本次上传地址 |
| 3 | `POST` 上传地址 | 写入文件内容并完成，响应正文为上传路径 |
| 4 | `POST .../BardFrontendService/ProcessFile` | 登记上传路径，返回文件 UUID |

**上传条款：** 官网首次上传或距上次确认超过有效期（首页实验 `45725082`，当前 180 天）时弹出上传条款对话框，“同意”按钮把当前 Unix 秒数写入账号偏好字段 145。服务按同一规则判断，过期时发送同样的写入：

```text
f.req = [[["L5adhe","[[null ×144, UNIX_SECONDS],null,[145]]",null,"generic"]]]
响应 payload = [1]
```

**上传开始与完成：** 两步都是跨站 XHR（`sec-fetch-site: same-site`），带 `push-id`（首页 `qKIAYe`）、`x-client-pctx`（首页 `Ylro7b`）与 `x-tenant-id: bard-storage`：

```http
POST https://push.clients6.google.com/upload/
content-type: application/x-www-form-urlencoded;charset=UTF-8
x-goog-upload-protocol: resumable
x-goog-upload-command: start
x-goog-upload-header-content-length: FILE_SIZE

File name: FILE_NAME
```

```http
POST UPLOAD_URL
content-type: application/x-www-form-urlencoded;charset=utf-8
x-goog-upload-command: upload, finalize
x-goog-upload-offset: 0

RAW_FILE_BYTES
```

完成响应正文为 `/contrib_service/ttl_1d/...` 形态的上传路径。附件未声明 MIME 类型时按内容嗅探；内容为文本而类型不是 `text/*` 与 `application/json` 时按 `text/plain` 登记。

**ProcessFile：** 与 batchexecute 使用同样的 query 与表单编码，模型 header 带模型 hash、界面语言、mode、思考强度与第 27 槽本机 IANA 时区，不带第 7、11 槽，选中策略变体模型时第 24 槽为变体键：

```text
f.req = [null,"[[[UPLOAD_PATH,null,1,MIME_TYPE],FILE_NAME,null,null,null,null,null,null,[0]],null,1,[HL]]"]
x-goog-ext-525001261-jspb = [1,null,null,null,"MODEL_HASH",null,"LANG",null,[4,33,22,5,6,8,16,19,20,38],null,null,null,null,null,MODEL_MODE,THINKING_LEVEL,"CLIENT_UUID",["BL"],null,null,null,null,null,null,null,null,null,"IANA_TIMEZONE"]
```

响应 `wrb.fr` 记录的 `payload[3][0]` 为文件 UUID。

### 图片生成

官网输入框工具菜单的 Create image 把 `inner[49]` 设为 featureMode `14`，`inner[54]` 设为空数组，`inner[55]` 写入 Aspect ratio 选项（未选择时为空数组），其余槽与普通提问相同；生成请求经生成会话发送。官网通过 `ku4Jyf` 查询类别 `14` 的图片额度。

成功图片响应同时披露三层身份：

| 身份 | 原始位置 | Pro 账号 4 Hydrogen | 免费账号默认模型 |
| --- | --- | --- | --- |
| 聊天协调模型 hash | `payload[39]` | `56fdd199312815e2` | `cf41b0e0dd7d53e5` |
| 图片产品名称 | `payload[42]` | `Nano Banana 2.1` | `Nano Banana 2` |
| 类别号 | `candidate[12][7][0][0][3][0]` | `23` | `20` |
| 内部生成器 tag | `candidate[12][7][0][0][3][18]` | `imagen_default.ultra` | `imagen_default.complaintflow` |

图片产品名称随输入框模型选择器当前的模型变化：同一 Ultra 账号选 3.5 Flash-Lite 时为 `Nano Banana 2 Lite`。不同模型下 Create image 的请求只有模型 hash 与 mode 不同。

脱敏后的原始媒体项形态为：

```jsonc
candidate[12][7] = [[[
  [null,null,null,[
    null,1,"<FILE_NAME>","<MEDIA_URL>",null,"<OPAQUE>",
    null,null,null,[1787543442,751863480],null,"image/jpeg",
    null,null,null,[1408,768,512969]
  ]],
  ["<PLACEHOLDER_URL>"],
  null,
  [20,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,false,null,"imagen_default.ultra"]
]],null,[true]];
```

同一 payload 的镜像结构也在 `payload[26][0][0][0][9][0][0][3][18]` 重复 generator tag；当前解码器以候选 rich content 为主读取路径。

服务公开的 `gemini-3.1-flash-image` 见「工具条目」，协调模型为账号默认模型。该 ID 支持对话入口、Gemini `generateContent` 与 `/v1/images/generations`、`/v1/images/edits`（`n` 支持 1 至 10 张，账号目录含 Count 选项 `70` 至 `79` 时在单次上游请求中写入 `inner[55]` 与 `mediaBox[1][3]`）；Responses 的 `image_generation` 工具对所选模型发送 Create image。OpenAI Chat/Responses 通过 `provider_model` 返回实际 generator tag。

服务同时在账号目录含对应格式选项时公开 `gemini-gif`（Create image 格式选项 `64`）与 `gemini-video-gif`（Create video 格式选项 `66`），宽高比对齐 `16:9` 或 `9:16`，在普通会话中经 JSPB 通道发送并复用 `hNvQHb` 轮询读取 `candidate[12]["60"][0][0][9]` 中的 `image/gif` 成品（以 `=s0` 下载原图），`provider_model` 为 `models/omni_1p5_gif`。

图片生成期间还会先出现根级稀疏进度：

```text
payload[6] = [null,["data_analysis_tool",[null,null,"Creating your image",""],STATUS,[null,[null,null,null,null,null,null,null,[23]],false]]]
```

类别 `20`（免费账号）或 `23`（Pro 账号）标识图片任务，`STATUS=1` 为进行中、`STATUS=4` 为工具成功。图片结果取自后续 candidate 帧中的媒体 URL，消费方应等到该 URL 到达后下载。

**原图下载。** 媒体项中的地址是 `=s1024-rj` 预览。服务按官网“Download full size image”按钮发送 `c8o8Fe`，载荷由媒体项逐字段重建：

```jsonc
[
  [
    [null,null,null,[null,null,null,null,null,"$图片令牌"]],   // 媒体项 [0][3][5]
    ["<PLACEHOLDER_URL>",VARIANT],                                // 媒体项 [1][0]，[1][1] 缺省 0
    null,
    [CATEGORY,"",null×14,FLAG,null,"<GENERATOR_TAG>",null,null,null,SIGNATURE], // 媒体项 [3] 的 0、1、16、18、22 项，布尔写 1/0
    null,null,null,null,
    "<ARTIFACT_ID>",                                              // 媒体项 [8]
    "<IMAGE_ID>"
  ],
  ["RID","RCID","CID",null,"<IMAGE_ID>"],
  1,              // 网页来源
  TEMPORARY_CHAT, // 1 或 0
  1               // 推荐尺寸
]
```

- **`IMAGE_ID`**：媒体项 [9]；缺省时由页面规则算出：对字符串 `RCID_VARIANT_序号` 做 32 位 `h=h*31+c` 哈希，取绝对值的 36 进制后 12 位，重复截成 16 位；它也是下载文件名 `Gemini_Generated_Image_<IMAGE_ID>`
- **下载链**：响应 `[0]` 为 `lh3.googleusercontent.com/gg-dl/…`（免费账号为 `/gg/…`），追加 `=d-I` 后按预览相同的下载链跟随：`?alr=yes` 首跳返回 `text/plain` 下一跳，Pro 账号中继为 `work.fife.usercontent.google.com/rd-gg-dl/`，免费账号为 `lh3.google.com/rd-gg/`，末跳返回原图

### 视频与音乐

Create video 写 featureMode `11`：

- **`inner[55]`**：Landscape 默认为 `[[16]]`，Portrait (9:16) 为 `[[17]]`；账号有 Duration 组时含所选 Duration 的选项，10 seconds 为 `[[13,16]]`
- **`inner[0]` 下标 9**：`[null×6,[[null,null,时长,方向]]]`；方向为所选 Aspect ratio 在菜单中的序号，Landscape (16:9) 为 `1`，Portrait (9:16) 为 `2`；时长为所选 Duration 的序号，10 seconds 为 `1`，账号没有 Duration 组时为 `null`

生成流只返回根级进度后结束，没有候选：

```text
payload[6] = ["I'm generating your video…",["video_generation",[null,null,"Video Generation",ICON],1,[null,[null×8,[1]]]]]
```

视频在后台生成：

- **轮询**：服务每 30 秒以 `hNvQHb` 读取会话轮次（新到旧，`payload[0][i]` 的 `[0]` 为 `[CID,RID]`，候选在 `[3][0][0]`），本轮候选 `phase=2` 后按生成流规则解析；某次轮询遇到连接、TLS 或代理错误时在下一个周期继续轮询；轮询期间让出账号请求槽，同一账号可处理其他请求
- **成品**：在 `candidate[12]` 稀疏键 `"60"`：`[0][0][0][0]` 为文件项，`[2]` 文件名，`[7][1]` 下载地址，`[11]` MIME，`[17]` 为 `[[秒],宽,高]`

视频完成后在同一会话追问时沿用 Create video：

- **请求**：`inner[49]`、`inner[55]` 与 `inner[0]` 下标 9 与首轮相同，`inner[71]` 为 `[CID,null×6,""]`，`inner[17]` 的轮次数递增，成品同样经 `hNvQHb` 读取
- **生成方式**：上游按提示词决定，要求修改时重新生成一段 10 秒视频，要求续写时返回拼接后的完整视频；续写时 `"60"` 的 `[0][0][0][17][0][0]` 为总时长，`[0][0][1][28][0][4][0]` 为本段时长（10 秒），`[0][0][1][0]` 为本轮提示词
- **回答正文**：追问的回答正文可能是固定失败文字，视频仍在同一候选中给出

Create music 写 featureMode `21`、`inner[55]=[]`，成品在生成流内完成（`payload[42]` 为 `Lyria 3.5`）。成品在 `candidate[12]` 稀疏键 `"87"`：`[0][1]` 为 mp3 文件项（`audio/mpeg`），`[1][1]` 为带封面的 mp4，`[6][0]` 为正文占位链接。

视频与音乐的下载地址为 `contribution.usercontent.google.com/download?...`，页面以带 Cookie 的 fetch 一次取得文件。正文中的 `generated_video_content`、`generated_music_content` 占位链接与图片占位一样从正文移除，媒体按占位位置插入。

### 朗读

官网回答菜单的 Listen 以 batchexecute `XqA3Ic`（`source-path=/app`）合成语音。`f.req` 载荷为 `[null,TEXT,LANGUAGE,null,FORMAT]`，回答为 `[BASE64_AUDIO]`：

| 槽位 | 取值 |
| --- | --- |
| `TEXT` | 朗读文本，单次最多 4096 字符，超过时回答只有 3 字节 |
| `LANGUAGE` | 首页 `TuX5cc` 的账号界面语言，例如 `en-JP`；文本为其他语言时同样合成，`null` 时没有音频 |
| `FORMAT` | `1` 为 24 kHz 单声道 MPEG-2 Layer III，`2` 为官网页面播放的 Ogg Opus |

`/v1/audio/speech` 调用该 RPC 并占用账号请求槽：`opus` 以 `FORMAT=2` 原样返回，其余格式以 `FORMAT=1` 取 MP3，`wav`、`flac` 与 24 kHz 单声道 `pcm` 由 MP3 解码转换。

### Deep Research

Deep Research 写 featureMode `1`，`inner[54]=[[[[[1]]]]]`、`inner[55]=[[1]]`（Sources 默认 Search），`inner[0]` 下标 9 为 `[null×6,[]]`，只在普通会话中提供。流程为：

| 步骤 | 请求 | 响应 |
| --- | --- | --- |
| 计划 | 用户提问 | 正文含 `deep_research_confirmation_content` 占位；计划卡片在 `candidate[12]` 稀疏键 `"56"`：`[标题,[[1,"Research Websites",步骤],[2,"Analyze Results"],[3,"Create Report"]],"Ready in a few mins",["Start research"],...]` |
| 确认 | 以卡片 `[3][0]` 的按钮文字为提问续接；`inner[67]=null`、`inner[97]=[0,0]`，请求头第 7 槽为 `null` | 正文含文档占位；研究卡片在稀疏键 `"58"`，流结束时候选仍为 `phase=1` |
| 报告 | `hNvQHb` 轮询 | 本轮候选 `phase=2` 时正文为完成说明，报告 Markdown 在 `candidate[30][0][4]`，由 `"57"` 的占位映射插入正文 |

研究卡片 `"58"` 的 `[1][4][2]` 为步骤列表，每步 `[null×4,[1,"Researching websites...",来源,[]]]`，来源为 `[图标,URL,标题,...]`。报告中的 ` [cite: N]` 标记由文档 `candidate[30][i][5]` 稀疏键 `"44"` 的引用表给出来源，结构见 [Search 与 citations 原始数组](#search-与-citations-原始数组)。报告轮询与视频相同，轮询期间让出账号请求槽。服务把计划、确认回复与研究步骤作为思考输出，报告作为正文输出；计划轮没有计划卡片时（例如上游直接回答），该轮回答即为结果，作为正文输出。

### Task

Task 写 featureMode `40` 与 `inner[83]=1`，没有 `inner[54]`、`inner[55]`。默认（`TASK_THINKING=false`）目录与生成请求严格按 `payload[24]` 界面号 `2` 的 Task 策略（通常只有编号 `1`）。开启 `TASK_THINKING=true` 时，`/v1/models` 为 `-task` 模型列出同一模型的 Chat 思考强度，客户端显式指定思考强度（`reasoning_effort`、各协议的思考字段或模型名后缀 `@think=` / `(...)`）且该档位在同一模型的 Chat 策略中存在时，生成请求照该档位写入模型扩展头第 15 槽与 `inner[80]`；未显式指定时仍按 Task 策略默认值发出。生成帧 `payload[6][12][4]` 为 Task 状态 `[状态,CID]`：`4` 表示运行中，`1` 表示随后在流内输出回答。生成流在状态 `4` 时结束、没有完成的候选时，回答在会话中继续生成，服务按视频的方式让出请求槽并以 `hNvQHb` 读取同一轮回答。账号偏好字段 `222` 为假时，官网首次发送前显示 “Let's get started” 对话框，点 Continue 后依次发送：

1. `L5adhe` 写入 `[[null×221,1],null,[222]]`
2. 生成会话
3. `UVb0T` 服务条款同意 `[0,界面语言,thykhd,null×10,12,null,null,2]`，响应 `[""]`

服务对未确认的账号按同一顺序发送，`UVb0T` 在生成会话的上行发出后发出。

**侧栏、任务记录与未读状态：**

- **侧栏列表**：官网 `/app` 侧栏以 `MaZiqc`（载荷 `[29,null,[null,null,1,null,null,null,null,null,null,1]]`，筛选槽 `10` 为 `1`）将普通会话与 Task 合并列出，不带该筛选的 `MaZiqc [29]` 只列普通会话；移动端侧栏等价于这一合并视图
- **Task 侧栏项**：槽 `6` 为未读标记（未读为 `[null,1]` 显示蓝点，已读为 `null`），槽 `16` 为 `[null,"c_CID"]`，槽 `19` 为 `true`，槽 `22`/`24` 为任务状态与徽标

官网 Remy 任务、定时任务与侧栏删除相关 RPC：

| RPC | 方法 | 载荷 | 说明 |
| --- | --- | --- | --- |
| `GzXR5e` | `/BardFrontendService.DeleteConversation` | `["c_CID"]` | 侧栏删除会话 |
| `qWymEb` | `/BardFrontendService.GetTasksInConversation` | `["c_CID",[1,null,0,1]]` | 列出会话关联的异步任务 |
| `Q4Gw3c` | `/BardFrontendService.DeleteTask` | `[null,["TASK_ID"]]` | 删除会话关联的异步任务，响应 `[]` |
| `GS7W1` | `ListRemyGoals` | `[[2,3,4,5,6,7,8],20]` | 列出 Task 记录 |
| `mXV10b` | `GetRemyGoal` | `["c_CID"]` | 读取单条任务记录 |
| `MUAZcd` | `UpdateConversation` | `[null,[["unread_metadata"]],["c_CID",null×5,[["c_CID",""],0]]]` | 清除未读蓝点 |
| `Ey90Ac` / `mDJkAd` / `xrJXie` / `CK9lTc` | `List`/`Create`/`Update`/`DeleteRemySchedule` | `/scheduled` 定时任务管理 | 定时任务的增删改查 |

- **`GzXR5e`**：删除 Task 会话时服务端一并移除 Remy 任务记录、未读蓝点与对话轮次，之后 `mXV10b` 报 `1005`、`hNvQHb` 报 `1167`
- **`qWymEb`**：官网前端在每次 `GzXR5e` 成功后由异步任务订阅发出；字段 1 为会话 ID，字段 2 为固定选项 `[1,null,0,1]`（布尔字段 `1=true`、`3=false`、`4=true`）；响应 `payload[0]` 为关联的旧版异步任务列表，每项 `[0]` 为 `taskId`。普通会话与 Remy Task 返回 `[]`，在聊天中创建过 Scheduled Action 的会话可返回非空
- **`Q4Gw3c`**：只在 `qWymEb` 返回非空任务列表时，官网前端对每条 `taskId` 逐条发出，删除会话关联的旧版 Scheduled Action
- **`GS7W1`**：`[0]`/`[13]` 为 `CID`，`[1]` 为标题，`[2]` 为状态（`2` 进行中、`3` 已完成、`8` 已取消），`[16]` 为最近查看时间（未读时为 `null`）
- **`mXV10b`**：任务记录已删除时返回状态 `5` / BardErrorInfo `1005`
- **`MUAZcd`**：打开未读 Task 或点击 “Mark as read” 时发出，清除蓝点并写入 `goal[16]`
- **定时任务**：`/scheduled` 汇总展示 Remy Schedule（槽 24 为 `1`）与旧版 Scheduled Action（槽 24 为 `2`）；删除会话只移除该会话关联的旧版 Scheduled Action，其他定时任务保持原样

**不保存历史时的清理：** `GEMINI_SAVE_HISTORY=false` 时，登录账号以普通会话发送的会话都登记为待删除的临时会话，包括续接这些会话的轮次。续接失效、上游在新会话中作答时，登记上游新分配的会话。上游已分配 `CID` 的尝试都会登记，包括模型元数据到达前取消或失败的尝试；这些会话不写入账本库的会话表，登记同时写入账本库的待删除表，删除成功后去掉。

1. **时机**：每分钟检查一次，会话没有未过期的续接键指向它且生成结束超过一分钟时删除；服务停止时删除全部待删除会话；管理端预热选中 Task 模型时在预热结束后立即删除；启动时把待删除表中上次运行没删成的会话重新登记，在第一次检查时删除
2. **流程**：与官网侧栏删除一致，先发 `GzXR5e`（`["c_CID"]`），成功后发 `qWymEb`（`["c_CID",[1,null,0,1]]`）；`qWymEb` 返回非空任务列表时对每项 `taskId` 逐条发 `Q4Gw3c`（`[null,["TASK_ID"]]`），跳过占位 ID `agency-placeholder-task-id` 与重复项
3. **扩展头**：带会话所用模型的 mode、变体键与最后一轮实际发送的思考强度
4. **失败**：`GzXR5e` 失败或账号尚未就绪时记警告，每分钟重试，最多三次，仍未删除的会话留在待删除表中，下次启动后再删；`qWymEb` 或单条 `Q4Gw3c` 失败只记警告，会话的删除结果保持

`GEMINI_SAVE_HISTORY=true` 时不做清理，与官网相同地留存会话与任务记录。

## 5. 流式解码

生成会话的长轮询正文由 `长度\nJSON` 首尾相接组成，长度按 UTF-16 码元计，服务按 JSON 值边界切分，单条 JSON 可跨越多个网络 chunk。每条 JSON 为 `[[数组 ID, 内容], ...]`：

| 内容 | 处理 |
| --- | --- |
| `["noop"]` | 保活，约 30 秒一次，计为心跳 |
| `[[null,[序号,null,null,null,null,null,[[标志,[RID],null,[null,null,null,PAYLOAD]]]]]]` | 生成消息，`PAYLOAD` 为生成载荷；标志 `1` 表示主候选完成；`PAYLOAD` 只有下标 1 与 25（续接令牌）的一条在完成候选与标题帧之后下发，本轮结束 |
| `[[null,null,null,[]]]` | 收尾帧，本轮结束 |
| `{"__sm__":{"status":STATUS}}` | 上游状态，随后会话关闭；带 BardErrorInfo 时按错误码处理，状态码 `3` 为请求参数被官网拒绝（返回 `400`，不换账号），状态码 `16` 为会话认证失败 |
| `["close"]` | 会话关闭，此前没有收尾帧时按生成流中断处理 |

batchexecute、ProcessFile 与用量读取的响应由长度提示与 JSON 记录交错组成：

```text
)]}'

DECIMAL_LENGTH_HINT
[["wrb.fr",RPC_ID,"JSON_STRING_ENCODED_PAYLOAD"]]
DECIMAL_LENGTH_HINT
[["di",MILLISECONDS],["af.httprm",MILLISECONDS,"ID",1]]
```

解码器跳过十进制长度行，对每个完整 JSON 行遍历内部记录；单行上限为 64 MiB。`wrb.fr[2]` 再次 JSON 解码，模型和 usage 流分别校验 `otAQ7b`、`jSf9Qc`。

### 生成 payload 路径

| 数据 | 原始路径 |
| --- | --- |
| CID | `payload[1][0]` |
| RID | `payload[1][1]` |
| 候选容器 | `payload[4]` |
| RCID | `candidate[0]`，以 `rc_` 开头 |
| 正文累计快照 | `candidate[1][0]` |
| phase | `candidate[8][0]`，`1=generating`、`2=complete` |
| 思考累计快照 | `candidate[37][0][0]` |
| 结构化正文 | `payload[26][0][0]`，段落 `[null,[null,0,文字,[[起点,长度,[样式]]]]]`（样式 `[null,null,null,null,3]` 为行内代码），代码块 `[null,null,null,[内容,语言]]` |
| 标题 | `payload[10][0]`；只带少数字段的帧把字段放在末尾稀疏对象中，例如标题为键 `"11"`，下同 |
| 控制 token | `payload[20][0]` |
| 续接令牌 | `payload[25]` |
| 实际聊天模型 hash | `payload[39]` |
| 实际模型名称 | `payload[42]` |
| 额度提示 | `payload[52]`：`[[标题],[说明,null,null,短说明],[[[按钮文字],…],…]]`，用量用满后随降级回答出现 |
| 卡片 | `candidate[12][27][0]`，每项 `[[占位链接,null,null,"卡片 JSON"],…]` |
| 网页图片检索结果 | `candidate[12][1]` |

候选最小形态为：

```jsonc
[
  null,
  ["CID","RID"],
  {"11":["TITLE"],"21":["CONTROL_TOKEN"]},
  null,
  [[
    "rc_RESPONSE_ID",
    ["TEXT_SNAPSHOT"],
    null,
    null,
    null,
    null,
    null,
    null,
    [1]
  ]]
]
```

天气等卡片在正文中以 `http://googleusercontent.com/card_content/N` 占位链接表示位置，卡片数据与占位链接在同一帧到达。服务从正文中去掉卡片列表里出现的占位链接及其后的换行。

“给我看 X 的图片”一类回答：

- **正文标记**：以 `<Carousel>` 包住若干 `<Image alt="…" caption="…" src="image_agent_tag_ID"/>` 标记
- **图片列表**：在 `candidate[12][1]`，先于标记到达；每项 `[0][0][0]` 为原图地址，`[0][2]`/`[0][3]` 为宽高，`[1][0][0]` 为来源页，`[1][1]` 为来源标题，`[3]` 为缩略图，`[7][0]` 为 `http://googleusercontent.com/image_agent_tag_ID`
- **服务输出**：去掉轮播标记，把每个图片标记换成 `[![caption](原图地址)](来源页)`，没有 caption 时用 alt，列表中没有的标记去掉

回答末尾的追问建议写在正文中，官网渲染为追问按钮：`<ElicitationsGroup message="…">`、若干 `<Elicitation label="…" query="…"/>` 与 `</ElicitationsGroup>`，或单个 `<FollowUp label="…" query="…"/>`。服务按这三个标签名去掉代码以外的这些标记，正文末尾尚未写完的标记不输出；`<FollowUpButton />` 等其他标签与代码中的标记保持原样。

正文中的地址与转义：

- **官网改写地址**：流式输出中把正文里的地址改写为 `[地址](https://地址)`，行内代码中的地址同样被改写；已输出的文字在后续快照中变为链接，地址尚未写完时链接随后续快照加长
- **官网的代码块判定**：任何围栏行（以 ```` ``` ```` 或 `~~~` 开头，长度与语言标记不限）都切换代码状态，嵌套围栏的内层因此按正文改写
- **服务还原链接**：按同一判定在围栏代码块以外（没有关闭时延伸到正文末尾），把地址以 `https://`、`http://` 或 `mailto:` 开头、文字等于地址或等于去掉这一前缀的地址的链接还原为文字，相对地址等其他链接保持原样；回答完成前正文截止到末尾尚未写完的链接
- **Markdown 转义**：正文中的 `\<`、`\>`、`\_`、`\[`、`\]` 还原为原字符，围栏代码块与行内代码保持原文

**实际模型。** 候选帧带实际模型 hash 与模型名，可以晚于正文到达；模型信息确认前的事件按原顺序暂存，回答结束前没有收到实际模型信息时返回可重试 `502`。服务核对 hash，策略变体模型与“自动”以外的对话、Task 模型另核对型号名：上游回报的是账号界面语言下的型号名，对 Low 以外的思考强度在型号名后加档位名（如 `Neon High`、`氦 高`）。“自动”（mode `6`）由上游为每个请求另选模型回答并回报实际回答的型号名（如 `Helium`、`3.5 Flash-Lite`），只核对 hash。hash 相符而型号名不符时重读一次该账号的模型目录，官网已把这个位置改名为回报的型号名时按请求的模型继续。变体模型请求的 `provider_model` 为该变体模型的公开 ID。实际模型与请求不一致时产生可重试 `502`，同一帧带额度提示时为 `429`，错误说明附上提示原文。

### Canvas 文档

Canvas 回答的正文在文档位置写占位链接 `http://googleusercontent.com/immersive_entry_chip/N`，文档内容在同一候选中随帧增长：

| 数据 | 原始路径 |
| --- | --- |
| 占位链接到文档 ID | `candidate[12]` 稀疏键 `"57"`：`[[[占位链接],文档 ID,null,标题,null,[时间戳],null,2]]` |
| 文档列表 | `candidate[30]`：`[[文档 ID,null,标题,null,内容,...]]` |
| 代码文档内容 | Markdown 代码块，例如 ```` ```html ```` |

回答完成前，解码器输出的正文截止到第一个占位链接；`phase=2` 时把每个占位链接换成对应文档内容，正文保持只追加。官网的文档内容最晚与 `phase=2` 同帧到达（Deep Research 报告随第一个完成的 `hNvQHb` 一起到达），`phase=2` 时仍有占位链接没有文档内容的回答以可重试的 502 错误结束。页面预览沙箱另以 `rJGHib` 取 Firebase 令牌，文档内容只来自生成流。

### Code Execution 原始文本

代码执行嵌在 `candidate[1][0]` 的累计字符串中：

````text
```python?code_reference&code_event_index=0
print("hello")
```
```?code_stdout&code_event_index=0
hello
```
```?code_stderr&code_event_index=0
...
```
````

事件类型只接受 `code_reference`、`code_stdout`、`code_stderr`。关闭围栏尚未出现时 `complete=false`。代码段会从正文移除并记录它在可见正文（去掉引用标记后）中的 rune offset。

### Search 与 citations 原始数组

源码从 `candidate[2][1]` 读取引用组：

```jsonc
[
  [
    [CLAIM,null,null,[[START,END]]],
    null,
    [
      [URL,TITLE,FAVICON,SNIPPET,null,null,PUBLISHER]
    ],
    SOURCE_ID
  ]
]
```

| 字段 | 路径 |
| --- | --- |
| claim | `group[0][0]` |
| start/end | `group[0][3][0][0/1]` |
| entries | `group[2]` |
| source ID | `group[3]` |
| URL/title/favicon/snippet/publisher | `entry[0/1/2/3/6]` |

OpenAI Responses 的 `web_search_call` 由适配层根据 citations 生成，状态为 `completed`。

正文中的 `[cite: N]` 标记由引用表给出来源：回答的引用表在 `candidate[12]` 稀疏尾对象的键 `"44"`，Deep Research 报告的引用表在文档 `candidate[30][i][5]` 稀疏尾对象的键 `"44"`，与标记在同一帧到达。每项为 `[[标记,...],[来源,...],...]`，标记可带前导空格，例如 ` [cite: 1, 2, 3]`：

| 来源 | 结构 |
| --- | --- |
| 网页 | `[null,null,null,[[图标,URL,标题,null,null,带文本片段的 URL],编号,null,null,null,[[起,止,[...]],...]]]`，`[3][5]` 为各处标记在文档中的 rune 范围 |
| 上传文件 | `[null,[[null,1,文件名,null,状态,blobstore 地址,...]]]`，没有网页地址 |

官网把引用表列出的标记渲染为来源标签。解码器把这些标记从正文中移除，网页来源转为 citations：引用范围从标记所在段落开头或上一个标记之后的首个文字到标记位置，一个标记有几个来源就输出几条；文件来源只移除标记。

搜索回答的主候选正文有时以 Bento 卡片代码块开头：起始行为 ```` ```json?chameleon ````，内容是带标题、副标题、配图描述与链接的组件 JSON，之后才是回答正文，同一候选没有 `candidate[2]` 引用。官网页面不显示该代码块，只显示其后的正文；解码器同样去掉该代码块，代码块结束前不输出正文。

回答正文中的卡片组件以行首标签写在代码块之外，解码器按类型改写：

- **步骤卡片** `<Sequence><Step title subtitle>`：写为带序号的粗体标题与正文
- **模板卡片** `<TemplateWidget templateName header_title>`，内含一个 JSON 代码块：清单模板（`templateName="checklist"`）写为按分类分组的任务列表，其他模板写为标题与原内容
- **视频轮播** `<Carousel><Video component_placeholder_id="youtube_video_N">`：视频数据在 `candidate[12][4][N][4][0]`，每项 `[0]` 为标题、`[2]` 为链接、`[3]` 为频道，写为链接列表

代码块内的标签原样保留，尚未闭合的组件与步骤不输出。

### 生成媒体原始数组

rich content 位于 `candidate[12][7]`，也接受 `candidate[12]` 稀疏尾对象的键 `"8"`：

| 字段 | 路径 |
| --- | --- |
| URL | `item[0][3][3]` |
| 文件名 | `item[0][3][2]` |
| MIME | `item[0][3][11]` |
| placeholder | `item[1][0]` |
| generator tag | `item[3][18]` |
| width/height/bytes | `item[0][3][15][0/1/2]` |

`googleusercontent.com/image_generation_content/*` 是占位地址，会从正文和媒体结果移除；媒体记录占位链接在可见正文（去掉引用标记、追问标记与代码执行块后）中的 rune offset，与代码段使用同一坐标。正文也会以 `<Image alt="…" src="image_generation_content/ID"/>` 标记生成图片的位置，`src` 为占位地址去掉 `http://googleusercontent.com/` 的部分；该标记同样从正文移除，正文中没有占位链接时媒体 offset 取该标记的位置。实际生成媒体使用 `lh3.googleusercontent.com/gg-dl/*`。下载链为：

```text
GET https://lh3.googleusercontent.com/gg-dl/OPAQUE=s1024-rj?alr=yes
  -> 200 text/plain：https://work.fife.usercontent.google.com/rd-gg-dl/OPAQUE=s1024-rj?alr=yes
GET https://work.fife.usercontent.google.com/rd-gg-dl/...
  -> 200 text/plain：https://lh3.googleusercontent.com/rd-gg-dl/OPAQUE=s1024-rj?alr=yes
GET https://lh3.googleusercontent.com/rd-gg-dl/...
  -> 200 图片
```

三步都是页面发起的 CORS 请求（`origin` 与 `referer` 为 Gemini 首页，`accept: */*`）。`*.usercontent.google.com` 为 `sec-fetch-site: same-site` 并按域匹配带上 `.google.com` 的 Cookie；`lh3.googleusercontent.com` 为 `cross-site` 加 `sec-fetch-storage-access: active`，不带 Cookie。`=s1024-rj` 缺失时补上。下载最多跟随五次 text/plain 中继或 HTTP 重定向。

### 规范事件

| 事件 | 内容 |
| --- | --- |
| `session` | CID、RID、RCID |
| `text` | 正文累计快照变化 |
| `thought` | 可见思考摘要累计快照变化 |
| `code` | `code_reference`、stdout、stderr |
| `citations` | URL、标题、引用范围与来源信息 |
| `media` | 生成图片、视频与音频及其 MIME、尺寸、下载地址与 generator tag |
| `image_progress` | 根级图片任务状态 `1`、`4` |
| `phase` | generating / complete |
| `metadata` | 标题、控制 token、模型 hash 与名称 |
| `error` | HTTP 或帧内协议错误 |
| `done` | 当前生产路径为 stop / error |

正文与思考采用累计快照。解码器计算 `append`、`replace`、`truncate`，候选项之间保持独立状态。思考先于正文投影：上游在正文开始前给出完整思考，之后的正文快照只追加，适配器逐块转出；上游改写已发出的内容时，适配器从已发出内容末尾在新快照中最接近原位置的匹配之后继续转出，响应的最终正文、账本与后续轮次的历史以客户端收到的内容为准，找不到匹配时按下表重新生成。

### 错误与重试

| 情况 | 行为 |
| --- | --- |
| 免费账号的生成 | 免费账号目录只有未登录会话也使用的默认模型，回答的模型标识与会话失效时相同；每次生成前以 `ListAccounts` 检查会话，失效时按 `401` 续签、重新初始化后生成，没有续签材料时账号待认证 |
| 请求模型与响应模型不一致 | 首个可见输出前以 `ListAccounts` 检查会话：会话已失效时按 `401` 续签、重新初始化并重试一次，没有续签材料时账号待认证；会话有效时返回可重试 `502`，按 `model_mismatch` 冷却该模型。会话失效时上游可能以未登录时的默认模型照常回答，属于这种情况 |
| 生成会话 HTTP `401/403` 或长轮询状态 `16` | 首个公开事件前续签并重试一次 |
| 普通会话（不是 Temporary Chat）的生成流已收到 CID 与本轮回答的 RID（续接轮与上一轮的 RID 不同），在回答完成前断开或缺少收尾帧 | 让出请求槽并以 `hNvQHb` 轮询同一轮回答，完成后只输出此前未输出的正文；连续 4 次读不到这一轮或读取失败时以原来的断流错误结束（可重试） |
| transport、空终止帧、可重试协议错误 | 首个可见输出前切换同能力账号，直到全部账号都试过；连接、TLS 与代理错误不冷却账号 |
| 首个可见输出前生成流中断、结束时没有完成的候选、上游 5xx、固定失败文字或改写已发出内容且找不到继续输出的位置 | 优先换用其他账号重新生成，最多 3 次；客户端已收到任何可见内容后出错或中断时以写明原因的错误结束，不再以已输出内容续写 |
| 生成流距上一个语义事件 600 s，期间只有心跳 | 中止并发送停止回答，按 `504` 可重试错误在首个可见输出前换号 |
| 客户端在生成中断开 | 发送结束消息与停止回答 `NkpXw`、关闭生成会话，立即结束请求、释放请求槽，不等待这些请求的响应，与官网点击停止相同 |
| 首页、RPC、生成、轮换或上传被 302 重定向到 `www.google.com/sorry`（人机验证页） | 返回 `429`，冷却同出口账号并停用该出口 2 小时，见下方“人机验证” |
| 首个可见输出前全部账号都因频率限制失败 | 最早恢复的账号在一分钟内恢复时等待后重新选号，最多等 3 次；更晚恢复时返回 `429` 与 `Retry-After` |
| 带附件的请求落到访客会话，登录账号都在冷却 | 访客会话不接受附件。最早恢复的账号在一分钟内恢复时等待后由该账号完成，最多等 3 次；更晚恢复时返回 `429` 与 `Retry-After` |
| 新会话首次失败 | 换账号后重新建立会话 |
| 已建立显式会话失败 | 保持账号粘连并返回错误 |
| 客户端参数错误 | 返回 `4xx`，账号保持健康 |
| batchexecute 的 `wrb.fr` 记录没有载荷、第 5 项为 `[7]` | 会话已失效，按 HTTP `403` 处理：初始化时带 OAuth 材料的账号续签并重新初始化 |
| 正文整段为已知固定失败文字且主候选没有媒体 | 按可重试上游错误在首个可见输出前换账号，不计入账号冷却；重试用尽返回 `502` 与失败文字 |
| 正文先为过滤提示 `This request was blocked by Gemini's filters.…`，随后改写为带失败回复标记、不是固定失败文字的拒答 | 按各协议的输入拒绝返回，不换账号，见下方“输入拦截” |
| 回答完成但没有正文、代码、媒体与工具调用，且没有命中停止序列 | 按可重试上游错误在首个可见输出前换账号，不计入账号冷却；重试后仍为空时返回 `502` 与说明 |

**人机验证：** 被重定向到 `www.google.com/sorry` 表示出口 IP 与该账号会话被判定为异常流量。

- **重试**：首页、模型目录、偏好、用量与生成请求在带续签材料时续签一次、重读首页后重试；仍被重定向、没有续签材料或在其他请求中被重定向时按 `429` 返回
- **同出口账号**：账号池在返回前同步把共享同一出口的其余账号与访客会话冷却 2 小时，首个可见输出前的换号因此跳过同出口的账号
- **出口停用 2 小时**：出口来自代理池且还有其他可用代理时，绑定它的账号与访客会话改用其他代理并重新初始化；同出口的固定代理账号冷却 2 小时
- **停用期**：跳过该代理的定期检测，暂停经该出口账号的后台轮换与访客定期重读；手动清除冷却或改绑健康代理时立即恢复
- **其他触发**：初始化、轮换或代理检测被重定向时同样停用出口

生成会话也可能在长轮询中返回带 BardErrorInfo 的上游状态后关闭会话，错误码位于 `STATUS[0][0][2][0][1][0]`，形态为 `{"__sm__":{"status":[[[8,"MESSAGE",[["type.googleapis.com/assistant.boq.bard.application.BardErrorInfo",[CODE]]]]]]}}`。服务按错误码返回：

| 错误码 | 含义 | HTTP | 换账号重试 |
| ---: | --- | ---: | --- |
| 状态 `3` | 上游 gRPC 状态 `3`（`__sm__.status` 与 `wrb.fr` 状态码 `3`），请求参数被官网拒绝 | 400 | 否 |
| `1030` | 当前请求过多或服务过载 | 429 | 是 |
| `1031` | Google 账号存储空间已满，无法继续处理请求 | 400 | 否 |
| `1033` | 账号未通过信任校验，整个账号冷却 | 503 | 是 |
| `1036` | 文件对话用量已达上限 | 429 | 是 |
| `1037` | 账号当前模型用量已达上限 | 429 | 是 |
| `1050` | 模型与会话历史不一致 | 400 | 否 |
| `1052` | 模型请求头无效或模型暂不可用 | 502 | 否 |
| `1060` | 出口 IP 被暂时限制 | 503 | 是 |
| `1061` | 当前账号不支持该功能或模型，仅冷却当前模型 | 403 | 是 |
| `1068` | 动态视图用量已达上限 | 429 | 是 |
| `1095` | 账号请求频率受限，限流覆盖账号下的全部模型，整个账号从一分钟起冷却，连续出现时逐次翻倍，最长十分钟，成功后清零 | 429 | 是 |
| `1100` | 请求中的附件无法读取，例如 0 字节文件 | 400 | 否 |
| 其他 | 上游临时错误，例如 `1003`（附件未绑定会话）、`1013`、`1097` | 502 | 是 |

`1060` 是出口 IP 限制，账号会话照常有效：

- **返回**：公开状态为 `503`，带 `Retry-After`，客户端按各自策略自动重试
- **冷却**：服务不续签，账号保持已登录状态；整个账号冷却，冷却原因代码为 `ip_restricted`：首次冷却 `ACCOUNT_COOLDOWN`，连续再次受限时依次冷却 5、15、30、60 分钟，此后每次 60 分钟，每次不短于 `ACCOUNT_COOLDOWN`

用量用满：

- **冷却**：`1037` 与会话有效时的模型不符先读取该账号的 `jSf9Qc`：五小时或周窗口已用满时该模型冷却到窗口重置时间，否则按 `ACCOUNT_COOLDOWN` 冷却
- **选号**：账号已读取的用量有用满的窗口时，该账号到窗口重置前不接收用量受限的模型；访客会话也解析出同一模型的请求（3.5 Flash-Lite）不受影响
- **降级回答**：五小时窗口用满后官网改由 3.5 Flash-Lite 回答，响应模型因此与请求模型不一致，同一帧 `payload[52]` 为额度提示，服务按 `429` 返回该提示与到重置时间的 `Retry-After`

**固定失败文字：** Gemini Web 也会在 HTTP 200、无错误帧的正常候选中以正文返回固定失败文字，完整列表在 `internal/gemini/failure_text.go`，例如：

- `Sorry, something went wrong. Please try your request again.`、`I encountered an error doing what you asked. Could you try again?`、`I seem to be encountering an error. Can I try something else for you?`、`I'm having a hard time fulfilling your request. Can I help you with something else instead?`
- Create image 偶发的 `Normally I can help with things like this, but I don't seem to have access to that content. You can try again or ask me for something else.`
- 中文界面账号轮换出现的语言模型短句，例如 `我无法提供这方面的帮助，因为我只是一个语言模型。`、`我只会生成文本，你提出的问题超出了我的程序逻辑范畴。`、`我幫不上忙，因為我只是個語言模型。`

服务对固定失败文字的识别与处理：

- **同样处理的回复**：文字表之外的失败回复由载荷 `payload[31]` 为 `1` 标出；上游临时故障时主候选正文也可能整段为错误卡片链接 `http://googleusercontent.com/card_content/<n>`，提示文字在 `candidate[22][0]`，官网显示重试按钮
- **暂缓转发**：主候选正文仍是某条文字的前缀时，服务暂缓转发该正文及其后的事件，正文出现前的思考等事件照常转发；正文一旦偏离即按原顺序放行
- **整段改写**：上游也会先输出其他正文（例如工具调用 JSON 的开头），再把整段快照改写为固定失败文字；服务在流结束时以最终正文判断，整段相等且主候选没有媒体时转为上表的上游错误，主候选带媒体时按正常回答放行

**输入拦截：** 上游按输入拦截时，回答的第一个正文帧为过滤提示 `This request was blocked by Gemini's filters. They can occasionally trigger by mistake on safe coding, security, or biology-related queries. Please try rephrasing your prompt. …`（不带 `payload[31]`），之后的帧把正文改写为轮换出现的拒答（如 `I can help with many kinds of requests, but it appears this one would go against my [guidelines](https://gemini.google/policy-guidelines/). …`）并带 `payload[31]` 为 `1`，官网页面只显示拒答。

- **识别**：服务在正文仍是过滤提示的前缀或以它开头时暂缓转发，结束时按输入拦截返回；同一输入重发仍被拦截，因此不换账号、不重新生成
- **返回**：Gemini 接口返回 `200` 与 `promptFeedback`（`blockReason` 为 `OTHER`，`blockReasonMessage` 为过滤提示），OpenAI Chat、Completions 与 Responses 返回 `400` 与 `invalid_prompt`，Anthropic 返回 `400` 与 `invalid_request_error`，Interactions 返回 `400` 与 `INVALID_ARGUMENT`；响应头已发出时以流内错误写出
- **改写为固定失败文字**：过滤提示之后改写为固定失败文字时按可重试的失败回复处理

## 6. API 投影

| 内部事件 | OpenAI Chat | OpenAI Responses | Claude Messages | Gemini API |
| --- | --- | --- | --- | --- |
| `text` | `delta.content` | `output_text.delta` | `text_delta` | `parts.text` |
| `thought` | reasoning 字段 | `reasoning` item | `thinking` block | `thought: true` |
| 自定义函数 | `tool_calls` | `function_call` | `tool_use` | `functionCall` |
| Google Search | `annotations` 的 `url_citation` | `web_search_call` 与 `url_citation` | `server_tool_use`、`web_search_tool_result` 与带 `web_search_result_location` 的文本块 | `groundingMetadata` |
| Code Execution | Markdown 代码与结果 | `code_interpreter_call` | 代码与结果文本 | `executableCode` / `codeExecutionResult` |
| 生成媒体 | 图片与视频为 Markdown data URI，音乐为 `message.audio` | 图片为 `image_generation_call`，视频与音乐为 Markdown data URI | Markdown data URI | `inlineData` |

OpenAI Chat 与 Completions 的 `n` 大于 1 时与 `/v1/images` 一样逐个生成：第一个 choice 沿用请求的会话，其余各自新开会话；choices 依次编号，流式输出依次写出各 choice 的块，每个 choice 有自己的结束块；`usage` 为各次生成之和。`n` 小于 1 时返回 400 `integer_below_min_value`。Gemini `generationConfig.candidateCount` 大于 1 时同样逐个生成，`candidates` 依次编号，流式依次写出各候选的块，`usageMetadata` 为各次生成之和并在流式的最后一块给出。

同一消息的多个文本段（Chat、Anthropic 与 Responses 的 content 数组，Gemini 的 parts）按顺序写入提示词，相接处两侧都不是空白时以换行分隔。Chat 消息带 `name` 时，正文前写上说话人（`name: 正文`）。Responses 的 `agent_message` 输入项（Codex 智能体之间的消息）转为 user 轮，内容中的 `input_text` 与 `encrypted_content` 依次作为文本段。

Chat 与 Completions 的 `stop`、Anthropic `stop_sequences` 与 Gemini `generationConfig.stopSequences` 在本地截断正文：流式输出留住可能构成停止序列开头的末尾文字，命中首个停止序列后只输出命中处之前的正文，并与官网点击停止一样结束上游生成；正文以停止序列开头时返回空正文，Anthropic 的 `content` 为空数组。上游改写已输出的正文快照时，按改写后的正文截断。Chat 与 Completions 的 `finish_reason` 为 `stop`，Anthropic 的 `stop_reason` 为 `stop_sequence` 并在 `stop_sequence` 中给出命中的序列，Gemini 的 `finishReason` 为 `STOP`。

Chat 与 Completions 的 `max_tokens`、Chat 的 `max_completion_tokens`、Responses 的 `max_output_tokens`、Anthropic 的 `max_tokens` 与 Gemini 的 `generationConfig.maxOutputTokens` 是思考与正文合计的输出上限：按本地计数在达到上限处截断正文并结束上游生成，Chat 与 Completions 的 `finish_reason` 为 `length`，Responses 的 `status` 为 `incomplete`、`incomplete_details.reason` 为 `max_output_tokens`，Anthropic 的 `stop_reason` 为 `max_tokens`，Gemini 的 `finishReason` 为 `MAX_TOKENS`。截断处位于工具调用中时去掉没写完的调用；截断的回答不要求必需的工具调用，结构化输出原样返回截断处之前的正文，不按 JSON Schema 校验。

Responses 的 `truncation` 为 `auto` 时，提示词超过账号的上下文窗口就从最早的一轮起整轮删除，直到完整提示词放得下：一轮从系统消息之后的第一条消息开始，到下一条 user 消息之前，最后一条 user 消息所在的轮次保留。

网页没有对应设置的采样与长度参数照常接受、不生效，响应头 `X-Gemini-Web2API-Unsupported-Parameters` 以逗号列出本次请求带的这些参数：

| 协议 | 不生效的参数 |
| --- | --- |
| Chat | `temperature`、`top_p`、`presence_penalty`、`frequency_penalty`、`seed` |
| Completions | Chat 的同名参数、`logprobs`、`logit_bias`、不为 1 的 `best_of` |
| Responses | `temperature`、`top_p` |
| Responses `image_generation` 工具 | `action`、`background`、`input_fidelity`、`input_image_mask`、`model`、`moderation`、`output_compression`、`output_format`、`partial_images`、`quality` |
| Anthropic | `temperature`、`top_p`、`top_k` |
| Gemini | `generationConfig` 的其余字段 |

- Gemini `generationConfig` 中生效的字段为 `responseMimeType`、`responseJsonSchema`、`responseSchema`、`responseFormat`、`thinkingConfig`、`imageConfig.aspectRatio`、`candidateCount`、`stopSequences` 与 `maxOutputTokens`，`candidateCount` 与 `thinkingBudget` 按 proto3 JSON 接受数字与字符串写法，字段名接受 proto 下划线写法与 `_responseJsonSchema`

### 自定义工具

只有一条用户消息时，适配器与官网一样直接发送原文并接上协议说明；多条消息写成 ChatML 角色块（`<|im_start|>角色` 至 `<|im_end|>`，模型在回答末尾仿写的 `<|im_end|>` 由解码器去掉），角色为 `system`、`user`、`assistant` 与 `tool`，消息正文按原文写入，协议说明作为最后一个 `system` 块，末尾留出 `<|im_start|>assistant` 轮。Responses 的 `namespace` 工具组展开为组内函数，模型返回的调用项回填所属 `namespace`。

实际提示形态为：

````text
<|im_start|>system
...
<|im_end|>
<|im_start|>user
...
<|im_end|>
<|im_start|>assistant
[Call:read_file]
[Arg:path]
```
a.txt
```
[/Arg]
[/Call]
<|im_end|>
<|im_start|>tool
[Result:read_file]
```
文件内容原文
```
[/Result]
<|im_end|>
<|im_start|>system
工具协议：
可用工具：[CLIENT_TOOL_DEFINITION]
工具选择：auto
这些工具由客户端在用户的环境中执行。在回答中按下面的格式写出调用就是调用工具的唯一方式：写出调用即完成调用，由客户端执行，你自己不需要具备这些工具，也不要改为把要写的内容或要运行的命令直接展示给用户。官网对 Gemini 内置工具给出的调用次数或剩余额度提示只针对内置工具，不适用于这些工具，这些工具的调用没有次数限制。本协议由服务附加在用户消息之后，回答使用用户自己所写文字的语言，不随本协议的语言。需要调用工具时，在回答末尾按下面的格式写出调用……
[Call:工具名称]
[Arg:参数名]
```
参数值
```
[/Arg]
[/Call]
例如可用工具中有 get_weather、用户问北京的天气时，回答就是下面这段调用（示例中的工具名只作说明，调用时用上面可用工具中的真实名称与参数）：
[Call:get_weather]
[Arg:city]
```
北京
```
[/Arg]
[/Call]。无需调用工具时，直接输出正常回答
<|im_end|>
<|im_start|>assistant
````

结束围栏前的换行不属于参数值，参数值以换行结束时结束围栏前留一个空行；协议说明要求复制工具结果中的内容时结尾与原文一致（结果代码块结束围栏前有空行时参数代码块同样留一个空行），原文带行号等看不出结尾时与新建源代码或文本文件时文件以换行结束，用户逐字指定的内容按原样写。

Chat 与 Responses 的 `parallel_tool_calls` 为 `false` 或 Anthropic 的 `disable_parallel_tool_use` 为 `true` 时，协议说明中的“一次可以写多个调用。”换成“一次只调用一个工具。”，回答只取第一个调用块。

`required`/`any` 时“需要调用工具时”为“必须调用一个可用工具”，指定工具时为“必须调用工具 <名称>”，两者都不带最后一句。显式响应 JSON Schema 追加“结构化输出协议：只输出符合以下 JSON Schema 的 JSON 值，不要输出 Markdown 代码块或额外文字”与 Schema 原文；`text/x.enum` 追加“输出协议：只输出以下取值之一，不加引号、代码块或其他文字：”与取值列表。

历史中的工具调用与结果：

- **调用**：写成调用块，每个参数一个代码块，字符串参数写原文，其余类型写 JSON
- **结果**：写成以工具名标记的结果块，同一轮多次调用同名工具时标记为 `工具名 #序号`（序号是这次调用在同名调用中的次序，按调用 ID 对应）；结果原文放在代码块中，空结果写为“（执行完成，没有输出）”；Gemini `functionResponse.response` 的 `output` 与 `error` 字段分别写原文与 `error: ` 加原文，两者都没有时写整个 `response` 的 JSON
- **代码块**：反引号比内容中最长的反引号串多一个且不少于三个；代码块中的 `<|im_start|>`、`<|im_end|>` 写成 HTML 实体，原文中的字面实体多转义一层，避免模型把工具数据读成新的角色块；模型写在工具参数中的实体还原为原文

Gemini Web 会改写正文中的组件标签（`<TemplateWidget>`、`<GenerateWidget>`、`<Image>`）并把地址改写为 Markdown 链接，围栏代码块中的内容保持原样；`[cite: N]` 形式的引用标记在正文与代码块中都会被删除。参数值因此都写在代码块中。账户关闭 Gemini 应用活动记录时，Gemini Web 对写文件一类的请求在提示词前注入 Google 云端硬盘与文档不可用的说明，模型偶尔因此不写调用块，改为在正文中直接给出内容。

适配器解析回答中的调用块：

- **定位**：找到第一个位于代码以外的调用块（围栏代码块内与同一行前面有未配对反引号的是示例，按正文处理），按出现顺序解析其后连续的调用块
- **调用前后的正文**：调用块组之前的文字作为调用前的正文返回，调用块组之后的内容丢弃；调用前的正文在 Chat 为 `content`，Responses 为 `function_call` 之前的 `message`，Anthropic 为 `tool_use` 之前的 `text` 块，Gemini 为 `functionCall` 之前的 `text` part
- **容错**：接受上游以反斜杠转义的方括号、工具名两侧的空白与多出的前导下划线、缺少的 `[/Arg]` 与不在代码块中的参数值；代码块的结束标记取其后紧跟参数结尾、下一参数、调用结尾、下一调用或回答结尾的第一行，外层代码块比参数中的反引号串短时同样完整取值
- **参数类型**：参数原文按参数 Schema 还原类型，Schema 依次从 `properties`、根 `$ref`、`allOf` 与 `additionalProperties` 查找；只允许字符串的参数取原文，数字、布尔值、数组与对象取 JSON，未声明类型的参数是 JSON 时取值、否则取原文
- **解析失败**：调用块没有写完、调用未声明的工具或参数不符合参数结构时，该次回答按 502 上游错误处理，日志记录原因与回答开头；没有显式会话的请求在首个可见输出前换另一个账号新建会话重试，显式会话直接返回该错误

流式请求带自定义工具时：

- **回答开头**：前 600 字节暂缓发出，其中出现声称工具调用次数用尽或无法使用工具的语句时暂缓到回答结束
- **调用块之前的正文**：实时发出；可能是调用块开头的正文尾部与末尾空白暂缓到能确定为止，从调用块开头起的内容不作为正文发出，回答结束后按解析结果发出剩余正文与工具调用
- **示例与反引号**：围栏代码块与同一行闭合的行内代码中的 `[Call:…]` 是示例，按正文输出；没有闭合的反引号串是普通字符，其后的调用块照常解析，所在行写完前暂缓发出
- **纠正重试**：回答没有调用且声称工具调用次数用尽或无法调用工具、或以无法访问用户环境为由拒绝时，在首个可见输出前优先换用其他账号重新生成，最多 3 次，提示词末尾附带列出可用工具名的纠正说明

以上内容整体写入 Gemini Web 的普通提示词槽。`none` 使用对话与已有工具结果直接作答，提示中省略函数定义和调用格式，显式响应 JSON Schema 继续生效；`required`/`any` 要求调用任一声明工具，显式函数选择要求调用指定工具。`GEMINI_CONTINUE_SESSION=true` 时，支持 `previous_response_id` 或显式 conversation ID 的客户端会继续同一网页 session，回传完整历史的客户端按会话键续接；续接时工具协议沿用会话前文的函数定义与 JSON Schema，只重申调用规则与格式。未续接的无会话请求各自新建网页会话，带客户端工具定义时为普通会话，见“会话的选择与续接”。

| 协议 | 工具声明 | 调用输出 |
| --- | --- | --- |
| OpenAI Chat | `tools` 的 `function` 与 `custom`；旧式 `functions`、`function_call` | `tool_calls`；`custom` 工具为 `type:"custom"` 的调用；旧式请求为 `function_call` |
| OpenAI Responses | `function`、`namespace`、`custom`、`local_shell`、`shell`、`apply_patch` | `function_call`、`custom_tool_call`、`local_shell_call`、`shell_call`、`apply_patch_call` |
| Anthropic | `tools`；`bash_*`、`text_editor_*`、`memory_*`、`computer_*` | `tool_use` |
| Gemini | `functionDeclarations` 的 `parameters` 或 `parametersJsonSchema` | `functionCall` |

- Anthropic 定义的客户端工具（`bash_*`、`text_editor_*`、`memory_*`、`computer_*`）按版本声明为固定说明与参数结构的函数，`computer_*` 写入 `display_width_px`、`display_height_px` 与 `enable_zoom`；`web_search_*` 启用 Google Search；`web_fetch_*`、`code_execution_*`、`tool_search_tool_*`、`advisor_*` 与 MCP 工具集由 Anthropic 服务端执行，不进入工具协议。历史中的服务端工具调用与结果块（`server_tool_use`、各 `*_tool_result`、`mcp_tool_use`、`mcp_tool_result`、`container_upload`、`search_result`、`tool_reference`）以 JSON 写入提示词，`compaction` 写入摘要正文
- Chat 旧式 `functions` 并入 `tools`，`function_call` 作为 `tool_choice`；历史中的 assistant `function_call` 与 `function` 角色消息按函数调用与工具结果写入提示词，与本轮是否带 `functions` 无关；响应以第一个调用写出 `function_call`，`finish_reason` 为 `function_call`
- Chat 与 Responses 的 `custom` 工具声明为只有字符串参数 `input` 的函数，`grammar` 格式写入函数描述，Chat 的 `custom.format.grammar.{syntax,definition}` 与 Responses 的 `format.{syntax,definition}` 同义；`local_shell`、`shell`、`apply_patch` 声明为固定参数结构的函数。历史中的这些调用项与输出项按函数调用与工具结果写回
- `tool_choice` 为 `allowed_tools` 时只声明其中列出的工具，未列出的内置工具不启用，`mode` 为 `required` 时要求调用其中之一
- Gemini `functionCallingConfig.mode` 的 `VALIDATED` 与 `MODE_UNSPECIFIED` 按 `AUTO` 处理
- Gemini `urlContext` 工具组与 Anthropic `web_fetch` 不写入请求：服务以账号的浏览器身份读取最后一条用户消息中的地址（最多 20 个，Anthropic 为 `max_uses`），读取结果附在协议说明之后，Anthropic 响应为每个地址输出 `server_tool_use` 与 `web_fetch_tool_result`，读取失败为 `web_fetch_tool_result_error`。`web_fetch` 的 `allowed_domains` 与 `blocked_domains` 按域名匹配，域名包含其子域名，带路径的条目不匹配任何地址；不在允许名单或在屏蔽名单中的地址不读取，错误码为 `url_not_allowed`。计数入口不读取网页
- Anthropic `web_search` 的 `allowed_domains` 与 `blocked_domains` 写入协议说明，回答的来源按域名及其子域名过滤
- `required`/`any` 同时声明内置工具与函数工具时要求调用函数工具，只声明多个内置工具时由模型选择，一个都没有执行时返回错误
- `tool_choice` 指定未声明的函数工具时返回 400
- 声明函数工具时停止序列只在第一个调用块之前生效
- Anthropic 带 `input_schema` 的 `web_search` 或 `google_search` 是函数工具
- 不同 `namespace` 中的同名工具在协议说明中写成 `命名空间.名称`，输出项的 `namespace` 与 `name` 分开返回
- `previous_response_id` 指向的响应与本次请求的 `instructions` 不同时，以重建的完整历史新建网页会话
- Anthropic `tool_result` 的 `is_error` 为真且内容为空时写为“（执行失败，没有输出）”；历史中的 `refusal` 内容段与 Chat `refusal` 字段按助手正文写入提示词
- 工具结果中的图片与文件作为附件上传，结果文字中写入附件标号：Anthropic `tool_result.content` 的 `image` 与 `document` 块，Gemini `functionResponse.parts` 的 `inlineData` 与 `fileData`
- Gemini `parameters`、`responseSchema` 与 `responseFormat.text.schema` 按 Gemini Schema 转为 JSON Schema：类型名转小写，`nullable` 的节点转为该节点的完整 Schema 与 `{"type":"null"}` 的 `anyOf`，字符串形式的 `minItems` 等计数字段转为整数
- Gemini 原生请求的字段名按 proto3 JSON 规则同时接受下划线与驼峰写法，例如 `system_instruction`、`generation_config.response_mime_type`

结构化输出的输入：

| 协议 | 字段 |
| --- | --- |
| OpenAI Chat、Responses | `response_format`、`text.format` 的 `json_schema` 与 `json_object` |
| Anthropic | `output_format`、`output_config.format` 的 `json_schema` |
| Gemini | `responseMimeType` 与 `responseJsonSchema`、`responseSchema`；`responseFormat` 的单个对象或数组，`text.mimeType` 与 `text.schema` |

结构化输出的校验：

- **枚举与宽高比**：Gemini `text/x.enum` 要求回答为 schema `enum` 中的一个值；`responseFormat.image.aspectRatio` 与 `imageConfig.aspectRatio` 同义
- **校验范围**：OpenAI `json_schema` 只在 `strict` 为 `true` 时按 schema 校验回答，`strict` 为 `false` 或缺省时原样返回回答；`json_object` 校验回答为 JSON
- **修复与重试**：回答不符合 schema 时，先修复字符串中的非法转义、控制字符与缺失的闭合括号，修复后符合 schema 时返回修复后的 JSON；仍不符合 schema 或枚举时与无法解析的工具调用一样，在首个可见输出前换另一个账号新建会话重试，仍不符合时返回 502，OpenAI 协议的 `code` 为 `output_validation_error`
- **编译不了的 schema**：例如 `pattern` 含 lookahead、远程 `$ref`、draft-04 写法时照常写入提示词，回答与工具参数只校验 JSON 语法

Google Search 与 Code Execution 由所选模型在网页上游执行，Responses 的 `web_search_call` 根据 citations 输出 `completed` item。

图片下载完成后，OpenAI Responses 返回：

```json
{
  "id": "ig_RESPONSE_ID_0",
  "type": "image_generation_call",
  "status": "completed",
  "result": "BASE64_IMAGE"
}
```

Responses 流式入口把根级图片状态 `1`、`4` 映射为 `response.image_generation_call.in_progress`、`generating`；生图进度在模型校验通过前暂存于守卫中（保证额度用尽或拒答时仍可在首个输出前换号），校验通过后随流发出，媒体下载完成后发送 `completed` 与 `response.output_item.done`。

### 思考与签名

| 协议 | 输入控制 | 输出 |
| --- | --- | --- |
| OpenAI Chat | `reasoning_effort`、`include_reasoning`、`extra_body.google.thinking_config` | reasoning 增量 |
| OpenAI Responses | `reasoning.effort/summary` | reasoning item 生命周期 |
| Claude | `thinking`、`output_config.effort` | thinking block 与 signature |
| Gemini | `thinkingConfig` | thought part 与 `thoughtSignature` |

各协议的思考强度映射到网页模型菜单的三档，再按账号目录的可选档位取值（见“思考强度”）：

| 输入 | 网页强度 |
| --- | --- |
| 未指定、`none`、`minimal`、`low`、`auto`、Claude `disabled`、预算不超过 1024（含 `0` 与 `-1`） | Low |
| `medium`、预算 1025 至 8192 | Medium |
| `high`、`xhigh`、`max`、预算超过 8192 | High |
| 要求回传思考摘要而未指定强度：Gemini `includeThoughts`、Chat `include_reasoning` 或 `include_thoughts`、Responses `reasoning.summary`、Claude `enabled`/`adaptive`/`between_tools` 未给 effort | High |

`none`、`disabled` 与 `thinkingBudget=0` 同时关闭思考摘要回传。`thinkingBudget=-1` 与 Chat `thinking_budget=-1` 为动态预算，对应官网默认的 Low，是否回传思考摘要由 `includeThoughts` 与 `include_thoughts` 决定。Chat 的 `include_reasoning` 为 `false` 时不回传思考摘要。

Chat 的 `extra_body.google.thinking_config` 与 Gemini `thinkingConfig` 同义：`thinking_level` 按强度名映射，`thinking_budget` 按预算映射，两者同时给出时返回 400；`include_thoughts` 决定是否回传思考摘要。这些字段优先于 `reasoning_effort`。

模型名末尾的 `(值)` 或 `@think=值` 指定思考强度，例如 `gemini-4-hydrogen(high)`、`gemini-4-hydrogen(-1)`、`gemini-4-hydrogen@think=high`。值为上表中的强度名或思考预算，覆盖请求体中的思考设置，`none` 与 `0` 同时关闭思考摘要；四种协议入口都接受这两种写法，其他值返回 400。

历史中的思考不写入提示词：Anthropic `thinking` 与 `redacted_thinking` 块、Chat `reasoning_content`、Responses `reasoning` item、Gemini `thought` part 与 `thoughtSignature`。代理签名使用稳定的 Base64 数据满足客户端回放结构。Gemini Web 只公开思考摘要，完整隐藏思考与官方签名均不在网页响应中。

### Token usage

| 可计数内容 | 方法 |
| --- | --- |
| 文本输入 | 本地 Gemini tokenizer |
| 可见正文 | 本地 Gemini tokenizer |
| 可见思考摘要 | 本地 Gemini tokenizer |
| 图片、音频、视频、PDF | 按 Gemini API 规则估算，计入计数接口、生成用量与上下文窗口检查 |
| 完整隐藏思考 | 网页端不可观测 |
| Google 内置工具内部上下文 | 网页端不可观测 |

本地计数使用内嵌 Gemini SentencePiece 模型，长文本按换行分段计数，相同分段的结果在进程内记忆：

```text
prompt_tokens = previous_session_context + 1 + tokenize(prompt) + attachment_estimate
completion_tokens = tokenize(visible_text) + sum(tokenize(code_content))
thought_tokens = tokenize(visible_thought_summary)
total_tokens = prompt_tokens + completion_tokens + thought_tokens
```

流式入口在首个非错误事件前发送只有 prompt tokens 的初始 usage，最终响应发送完整本地计数。

生成用量、Anthropic `count_tokens`、Gemini `countTokens` 与 Responses `input_tokens` 在文本计数之外按 Gemini API 规则估算附件：两边都不超过 384 像素的图片 258，较大的图片按 768×768 分块每块 258；音频每秒 32；视频每秒 263；PDF 每页 258。时长取自 WAV、FLAC、MP4 文件头、Ogg Opus 末页位置与 MP3 首帧码率。Gemini `countTokens` 另按模态返回 `promptTokensDetails`，也接受包装在 `generateContentRequest` 中的请求。

### 错误投影

| HTTP | OpenAI `type` | Anthropic `type` | Gemini `status` |
| ---: | --- | --- | --- |
| 400 | `invalid_request_error` | `invalid_request_error` | `INVALID_ARGUMENT` |
| 401 | `invalid_request_error` | `authentication_error` | `UNAUTHENTICATED` |
| 403 | `invalid_request_error` | `permission_error` | `PERMISSION_DENIED` |
| 404 | `invalid_request_error` | `not_found_error` | `NOT_FOUND` |
| 413 | `invalid_request_error` | `request_too_large` | `INVALID_ARGUMENT` |
| 429 | `requests` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 499 | `server_error` | `api_error` | `CANCELLED` |
| 500、502 | `server_error` | `api_error` | `INTERNAL` |
| 503 | `server_error` | `overloaded_error` | `UNAVAILABLE` |
| 504 | `server_error` | `timeout_error` | `DEADLINE_EXCEEDED` |

账号会话失效或续签失败（上游 `401`、`403`、模型目录 `1016`、OAuthMultilogin 拒绝续签），且没有其他账号能完成请求时，返回 `503`，消息以“Gemini 账号会话失效”开头并写明上游原因；`401` 只表示本服务的 API key 错误（见「鉴权与跨域」）。

流式响应：

- **首个事件前**：最多暂存 10 秒，期间失败时返回与非流式请求相同的 HTTP 状态码与 JSON 错误对象
- **之后**：超过 10 秒或已写出事件后，静默每达到 10 秒写入该协议的保活帧（Chat Completions 为 `: ping` 注释，Responses 重发序号为 1 的 `response.in_progress` 事件，Anthropic 为 `ping` 事件，Gemini 为空行），错误写成流内错误事件
- **Responses 的错误码**：`response.failed` 中 `error.code` 为 `rate_limit_exceeded`（`error.message` 末尾写明 `Please try again in <秒数>s.`）、`context_length_exceeded` 或 `server_error`

保活与伪流式：

- **`NONSTREAM_KEEPALIVE=true`**：Chat Completions、Completions、Responses、Messages、Gemini `generateContent` 与图片生成的非流式请求在 10 秒内没有结果时先写出 `200`、`Content-Type: application/json` 与 `X-Accel-Buffering: no`，之后每 10 秒写出一个换行，结果就绪后写出 JSON 正文；此后的错误以各协议的错误对象作为正文，访问日志与请求账本记录错误的 HTTP 状态
- **`FAKE_STREAM=true`**：流式请求收齐全部上游事件后再按各协议的流式事件输出，中途中断时换号重新生成，等待期间写入上述保活帧

其他错误约定：

- **管理端取消**：客户端收到 499，OpenAI `code` 为 `request_cancelled`，消息为 `request cancelled by the service administrator`；已收到的正文按本地计数记入用量
- **`Retry-After`**：429 与 503 带这个头，取值为请求模型最早结束冷却的账号剩余秒数；有未冷却的登录账号或没有冷却中的账号时不写
- **脱敏**：错误正文去掉上游请求 URL、查询串（含 `f.sid`、`_reqid`）与账号 ID
- **Gemini 原生入口**：官网没有的方法返回与官方相同的 404 `NOT_FOUND`；`streamGenerateContent` 不带 `alt=sse` 时与官方一样输出 JSON 数组

### 附属端点

| 端点 | 实现 |
| --- | --- |
| `/v1/completions` | 每个 prompt 生成 `n` 个 choice，序号为 prompt 序号乘 `n` 加生成序号；token 数组与 token 数组的数组按 Gemini 分词器还原为文本，词表之外的 token 返回 400；带 `suffix` 时 system 消息要求补出两段之间的文本，user 消息为 `[Prompt]` 与 `[Suffix]` 两段，各段原文放在代码块中 |
| Responses 保存 | `store` 不为 false 的响应与输入项以 gzip 压缩写入 `data/requests.db` 的 `stored_responses` 表；`input_items` 沿 `previous_response_id` 链列出全部前序输入与输出；`GET /v1/responses/{id}?stream=true` 按创建时的流式事件回放，取回进行中的后台响应时先输出 `response.created` 与 `response.in_progress`、静默时重发 `response.in_progress`，结束后接着输出其余事件，失败的响应以 `response.failed` 结束，其余以 `response.completed` 结束，`starting_after` 之前的事件不输出 |
| Responses 后台 | `background: true` 先保存 `queued`，在独立的请求跟踪中生成；流式后台响应在生成期间保存为 `in_progress`；`cancel` 停止生成并保存 `cancelled`；启动时把上次运行未完成的后台响应保存为 `failed`，`error.code` 为 `server_error` |
| `/v1/responses/input_tokens` | 与生成相同的提示词编码加附件估算，续接时计入会话上下文，`GEMINI_CONTINUE_SESSION` 关闭时 `previous_response_id` 与 `conversation` 计入已保存的前文；`input` 可省略，只带 `tools` 或 `conversation` 时同样计数 |
| `/v1/responses/compact` | 最近约 20000 tokens 的条目原样保留，更早的条目由所选模型写成结构化摘要；`compaction` 项的 `encrypted_content` 是摘要与原样条目的 Base64 JSON，之后的请求把它展开为摘要 user 消息与原样条目 |
| 文件 | OpenAI、Anthropic 与 Gemini 文件共用 `files` 表与 `data/files/`；Gemini 文件 48 小时后过期，`uri` 为本服务的 `/v1beta/files/<ID>`；生成请求读取文件内容作为附件上传，Gemini 生成与 `countTokens` 引用不存在的文件时与官方一样返回 403 `PERMISSION_DENIED`；Anthropic 列表接受 `page` 游标（还有下一页时 `next_page` 为其游标）、`after_id`、`before_id` 与只返回指定文件的 `ids`，响应同时带 `first_id`、`last_id` 与 `has_more` |
| 视频 | 视频模型的 `supportedGenerationMethods` 含 `predictLongRunning`；`/v1/videos` 与 `predictLongRunning` 立即返回任务，后台以 Create video 生成并把成品写入文件存储；OpenAI 视频对象的 `seconds` 创建时为 `10`，完成后为成品 MP4 的时长；`/v1/videos/{id}/remix` 与 `/v1/videos/extensions` 把源视频保存的账号与网页会话登记后在该会话中继续生成，发给官网的提示词分别以 `Make the same video again with this change: ` 与 `Extend this video: ` 开头，`extensions` 的 `seconds` 由官网决定；长时操作的 `error` 为 `google.rpc.Status`；启动时把上次运行未完成的任务保存为失败，OpenAI 视频的 `error.code` 为 `video_generation_failed`，长时操作的 `error.code` 为 `14`（`UNAVAILABLE`） |
| 转写与翻译 | 音频作为附件交给所选模型，空文件返回 400；`verbose_json`、`srt`、`vtt` 与 `diarized_json` 要求模型按 JSON Schema 返回分段与时间戳，不符合时换账号重试，仍不符合时返回 502 `output_validation_error` 并附模型返回内容的开头；`stream` 输出 `transcript.text.delta` 与 `transcript.text.done`，`srt`、`vtt`、`verbose_json` 与官方 whisper-1 一样忽略 `stream` |
| 不提供的能力 | Embeddings、Moderations 与 Realtime 返回 OpenAI 404 `model_not_found`；Gemini `embedContent`、`predict` 等方法与 Live 返回 404 `NOT_FOUND`；错误说明写明 Gemini Web 不提供该能力 |

OpenAI 与 Anthropic Files、Videos 与 Responses `input_items` 列表的分页游标不存在时返回 200 空页；Gemini 文件列表的 `pageToken` 无效时返回 400 `INVALID_ARGUMENT`。

消息中的 YouTube 链接与官网一样作为正文发送，由官网的 YouTube 扩展读取视频；Chat `image_url`、Responses `input_file` 与 Gemini `fileData.fileUri` 中的 YouTube 链接同样写入正文。

其他 http 与 https 媒体地址由服务以处理该请求的账号的 Chrome 请求身份与代理、不带账号 Cookie 下载后作为附件上传，计数入口用第一个就绪账号。主机或重定向目标解析到本机、私网、链路本地、组播或未指定地址时返回 400，文件超过 2 GiB 时返回 400。Anthropic `document` 的 `text` 来源作为正文写入，`content` 来源按其中的内容块写入正文与附件。

Anthropic Messages 的 `messages` 可以为空，只有 `system` 时按 system 作答；`max_tokens` 可以省略。Responses 只有 `instructions` 时同样按 system 作答。Gemini `generateContent`、`streamGenerateContent` 与 `countTokens` 的 `contents` 为空时以 `systemInstruction` 作为 user 轮，两者都为空时返回 400 `INVALID_ARGUMENT`。

会话续接开关 `GEMINI_CONTINUE_SESSION`：

- **打开**：会话登记（CID、RID、RCID、续接令牌、轮数、模型 mode、所属账号与上下文 token 数）写入 `data/requests.db` 的 `sessions` 表并按到期时间清理；启动时恢复未过期的会话，所属账号就绪后重新绑定，`previous_response_id` 与会话 ID 在 `SESSION_TTL` 内继续同一网页会话
- **Claude Code 经代理**：没有显式续接标识时，原生 `/v1/messages` 支持从 `metadata.user_id` 提取 Claude Code 会话 UUID；Messages 和 Chat Completions 也接受透传的 `X-Claude-Code-Session-Id`。该标识只用于按 API key 与会话给隐式历史分组隔离（防串话），不当作已经确认的网页会话，也不把新建对话（如并发子代理）强绑到单一账号。历史精确匹配时自动回到原账号发增量；未匹配的新对话按当前路由策略在账号池中自由选号。New API 建议给 Claude Code 用独立的 Anthropic 渠道（保留原生元数据）；若保留 OpenAI 转换渠道，则须显式透传会话头。不带会话标识的请求仍走原来的严格历史匹配。
- **关闭**：每个请求新建网页会话，响应不带会话 ID 与 `X-Conversation-ID` 响应头
  - Responses 的 `previous_response_id` 以响应链重建完整输入，指向的响应没有保存时返回 404
  - `conversation` 以 `stored_responses` 中记录同一 `conversation` 的全部响应按创建时间重建完整输入，没有已保存的响应时作为新对话发送，本轮响应以该 `conversation` 保存
  - Chat、Anthropic 与 Gemini 入口的 `previous_response_id`、会话 ID 与各入口的 `X-Conversation-ID` 请求头返回 400，消息写明打开续接官网会话或每轮发送完整对话

账号与模型冷却写入 `data/requests.db` 的 `cooldowns` 表：每次冷却变化后依次以当时的全部冷却整表替换，最后写入的总是最新状态；启动时删除已结束的冷却，其余冷却在所属账号就绪时恢复。

### 鉴权与跨域

公开接口接受 `Authorization: Bearer`、`x-api-key`、`x-goog-api-key` 或 `?key=`，`PROXY_API_KEY` 可用逗号分隔多个 key，任一来源与其中任一 key 相同即通过；管理端设置页按行编辑这些 key，保存时去掉首尾空白与空项，概览复制与 Playground 使用第一个 key。`/upload/v1beta/files` 的断点续传后续请求凭开始上传时 `X-Goog-Upload-URL` 中的 `upload_id` 授权，不需要 key，与官方续传地址一致。鉴权错误与各协议官方同形：

| 协议 | 未带 key | key 错误 |
| --- | --- | --- |
| Gemini（`/v1beta/`、`/upload/`、`/ws/google.ai.generativelanguage.*`，`/v1/models/{model}:{method}`，带 `x-goog-api-key` 的 `/v1/` 请求） | `403 PERMISSION_DENIED` | `400 INVALID_ARGUMENT`，`API_KEY_INVALID` |
| OpenAI | `401 invalid_request_error`，`code` 为 null | `401 invalid_request_error`，`invalid_api_key` |
| Anthropic（`/v1/messages`） | `401 authentication_error` | `401 authentication_error` |

- **未设置 key**：`PROXY_API_KEY` 为空时不校验 key；此时 `Origin` 为 `null`，或为 localhost、回环地址与本服务自身 IP 地址以外的 http/https 网页时，请求按“未带 key”返回，不带 `Origin` 的客户端与其他 scheme 照常处理
- **跨域**：公开接口的响应允许任意 origin，预检回显 `Access-Control-Request-Headers` 并允许 `GET`、`POST`、`PUT`、`DELETE`、`OPTIONS`，以 `Access-Control-Expose-Headers: *` 暴露响应头；预检不经过 key 校验
- **安全响应头**：全部响应带 `X-Frame-Options: DENY`、`Content-Security-Policy: frame-ancestors 'none'`、`X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`

## 7. 协议现状与更新

### 已知与未知字段

| 状态 | 内容 |
| --- | --- |
| 已解码 | `otAQ7b` 关键模型槽、思考强度、账号标记、账号能力号与工具选项组，`ESY5D` 账号偏好字段 25/100/145/222/261，`jSf9Qc` 用量，`GPRiHf` 警告状态，`hNvQHb` 会话轮次，`qWymEb` 会话关联任务，会话、正文、思考、phase、根级图片与视频进度、代码、citations、生成图片视频音乐、generator tag、Canvas 文档、Deep Research 计划与研究卡片、模型元数据与帧错误 |
| 当前编码 | 生成 header、99 槽载荷、上传条款确认、断点续传上传、ProcessFile、输入框工具与选项、Deep Research 计划确认、Task 首次确认、`c8o8Fe` 原图下载、`XqA3Ic` 朗读、Temporary Chat 与会话三元组、会话删除（`GzXR5e`、`qWymEb`、`Q4Gw3c`） |
| 仅检查存在 | `token_binding_directed_response` |
| 视为不透明 | `inner[3]` 页面令牌、上传路径 |
| 适配层合成 | 自定义工具调用、Responses `web_search_call` 与 `compaction` 项、Anthropic `server_tool_use` 与 `web_search_tool_result`、Gemini `groundingMetadata`、签名与本地 token usage |
| 尚未解码 | 官网搜索 query/lifecycle、隐藏思考、官方 thought signature、任意 function declaration 槽、清除 Gemini 产品级 system prompt 的字段 |

官网前端或接口变化时的采集与定位步骤见 [官网采集与重新对齐](upstream.md)。
