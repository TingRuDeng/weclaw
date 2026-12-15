# Agent Note: 飞书长连接心跳看门狗与假活恢复

Status: implemented

## Problem

飞书长连接 SDK 在关闭自动重连后，TCP 半开、服务端停止应答或底层读循环失效时可能表现为“假活”：连接未触发 `onDisconnected`/`onError`，但心跳 Ping 已写失败，或 Ping 写入成功却长期收不到 Pong 与业务帧。此前的 `feishuWSClient.Start` 只等待启动错误、致命错误、断线、主动停止与 context 取消，因此会永久停留在正常等待分支，`Adapter.Run` 也无法进入既有退避重连、凭证复验与新一代连接流程。

同时，SDK 的日志包含连接地址、Token、连接 ID 与业务 payload，不能直接透传；休眠或系统调时又会让朴素的超时计算把正常恢复误判为心跳异常。

## Decision

包内新增不对外暴露配置的 `feishuWSWatchdog`，作为每一代 `feishuWSClient` 自带的心跳健康状态机：

- `feishuWSWatchdog` 只在 `onReady` 后生效；`onPing` 记录尚未应答的起点且不覆盖已等待的起点，`onInbound`（Pong 或业务帧）清空待应答状态与累计漏答次数。
- `onPingFailed` 立即把状态置为 `feishuWSPingWriteFailed` 并通过容量为 1 的 `wake` 通道非阻塞唤醒等待方；Pong 等待超过 `feishuWSPongGrace` 记一次漏答，连续 `feishuWSMaxMissedPongs` 次独立无应答后置为 `feishuWSPongTimeout`。
- 看门狗用单调时钟差与剥离单调读数的墙钟差对比 `feishuWSSuspendGap`，识别休眠或系统调时，并在命中时清空待应答状态与漏答次数，避免唤醒后把挂起期间的时间误算成心跳超时。
- `feishuWSSDKLogger` 嵌入现有静默 logger，只按严格字符串与受控前缀识别 `ping success`、`receive pong`、SDK 折叠切片形态的 `receive message, message_type: ` 与 `ping failed, err: `；它不调用格式化或 `String()`，不保存或输出 SDK 原始参数。
- `feishuWSClient` 持有本代 watchdog，`WithOnReady` 先标记 ready 再记录连接日志，`notifyDisconnected` 与 `Close` 先停用 watchdog；`Start` 把等待逻辑收拢到 `waitForTermination`，用现有等待循环内的 `time.NewTicker(feishuWSWatchdogInterval)` 周期检查，并额外监听 `wake`，不新增独立看门狗 goroutine。周期或唤醒触发后，先非阻塞复查 context 取消、主动停止、断线、致命错误与启动错误，确认不是主动退出后才调用 `check()`；心跳异常返回包装后的 `errFeishuWSUnhealthy` 与受控原因字符串，由 `Start` 执行唯一一次 `Close`。
- `ticker` 通过 `defer Stop()` 在 `waitForTermination` 返回前停止，确保它先于可能阻塞的 `raw.Close()` 释放。`Adapter.Run` 保持原有退避、凭证复验与 `beginMessageAcceptance()` 位置，仅消费受控错误文本并重建下一代连接；`watchdog == nil` 的旧式字面量构造保持兼容。

## Alternatives considered

- **继续只依赖 SDK 的断线/错误回调** — 断线回调能覆盖明确关闭，但半开连接与“Ping 成功无 Pong”不会触发回调，假活依然永久停留，因此不采用。
- **打开 SDK 自动重连** — 看起来省去手写状态机，但会让重连脱离 `Adapter.Run` 的代际管理，绕过退避、凭证复验与消息接收水位，并难以保证每代只关闭一次，因此继续禁用自动重连。
- **由适配层自行定期发送 Ping** — 会与 SDK 内置 Ping 循环重复并侵入协议实现，增加连接状态竞争；监听 SDK 已发出的受控日志形态更小且无需改协议，因此不采用。
- **仅按业务流量或墙钟时间判断存活** — 业务可能连续 24 小时空闲，墙钟还可能跳变或经历休眠；只看业务帧会误杀健康连接，只看墙钟会把休眠误报为超时，因此采用 Ping/Pong 信号结合时钟跳变复位。
- **新增独立看门狗 goroutine** — 虽然实现直接，但需要额外协调 ticker 停止与 `raw.Close()` 阻塞顺序，并扩大 goroutine 生命周期面；把周期检查并入既有 `Start` 等待循环即可满足要求，因此不采用。

## Consequences

- **收益**：半开连接或持续无 Pong 会在两轮独立漏答后以 `pong_timeout` 退出，Ping 写失败会立即以 `ping_write_failed` 唤醒退出；正常心跳与长时间业务空闲不会重连，休眠或调时后漏答计数归零；每代 watchdog 相互隔离，旧代回调不会污染新代；错误与日志只暴露受控原因，不泄露 SDK 原始字符串；整套行为可在 `testing/synctest` 虚拟时钟下无真实等待地回归。
- **代价与已知上限**：检测依赖 SDK 持续发出上述受控心跳日志，若 SDK 彻底停止 Ping 循环而不报错，看门狗不会自行制造 Ping，只会保持静默健康；SDK 升级若改变日志形态需要同步调整映射测试。常量固定为包内实现细节，不提供配置或环境变量开关。看门狗只能观察并触发退出，无法打破 SDK 内部写锁：若 `raw.Close()` 或心跳写路径被 SDK 永久阻塞，`waitForTermination` 虽会先停止 ticker 并发出异常，但 `Start` 仍可能卡在 `Close()`，此时需要重启进程或修复 SDK 才能恢复；该能力边界是当前不改依赖与 SDK 内部实现的前提。

## Verification

`feishu/ws_watchdog_test.go`、`feishu/sdk_logger_test.go` 与 `feishu/adapter_run_test.go` 覆盖宽限边界、两轮漏答、时钟跳变、并发关闭、代际隔离与日志脱敏；`go test -race ./feishu -run 'TestFeishuWS|TestFeishuSDKLogger|TestAdapterRun' -count=10 -timeout 120s` 验证竞态与稳定性。
