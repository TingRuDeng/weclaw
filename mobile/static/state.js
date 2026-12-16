export const RUNS_POLL_ACTIVE_MS = 2000;
export const RUNS_POLL_IDLE_MS = 6000;

const RUNNING_STATUSES = new Set([
  "active",
  "running",
  "in_progress",
  "in-progress",
  "working",
  "busy",
  "queued",
  "pending",
  "cancelling",
  "canceling",
  "starting",
]);

function firstString(...values) {
  for (const value of values) {
    if (typeof value === "string" && value.trim() !== "") {
      return value.trim();
    }
  }
  return "";
}

function stringifyValue(value) {
  if (value === null || value === undefined) {
    return "";
  }
  if (typeof value === "string") {
    return value;
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return String(value);
  }
  if (Array.isArray(value)) {
    return value.map((item) => stringifyValue(item)).filter(Boolean).join("\n");
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return "";
  }
}

function timestampValue(value) {
  if (typeof value === "number" && Number.isFinite(value)) {
    return value;
  }
  if (typeof value !== "string" || value.trim() === "") {
    return 0;
  }
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? parsed : 0;
}

export function normalizeFeatures(features) {
  return { aiRuns: Boolean(features && features.aiRuns) };
}

export function normalizeCapabilities(capabilities) {
  return {
    send: Boolean(capabilities && capabilities.send),
    interrupt: Boolean(capabilities && capabilities.interrupt),
    respond: Boolean(capabilities && capabilities.respond),
    reason: firstString(capabilities && capabilities.reason),
  };
}

export function inboxSections(inbox) {
  const items = Array.isArray(inbox && inbox.items) ? inbox.items : [];
  const pending = [];
  const running = [];
  const recent = [];
  for (const item of items) {
    if (!item || typeof item !== "object") {
      continue;
    }
    const attention = String(item.attention || "").toLowerCase();
    const state = String(item.state || "").toLowerCase();
    if (attention && attention !== "none") {
      pending.push(item);
    } else if (state === "running" || state === "cancelling") {
      running.push(item);
    } else {
      recent.push(item);
    }
  }
  const byUpdated = (left, right) => {
    const delta = timestampValue(right.updatedAt) - timestampValue(left.updatedAt);
    if (delta !== 0) {
      return delta;
    }
    return String(left.id || "").localeCompare(String(right.id || ""));
  };
  pending.sort(byUpdated);
  running.sort(byUpdated);
  recent.sort(byUpdated);
  return { pending, running, recent };
}

export function pendingCount(inbox) {
  return inboxSections(inbox).pending.length;
}

export function sourceWarnings(inbox) {
  const sources = (inbox && inbox.sources) || {};
  const warnings = [];
  for (const [name, health] of Object.entries(sources)) {
    if (!health || typeof health !== "object") {
      continue;
    }
    const status = String(health.status || "").toLowerCase();
    const available = health.available !== false;
    const healthy = status === "" || status === "ok" || status === "ready" || status === "healthy";
    if (available && healthy) {
      continue;
    }
    const label = name === "codex" ? "Codex" : name === "antigravity" ? "Antigravity 桌面" : name;
    warnings.push({
      name,
      label,
      code: firstString(health.error_code, health.code, status),
      text: `${label} 来源不可用${firstString(health.error_code, health.code, status) ? `（${firstString(health.error_code, health.code, status)}）` : ""}`,
    });
  }
  return warnings;
}

export function isRunningStatus(status) {
  const normalized = String(status || "").trim().toLowerCase();
  if (RUNNING_STATUSES.has(normalized)) {
    return true;
  }
  return normalized.includes("run") && !normalized.includes("completed") && !normalized.includes("success") && !normalized.includes("fail");
}

export function runKey(run) {
  if (!run || typeof run !== "object") {
    return "";
  }
  return firstString(run.runId, run.run_id, run.key, run.id, run.runKey, run.run_key);
}

function basename(value) {
  const normalized = String(value || "").replace(/\/+$/, "");
  if (!normalized) {
    return "";
  }
  const parts = normalized.split("/");
  return parts[parts.length - 1] || "";
}

export function deriveRunLocation(run) {
  if (!run || typeof run !== "object") {
    return { kind: "main", label: "主仓" };
  }
  const explicit = firstString(run.worktreeLabel, run.worktree_label, run.worktreeName, run.worktree_name);
  const rawWorktree = typeof run.worktree === "string" ? run.worktree.trim() : "";
  let name = explicit;
  if (!name && rawWorktree && !/^(main|master|false|true|0|1)$/i.test(rawWorktree)) {
    name = rawWorktree.startsWith("wt:") ? rawWorktree.slice(3) : basename(rawWorktree);
  }
  if (!name && rawWorktree.toLowerCase() === "wt") {
    name = "";
  }
  const root = firstString(run.repoRoot, run.repo_root, run.worktreePath, run.worktree_path, run.root, run.path);
  if (!name && root) {
    const match = root.match(/(?:^|\/)(?:worktrees|\.worktrees|\.weclaw-worktrees|wt)\/([^/]+)\/?$/);
    if (match) {
      name = match[1];
    }
  }
  if (!name && run.isWorktree && root) {
    name = basename(root);
  }
  if (name) {
    return { kind: "worktree", label: name.startsWith("wt:") ? name : `wt:${name}` };
  }
  return { kind: "main", label: "主仓" };
}

