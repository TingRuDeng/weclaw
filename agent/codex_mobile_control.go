package agent

// CodexMobileControlCapability 报告当前 Codex Agent 是否具备手机端可验证的
// 官方 native standalone daemon 控制能力；managed/stdio 与未知拓扑保持不可控。
func (a *ACPAgent) CodexMobileControlCapability() (bool, string) {
	if a == nil || a.protocol != protocolCodexAppServer {
		return false, "runtime_not_controllable"
	}
	if !a.usesOfficialCodexDaemon() || a.codexDesktopHostSelection {
		return false, "runtime_not_controllable"
	}
	return true, ""
}
