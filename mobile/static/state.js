export const RUNS_POLL_ACTIVE_MS = 3000;
export const RUNS_POLL_IDLE_MS = 12000;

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

function firstValue(...values) {
  for (const value of values) {
    if (typeof value === "string" && value.trim() !== "") {
      return value.trim();
    }
    if (typeof value === "number" && Number.isFinite(value) && value > 0) {
      return value;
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

function normalizeEpoch(value) {
  if (!Number.isFinite(value) || value <= 0) {
    return 0;
  }
  // 上游可能给 Unix 秒（< 1e12）或毫秒；统一收敛为毫秒。
  return value < 1e12 ? Math.round(value * 1000) : Math.round(value);
}

function timestampValue(value) {
  if (typeof value === "number") {
    return normalizeEpoch(value);
  }
  if (typeof value !== "string" || value.trim() === "") {
    return 0;
  }
  const trimmed = value.trim();
  if (/^\d+(?:\.\d+)?$/.test(trimmed)) {
    return normalizeEpoch(Number(trimmed));
  }
  const parsed = Date.parse(trimmed);
  return Number.isFinite(parsed) ? parsed : 0;
}

function nonNegativeSeconds(value) {
  if (typeof value === "string" && value.trim() === "") {
    return 0;
  }
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed <= 0) {
    return 0;
  }
  return Math.floor(parsed);
}

export function shortProjectName(value) {
  const raw = stringifyValue(value).trim();
  if (!raw) {
    return "";
  }
  const normalized = raw.replace(/[\\/]+$/, "");
  if (!normalized) {
    return "";
  }
  const parts = normalized.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || "";
}

export function formatRelativeTime(value, now = Date.now()) {
  const timestamp = timestampValue(value);
  if (!timestamp) {
    return "";
  }
  const elapsed = Math.max(0, Number(now) - timestamp);
  const minute = 60 * 1000;
  const hour = 60 * minute;
  const day = 24 * hour;
  if (elapsed < minute) {
    return "刚刚";
  }
  if (elapsed < hour) {
    return `${Math.floor(elapsed / minute)} 分钟前`;
  }
  if (elapsed < day) {
    return `${Math.floor(elapsed / hour)} 小时前`;
  }
  const date = new Date(timestamp);
  const nowDate = new Date(Number(now));
  const startOfToday = new Date(nowDate.getFullYear(), nowDate.getMonth(), nowDate.getDate()).getTime();
  const startOfTarget = new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
  const dayDiff = Math.round((startOfToday - startOfTarget) / day);
  if (dayDiff === 1) {
    return "昨天";
  }
  return `${date.getMonth() + 1}-${date.getDate()}`;
}

export function extractInboxProjects(items) {
  const latest = new Map();
  const list = Array.isArray(items) ? items : [];
  for (const item of list) {
    if (!item || typeof item !== "object") {
      continue;
    }
    const project = shortProjectName(item.workspace || item.project || item.repoRoot || "");
    if (!project) {
      continue;
    }
    const stamp = timestampValue(item.updatedAt);
    if (!latest.has(project) || stamp > latest.get(project)) {
      latest.set(project, stamp);
    }
  }
  return [...latest.keys()].sort((left, right) => {
    const delta = latest.get(right) - latest.get(left);
    if (delta !== 0) {
      return delta;
    }
    return left.localeCompare(right);
  });
}

export function filterInboxItems(items, { kind = "all", project = "", query = "" } = {}) {
  const list = Array.isArray(items) ? items : [];
  const normalizedKind = String(kind || "all").toLowerCase();
  const targetProject = String(project || "").trim();
  const needle = String(query || "").trim().toLowerCase();
  return list.filter((item) => {
    if (!item || typeof item !== "object") {
      return false;
    }
    if (normalizedKind !== "all" && String(item.kind || "").toLowerCase() !== normalizedKind) {
      return false;
    }
    const workspace = shortProjectName(item.workspace || item.project || item.repoRoot || "");
    if (targetProject && workspace !== targetProject) {
      return false;
    }
    if (!needle) {
      return true;
    }
    const title = String(item.title || "").toLowerCase();
    return title.includes(needle) || workspace.toLowerCase().includes(needle);
  });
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

export function pendingCountByKind(inbox) {
  const counts = { agy: 0, antigravity: 0, codex: 0 };
  const items = Array.isArray(inbox && inbox.items) ? inbox.items : [];
  for (const item of items) {
    if (!item || typeof item !== "object") {
      continue;
    }
    const kind = String(item.kind || "").trim().toLowerCase();
    if (kind !== "agy" && kind !== "antigravity" && kind !== "codex") {
      continue;
    }
    const attention = String(item.attention || "").trim().toLowerCase();
    if (attention && attention !== "none") {
      counts[kind] += 1;
    }
  }
  return counts;
}

export function groupInboxByProject(
  items,
  { kind = "antigravity", query = "", activeSessionKey = "" } = {},
) {
  const normalizedKind = String(kind || "").trim().toLowerCase();
  const targetKind =
    normalizedKind === "agy" ? "agy" : normalizedKind === "codex" ? "codex" : "antigravity";
  const needle = String(query || "").trim().toLowerCase();
  const list = Array.isArray(items) ? items : [];
  const groups = new Map();
  for (const item of list) {
    if (!item || typeof item !== "object") {
      continue;
    }
    const itemKind = String(item.kind || "").trim().toLowerCase();
    if (itemKind !== targetKind) {
      continue;
    }
    const workspace = shortProjectName(item.workspace || item.project || item.repoRoot || "");
    if (needle) {
      const title = String(item.title || "").toLowerCase();
      if (!title.includes(needle) && !workspace.toLowerCase().includes(needle)) {
        continue;
      }
    }
    const isOther = !workspace;
    const key = isOther ? "__other__" : workspace;
    const label = isOther ? "其他会话" : workspace;
    let project = groups.get(key);
    if (!project) {
      project = {
        key,
        label,
        isOther,
        items: [],
        pendingCount: 0,
        runningCount: 0,
        latestUpdatedAt: 0,
        containsActive: false,
      };
      groups.set(key, project);
    }
    project.items.push(item);
    const attention = String(item.attention || "").trim().toLowerCase();
    const itemState = String(item.state || "").trim().toLowerCase();
    if (attention && attention !== "none") {
      project.pendingCount += 1;
    } else if (itemState === "running" || itemState === "cancelling") {
      project.runningCount += 1;
    }
    const stamp = timestampValue(item.updatedAt);
    if (stamp > project.latestUpdatedAt) {
      project.latestUpdatedAt = stamp;
    }
    const itemKey = `${String(item.kind || "").toLowerCase()}/${item.id}`;
    if (
      activeSessionKey &&
      (itemKey === activeSessionKey || `${item.kind}/${item.id}` === activeSessionKey)
    ) {
      project.containsActive = true;
    }
  }
  const itemPriority = (item) => {
    const attention = String(item.attention || "").trim().toLowerCase();
    if (attention && attention !== "none") {
      return 0;
    }
    const itemState = String(item.state || "").trim().toLowerCase();
    if (itemState === "running" || itemState === "cancelling") {
      return 1;
    }
    return 2;
  };
  const projects = [...groups.values()];
  for (const project of projects) {
    project.items.sort((left, right) => {
      const priorityDelta = itemPriority(left) - itemPriority(right);
      if (priorityDelta !== 0) {
        return priorityDelta;
      }
      const timeDelta = timestampValue(right.updatedAt) - timestampValue(left.updatedAt);
      if (timeDelta !== 0) {
        return timeDelta;
      }
      return String(left.id || "").localeCompare(String(right.id || ""));
    });
  }
  projects.sort((left, right) => {
    if (left.isOther !== right.isOther) {
      return left.isOther ? 1 : -1;
    }
    const leftPending = left.pendingCount > 0 ? 1 : 0;
    const rightPending = right.pendingCount > 0 ? 1 : 0;
    if (leftPending !== rightPending) {
      return rightPending - leftPending;
    }
    const timeDelta = right.latestUpdatedAt - left.latestUpdatedAt;
    if (timeDelta !== 0) {
      return timeDelta;
    }
    return left.label.localeCompare(right.label);
  });
  return projects;
}

export function pickInitialSession(inbox) {
  const sections = inboxSections(inbox);
  return sections.pending[0] || sections.running[0] || sections.recent[0] || null;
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
    const label =
      name === "codex"
        ? "Codex"
        : name === "antigravity"
          ? "Antigravity 桌面"
          : name === "agy"
            ? "AG CLI"
            : name;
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

function worktreeName(value) {
  const raw = String(value || "").trim();
  if (!raw) {
    return "";
  }
  if (raw.startsWith("wt:")) {
    return shortProjectName(raw.slice(3)) || raw.slice(3).trim();
  }
  return shortProjectName(raw);
}

export function deriveRunLocation(run) {
  if (!run || typeof run !== "object") {
    return { kind: "main", label: "主仓" };
  }
  const explicit = firstString(run.worktreeLabel, run.worktree_label, run.worktreeName, run.worktree_name);
  const rawWorktree = typeof run.worktree === "string" ? run.worktree.trim() : "";
  let name = worktreeName(explicit);
  if (!name && rawWorktree && !/^(main|master|false|true|0|1)$/i.test(rawWorktree)) {
    name = worktreeName(rawWorktree);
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
    name = shortProjectName(root);
  }
  if (name) {
    return { kind: "worktree", label: name.startsWith("wt:") ? name : `wt:${name}` };
  }
  return { kind: "main", label: "主仓" };
}

function normalizeActivityActions(raw) {
  const list = Array.isArray(raw) ? raw : raw ? [raw] : [];
  const result = [];
  for (const action of list) {
    let text = "";
    if (typeof action === "string") {
      text = action.trim();
    } else if (action && typeof action === "object") {
      const verb = firstString(action.verb, action.action, action.label, action.name, action.title);
      const target = firstString(action.target, action.path, action.file, action.detail, action.description);
      text = [verb, target].filter(Boolean).join(" ");
      if (!text) {
        text = firstString(
          action.text,
          action.summary,
          stringifyValue(action.rawCmd),
          stringifyValue(action.cmd),
        );
      }
    }
    if (text) {
      result.push(text);
    }
  }
  return result.slice(-5);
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
    const actions = normalizeActivityActions(entry.actions);
    const subtext = firstString(entry.subtext, entry.subText, entry.sub_text);
    const alert = firstString(entry.alert, entry.warning, entry.error);
    const primary = firstString(
      entry.text,
      entry.headline,
      entry.message,
      entry.summary,
      entry.detail,
      entry.content,
      entry.label,
      entry.title,
      subtext,
      alert,
      entry.name,
      entry.step,
      entry.stage,
      entry.tool,
      entry.command,
      entry.description,
      entry.output,
    );
    const status = firstString(entry.status, entry.state, entry.phase);
    let text = primary;
    if (!text && actions.length > 0) {
      text = actions[0];
    }
    if (!text && status) {
      text = status;
    } else if (text && status && !text.toLowerCase().includes(status.toLowerCase())) {
      text = `${text} · ${status}`;
    }
    if (!text) {
      continue;
    }
    const item = {
      text,
      time: firstValue(
        entry.time,
        entry.ts,
        entry.at,
        entry.timestamp,
        entry.updatedAt,
        entry.updated_at,
        entry.startedAt,
        entry.createdAt,
      ),
    };
    if (subtext && subtext !== text) {
      item.subtext = subtext;
    }
    if (alert && alert !== text) {
      item.alert = alert;
    }
    if (actions.length > 0) {
      item.actions = actions;
    }
    result.push(item);
  }
  return result;
}

function normalizeCompletion(raw) {
  if (raw === null || raw === undefined) {
    return { ok: false, title: "", summary: "" };
  }
  if (typeof raw === "string" || typeof raw === "number") {
    return { ok: false, title: "", summary: stringifyValue(raw) };
  }
  if (Array.isArray(raw)) {
    return {
      ok: false,
      title: "",
      summary: normalizeActivity(raw).map((item) => item.text).join("\n"),
    };
  }
  if (typeof raw !== "object") {
    return { ok: false, title: "", summary: "" };
  }
  const title = firstString(raw.title, raw.headline, raw.name, raw.label, raw.status, raw.state);
  const summary = firstString(
    stringifyValue(raw.summary),
    stringifyValue(raw.text),
    stringifyValue(raw.message),
    stringifyValue(raw.detail),
    stringifyValue(raw.description),
    stringifyValue(raw.output),
    stringifyValue(raw.result),
  );
  if (!title && !summary) {
    const fallback = stringifyValue(raw);
    return {
      ok: raw.ok === true,
      title: "",
      summary: fallback === "{}" ? "" : fallback,
    };
  }
  return { ok: raw.ok === true, title, summary };
}

function lastAlertFrom(rawList, normalizedList) {
  for (let index = normalizedList.length - 1; index >= 0; index -= 1) {
    const alert = firstString(normalizedList[index] && normalizedList[index].alert);
    if (alert) {
      return alert;
    }
  }
  const list = Array.isArray(rawList) ? rawList : [];
  for (let index = list.length - 1; index >= 0; index -= 1) {
    const entry = list[index];
    if (!entry || typeof entry !== "object") {
      continue;
    }
    const alert = firstString(entry.alert, entry.warning, entry.error);
    if (alert) {
      return alert;
    }
  }
  return "";
}

function modelLabel(raw) {
  if (typeof raw === "string") {
    return raw.trim();
  }
  if (raw && typeof raw === "object") {
    return firstString(raw.name, raw.id, raw.model, raw.label);
  }
  return "";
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
  const project = shortProjectName(
    firstString(
      run.projectName,
      run.project_name,
      run.project,
      run.workspaceName,
      run.workspace_name,
      run.workspace,
      run.projectPath,
      run.project_path,
      run.repo,
      run.repository,
      run.repoName,
      run.repo_name,
    ),
  );
  const repo = shortProjectName(firstString(run.repo, run.repository, run.repoName, run.repo_name));
  const title = firstString(
    run.summaryTitle,
    run.summary_title,
    run.humanTitle,
    run.human_title,
    run.humanReadableTitle,
    run.human_readable_title,
    run.displayTitle,
    run.display_title,
    run.headline,
    run.title,
    run.name,
    run.task,
    run.label,
    run.prompt,
    run.goal,
    key,
  );
  const briefing = firstString(
    stringifyValue(run.briefText),
    stringifyValue(run.brief_text),
    stringifyValue(run.briefing),
    stringifyValue(run.brief),
    stringifyValue(run.summary),
    stringifyValue(run.description),
  );
  const completion = normalizeCompletion(run.completion || run.completionInfo || run.completion_info);
  const conclusion = firstString(
    stringifyValue(run.outputText),
    stringifyValue(run.output_text),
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
  const stagesRaw = run.stages || run.steps || run.stageList || run.stage_list || [];
  const activity = normalizeActivity(activityRaw);
  const stages = normalizeActivity(stagesRaw);
  const startedAt = timestampValue(
    firstValue(run.startedAt, run.started_at, run.startTime, run.start_time),
  );
  const finishedAt = timestampValue(
    firstValue(
      run.finishedAt,
      run.finished_at,
      run.completedAt,
      run.completed_at,
      run.endedAt,
      run.ended_at,
    ),
  );
  const elapsedSec = nonNegativeSeconds(
    firstValue(run.elapsedSec, run.elapsed_sec, run.durationSec, run.duration_sec),
  );
  const alert =
    firstString(run.alert) ||
    lastAlertFrom(stagesRaw, stages) ||
    lastAlertFrom(activityRaw, activity);
  return {
    key,
    title,
    status: statusRaw || (running ? "running" : "idle"),
    running,
    project,
    repo,
    repoRoot: firstString(run.repoRoot, run.repo_root, run.root, run.worktreePath, run.worktree_path),
    location: deriveRunLocation(run),
    updatedAt: firstValue(
      run.updatedAt,
      run.updated_at,
      run.completedAt,
      run.completed_at,
      run.finishedAt,
      run.finished_at,
      run.createdAt,
      run.created_at,
      run.startedAt,
      run.started_at,
      run.time,
      run.at,
    ),
    startedAt,
    finishedAt,
    elapsedSec,
    alert,
    activity,
    stages,
    briefing,
    completion,
    conclusion,
    model: modelLabel(run.model ?? run.modelName ?? run.model_name ?? run.modelId ?? run.model_id),
    role: firstString(run.role, run.agentRole, run.agent_role, run.actorRole, run.actor_role),
    worker: firstString(run.worker, run.workerName, run.worker_name),
    raw,
  };
}

function collectProjects(rawProjects, runs) {
  const names = [];
  if (Array.isArray(rawProjects)) {
    for (const item of rawProjects) {
      if (typeof item === "string") {
        names.push(shortProjectName(item));
      } else if (item && typeof item === "object") {
        names.push(
          shortProjectName(
            firstString(
              item.name,
              item.projectName,
              item.project_name,
              item.project,
              item.workspaceName,
              item.workspace_name,
              item.workspace,
              item.path,
            ),
          ),
        );
      }
    }
  } else if (rawProjects && typeof rawProjects === "object") {
    for (const [key, value] of Object.entries(rawProjects)) {
      if (value && typeof value === "object") {
        names.push(
          shortProjectName(firstString(value.name, value.projectName, value.project_name, value.workspace, key)),
        );
      } else {
        names.push(shortProjectName(key));
      }
    }
  }
  for (const run of runs) {
    names.push(run.project);
  }
  return [...new Set(names.filter(Boolean))].sort((left, right) => left.localeCompare(right));
}

function mergeSelectedRun(base, selected) {
  const merged = { ...base };
  for (const [key, value] of Object.entries(selected || {})) {
    if (value === undefined || value === null) {
      continue;
    }
    if (typeof value === "string" && value.trim() === "") {
      if (!String(merged[key] ?? "").trim()) {
        merged[key] = value;
      }
      continue;
    }
    if (
      Array.isArray(value) &&
      value.length === 0 &&
      Array.isArray(base[key]) &&
      base[key].length > 0
    ) {
      continue;
    }
    merged[key] = value;
  }
  return merged;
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
    const selectedIndex = selectedKey
      ? rawRuns.findIndex((item) => item && typeof item === "object" && runKey(item) === selectedKey)
      : -1;
    if (selectedIndex >= 0) {
      // selected 通常带 stages/briefText/outputText 等详情；与同 key 摘要合并并优先详情。
      rawRuns = rawRuns.map((item, index) =>
        index === selectedIndex ? mergeSelectedRun(item, root.selected) : item,
      );
    } else {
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
  const projects = collectProjects(root.projects, runs);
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
  const latestStamp = (run) =>
    Math.max(
      Number(run.finishedAt) || 0,
      Number(run.startedAt) || 0,
      timestampValue(run.updatedAt),
    );
  const sorted = [...runs].sort((left, right) => {
    if (left.running !== right.running) {
      return left.running ? -1 : 1;
    }
    return latestStamp(right) - latestStamp(left);
  });
  return { runs: sorted, activeCount, count: sorted.length };
}

export function runActorLabel(run) {
  if (!run || typeof run !== "object") {
    return "协作";
  }
  const model = firstString(run.model);
  const worker = firstString(run.worker);
  const role = firstString(run.role);
  const combined = [model, worker, role].filter(Boolean).join(" ").toLowerCase();
  const workerLower = worker.toLowerCase();
  if (combined.includes("astra")) {
    return "Codex · Astra";
  }
  if (combined.includes("sol") || workerLower === "sol") {
    return "Codex · Sol";
  }
  if (workerLower === "deepseek" || combined.includes("deepseek")) {
    return "DeepSeek";
  }
  if (combined.includes("codex") || combined.includes("gpt")) {
    return "Codex";
  }
  return model || worker || role || "协作";
}

export function runStatusInfo(run) {
  if (!run || typeof run !== "object") {
    return { kind: "idle", label: "空闲", abnormal: false, running: false };
  }
  const status = String(run.status || "").trim().toLowerCase();
  const worker = String(run.worker || "").trim().toLowerCase();
  const alert = String(run.alert || "").trim();
  const running = Boolean(run.running);
  if (running && alert) {
    return { kind: "warning", label: "卡住重试", abnormal: true, running: true };
  }
  if (running) {
    return {
      kind: "running",
      label: worker === "sol" ? "审查中" : "执行中",
      abnormal: false,
      running: true,
    };
  }
  if (status === "stalled" || status === "timeout" || status === "timed_out") {
    return { kind: "warning", label: "已卡住", abnormal: true, running: false };
  }
  if (status === "failed" || status === "error" || status === "errored") {
    return { kind: "error", label: "异常退出", abnormal: true, running: false };
  }
  if (
    status === "stopped" ||
    status === "cancelled" ||
    status === "canceled" ||
    status === "interrupted"
  ) {
    return { kind: "muted", label: "已停止", abnormal: false, running: false };
  }
  if (
    status === "completed" ||
    status === "done" ||
    status === "succeeded" ||
    status === "success" ||
    (run.completion && run.completion.ok === true)
  ) {
    return { kind: "done", label: "已完成", abnormal: false, running: false };
  }
  return {
    kind: "idle",
    label: String(run.status || "").trim() || "空闲",
    abnormal: false,
    running: false,
  };
}

export function runElapsedSeconds(run, nowMs = Date.now()) {
  if (!run || typeof run !== "object") {
    return 0;
  }
  const startedAt = Number(run.startedAt) || 0;
  if (run.running && startedAt > 0) {
    return Math.max(0, Math.floor((Number(nowMs) - startedAt) / 1000));
  }
  const elapsed = nonNegativeSeconds(run.elapsedSec);
  if (elapsed > 0) {
    return elapsed;
  }
  const finishedAt = Number(run.finishedAt) || 0;
  if (startedAt > 0 && finishedAt > 0) {
    return Math.max(0, Math.floor((finishedAt - startedAt) / 1000));
  }
  return 0;
}

export function formatElapsedDuration(sec) {
  const total = Math.max(0, Math.floor(Number(sec) || 0));
  if (total < 60) {
    return `${total}s`;
  }
  if (total < 3600) {
    const minutes = Math.floor(total / 60);
    const seconds = total % 60;
    return `${String(minutes).padStart(2, "0")}:${String(seconds).padStart(2, "0")}`;
  }
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  return `${hours}h ${minutes}m`;
}

export function pickCollabBannerRun(runs) {
  const list = Array.isArray(runs) ? runs.filter((run) => run && typeof run === "object") : [];
  const running = list.filter((run) => run.running);
  if (running.length > 0) {
    const banner = running.find((run) => String(run.alert || "").trim()) || running[0];
    return { ...banner, runningCount: running.length };
  }
  if (list.length > 0 && runStatusInfo(list[0]).abnormal) {
    return { ...list[0], runningCount: 0 };
  }
  return null;
}

export function validatePairCode(value) {
  return /^\d{8}$/.test(String(value || "").trim());
}

export function formatUpdatedAt(value) {
  if (!value) {
    return "";
  }
  const parsed = timestampValue(value);
  if (!parsed) {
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