function normalizeActivity(raw) {
  const entries = Array.isArray(raw) ? raw : raw ? [raw] : [];
  const result = [];
  for (const entry of entries) {
    if (typeof entry === "string") {
      if (entry.trim() !== "") {
        result.push({ text: entry, time: "" });
      }
      continue;
    }
    if (!entry || typeof entry !== "object") {
      continue;
    }
    const text = firstString(
      entry.text,
      entry.message,
      entry.summary,
      entry.detail,
      entry.content,
      entry.label,
      entry.title,
    );
    if (!text) {
      continue;
    }
    result.push({
      text,
      time: firstString(entry.time, entry.at, entry.timestamp, entry.updatedAt, entry.updated_at),
    });
  }
  return result;
}

function normalizeRun(raw, fallbackKey = "") {
  if (!raw || typeof raw !== "object") {
    return null;
  }
  const run = raw.run && typeof raw.run === "object" ? { ...raw, ...raw.run } : raw;
  const key = runKey(run) || fallbackKey;
  if (!key) {
    return null;
  }
  const statusRaw = firstString(run.status, run.state, run.runState, run.run_state, run.phase);
  const running = Boolean(run.active || run.running) || isRunningStatus(statusRaw);
  const project = firstString(
    run.projectName,
    run.project_name,
    run.project,
    run.workspaceName,
    run.workspace_name,
    run.workspace,
    run.repo,
    run.repository,
    run.repoName,
  );
  const title = firstString(run.title, run.name, run.task, run.label, run.prompt, run.goal, key);
  const briefing = firstString(
    stringifyValue(run.briefing),
    stringifyValue(run.brief),
    stringifyValue(run.summary),
    stringifyValue(run.description),
  );
  const conclusion = firstString(
    stringifyValue(run.conclusion),
    stringifyValue(run.result),
    stringifyValue(run.outcome),
    stringifyValue(run.finalAnswer),
    stringifyValue(run.final_answer),
    stringifyValue(run.final),
    stringifyValue(run.reply),
    stringifyValue(run.answer),
  );
  const activityRaw = run.activity || run.events || run.timeline || run.logs || run.progress || [];
  return {
    key,
    title,
    status: statusRaw || (running ? "running" : "idle"),
    running,
    project,
    repo: firstString(run.repo, run.repository, run.repoName, run.repo_name),
    repoRoot: firstString(run.repoRoot, run.repo_root, run.root, run.worktreePath, run.worktree_path),
    location: deriveRunLocation(run),
    updatedAt: firstString(run.updatedAt, run.updated_at, run.createdAt, run.created_at, run.startedAt, run.finishedAt),
    activity: normalizeActivity(activityRaw),
    briefing,
    conclusion,
    raw,
  };
}

export function extractRunsPayload(payload) {
  const root = payload && typeof payload === "object" ? payload : {};
  let rawRuns = [];
  if (Array.isArray(root.runs)) {
    rawRuns = root.runs;
  } else if (root.runs && typeof root.runs === "object") {
    rawRuns = Object.entries(root.runs).map(([key, value]) => {
      if (value && typeof value === "object" && !Array.isArray(value)) {
        return { ...value, key: runKey(value) || key };
      }
      return { key, title: stringifyValue(value) };
    });
  } else if (Array.isArray(root.items)) {
    rawRuns = root.items;
  }
  if (root.selected && typeof root.selected === "object") {
    const selectedKey = runKey(root.selected);
    if (!selectedKey || !rawRuns.some((item) => runKey(item) === selectedKey)) {
      rawRuns = [root.selected, ...rawRuns];
    }
  }
  const seen = new Set();
  const runs = [];
  for (const item of rawRuns) {
    const normalized = normalizeRun(item);
    if (!normalized || seen.has(normalized.key)) {
      continue;
    }
    seen.add(normalized.key);
    runs.push(normalized);
  }
  const reportedActive = Number(
    root.activeCount ?? root.active_count ?? (root.counts && root.counts.active) ?? (root.summary && root.summary.activeCount),
  );
  const activeFromRuns = runs.filter((run) => run.running).length;
  const activeCount = Number.isFinite(reportedActive) && reportedActive >= 0 ? reportedActive : activeFromRuns;
  const projects = [...new Set(runs.map((run) => run.project).filter(Boolean))].sort((left, right) =>
    left.localeCompare(right),
  );
  return { runs, activeCount, projects };
}

export function filterRuns(runs, { project = "", runningOnly = false } = {}) {
  return (Array.isArray(runs) ? runs : []).filter((run) => {
    if (runningOnly && !run.running) {
      return false;
    }
    if (project && run.project !== project) {
      return false;
    }
    return true;
  });
}

export function relatedRunsSummary(payload) {
  const { runs, activeCount } = extractRunsPayload(payload);
  return { runs, activeCount, count: runs.length };
}

export function validatePairCode(value) {
  return /^\d{8}$/.test(String(value || "").trim());
}

export function formatUpdatedAt(value) {
  if (!value) {
    return "";
  }
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) {
    return String(value);
  }
  const date = new Date(parsed);
  const pad = (number) => String(number).padStart(2, "0");
  return `${date.getMonth() + 1}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

export function sessionStateLabel(state, attention, awaitDesktop) {
  if (awaitDesktop || attention === "await_desktop") {
    return "等待桌面端";
  }
  if (attention === "approval") {
    return "待审批";
  }
  if (attention === "user_input") {
    return "待回答";
  }
  switch (String(state || "").toLowerCase()) {
    case "running":
      return "运行中";
    case "idle":
      return "空闲";
    case "cancelling":
      return "停止中";
    case "failed":
      return "失败";
    case "unavailable":
      return "不可用";
    default:
      return state ? String(state) : "未知";
  }
}

export function interactionKindLabel(kind) {
  return kind === "approval" ? "审批" : kind === "user_input" ? "问答" : "交互";
}
