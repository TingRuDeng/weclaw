# Agent Note: 手机端控制面三屏 PWA 与独立监听架构

Status: implemented

## Problem

WeClaw 已有微信、飞书和本机 HTTP API，但离开电脑后仍缺少一个面向单手操作的手机入口：无法在手机上实时查看收件箱、接管 Codex/Antigravity 会话、处理审批与问答，也无法按需查看 AI Runs 的简报、结论与改动 Diff。直接把手机页面挂到本机高敏 API 监听上，会扩大 `api_token` 暴露面，并让浏览器 Cookie、转发头和 SSE 长连接与本地控制面耦合；引入前端打包链又会给原本只需 `go build` 的单二进制发布增加 npm 依赖和产物漂移。

同时，手机端必须同时服务两类客户端：iPhone PWA 使用同源 HttpOnly Cookie、CSRF Token 和原生 `EventSource`；鸿蒙 ArkWeb 壳由原生侧持有设备令牌，使用 Bearer 与 Fetch SSE。两者共享同一套 `/mobile/v1/*` 契约，不能各自维护分叉的服务端逻辑，也不能把设备令牌写进 Web 存储。

## Decision

- **独立监听与边界隔离**：`mobile.Server` 使用 `mobile.addr` 独立监听（默认 `127.0.0.1:18012`），只暴露 `/mobile/v1/*`、显式白名单静态 PWA 与 `manifest.webmanifest`；`/api/*` 与未知路径始终返回 `404`。所有 `/mobile/v1/*`、`/`、`/manifest.webmanifest` 与 `/static/*` 请求都先经过 `validateRequestBoundary`，严格校验 Host、Origin、`X-Forwarded-*` 并拒绝任何 query token。HTML 响应和静态资源统一使用 `Referrer-Policy: no-referrer`、`X-Content-Type-Options: nosniff`、严格 CSP；`/` 与 manifest 使用 `Cache-Control: no-store`，JS/CSS 使用 `no-cache` 避免旧版本黏连。
- **显式 embed 白名单**：`mobile/ui.go` 用 `//go:embed` 逐个列出 `index.html`、`manifest.webmanifest`、`icon.svg`、`app.css`、`app.js`、`bridge.js`、`render.js`、`state.js`，不使用 `static/*` 通配符；`app.test.mjs` 等测试文件不会进入二进制。前端保持原生 HTML/CSS/ESM JS，`bridge.js` 探测可选 `window.WeClawNative`，缺失时自动退化为纯 Web/PWA 模式。
- **双轨鉴权与单流 SSE**：Web 端配对成功后只保存内存 `csrfToken`，Cookie 由服务端以 `HttpOnly`/`SameSite=Strict` 下发，写请求自动携带 `X-WeClaw-CSRF` 与 JSON Content-Type；原生壳读取 `WeClawNative.getToken()` 并发送 `Authorization: Bearer`，配对成功通过 `setToken(token, baseUrl)` 交给原生侧保存，清理时调用 `clearToken()`。`openEventStream` 在 Web 使用 `EventSource`、在原生壳使用 `fetch` 流式解码（支持多行 `data:`、`event:`、`id:` 和心跳注释），统一支持 `AbortController` 取消与指数退避重连；收到 `session.revoked` 或 401 立即停止重连并触发全局登出回配对页。应用层保证同一时刻最多一条活跃 SSE，切屏或切会话立即关闭旧流并取消在途请求。
- **ControlFacade 热接管**：手机端不直接持有本机 Agent 管理器，而是复用 `messaging.ControlFacade` 的会话快照、订阅事件和发送/中断/交互接口。`POST /mobile/v1/sessions/.../messages` 按 `clientMessageId` 去重并返回 202；`409 delivery_unknown` 只提示“结果未确认，不自动重发”并引导刷新。Codex 中断必须携带当前 `expectedTurnId` 并在前端二次确认；审批与结构化问答表单在提交期间锁定按钮，收到 `interaction.resolved` 或 409 自动收起，失败恢复可点；Antigravity `await_desktop` 锁输入。前端会话切换会清空旧进度、旧交互与旧错误，并用会话代次忽略迟到响应。
- **只读 AI Runs 桥接**：`internal/airuns.Client` 只提供受控 `Poll` 与 `Diff` 投影，`/mobile/v1/runs` 转发字段白名单，`/mobile/v1/runs/{runId}/diff` 拒绝查询参数并由后端从 poll 结果推导授权仓库元数据。手机端协作大盘仅在可见且页面未隐藏时轮询，`activeCount > 0` 每 2 秒、否则每 6 秒，离开 Tab 或页面隐藏立即停定时器并中止在途请求；Diff 只在切到「改动」标签或点击刷新时按需加载，切 run 或关闭抽屉取消在途请求并重置四标签状态。Antigravity 会话顶部的关联协作胶囊按需拉取关联任务，抽屉复用原生 `<dialog>` 且不关闭当前会话 SSE。
- **安全渲染与原生弹窗**：`render.js` 不使用 `innerHTML`，Markdown 与 Diff 全部通过 `createElement`/`textContent` 构建；链接只允许 `http:`/`https:` 并附加 `target="_blank" rel="noopener noreferrer"`，Diff 对未跟踪文件只显示“未跟踪文件（安全策略不展示正文）”。底部抽屉与确认弹窗使用原生 `<dialog>` + `showModal()`，不加多余 `role="dialog"`/`aria-modal`，设置 `closedby="any"`，对不支持 `closedBy` 的 Safari iOS 用点击 dialog 外框降级；`dialog:modal` 与 `dialog::backdrop` 使用 `overscroll-behavior: contain`，不通过锁定 `body` 滚动破坏滚动条。主题只保存偏好键，不保存任何 Token。
- **前端状态流测试策略**：Node 24 `node:test` 使用可控假 DOM、假对话框、假 EventSource、假 Fetch SSE 流与假调度器直接挂载真实前端模块，不使用裸毫秒延时；覆盖往返切换、抽屉关闭重开、在途取消/切记录防迟到覆盖、键盘 `cancel`/无 `closedBy` 背景点击、`visibilitychange` 轮询、双轨鉴权与 SSE 多行解码、`#pair=` 清理顺序和 XSS 回归。Go 侧 `mobile/ui_test.go` 覆盖静态资源 MIME/CSP/缓存头、测试文件未嵌入、路径穿越、请求边界、`/api/*` 404 与 `features.aiRuns`。
- **活跃私网 IPv4 动态绑定**：`mobile.auto_bind_private_ips` 默认关闭；开启时配置强制 `allow_insecure_http=true` 且 `public_origin` 为 `http://`。服务启动和运行中每轮（沿用 10 秒 `extraRebindInterval`）扫描 UP 接口的活跃 IPv4，只保留 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`，排除回环、未指定、多播、`169.254.0.0/16` 与 `198.18.0.0/15`（Clash/mihomo Fake-IP），去重按 `netip.Addr` 升序。动态 listener 使用主 listener 的实际端口，`addr`/`extra_addrs` 同端口静态地址优先；单个动态地址绑定失败只记日志并跳过，仅成功绑定的 listener 与规范化 Origin 进入 `listenerBindings`、`dynamicBindings`、`dynamicOrigins` 和 `DeviceManager.SetDynamicOrigins`。扫描报错去重记日志并保留上一成功快照；成功扫描后按差集关闭消失地址的 listener，并异步短超时关闭旧 `http.Server`，新增地址在锁外绑定后复核未停止且未重复登记；`serveListener` 异常退出按 server/listener 实例匹配移除绑定与 Origin。停止与 `Close()` 阻断新增、优雅关闭动态 server、清空动态 Origin 并通知管理器。请求边界仍复用 `validateRequestBoundary`/`validateForwardedHeaders`/`hasExpectedOrigin`，`matchedOriginForHost` 并发安全合并静态 `allowedOrigins` 与动态 Origin 快照并按 `stripDefaultPort` 规范化，不放宽校验也不监听通配地址。配对二维码在 `m.mu` 内以 `publicOrigin` 为主，按 `extra_origins` 原序与动态 Origin 升序合并且不区分大小写去重；动态 Origin 仅驻留内存，不写回 `config.json`。

## Alternatives considered

- **把手机页面直接挂到现有本机 API 监听**：复用端口看似最省事，但会暴露本机高敏接口并迫使手机端共享 `api_token`，同时难以对手机页面单独施加严格 Host/Origin/query token 边界与独立 HTTPS 代理策略；因此保留独立监听。
- **引入 Vite/TypeScript/npm 构建链**：打包链能带来类型检查与压缩，但会让 `go build`、`scripts/release.sh` 额外依赖 Node 工具链与 lockfile，且静态产物需要和 embed 白名单同步；当前界面规模可控，采用原生 ESM + 浏览器原生 API 与 `node:test` 测试，保持单二进制零额外构建依赖。
- **统一使用 Cookie 或统一使用 Bearer**：统一 Cookie 会让鸿蒙原生壳依赖 WebView Cookie 持久化和安全策略，统一 Bearer 则会把长期令牌暴露给 PWA JavaScript；因此按传输模式强制凭证类型绑定，服务端同时拒绝混用 Cookie 与 Bearer。
- **使用 `static/*` 通配 embed**：写法更短，但会把 `app.test.mjs` 等测试或未来误加文件打入生产二进制；改为显式逐文件白名单，并用 Go 测试断言测试文件不存在于 embed FS。
- **用 `innerHTML` 拼接 Markdown/Diff 再过滤**：实现最快，但任何过滤遗漏都会直接变成 XSS，且自定义 HTML 属性难以统一约束；采用纯 DOM 构建，所有不可信字符串只进入文本节点，危险链接协议改为纯文本。
- **用 WebSocket 或固定间隔全量轮询替代 SSE/节流轮询**：WebSocket 需要额外协议与鉴权握手，且在 Nginx/frp 下同样需要长连接配置；SSE 复用现有 HTTP 鉴权与代理链路。AI Runs 若用固定轮询会在后台持续耗电并放大上游调用，因此只在协作大盘可见时按活跃计数节流，并在页面隐藏时停止。
- **前端保留旧 Diff/旧标签缓存以加速重开**：复用状态看似减少请求，但会让切换 run 后出现旧 Diff、旧审批或旧标签残留，也容易把迟到响应写入新会话；因此切换与关闭时立即中止请求并清空状态，Diff 每次进入改动标签或点击刷新时重新请求。
- **把动态私网地址写回 `config.json` 或要求重启生效**：配置写回会污染持久配置并引入并发保存冲突，DHCP/Tailscale 地址变化后还需重启服务才能恢复访问；因此动态绑定只维护运行态内存快照，并在后台同步循环中增删 listener。
- **监听 `0.0.0.0`/`::` 通配地址或扩大自动绑定网段**：通配监听会把控制面暴露到所有接口，也无法区分具体私网地址变化；扩大网段还会纳入 link-local、Fake-IP 等非目标地址；因此只逐个绑定活跃私网 IPv4 的具体 `IP:port`。
- **只增不减或保留旧动态 listener 与 Origin**：旧 Wi-Fi/组网 IP 失效后继续监听会留下无主入口和过期 Origin；因此成功扫描按差集立即移除并关闭旧 listener/server，扫描失败才保留上一成功快照避免误删。
- **为动态 Origin 另建一套请求边界或代理校验**：独立校验容易与静态 Origin 规则漂移；因此动态 Origin 只扩展 `matchedOriginForHost` 的候选快照，仍完整复用既有 Host、Origin、转发头与 query token 校验。

## Consequences

- **收益**：手机端与高敏本机 API 在监听、鉴权和 CSP 上隔离；Web 与鸿蒙壳共享一套协议和 UI 状态流；静态资源随 Go 二进制发布，无需 npm 构建；同一时刻只有一条 SSE，切屏不会留下后台流；AI Runs Diff 与关联抽屉按需加载，页面隐藏时停止轮询；Markdown/Diff 渲染与输入/令牌存储边界有回归测试保护。
- **代价与边界**：显式 embed 列表和 `app.css`/`app.js` 需要人工同步维护，新增生产静态文件必须同步修改 `mobile/ui.go` 与测试；没有 TypeScript 类型检查，依赖 Node 测试与代码审查守门；测试 DOM 是轻量替身，不能替代真实 iOS Safari/鸿蒙 ArkWeb 真机手势、安全区和渲染验证；Web EventSource 的 401 需要通过错误后探测 `/mobile/v1/session` 识别，存在一次额外请求；frp/Nginx 若未关闭响应缓冲仍会延迟 SSE，需要在部署侧按文档配置。自动绑定私网 IPv4 依赖明文 HTTP 与周期性网卡扫描，只应在本机可信网络或受控隧道中使用；运行态动态地址不会持久化，重启后按当时活跃网卡重新绑定。后续若界面复杂度显著增长或需要离线缓存策略，再评估引入受控构建链与 Service Worker 缓存版本管理。

## Verification

`node --test mobile/static/app.test.mjs` 验证前端状态流、双轨鉴权、SSE 解码、可见性轮询与 XSS 回归；`go test ./mobile -count=1 -timeout 120s` 验证静态托管、显式 embed 白名单、请求边界、`/api/*` 404、`features.aiRuns`、私网 IPv4 过滤、动态 listener 增删/竞态停止/扫描失败保留快照、动态 Host/Origin/转发头边界与二维码 Origin 合并；全量门禁按仓库 `AGENTS.md` 执行 `go test ./...`、`go test -race ...`、`go vet ./...`、`go mod tidy -diff`、Staticcheck、`python3 scripts/validate_docs.py . --profile generic` 与 `git diff --check`。
