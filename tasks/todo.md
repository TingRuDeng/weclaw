# 当前任务记录

## 待跟进事项

- [ ] 发版前真机验收：在独立隔离环境中按需运行 `WECLAW_TEST_CODEX_DAEMON_PROTOCOL=1` 双客户端协议测试，并完成 Codex App、飞书与微信真实链路的端到端冒烟验证。
- [ ] Wave 3B 架构瘦身规划：待真机验收稳定后，分批清理被默认 `native` 旁路的旧 `shared`/`daemon`/Desktop IPC 冗余代码、拆解 `messaging.Handler` 多锁与子域职责，并评估聊天用户与主机管理员分级权限方案。
