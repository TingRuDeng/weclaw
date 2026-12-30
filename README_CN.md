# WeClaw

[English](README.md)

[![CI](https://github.com/TingRuDeng/weclaw/actions/workflows/ci.yml/badge.svg)](https://github.com/TingRuDeng/weclaw/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/TingRuDeng/weclaw)](https://github.com/TingRuDeng/weclaw/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.26.11-00ADD8?logo=go&logoColor=white)](go.mod)
[![Platform](https://img.shields.io/badge/platform-macOS%20%7C%20Linux-black)](https://github.com/TingRuDeng/weclaw/releases/latest)
[![License](https://img.shields.io/github/license/TingRuDeng/weclaw)](LICENSE)

通过微信和飞书远程使用本机 Codex、Claude：复用真实工作空间与会话上下文，实时回传进度、审批和结果。Codex 默认作为官方协议客户端接入，用户可在 App、CLI 与消息端之间继续原会话，无需申请或释放前端输入权。

> 当前正式构建与上传只提供 **macOS Apple Silicon（darwin/arm64）** 和 **Linux amd64** 二进制；其他平台不提供正式二进制或自更新支持。

## 为什么使用 WeClaw

- **远程同步本地任务**：离开电脑后，从微信或飞书继续 Codex、Claude 会话。
- **上下文不中断**：复用 Codex workspace/thread 和 Claude ACP session，不把每条消息当成新对话。
- **过程可见、结果可达**：飞书使用 CardKit 实时更新，微信提供输入状态和任务结果。
- **共享原任务**：macOS App 共享适配保留官方工具与界面，消息端和官方 CLI 连接同一个会话服务；配合配套 IDE 插件与 `weclaw ag-sidecar` 可在飞书私聊桥接 Antigravity 桌面会话（`/ag`）。官方 Agy CLI 通过独立的 `agy acp` 接入（`/agy`），不依赖桌面 Sidecar，仅对已授权私聊开放：飞书提供交互卡片，微信提供文本命令。
- **安全边界可配置**：平台或机器人用户白名单、管理员私聊授权变更、审计日志和 Codex 权限档位均可独立配置；个人的多个已授权账号具有相同管理能力。

## 快速开始

一键安装完成二进制校验后会先运行只读依赖检查；交互终端随后列出缺失组件、用途和联动前置项，只有用户选择并再次确认后才依次安装。Codex 使用 OpenAI 官方 standalone 安装，不依赖 Node.js/npm；安装器会校验官方脚本的固定 SHA-256，远端脚本变更需要人工升级摘要。Claude 远程运行同时需要 `claude`（当前安装链固定 `@anthropic-ai/claude-code@2.1.240`）与固定版本的 `claude-agent-acp`，当前安装链要求 Node.js 22+。

```bash
# 安装当前维护版
curl -fsSL --proto '=https' --tlsv1.2 https://raw.githubusercontent.com/TingRuDeng/weclaw/main/install.sh | sh

# Apple Silicon Mac 或 Debian amd64 在 GitHub 不可达时，从 Gitee 取得同一安装脚本和已校验镜像资产
curl -fsSL --proto '=https' --tlsv1.2 https://gitee.com/jimdeng891/weclaw/raw/main/install.sh | WECLAW_SOURCE=gitee sh

# 检查 Agent、平台凭证和访问控制
weclaw doctor

# 交互选择并安装缺失依赖；执行系统或官方安装命令前再次确认
weclaw doctor --fix

# 按需接入微信或飞书
weclaw wechat login
weclaw feishu add

# 启动后台服务
weclaw start
weclaw status
```

配置文件位于 `~/.weclaw/config.json`，运行日志位于 `~/.weclaw/weclaw.log`，审计日志默认位于 `~/.weclaw/audit.log`。

微信和飞书都是可选平台。全新配置未选择任何平台时，`weclaw doctor` 只给出警告，`weclaw start` 仍会以 API-only 模式常驻运行，不会自动弹出微信扫码；配置平台或凭证后重启服务即可加载。显式启用微信但缺少账号时启动会失败，并提示运行 `weclaw wechat login`。旧版本已保存微信账号且未写 `platforms.wechat.enabled` 的配置会在首次启动时迁移为显式启用微信。

## 核心工作流

### 从远程窗口开始 Codex 任务

```text
/cwd /path/to/project
/cx ls                 # 查看已有会话
/cx <编号>             # 选择并绑定会话；飞书也可点击会话卡片
# 或发送 /cx new       # 新建并绑定会话
/cx rename current 新名称
检查当前项目并修复测试失败
```

选择已有会话或发送 `/cx new` 后即可直接发送任务。没有有效会话绑定时，普通消息只会提示选择会话或发送 `/cx new`，不会隐式创建或绑定会话。

### 在飞书与 Codex App / CLI 间继续会话

```text
/cx ls                 # 查看本机已有 workspace 和 thread
/cx <编号>             # 将当前窗口绑定到选中的 thread
/cx status             # 查看当前工作空间、会话、任务、账号和运行状态
/cx release            # 只解除当前飞书窗口绑定，本地任务继续运行
```

`codex_host_mode: auto` 的标准原生配置默认选择 `native`：WeClaw 按需连接官方 standalone daemon，使用官方 thread/resume、turn/start 和 turn/steer，不修改 App 启动环境或安装 Desktop IPC 协调。没有 standalone 时，Codex 请求会给出安装错误，但不阻止 WeClaw 服务和其他 Agent 启动。自定义 socket 或 run_as_user 的 auto 配置保留 managed 兼容。

原生模式不要求多个前端始终连接同一个执行端，也不限制只有一端输入。同一 daemon 上的活动任务可以直接 steer；App 若使用独立 stdio 执行端，原会话通过官方恢复协议续写，但其内存中的活动工具与 App 专属 MCP 不保证迁移，上游拒绝恢复时会明确报错。旧 codex_multi_frontend、codex_app_reuse_daemon 字段保留，但在标准 auto/native 中不再触发 App 接管或启动门禁。

native 只验证目标官方 daemon 的 socket 和进程身份，不因其他 App/CLI Host 存在而拒绝使用。显式 daemon、shared、managed 保留旧版多 Host 预检与生命周期协调，供兼容使用；显式 --force 仍按实时身份复核执行已有的全局终止语义。普通 native 服务 stop/restart 不停止外部 daemon，也不要求 App 关闭。

从旧 shared 配置迁移时，可显式执行 `weclaw codex app --restore`，只恢复保护备份中仍匹配 WeClaw 应用值的启动变量，保留用户后来修改的值。该命令不会退出当前 App；后续正常打开 App 时生效。`weclaw codex app` 默认只打开官方 App；显式选择 shared 时才保留旧共享入口准备流程。

显式 shared 兼容模式可复用 Codex App 的 Computer Use：保持 App 运行，确认已启用原生操作能力并完成系统授权，通过 cua_repl 访问 Chrome。native 不注入 App 插件配置或搬移 App 专属工具，实际工具能力由所连官方执行端决定。

Browser/Chrome 插件的浏览器专用连接是另一条路径，可能返回 `unsupported Codex auth method: apikey`；这不代表 Computer Use 操作 Chrome 也必须使用 ChatGPT OAuth。旧版 Chrome 插件的精确 `node_repl/js` 动态工具仍由 App 执行，WeClaw 等待 App 返回结果；`cua_repl` 则是共享 Host 加载的 MCP 工具，不通过动态工具白名单转交。WeClaw 不直接连接 Chrome native pipe，也不更改上游认证或系统授权。

共享模式中的普通输入每次读取原 thread 的权威状态：运行中发送带当前 `turnId` 的补充指令，空闲时开始下一轮。App、官方 CLI、飞书和微信可以同时选择同一 thread，上游按请求接受顺序处理。

会话 binding 只表示当前窗口选择，不是写入所有权。`/cx switch` 与 `/cx new` 会先确认默认共享 Host 可达并用轻量 `thread/read` 验证目标；Host 或目标不可读时保留原 binding，验证通过后立即提交新 binding。v14 状态中的 `preparing/ready` 继续表示 follower observer 的同步阶段并兼容旧版本回滚，但不再决定普通消息能否写入。历史回放、进度卡或 exact-turn observer 建立失败只把“进度同步”标记为“同步中”或“已降级”，不会回滚已经成功的 binding。

多个已绑定的飞书或微信 route 可同时观察和写入同一 thread：每个 route 独立接收进度、审批或问答展示和唯一终态结果。审批与结构化问答按 `(thread, turn, request)` 绑定单决策 broker；任一前端处理后，其他展示收敛为“已由其他前端处理”，不会重复提交。WeClaw 重启时按 Host authority、历史与待处理交互回放、observer readiness、terminal outbox 的顺序恢复；observer 尚未恢复只影响同步和终态补投，不阻止新输入使用可用的运行通道。durable follower 还会记录当前机器人 `allowed_users` 实际命中的授权身份；撤权会清除该 route 的 follower 并阻止尚未投递的受保护结果。空闲 binding 只执行轻量读取，不用 `thread/resume` 建立长期订阅；活动 turn 终态确认后会发送一次 `thread/unsubscribe`，但保留 durable binding，减少空闲订阅；本地持续可用由各端连接同一服务保证。`/cx release` 只在 durable release tombstone 保存成功后才停止当前 route 的观察和交互投递，并把现有进度卡冻结为非终态；没有其他前端或活动任务继续观察时，它只向当前 app-server 连接发送 `thread/unsubscribe`。它不 interrupt active turn、不重启 Host，也不影响其他 route。

native 对原 thread 使用官方恢复语义，不改写 rollout 或 SQLite provider，不在选择会话时重启 App。显式旧模式保留既有的带备份 provider 迁移逻辑；更换 provider 是否能恢复历史会话，以官方协议结果为准。

当前 thread 的模型、推理强度和速度档位通过官方 `thread/settings/update` 修改，对后续轮次生效。目标尚未加载时，仅恢复该原 thread 后重试已确定未提交的设置请求，结束时释放临时订阅；不新建会话，也不把失败显示为成功。

同一共享服务上的审批和结构化问答会向所有已完成同步的 observer 展示，但只允许 broker 接受一次决策。Codex App 或其他 route 先处理后，official daemon 的 `serverRequest/resolved` 会让飞书等待者幂等结束，不发默认拒绝或重复回应。每次普通输入都重新读取权威 thread 状态：active 使用带 `expectedTurnId` 的 `turn/steer`，idle 使用 `turn/start`，尚未加载的 thread 只在写入前即时 resume；start/steer 发生确定性状态竞态时重读并把同一输入提交一次。Host 真正不可用时立即拒绝，不排队、不保存输入，也不会在恢复后晚到执行。

`shared` 直接连接 App 使用的同一个服务，不通过 Desktop IPC 转移写入权。显式 `daemon` 仍保留旧版定向 Desktop follower 兼容逻辑，其 active-writer 错误必须由同 thread/turn 的 IPC 证据确认；不能据此推断所有 App 版本都已共享。`/cx status` 分别展示绑定、运行通道和进度同步，进度同步降级不表示会话不可写。

如果 `turn/start` 或 `turn/steer` 写出后连接断开或超时，WeClaw 会以发送前最近 turn 基线和消息摘要读取最近 turn/items。能够证明 daemon 已接收时继续恢复 observer；无法证明时明确要求先在 Codex App 核对后手工重发，绝不自动重试。持久状态只保存 attempt ID、平台消息键、thread/turn 基线、消息摘要和结果状态，不保存可供以后自动执行的完整输入。

`/cx app`、`/cx cli`、`/cx attach` 和 `/cx detach` 仍停用，因为消息命令不能在本机启动额外进程。本机终端使用受控入口：

```bash
weclaw codex app          # 正常打开官方 App
weclaw codex app --restore # 显式恢复旧共享启动覆盖（如曾启用）
weclaw codex cli
weclaw codex cli resume <thread-id>
```

native 的 CLI 入口把 --remote 指向已验证的官方 daemon，保留官方交互 TUI 的 resume、fork、archive；它不依赖 WeClaw API，也不持有整个 CLI 会话的 WeClaw 重启租约。显式旧模式继续使用原受控准备流程；managed 要求先启动 WeClaw。CLI 不接受自定义 remote 地址或通过此入口执行管理命令。

不能访问 standalone 安装地址、但可以访问 npm registry 的 Linux 服务器，可使用用户级 npm 渠道并显式选择 managed Host：先执行 `npm config set prefix "$HOME/.local" --location=user` 固定该用户的全局包目录，再执行 `npm install -g @openai/codex@latest`。随后把 Codex Agent 的 `command` 设为展开后的绝对路径（例如 `/home/user/.local/bin/codex`）、`codex_host_mode` 设为 `managed`、`codex_app_reuse_daemon` 设为 `false`。更新使用相同的 `npm install -g @openai/codex@latest`；只给单次安装传 `--prefix` 不会改变 npm 的默认更新目标，可能导致 `codex update` 指向另一套全局目录。切换版本前先停止或协调重启 WeClaw，不能在旧 Host 运行时直接替换其生命周期。若协调停止留下了已确认停止的 daemon 重启事务，首次 managed 启动会在 Desktop 缺席、当前 Host 身份及多 Host 预检全部通过后迁移该事务；其他拓扑漂移仍失败关闭。`weclaw doctor --fix --components codex` 仍使用官方 standalone 安装器，不会擅自改变现有安装渠道。

Codex App 和 CLI 中尚未发送的 queued follow-up 仍是各自客户端的本地草稿。只有输入被 app-server 接受后，才进入所有入口共享的顺序；WeClaw 不会把草稿当成已提交任务或自动代发。

### 安全切换 Codex OAuth 账号

WeClaw 可以保存多个已认证的 Codex ChatGPT OAuth 账号，并切换唯一共享 app-server 的主机级身份。账号切换不会修改 workspace、thread 或窗口 binding，也不会重放上一条消息；切换后的下一条消息才使用新账号。

```bash
weclaw codex account list
weclaw codex account current
weclaw codex account save <标签> [--replace] [--allow-file-store]
weclaw codex account use <ID或标签> [--yes]
weclaw codex account remove <ID或标签>
weclaw codex account doctor
```

账号索引按 `CODEX_HOME + app-server socket` 计算的 host ID 隔离，保存在 `~/.weclaw/codex-accounts/<host-id>/`；索引只含标签、脱敏邮箱、指纹和 secret 引用。完整 OAuth 快照优先进入 macOS Keychain 或 Linux Secret Service。只有本机用户显式传入 `--allow-file-store` 时，系统凭据库失败才会降级到 `0600` 文件。API key、PAT、Bedrock 和其他认证模式不会保存。替换或删除 profile 后若系统凭据库暂时无法删除旧 secret，索引会保留待清理记录并在后续账号事务重试，`doctor` 会明确报告而不是静默遗留。

保存多个账号时，先让 Codex 登录目标账号，再执行 save。App 切到已保存账号后，状态会显示待同步目标；native 要求显式执行 `weclaw codex account use <ID或标签>`，不会由普通消息自动重启官方服务。显式账户维护仍要求 Host 空闲并验证真实身份；旧模式保留原自动收敛逻辑。未知账号不会被隐式导入或覆盖已有 profile。

服务运行时，`save` 只接受共享 Host 当前实际使用且与 `auth.json` 一致的账号，CLI 也必须通过本机控制 API 协调账号操作；服务存在但 API 不可达时会失败关闭，不会直接改认证文件。服务停止时 `use` 只原子投影认证并更新活动 profile，下次启动生效。

在线 `use` 会先拒绝正在执行的任务、活动或不确定 writer lease，以及任何 active/unknown thread；随后在索引写入切换 journal，停止真实受管 Host、投影目标认证、启动唯一 Host，并核对账号和额度。目标启动或验证失败时自动恢复旧认证和旧 Host；中途进程退出或回滚失败会在重启后继续保持禁止写入，不能因内存重置伪装恢复。在线 `save` 也会把 profile 索引与 Host 身份元数据一起提交，任一侧失败就补偿另一侧。旧版遗留或无法证明身份的 app-server 不会被终止，请先运行 `weclaw codex account doctor`；需要解除不安全 journal 时，停服后显式执行一次离线 `use` 再启动服务。

飞书或微信可用 `/cx account`、`/cx account status` 查看脱敏的当前账号。当前平台或机器人的 `allowed_users` 身份可在私聊中查看账号列表或执行 `/cx account use <ID或标签>`；飞书列表选择还会显示一次绑定操作者、窗口、目标 profile 和列表 revision 的 5 分钟确认卡。一个 WeClaw 主机只有一个全局活动 Codex 账号，不按聊天窗口分别切换。

### 复用 Claude Code 会话

```text
/cc ls
/cc switch <编号|sessionId>
/cc new
/cc rename current <名称>
/cc status
/cc quota
```

Claude 通过一个进程驻留的共享 ClaudeHost 管理真实 ACP session：同一 WeClaw 服务只启动一个 `claude-agent-acp` 进程，微信、飞书等前端只保存各自的 workspace/session binding。`session/list` 是目录事实源；多个窗口可以绑定同一 session，ClaudeHost 对同一 session 只执行一次有效 `session/resume`，真正发送 prompt 时再按 session 获取唯一 writer lease。另一个窗口在任务结束前会收到“session 正忙”，不能把消息追加到当前 writer 的任务队列。

选择、新建、飞书卡片切换或默认 Claude 的全局 `/new` 都只修改当前窗口 binding，不会覆盖或释放其他窗口。`session/resume`、ACP 连接或 ClaudeHost 启动失败只会把当前 binding 标记为运行通道不可用，不会切回旧 Agent、旧 session 或清除 binding；普通消息在恢复成功前保持禁止写入。重启 WeClaw 后，持久化 binding 先恢复为 `pending_resume`，由下一次真实使用恢复共享运行通道。

`/cc new` 后如果 ACP 目录还没有持久化空会话，`/cc ls` 会把当前已绑定的空会话标记为“当前新会话”。该条目只用于导航展示；发送首条消息后会进入正常目录，并且始终不能绕过 `/cc switch` 的 `session/list` 校验。

`/cc owner` 和 `/cc cli` 已停用：ClaudeHost 不再维护窗口级独占 owner，而独立 `claude --resume` 会绕过 session writer lease，重新产生第二个 writer。旧版状态文件中的 `remote`、`local`、`unclaimed` control intent 会在加载时丢弃，原有多窗口 binding 全部保留。原生 `claude` 命令仅可作为 `/cc quota` 的短生命周期额度查询回退，不参与会话写入。Claude 任务支持 `/stop` 和同一窗口的一条排队续跑，不支持 `/guide`。

### 管理工作空间与会话名称

当前平台或机器人的 `allowed_users` 身份可在机器人私聊中登记或隐藏已有工作目录：`/cx workspace add <路径>`、`/cx workspace remove <编号|路径>`，Claude 使用对应的 `/cc workspace ...`。登记记录按实际 Agent 名称保存在 `~/.weclaw/workspace-registry.json`；`remove` 只从 WeClaw 导航隐藏目录，不删除源码、Codex thread、Claude session 或历史，重新 `add` 会解除隐藏。

已授权身份还可在私聊中使用 `/cx session remove <编号|threadId>` 或 `/cc session remove <编号|sessionId>` 隐藏空闲且未被任何窗口绑定的会话；对应的 `session restore <稳定ID>` 会恢复导航可见性。该操作只写入 WeClaw 导航覆盖层，不归档或删除 Agent 会话与历史；仍有绑定、运行中任务或状态未确认时会失败关闭。

有权访问目标工作空间的用户可用 `/cx rename current|<编号> <名称>` 或 `/cc rename current|<编号> <名称>` 修改 Agent 的全局会话名称；名称最长 120 个 Unicode 字符且只能是单行文本。Codex 通过唯一共享 app-server 写入并读回确认；Claude 仅在当前 ACP adapter 实时公布 `rename` 命令后，复用同一 ClaudeHost 和 session writer lease 执行。重命名不改变任何窗口 binding，目标忙碌或结果无法确认时会明确失败并要求重新查看列表。

### 控制运行中任务

- Codex 运行中发送普通消息：立即进入当前 app-server turn，不新开 turn，也不进入 WeClaw 私有队列。
- Claude 运行中发送普通消息：最多暂存一条，并在当前任务结束后自动续跑。
- `/cancel`：撤回确实存在的暂存消息，不停止当前任务。
- `/guide`：把确实存在的 Codex 暂存消息发送到当前任务；正常活动 turn 输入无需使用。
- `/cx release`：持久化当前 route 的 release tombstone 后停止该窗口同步；本地任务、Host 和其他 route 继续运行。
- `/stop`：停止当前绑定 thread 的全局 active turn；本地 Codex 和当前消息窗口会同时受到影响。
- `/ps`：查看当前用户运行中的任务。

飞书只在消息确实进入兼容 pending 队列时显示紧凑操作卡；Codex 正常活动 turn 的补充输入不会显示暂存卡。Claude 的暂存消息无需点击，默认在当前任务结束后自动执行。卡片同时绑定机器人账号、操作者、消息窗口、活动任务和该条暂存消息的 revision；旧卡片不能操作后来任务或替换后的消息。点击结果会直接更新原卡片，不再另发一条命令结果。

飞书启用原生进度卡时，每条被 Codex 活动 turn 成功接受的补充输入都会在该消息下创建一张独立接力卡；上一张卡随即显示“已转移”并保留完整进度，后续进度和终态只进入最新卡。接力成功以新卡本身作为确认，不再额外发送成功文字；没有原生进度卡的平台继续使用原有文字反馈。迁卡失败只提示“引导已送达，但任务卡迁移失败”，不会把同一条引导再次发送给 Codex。

Codex App Server 的原生计划、工具与文件事件会先归一为结构化进展；同一事件 ID 的运行与完成状态在任务卡中原位更新，原始命令输出、工具参数和 diff 不会写入卡片。`commandExecution` 生命周期不进入进度卡，真正需要用户处理的命令审批仍会独立展示。Codex 明确标记为 `commentary` 的用户可见中间说明会立即累计进时间线；若当前 Codex 版本未提供 `phase`，WeClaw 会暂存一条已完成消息，后续仍有执行活动时再把上一条确认为中间说明。正常完成前仍待判定的最后一条消息视为最终回答，不写入进度卡。所有中间说明都按顺序保留完整正文并与结构化进展一起参与自动续卡；Claude 的中间说明继续显示在独立“当前说明”区域。任务进入完成、失败或停止终态后，旧事件和晚到 watcher 不会再覆盖终态。

原生任务卡创建后会立即把可恢复的卡片引用原子写入 `~/.weclaw/state/terminal-outbox.json`。任务结束时，飞书卡片只收敛为完成、失败或停止状态并保留已有进度与审批；完整最终结果通过新的静态 Markdown 结果卡独立交付，标题显示 Agent 与工作空间，超长正文会按容量预检拆成连续编号的卡片。卡片 checkpoint 与结果卡分别记录成功状态、并行尝试和幂等重试，一路失败或阻塞不会阻止另一路。对仍有 durable binding 的 Codex active turn，新进程先固定 Host authority，再恢复历史与待处理交互、建立 exact-turn observer 并提交 `ready`，最后才释放对应 terminal outbox；因此旧卡不会在观察恢复前被误报中断或提前投递终态。进程重启后只恢复尚未成功的部分，网络结果不明确时不会改发文本造成重复。其他无法恢复观察的任务仍按既有中断恢复规则处理。飞书 CardKit checkpoint 与结果卡分段使用稳定 UUID，微信文本分片也使用稳定去重键；交付语义是 at-least-once，不承诺跨平台 exactly-once。附件和远程图片暂不进入 outbox，仍按原有安全校验和 best-effort 路径发送。

运维人员可用 `weclaw outbox status [--json]` 查看脱敏积压，并用 `weclaw outbox redrive [entry-id]` 提前唤醒一个或全部待投递项。`redrive` 仅支持服务运行时通过真实 loopback API 执行，不重置重试次数或修改正文；API 不可达时失败关闭。`weclaw doctor` 也会报告 outbox 文件不可读、存在积压或容量耗尽。

配置 `save_dir` 后，单独发送一个 URL 会触发链接归档。微信文章直接抓取；其他 URL 会先把完整目标 URL 交给第三方 Jina Reader 处理，Jina 失败时再由 WeClaw 直接抓取。URL 中的路径、查询参数和片段都会随请求发送给 Jina，请勿用此功能提交带签名、凭据或其他敏感信息的私有链接。

### 查询端到端 Trace

WeClaw 默认把平台消息、任务、Agent turn、结构化进展、回复和终态 outbox 的固定字段事件写入 `~/.weclaw/state/trace.jsonl`。路由键只保存不可逆摘要，诊断文本会清理常见凭据；文件为 `0600`，达到 10 MiB 后保留 3 个轮转备份。

```bash
weclaw trace <trace-id>
weclaw trace --message-id <平台消息ID>
weclaw trace --task-id <任务ID> --limit 200
weclaw trace --thread-id <threadID> --turn-id <turnID> --json
```

服务运行时，命令只通过受 API token 保护的真实 loopback `/api/traces` 查询；服务存在但 API 不可达时不会绕过运行时直接读取文件。服务停止后允许只读查询本地 Trace。

Codex 线协议默认不进入 Trace。临时排障可设置 `WECLAW_CODEX_PROTOCOL_TRACE=1` 记录 method、request ID、thread/turn、sequence 和 connection epoch；只有设置 `WECLAW_CODEX_PROTOCOL_TRACE_PAYLOAD=1` 才会额外记录递归脱敏且有长度上限的 JSON 正文。正文仍可能包含用户提示词或文件内容，排障结束后应关闭该选项。

## 工作原理

```mermaid
flowchart LR
    User[用户] --> WeChat[微信个人号]
    User --> Feishu[飞书 / Lark]
    WeChat --> Bridge[WeClaw]
    Feishu --> Bridge
    Bridge --> Core[会话绑定 · 任务队列 · 审批 · 进度]
    Core --> Codex[原生 Codex 协议客户端]
    Codex --> Daemon[官方 daemon]
    CLI[官方 CLI] --> Daemon
    App[官方 App] --> AppHost[官方选择的执行端]
    Daemon -. 原 thread 历史恢复 .-> AppHost
    Core --> Claude[单一共享 ClaudeHost]
    Core --> Other[其他 ACP / HTTP Agent]
    Codex --> Bindings[多个 frontend binding]
    Bindings --> WeChatClient[微信窗口]
    Bindings --> FeishuClient[飞书窗口]
    Claude --> ClaudeBindings[多个 frontend binding]
    ClaudeBindings --> Session[Claude Code session writer lease]
```

WeClaw 通过 `platform` 抽象统一命令、会话、任务和审批，再按平台能力输出文本、输入状态或飞书卡片。Codex 主路径使用原生 app-server 协议；Claude 远程后端使用进程驻留的单一 ACP ClaudeHost，原生 `claude` 仅用于无提示词的额度查询回退。

## 能力矩阵

| 能力 | 微信个人号 | 飞书 / Lark |
| --- | :---: | :---: |
| 文本、图片、文件 | ✅ | ✅ |
| 实时进度 | 输入状态 + 文本 | CardKit 卡片更新 |
| 交互选择与审批 | 编号或文本 | 原生按钮和卡片 |
| 群聊 | 仅单聊 | ✅，默认需要 @bot |
| 多账号 / 多机器人 | ✅ | ✅ |
| 主动发送 | ✅ | ✅，当前为文本 |
| 用户授权码 | ✅ | ✅ |

| Agent | 远程后端 | 会话复用 | 模型 / 推理强度 | 独立 writer |
| --- | --- | :---: | :---: | --- |
| Codex | 官方 daemon 协议客户端；旧模式显式兼容 | Workspace + thread | 是 | 原生 CLI 独立连接；同一执行端可 steer |
| Claude | 单一共享 ClaudeHost（ACP） | ACP session + writer lease | ✅ | 禁止 |
| Pi 原生 | `pi --mode rpc` 子进程；`pi_rpc` 配置按 conversation 懒启动 | Pi session（同 sessionPath 单写者） | 是 | 历史会话空闲时允许切换接管 |
| Agy CLI | 官方 `agy acp` ACP 子进程；与桌面 `/ag` Sidecar 独立 | ACP session（按私聊窗口绑定与懒恢复） | ✅ | 取决于 Agy 会话 |
| 其他 Agent | ACP / HTTP | 取决于协议能力 | 取决于 Agent | 取决于配置 |

## 聊天命令

| 命令 | 说明 |
| --- | --- |
| `/help`、`/status` | 查看帮助，或查看包含 WeClaw 版本号的运行态 |
| `/cwd [路径]` | 查看当前工作目录；已在机器人私聊通过身份校验的账号可切换并记录审计日志 |
| `/new` | 为当前默认 Agent 明确新建会话；默认 Agent 为 Codex 时同时绑定 |
| `/model`、`/reasoning` | 已绑定时查看或切换当前会话配置；未绑定时查看或切换新会话默认值 |
| `/fast [on|off]` | 查看或切换当前 Codex 会话速度；未绑定时切换新会话默认速度 |
| `/mode [default|yolo]` | 查看或切换 Agent 授权处理方式；群聊按当前操作者隔离，飞书无参数 `/mode` 会弹出选择卡。切换到 yolo 会放行该操作者在当前窗口的既有待审批，并把已发审批卡收敛为自动批准终态；后续自动审批不再单独弹卡，有任务卡时追加记录 |
| `/approve <短码>`、`/deny <短码>` | 审批按钮不可用时允许或拒绝对应操作；短码与操作者、窗口和有效期绑定 |
| `/progress [模式]` | 查看进度模式；当前平台或机器人 `allowed_users` 身份可修改账号级模式 |
| `/ps`、`/stop` | 查看任务，或停止当前绑定 thread 的全局 active turn |
| `/cancel`、`/guide` | 处理确实存在的暂存消息；Codex 活动 turn 的普通输入会直接发送 |
| `/cx help`、`/cc help` | 查看 Codex、Claude 完整会话命令 |
| `/cx <编号>`、`/cx switch <编号>` | 选择并绑定当前工作空间的 Codex 会话 |
| `/cx new` | 新建并绑定当前工作空间的 Codex 会话 |
| `/cx release` | 只解除当前消息窗口的 Codex 绑定并停止同步；本地任务继续运行 |
| `/cx archive current`、`/cx archive <编号>` | 归档当前或列表中的空闲 Codex 会话；保留历史，不做硬删除 |
| `/cx rename current\|<编号> <名称>` | 重命名当前或列表中的 Codex 会话，不改变任何窗口 binding |
| `/cx session remove <编号\|threadId>`、`/cx session restore <threadId>` | 已授权账号私聊隐藏或恢复 WeClaw 中的 Codex 会话导航，不归档或删除历史 |
| `/cx workspace add <路径>`、`/cx workspace remove <编号\|路径>` | 已授权账号私聊登记或从 WeClaw 导航隐藏 Codex 工作目录 |
| `/cc rename current\|<编号> <名称>` | 在 adapter 公布能力后重命名 Claude 会话，不改变任何窗口 binding |
| `/cc session remove <编号\|sessionId>`、`/cc session restore <sessionId>` | 已授权账号私聊隐藏或恢复 WeClaw 中的 Claude 会话导航，不删除历史 |
| `/cc workspace add <路径>`、`/cc workspace remove <编号\|路径>` | 已授权账号私聊登记或从 WeClaw 导航隐藏 Claude 工作目录 |
| `/cx account`、`/cx account status` | 查看主机级 Codex 账号；已授权账号私聊可选择和切换 |
| `/pi ls`、`/pi page <页码>` | 查看或翻页当前工作空间的 Pi 会话；飞书提供会话、工作空间与新建按钮 |
| `/pi switch <编号\|ID\|路径>`、`/pi <编号>` | 切换当前窗口 Pi 会话，支持终端离线会话接力 |
| `/pi new`、`/pi cd <编号\|名称\|路径\|..>` | 新建 Pi 会话或切换 Pi 工作空间 |
| `/pi status`、`/pi rename <名称>`、`/pi compact [说明]` | 查看 Pi 状态、重命名或压缩当前 Pi 会话 |
| `/agy ls`、`/agy page <页码>` | 查看或翻页当前工作空间的 Agy CLI 会话；飞书首次展示工作空间按钮，选中后直接展开会话卡片 |
| `/agy switch <编号\|sessionId>`、`/agy <编号>` | 切换当前窗口的 Agy CLI 会话 |
| `/agy new`、`/agy cd <编号\|名称\|路径\|..>` | 新建 Agy 会话或切换工作空间 |
| `/agy pwd`、`/agy status` | 查看 Agy 工作空间、绑定与只读会话配置 |
| `/ag help` | 在飞书私聊中查看并使用 Antigravity 桌面桥接命令（需配合 `weclaw ag-sidecar`） |
| `/update`、`/restart [--force]` | 已授权账号在机器人私聊中远程更新或重启 WeClaw |

<details>
<summary>Codex 常用命令</summary>

选择并绑定：`/cx <编号>`、`/cx switch <会话>`、进入仅有一个会话的 `/cx cd <工作空间>`、`/cx new`。解除当前窗口绑定但不停止本地任务：`/cx release`。

归档：`/cx archive current` 归档当前绑定会话；进入工作空间会话列表后可用 `/cx archive <编号>` 归档指定会话。归档只允许空闲且未被其他 WeClaw 窗口绑定的会话，历史仍保留，可在 Codex App 的归档列表恢复。

工作空间与名称：`/cx workspace add <路径>`、`/cx workspace remove <编号|路径>` 仅限当前平台或机器人 `allowed_users` 身份的私聊；`/cx rename current|<编号> <名称>` 重命名当前或列表中的空闲会话。Desktop follower 模式不提供重命名写接口，需在 Codex App 内完成。

运行边界：`/cx status` 紧凑展示当前工作空间、会话、任务、账号和运行状态；完整路径使用 `/cx pwd`，账号诊断使用 `/cx account status`，额度使用 `/cx quota`。

其他：`/cx whoami`、`/cx ls`、`/cx ..`、`/cx cd <工作空间|..>`、`/cx pwd`、`/cx status`、`/cx quota`、`/cx account`、`/cx account status`、`/cx account use <账号>`、`/cx model status|ls`、`/cx clean`。其中 `/cx model status` 查看后续新建 Codex 会话的默认配置；当前绑定会话请用 `/model`、`/reasoning`、`/fast`。Fast 是否可用以当前模型目录为准，不支持的账号或模型会明确拒绝。

</details>

<details>
<summary>Claude 常用命令</summary>

Pi（要求 `type: "pi_rpc"`）：`/pi ls`、`/pi page <页码>`、`/pi switch <编号|ID|路径>`、`/pi <编号>`、`/pi new`、`/pi cd <编号|名称|路径|..>`、`/pi pwd`、`/pi status`、`/pi rename <名称>`、`/pi compact [说明]`、`/pi help`。单独发送 `/pi` 仍用于把当前窗口默认 Agent 切换为 Pi；旧版 `type: "acp"` 的 `pi-acp` 只保留对话能力，`/pi` 会话命令会提示改用 `pi_rpc`。`/model`、`/reasoning` 在已绑定 Pi 会话上实时切换；飞书模型列表超过单页时自动分页。

`/cc whoami`、`/cc ls`、`/cc cd <编号|..>`、`/cc switch <编号|sessionId>`、`/cc new`、`/cc rename current|<编号> <名称>`、`/cc workspace add|remove`、`/cc pwd`、`/cc status`、`/cc quota`、`/cc model status|ls|reset`。其中 `/cc cd` 进入工作空间或返回工作空间列表；`/cc status` 统一展示 binding、共享 ClaudeHost 和 writer 状态；`/cc model status` 查看后续新建 Claude 会话的默认配置，`/cc model reset` 清除该默认配置，当前绑定会话请用 `/model`、`/reasoning`。`/cc owner`、`/cc cli` 已停用。

`/cc quota` 复用本机 Claude Code OAuth 登录读取 5 小时、7 天和模型分项额度，且不发送模型请求；WeClaw 会优先兼容 Claude Code 旧版 Keychain/凭据文件并请求其 Anthropic 用量接口，凭据不可读或请求失败时再回退到短生命周期的 Claude 原生 `get_usage` 控制查询。Token 只在内存中发送到固定的 Anthropic 地址，不写日志、不持久化，也不会跟随重定向。相关凭据格式、用量接口和结构化控制能力都不是稳定公开契约，后续 Claude Code 版本可能调整；API key、Bedrock、Vertex 或缺少 profile 权限时只会返回“订阅额度不可用”。

</details>

<details>
<summary>Antigravity（/ag）飞书私聊桥接</summary>

`/ag ls`（或 `/ag`）列出本机 Antigravity 项目与会话，`/ag <编号>` / `/ag switch <会话ID>` 绑定目标桌面会话，`/ag new` 新建会话，`/ag status` 查看当前绑定与桥接状态，`/ag release` 解除当前飞书私聊窗口绑定并停止同步，`/ag help` 查看完整用法。

Antigravity 桥接需通过随仓配套插件（`contrib/antigravity-plugin/weclaw-ag`）启动 `weclaw ag-sidecar`，仅对已授权飞书私聊开放。

</details>

<details>
<summary>Agy CLI（/agy）私聊</summary>

`/agy` 接入官方 `agy acp`，与桌面 Antigravity 的 `/ag` Sidecar 相互独立，仅对已授权私聊（飞书与微信）开放；飞书提供工作空间与会话卡片，微信使用文本命令，群聊、过期卡片和撤权身份都会被拒绝。`/agy ls` 在飞书首次展示工作空间卡片，点击后由服务端短期 opaque token 切换工作空间并直接展开会话列表；`/agy <编号>` / `/agy switch <编号|sessionId>` 切换会话，`/agy new` 新建会话，`/agy cd <编号|名称|路径|..>` 切换工作空间，`/agy page <页码>` 翻页，`/agy pwd`、`/agy status` 查看绑定与只读会话配置。

`/model`、`/reasoning` 对当前已绑定 Agy 会话实时生效；切换会话或解绑后，旧设置卡会失效且不会修改新会话或默认值。配置示例使用通用命令名与占位路径：

```json
{
  "agents": {
    "agy": {
      "type": "acp",
      "command": "agy",
      "args": ["acp"],
      "cwd": "/path/to/project"
    }
  }
}
```

`weclaw doctor` 对 Agy 只做只读 `initialize` 握手，校验官方身份以及 `session/list`、`session/resume` 能力；它不会探测真实会话目录，也不会代替 `agy` 登录。

</details>

## 平台接入

### 微信

```bash
weclaw wechat login
weclaw wechat users pending
weclaw wechat users approve-code <授权码>
```

微信未授权用户会收到短期授权码。`allowed_users` 为空时默认拒绝所有用户。
`weclaw wechat login` 是唯一触发微信扫码的入口；登录成功后会保存凭证并显式启用微信平台。

### 飞书

首次接入还需在飞书开放平台启用机器人能力，将事件与回调设置为长连接，并订阅 `im.message.receive_v1`、`card.action.trigger`。配置下方权限及机器人 `allowed_users` 后，创建并发布应用版本，完成所需审批。凭据验证通过不代表事件和卡片回调已就绪。

新机器人未指定进度模式时默认 `stream`；更新已有机器人并留空时保留原配置。`feishu login`、`feishu bootstrap` 保留为兼容入口，首次配置推荐使用 `feishu add`。

```bash
weclaw feishu add
weclaw feishu status --name <bot名称>
weclaw feishu users pending
weclaw feishu users approve-code <授权码> [--bot <名称|app_id>]
```

`weclaw feishu add` 交互式保存凭证，并更新 `platforms.feishu.bots[]`；`app_secret` 只写入独立凭证文件，不进入 `config.json`。每个机器人可以独立配置用户白名单、默认 Agent 和进度模式。飞书聊天中的 `/feishu users ...` 只能管理收到该消息的机器人；本地 `approve`、`approve-code` 和 `revoke` 在配置多个机器人时必须显式传入 `--bot <名称|app_id>`，只有单机器人时可省略。

<details>
<summary>飞书应用最小权限</summary>

Tenant scopes：`im:message.p2p_msg:readonly`、`im:message.group_at_msg:readonly`、`im:message.group_at_msg.include_bot:readonly`、`im:message:readonly`、`im:message:send_as_bot`、`im:resource`、`im:chat`、`cardkit:card:read`、`cardkit:card:write`、`application:bot.basic_info:read`、`application:bot.menu:write`。其中 `im:message:readonly` 用于读取消息中的图片和文件资源。WeClaw 运行时不需要 user scopes。修改权限后必须重新发布飞书应用版本并完成审批。

</details>

<details>
<summary>飞书推荐菜单</summary>

- 常用：`/help`、`/status`、`/ps`、`/stop`
- Codex：`/cx ls`、`/cx status`、`/cx new`、`/cx account`
- Claude：`/cc ls`、`/cc status`、`/cc new`、`/cc quota`
- 设置：`/model`、`/reasoning`、`/fast`、`/mode`

推荐使用飞书 7.22 及以上版本的悬浮菜单，并将每个菜单项的响应动作配置为“发送文字消息”。应用菜单只保留高频入口；`/guide` 和 `/cancel` 不进入常驻菜单，只在消息确实暂存时由上下文操作卡提供。Codex 活动 turn 的普通输入直接发送，不显示暂存卡；`/help` 仍按“常用与任务、Codex、Claude、设置与进度”分级展示完整命令，`/help manage` 展示已授权账号可用的管理操作。

悬浮菜单最多支持 5 个主菜单、每个主菜单 10 个子菜单，上述配置可直接使用；如需兼容最多 3 个主菜单、每个主菜单 5 个子菜单的可切换菜单，请移除“设置”主菜单，通过 `/help` 进入设置命令。机器人菜单仅在单聊中展示，群聊仍需直接发送命令。限制与配置步骤见[飞书官方机器人菜单使用指南](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/bot-v3/bot-customized-menu)。

</details>

## 配置与安全

推荐先使用本地面板或命令行配置：

```bash
weclaw web
weclaw config agent --name claude
weclaw config permission --agent codex --level default
weclaw doctor
```

`stream` 模式默认不设置 WeClaw 时间线条数上限，等价于 `stream_timeline_limit: 0`。可在全局、Agent、平台或飞书机器人账号的 `progress` 中用正整数覆盖为“只保留最近 N 条”。这里的“一条”是按稳定 ID 合并后的计划、工具或文件进度，或一条 Codex 用户可见 commentary；不是命令生命周期、原始协议事件、推理、逐 token 输出、命令输出或工具日志：

```json
{
  "progress": {
    "mode": "stream",
    "stream_timeline_limit": 0
  }
}
```

不限条数不等于不限平台载荷。飞书会在完整卡片 JSON 接近内部保守软上限时自动冻结当前段并发送下一张进度卡，旧卡保留已显示历史，最新卡在任务结束时只更新状态并保留当前分段。Codex commentary 保留完整正文并计入时间线；计划、工具和文件等结构化摘要仍按 180 个字符收敛。Claude 的“当前说明”不计入时间线条数，并继续按 180 个字符收敛。完整最终结果另发为静态 Markdown 结果卡，不会替换进度卡或静默截断早期进度。

飞书任务卡在 Agent 产生第一条有效非命令进度前，正文只显示 `思考中.....`，不会用“等待 Agent”“连接正常”等定时文案覆盖。收到 Codex commentary、Claude message、计划、文件修改或工具摘要后，同一卡片默认实时展示当前分段从第一条到当前的完整进度，不再裁剪为最近 5 条，也不显示展开／收起按钮。Codex 面向用户的中间说明保留原文和顺序，后续说明继续追加，结构化事件按稳定 ID 原位更新；`思考中.....` 只保留在正文最底部。容量预检按完整卡片计算，超长进度自动续到下一张卡，旧卡保留完整历史。完成、失败、停止或转移时移除活跃提示，同时保留当前分段的全部过程和审批记录。旧版预览卡收到新的进度后会切换为完整展示。无信息量的 Codex 命令执行生命周期不展示，内部推理与状态心跳也不会解除等待态；进度同步失败会明确显示异常提示，真正需要处理的审批仍正常显示。

`weclaw web` 默认只监听 `127.0.0.1:39282`，通过不会发送到服务端的 URL fragment 注入 token，并打开浏览器。Agent、进度、平台或机器人白名单和工作目录等软配置支持热重载；平台启用、凭证或账号拓扑变化需要重启。配置页会携带版本指纹；如果后台配置已被命令行或消息端修改，旧页面保存会明确提示冲突，需要重新加载后再提交，避免覆盖最新白名单。内置服务不提供 TLS；非回环监听默认拒绝，确需在可信内网暴露时必须显式使用 `--allow-insecure-http`（未指定 `--token` 时仍会自动生成强随机 token），公网访问应通过 HTTPS 隧道或反向代理。

### 手机端遥控台（PWA / 鸿蒙壳 + frp HTTPS）

手机控制面使用独立监听（默认 `127.0.0.1:18012`），只提供 `/mobile/v1/*` 与内嵌三屏 PWA（收件箱、会话接管、协作大盘），不会代理本机高敏 API。建议通过 HTTPS 反向代理或 frp 暴露示例域名，不要直接开放内网 HTTP：

```json
{
  "mobile": {
    "enabled": true,
    "addr": "127.0.0.1:18012",
    "public_origin": "https://mobile.example.com",
    "ai_runs": {
      "enabled": true,
      "auto_start": false
    }
  }
}
```

`auto_bind_private_ips` 默认为 `false`。开启后要求同时设置 `allow_insecure_http: true` 且 `public_origin` 使用 `http://`；服务启动时与运行中按主 listener 的实际监听端口，自动扫描并绑定本机活跃私网 IPv4（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`），排除回环、未指定、多播、`169.254.0.0/16` 和 `198.18.0.0/15`。动态地址变化时会增删对应 `IP:port` listener，并同步更新请求 `Host`、`Origin` 与 `X-Forwarded-*` 允许列表；`addr`/`extra_addrs` 中同端口的静态地址始终优先。只有当前成功绑定的动态 Origin 会进入 `weclaw mobile pair` 二维码的 `origins` 候选列表，运行态变化不写回 `config.json`。

配对与设备管理（服务运行时在电脑上执行）：

```bash
weclaw mobile pair
weclaw mobile devices
weclaw mobile revoke <device-id>
```

`pair` 生成 5 分钟有效的一次性二维码和 8 位短码；二维码链接形如 `https://mobile.example.com/#pair=<secret>`，手机打开后前端会立即读取并清除 URL fragment。iPhone PWA 使用 HttpOnly Cookie + CSRF Token（同源请求和原生 `EventSource`），鸿蒙 ArkWeb 壳通过 `window.WeClawNative` 读取并使用 Bearer Token 与 Fetch SSE；两种模式都不把 Token 写入 `localStorage`/`sessionStorage`。协作大盘 Tab 仅在配对响应 `features.aiRuns=true` 且 AI Runs 客户端可用时显示，Diff 只在打开「改动」标签或点击刷新时按需加载。

反向代理必须关闭 SSE 响应缓冲。Nginx 示例（`Host` 与转发头必须匹配 `public_origin`，否则会被手机服务拒绝）：

```nginx
server {
  listen 443 ssl;
  server_name mobile.example.com;
  # ssl_certificate /path/to/fullchain.pem;
  # ssl_certificate_key /path/to/privkey.pem;

  location / {
    proxy_pass http://127.0.0.1:18012;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_buffering off;
    proxy_cache off;
    gzip off;
    proxy_read_timeout 3600s;
  }
}
```

frp 示例（`frpc.toml`，TLS 可在 frps 或 Nginx 终止；确保 frp 不压缩/缓冲长连接，`local_port` 指向 WeClaw 手机监听或 Nginx 回源端口）：

```toml
[[proxies]]
name = "weclaw-mobile"
type = "https"
custom_domains = ["mobile.example.com"]
local_ip = "127.0.0.1"
local_port = 18012
transport.useCompression = false
```

WeClaw 的静态资源与 SSE 响应已设置 `X-Accel-Buffering: no`，但 Nginx/frp 仍需显式关闭响应缓冲和压缩，否则手机端收件箱/会话事件会延迟到连接结束才到达。

`weclaw doctor` 默认只读，检查 SQLite、Linux bubblewrap、Node.js/npm、Codex app-server、官方 standalone、Claude CLI、ACP adapter 和 Agy ACP。native 与显式 daemon/shared 缺少 standalone 时报告依赖失败并给出 doctor --fix --components codex 指引；native 的服务启动仍按需加载 Codex。显式 managed 不要求 standalone。仅影响可选能力的依赖缺失报告警告。

首次安装在有控制终端时通过 `/dev/tty` 进入同一个 `weclaw doctor --fix` 向导，不会让 `curl | sh` 的脚本输入被依赖选择消费。没有控制终端时只运行只读检查并打印后续命令；可用 `WECLAW_SKIP_DEPENDENCY_SETUP=1` 显式跳过该检查与向导。非交互安装依赖必须单独同时指定组件和确认，例如 `weclaw doctor --fix --components sqlite3,bubblewrap --yes`，不会默认安装全部组件。

`weclaw doctor --fix` 用角色标签展示缺失项：SQLite、Linux bubblewrap 属于可选增强，Codex/Claude 属于可选 Agent，Node.js/npm 只作为 Claude 安装前置，Claude ACP 是选择 Claude 后的必要组件。可选组件名为 `sqlite3`、`bubblewrap`、`nodejs`、`npm`、`codex`、`claude`、`claude-acp`；选择 Codex 只使用 OpenAI 官方 standalone 安装器，选择 Claude 或 Claude ACP 才会联动 CLI、adapter 与 Node.js/npm。执行前会完整显示安装命令和权限影响，直接回车或拒绝确认都不安装。

Codex 安装脚本先下载到独立临时文件，再以 `CODEX_NON_INTERACTIVE=1` 和固定参数执行，不使用 `curl | sh` 或动态 shell 拼接。系统依赖只使用已识别的 `apt-get`、`dnf` 或 Homebrew，Linux 需要提权时显式调用 `sudo`；npm 安装禁止 `sudo npm`，普通用户固定使用 `~/.local` prefix，并在当前修复进程中临时加入 `~/.local/bin` 以完成重检和绝对路径配置，退出后恢复原 PATH。WeClaw 不添加第三方 Node 软件源，也不替换 nvm、mise 等版本管理器；系统包安装后仍不满足所选 Claude 依赖的 Node.js 版本要求时，会在执行 npm 前失败并保留真实错误。

安装后会重新探测同一能力，只有验证通过才自动发现并保存新 Agent。Codex、Claude 和 Agy 的登录不会自动执行，仍需用户运行对应 CLI 完成官方认证。`weclaw doctor` 对 Claude ACP 和 Agy ACP 的成功检查只证明 `initialize` 握手可用（Agy 额外校验 `session/list` 与 `session/resume` 能力声明），不会探测真实会话目录；真实会话列举和恢复仍以对应命令的运行结果为准。

关键安全规则：

- 平台 `allowed_users` 为空时默认拒绝所有用户。
- 当前平台或机器人 `allowed_users` 是远程访问的唯一身份来源；其中每个身份具有相同的 WeClaw 管理能力，机器人账号之间不能串权。
- 旧配置中的顶层 `admin_users` 只会由启动与 `doctor` 告警并忽略，不自动迁移，也不会扩大任何 `allowed_users`；该值仅为配置文件兼容回写而保留，Web 不展示也不可编辑。
- 只有经过 Registry `allowed_users` 校验并携带授权能力的消息才能进入 Handler；直接构造或绕过 Registry 的消息会被拒绝。
- 已授权身份可以切换和接管任意本机 Agent 工作空间；真正的文件系统隔离应使用 Agent sandbox、`run_as_user` 和操作系统权限。
- 本地附件只从消息路由对应的 Agent 工作空间或 WeClaw 专用工作目录回传，并继续拒绝符号链接逃逸。
- `weclaw start` 和 `weclaw doctor --fix` 会在持久配置缺少 `api_token` 时一次性生成 32 字节强随机 Token，以 URL-safe Base64 无填充格式写入 `config.json`；已有值不会覆盖，Token 不会输出到日志。
- `WECLAW_API_TOKEN` 只覆盖当前进程，不会写回配置；普通 `weclaw doctor` 和 `config.Load` 保持只读。
- 非回环 `api_addr` 始终必须有有效 `api_token`。旧空 Token 配置会在上述初始化入口迁移；若随机源不可用，启动或修复会直接失败，不会降级为空 Token。
- 审计日志默认开启，不记录密钥。
- Codex `permission_level` 支持 `default`、`auto_review`、`full_access`；默认档位为 `default`。
- Codex 默认自动管理共享 Unix socket；仅在多进程或 `run_as_user` 部署中配置 `app_server_socket`，其父目录必须归目标用户所有且权限不宽于 `0700`。
- `codex_multi_frontend` 是显式旧模式的共享门禁。标准 auto/native 忽略该旧标志的拓扑强制语义，不再自动补写 true；原始配置仍保留。
- `codex_host_mode` 支持 auto、native、daemon、managed、shared。标准 auto 使用 native；自定义 app_server_socket 或 run_as_user 时使用 managed。native、daemon、shared 不可与自定义 socket 或 run_as_user 并用。显式旧模式不自动切换。
- 显式旧模式的 managed/shared Host、official daemon、受控 `weclaw codex cli` 及协调停止在变更 Host 状态前执行受检 UID 范围内的多 Host 预检；普通模式只读且对额外/不可证明 Host 失败关闭。显式 `--force` 才允许退出 App，并在实时 UID、PGID、启动时间、原始 argv 和命令指纹复核后停止当前用户的 Codex `app-server` 进程组。任何模式都不按名称或旧 PID 停止进程。该检查是时点门禁，不是持续全局锁。
- `codex_app_reuse_daemon` 仅在显式旧模式解释；标准 auto/native 保留原值但忽略其 App 启动管理语义。旧 shared 的备份恢复使用 weclaw codex app --restore，不退出 App；未备份的变量不猜测删除。
- 标准 `auto`/`native` 的 Codex 配置默认不写入 `codex_auto_update`；仅兼容 `managed` 模式（含自定义 socket/`run_as_user`）缺省时规范化为 `codex_auto_update: incompatible`：只有上游错误明确指出状态库 schema/version 与当前 CLI 不兼容，且没有 writer lease 时，兼容 `managed` 模式才调用官方 `codex update` 并验证版本真实变化。通用 `failed to initialize sqlite state runtime`、数据库锁争用、损坏、socket 就绪超时、调用方取消、普通进程退出和连接错误都不是升级证据。native 与官方 daemon 模式不由 WeClaw 更新 CLI。设为 `off` 可完全禁用；失败或版本未变化时保持不可写，不回退其他 Agent。

| Codex 权限档位 | 行为 |
| --- | --- |
| `default` | `workspace-write` + 按需审批 + 用户确认 |
| `auto_review` | `workspace-write` + 按需审批，由 Codex reviewer 自动审查越界请求 |
| `full_access` | `danger-full-access` + 不审批，仅限可信且隔离良好的环境 |

脚本化配置应显式指定档位，例如 `weclaw config permission --agent codex --level full_access`，然后执行 `weclaw restart`。该命令会写入 `permission_level`，并清空会优先覆盖档位映射的 `approval_policy`、`approval_reviewer`、`sandbox_mode`；直接手工编辑 JSON 时则必须自行处理这些高级覆盖。运行中的 Codex Agent 不会热切换权限，重启后新 Host/会话才使用新值。

`auto_review` 不会扩大 `workspace-write` sandbox；WeClaw 只把 `approvalsReviewer=auto_review` 交给 Codex，也不会把审查服务错误或拒绝转换成允许。聊天中的 `/mode yolo` 是另一层临时行为：只在当前 WeClaw 进程内按真实操作者和窗口 route 隔离，重启后清除，并且不会改变全局 sandbox 或 `permission_level`。`full_access` 也不会让 WeClaw 变成 root 或绕过操作系统权限；systemd 以哪个用户运行，Codex 就最多拥有该用户本来可访问的文件范围，例如 `.git` 仍须对该服务用户可写。

## 运行与更新

```bash
weclaw start                 # 后台启动
weclaw start --foreground    # 前台调试
weclaw status
weclaw restart
weclaw restart --force       # 中断任务，关闭 App 并强制停止当前用户的 Codex Host
weclaw stop
weclaw stop --force          # 中断任务，关闭 App 并强制停止当前用户的 Codex Host
weclaw update
weclaw update --source gitee  # Apple Silicon Mac 或 Debian amd64 在 GitHub 不可达时显式使用 Gitee
weclaw update --restart
weclaw version
```

更新来源支持 `auto`（默认）、`github` 和 `gitee`。Gitee 二进制镜像提供 `darwin/arm64` 与 `linux/amd64`。可用 `--source` 临时指定，在 `~/.weclaw/config.json` 写入 `"update_source": "gitee"` 持久指定，或用 `WECLAW_UPDATE_SOURCE` 覆盖。`auto` 只在 DNS、连接、TLS、超时或 HTTP 5xx 时从 GitHub 切换 Gitee；4xx、版本格式或 SHA-256 异常会直接失败，不通过换源掩盖完整性问题。Gitee 镜像落后时更新器也会拒绝降级。

`weclaw update` 在已是最新版时立即返回；实际安装或显式 update --restart 才执行预检。支持协调接口的服务通过本机 restart/prepare 关闭 admission 并排空本地任务。普通 native stop/restart 不要求外部 App/CLI 空闲、不轮换官方 daemon，CLI 不持有整个会话的 WeClaw 租约。显式旧模式继续执行原 Host 空闲与身份检查、受控停止和恢复事务。

显式 `restart --force`、`stop --force` 或 `update --restart --force` 表示操作者接受本地任务中断。WeClaw 会取消自身任务、请求 Codex App 退出，然后从实时进程快照中强制停止当前用户的 Codex `app-server` 进程组，包括管理身份不完整的 Host。未知 Host 必须由 app-server 领衔独立进程组；若它与 shell 或其他程序共享进程组，WeClaw 会拒绝连带终止。首次发信号前会重读原始 argv 并复核 UID、PGID、启动时间和命令指纹；升级 `SIGKILL` 前再复核进程身份，不仅根据旧 PID 或进程名杀进程。进程表/参数不可读、身份漂移或 Host 停止结果未知时，整个 stop/restart/update 仍失败关闭，不会继续启动可能形成第二个 Host 的服务；若服务已因上一次未知结果保持不可写，后续显式 `--force` 会重新扫描并尝试收敛，而不是复用旧的成功缓存。直接 `SIGINT`/`SIGTERM` 没有这份显式授权，仍按普通模式保留无法确认的 Host。

仓库自带的 `service/weclaw.service` 使用 `KillMode=process`，让 systemd 只向 WeClaw 主进程发信号、由上述事务管理 Host。后续服务启动必须在平台监听前读取事务状态；旧 Host 停止记录仍需验证真实恢复，不能因切换 native 跳过。普通 native 服务事务不创建外部 Host 停止意图。实际安装新版本后，常规预检、停止或启动失败会恢复旧二进制并在必要时重启旧服务；旧版离线强制迁移一旦记录停止意图，失败时保留新版供 `--force` 重试，避免旧二进制忽略未完成的恢复记录。未显式传入 `--restart` 的 `weclaw update` 只更新二进制，不重启服务。正式安装更新使用 `weclaw update`；发布前本地包验证使用下文的 `package --install`，同样经过校验和回滚事务，不直接复制覆盖二进制。

服务未运行时，普通 native restart 直接启动 WeClaw，不检查 App 是否关闭。显式旧模式保留外部 Host 检查。显式 --force 对所有模式继续表示退出 App、按实时 UID/PGID/启动时间/原始 argv 指纹复核并停止当前用户 Codex Host；无法证明身份或停止结果时保留恢复记录并报错。
从尚不支持协调接口的旧版本（例如 v0.1.245）升级时，可以直接执行 `weclaw restart --force`；只需要停止时使用 `weclaw stop --force`，更新并重启也支持 `weclaw update --restart --force`。新 CLI 会先记录恢复状态、核实并停止旧 WeClaw，再退出 Codex App、停止 Host，最后按命令需要启动新版并等待 Host 验证完成，不再要求手动执行 stop/start/restart 三步迁移。受控 `weclaw codex cli` 仍需先退出。若中途失败，保留恢复记录，重新执行 `stop --force` 或 `restart --force` 即可继续；普通启动不会越过未完成的停止阶段。systemd 管理的旧服务由 `weclaw.service` 停止和重新启动，要求 `KillMode=process`。

未使用 `--force` 升级尚不支持 `/api/runtime/restart/prepare` 协调接口的旧版本时，HTTP 404 会直接安全失败，不停止任何进程、不把 404 当作 JSON 解析，也不向旧接口发送补偿请求；此类旧版本请先手动停止旧服务或使用上述显式 `--force` 迁移。

## 从源码构建

```bash
git clone https://github.com/TingRuDeng/weclaw.git
cd weclaw
go build -o weclaw .
./weclaw --help
```

仓库当前使用 Go 1.26.11。当前没有发布可公开拉取、且与本维护版同步的容器镜像。

打包和发布分两步，发布前可以先更新本机进行真机验证：

```bash
# 先提交本地改动；此时不需要推送，也不需要 GitHub/Gitee 凭据
scripts/release.sh package --next-patch --install
# 真机验证需要重启时，单独执行 weclaw restart，不会自动中断活动任务
# 验证通过后推送相同提交，再发布打包时输出的确切版本
git push origin main
scripts/release.sh publish vX.Y.Z
```

省略 `--install` 就只打包。输出为 `dist/vX.Y.Z/` 下的双平台二进制和 `checksums.txt`，以及相邻的 `dist/vX.Y.Z.package.json`；清单记录通过打包门禁的 Git 提交、版本和三个文件的 SHA-256，不作为 Release 附件上传。打包要求已提交的干净工作区，但不要求提交已推送；首次打包执行完整门禁。同提交、同摘要的已有包可重复验证或安装，不覆盖已封装资产。若修改源码，请提交后把旧包目录及清单移到其他位置再重新打包；不能修改清单来发布旧验证结果。

`package --install` 使用包内的新更新器，因此旧安装不支持新参数时也能使用；它只更新 PATH 中已有的本机 WeClaw。支持新参数的安装也可直接执行 `weclaw update --from-package /path/to/dist/vX.Y.Z`。本地安装验证摘要、平台和程序版本，拒绝降级，保留原子替换与预检失败回滚；不联网查询版本、不自动重启、不自动回滚后续人工验证结果。`--target` 仅配合本地包使用，目标必须是已有安装且与运行中服务的路径一致。

`publish` 只接受与 clean `main`、`origin/main` 相同提交的完整包，不重建发布资产；`publish vX.Y.Z --dry-run` 只检查包和发布前置条件。GitHub 草稿资产及从上一正式版升级的烟测通过后才公开为 latest。CI 的手动 Release workflow 也分为 `package` 和 `publish`：前者保存构建产物，后者要求指定成功打包的 `package_run_id`，取回原包并校验相同提交，不能在上传时重新打包。

正式发布以 `scripts/release.sh` 为唯一权威入口；GitHub Actions 的手动 Release workflow 也只从 clean `main` 调用该脚本，不维护第二套测试、构建或上传逻辑。GitHub Release 是版本与构建的权威来源，CI 与发布脚本只构建并上传 `weclaw_darwin_arm64`、`weclaw_linux_amd64` 和原始 `checksums.txt`。正式 Release 验证通过后，把两项二进制的可还原 `.gz` 表示和同一份原始摘要镜像到 [Gitee](https://gitee.com/jimdeng891/weclaw)。CI 和 Linux 通过 `GITEE_TOKEN` 注入凭据；macOS 本地发布在环境变量缺失时回退读取登录钥匙串中的 `weclaw-gitee-release`。镜像脚本在 Git 推送前先通过仅存在于受保护临时目录的 Authorization 请求头验证 Token 与目标仓库完全匹配。镜像上传后只核对最终附件名称和数量，不再重复回下载；安装器和更新器仍按权威摘要校验所选二进制。镜像失败会让发布任务明确失败，但不会删除已经公开并验证的 GitHub Release；可用手动 `Repair Gitee Mirror` workflow 从 GitHub Release 幂等续传缺失附件并重新核对清单。

## 上游与许可

本仓库基于 [fastclaw-ai/weclaw](https://github.com/fastclaw-ai/weclaw) 持续维护，并参考 [@tencent-weixin/openclaw-weixin](https://npmx.dev/package/@tencent-weixin/openclaw-weixin) 的微信接入实现。请遵守项目许可证、相关平台条款，仅在你有权控制的账号和设备上使用。

[贡献者](https://github.com/TingRuDeng/weclaw/graphs/contributors) · [版本发布](https://github.com/TingRuDeng/weclaw/releases) · [Star 趋势](https://star-history.com/#TingRuDeng/weclaw&Timeline)

许可证：[AGPL-3.0-or-later](LICENSE)
