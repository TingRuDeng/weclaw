import { createBridge, extractPairFromLocation } from "./bridge.js";
import {
  cleanUserMessageText,
  copyTextFallback,
  el,
  replaceChildren,
  renderDiff,
  renderMarkdown,
  svgIcon,
} from "./render.js";
import {
  RUNS_POLL_ACTIVE_MS,
  RUNS_POLL_IDLE_MS,
  extractRunsPayload,
  filterRuns,
  formatRelativeTime,
  formatUpdatedAt,
  groupInboxByProject,
  interactionKindLabel,
  normalizeCapabilities,
  normalizeFeatures,
  pendingCount,
  pendingCountByKind,
  pickInitialSession,
  relatedRunsSummary,
  sessionStateLabel,
  shortProjectName,
  sourceWarnings,
  validatePairCode,
} from "./state.js";

const THEME_STORAGE_KEY = "weclaw-mobile-theme";
const INBOX_FILTER_STORAGE_KEY = "weclaw-mobile-inbox-source";
const INBOX_FILTER_ORDER = ["agy", "antigravity", "codex"];

function normalizeInboxFilter(value) {
  const normalized = String(value || "").trim().toLowerCase();
  return INBOX_FILTER_ORDER.includes(normalized) ? normalized : "";
}

function mapPairError(error) {
  const status = error && error.status;
  const code = (error && error.code) || "";
  if (status === 429 || code === "rate_limited") {
    return "配对尝试过于频繁，请稍后再试";
  }
  if (status === 401 || code === "session_expired" || code === "session_revoked") {
    return "配对凭据已过期或已使用，请重新生成配对码";
  }
  if (status === 400 || code === "invalid_request") {
    return "配对凭据无效，请检查短码或二维码";
  }
  if (status === 0 || code === "network_error") {
    return "无法连接服务，请检查网络与公网地址";
  }
  return (error && error.message) || "配对失败，请稍后重试";
}

const RETRY_PROGRESS_PREFIX = "桌面端连接波动，正在自动重试";

function isRetryProgressText(text) {
  return String(text || "").trim().startsWith(RETRY_PROGRESS_PREFIX);
}

function extractRuntimeAttempt(text) {
  const match = String(text || "").match(/(?:attempt\s*#?\s*|第\s*)(\d+)/i);
  if (!match) {
    return 0;
  }
  const attempt = Number.parseInt(match[1], 10);
  return Number.isFinite(attempt) && attempt > 0 ? attempt : 0;
}

function matchesRuntimeErrorHint(text, hints) {
  const lower = String(text || "").toLowerCase();
  return hints.some((hint) => lower.includes(hint));
}

function looksTechnicalRuntimeError(raw) {
  const text = String(raw ?? "").trim();
  if (!text) {
    return false;
  }
  if (isRetryProgressText(text)) {
    return true;
  }
  if (
    /API error|attempt\s*#?\s*\d+|\bEOF\b|timeout|timed out|deadline exceeded|connection reset|connection refused|ECONNRESET|ETIMEDOUT|ENOTFOUND|broken pipe|overloaded|unavailable|bad gateway|gateway timeout|service unavailable|rate[_\s-]?limit|quota|too many requests|unauthorized|forbidden|permission|access denied|\b(?:sidecar|daemon)\b/i.test(
      text,
    )
  ) {
    return true;
  }
  if (/(^|\D)(401|403|429|500|502|503|504)(\D|$)/.test(text)) {
    return true;
  }
  if (/^\s*[{[]/.test(text) || /\n\s+at\s+/.test(text)) {
    return true;
  }
  if (/\b(?:Error|Exception|TypeError|ReferenceError|panic):/.test(text)) {
    return true;
  }
  return text.length > 160 && !/[\u3400-\u9fff]/.test(text);
}

function isFriendlyChineseError(text) {
  return /[\u3400-\u9fff]/.test(text) && text.length <= 240;
}

export function humanizeRuntimeError(raw, { retrying = false } = {}) {
  const text = String(raw ?? "").trim();
  if (!text) {
    return "";
  }
  const lower = text.toLowerCase();
  if (!retrying) {
    if (lower === "network_error") {
      return "无法连接到办公电脑，请检查 Wi-Fi 或 MeshArc / Tailscale";
    }
    if (lower === "sidecar_unavailable") {
      return "桌面端 Antigravity 暂未连接，请确认桌面端已打开";
    }
    if (lower === "daemon_unavailable") {
      return "桌面端 Codex 暂未连接，请确认桌面端已运行";
    }
    if (lower === "runtime_draining") {
      return "本机服务正在重启，请几秒后重试";
    }
    if (lower === "ai_runs_unavailable") {
      return "协作监控服务暂不可用";
    }
    if (lower === "agy_unavailable") {
      return "AG CLI 暂不可用，请确认本机 Agy 已配置并可用";
    }
    if (lower === "workspace_forbidden") {
      return "工作空间未授权或已隐藏，请选择允许的项目目录";
    }
  }
  if (isRetryProgressText(text)) {
    if (retrying) {
      return text;
    }
    return "桌面端连接中断或超时，请稍后重试或到桌面端查看";
  }
  if (retrying) {
    if (isFriendlyChineseError(text) && !looksTechnicalRuntimeError(text)) {
      return text;
    }
    const attempt = extractRuntimeAttempt(text);
    return attempt > 0
      ? `${RETRY_PROGRESS_PREFIX}（第 ${attempt} 次）…`
      : `${RETRY_PROGRESS_PREFIX}…`;
  }
  if (
    matchesRuntimeErrorHint(lower, [
      "401",
      "403",
      "unauthorized",
      "forbidden",
      "permission",
      "access denied",
      "authentication",
      "invalid api key",
      "鉴权",
      "权限",
      "登录状态",
    ])
  ) {
    return "桌面端登录状态或权限异常，请到桌面端确认";
  }
  if (
    matchesRuntimeErrorHint(lower, [
      "429",
      "rate limit",
      "rate_limit",
      "ratelimit",
      "too many requests",
      "quota",
      "限流",
      "配额",
    ])
  ) {
    return "桌面端模型请求限流或配额不足，请稍后再试";
  }
  if (
    matchesRuntimeErrorHint(lower, [
      "api error",
      "eof",
      "timeout",
      "timed out",
      "deadline exceeded",
      "connection reset",
      "connection refused",
      "broken pipe",
      "stream read",
      "overloaded",
      "unavailable",
      "bad gateway",
      "gateway timeout",
      "service unavailable",
      "network",
      "socket",
      "fetch failed",
      "load failed",
      "tls handshake",
      "500",
      "502",
      "503",
      "504",
    ])
  ) {
    return "桌面端连接中断或超时，请稍后重试或到桌面端查看";
  }
  if (isFriendlyChineseError(text) && !looksTechnicalRuntimeError(text)) {
    return text;
  }
  return "桌面端执行遇到异常，请稍后重试或到桌面端查看";
}

function normalizeProgressEntries(rawTexts, rawErrors) {
  const texts = Array.isArray(rawTexts) ? rawTexts.map(String) : [];
  const errors = Array.isArray(rawErrors) ? rawErrors : [];
  const merged = [];
  texts.forEach((original, index) => {
    if (!original.trim()) {
      return;
    }
    const originalError = Boolean(errors[index]);
    const retrying =
      originalError || isRetryProgressText(original) || looksTechnicalRuntimeError(original);
    let text = original;
    let error = originalError;
    if (retrying) {
      text = humanizeRuntimeError(original, { retrying: true });
      error =
        originalError ||
        isRetryProgressText(text) ||
        isRetryProgressText(original) ||
        text !== original;
    }
    if (!text.trim()) {
      return;
    }
    const entry = { text, error: Boolean(error) };
    const last = merged[merged.length - 1];
    if (last && isRetryProgressText(last.text) && isRetryProgressText(entry.text)) {
      merged[merged.length - 1] = entry;
    } else if (last && last.error && entry.error && last.text === entry.text) {
      merged[merged.length - 1] = entry;
    } else {
      merged.push(entry);
    }
  });
  return merged;
}

function codeMessage(code) {
  switch (code) {
    case "delivery_unknown":
      return "结果未确认，不自动重发。请刷新会话确认状态。";
    case "turn_changed":
      return "活动 turn 已变化，请刷新会话";
    case "interaction_resolved":
      return "交互已处理或已过期";
    case "conversation_busy":
      return "会话当前忙碌，请稍后再试";
    case "session_not_found":
      return "会话不存在";
    case "session_revoked":
      return "设备会话已吊销，请重新配对";
    case "session_expired":
      return "设备会话已过期，请重新配对";
    case "run_not_found":
      return "任务已失效，请刷新列表";
    case "workspace_forbidden":
      return "工作空间未授权或已隐藏，请选择服务端允许的项目目录";
    case "agy_unavailable":
      return "AG CLI 暂不可用，请确认本机 Agy 已配置并可用";
    case "ai_runs_unavailable":
      return "协作监控服务暂不可用";
    case "daemon_unavailable":
      return "桌面端 Codex 暂未连接，请确认桌面端已运行";
    case "sidecar_unavailable":
      return "桌面端 Antigravity 暂未连接，请确认桌面端已打开";
    case "runtime_draining":
      return "本机服务正在重启，请几秒后重试";
    case "network_error":
      return "无法连接到办公电脑，请检查 Wi-Fi 或 MeshArc / Tailscale";
    case "invalid_request":
      return "请求参数无效";
    default:
      return "";
  }
}

function mapApiError(error) {
  if (!error) {
    return "请求失败，请稍后重试";
  }
  if (error.status === 0 || error.code === "network_error") {
    return "无法连接到办公电脑，请检查 Wi-Fi 或 MeshArc / Tailscale";
  }
  const mapped = codeMessage(error.code);
  if (mapped) {
    return mapped;
  }
  const rawMessage = typeof error.message === "string" ? error.message.trim() : "";
  if (rawMessage) {
    const friendly = humanizeRuntimeError(rawMessage, { retrying: false });
    if (friendly) {
      return friendly;
    }
  }
  return "请求失败，请稍后重试";
}

function syncWarningText(code) {
  if (code === "daemon_unavailable") {
    return "Codex 同步已降级：桌面端 Codex 暂未连接，请确认桌面端已运行";
  }
  if (code === "sidecar_unavailable") {
    return "Antigravity 同步已降级：桌面端 Antigravity 暂未连接，请确认桌面端已打开";
  }
  if (code === "agy_unavailable") {
    return "AG CLI 同步已降级：本机 Agy 暂不可用，请确认已配置并启动";
  }
  if (code === "workspace_forbidden") {
    return "工作空间未授权或已隐藏，请重新选择允许的项目目录";
  }
  return "实时同步已降级，请稍后重试";
}

function parseScannedPair(result) {
  if (result && typeof result === "object") {
    const secret = typeof result.secret === "string" ? result.secret.trim() : "";
    const code = typeof result.code === "string" ? result.code.trim() : "";
    const pairId = typeof result.pairId === "string" ? result.pairId.trim() : "";
    if (secret || pairId || code) {
      return { secret, pairId, code };
    }
    const nested = result.url || result.value || result.text || "";
    if (typeof nested === "string") {
      return parseScannedPair(nested);
    }
    return null;
  }
  const raw = typeof result === "string" ? result.trim() : "";
  if (!raw) {
    return null;
  }
  const hashIndex = raw.indexOf("#");
  if (hashIndex !== -1) {
    try {
      const params = new URLSearchParams(raw.slice(hashIndex + 1));
      const secret = (params.get("pair") || "").trim();
      const pairId = (params.get("pairId") || params.get("pair_id") || "").trim();
      if (secret || pairId) {
        return { secret, pairId, code: "" };
      }
    } catch {
      // 继续按原始文本解析。
    }
  }
  const queryMatch = raw.match(/(?:^|[?&])pair=([^&#]+)/);
  if (queryMatch) {
    return { secret: decodeURIComponent(queryMatch[1]), pairId: "", code: "" };
  }
  if (validatePairCode(raw)) {
    return { secret: "", pairId: "", code: raw };
  }
  if (/^[A-Za-z0-9_-]{16,}$/.test(raw)) {
    return { secret: raw, pairId: "", code: "" };
  }
  return null;
}

export function createMobileApp(options = {}) {
  const win = options.window || (typeof window !== "undefined" ? window : globalThis);
  const doc = options.document || (win && win.document) || globalThis.document;
  const root = doc && typeof doc.getElementById === "function" ? doc.getElementById("app") : null;
  if (!root) {
    throw new Error("WeClaw mobile app root #app is missing");
  }
  const fetchImpl =
    options.fetch ||
    (win && typeof win.fetch === "function" ? win.fetch.bind(win) : globalThis.fetch?.bind(globalThis));
  const EventSourceCtor =
    options.EventSource || (win && win.EventSource) || globalThis.EventSource;
  const scheduler = options.scheduler || {
    setTimeout: (callback, delay) =>
      (win && typeof win.setTimeout === "function" ? win.setTimeout : globalThis.setTimeout)(callback, delay),
    clearTimeout: (timer) =>
      (win && typeof win.clearTimeout === "function" ? win.clearTimeout : globalThis.clearTimeout)(timer),
  };
  const storage =
    options.storage !== undefined ? options.storage : win && win.localStorage ? win.localStorage : null;
  function readStoredInboxFilter() {
    if (!storage || typeof storage.getItem !== "function") {
      return "";
    }
    try {
      return normalizeInboxFilter(storage.getItem(INBOX_FILTER_STORAGE_KEY));
    } catch {
      return "";
    }
  }
  const savedInboxFilter = readStoredInboxFilter();
  const location =
    options.location || (win && win.location) || { pathname: "/", search: "", hash: "" };
  const history =
    options.history ||
    (win && win.history) || {
      replaceState() {},
    };
  const native =
    options.native !== undefined ? options.native : win && win.WeClawNative ? win.WeClawNative : null;

  const client = createBridge({
    window: win,
    native,
    fetchImpl,
    EventSource: EventSourceCtor,
    scheduler,
    location,
    history,
  });

  const state = {
    screen: "unpaired",
    paired: false,
    device: null,
    capabilities: normalizeCapabilities(null),
    features: { aiRuns: false },
    pairBusy: false,
    pairError: "",
    pairHint: "",
    pairCode: "",
    deviceName: "",
    inbox: { sources: {}, items: [] },
    inboxError: "",
    inboxFilter: savedInboxFilter || "agy",
    inboxFilterInitialized: false,
    inboxFilterPinned: Boolean(savedInboxFilter),
    inboxQuery: "",
    sidebarProjectExpanded: {},
    sidebarProjectShowAll: {},
    sidebarOpen: false,
    inboxLoaded: false,
    sidebarRefreshing: false,
    autoOpenSession: false,
    sessionKind: "",
    sessionId: "",
    sessionKey: "",
    session: null,
    sessionProgress: [],
    sessionProgressErrors: [],
    sessionReply: "",
    sessionMessages: [],
    sessionLiveTurn: null,
    sessionInteractions: [],
    sessionError: "",
    sessionNotice: "",
    sessionSyncWarning: "",
    sessionStreamWarning: "",
    composerText: "",
    sessionSentMessages: [],
    composerBusy: false,
    stopGuardUntil: 0,
    scrollFollowMode: "following",
    interactionBusyId: "",
    interactionBusyIds: {},
    interactionSelections: {},
    interactionErrors: {},
    interruptBusy: false,
    agyNewSession: {
      open: false,
      loading: false,
      error: "",
      workspaces: [],
      path: "",
      creating: false,
      createError: "",
    },
    agyConfig: {
      loading: false,
      loaded: false,
      error: "",
      updateError: "",
      updating: false,
      updatingField: "",
      data: null,
    },
    agRuns: { loaded: false, loading: false, error: "", runs: [], activeCount: 0, count: 0 },
    agDrawer: {
      open: false,
      expanded: false,
      tab: "activity",
      selectedKey: "",
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    },
    runs: {
      all: [],
      activeCount: 0,
      projects: [],
      loading: false,
      loaded: false,
      error: "",
      filterProject: "",
      runningOnly: false,
    },
    runDrawer: {
      open: false,
      runKey: "",
      run: null,
      tab: "activity",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    },
    confirmInterrupt: { open: false, busy: false, error: "" },
    theme: "system",
    toast: "",
  };

  const refs = { root };
  let screenRefs = null;
  let activeStream = null;
  let streamSeq = 0;
  let sessionGeneration = 0;
  const sessionControllers = new Set();
  let runsPollTimer = null;
  let runsPollController = null;
  let runsSeq = 0;
  let diffAbort = null;
  let diffSeq = 0;
  let runDrawerGeneration = 0;
  let runDetailAbort = null;
  let runDetailSeq = 0;
  let agRunsAbort = null;
  let agRunsSeq = 0;
  let agDetailAbort = null;
  let agDetailSeq = 0;
  let agDiffAbort = null;
  let agDiffSeq = 0;
  let agyNewSessionAbort = null;
  let agyNewSessionSeq = 0;
  let agyConfigAbort = null;
  let agyConfigSeq = 0;
  let sidebarInboxAbort = null;
  let sidebarInboxSeq = 0;
  let sidebarMediaQuery = null;
  let sidebarMediaListener = null;
  let sidebarSwipeTarget = null;
  let sidebarSwipeHandlers = null;
  let sidebarSwipe = null;
  let disposed = false;
  let resumeInFlight = false;
  let mobileBackHandler = null;
  let runsReturnTarget = null;
  let sessionScrollAttached = false;
  let sessionScrollTarget = null;
  let sessionScrollHandlers = null;
  let sessionFirstSnapshot = true;
  let liveTurnCounter = 0;
  let localSendSeq = 0;
  let followMode = "following";
  let programmaticScrollHold = false;
  let programmaticScrollTimer = null;
  let lastUserScrollIntentAt = 0;
  let scrollBottomRevealTimer = null;
  let liveTimer = null;
  let liveTimerLiveKey = "";
  let liveTimerStartedAt = 0;
  let lastCompositionEndAt = 0;
  let viewportBaselineHeight = 0;
  let viewportOrientation = "";
  let visualViewportTarget = null;
  let visualViewportResizeHandler = null;
  let visualViewportScrollHandler = null;
  const expandedUserMessages = new Set();

  function currentTheme() {
    let saved = "";
    try {
      saved = storage && typeof storage.getItem === "function" ? storage.getItem(THEME_STORAGE_KEY) || "" : "";
    } catch {
      saved = "";
    }
    if (saved === "light" || saved === "dark") {
      return saved;
    }
    try {
      if (win && typeof win.matchMedia === "function" && win.matchMedia("(prefers-color-scheme: dark)").matches) {
        return "dark";
      }
    } catch {
      // 旧 WebView 缺少 matchMedia 时回退浅色。
    }
    return "light";
  }

  function applyTheme(theme, persist) {
    const normalized = theme === "dark" ? "dark" : "light";
    const rootElement = doc.documentElement;
    if (rootElement) {
      rootElement.setAttribute("data-theme", normalized);
    }
    state.theme = normalized;
    if (persist && storage && typeof storage.setItem === "function") {
      try {
        storage.setItem(THEME_STORAGE_KEY, normalized);
      } catch {
        // 私密模式可能禁止 localStorage，主题切换仍应生效。
      }
    }
    updateThemeButton();
    const setStatusBarStyle = client.native && client.native.setStatusBarStyle;
    if (typeof setStatusBarStyle === "function") {
      try {
        setStatusBarStyle.call(client.native, normalized);
      } catch {
        // 宿主状态栏同步失败不得阻断主题切换。
      }
    }
  }

  function updateThemeButton() {
    const menu = refs.dialogs && refs.dialogs.menu;
    if (!menu || !menu.themeButton) {
      return;
    }
    const effective = currentTheme();
    const currentLabel = effective === "dark" ? "深色" : "浅色";
    const nextLabel = effective === "dark" ? "浅色" : "深色";
    menu.themeButton.textContent = `外观主题 · 当前${currentLabel}（切换${nextLabel}）`;
    menu.themeButton.setAttribute("aria-label", effective === "dark" ? "切换到浅色主题" : "切换到深色主题");
    if (refs.sidebarThemeButton) {
      refs.sidebarThemeButton.setAttribute(
        "aria-label",
        effective === "dark" ? "切换到浅色主题" : "切换到深色主题",
      );
    }
  }

  function updateMenuDialog() {
    const menu = refs.dialogs && refs.dialogs.menu;
    if (!menu) {
      return;
    }
    if (state.paired && state.device) {
      const mode = client.isNative() ? "鸿蒙原生" : "Web PWA";
      menu.device.textContent = `${state.device.name || "已配对设备"} · ${mode}`;
      menu.device.hidden = false;
    } else if (state.paired) {
      menu.device.textContent = client.isNative() ? "已配对 · 鸿蒙原生" : "已配对 · Web PWA";
      menu.device.hidden = false;
    } else {
      menu.device.textContent = "";
      menu.device.hidden = true;
    }
    menu.hostButton.hidden = !(
      client.isNative() &&
      client.native &&
      typeof client.native.openHostSwitcher === "function"
    );
    menu.logoutButton.hidden = !state.paired;
    updateThemeButton();
  }

  function initialAgyConfigState() {
    return {
      loading: false,
      loaded: false,
      error: "",
      updateError: "",
      updating: false,
      updatingField: "",
      data: null,
    };
  }

  function abortAgyConfig() {
    agyConfigSeq += 1;
    if (agyConfigAbort) {
      try {
        agyConfigAbort.abort();
      } catch {
        // 忽略已完成的配置请求。
      }
      agyConfigAbort = null;
    }
  }

  function agyConfigSessionActive() {
    return state.screen === "session" && state.sessionKind === "agy";
  }

  function agySessionRunning() {
    const session = state.session || {};
    const rawState = String(session.state || "").toLowerCase();
    return (
      rawState === "running" ||
      rawState === "cancelling" ||
      Boolean(state.sessionLiveTurn && state.sessionLiveTurn.active)
    );
  }

  function agyConfigOptionValue(option, fallback = "") {
    if (typeof option === "string") {
      return option.trim();
    }
    if (!option || typeof option !== "object") {
      return fallback;
    }
    return (
      String(option.value ?? option.id ?? option.name ?? "").trim() || fallback
    );
  }

  function agyConfigOptionLabel(option) {
    if (typeof option === "string") {
      return option.trim();
    }
    if (!option || typeof option !== "object") {
      return "";
    }
    return (
      String(option.label ?? option.name ?? option.value ?? option.id ?? "").trim() ||
      agyConfigOptionValue(option)
    );
  }

  function formatAgyConfigOptionLabel(field, option) {
    const rawValue = agyConfigOptionValue(option);
    const candidates = [];
    if (typeof option === "string") {
      candidates.push(option.trim().toLowerCase());
    } else if (option && typeof option === "object") {
      for (const key of ["value", "id"]) {
        const value = option[key];
        if (value !== undefined && value !== null && String(value).trim()) {
          candidates.push(String(value).trim().toLowerCase());
        }
      }
    }
    if (candidates.length === 0 && rawValue) {
      candidates.push(rawValue.toLowerCase());
    }
    const labels = field === "mode"
      ? {
          default: "默认（按需审批）",
          plan: "仅规划（不改代码）",
          "accept-edits": "自动同意文件编辑",
          accept_edits: "自动同意文件编辑",
          auto: "自动执行",
          execute: "自动执行",
        }
      : field === "thoughtLevel"
        ? {
            none: "关闭思考",
            low: "轻量",
            medium: "均衡",
            balanced: "均衡",
            high: "深度",
            xhigh: "超深度",
            max: "最高",
          }
        : null;
    if (labels) {
      for (const candidate of candidates) {
        if (Object.prototype.hasOwnProperty.call(labels, candidate)) {
          return labels[candidate];
        }
      }
    }
    return agyConfigOptionLabel(option) || rawValue;
  }

  function renderMenuAgyConfig() {
    const menu = refs.dialogs && refs.dialogs.menu;
    if (!menu || !menu.agySection) {
      return;
    }
    if (!agyConfigSessionActive()) {
      menu.agySection.hidden = true;
      return;
    }
    menu.agySection.hidden = false;
    const config = state.agyConfig;
    const data = config.data && typeof config.data === "object" ? config.data : null;
    const running = agySessionRunning();
    const disabled = Boolean(
      config.loading ||
        config.updating ||
        running ||
        !config.loaded ||
        !data,
    );
    const fields = [
      ["model", "modelOptions", "model"],
      ["thoughtLevel", "thoughtLevelOptions", "thoughtLevel"],
      ["mode", "modeOptions", "mode"],
    ];
    for (const [field, optionsKey, valueKey] of fields) {
      const select = menu.agyFields && menu.agyFields[field];
      if (!select) {
        continue;
      }
      select.disabled = disabled;
      let options = data && Array.isArray(data[optionsKey]) ? data[optionsKey] : [];
      if (field === "thoughtLevel" && options.length === 0 && data && Array.isArray(data.effortOptions)) {
        options = data.effortOptions;
      }
      const current = String((data && data[valueKey]) || "").trim();
      const nodes = [];
      const seen = new Set();
      for (const option of options) {
        const value = agyConfigOptionValue(option);
        if (!value || seen.has(value)) {
          continue;
        }
        seen.add(value);
        nodes.push(
          el(doc, "option", {
            text: formatAgyConfigOptionLabel(field, option) || value,
            props: { value },
          }),
        );
      }
      if (current && !seen.has(current)) {
        nodes.push(el(doc, "option", { text: current, props: { value: current } }));
      }
      if (nodes.length === 0) {
        nodes.push(el(doc, "option", { text: "暂无可选项", props: { value: "" } }));
      }
      replaceChildren(doc, select, nodes);
      select.value = current || (nodes[0] && nodes[0].value) || "";
      select.setAttribute("aria-busy", config.updating && config.updatingField === field ? "true" : "false");
    }
    menu.agyHint.hidden = !running || config.loading;
    let statusText = "";
    let isError = false;
    if (config.loading) {
      statusText = "正在加载参数…";
    } else if (config.error) {
      statusText = config.error;
      isError = true;
    } else if (config.updating) {
      statusText = "正在更新参数…";
    } else if (config.updateError) {
      statusText = config.updateError;
      isError = true;
    }
    menu.agyStatus.textContent = statusText;
    menu.agyStatus.className = `menu-agy-status${isError ? " error" : ""}`;
    menu.agyStatus.hidden = !statusText;
  }

  function handleMenuDialogClosed() {
    abortAgyConfig();
    state.agyConfig = initialAgyConfigState();
  }

  async function loadAgyConfig() {
    if (!agyConfigSessionActive() || disposed) {
      return;
    }
    abortAgyConfig();
    const seq = agyConfigSeq;
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const id = state.sessionId;
    const controller = new AbortController();
    agyConfigAbort = controller;
    sessionControllers.add(controller);
    state.agyConfig = {
      ...initialAgyConfigState(),
      loading: true,
    };
    renderMenuAgyConfig();
    try {
      const payload = await client.request(
        `/mobile/v1/sessions/agy/${encodeURIComponent(id)}/config`,
        { signal: controller.signal },
      );
      if (
        controller.signal.aborted ||
        seq !== agyConfigSeq ||
        gen !== sessionGeneration ||
        !agyConfigSessionActive() ||
        state.sessionKey !== key ||
        disposed
      ) {
        return;
      }
      state.agyConfig = {
        ...initialAgyConfigState(),
        loaded: true,
        data: payload && typeof payload === "object" ? payload : {},
      };
      renderMenuAgyConfig();
    } catch (error) {
      if (
        controller.signal.aborted ||
        seq !== agyConfigSeq ||
        gen !== sessionGeneration ||
        !agyConfigSessionActive() ||
        state.sessionKey !== key ||
        disposed
      ) {
        return;
      }
      state.agyConfig = {
        ...initialAgyConfigState(),
        error: error && error.status === 401 ? "" : mapApiError(error),
      };
      renderMenuAgyConfig();
    } finally {
      sessionControllers.delete(controller);
      if (agyConfigAbort === controller) {
        agyConfigAbort = null;
      }
    }
  }

  async function updateAgyConfigField(field, rawValue) {
    if (
      !agyConfigSessionActive() ||
      !["model", "thoughtLevel", "mode"].includes(field) ||
      state.agyConfig.updating ||
      state.agyConfig.loading ||
      !state.agyConfig.loaded ||
      agySessionRunning() ||
      disposed
    ) {
      renderMenuAgyConfig();
      return;
    }
    const value = String(rawValue || "").trim();
    if (!value) {
      renderMenuAgyConfig();
      return;
    }
    const previousData = state.agyConfig.data;
    abortAgyConfig();
    const seq = agyConfigSeq;
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const id = state.sessionId;
    const controller = new AbortController();
    agyConfigAbort = controller;
    sessionControllers.add(controller);
    state.agyConfig = {
      ...state.agyConfig,
      updating: true,
      updatingField: field,
      updateError: "",
      data: previousData && typeof previousData === "object"
        ? { ...previousData, [field]: value }
        : previousData,
    };
    renderMenuAgyConfig();
    try {
      const payload = await client.request(
        `/mobile/v1/sessions/agy/${encodeURIComponent(id)}/config`,
        {
          method: "PATCH",
          body: { [field]: value },
          signal: controller.signal,
        },
      );
      if (
        controller.signal.aborted ||
        seq !== agyConfigSeq ||
        gen !== sessionGeneration ||
        !agyConfigSessionActive() ||
        state.sessionKey !== key ||
        disposed
      ) {
        return;
      }
      state.agyConfig = {
        ...initialAgyConfigState(),
        loaded: true,
        data: payload && typeof payload === "object" ? payload : previousData,
      };
      renderMenuAgyConfig();
    } catch (error) {
      if (
        controller.signal.aborted ||
        seq !== agyConfigSeq ||
        gen !== sessionGeneration ||
        !agyConfigSessionActive() ||
        state.sessionKey !== key ||
        disposed
      ) {
        return;
      }
      const message =
        error && error.code === "conversation_busy"
          ? "任务运行中暂不可调整参数"
          : error && error.status === 401
            ? ""
            : mapApiError(error);
      state.agyConfig = {
        ...state.agyConfig,
        updating: false,
        updatingField: "",
        updateError: message,
        data: previousData,
      };
      renderMenuAgyConfig();
    } finally {
      sessionControllers.delete(controller);
      if (agyConfigAbort === controller) {
        agyConfigAbort = null;
      }
    }
  }

  function openMenuDialog() {
    updateMenuDialog();
    if (agyConfigSessionActive()) {
      abortAgyConfig();
      state.agyConfig = { ...initialAgyConfigState(), loading: true };
      renderMenuAgyConfig();
    } else {
      abortAgyConfig();
      state.agyConfig = initialAgyConfigState();
      renderMenuAgyConfig();
    }
    showDialog(refs.dialogs.menu.dialog);
    if (agyConfigSessionActive()) {
      void loadAgyConfig();
    }
  }

  function toggleTheme() {
    applyTheme(currentTheme() === "dark" ? "light" : "dark", true);
  }

  function showToast(message) {
    state.toast = message || "";
    if (refs.toast) {
      refs.toast.textContent = state.toast;
      refs.toast.hidden = !state.toast;
    }
  }

  function setupDialog(dialog, onClose) {
    const prototype = win && win.HTMLDialogElement ? win.HTMLDialogElement.prototype : null;
    if (!(prototype && "closedBy" in prototype)) {
      dialog.addEventListener("click", (event) => {
        if (event && event.target === dialog) {
          closeDialog(dialog);
        }
      });
    }
    dialog.addEventListener("cancel", (event) => {
      if (event && typeof event.preventDefault === "function") {
        event.preventDefault();
      }
      closeDialog(dialog);
    });
    dialog.addEventListener("close", () => {
      onClose();
    });
  }

  function showDialog(dialog) {
    if (!dialog) {
      return;
    }
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) {
        dialog.showModal();
      }
    } else {
      dialog.open = true;
    }
  }

  function closeDialog(dialog) {
    if (!dialog || !dialog.open) {
      return;
    }
    if (typeof dialog.close === "function") {
      dialog.close();
    } else {
      dialog.open = false;
    }
  }

  function closeAllDialogs() {
    for (const entry of Object.values(refs.dialogs || {})) {
      if (entry && entry.dialog) {
        closeDialog(entry.dialog);
      }
    }
  }

  function buildDialogs() {
    const interruptDialog = el(doc, "dialog", {
      class: "confirm-dialog",
      attrs: { id: "interrupt-dialog", closedby: "any" },
    });
    const interruptBody = el(doc, "div", { class: "dialog-body" });
    interruptBody.appendChild(el(doc, "h2", { class: "dialog-title", text: "停止当前任务？" }));
    interruptBody.appendChild(
      el(doc, "p", {
        class: "muted",
        text: "确认后会向 Codex 发送中断请求，仅停止当前活动 turn，不会删除会话历史。",
      }),
    );
    const interruptError = el(doc, "div", { class: "error-banner", props: { hidden: true } });
    interruptBody.appendChild(interruptError);
    const interruptActions = el(doc, "div", { class: "dialog-actions" });
    const interruptCancel = el(doc, "button", {
      class: "secondary-button",
      text: "取消",
      attrs: { type: "button" },
      on: { click: () => closeDialog(interruptDialog) },
    });
    const interruptConfirm = el(doc, "button", {
      class: "danger-button",
      text: "确认停止",
      attrs: { type: "button" },
      on: { click: () => confirmInterrupt() },
    });
    interruptActions.appendChild(interruptCancel);
    interruptActions.appendChild(interruptConfirm);
    interruptBody.appendChild(interruptActions);
    interruptDialog.appendChild(interruptBody);

    const menuDialog = el(doc, "dialog", {
      class: "sheet-dialog",
      attrs: { id: "menu-dialog", closedby: "any" },
    });
    const menuHead = el(doc, "div", { class: "sheet-head" });
    menuHead.appendChild(el(doc, "div", { class: "sheet-handle" }));
    const menuHeader = el(doc, "div", { class: "dialog-header" });
    menuHeader.appendChild(el(doc, "h2", { class: "dialog-title", text: "更多" }));
    const menuClose = el(doc, "button", {
      class: "ghost-button",
      text: "关闭",
      attrs: { type: "button" },
      on: { click: () => closeDialog(menuDialog) },
    });
    menuHeader.appendChild(menuClose);
    menuHead.appendChild(menuHeader);
    const menuScroll = el(doc, "div", { class: "sheet-scroll" });
    const menuContent = el(doc, "div", { class: "menu-content" });
    const menuDevice = el(doc, "div", { class: "menu-device", props: { hidden: true } });
    const menuAgyConfig = el(doc, "div", {
      class: "menu-agy-config",
      attrs: { "data-agy-config": "" },
      props: { hidden: true },
    });
    menuAgyConfig.appendChild(
      el(doc, "div", { class: "menu-agy-title", text: "AG CLI 会话参数" }),
    );
    const menuAgyHint = el(doc, "div", {
      class: "menu-agy-hint",
      text: "任务运行中暂不可调整参数",
      props: { hidden: true },
    });
    const menuAgyStatus = el(doc, "div", {
      class: "menu-agy-status",
      props: { hidden: true },
    });
    menuAgyConfig.appendChild(menuAgyHint);
    menuAgyConfig.appendChild(menuAgyStatus);
    const menuAgyFields = {};
    for (const [field, label] of [
      ["model", "模型"],
      ["thoughtLevel", "思考深度"],
      ["mode", "执行模式"],
    ]) {
      const fieldRow = el(doc, "label", { class: "menu-agy-field" });
      fieldRow.appendChild(el(doc, "span", { class: "menu-agy-label", text: label }));
      const select = el(doc, "select", {
        class: "menu-agy-select",
        attrs: {
          "data-agy-config-field": field,
          "aria-label": label,
        },
        props: { disabled: true },
        on: {
          change: (event) => {
            const value = String((event && event.target && event.target.value) || "");
            void updateAgyConfigField(field, value);
          },
        },
      });
      fieldRow.appendChild(select);
      menuAgyConfig.appendChild(fieldRow);
      menuAgyFields[field] = select;
    }
    const menuTheme = el(doc, "button", {
      class: "menu-item",
      attrs: { type: "button", "data-action": "toggle-theme" },
      on: { click: () => toggleTheme() },
    });
    const menuHost = el(doc, "button", {
      class: "menu-item",
      text: "切换主机",
      attrs: { type: "button", "data-action": "switch-host" },
      props: { hidden: true },
      on: {
        click: () => {
          try {
            if (client.isNative() && client.native && typeof client.native.openHostSwitcher === "function") {
              client.native.openHostSwitcher();
            }
          } catch {
            showToast("无法打开主机切换");
          }
          closeDialog(menuDialog);
        },
      },
    });
    const menuLogout = el(doc, "button", {
      class: "menu-item danger",
      text: "退出本机配对",
      attrs: { type: "button", "data-action": "logout" },
      props: { hidden: true },
      on: {
        click: () => {
          closeDialog(menuDialog);
          void handleLogout();
        },
      },
    });
    menuContent.appendChild(menuDevice);
    menuContent.appendChild(menuAgyConfig);
    menuContent.appendChild(menuTheme);
    menuContent.appendChild(menuHost);
    menuContent.appendChild(menuLogout);
    menuScroll.appendChild(menuContent);
    menuDialog.appendChild(menuHead);
    menuDialog.appendChild(menuScroll);

    const agDialog = el(doc, "dialog", {
      class: "sheet-dialog",
      attrs: { id: "ag-dialog", closedby: "any" },
    });
    const agHead = el(doc, "div", { class: "sheet-head" });
    agHead.appendChild(el(doc, "div", { class: "sheet-handle" }));
    const agHeader = el(doc, "div", { class: "dialog-header" });
    const agTitle = el(doc, "h2", { class: "dialog-title", text: "关联协作任务" });
    const agActions = el(doc, "div", { class: "header-actions" });
    const agRefresh = el(doc, "button", {
      class: "ghost-button",
      text: "刷新",
      attrs: { type: "button", "data-action": "refresh-ag-drawer" },
      on: { click: () => void refreshAgDrawer() },
    });
    const agClose = el(doc, "button", {
      class: "ghost-button",
      text: "关闭",
      attrs: { type: "button" },
      on: { click: () => closeDialog(agDialog) },
    });
    agActions.appendChild(agRefresh);
    agActions.appendChild(agClose);
    agHeader.appendChild(agTitle);
    agHeader.appendChild(agActions);
    agHead.appendChild(agHeader);
    const agScroll = el(doc, "div", { class: "sheet-scroll" });
    const agContent = el(doc, "div", { class: "ag-drawer-content" });
    agScroll.appendChild(agContent);
    agDialog.appendChild(agHead);
    agDialog.appendChild(agScroll);

    const agySessionDialog = el(doc, "dialog", {
      class: "sheet-dialog",
      attrs: { id: "agy-session-dialog", closedby: "any" },
    });
    const agySessionHead = el(doc, "div", { class: "sheet-head" });
    agySessionHead.appendChild(el(doc, "div", { class: "sheet-handle" }));
    const agySessionHeader = el(doc, "div", { class: "dialog-header" });
    agySessionHeader.appendChild(
      el(doc, "h2", { class: "dialog-title", text: "新建 AG CLI 会话" }),
    );
    const agySessionClose = el(doc, "button", {
      class: "ghost-button",
      text: "关闭",
      attrs: { type: "button" },
      on: { click: () => closeDialog(agySessionDialog) },
    });
    agySessionHeader.appendChild(agySessionClose);
    agySessionHead.appendChild(agySessionHeader);
    const agySessionScroll = el(doc, "div", { class: "sheet-scroll" });
    const agySessionContent = el(doc, "div", { class: "agy-session-content" });
    const agySessionLoading = el(doc, "p", {
      class: "empty-hint",
      text: "正在加载项目目录…",
      props: { hidden: true },
    });
    const agySessionError = el(doc, "div", {
      class: "error-banner",
      props: { hidden: true },
    });
    const agySessionList = el(doc, "div", { class: "agy-workspace-list" });
    const agySessionManual = el(doc, "div", { class: "agy-session-manual" });
    agySessionManual.appendChild(
      el(doc, "div", { class: "section-title", text: "手动输入项目路径" }),
    );
    const agySessionPathInput = el(doc, "input", {
      class: "agy-session-path-input",
      attrs: {
        type: "text",
        placeholder: "例如 /Users/me/projects/demo",
        "aria-label": "手动输入项目路径",
        autocomplete: "off",
      },
      props: { value: "" },
    });
    agySessionPathInput.addEventListener("input", (event) => {
      state.agyNewSession.path = String((event && event.target && event.target.value) || "");
      renderAgyNewSession();
    });
    const agySessionSubmit = el(doc, "button", {
      class: "primary-button agy-session-submit",
      text: "新建并进入",
      attrs: { type: "button", "data-action": "create-agy-session" },
      on: { click: () => void submitAgyNewSession(state.agyNewSession.path) },
    });
    agySessionManual.appendChild(agySessionPathInput);
    agySessionManual.appendChild(agySessionSubmit);
    const agySessionCreateError = el(doc, "div", {
      class: "error-banner",
      props: { hidden: true },
    });
    agySessionContent.appendChild(
      el(doc, "div", { class: "section-title", text: "选择项目目录" }),
    );
    agySessionContent.appendChild(agySessionLoading);
    agySessionContent.appendChild(agySessionError);
    agySessionContent.appendChild(agySessionList);
    agySessionContent.appendChild(agySessionManual);
    agySessionContent.appendChild(agySessionCreateError);
    agySessionScroll.appendChild(agySessionContent);
    agySessionDialog.appendChild(agySessionHead);
    agySessionDialog.appendChild(agySessionScroll);

    const runDialog = el(doc, "dialog", {
      class: "sheet-dialog",
      attrs: { id: "run-dialog", closedby: "any" },
    });
    const runHead = el(doc, "div", { class: "sheet-head" });
    runHead.appendChild(el(doc, "div", { class: "sheet-handle" }));
    const runHeader = el(doc, "div", { class: "dialog-header" });
    const runHeading = el(doc, "div", { class: "session-heading" });
    const runTitle = el(doc, "h2", { class: "dialog-title", text: "协作任务" });
    const runSubtitle = el(doc, "p", { class: "dialog-subtitle", text: "" });
    runHeading.appendChild(runTitle);
    runHeading.appendChild(runSubtitle);
    const runClose = el(doc, "button", {
      class: "ghost-button",
      text: "关闭",
      attrs: { type: "button" },
      on: { click: () => closeDialog(runDialog) },
    });
    runHeader.appendChild(runHeading);
    runHeader.appendChild(runClose);
    const runTabs = el(doc, "div", { class: "run-tabs", attrs: { role: "tablist" } });
    const tabButtons = {};
    for (const [key, label] of [
      ["activity", "动态"],
      ["briefing", "简报"],
      ["conclusion", "结论"],
      ["diff", "改动"],
    ]) {
      const button = el(doc, "button", {
        class: "run-tab",
        text: label,
        attrs: { type: "button", role: "tab", "data-tab": key },
        on: { click: () => selectRunDrawerTab(key) },
      });
      tabButtons[key] = button;
      runTabs.appendChild(button);
    }
    runHead.appendChild(runHeader);
    runHead.appendChild(runTabs);
    const runScroll = el(doc, "div", { class: "sheet-scroll" });
    const runContent = el(doc, "div", { class: "run-drawer-content" });
    runScroll.appendChild(runContent);
    runDialog.appendChild(runHead);
    runDialog.appendChild(runScroll);

    refs.dialogs = {
      interrupt: { dialog: interruptDialog, error: interruptError, confirmButton: interruptConfirm, cancelButton: interruptCancel },
      menu: {
        dialog: menuDialog,
        device: menuDevice,
        agySection: menuAgyConfig,
        agyFields: menuAgyFields,
        agyHint: menuAgyHint,
        agyStatus: menuAgyStatus,
        themeButton: menuTheme,
        hostButton: menuHost,
        logoutButton: menuLogout,
      },
      ag: { dialog: agDialog, content: agContent },
      agySession: {
        dialog: agySessionDialog,
        content: agySessionContent,
        loading: agySessionLoading,
        error: agySessionError,
        list: agySessionList,
        pathInput: agySessionPathInput,
        submitButton: agySessionSubmit,
        createError: agySessionCreateError,
      },
      run: {
        dialog: runDialog,
        title: runTitle,
        subtitle: runSubtitle,
        tabs: tabButtons,
        content: runContent,
      },
    };
    setupDialog(interruptDialog, handleInterruptDialogClosed);
    setupDialog(menuDialog, handleMenuDialogClosed);
    setupDialog(agySessionDialog, handleAgyNewSessionDialogClosed);
    setupDialog(agDialog, handleAgDialogClosed);
    setupDialog(runDialog, handleRunDrawerClosed);
    return [interruptDialog, menuDialog, agySessionDialog, agDialog, runDialog];
  }

  function createSidebarToggle() {
    const button = el(doc, "button", {
      class: "sidebar-toggle",
      attrs: {
        type: "button",
        "data-action": "open-sidebar",
        "aria-label": "打开侧边栏",
        "aria-controls": "app-sidebar",
        "aria-expanded": state.sidebarOpen ? "true" : "false",
      },
      on: { click: () => openSidebar() },
    });
    const iconWrap = el(doc, "span", { class: "sidebar-toggle-icon" });
    iconWrap.appendChild(svgIcon(doc, "sidebar", { size: 20 }));
    const dot = el(doc, "span", { class: "sidebar-pending-dot", props: { hidden: true } });
    iconWrap.appendChild(dot);
    button.appendChild(iconWrap);
    return { button, dot };
  }

  function buildSidebar() {
    refs.sidebarBackdrop = el(doc, "div", {
      class: "sidebar-backdrop",
      props: { hidden: true },
      on: {
        click: () => closeSidebar(),
        touchstart: (event) => {
          if (event && typeof event.preventDefault === "function") {
            event.preventDefault();
          }
          if (event && typeof event.stopPropagation === "function") {
            event.stopPropagation();
          }
          closeSidebar();
        },
      },
    });
    refs.sidebar = el(doc, "aside", {
      class: "sidebar",
      attrs: { id: "app-sidebar", "aria-label": "会话侧边栏" },
      props: { hidden: !state.paired },
    });

    const head = el(doc, "div", { class: "sidebar-head" });
    const brandRow = el(doc, "div", { class: "sidebar-brand-row" });
    const heading = el(doc, "div", { class: "app-heading" });
    heading.appendChild(el(doc, "h1", { class: "app-title", text: "WeClaw" }));
    refs.statusDot = el(doc, "span", {
      class: "status-dot",
      attrs: { "aria-label": "来源状态正常" },
    });
    heading.appendChild(refs.statusDot);
    const headActions = el(doc, "div", { class: "sidebar-head-actions" });
    refs.sidebarRefreshButton = el(doc, "button", {
      class: "sidebar-icon-button",
      attrs: { type: "button", "data-action": "refresh-sidebar", "aria-label": "刷新会话列表" },
      on: { click: () => void refreshSidebarInbox() },
    });
    refs.sidebarRefreshButton.appendChild(svgIcon(doc, "refresh", { size: 17 }));
    const closeButton = el(doc, "button", {
      class: "sidebar-icon-button sidebar-close",
      attrs: { type: "button", "data-action": "close-sidebar", "aria-label": "关闭侧边栏" },
      on: { click: () => closeSidebar() },
    });
    closeButton.appendChild(svgIcon(doc, "close", { size: 17 }));
    headActions.appendChild(refs.sidebarRefreshButton);
    headActions.appendChild(closeButton);
    brandRow.appendChild(heading);
    brandRow.appendChild(headActions);
    head.appendChild(brandRow);

    refs.sourcesBanner = el(doc, "div", { class: "sources-banner warning", props: { hidden: true } });
    refs.sidebarError = el(doc, "div", {
      class: "error-banner sidebar-error",
      props: { hidden: true },
    });
    const searchField = el(doc, "div", { class: "search-field" });
    searchField.appendChild(svgIcon(doc, "search", { size: 16, class: "search-icon" }));
    refs.sidebarSearchInput = el(doc, "input", {
      attrs: {
        type: "search",
        placeholder: "搜索会话或项目",
        "aria-label": "搜索会话或项目",
        autocomplete: "off",
      },
      props: { value: state.inboxQuery || "" },
    });
    refs.sidebarSearchInput.addEventListener("input", (event) => {
      state.inboxQuery = String((event && event.target && event.target.value) || "");
      updateSidebarUI();
    });
    refs.sidebarSearchClear = el(doc, "button", {
      class: "search-clear",
      text: "×",
      attrs: { type: "button", "aria-label": "清空搜索" },
      props: { hidden: !state.inboxQuery },
      on: {
        click: () => {
          state.inboxQuery = "";
          if (refs.sidebarSearchInput.value !== "") {
            refs.sidebarSearchInput.value = "";
          }
          updateSidebarUI();
        },
      },
    });
    searchField.appendChild(refs.sidebarSearchInput);
    searchField.appendChild(refs.sidebarSearchClear);

    const segmented = el(doc, "div", {
      class: "filter-segmented",
      attrs: { role: "group", "aria-label": "按来源筛选" },
    });
    refs.sidebarFilterButtons = {};
    refs.sidebarFilterBadges = {};
    for (const [key, label] of [
      ["agy", "AG CLI"],
      ["antigravity", "AG 桌面"],
      ["codex", "Codex"],
    ]) {
      const badge = el(doc, "span", {
        class: "filter-pending-badge",
        attrs: { "aria-label": `${label} 待处理数量` },
        props: { hidden: true },
      });
      const button = el(doc, "button", {
        class: "filter-pill",
        attrs: { type: "button", "data-kind-filter": key },
        on: {
          click: () => {
            state.inboxFilter = key;
            state.inboxFilterInitialized = true;
            state.inboxFilterPinned = true;
            try {
              if (storage && typeof storage.setItem === "function") {
                storage.setItem(INBOX_FILTER_STORAGE_KEY, key);
              }
            } catch {
              // 私密模式或存储禁用时仅保留本次会话内选择。
            }
            updateSidebarUI();
          },
        },
      }, [label, badge]);
      refs.sidebarFilterButtons[key] = button;
      refs.sidebarFilterBadges[key] = badge;
      segmented.appendChild(button);
    }
    head.appendChild(refs.sourcesBanner);
    head.appendChild(refs.sidebarError);
    head.appendChild(searchField);
    head.appendChild(segmented);
    refs.sidebar.appendChild(head);

    const scroll = el(doc, "div", { class: "sidebar-scroll" });
    refs.sidebarNewAgyButton = el(doc, "button", {
      class: "sidebar-new-agy",
      text: "+ 新建会话",
      attrs: {
        type: "button",
        "data-action": "new-agy-session",
        "aria-label": "新建 AG CLI 会话",
      },
      props: { hidden: true },
      on: {
        click: () => {
          closeSidebar();
          openAgyNewSessionDialog();
        },
      },
    });
    scroll.appendChild(refs.sidebarNewAgyButton);
    refs.sidebarGroups = el(doc, "div", { class: "inbox-groups" });
    scroll.appendChild(refs.sidebarGroups);
    refs.sidebar.appendChild(scroll);

    const foot = el(doc, "div", { class: "sidebar-foot" });
    refs.sidebarRunsButton = el(doc, "button", {
      class: "sidebar-runs-button",
      attrs: { type: "button", "data-tab": "runs" },
      props: { hidden: !state.features.aiRuns },
      on: {
        click: () => {
          closeSidebar();
          if (state.screen !== "runs") {
            enterRuns();
          }
        },
      },
    });
    refs.sidebarRunsButton.appendChild(svgIcon(doc, "runs", { size: 17 }));
    refs.sidebarRunsButton.appendChild(el(doc, "span", { class: "sidebar-runs-label", text: "协作大盘" }));
    refs.sidebarRunsDot = el(doc, "span", {
      class: "sidebar-runs-dot",
      props: { hidden: true },
    });
    refs.sidebarRunsButton.appendChild(refs.sidebarRunsDot);
    foot.appendChild(refs.sidebarRunsButton);

    const footRow = el(doc, "div", { class: "sidebar-foot-row" });
    refs.sidebarDevice = el(doc, "span", { class: "sidebar-device", text: "本机遥控台" });
    const footActions = el(doc, "div", { class: "sidebar-foot-actions" });
    refs.sidebarThemeButton = el(doc, "button", {
      class: "sidebar-icon-button",
      attrs: { type: "button", "data-action": "toggle-theme", "aria-label": "切换主题" },
      on: { click: () => toggleTheme() },
    });
    refs.sidebarThemeButton.appendChild(svgIcon(doc, "spark", { size: 17 }));
    const moreButton = el(doc, "button", {
      class: "sidebar-icon-button",
      attrs: { type: "button", "data-action": "open-menu", "aria-label": "更多操作" },
      on: {
        click: () => {
          closeSidebar();
          openMenuDialog();
        },
      },
    });
    moreButton.appendChild(svgIcon(doc, "dots", { size: 18 }));
    footActions.appendChild(refs.sidebarThemeButton);
    footActions.appendChild(moreButton);
    footRow.appendChild(refs.sidebarDevice);
    footRow.appendChild(footActions);
    foot.appendChild(footRow);
    refs.sidebar.appendChild(foot);
  }

  function buildShell() {
    replaceChildren(doc, root, []);
    attachSidebarSwipeListeners();
    root.className = "app-root";
    refs.header = el(doc, "header", { class: "app-header" });
    refs.headerToggle = createSidebarToggle();
    refs.header.appendChild(refs.headerToggle.button);
    const heading = el(doc, "div", { class: "app-heading" });
    refs.title = el(doc, "h1", { class: "app-title", text: "WeClaw 遥控台" });
    refs.subtitle = null;
    heading.appendChild(refs.title);
    refs.moreButton = el(doc, "button", {
      class: "more-button",
      attrs: { type: "button", "data-action": "open-menu", "aria-label": "更多操作" },
      on: { click: () => openMenuDialog() },
    }, [svgIcon(doc, "dots", { size: 20 })]);
    refs.themeButton = null;
    refs.hostButton = null;
    refs.logoutButton = null;
    const actions = el(doc, "div", { class: "header-actions" });
    actions.appendChild(refs.moreButton);
    refs.header.appendChild(heading);
    refs.header.appendChild(actions);
    refs.toast = el(doc, "div", {
      class: "toast",
      attrs: { role: "status", "aria-live": "polite" },
      props: { hidden: true },
    });
    refs.main = el(doc, "main", { class: "app-main" });
    buildSidebar();
    const stage = el(doc, "div", { class: "app-stage" });
    stage.appendChild(refs.header);
    stage.appendChild(refs.toast);
    stage.appendChild(refs.main);
    const shell = el(doc, "div", { class: "app-shell" });
    shell.appendChild(refs.sidebarBackdrop);
    shell.appendChild(refs.sidebar);
    shell.appendChild(stage);
    const dialogs = buildDialogs();
    replaceChildren(doc, root, [shell, ...dialogs]);
    applyTheme(currentTheme(), false);
    updateSidebarUI();
  }

  function updateHeader() {
    if (!refs.title) {
      return;
    }
    let title = "WeClaw 遥控台";
    if (state.screen === "unpaired") {
      title = "配对手机端";
    } else if (state.screen === "inbox") {
      title = "收件箱";
    } else if (state.screen === "runs") {
      title = "协作大盘";
    } else if (state.screen === "session") {
      title = (state.session && state.session.title) || "会话接管";
    }
    refs.title.textContent = title;
    if (refs.header) {
      refs.header.hidden = state.screen === "session";
    }
    updateThemeButton();
  }

  function updateSidebarToggles() {
    const pending = pendingCount(state.inbox);
    const update = (entry) => {
      if (!entry) {
        return;
      }
      entry.button.setAttribute("aria-expanded", state.sidebarOpen ? "true" : "false");
      entry.dot.hidden = pending === 0;
    };
    update(refs.headerToggle);
    update(screenRefs && screenRefs.screen === "session" ? screenRefs.sidebarToggle : null);
    if (refs.headerToggle) {
      refs.headerToggle.button.hidden = !state.paired;
    }
  }

  function isDesktopSidebar() {
    if (sidebarMediaQuery) {
      return Boolean(sidebarMediaQuery.matches);
    }
    try {
      if (win && typeof win.matchMedia === "function") {
        const query = win.matchMedia("(min-width: 900px)");
        return Boolean(query && query.matches);
      }
    } catch {
      // 旧环境缺少 matchMedia 时按窄屏处理。
    }
    return false;
  }

  function attachSidebarMediaListener() {
    if (!win || typeof win.matchMedia !== "function") {
      return;
    }
    try {
      const query = win.matchMedia("(min-width: 900px)");
      sidebarMediaQuery = query;
      const listener = () => {
        if (disposed) {
          return;
        }
        updateSidebarUI();
      };
      if (query && typeof query.addEventListener === "function") {
        query.addEventListener("change", listener);
        sidebarMediaListener = listener;
      } else if (query && typeof query.addListener === "function") {
        query.addListener(listener);
        sidebarMediaListener = listener;
      }
    } catch {
      sidebarMediaQuery = null;
      sidebarMediaListener = null;
    }
  }

  function detachSidebarMediaListener() {
    const query = sidebarMediaQuery;
    const listener = sidebarMediaListener;
    sidebarMediaQuery = null;
    sidebarMediaListener = null;
    if (!query || !listener) {
      return;
    }
    try {
      if (typeof query.removeEventListener === "function") {
        query.removeEventListener("change", listener);
      } else if (typeof query.removeListener === "function") {
        query.removeListener(listener);
      }
    } catch {
      // 忽略旧环境监听清理异常。
    }
  }

  function updateVisualViewportVars() {
    updateViewportBaseline();
    const style = root && root.style;
    if (!style || typeof style.setProperty !== "function") {
      return;
    }
    const viewport = win && win.visualViewport;
    if (!viewport) {
      if (typeof style.removeProperty === "function") {
        style.removeProperty("--vvh");
        style.removeProperty("--vv-top");
      }
      return;
    }
    const height = Number(viewport.height);
    const offsetTop = Number(viewport.offsetTop || 0);
    if (Number.isFinite(height) && height > 0) {
      style.setProperty("--vvh", `${Math.round(height)}px`);
    }
    if (Number.isFinite(offsetTop)) {
      style.setProperty("--vv-top", `${Math.round(offsetTop)}px`);
    }
  }

  function attachVisualViewportListener() {
    const viewport = win && win.visualViewport;
    if (!viewport || typeof viewport.addEventListener !== "function") {
      updateVisualViewportVars();
      return;
    }
    visualViewportTarget = viewport;
    visualViewportResizeHandler = () => {
      if (!disposed) {
        updateVisualViewportVars();
      }
    };
    visualViewportScrollHandler = () => {
      if (!disposed) {
        updateVisualViewportVars();
      }
    };
    viewport.addEventListener("resize", visualViewportResizeHandler);
    viewport.addEventListener("scroll", visualViewportScrollHandler);
    updateVisualViewportVars();
  }

  function detachVisualViewportListener() {
    if (
      visualViewportTarget &&
      typeof visualViewportTarget.removeEventListener === "function"
    ) {
      if (visualViewportResizeHandler) {
        visualViewportTarget.removeEventListener("resize", visualViewportResizeHandler);
      }
      if (visualViewportScrollHandler) {
        visualViewportTarget.removeEventListener("scroll", visualViewportScrollHandler);
      }
    }
    visualViewportTarget = null;
    visualViewportResizeHandler = null;
    visualViewportScrollHandler = null;
  }

  function updateSidebarUI() {
    if (!refs.sidebar) {
      return;
    }
    root.className = `app-root${state.paired ? " has-sidebar" : ""}`;
    refs.sidebar.hidden = !state.paired;
    refs.sidebar.className = `sidebar${state.sidebarOpen ? " open" : ""}`;
    if (refs.sidebarBackdrop) {
      refs.sidebarBackdrop.hidden = !state.paired || !state.sidebarOpen;
      refs.sidebarBackdrop.className = `sidebar-backdrop${state.sidebarOpen ? " open" : ""}`;
    }
    const sidebarInteractive = state.paired && (isDesktopSidebar() || state.sidebarOpen);
    if (sidebarInteractive) {
      refs.sidebar.inert = false;
      refs.sidebar.removeAttribute("inert");
      refs.sidebar.removeAttribute("aria-hidden");
    } else {
      refs.sidebar.inert = true;
      refs.sidebar.setAttribute("inert", "");
      refs.sidebar.setAttribute("aria-hidden", "true");
    }
    updateSidebarToggles();

    const hasWarnings =
      sourceWarnings(state.inbox).length > 0 ||
      (state.screen === "runs" && Boolean(state.runs.error));
    if (refs.statusDot) {
      refs.statusDot.className = `status-dot${hasWarnings ? " warn" : ""}`;
      refs.statusDot.setAttribute("aria-label", hasWarnings ? "来源状态异常" : "来源状态正常");
    }
    const warnings = sourceWarnings(state.inbox);
    if (warnings.length > 0) {
      refs.sourcesBanner.className = "sources-banner warning";
      refs.sourcesBanner.textContent = warnings.map((warning) => warning.text).join(" · ");
      refs.sourcesBanner.hidden = false;
    } else {
      refs.sourcesBanner.className = "sources-banner warning";
      refs.sourcesBanner.textContent = "";
      refs.sourcesBanner.hidden = true;
    }
    refs.sidebarError.textContent = state.inboxError || "";
    refs.sidebarError.hidden = !state.inboxError;
    if (refs.sidebarRefreshButton) {
      refs.sidebarRefreshButton.disabled = state.sidebarRefreshing;
    }
    const activeFilter = normalizeInboxFilter(state.inboxFilter) || "antigravity";
    if (state.inboxFilter !== activeFilter) {
      state.inboxFilter = activeFilter;
    }
    for (const [key, button] of Object.entries(refs.sidebarFilterButtons)) {
      button.className = `filter-pill${key === activeFilter ? " active" : ""}`;
      button.setAttribute("aria-pressed", key === activeFilter ? "true" : "false");
    }
    const pendingByKind = pendingCountByKind(state.inbox);
    for (const [key, badge] of Object.entries(refs.sidebarFilterBadges || {})) {
      const count = pendingByKind[key] || 0;
      badge.textContent = count > 0 ? String(count) : "";
      badge.hidden = count === 0;
    }
    if (refs.sidebarNewAgyButton) {
      refs.sidebarNewAgyButton.hidden = activeFilter !== "agy";
      refs.sidebarNewAgyButton.disabled = !state.paired;
    }
    if (refs.sidebarSearchInput.value !== state.inboxQuery) {
      refs.sidebarSearchInput.value = state.inboxQuery || "";
    }
    refs.sidebarSearchClear.hidden = !String(state.inboxQuery || "").trim();
    const hasQuery = String(state.inboxQuery || "").trim() !== "";
    const activeSessionKey = state.screen === "session" ? state.sessionKey : "";
    const projects = groupInboxByProject(state.inbox.items, {
      kind: activeFilter,
      query: state.inboxQuery,
      activeSessionKey,
    });
    const nodes = [];
    for (const [index, project] of projects.entries()) {
      const mapKey = `${activeFilter}:${project.key}`;
      const hasManual = Object.prototype.hasOwnProperty.call(
        state.sidebarProjectExpanded,
        mapKey,
      );
      const expanded = hasQuery
        ? true
        : hasManual
          ? Boolean(state.sidebarProjectExpanded[mapKey])
          : project.containsActive || project.pendingCount > 0 || index < 2;
      const group = el(doc, "div", {
        class: `project-group${expanded ? "" : " collapsed"}`,
        attrs: { "data-project-key": project.key, "data-project-kind": activeFilter },
      });
      const badges = el(doc, "span", { class: "project-badges" });
      if (expanded) {
        if (project.pendingCount > 0) {
          badges.appendChild(
            el(doc, "span", {
              class: "project-pending-badge",
              text: `待处理 ${project.pendingCount}`,
            }),
          );
        }
        if (project.runningCount > 0) {
          badges.appendChild(
            el(doc, "span", {
              class: "pulse-dot",
              attrs: { "aria-label": "运行中" },
            }),
          );
        }
        badges.appendChild(
          el(doc, "span", {
            class: "project-count",
            text: String(project.items.length),
            attrs: { "aria-label": `${project.items.length} 个会话` },
          }),
        );
      } else {
        const statusClass = (() => {
          if (project.items.some((item) => {
            const attention = String(item.attention || "").toLowerCase();
            return attention && attention !== "none";
          })) {
            return "pending";
          }
          if (project.items.some((item) =>
            ["failed", "unavailable"].includes(String(item.state || "").toLowerCase()),
          )) {
            return "failed";
          }
          if (project.items.some((item) =>
            ["running", "cancelling"].includes(String(item.state || "").toLowerCase()),
          )) {
            return "running";
          }
          return "";
        })();
        if (statusClass) {
          const statusLabel =
            statusClass === "pending" ? "有待处理项" : statusClass === "failed" ? "有失败项" : "运行中";
          badges.appendChild(
            el(doc, "span", {
              class: `project-status-dot ${statusClass}`,
              attrs: { "aria-label": statusLabel },
            }),
          );
        }
        badges.appendChild(
          el(doc, "span", {
            class: "project-count project-collapsed-count",
            text: String(project.items.length),
            attrs: { "aria-label": `${project.items.length} 个会话已折叠` },
          }),
        );
      }
      const header = el(
        doc,
        "button",
        {
          class: "project-header",
          attrs: {
            type: "button",
            "data-action": "toggle-project",
            "data-project-key": project.key,
            "aria-expanded": expanded ? "true" : "false",
          },
          on: {
            click: () => {
              state.sidebarProjectExpanded[mapKey] = !expanded;
              updateSidebarUI();
            },
          },
        },
        [
          svgIcon(doc, "chevron-down", { size: 14, class: "project-chevron" }),
          svgIcon(doc, "folder", { size: 15, class: "project-folder-icon" }),
          el(doc, "span", { class: "project-title", text: project.label }),
          badges,
        ],
      );
      group.appendChild(header);
      if (expanded) {
        const activeIndex = project.items.findIndex(
          (item) =>
            activeSessionKey &&
            `${String(item.kind || "").toLowerCase()}/${item.id}` === activeSessionKey,
        );
        const showAll =
          hasQuery ||
          Boolean(state.sidebarProjectShowAll[mapKey]) ||
          activeIndex >= 5 ||
          project.items.length <= 5;
        const visibleItems = showAll ? project.items : project.items.slice(0, 5);
        const list = el(doc, "div", { class: "project-items" });
        for (const item of visibleItems) {
          list.appendChild(inboxItemButton(item));
        }
        group.appendChild(list);
        if (!showAll) {
          const hiddenCount = project.items.length - visibleItems.length;
          list.appendChild(
            el(doc, "button", {
              class: "load-more-button",
              text: `展开其余 ${hiddenCount} 条`,
              attrs: {
                type: "button",
                "data-action": "expand-project",
                "data-project-key": project.key,
              },
              on: {
                click: () => {
                  state.sidebarProjectShowAll[mapKey] = true;
                  updateSidebarUI();
                },
              },
            }),
          );
        }
      }
      nodes.push(group);
    }
    if (nodes.length === 0) {
      let emptyText = "正在加载会话…";
      if (hasQuery) {
        emptyText = "没有匹配的会话";
      } else if (state.inboxLoaded) {
        emptyText = activeFilter === "codex" ? "暂无 Codex 会话" : "暂无 Antigravity 会话";
      }
      nodes.push(el(doc, "p", { class: "empty-hint sidebar-empty", text: emptyText }));
    }
    replaceChildren(doc, refs.sidebarGroups, nodes);

    refs.sidebarRunsButton.hidden = !state.features.aiRuns;
    refs.sidebarRunsButton.className = `sidebar-runs-button${state.screen === "runs" ? " active" : ""}`;
    refs.sidebarRunsDot.hidden = !(state.features.aiRuns && state.runs.activeCount > 0);
    refs.sidebarDevice.textContent = state.device && state.device.name
      ? String(state.device.name)
      : "本机遥控台";
    updateThemeButton();
  }

  function desiredScreenKey() {
    return state.screen === "session" ? state.sessionKey : state.screen;
  }

  function renderCurrentScreen({ force = false } = {}) {
    if (disposed) {
      return;
    }
    updateHeader();
    updateSidebarUI();
    showToast(state.toast);
    const key = desiredScreenKey();
    const needsRebuild =
      force || !screenRefs || screenRefs.screen !== state.screen || screenRefs.key !== key;
    if (needsRebuild) {
      screenRefs = null;
      replaceChildren(doc, refs.main, []);
      if (state.screen === "unpaired") {
        buildUnpairedScreen();
      } else if (state.screen === "inbox") {
        buildInboxScreen();
      } else if (state.screen === "runs") {
        buildRunsScreen();
      } else if (state.screen === "session") {
        buildSessionScreen();
      }
    }
    updateCurrentScreen();
  }

  function updateCurrentScreen() {
    if (state.screen === "unpaired") {
      updateUnpairedUI();
    } else if (state.screen === "inbox") {
      updateInboxStageUI();
    } else if (state.screen === "runs") {
      updateRunsUI();
    } else if (state.screen === "session") {
      updateSessionUI();
      updateInteractionsUI();
    }
  }

  function buildUnpairedScreen() {
    const section = el(doc, "section", { class: "screen-panel unpaired" });
    const card = el(doc, "div", { class: "card unpaired-card" });
    card.appendChild(el(doc, "h1", { text: "连接 WeClaw 手机遥控台" }));
    card.appendChild(
      el(doc, "p", {
        class: "muted",
        text: "请在本机运行 weclaw mobile pair，扫描终端二维码，或输入 8 位配对短码。",
      }),
    );
    const hint = el(doc, "div", { class: "hint-bar", props: { hidden: true } });
    const form = el(doc, "form", { class: "pair-form" });
    const codeField = el(doc, "label", { class: "field", text: "8 位配对短码" });
    const codeInput = el(doc, "input", {
      props: {
        type: "text",
        inputMode: "numeric",
        maxLength: 8,
        autoComplete: "one-time-code",
        placeholder: "00000000",
        value: state.pairCode || "",
      },
      attrs: { id: "pair-code", inputmode: "numeric", maxlength: "8", autocomplete: "one-time-code" },
    });
    codeInput.addEventListener("input", (event) => {
      const value = String((event && event.target && event.target.value) || "").replace(/\D/g, "").slice(0, 8);
      if (event && event.target) {
        event.target.value = value;
      }
      state.pairCode = value;
    });
    codeField.appendChild(codeInput);
    const nameField = el(doc, "label", { class: "field", text: "设备名称（可选）" });
    const nameInput = el(doc, "input", {
      props: {
        type: "text",
        maxLength: 80,
        placeholder: "例如：我的 iPhone",
        value: state.deviceName || "",
      },
    });
    nameInput.addEventListener("input", (event) => {
      state.deviceName = String((event && event.target && event.target.value) || "");
    });
    nameField.appendChild(nameInput);
    const error = el(doc, "div", { class: "error-banner", props: { hidden: true } });
    const actions = el(doc, "div", { class: "pair-actions" });
    const submit = el(doc, "button", {
      class: "primary-button",
      text: "开始配对",
      attrs: { type: "submit" },
    });
    actions.appendChild(submit);
    let scanButton = null;
    if (client.isNative() && client.native && typeof client.native.scanPairQR === "function") {
      scanButton = el(doc, "button", {
        class: "secondary-button",
        text: "鸿蒙原生扫码",
        attrs: { type: "button" },
        on: { click: () => void handleNativeScan() },
      });
      actions.appendChild(scanButton);
    }
    form.appendChild(codeField);
    form.appendChild(nameField);
    form.appendChild(error);
    form.appendChild(actions);
    form.addEventListener("submit", (event) => {
      if (event && typeof event.preventDefault === "function") {
        event.preventDefault();
      }
      void submitPairFromForm();
    });
    card.appendChild(hint);
    card.appendChild(form);
    section.appendChild(card);
    refs.main.appendChild(section);
    screenRefs = {
      screen: "unpaired",
      key: "unpaired",
      hint,
      error,
      submit,
      scanButton,
      codeInput,
      nameInput,
    };
  }

  function updateUnpairedUI() {
    if (!screenRefs || screenRefs.screen !== "unpaired") {
      return;
    }
    screenRefs.hint.textContent = state.pairHint || "";
    screenRefs.hint.hidden = !state.pairHint;
    screenRefs.error.textContent = state.pairError || "";
    screenRefs.error.hidden = !state.pairError;
    screenRefs.submit.disabled = state.pairBusy;
    screenRefs.submit.textContent = state.pairBusy ? "配对中…" : "开始配对";
    if (screenRefs.scanButton) {
      screenRefs.scanButton.disabled = state.pairBusy;
    }
  }

  async function submitPairFromForm() {
    const code = String((screenRefs && screenRefs.codeInput && screenRefs.codeInput.value) || state.pairCode || "").trim();
    const deviceName = String(
      (screenRefs && screenRefs.nameInput && screenRefs.nameInput.value) || state.deviceName || "",
    ).trim();
    state.deviceName = deviceName;
    state.pairCode = code;
    if (!validatePairCode(code)) {
      state.pairError = "请输入 8 位数字配对短码";
      updateUnpairedUI();
      return;
    }
    await submitPair({ code }, { fromFragment: false });
  }

  async function handleNativeScan() {
    if (!client.native || typeof client.native.scanPairQR !== "function" || state.pairBusy) {
      return;
    }
    try {
      const result = await client.native.scanPairQR();
      const credentials = parseScannedPair(result);
      if (!credentials) {
        state.pairError = "二维码内容无效，请重新生成配对码";
        updateUnpairedUI();
        return;
      }
      await submitPair(credentials, { fromFragment: false });
    } catch {
      state.pairError = "扫码未完成或已取消";
      updateUnpairedUI();
    }
  }

  async function submitPair(credentials, { fromFragment = false } = {}) {
    if (state.pairBusy) {
      return;
    }
    state.pairBusy = true;
    state.pairError = "";
    if (fromFragment) {
      state.pairHint = "已读取扫码配对凭据，正在完成配对…";
    }
    if (state.screen === "unpaired") {
      updateUnpairedUI();
    }
    try {
      const payload = await client.pair({
        secret: credentials.secret || "",
        pairId: credentials.pairId || "",
        code: credentials.code || "",
        deviceName: state.deviceName || "",
      });
      state.pairBusy = false;
      state.pairCode = "";
      state.pairHint = "";
      state.pairError = "";
      applyPairedPayload(payload);
      enterInbox({ autoOpen: true });
    } catch (error) {
      state.pairBusy = false;
      state.pairError = mapPairError(error);
      if (fromFragment) {
        state.pairHint = "扫码配对未完成，请重新生成配对码或手动输入短码";
      }
      if (state.screen === "unpaired") {
        updateUnpairedUI();
      } else {
        renderCurrentScreen({ force: true });
      }
    }
  }

  function applyPairedPayload(payload) {
    const data = payload && typeof payload === "object" ? payload : {};
    state.paired = true;
    state.device = data.device || null;
    state.capabilities = normalizeCapabilities(data.capabilities);
    state.features = normalizeFeatures(data.features);
    state.pairError = "";
    state.pairHint = "";
    state.toast = "";
    client.resetAuthNotice();
  }

  function normalizeInbox(payload) {
    if (!payload || typeof payload !== "object") {
      return { sources: {}, items: [] };
    }
    return {
      sources: payload.sources && typeof payload.sources === "object" ? payload.sources : {},
      items: Array.isArray(payload.items) ? payload.items : [],
    };
  }

  function buildInboxScreen() {
    const section = el(doc, "section", {
      class: "screen-panel inbox-stage inbox-screen",
    });
    const card = el(doc, "div", { class: "inbox-stage-card" });
    const statusText = el(doc, "p", { class: "inbox-stage-text", text: "正在加载会话…" });
    const hint = el(doc, "p", { class: "muted inbox-stage-hint", props: { hidden: true } });
    const runsButton = el(doc, "button", {
      class: "primary-button inbox-stage-runs",
      text: "查看协作大盘",
      attrs: { type: "button", "data-action": "inbox-runs" },
      props: { hidden: true },
      on: { click: () => enterRuns() },
    });
    card.appendChild(statusText);
    card.appendChild(hint);
    card.appendChild(runsButton);
    section.appendChild(card);
    refs.main.appendChild(section);
    screenRefs = {
      screen: "inbox",
      key: "inbox",
      statusText,
      hint,
      runsButton,
    };
  }

  function inboxBadgeClass(item) {
    const attention = String((item && item.attention) || "").toLowerCase();
    const sessionState = String((item && item.state) || "").toLowerCase();
    if (attention === "await_desktop") {
      return "await_desktop";
    }
    if (attention && attention !== "none") {
      return "pending";
    }
    if (sessionState === "running" || sessionState === "cancelling") {
      return "running";
    }
    if (sessionState === "failed" || sessionState === "unavailable") {
      return sessionState;
    }
    return "idle";
  }

  function inboxKindLabel(kind) {
    const normalized = String(kind || "").toLowerCase();
    if (normalized === "agy") {
      return "AG CLI";
    }
    if (normalized === "codex") {
      return "Codex";
    }
    if (normalized === "antigravity") {
      return "AG 桌面";
    }
    return normalized || "会话";
  }

  function inboxItemButton(item) {
    const active = state.screen === "session" && state.sessionKey === `${item.kind}/${item.id}`;
    const attention = String(item.attention || "").toLowerCase();
    const sessionState = String(item.state || "").toLowerCase();
    const pendingLike = Boolean(attention && attention !== "none");
    const runningLike = sessionState === "running" || sessionState === "cancelling";
    const button = el(doc, "button", {
      class: `inbox-item${active ? " active" : ""}${pendingLike ? " pending" : runningLike ? " running" : " idle"}`,
      attrs: {
        type: "button",
        "data-kind": item.kind || "",
        "data-id": item.id || "",
        ...(active ? { "aria-current": "page" } : {}),
      },
      on: {
        click: () => {
          if (state.screen === "session" && state.sessionKey === `${item.kind}/${item.id}`) {
            closeSidebar();
            return;
          }
          closeSidebar();
          openSession(item.kind, item.id);
        },
      },
    });
    const badgeClass = inboxBadgeClass(item);
    const relative = formatRelativeTime(item.updatedAt);

    const anchor = el(doc, "span", {
      class: `inbox-anchor ${pendingLike ? "pending" : runningLike ? "running" : "idle"}`,
    });
    if (pendingLike) {
      anchor.appendChild(svgIcon(doc, "shield", { size: 15, class: "anchor-icon" }));
    } else if (runningLike) {
      anchor.appendChild(el(doc, "span", { class: "pulse-dot" }));
    } else {
      anchor.appendChild(el(doc, "span", { class: "idle-dot" }));
    }
    button.appendChild(anchor);

    const body = el(doc, "div", { class: "inbox-item-body" });
    body.appendChild(el(doc, "span", { class: "item-title", text: item.title || item.id || "未命名会话" }));
    button.appendChild(body);

    const side = el(doc, "div", { class: "inbox-item-side" });
    if (pendingLike) {
      const cls = badgeClass === "await_desktop" ? "await_desktop" : "pending";
      side.appendChild(
        el(doc, "span", {
          class: `badge ${cls}`,
          text: sessionStateLabel(item.state, item.attention, item.attention === "await_desktop"),
        }),
      );
    } else if (relative) {
      side.appendChild(el(doc, "span", { class: "item-time", text: relative }));
    }
    button.appendChild(side);
    return button;
  }

  function updateInboxStageUI() {
    if (!screenRefs || screenRefs.screen !== "inbox") {
      return;
    }
    const items = Array.isArray(state.inbox && state.inbox.items) ? state.inbox.items : [];
    if (!state.inboxLoaded) {
      screenRefs.statusText.textContent = "正在加载会话…";
      screenRefs.hint.hidden = true;
      screenRefs.runsButton.hidden = true;
      return;
    }
    if (items.length === 0) {
      screenRefs.statusText.textContent = "暂无活跃会话";
      screenRefs.hint.textContent = "新会话出现时会自动通知";
      screenRefs.hint.hidden = false;
      screenRefs.runsButton.hidden = !state.features.aiRuns;
      return;
    }
    screenRefs.statusText.textContent = "在侧边栏选择会话";
    screenRefs.hint.textContent = "点击左上角按钮打开会话列表";
    screenRefs.hint.hidden = false;
    screenRefs.runsButton.hidden = true;
  }

  function abortSidebarInbox() {
    sidebarInboxSeq += 1;
    if (sidebarInboxAbort) {
      try {
        sidebarInboxAbort.abort();
      } catch {
        // 忽略已结束的列表刷新。
      }
      sidebarInboxAbort = null;
    }
    state.sidebarRefreshing = false;
  }

  async function refreshSidebarInbox() {
    if (disposed || !state.paired) {
      return;
    }
    abortSidebarInbox();
    const seq = sidebarInboxSeq;
    const controller = new AbortController();
    sidebarInboxAbort = controller;
    state.sidebarRefreshing = true;
    updateSidebarUI();
    try {
      const payload = await client.request("/mobile/v1/inbox", { signal: controller.signal });
      if (controller.signal.aborted || seq !== sidebarInboxSeq || disposed || !state.paired) {
        return;
      }
      state.inbox = normalizeInbox(payload);
      reconcileInitialInboxFilter(state.inbox);
      state.inboxLoaded = true;
      state.inboxError = "";
      state.sidebarRefreshing = false;
      updateSidebarUI();
      updateInboxStageUI();
    } catch (error) {
      if (controller.signal.aborted || seq !== sidebarInboxSeq || disposed || !state.paired) {
        return;
      }
      state.sidebarRefreshing = false;
      if (!(error && error.status === 401)) {
        state.inboxError = mapApiError(error);
        updateSidebarUI();
      }
    } finally {
      if (sidebarInboxAbort === controller) {
        sidebarInboxAbort = null;
      }
    }
  }

  function reconcileInitialInboxFilter(inbox) {
    if (state.inboxFilterPinned || state.inboxFilterInitialized) {
      state.inboxFilterInitialized = true;
      return;
    }
    const items = Array.isArray(inbox && inbox.items) ? inbox.items : [];
    const agyItems = items.some(
      (item) => item && String(item.kind || "").toLowerCase() === "agy",
    );
    const agySource =
      inbox && inbox.sources && typeof inbox.sources === "object"
        ? inbox.sources.agy
        : null;
    const agyAvailable = Boolean(
      agySource &&
        agySource.available !== false &&
        String(agySource.status || "").toLowerCase() !== "unavailable",
    );
    if (agyItems || agyAvailable) {
      state.inboxFilter = "agy";
      state.inboxFilterInitialized = true;
      return;
    }
    const fallback = ["antigravity", "codex"].find((kind) =>
      items.some((item) => item && String(item.kind || "").toLowerCase() === kind),
    );
    state.inboxFilter = fallback || "antigravity";
    state.inboxFilterInitialized = true;
  }

  function initialAgyNewSessionState() {
    return {
      open: false,
      loading: false,
      error: "",
      workspaces: [],
      path: "",
      creating: false,
      createError: "",
    };
  }

  function abortAgyNewSession() {
    agyNewSessionSeq += 1;
    if (agyNewSessionAbort) {
      try {
        agyNewSessionAbort.abort();
      } catch {
        // 忽略已完成的创建/目录请求。
      }
      agyNewSessionAbort = null;
    }
  }

  function renderAgyNewSession() {
    const dialogRefs = refs.dialogs && refs.dialogs.agySession;
    if (!dialogRefs || !state.agyNewSession.open) {
      return;
    }
    const sheet = state.agyNewSession;
    dialogRefs.loading.hidden = !sheet.loading;
    dialogRefs.error.textContent = sheet.error || "";
    dialogRefs.error.hidden = !sheet.error;
    dialogRefs.createError.textContent = sheet.createError || "";
    dialogRefs.createError.hidden = !sheet.createError;
    if (dialogRefs.pathInput.value !== sheet.path) {
      dialogRefs.pathInput.value = sheet.path || "";
    }
    dialogRefs.pathInput.disabled = Boolean(sheet.creating);
    dialogRefs.submitButton.disabled = Boolean(sheet.creating);
    dialogRefs.submitButton.textContent = sheet.creating ? "正在创建…" : "新建并进入";
    const nodes = [];
    for (const candidate of Array.isArray(sheet.workspaces) ? sheet.workspaces : []) {
      if (!candidate || typeof candidate !== "object") {
        continue;
      }
      const path = String(candidate.path || "").trim();
      if (!path) {
        continue;
      }
      const name = String(candidate.name || "").trim() || path.split(/[\\/]/).filter(Boolean).pop() || path;
      const option = el(
        doc,
        "button",
        {
          class: "agy-workspace-option",
          attrs: {
            type: "button",
            "data-workspace-path": path,
            "aria-label": `新建会话：${name}`,
          },
          props: { disabled: Boolean(sheet.creating) },
          on: { click: () => void submitAgyNewSession(path) },
        },
        [
          el(doc, "span", { class: "agy-workspace-name", text: name }),
          el(doc, "span", { class: "agy-workspace-path", text: path }),
        ],
      );
      nodes.push(option);
    }
    if (!sheet.loading && !sheet.error && nodes.length === 0) {
      nodes.push(
        el(doc, "p", {
          class: "empty-hint",
          text: "暂无可选项目目录，请手动输入项目路径",
        }),
      );
    }
    replaceChildren(doc, dialogRefs.list, nodes);
  }

  function handleAgyNewSessionDialogClosed() {
    abortAgyNewSession();
    state.agyNewSession = initialAgyNewSessionState();
  }

  function openAgyNewSessionDialog() {
    if (disposed || !state.paired || !refs.dialogs || !refs.dialogs.agySession) {
      return;
    }
    abortAgyNewSession();
    state.agyNewSession = {
      ...initialAgyNewSessionState(),
      open: true,
      loading: true,
    };
    renderAgyNewSession();
    showDialog(refs.dialogs.agySession.dialog);
    void loadAgyNewSessionWorkspaces();
  }

  async function loadAgyNewSessionWorkspaces() {
    abortAgyNewSession();
    const seq = agyNewSessionSeq;
    const controller = new AbortController();
    agyNewSessionAbort = controller;
    state.agyNewSession = {
      ...state.agyNewSession,
      open: true,
      loading: true,
      error: "",
      workspaces: [],
    };
    renderAgyNewSession();
    try {
      const payload = await client.request("/mobile/v1/agy/workspaces", {
        signal: controller.signal,
      });
      if (
        controller.signal.aborted ||
        seq !== agyNewSessionSeq ||
        !state.agyNewSession.open ||
        disposed
      ) {
        return;
      }
      const workspaces =
        payload && Array.isArray(payload.workspaces) ? payload.workspaces : [];
      state.agyNewSession = {
        ...state.agyNewSession,
        loading: false,
        error: "",
        workspaces,
      };
      renderAgyNewSession();
    } catch (error) {
      if (
        controller.signal.aborted ||
        seq !== agyNewSessionSeq ||
        !state.agyNewSession.open ||
        disposed
      ) {
        return;
      }
      state.agyNewSession = {
        ...state.agyNewSession,
        loading: false,
        error: error && error.status === 401 ? "" : mapApiError(error),
      };
      renderAgyNewSession();
    } finally {
      if (agyNewSessionAbort === controller) {
        agyNewSessionAbort = null;
      }
    }
  }

  async function submitAgyNewSession(rawPath) {
    if (disposed || !state.paired || state.agyNewSession.creating) {
      return;
    }
    const workspace = String(rawPath ?? state.agyNewSession.path ?? "").trim();
    if (!workspace) {
      state.agyNewSession = {
        ...state.agyNewSession,
        createError: "请输入项目路径",
      };
      renderAgyNewSession();
      return;
    }
    abortAgyNewSession();
    const seq = agyNewSessionSeq;
    const controller = new AbortController();
    agyNewSessionAbort = controller;
    state.agyNewSession = {
      ...state.agyNewSession,
      path: workspace,
      creating: true,
      createError: "",
    };
    renderAgyNewSession();
    try {
      const payload = await client.request("/mobile/v1/agy/sessions", {
        method: "POST",
        body: { workspace },
        signal: controller.signal,
      });
      if (
        controller.signal.aborted ||
        seq !== agyNewSessionSeq ||
        !state.agyNewSession.open ||
        disposed
      ) {
        return;
      }
      const kind = normalizeInboxFilter(payload && payload.kind) || "agy";
      const sessionId = String((payload && (payload.id || payload.sessionId)) || "").trim();
      if (!sessionId) {
        state.agyNewSession = {
          ...state.agyNewSession,
          creating: false,
          createError: "新建会话响应缺少会话 ID",
        };
        renderAgyNewSession();
        return;
      }
      state.agyNewSession = { ...initialAgyNewSessionState(), open: false };
      const dialog = refs.dialogs && refs.dialogs.agySession && refs.dialogs.agySession.dialog;
      if (dialog && dialog.open) {
        closeDialog(dialog);
      } else {
        handleAgyNewSessionDialogClosed();
      }
      openSession(kind, sessionId);
    } catch (error) {
      if (
        controller.signal.aborted ||
        seq !== agyNewSessionSeq ||
        !state.agyNewSession.open ||
        disposed
      ) {
        return;
      }
      state.agyNewSession = {
        ...state.agyNewSession,
        creating: false,
        createError: error && error.status === 401 ? "" : mapApiError(error),
      };
      renderAgyNewSession();
    } finally {
      if (agyNewSessionAbort === controller) {
        agyNewSessionAbort = null;
      }
    }
  }

  function openSidebar() {
    if (!state.paired || disposed) {
      return;
    }
    state.sidebarOpen = true;
    updateSidebarUI();
    if (state.screen !== "inbox") {
      void refreshSidebarInbox();
    }
  }

  function closeSidebar() {
    state.sidebarOpen = false;
    abortSidebarInbox();
    updateSidebarUI();
  }

  function setSidebarOpen(open) {
    if (disposed) {
      return;
    }
    if (open) {
      if (!state.paired || state.screen === "unpaired" || !refs.sidebar) {
        return;
      }
      openSidebar();
      return;
    }
    closeSidebar();
  }

  function hasOpenDialog() {
    for (const entry of Object.values(refs.dialogs || {})) {
      if (entry && entry.dialog && entry.dialog.open) {
        return true;
      }
    }
    const stack = [];
    if (root && root.childNodes && typeof root.childNodes.length === "number") {
      for (let index = 0; index < root.childNodes.length; index += 1) {
        stack.push(root.childNodes[index]);
      }
    }
    while (stack.length > 0) {
      const node = stack.pop();
      if (!node) {
        continue;
      }
      if (node.tagName === "DIALOG" && node.open === true) {
        return true;
      }
      if (node.childNodes && typeof node.childNodes.length === "number") {
        for (let index = 0; index < node.childNodes.length; index += 1) {
          stack.push(node.childNodes[index]);
        }
      }
    }
    return false;
  }

  function sidebarSwipeClassName(node) {
    if (!node) {
      return "";
    }
    const raw = node.className;
    if (typeof raw === "string") {
      return raw;
    }
    if (raw && typeof raw.baseVal === "string") {
      return raw.baseVal;
    }
    return "";
  }

  function sidebarSwipeNodeHasClass(node, name) {
    return sidebarSwipeClassName(node)
      .split(/\s+/)
      .filter(Boolean)
      .includes(name);
  }

  function sidebarSwipeWalkTarget(target, predicate) {
    let node = target || null;
    let depth = 0;
    while (node && depth < 100) {
      if (predicate(node)) {
        return true;
      }
      node = node.parentNode || null;
      depth += 1;
    }
    return false;
  }

  function sidebarSwipeIsTextControl(node) {
    if (!node) {
      return false;
    }
    const tag = String(node.tagName || "").toUpperCase();
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
      return true;
    }
    let editable = "";
    if (typeof node.getAttribute === "function") {
      editable = node.getAttribute("contenteditable");
    }
    if (editable === null || editable === undefined) {
      editable = node.contentEditable;
    }
    return String(editable || "").toLowerCase() === "true";
  }

  function sidebarSwipeBlockedOpenTarget(target) {
    const blockedClasses = ["md-table-wrap", "code-scroll", "diff-patch", "run-tabs"];
    return sidebarSwipeWalkTarget(target, (node) => {
      const tag = String(node.tagName || "").toUpperCase();
      if (tag === "DIALOG" || sidebarSwipeIsTextControl(node)) {
        return true;
      }
      return blockedClasses.some((name) => sidebarSwipeNodeHasClass(node, name));
    });
  }

  function sidebarSwipeBlockedCloseTarget(target) {
    return sidebarSwipeWalkTarget(target, (node) => sidebarSwipeIsTextControl(node));
  }

  function sidebarSwipeAllowed() {
    if (
      disposed ||
      !state.paired ||
      state.screen === "unpaired" ||
      !refs.sidebar ||
      isDesktopSidebar()
    ) {
      return false;
    }
    return !hasOpenDialog();
  }

  function sidebarSwipeIsMultiTouch(event) {
    const touches = event && event.touches;
    if (touches && typeof touches.length === "number" && touches.length > 1) {
      return true;
    }
    const changed = event && event.changedTouches;
    return Boolean(changed && typeof changed.length === "number" && changed.length > 1);
  }

  function sidebarSwipeTouchPoint(event) {
    const lists = [event && event.touches, event && event.changedTouches];
    for (const list of lists) {
      if (!list || typeof list.length !== "number" || list.length === 0) {
        continue;
      }
      const touch = list[0];
      if (!touch) {
        continue;
      }
      const rawX = touch.clientX !== undefined ? touch.clientX : touch.pageX;
      const rawY = touch.clientY !== undefined ? touch.clientY : touch.pageY;
      const x = Number(rawX);
      const y = Number(rawY);
      if (Number.isFinite(x) && Number.isFinite(y)) {
        return { x, y };
      }
    }
    return null;
  }

  function resetSidebarSwipe() {
    sidebarSwipe = null;
  }

  function handleSidebarSwipeStart(event) {
    resetSidebarSwipe();
    if (sidebarSwipeIsMultiTouch(event) || !sidebarSwipeAllowed()) {
      return;
    }
    const point = sidebarSwipeTouchPoint(event);
    if (!point) {
      return;
    }
    const target = event && event.target ? event.target : null;
    if (state.sidebarOpen) {
      if (sidebarSwipeBlockedCloseTarget(target)) {
        return;
      }
    } else if (sidebarSwipeBlockedOpenTarget(target)) {
      return;
    }
    sidebarSwipe = {
      startX: point.x,
      startY: point.y,
      lastX: point.x,
      lastY: point.y,
    };
  }

  function handleSidebarSwipeMove(event) {
    if (!sidebarSwipe) {
      return;
    }
    if (sidebarSwipeIsMultiTouch(event)) {
      resetSidebarSwipe();
      return;
    }
    const point = sidebarSwipeTouchPoint(event);
    if (point) {
      sidebarSwipe.lastX = point.x;
      sidebarSwipe.lastY = point.y;
    }
  }

  function handleSidebarSwipeEnd(event) {
    const gesture = sidebarSwipe;
    if (!gesture) {
      return;
    }
    if (sidebarSwipeIsMultiTouch(event)) {
      resetSidebarSwipe();
      return;
    }
    const point = sidebarSwipeTouchPoint(event);
    const endX = point ? point.x : gesture.lastX;
    const endY = point ? point.y : gesture.lastY;
    resetSidebarSwipe();
    if (!sidebarSwipeAllowed()) {
      return;
    }
    const deltaX = endX - gesture.startX;
    const deltaY = endY - gesture.startY;
    if (
      Math.abs(deltaX) <= Math.abs(deltaY) * 1.5 ||
      Math.abs(deltaY) >= 48
    ) {
      return;
    }
    if (state.sidebarOpen) {
      if (deltaX <= -50) {
        setSidebarOpen(false);
      }
      return;
    }
    if (deltaX >= 56) {
      setSidebarOpen(true);
    }
  }

  function handleSidebarSwipeCancel() {
    resetSidebarSwipe();
  }

  function attachSidebarSwipeListeners() {
    detachSidebarSwipeListeners();
    if (!root || typeof root.addEventListener !== "function") {
      return;
    }
    const handlers = {
      touchstart: handleSidebarSwipeStart,
      touchmove: handleSidebarSwipeMove,
      touchend: handleSidebarSwipeEnd,
      touchcancel: handleSidebarSwipeCancel,
    };
    for (const [type, handler] of Object.entries(handlers)) {
      root.addEventListener(type, handler, { passive: true });
    }
    sidebarSwipeTarget = root;
    sidebarSwipeHandlers = handlers;
  }

  function detachSidebarSwipeListeners() {
    if (sidebarSwipeTarget && sidebarSwipeHandlers) {
      for (const [type, handler] of Object.entries(sidebarSwipeHandlers)) {
        if (typeof sidebarSwipeTarget.removeEventListener === "function") {
          sidebarSwipeTarget.removeEventListener(type, handler);
        }
      }
    }
    sidebarSwipeTarget = null;
    sidebarSwipeHandlers = null;
    resetSidebarSwipe();
  }

  function handleKeyDown(event) {
    if (disposed || !event || event.key !== "Escape" || !state.sidebarOpen) {
      return;
    }
    if (hasOpenDialog()) {
      return;
    }
    closeSidebar();
  }

  function handleInboxPayload(payload) {
    state.inboxLoaded = true;
    state.inbox = normalizeInbox(payload);
    reconcileInitialInboxFilter(state.inbox);
    state.inboxError = "";
    updateSidebarUI();
    updateInboxStageUI();
    if (state.autoOpenSession && state.screen === "inbox") {
      state.autoOpenSession = false;
      let target = null;
      if (state.inboxFilterPinned || state.inboxFilter === "agy") {
        const preferred = normalizeInboxFilter(state.inboxFilter);
        if (preferred) {
          target = pickInitialSession({
            ...state.inbox,
            items: (state.inbox.items || []).filter(
              (item) => item && String(item.kind || "").toLowerCase() === preferred,
            ),
          });
        }
      }
      if (!target) {
        target = pickInitialSession(state.inbox);
      }
      if (target && target.kind && target.id) {
        state.inboxFilter =
          normalizeInboxFilter(target.kind) || state.inboxFilter || "antigravity";
        state.inboxFilterInitialized = true;
        openSession(target.kind, target.id);
      }
    }
  }

  function openInboxStream() {
    if (state.screen !== "inbox") {
      return;
    }
    openStream("/mobile/v1/inbox/events", {
      snapshot(payload) {
        if (state.screen !== "inbox") {
          return;
        }
        handleInboxPayload(payload);
      },
      "inbox.updated"(payload) {
        if (state.screen !== "inbox") {
          return;
        }
        handleInboxPayload(payload);
      },
      onOpen() {
        if (state.screen === "inbox" && state.inboxError) {
          state.inboxError = "";
          updateSidebarUI();
          updateInboxStageUI();
        }
      },
      onError() {
        if (state.screen !== "inbox") {
          return;
        }
        state.inboxError = "实时收件箱连接中断，正在重连…";
        updateSidebarUI();
        updateInboxStageUI();
      },
    });
  }

  function buildRunsScreen() {
    const section = el(doc, "section", { class: "screen-panel runs-screen" });
    const toolbar = el(doc, "div", { class: "runs-toolbar" });
    const projectSelect = el(doc, "select", {
      attrs: { "aria-label": "按项目筛选" },
      on: {
        change: (event) => {
          state.runs.filterProject = String((event && event.target && event.target.value) || "");
          updateRunsUI();
        },
      },
    });
    const toggle = el(doc, "div", { class: "runs-toggle" });
    const allButton = el(doc, "button", {
      text: "全部",
      attrs: { type: "button", "data-filter": "all" },
      on: {
        click: () => {
          state.runs.runningOnly = false;
          updateRunsUI();
        },
      },
    });
    const runningButton = el(doc, "button", {
      text: "运行中",
      attrs: { type: "button", "data-filter": "running" },
      on: {
        click: () => {
          state.runs.runningOnly = true;
          updateRunsUI();
        },
      },
    });
    toggle.appendChild(allButton);
    toggle.appendChild(runningButton);
    const summary = el(doc, "span", { class: "runs-summary", text: "" });
    toolbar.appendChild(projectSelect);
    toolbar.appendChild(toggle);
    toolbar.appendChild(summary);
    const errorBanner = el(doc, "div", { class: "error-banner", props: { hidden: true } });
    const list = el(doc, "div", { class: "runs-list" });
    section.appendChild(toolbar);
    section.appendChild(errorBanner);
    section.appendChild(list);
    refs.main.appendChild(section);
    screenRefs = {
      screen: "runs",
      key: "runs",
      projectSelect,
      allButton,
      runningButton,
      summary,
      errorBanner,
      list,
    };
  }

  function runStatusClass(run) {
    const status = String((run && run.status) || "").toLowerCase();
    if (status === "failed" || status === "error") {
      return "failed";
    }
    if (run && run.running) {
      return "running";
    }
    return "idle";
  }

  function createRunCard(run) {
    const card = el(doc, "button", {
      class: `run-card${run.running ? " running" : ""}`,
      attrs: { type: "button", "data-run-key": run.key },
      on: { click: () => openRunDrawer(run) },
    });
    const top = el(doc, "div", { class: "run-card-top" });
    top.appendChild(el(doc, "span", { class: "run-title", text: run.title || run.key }));
    const side = el(doc, "div", { class: "run-card-side" });
    const relative = formatRelativeTime(run.updatedAt);
    if (run.running) {
      side.appendChild(
        el(doc, "span", { class: "run-pulse", attrs: { "aria-label": "运行中" } }, [
          el(doc, "span", { class: "pulse-dot" }),
        ]),
      );
    } else if (runStatusClass(run) === "failed") {
      side.appendChild(el(doc, "span", { class: "run-time", text: String(run.status || "失败") }));
    } else if (relative) {
      side.appendChild(el(doc, "span", { class: "run-time", text: relative }));
    }
    top.appendChild(side);
    card.appendChild(top);
    const meta = el(doc, "div", { class: "run-meta" });
    const workerLabel = run.worker || run.role;
    const modelParts = [workerLabel, run.model].filter(
      (value, index, list) => Boolean(value) && list.indexOf(value) === index,
    );
    if (modelParts.length > 0) {
      meta.appendChild(el(doc, "span", { class: "badge run-model", text: modelParts.join(" · ") }));
    }
    if (run.project) {
      meta.appendChild(el(doc, "span", { class: "project-name", text: run.project }));
    }
    if (run.repo && run.repo.toLowerCase() !== String(run.project || "").toLowerCase()) {
      meta.appendChild(el(doc, "span", { class: "project-name", text: run.repo }));
    }
    meta.appendChild(
      el(doc, "span", {
        class: `badge ${run.location.kind === "worktree" ? "worktree" : "idle"}`,
        text: run.location.label,
      }),
    );
    card.appendChild(meta);
    return card;
  }

  function updateRunsUI() {
    if (!screenRefs || screenRefs.screen !== "runs") {
      return;
    }
    const projects = Array.isArray(state.runs.projects) ? state.runs.projects : [];
    if (state.runs.filterProject && !projects.includes(state.runs.filterProject)) {
      state.runs.filterProject = "";
    }
    const options = [
      el(doc, "option", { text: "全部项目", attrs: { value: "" } }),
      ...projects.map((project) => el(doc, "option", { text: project, attrs: { value: project } })),
    ];
    replaceChildren(doc, screenRefs.projectSelect, options);
    screenRefs.projectSelect.value = state.runs.filterProject || "";
    screenRefs.allButton.className = state.runs.runningOnly ? "" : "active";
    screenRefs.runningButton.className = state.runs.runningOnly ? "active" : "";
    const total = state.runs.all.length;
    const active = state.runs.activeCount || 0;
    let summaryText = `共 ${total} 项`;
    if (active > 0) {
      summaryText += ` · 运行中 ${active}`;
    }
    if (state.runs.loading && !state.runs.loaded) {
      summaryText = "正在加载…";
    }
    screenRefs.summary.textContent = summaryText;
    screenRefs.errorBanner.textContent = state.runs.error || "";
    screenRefs.errorBanner.hidden = !state.runs.error;
    const filtered = filterRuns(state.runs.all, {
      project: state.runs.filterProject,
      runningOnly: state.runs.runningOnly,
    });
    if (filtered.length === 0) {
      let emptyText = "暂无协作任务";
      if (state.runs.loading && !state.runs.loaded) {
        emptyText = "正在加载协作任务…";
      } else if (state.runs.error) {
        emptyText = "协作任务加载失败";
      }
      replaceChildren(doc, screenRefs.list, [el(doc, "p", { class: "empty-hint", text: emptyText })]);
    } else {
      const grouped = el(doc, "div", { class: "grouped-list" });
      for (const run of filtered) {
        grouped.appendChild(createRunCard(run));
      }
      replaceChildren(
        doc,
        screenRefs.list,
        [grouped],
      );
    }
    updateHeader();
    updateSidebarUI();
  }

  function autoGrowTextarea(textarea) {
    if (!textarea) {
      return;
    }
    const value = String(textarea.value || "");
    const lines = value.split("\n").length;
    const extra = Math.floor(value.length / 42);
    textarea.rows = Math.min(8, Math.max(1, lines + extra));
  }

  function buildSessionScreen() {
    const section = el(doc, "section", { class: "screen-panel session-screen" });
    const top = el(doc, "div", { class: "session-top" });
    const sidebarToggle = createSidebarToggle();
    const heading = el(doc, "div", { class: "session-heading" });
    const title = el(doc, "h2", { text: "会话接管" });
    const meta = el(doc, "span", { class: "session-meta", text: "" });
    const stateBadge = el(doc, "span", { class: "badge", text: "", props: { hidden: true } });
    heading.appendChild(title);
    heading.appendChild(meta);
    const related = el(doc, "div", { class: "session-related" });
    const topSide = el(doc, "div", { class: "session-top-side" });
    const sessionMoreButton = el(doc, "button", {
      class: "ghost-button session-more-button",
      attrs: {
        type: "button",
        "data-action": "open-menu",
        "aria-label": "更多操作",
      },
      on: { click: () => openMenuDialog() },
    }, [svgIcon(doc, "dots", { size: 18 })]);
    topSide.appendChild(stateBadge);
    topSide.appendChild(related);
    topSide.appendChild(sessionMoreButton);
    top.appendChild(sidebarToggle.button);
    top.appendChild(heading);
    top.appendChild(topSide);

    const awaitBanner = el(doc, "div", {
      class: "await-banner",
      text: "等待桌面端处理，当前输入已锁定",
      props: { hidden: true },
    });
    const syncWarning = el(doc, "div", { class: "sync-warning", props: { hidden: true } });
    const noticeBanner = el(doc, "div", { class: "notice-banner", props: { hidden: true } });
    const noticeText = el(doc, "span", { text: "" });
    const refreshButton = el(doc, "button", {
      class: "secondary-button",
      text: "刷新会话",
      attrs: { type: "button" },
      on: { click: () => void refreshCurrentSession() },
    });
    noticeBanner.appendChild(noticeText);
    noticeBanner.appendChild(refreshButton);
    const errorBanner = el(doc, "div", { class: "error-banner", props: { hidden: true } });
    const chatFeed = el(doc, "div", { class: "chat-feed" });
    const liveTurn = el(doc, "section", { class: "live-turn", props: { hidden: true } });
    const liveProgressBlock = el(doc, "details", { class: "progress-details", props: { hidden: true } });
    const liveProgressSummary = el(doc, "summary", { class: "progress-summary" });
    const liveProgressDot = el(doc, "span", { class: "progress-summary-dot pulse-dot" });
    liveProgressSummary.appendChild(liveProgressDot);
    const liveProgressLabel = el(doc, "span", {
      class: "progress-summary-label",
      text: "执行过程",
    });
    liveProgressSummary.appendChild(liveProgressLabel);
    const liveProgressCount = el(doc, "span", {
      class: "progress-count-badge",
      text: "0 步",
    });
    liveProgressSummary.appendChild(liveProgressCount);
    const liveProgressTimer = el(doc, "span", {
      class: "progress-timer",
      text: "0:00",
    });
    liveProgressSummary.appendChild(liveProgressTimer);
    const liveProgressList = el(doc, "ul", { class: "progress-list" });
    liveProgressBlock.appendChild(liveProgressSummary);
    liveProgressBlock.appendChild(liveProgressList);
    const thinkingRow = el(doc, "div", { class: "thinking-indicator thinking-row", props: { hidden: true } });
    thinkingRow.appendChild(el(doc, "span", { class: "thinking-dot pulse-dot" }));
    const thinkingText = el(doc, "span", { class: "thinking-text", text: "等待响应…" });
    thinkingRow.appendChild(thinkingText);
    const thinkingTimer = el(doc, "span", { class: "thinking-timer", text: "0:00" });
    thinkingRow.appendChild(thinkingTimer);
    const liveReplyBody = el(doc, "div", { class: "live-reply-body reply-body", props: { hidden: true } });
    liveTurn.appendChild(liveProgressBlock);
    liveTurn.appendChild(thinkingRow);
    liveTurn.appendChild(liveReplyBody);
    liveProgressBlock.addEventListener("toggle", () => {
      if (!state.sessionLiveTurn || !state.sessionLiveTurn.active) {
        return;
      }
      if (liveProgressBlock.open === screenRefs.liveProgressProgrammaticOpen) {
        return;
      }
      state.sessionLiveTurn.userToggledProgress = Boolean(liveProgressBlock.open);
      screenRefs.liveProgressProgrammaticOpen = Boolean(liveProgressBlock.open);
    });

    const stream = el(doc, "div", { class: "session-stream" });
    stream.appendChild(awaitBanner);
    stream.appendChild(syncWarning);
    stream.appendChild(noticeBanner);
    stream.appendChild(errorBanner);
    stream.appendChild(chatFeed);
    stream.appendChild(liveTurn);

    const scrollBottomButton = el(doc, "button", {
      class: "scroll-bottom-btn",
      attrs: { type: "button", "data-action": "scroll-bottom", "aria-label": "回到底部" },
      props: { hidden: true },
      on: {
        click: () => {
          setFollowMode("following");
          hideScrollBottomButton();
          scrollChatToBottom("smooth");
          updateScrollBottomButton();
        },
      },
    });
    scrollBottomButton.appendChild(svgIcon(doc, "arrow-down", { size: 18 }));
    const scrollBottomLabel = el(doc, "span", {
      class: "scroll-bottom-label",
      text: "回到底部",
    });
    scrollBottomButton.appendChild(scrollBottomLabel);
    preventPointerBlur(scrollBottomButton);

    const dock = el(doc, "div", { class: "session-dock" });
    const interactionsArea = el(doc, "div", { class: "interactions-area" });
    const composer = el(doc, "div", { class: "composer" });
    const composerInput = el(doc, "textarea", {
      props: {
        rows: 1,
        placeholder: "输入消息…",
        value: state.composerText || "",
      },
      attrs: { "aria-label": "消息输入", enterkeyhint: "enter" },
    });
    composerInput.addEventListener("input", (event) => {
      const value = String((event && event.target && event.target.value) || "");
      state.composerText = value;
      autoGrowTextarea(event && event.target ? event.target : composerInput);
      updateComposerControls();
    });
    composerInput.addEventListener("compositionend", () => {
      lastCompositionEndAt = Date.now();
    });
    composerInput.addEventListener("keydown", handleComposerKeyDown);
    const sendButton = el(doc, "button", {
      class: "composer-send",
      attrs: { type: "button", "data-action": "send", "aria-label": "发送" },
      on: { click: () => handleMainAction() },
    });
    preventPointerBlur(sendButton);
    const sendIconWrap = el(doc, "span", { class: "send-icon" });
    sendIconWrap.appendChild(svgIcon(doc, "arrow-up", { size: 18 }));
    const sendSpinner = el(doc, "span", { class: "send-spinner", props: { hidden: true } });
    sendButton.appendChild(sendIconWrap);
    sendButton.appendChild(sendSpinner);
    composer.appendChild(composerInput);
    composer.appendChild(sendButton);
    dock.appendChild(scrollBottomButton);
    dock.appendChild(interactionsArea);
    dock.appendChild(composer);
    section.appendChild(top);
    section.appendChild(stream);
    section.appendChild(dock);
    refs.main.appendChild(section);
    screenRefs = {
      screen: "session",
      key: state.sessionKey,
      sidebarToggle,
      title,
      meta,
      stateBadge,
      related,
      topSide,
      awaitBanner,
      syncWarning,
      noticeBanner,
      noticeText,
      refreshButton,
      errorBanner,
      chatFeed,
      feedNodes: new Map(),
      liveTurn,
      stream,
      liveProgressBlock,
      liveProgressSummary,
      liveProgressLabel,
      liveProgressCount,
      liveProgressTimer,
      liveProgressSignature: "",
      liveProgressProgrammaticOpen: null,
      liveProgressList,
      liveReplyBody,
      liveReplySignature: "",
      thinkingRow,
      thinkingText,
      thinkingTimer,
      scrollBottomButton,
      scrollBottomLabel,
      interactionsArea,
      dock,
      composer,
      composerInput,
      sendButton,
      sendIconWrap,
      sendSpinner,
    };
    autoGrowTextarea(composerInput);
    updateComposerControls();
    attachSessionScrollListener();
    updateSidebarToggles();
  }

  function preventPointerBlur(node) {
    if (!node || typeof node.addEventListener !== "function") {
      return;
    }
    node.addEventListener("pointerdown", (event) => {
      if (event && typeof event.preventDefault === "function") {
        event.preventDefault();
      }
    });
  }

  function isCoarsePointer() {
    try {
      return Boolean(
        win &&
          typeof win.matchMedia === "function" &&
          win.matchMedia("(pointer: coarse)").matches,
      );
    } catch {
      return false;
    }
  }

  function currentViewportHeight() {
    const viewport = win && win.visualViewport;
    const viewportHeight = Number(viewport && viewport.height);
    if (Number.isFinite(viewportHeight) && viewportHeight > 0) {
      return viewportHeight;
    }
    const innerHeight = Number(win && win.innerHeight);
    return Number.isFinite(innerHeight) && innerHeight > 0 ? innerHeight : 0;
  }

  function updateViewportBaseline() {
    const viewport = win && win.visualViewport;
    const width = Number((win && win.innerWidth) || (viewport && viewport.width) || 0);
    const height = Number((win && win.innerHeight) || (viewport && viewport.height) || 0);
    const orientation = width > height ? "landscape" : "portrait";
    const innerHeight = Number(win && win.innerHeight);
    const candidate = Math.max(
      currentViewportHeight(),
      Number.isFinite(innerHeight) && innerHeight > 0 ? innerHeight : 0,
    );
    if (viewportOrientation !== orientation || viewportBaselineHeight <= 0) {
      viewportOrientation = orientation;
      viewportBaselineHeight = candidate;
      return;
    }
    if (candidate > viewportBaselineHeight) {
      viewportBaselineHeight = candidate;
    }
  }

  function isSoftKeyboardVisible() {
    const viewport = win && win.visualViewport;
    if (viewport) {
      const viewportHeight = Number(viewport.height);
      const innerHeight = Number(win && win.innerHeight);
      if (
        Number.isFinite(viewportHeight) &&
        viewportHeight > 0 &&
        Number.isFinite(innerHeight) &&
        innerHeight - viewportHeight > 100
      ) {
        return true;
      }
    }
    if (isCoarsePointer()) {
      const currentHeight = currentViewportHeight();
      if (viewportBaselineHeight > 0 && viewportBaselineHeight - currentHeight > 120) {
        return true;
      }
    }
    return false;
  }

  function handleMainAction() {
    if (!screenRefs || screenRefs.screen !== "session") {
      return;
    }
    const action = screenRefs.sendButton.getAttribute("data-action");
    if (action === "interrupt") {
      openInterruptDialog();
      return;
    }
    void sendMessage();
  }

  function handleComposerKeyDown(event) {
    if (!event || event.key !== "Enter") {
      return;
    }
    if (event.isComposing || event.keyCode === 229 || event.repeat) {
      return;
    }
    if (Date.now() - lastCompositionEndAt < 30) {
      return;
    }
    if (event.metaKey || event.ctrlKey) {
      if (typeof event.preventDefault === "function") {
        event.preventDefault();
      }
      void sendMessage();
      return;
    }
    const code = typeof event.code === "string" ? event.code : "";
    if (
      !event.shiftKey &&
      !isSoftKeyboardVisible() &&
      (code === "Enter" || code === "NumpadEnter")
    ) {
      if (typeof event.preventDefault === "function") {
        event.preventDefault();
      }
      void sendMessage();
    }
  }

  function sessionKindLabel(kind) {
    return inboxKindLabel(kind);
  }

  function interactionCanInterrupt(session) {
    const caps =
      session && session.capabilities
        ? session.capabilities
        : state.capabilities;
    if (state.sessionKind === "agy") {
      const rawState = String((session && session.state) || "").toLowerCase();
      const liveActive = Boolean(
        state.sessionLiveTurn && state.sessionLiveTurn.active,
      );
      return Boolean(
        session &&
          caps &&
          caps.interrupt &&
          (rawState === "running" || rawState === "cancelling" || liveActive) &&
          !state.interruptBusy,
      );
    }
    return Boolean(
      session &&
        state.sessionKind === "codex" &&
        caps &&
        caps.interrupt &&
        session.activeTurnId &&
        !state.interruptBusy,
    );
  }

  function recomputeSessionAttention(session) {
    if (!session) {
      return "none";
    }
    if (session.awaitDesktop) {
      return "await_desktop";
    }
    const interactions = Array.isArray(state.sessionInteractions) ? state.sessionInteractions : [];
    if (interactions.length === 0) {
      return "none";
    }
    if (interactions.some((interaction) => interaction && interaction.kind === "approval")) {
      return "approval";
    }
    return "user_input";
  }

  function markdownRenderOptions() {
    return {
      copyText: (text) => copyTextFallback(doc, text),
    };
  }

  function normalizeSessionMessage(raw, index) {
    const item = raw && typeof raw === "object" ? raw : {};
    const role = item.role === "user" ? "user" : "assistant";
    const rawText = typeof item.text === "string" ? item.text : "";
    const text = role === "user" ? cleanUserMessageText(rawText) : rawText;
    if (!text.trim()) {
      return null;
    }
    const id = item.id !== undefined && item.id !== null ? String(item.id).trim() : "";
    return {
      id,
      key: id ? `msg-${id}` : `msg-${index}-${role}-${text.slice(0, 24)}`,
      role,
      text,
      turnId: item.turnId ? String(item.turnId) : "",
      progress: [],
      progressErrors: [],
    };
  }

  function createLiveTurn(options = {}) {
    liveTurnCounter += 1;
    const progress = Array.isArray(options.progress) ? options.progress.map(String) : [];
    const progressErrors = Array.isArray(options.progressErrors)
      ? progress.map((_, index) => Boolean(options.progressErrors[index]))
      : progress.map(() => false);
    return {
      active: true,
      key: `live-${liveTurnCounter}`,
      turnId: String(options.turnId || ""),
      phase: options.phase || "accepted",
      progress,
      progressErrors,
      reply: String(options.reply || ""),
      userToggledProgress: null,
      userKey: options.userKey ? String(options.userKey) : "",
      userText: options.userText ? String(options.userText) : "",
      anchorAssistantText:
        options.anchorAssistantText !== undefined ? String(options.anchorAssistantText) : "",
      anchorAssistantKey: options.anchorAssistantKey ? String(options.anchorAssistantKey) : "",
      anchorAssistantId: options.anchorAssistantId ? String(options.anchorAssistantId) : "",
      anchorCount:
        options.anchorCount !== undefined && Number.isFinite(Number(options.anchorCount))
          ? Number(options.anchorCount)
          : null,
      sendSeq: Number.isFinite(Number(options.sendSeq)) ? Number(options.sendSeq) : 0,
    };
  }

  function updateLocalUserMessage(key, patch) {
    if (!key || !state.sessionMessages.length) {
      return false;
    }
    let changed = false;
    const messages = state.sessionMessages.map((message) => {
      if (!message || message.key !== key) {
        return message;
      }
      changed = true;
      return { ...message, ...patch };
    });
    if (changed) {
      state.sessionMessages = messages;
    }
    return changed;
  }

  function markLiveLocalUserLinked(live, turnId) {
    if (!live) {
      return;
    }
    const patch = { linked: true };
    const resolvedTurnId = String(turnId || live.turnId || "").trim();
    if (resolvedTurnId) {
      patch.turnId = resolvedTurnId;
    }
    if (live.userKey && updateLocalUserMessage(live.userKey, patch)) {
      return;
    }
    const userText = String(live.userText || "").trim();
    if (!userText) {
      return;
    }
    for (let index = state.sessionMessages.length - 1; index >= 0; index -= 1) {
      const message = state.sessionMessages[index];
      if (
        message &&
        message.local &&
        message.role === "user" &&
        String(message.text || "").trim() === userText
      ) {
        updateLocalUserMessage(message.key, patch);
        return;
      }
    }
  }

  function findAssistantIndexByTurnId(messages, turnId) {
    const target = String(turnId || "").trim();
    if (!target) {
      return -1;
    }
    return messages.findIndex(
      (message) =>
        message &&
        message.role === "assistant" &&
        String(message.turnId || "").trim() === target,
    );
  }

  function findAssistantAnchorIndex(messages, local) {
    const anchorKey = String(local.anchorAssistantKey || "");
    if (anchorKey) {
      const index = messages.findIndex(
        (message) => message && message.role === "assistant" && message.key === anchorKey,
      );
      if (index >= 0) {
        return index;
      }
    }
    const anchorId = String(local.anchorAssistantId || "");
    if (anchorId) {
      const index = messages.findIndex(
        (message) => message && message.role === "assistant" && String(message.id || "") === anchorId,
      );
      if (index >= 0) {
        return index;
      }
    }
    const anchorText = String(local.anchorAssistantText || "");
    if (anchorText) {
      for (let index = messages.length - 1; index >= 0; index -= 1) {
        const message = messages[index];
        if (
          message &&
          message.role === "assistant" &&
          String(message.text || "") === anchorText
        ) {
          return index;
        }
      }
    }
    return -1;
  }

  function findNewAssistantIndexForLocal(messages, local, hasSnapshotMessages, latestReply) {
    const sameTurn = findAssistantIndexByTurnId(messages, local.turnId);
    if (sameTurn >= 0) {
      return sameTurn;
    }
    const anchorText = String(local.anchorAssistantText || "");
    if (!hasSnapshotMessages) {
      const latest = typeof latestReply === "string" ? latestReply : "";
      if (latest.trim() && latest !== anchorText) {
        const index = messages.findIndex(
          (message) =>
            message &&
            message.role === "assistant" &&
            String(message.text || "") === latest,
        );
        if (index >= 0) {
          return index;
        }
      }
      return -1;
    }
    const anchorIndex = findAssistantAnchorIndex(messages, local);
    if (anchorIndex >= 0) {
      for (let index = anchorIndex + 1; index < messages.length; index += 1) {
        if (messages[index] && messages[index].role === "assistant") {
          return index;
        }
      }
      return -1;
    }
    if (!anchorText) {
      return messages.findIndex((message) => message && message.role === "assistant");
    }
    return messages.findIndex(
      (message) =>
        message &&
        message.role === "assistant" &&
        String(message.text || "") !== anchorText,
    );
  }

  function matchedUserMessageIndex(messages, live) {
    const userKey = String((live && live.userKey) || "");
    if (userKey) {
      const index = messages.findIndex(
        (message) => message && message.role === "user" && message.key === userKey,
      );
      if (index >= 0) {
        return index;
      }
    }
    const userText = String((live && live.userText) || "").trim();
    if (userText) {
      for (let index = messages.length - 1; index >= 0; index -= 1) {
        const message = messages[index];
        if (message && message.role === "user" && String(message.text || "").trim() === userText) {
          return index;
        }
      }
    }
    return -1;
  }

  function snapshotConfirmsAcceptedTurn(live, messages, hasSnapshotMessages, latestReply) {
    if (!live) {
      return false;
    }
    const turnId = String(live.turnId || "").trim();
    if (
      turnId &&
      messages.some(
        (message) =>
          message &&
          message.role === "assistant" &&
          String(message.turnId || "").trim() === turnId,
      )
    ) {
      return true;
    }
    const userIndex = matchedUserMessageIndex(messages, live);
    if (userIndex >= 0) {
      for (let index = userIndex + 1; index < messages.length; index += 1) {
        const message = messages[index];
        if (message && message.role === "assistant") {
          return true;
        }
      }
    }
    if (!hasSnapshotMessages) {
      const latest = typeof latestReply === "string" ? latestReply.trim() : "";
      return Boolean(latest) && latest !== String(live.anchorAssistantText || "").trim();
    }
    return false;
  }

  function ensureFeedProgressElements(record) {
    if (record.progressDetails) {
      return;
    }
    const details = el(doc, "details", { class: "progress-details", props: { open: false } });
    const summary = el(doc, "summary", { class: "progress-summary" });
    summary.appendChild(
      el(doc, "span", { class: "progress-summary-icon" }, [svgIcon(doc, "spark", { size: 15 })]),
    );
    record.progressSummaryLabel = el(doc, "span", { class: "progress-summary-label" });
    summary.appendChild(record.progressSummaryLabel);
    record.progressList = el(doc, "ul", { class: "progress-list" });
    details.appendChild(summary);
    details.appendChild(record.progressList);
    record.progressDetails = details;
    record.node.appendChild(details);
  }

  function measureUserMessageLong(bubble, text) {
    const value = String(text || "");
    const lines = value.split(/\r?\n/);
    if (lines.length > 10 || value.length > 480) {
      return true;
    }
    try {
      if (bubble && typeof bubble.getBoundingClientRect === "function") {
        const height = Number(bubble.getBoundingClientRect().height) || 0;
        if (height >= 352) {
          return true;
        }
      }
    } catch {
      // 测量不可用时保持按字符/行数判断。
    }
    return false;
  }

  function createFeedMessageRecord(message) {
    if (message.role === "user") {
      const node = el(doc, "div", { class: "chat-turn user-turn" });
      const bubble = el(doc, "div", { class: "user-bubble", text: "" });
      const record = {
        role: "user",
        key: String(message.key || ""),
        node,
        bubble,
        toggleButton: null,
        lastMessage: null,
        longText: "",
        longFlag: false,
      };
      record.toggleButton = el(doc, "button", {
        class: "user-bubble-toggle",
        text: "展开全文",
        attrs: {
          type: "button",
          "data-action": "toggle-user-message",
          "aria-expanded": "false",
        },
        props: { hidden: true },
        on: {
          click: () => {
            if (expandedUserMessages.has(record.key)) {
              expandedUserMessages.delete(record.key);
            } else {
              expandedUserMessages.add(record.key);
            }
            updateFeedMessageRecord(
              record,
              record.lastMessage || { role: "user", text: record.bubble.textContent },
            );
          },
        },
      });
      node.appendChild(bubble);
      node.appendChild(record.toggleButton);
      return record;
    }
    const node = el(doc, "div", { class: "chat-turn assistant-turn" });
    const record = {
      role: "assistant",
      node,
      progressDetails: null,
      progressSummaryLabel: null,
      progressList: null,
      progressSignature: "",
      replyBlock: null,
      replyBody: null,
    };
    if (Array.isArray(message.progress) && message.progress.length > 0) {
      ensureFeedProgressElements(record);
    }
    record.replyBlock = el(doc, "div", { class: "reply-block" });
    record.replyBody = el(doc, "div", { class: "reply-body" });
    record.replyBlock.appendChild(record.replyBody);
    node.appendChild(record.replyBlock);
    return record;
  }

  function updateFeedMessageRecord(record, message) {
    if (message.role === "user") {
      const text = cleanUserMessageText(message.text);
      record.lastMessage = { ...message, text };
      if (record.bubble.textContent !== text) {
        record.bubble.textContent = text;
        record.longText = "";
      }
      if (record.longText !== text) {
        record.bubble.className = "user-bubble";
        record.longText = text;
        record.longFlag = measureUserMessageLong(record.bubble, text);
      }
      const expanded = expandedUserMessages.has(record.key);
      const collapsed = record.longFlag && !expanded;
      record.bubble.className = `user-bubble${record.longFlag ? " collapsible" : ""}${
        collapsed ? " collapsed" : ""
      }`;
      if (record.toggleButton) {
        record.toggleButton.hidden = !record.longFlag;
        record.toggleButton.textContent = record.longFlag
          ? expanded
            ? "收起"
            : "展开全文"
          : "";
        record.toggleButton.setAttribute("aria-expanded", expanded ? "true" : "false");
      }
      return;
    }
    const progress = Array.isArray(message.progress) ? message.progress.map(String) : [];
    const progressErrors = Array.isArray(message.progressErrors) ? message.progressErrors : [];
    if (progress.length > 0) {
      ensureFeedProgressElements(record);
      const progressSignature = `${progress.length}\n${progress
        .map((text, index) => `${progressErrors[index] ? "1" : "0"}:${text}`)
        .join("\n")}`;
      if (record.progressSignature !== progressSignature) {
        record.progressSignature = progressSignature;
        record.progressSummaryLabel.textContent = `已完成 · ${progress.length} 个步骤`;
        replaceChildren(
          doc,
          record.progressList,
          progress.map((text, index) =>
            el(doc, "li", {
              class: progressErrors[index] ? "progress-error" : "progress-step-done",
              text,
            }),
          ),
        );
      }
    }
    const text = String(message.text || "");
    if (!record.replyBlock) {
      record.replyBlock = el(doc, "div", { class: "reply-block" });
      record.replyBody = el(doc, "div", { class: "reply-body" });
      record.replyBlock.appendChild(record.replyBody);
      record.node.appendChild(record.replyBlock);
    }
    if (record.replyBody._mdSignature !== text) {
      record.replyBody._mdSignature = text;
      const markdownNode = text.trim()
        ? renderMarkdown(doc, text, markdownRenderOptions())
        : null;
      if (markdownNode) {
        markdownNode._mdSignature = text;
      }
      replaceChildren(
        doc,
        record.replyBody,
        markdownNode ? [markdownNode] : [],
      );
    }
  }

  function syncFeedChildren(desired) {
    const parent = screenRefs.chatFeed;
    const current = Array.isArray(parent.childNodes) ? [...parent.childNodes] : [];
    let prefixMatches = true;
    const shared = Math.min(current.length, desired.length);
    for (let index = 0; index < shared; index += 1) {
      if (current[index] !== desired[index]) {
        prefixMatches = false;
        break;
      }
    }
    if (prefixMatches && desired.length >= current.length) {
      for (let index = current.length; index < desired.length; index += 1) {
        parent.appendChild(desired[index]);
      }
      return;
    }
    if (prefixMatches && desired.length < current.length) {
      for (let index = current.length - 1; index >= desired.length; index -= 1) {
        if (current[index].parentNode === parent) {
          parent.removeChild(current[index]);
        }
      }
      return;
    }
    replaceChildren(doc, parent, desired);
  }

  function updateChatFeed() {
    if (!screenRefs || !screenRefs.chatFeed) {
      return;
    }
    const messages = Array.isArray(state.sessionMessages) ? state.sessionMessages : [];
    const desired = [];
    const aliveKeys = new Set();
    for (const message of messages) {
      if (!message || !message.key) {
        continue;
      }
      aliveKeys.add(message.key);
      let record = screenRefs.feedNodes.get(message.key);
      if (!record || record.role !== message.role) {
        record = createFeedMessageRecord(message);
        screenRefs.feedNodes.set(message.key, record);
      }
      updateFeedMessageRecord(record, message);
      desired.push(record.node);
    }
    for (const key of [...screenRefs.feedNodes.keys()]) {
      if (!aliveKeys.has(key)) {
        screenRefs.feedNodes.delete(key);
      }
    }
    syncFeedChildren(desired);
  }

  function liveProgressSummaryText(live) {
    const progress = Array.isArray(live.progress)
      ? live.progress.map((item) => String(item || ""))
      : [];
    for (let index = progress.length - 1; index >= 0; index -= 1) {
      if (progress[index].trim()) {
        return progress[index];
      }
    }
    return "执行过程";
  }

  function liveThinkingStatusText(live) {
    if (live.phase === "cancelling") {
      return "正在停止…";
    }
    const progress = Array.isArray(live.progress)
      ? live.progress.map((item) => String(item || ""))
      : [];
    for (let index = progress.length - 1; index >= 0; index -= 1) {
      if (progress[index].trim()) {
        return progress[index];
      }
    }
    return live.phase === "accepted" ? "等待响应…" : "正在思考…";
  }

  function clearLiveTimer() {
    if (liveTimer !== null) {
      scheduler.clearTimeout(liveTimer);
      liveTimer = null;
    }
  }

  function resetLiveTimer() {
    clearLiveTimer();
    liveTimerLiveKey = "";
    liveTimerStartedAt = 0;
  }

  function updateLiveTimerLabels() {
    if (!screenRefs) {
      return;
    }
    const elapsedSeconds = liveTimerStartedAt
      ? Math.max(0, Math.floor((Date.now() - liveTimerStartedAt) / 1000))
      : 0;
    const minutes = Math.floor(elapsedSeconds / 60);
    const seconds = String(elapsedSeconds % 60).padStart(2, "0");
    const label = `${minutes}:${seconds}`;
    if (screenRefs.thinkingTimer && screenRefs.thinkingTimer.textContent !== label) {
      screenRefs.thinkingTimer.textContent = label;
    }
    if (screenRefs.liveProgressTimer && screenRefs.liveProgressTimer.textContent !== label) {
      screenRefs.liveProgressTimer.textContent = label;
    }
  }

  function syncLiveTimer(live) {
    if (!live || !live.active || state.screen !== "session") {
      resetLiveTimer();
      return;
    }
    if (liveTimerLiveKey !== live.key) {
      liveTimerLiveKey = live.key;
      liveTimerStartedAt = Date.now();
      clearLiveTimer();
    }
    updateLiveTimerLabels();
    if (liveTimer === null) {
      liveTimer = scheduler.setTimeout(() => {
        liveTimer = null;
        if (disposed || state.screen !== "session") {
          return;
        }
        updateLiveTurnUI();
      }, 1000);
    }
  }

  function updateLiveTurnUI() {
    if (!screenRefs || !screenRefs.liveTurn) {
      resetLiveTimer();
      return;
    }
    const live = state.sessionLiveTurn;
    if (!live || !live.active) {
      screenRefs.liveTurn.hidden = true;
      screenRefs.liveProgressBlock.hidden = true;
      screenRefs.liveReplyBody.hidden = true;
      screenRefs.thinkingRow.hidden = true;
      resetLiveTimer();
      return;
    }
    screenRefs.liveTurn.hidden = false;
    const progress = Array.isArray(live.progress) ? live.progress.map(String) : [];
    const errors = Array.isArray(live.progressErrors) ? live.progressErrors : [];
    const hasProgress = progress.length > 0;
    const latestError = hasProgress && Boolean(errors[progress.length - 1]);
    const showProgressBlock =
      progress.length >= 2 || (progress.length === 1 && latestError);
    screenRefs.liveProgressBlock.hidden = !showProgressBlock;
    screenRefs.thinkingRow.hidden = showProgressBlock;
    screenRefs.liveProgressBlock.className = `progress-details${latestError ? " has-error" : ""}`;
    screenRefs.liveProgressSummary.className = `progress-summary${latestError ? " has-error" : ""}`;
    if (hasProgress) {
      const signature = `${live.phase}\n${progress.length}\n${progress
        .map((text, index) => `${errors[index] ? "1" : "0"}:${text}`)
        .join("\n")}`;
      if (screenRefs.liveProgressSignature !== signature) {
        screenRefs.liveProgressSignature = signature;
        screenRefs.liveProgressLabel.textContent = liveProgressSummaryText(live);
        screenRefs.liveProgressCount.textContent = `${progress.length} 步`;
        replaceChildren(
          doc,
          screenRefs.liveProgressList,
          progress.map((text, index) => {
            let className = "progress-step-done";
            if (errors[index]) {
              className = "progress-error";
            } else if (index === progress.length - 1) {
              className = "progress-step-active";
            }
            return el(doc, "li", { class: className, text });
          }),
        );
      }
      const shouldOpen =
        live.userToggledProgress !== null ? Boolean(live.userToggledProgress) : false;
      if (screenRefs.liveProgressBlock.open !== shouldOpen) {
        screenRefs.liveProgressBlock.open = shouldOpen;
      }
      screenRefs.liveProgressProgrammaticOpen = shouldOpen;
    } else {
      if (screenRefs.liveProgressSignature !== "") {
        screenRefs.liveProgressSignature = "";
        screenRefs.liveProgressLabel.textContent = "执行过程";
        screenRefs.liveProgressCount.textContent = "0 步";
        replaceChildren(doc, screenRefs.liveProgressList, []);
      }
    }
    const reply = String(live.reply || "");
    if (reply.trim()) {
      screenRefs.liveReplyBody.hidden = false;
      if (screenRefs.liveReplySignature !== reply) {
        screenRefs.liveReplySignature = reply;
        screenRefs.liveReplyBody._mdSignature = reply;
        const markdownNode = renderMarkdown(doc, reply, markdownRenderOptions());
        markdownNode._mdSignature = reply;
        replaceChildren(
          doc,
          screenRefs.liveReplyBody,
          [markdownNode],
        );
      }
    } else {
      screenRefs.liveReplyBody.hidden = true;
      if (screenRefs.liveReplySignature !== "") {
        screenRefs.liveReplySignature = "";
        screenRefs.liveReplyBody._mdSignature = "";
        replaceChildren(doc, screenRefs.liveReplyBody, []);
      }
    }
    const thinkingStatus = liveThinkingStatusText(live);
    if (screenRefs.thinkingText.textContent !== thinkingStatus) {
      screenRefs.thinkingText.textContent = thinkingStatus;
    }
    syncLiveTimer(live);
  }

  function updateComposerControls() {
    if (!screenRefs || screenRefs.screen !== "session") {
      return;
    }
    const session = state.session || {};
    const locked = Boolean(session.awaitDesktop || session.attention === "await_desktop");
    const hasText = Boolean(String(state.composerText || "").trim());
    const rawState = String(session.state || "").toLowerCase();
    const caps = session.capabilities || state.capabilities || {};
    const liveActive = Boolean(state.sessionLiveTurn && state.sessionLiveTurn.active);
    const running = liveActive || rawState === "running" || rawState === "cancelling";
    const isCodex = state.sessionKind === "codex";
    const isAgy = state.sessionKind === "agy";
    const agyRunning = isAgy && running;
    const canStopCodex = isCodex && Boolean(caps.interrupt) && Boolean(session.activeTurnId);
    const canStopAgy = agyRunning && Boolean(caps.interrupt);
    const composerInputDisabled = locked || agyRunning;
    screenRefs.composerInput.disabled = composerInputDisabled;
    screenRefs.composerInput.placeholder = locked
      ? "等待桌面端处理，输入已锁定"
      : agyRunning
        ? caps.interrupt
          ? "任务运行中，点击右侧停止"
          : "任务运行中，请稍后"
        : "输入消息…";
    screenRefs.composer.className = `composer${composerInputDisabled ? " is-locked" : ""}`;
    let mode = "send";
    if (isCodex && running && hasText) {
      mode = "steer";
    } else if (isCodex && running && canStopCodex) {
      mode = "stop";
    } else if (isAgy && running) {
      mode = canStopAgy ? "stop" : "send";
    }
    let action = "send";
    let label = state.composerBusy ? "发送中" : "发送";
    let icon = "arrow-up";
    let className = state.composerBusy ? "composer-send busy" : "composer-send";
    let disabled = locked || state.composerBusy || !hasText;
    if (mode === "stop") {
      action = "interrupt";
      label = state.interruptBusy ? "正在停止" : "停止";
      icon = "stop";
      className = `composer-send is-stop${state.interruptBusy ? " is-busy" : ""}`;
      disabled = !(canStopCodex || canStopAgy) || state.interruptBusy;
    } else if (mode === "steer") {
      label = state.composerBusy ? "发送中" : "Steer";
      icon = "steer";
      className = `composer-send is-steer${state.composerBusy ? " busy" : ""}`;
    } else if (agyRunning) {
      disabled = true;
    }
    screenRefs.sendButton.disabled = disabled;
    screenRefs.sendButton.setAttribute("data-action", action);
    screenRefs.sendButton.setAttribute("aria-label", label);
    screenRefs.sendButton.className = className;
    if (screenRefs.sendIconName !== icon && screenRefs.sendIconWrap) {
      screenRefs.sendIconName = icon;
      replaceChildren(doc, screenRefs.sendIconWrap, [svgIcon(doc, icon, { size: 18 })]);
    }
    if (screenRefs.sendIconWrap) {
      screenRefs.sendIconWrap.hidden = Boolean(state.composerBusy);
    }
    if (screenRefs.sendSpinner) {
      screenRefs.sendSpinner.hidden = !state.composerBusy;
    }
  }

  function clearScrollRevealTimer() {
    if (scrollBottomRevealTimer !== null) {
      scheduler.clearTimeout(scrollBottomRevealTimer);
      scrollBottomRevealTimer = null;
    }
  }

  function clearProgrammaticScrollTimer() {
    if (programmaticScrollTimer !== null) {
      scheduler.clearTimeout(programmaticScrollTimer);
      programmaticScrollTimer = null;
    }
  }

  function clearScrollFollowTimers() {
    clearScrollRevealTimer();
    clearProgrammaticScrollTimer();
  }

  function hideScrollBottomButton() {
    clearScrollRevealTimer();
    if (screenRefs && screenRefs.scrollBottomButton) {
      screenRefs.scrollBottomButton.hidden = true;
    }
  }

  function setFollowMode(mode) {
    followMode = mode === "released" ? "released" : "following";
    state.scrollFollowMode = followMode;
    if (followMode === "following") {
      hideScrollBottomButton();
    }
  }

  function resetScrollFollowState() {
    clearScrollFollowTimers();
    programmaticScrollHold = false;
    lastUserScrollIntentAt = 0;
    setFollowMode("following");
  }

  function scrollViewportMetrics() {
    const stream = screenRefs && screenRefs.stream;
    if (stream) {
      return {
        scrollHeight: Number(stream.scrollHeight) || 0,
        clientHeight: Number(stream.clientHeight) || 0,
        scrollTop: Number(stream.scrollTop) || 0,
      };
    }
    const docEl = doc && doc.documentElement;
    const body = doc && doc.body;
    const scrollHeight = Math.max(
      Number(docEl && docEl.scrollHeight) || 0,
      Number(body && body.scrollHeight) || 0,
    );
    const clientHeight =
      Number(docEl && docEl.clientHeight) || Number(win && win.innerHeight) || 0;
    const scrollTop =
      Number(win && win.scrollY) ||
      Number(docEl && docEl.scrollTop) ||
      Number(body && body.scrollTop) ||
      0;
    return { scrollHeight, clientHeight, scrollTop };
  }

  function distanceFromBottom() {
    const { scrollHeight, clientHeight, scrollTop } = scrollViewportMetrics();
    return Math.max(0, scrollHeight - clientHeight - scrollTop);
  }

  function scrollChatToBottom(behavior = "auto") {
    const stream = screenRefs && screenRefs.stream;
    if (stream) {
      const top = Math.max(
        0,
        (Number(stream.scrollHeight) || 0) - (Number(stream.clientHeight) || 0),
      );
      programmaticScrollHold = true;
      clearProgrammaticScrollTimer();
      programmaticScrollTimer = scheduler.setTimeout(() => {
        programmaticScrollTimer = null;
        programmaticScrollHold = false;
      }, 0);
      if (behavior === "smooth" && typeof stream.scrollTo === "function") {
        try {
          stream.scrollTo({ top, behavior });
          return;
        } catch {
          try {
            stream.scrollTo(0, top);
            return;
          } catch {
            // 回退到直接设置滚动位置。
          }
        }
      }
      stream.scrollTop = top;
      return;
    }
    const { scrollHeight, clientHeight } = scrollViewportMetrics();
    const top = Math.max(0, scrollHeight - clientHeight);
    if (win && typeof win.scrollTo === "function") {
      try {
        win.scrollTo({ top, behavior });
        return;
      } catch {
        try {
          win.scrollTo(0, top);
          return;
        } catch {
          // 回退到直接设置滚动位置。
        }
      }
    }
    const docEl = doc && doc.documentElement;
    if (docEl) {
      docEl.scrollTop = top;
    }
  }

  function scrollBottomLabelText() {
    const session = state.session || {};
    const attention = String(session.attention || "").toLowerCase();
    const running =
      Boolean(state.sessionLiveTurn && state.sessionLiveTurn.active) ||
      ["running", "cancelling"].includes(String(session.state || "").toLowerCase());
    if (attention && attention !== "none") {
      return "待确认";
    }
    if (running) {
      return "回到底部 · 运行中";
    }
    return "回到底部";
  }

  function updateScrollBottomLabel() {
    if (screenRefs && screenRefs.scrollBottomLabel) {
      const label = scrollBottomLabelText();
      if (screenRefs.scrollBottomLabel.textContent !== label) {
        screenRefs.scrollBottomLabel.textContent = label;
      }
    }
  }

  function revealScrollBottomButton() {
    if (
      !screenRefs ||
      screenRefs.screen !== "session" ||
      !screenRefs.scrollBottomButton ||
      followMode !== "released" ||
      distanceFromBottom() <= 40
    ) {
      return;
    }
    updateScrollBottomLabel();
    screenRefs.scrollBottomButton.hidden = false;
  }

  function scheduleScrollBottomReveal() {
    if (!screenRefs || !screenRefs.scrollBottomButton) {
      return;
    }
    if (!screenRefs.scrollBottomButton.hidden) {
      updateScrollBottomLabel();
      return;
    }
    if (scrollBottomRevealTimer !== null) {
      return;
    }
    scrollBottomRevealTimer = scheduler.setTimeout(() => {
      scrollBottomRevealTimer = null;
      if (disposed || state.screen !== "session" || followMode !== "released") {
        return;
      }
      if (distanceFromBottom() > 40) {
        revealScrollBottomButton();
      }
    }, 150);
  }

  function updateScrollBottomButton() {
    if (!screenRefs || !screenRefs.scrollBottomButton) {
      return;
    }
    updateScrollBottomLabel();
    const distance = distanceFromBottom();
    if (followMode === "following" || distance <= 40) {
      hideScrollBottomButton();
      return;
    }
    if (screenRefs.scrollBottomButton.hidden) {
      scheduleScrollBottomReveal();
    }
  }

  function applyScrollFollowState() {
    if (disposed || state.screen !== "session") {
      return;
    }
    const distance = distanceFromBottom();
    if (distance <= 40) {
      setFollowMode("following");
      hideScrollBottomButton();
      return;
    }
    if (followMode === "following") {
      if (Date.now() - lastUserScrollIntentAt < 800) {
        setFollowMode("released");
        scheduleScrollBottomReveal();
      } else {
        hideScrollBottomButton();
      }
      return;
    }
    scheduleScrollBottomReveal();
  }

  function handleStreamScroll() {
    if (disposed || state.screen !== "session") {
      return;
    }
    if (programmaticScrollHold) {
      if (followMode === "following") {
        hideScrollBottomButton();
      }
      return;
    }
    applyScrollFollowState();
  }

  function handleStreamUserIntent(event) {
    if (disposed || state.screen !== "session") {
      return;
    }
    if (programmaticScrollHold) {
      clearProgrammaticScrollTimer();
      programmaticScrollHold = false;
    }
    if (
      event &&
      event.type === "wheel" &&
      typeof event.deltaY === "number" &&
      event.deltaY >= 0
    ) {
      lastUserScrollIntentAt = 0;
      return;
    }
    lastUserScrollIntentAt = Date.now();
  }

  function attachSessionScrollListener() {
    const stream = screenRefs && screenRefs.stream;
    if (
      sessionScrollAttached ||
      disposed ||
      !stream ||
      typeof stream.addEventListener !== "function"
    ) {
      return;
    }
    sessionScrollTarget = stream;
    sessionScrollHandlers = {
      touchmove: handleStreamUserIntent,
      wheel: handleStreamUserIntent,
      scroll: handleStreamScroll,
    };
    for (const [type, handler] of Object.entries(sessionScrollHandlers)) {
      stream.addEventListener(type, handler, { passive: true });
    }
    sessionScrollAttached = true;
  }

  function detachSessionScrollListener() {
    if (sessionScrollAttached && sessionScrollTarget) {
      const handlers = sessionScrollHandlers || {};
      for (const [type, handler] of Object.entries(handlers)) {
        if (typeof sessionScrollTarget.removeEventListener === "function") {
          sessionScrollTarget.removeEventListener(type, handler);
        }
      }
    }
    sessionScrollAttached = false;
    sessionScrollTarget = null;
    sessionScrollHandlers = null;
    clearScrollFollowTimers();
    programmaticScrollHold = false;
    lastUserScrollIntentAt = 0;
  }

  function updateSessionUI() {
    if (!screenRefs || screenRefs.screen !== "session") {
      return;
    }
    const session = state.session || {};
    const title = session.title || "会话接管";
    const metaParts = [sessionKindLabel(state.sessionKind)];
    const workspaceShort = shortProjectName(
      session.workspace || session.project || session.repoRoot || session.cwd || "",
    );
    if (workspaceShort) {
      metaParts.push(workspaceShort);
    }
    screenRefs.title.textContent = title;
    screenRefs.meta.textContent = metaParts.join(" · ");
    const stateText = sessionStateLabel(session.state, session.attention, session.awaitDesktop);
    const rawState = String(session.state || "").toLowerCase();
    const attention = String(session.attention || "").toLowerCase();
    const showStateBadge =
      Boolean(attention && attention !== "none") ||
      Boolean(session.awaitDesktop) ||
      ["running", "cancelling", "failed", "unavailable"].includes(rawState);
    screenRefs.stateBadge.textContent = stateText;
    screenRefs.stateBadge.className = `badge ${inboxBadgeClass({
      state: session.state,
      attention: session.awaitDesktop ? "await_desktop" : session.attention,
    })}`;
    screenRefs.stateBadge.hidden = !showStateBadge;
    if (
      (state.sessionKind === "antigravity" || state.sessionKind === "agy") &&
      state.features.aiRuns
    ) {
      let label = "协作";
      if (state.agRuns.loading) {
        label = "协作 …";
      } else if (state.agRuns.loaded) {
        label = `协作 ${state.agRuns.count}`;
      } else if (state.agRuns.error) {
        label = "协作 重试";
      }
      const capsule = el(doc, "button", {
        class: "capsule",
        attrs: { type: "button", "data-action": "ag-runs", "aria-label": "关联协作" },
        on: { click: () => openAgDrawer() },
      });
      if (state.agRuns.activeCount > 0) {
        capsule.appendChild(el(doc, "span", { class: "pulse-dot" }));
      }
      capsule.appendChild(el(doc, "span", { text: label }));
      replaceChildren(doc, screenRefs.related, [capsule]);
      screenRefs.related.hidden = false;
    } else {
      replaceChildren(doc, screenRefs.related, []);
      screenRefs.related.hidden = true;
    }

    const locked = Boolean(session.awaitDesktop || session.attention === "await_desktop");
    screenRefs.awaitBanner.hidden = !locked;
    const warnings = [state.sessionSyncWarning, state.sessionStreamWarning].filter(Boolean);
    if (warnings.length > 0) {
      screenRefs.syncWarning.textContent = warnings.join(" · ");
      screenRefs.syncWarning.hidden = false;
    } else {
      screenRefs.syncWarning.hidden = true;
    }
    screenRefs.noticeText.textContent = state.sessionNotice || "";
    screenRefs.noticeBanner.hidden = !state.sessionNotice;
    screenRefs.errorBanner.textContent = state.sessionError || "";
    screenRefs.errorBanner.hidden = !state.sessionError;

    updateChatFeed();
    updateLiveTurnUI();
    updateComposerControls();
    updateScrollBottomButton();
    if (
      refs.dialogs &&
      refs.dialogs.menu &&
      refs.dialogs.menu.dialog &&
      refs.dialogs.menu.dialog.open
    ) {
      renderMenuAgyConfig();
    }
  }

  function approvalOptionMeta(option) {
    const raw = [option && option.kind, option && option.id, option && option.label]
      .filter(Boolean)
      .join(" ")
      .toLowerCase();
    if (/(reject|decline|deny|cancel|拒绝|取消|不同意)/.test(raw)) {
      return { tone: "danger", rank: 2 };
    }
    if (/(allow_session|always|remember|始终|总是|记住|会话内)/.test(raw)) {
      return { tone: "secondary", rank: 1 };
    }
    if (/(allow_once|accept|approve|允许|同意|确认)/.test(raw)) {
      return { tone: "primary", rank: 0 };
    }
    return { tone: "secondary", rank: 1 };
  }

  function createInteractionCard(interaction) {
    const interactionId = String(interaction.id || "");
    const busy = Boolean(
      (state.interactionBusyIds && state.interactionBusyIds[interactionId]) ||
        state.interactionBusyId === interactionId,
    );
    const card = el(doc, "div", {
      class: "interaction-card",
      attrs: { "data-interaction-id": interactionId, "data-kind": interaction.kind || "" },
    });
    const header = el(doc, "div", { class: "interaction-header" });
    header.appendChild(el(doc, "span", { text: `${interactionKindLabel(interaction.kind)}请求` }));
    if (interaction.kind === "approval") {
      header.appendChild(el(doc, "span", { class: "badge pending", text: "待确认" }));
    }
    card.appendChild(header);
    if (interaction.prompt) {
      card.appendChild(el(doc, "div", { class: "interaction-prompt", text: interaction.prompt }));
    }
    const errorText = state.interactionErrors[interactionId] || "";
    const errorBanner = el(doc, "div", {
      class: "error-banner",
      text: errorText,
      props: { hidden: !errorText },
    });
    card.appendChild(errorBanner);
    if (interaction.kind === "approval") {
      const optionsWrap = el(doc, "div", { class: "interaction-options" });
      const options = Array.isArray(interaction.options) ? interaction.options : [];
      const rankedOptions = options
        .map((option, index) => ({
          option,
          index,
          ...approvalOptionMeta(option),
        }))
        .sort((left, right) => left.rank - right.rank || left.index - right.index);
      for (const entry of rankedOptions) {
        const { option, tone } = entry;
        const optionId = String((option && option.id) || "");
        optionsWrap.appendChild(
          el(doc, "button", {
            class: `approval-option ${tone}`,
            text: (option && option.label) || optionId,
            attrs: { type: "button" },
            props: { disabled: busy },
            on: {
              click: () => void submitInteraction(interactionId, { optionId }),
            },
          }),
        );
      }
      if (options.length === 0) {
        optionsWrap.appendChild(el(doc, "p", { class: "empty-hint", text: "审批没有可用选项" }));
      }
      card.appendChild(optionsWrap);
      return card;
    }
    if (interaction.kind === "user_input") {
      const selections = state.interactionSelections[interactionId] || {};
      const questions = Array.isArray(interaction.questions) ? interaction.questions : [];
      const controls = [];
      for (const question of questions) {
        const questionId = String((question && question.id) || "");
        const block = el(doc, "div", { class: "question-block" });
        const titleText = question && question.prompt
          ? question.header
            ? `${question.header}：${question.prompt}`
            : question.prompt
          : questionId;
        block.appendChild(el(doc, "div", { class: "question-title", text: titleText }));
        const options = Array.isArray(question && question.options) ? question.options : [];
        if (options.length > 0) {
          const inputs = [];
          for (const option of options) {
            const optionId = String((option && option.id) || option.label || "");
            const label = el(doc, "label", { class: "question-option" });
            const input = el(doc, "input", {
              props: {
                type: "radio",
                name: `q_${interactionId}_${questionId}`,
                value: optionId,
                checked: selections[questionId] === optionId,
                disabled: busy,
              },
            });
            input.addEventListener("change", (event) => {
              if (event && event.target && event.target.checked) {
                state.interactionSelections[interactionId] = {
                  ...(state.interactionSelections[interactionId] || {}),
                  [questionId]: optionId,
                };
              }
            });
            inputs.push(input);
            label.appendChild(input);
            label.appendChild(el(doc, "span", { text: (option && option.label) || optionId }));
            block.appendChild(label);
          }
          controls.push({
            questionId,
            getValue: () => {
              const checked = inputs.find((input) => input.checked);
              return checked ? String(checked.value || "") : String(selections[questionId] || "");
            },
          });
        } else {
          const input = el(doc, "input", {
            class: "question-input",
            props: {
              type: "text",
              value: String(selections[questionId] || ""),
              placeholder: "输入回答",
              disabled: busy,
            },
          });
          input.addEventListener("input", (event) => {
            state.interactionSelections[interactionId] = {
              ...(state.interactionSelections[interactionId] || {}),
              [questionId]: String((event && event.target && event.target.value) || ""),
            };
          });
          block.appendChild(input);
          controls.push({
            questionId,
            getValue: () => String(input.value || "").trim(),
          });
        }
        card.appendChild(block);
      }
      const submit = el(doc, "button", {
        class: "interaction-submit",
        text: busy ? "提交中…" : "提交回答",
        attrs: { type: "button" },
        props: { disabled: busy },
        on: {
          click: () => {
            const answers = {};
            for (const control of controls) {
              const value = control.getValue();
              if (!value) {
                state.interactionErrors[interactionId] = "请回答所有问题";
                updateInteractionsUI();
                return;
              }
              answers[control.questionId] = [value];
            }
            void submitInteraction(interactionId, { answers });
          },
        },
      });
      card.appendChild(submit);
      return card;
    }
    return card;
  }

  function updateInteractionsUI() {
    if (!screenRefs || screenRefs.screen !== "session") {
      return;
    }
    const interactions = Array.isArray(state.sessionInteractions) ? state.sessionInteractions : [];
    replaceChildren(
      doc,
      screenRefs.interactionsArea,
      interactions.map((interaction) => createInteractionCard(interaction)),
    );
  }

  function pruneInteractionState(interactions) {
    const alive = new Set((interactions || []).map((interaction) => String(interaction.id || "")));
    for (const interactionId of Object.keys(state.interactionSelections)) {
      if (!alive.has(interactionId)) {
        delete state.interactionSelections[interactionId];
      }
    }
    for (const interactionId of Object.keys(state.interactionErrors)) {
      if (!alive.has(interactionId)) {
        delete state.interactionErrors[interactionId];
      }
    }
    if (state.interactionBusyId && !alive.has(state.interactionBusyId)) {
      state.interactionBusyId = "";
    }
    if (state.interactionBusyIds && typeof state.interactionBusyIds === "object") {
      for (const interactionId of Object.keys(state.interactionBusyIds)) {
        if (!alive.has(interactionId)) {
          delete state.interactionBusyIds[interactionId];
        }
      }
    }
  }

  async function submitInteraction(interactionId, payload) {
    if (
      !state.session ||
      (state.interactionBusyIds && state.interactionBusyIds[interactionId])
    ) {
      return;
    }
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const kind = state.sessionKind;
    const id = state.sessionId;
    state.interactionBusyIds = {
      ...(state.interactionBusyIds || {}),
      [interactionId]: true,
    };
    state.interactionBusyId = interactionId;
    delete state.interactionErrors[interactionId];
    updateInteractionsUI();
    const controller = new AbortController();
    sessionControllers.add(controller);
    const clearBusy = () => {
      if (state.interactionBusyIds && state.interactionBusyIds[interactionId]) {
        const next = { ...state.interactionBusyIds };
        delete next[interactionId];
        state.interactionBusyIds = next;
      }
      if (state.interactionBusyId === interactionId) {
        const remaining = Object.keys(state.interactionBusyIds || {});
        state.interactionBusyId = remaining.length > 0 ? remaining[0] : "";
      }
    };
    try {
      await client.request(
        `/mobile/v1/sessions/${encodeURIComponent(kind)}/${encodeURIComponent(id)}/interactions/${encodeURIComponent(interactionId)}`,
        { method: "POST", body: payload, signal: controller.signal },
      );
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      clearBusy();
      state.sessionInteractions = state.sessionInteractions.filter(
        (interaction) => String(interaction.id || "") !== interactionId,
      );
      pruneInteractionState(state.sessionInteractions);
      if (state.session) {
        state.session.attention = recomputeSessionAttention(state.session);
      }
      updateInteractionsUI();
      updateSessionUI();
    } catch (error) {
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      clearBusy();
      if (!state.sessionInteractions.some((interaction) => String(interaction.id || "") === interactionId)) {
        pruneInteractionState(state.sessionInteractions);
        if (state.session) {
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateInteractionsUI();
        updateSessionUI();
        return;
      }
      if (error && error.status === 409 && (error.code === "interaction_resolved" || error.code === "turn_changed")) {
        state.sessionInteractions = state.sessionInteractions.filter(
          (interaction) => String(interaction.id || "") !== interactionId,
        );
        pruneInteractionState(state.sessionInteractions);
        if (state.session) {
          state.session.attention = recomputeSessionAttention(state.session);
        }
      } else if (!(error && error.status === 401)) {
        state.interactionErrors[interactionId] = mapApiError(error);
      }
      updateInteractionsUI();
      updateSessionUI();
    } finally {
      if (gen === sessionGeneration && state.sessionKey === key) {
        clearBusy();
      }
      sessionControllers.delete(controller);
    }
  }

  function createClientMessageId() {
    const cryptoObj = (win && win.crypto) || globalThis.crypto;
    if (cryptoObj && typeof cryptoObj.randomUUID === "function") {
      return cryptoObj.randomUUID();
    }
    return `m-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  }

  async function sendMessage() {
    if (!state.session || state.composerBusy) {
      return;
    }
    if (Date.now() < Number(state.stopGuardUntil || 0)) {
      return;
    }
    const session = state.session;
    const locked = Boolean(session.awaitDesktop || session.attention === "await_desktop");
    if (locked) {
      return;
    }
    const textarea = screenRefs && screenRefs.composerInput;
    const rawValue = textarea ? String(textarea.value || "") : String(state.composerText || "");
    const text = rawValue.trim();
    if (!text) {
      return;
    }
    state.composerText = rawValue;
    state.composerBusy = true;
    state.sessionError = "";
    state.sessionNotice = "";
    updateSessionUI();
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const kind = state.sessionKind;
    const id = state.sessionId;
    const clientMessageId = createClientMessageId();
    const controller = new AbortController();
    sessionControllers.add(controller);
    try {
      const res = await client.request(
        `/mobile/v1/sessions/${encodeURIComponent(kind)}/${encodeURIComponent(id)}/messages`,
        { method: "POST", body: { text, clientMessageId }, signal: controller.signal },
      );
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      state.composerBusy = false;
      state.sessionSentMessages = [...state.sessionSentMessages, text].slice(-10);
      state.composerText = "";
      if (textarea) {
        textarea.value = "";
        autoGrowTextarea(textarea);
      }
      const isSteer =
        state.sessionKind === "codex" &&
        state.sessionLiveTurn &&
        state.sessionLiveTurn.active;
      const existingMessages = Array.isArray(state.sessionMessages) ? state.sessionMessages : [];
      let lastAssistant = null;
      for (let index = existingMessages.length - 1; index >= 0; index -= 1) {
        const message = existingMessages[index];
        if (message && message.role === "assistant") {
          lastAssistant = message;
          break;
        }
      }
      const responseTurnId = String((res && res.turnId) || "");
      const anchorAssistantText = lastAssistant ? String(lastAssistant.text || "") : "";
      const anchorAssistantKey = lastAssistant ? String(lastAssistant.key || "") : "";
      const anchorAssistantId = lastAssistant ? String(lastAssistant.id || "") : "";
      const anchorCount = existingMessages.length;
      const sendSeq = ++localSendSeq;
      const userMessage = {
        key: `local-${clientMessageId}`,
        role: "user",
        text,
        local: true,
        turnId: responseTurnId || (isSteer ? String(state.sessionLiveTurn.turnId || "") : ""),
        anchorAssistantText,
        anchorAssistantKey,
        anchorAssistantId,
        anchorCount,
        sendSeq,
        linked: false,
      };
      const preexistingAgyUserIndex =
        state.sessionKind === "agy" && !isSteer
          ? state.sessionMessages.findIndex(
              (message) =>
                message &&
                message.role === "user" &&
                String(message.text || "").trim() === text &&
                (!responseTurnId ||
                  !message.turnId ||
                  String(message.turnId) === responseTurnId),
            )
          : -1;
      if (preexistingAgyUserIndex >= 0) {
        const existing = state.sessionMessages[preexistingAgyUserIndex];
        const mergedUser = {
          ...existing,
          ...userMessage,
          key: existing.key || userMessage.key,
          turnId: existing.turnId || responseTurnId,
        };
        state.sessionMessages = state.sessionMessages.map((message, index) =>
          index === preexistingAgyUserIndex ? mergedUser : message,
        );
        if (state.sessionLiveTurn && state.sessionLiveTurn.active) {
          state.sessionLiveTurn.userKey = mergedUser.key;
          state.sessionLiveTurn.userText = text;
          if (responseTurnId) {
            state.sessionLiveTurn.turnId = responseTurnId;
          }
        } else {
          state.sessionLiveTurn = createLiveTurn({
            turnId: responseTurnId,
            phase: "accepted",
            userKey: mergedUser.key,
            userText: text,
            anchorAssistantText,
            anchorAssistantKey,
            anchorAssistantId,
            anchorCount,
            sendSeq,
          });
          state.sessionProgress = [];
          state.sessionProgressErrors = [];
          state.sessionReply = "";
        }
      } else if (isSteer) {
        state.sessionMessages = [...state.sessionMessages, userMessage];
        const live = state.sessionLiveTurn;
        const hint = "已发送补充指令";
        live.progress = [...(Array.isArray(live.progress) ? live.progress : []), hint];
        live.progressErrors = [
          ...(Array.isArray(live.progressErrors) ? live.progressErrors : []),
          false,
        ];
        state.sessionProgress = [...live.progress];
        state.sessionProgressErrors = [...live.progressErrors];
      } else {
        state.sessionMessages = [...state.sessionMessages, userMessage];
        state.sessionLiveTurn = createLiveTurn({
          turnId: responseTurnId,
          phase: "accepted",
          userKey: userMessage.key,
          userText: text,
          anchorAssistantText,
          anchorAssistantKey,
          anchorAssistantId,
          anchorCount,
          sendSeq,
        });
        state.sessionProgress = [];
        state.sessionProgressErrors = [];
        state.sessionReply = "";
      }
      setFollowMode("following");
      updateSessionUI();
      scrollChatToBottom("smooth");
      updateScrollBottomButton();
    } catch (error) {
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      state.composerBusy = false;
      if (error && error.status === 409 && error.code === "delivery_unknown") {
        state.sessionNotice = "结果未确认，不自动重发。请刷新会话确认状态。";
      } else if (!(error && error.status === 401)) {
        state.sessionError = mapApiError(error);
      }
      updateSessionUI();
    } finally {
      sessionControllers.delete(controller);
    }
  }

  async function refreshCurrentSession() {
    if (!state.session || state.screen !== "session") {
      return;
    }
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const kind = state.sessionKind;
    const id = state.sessionId;
    state.sessionError = "";
    state.sessionNotice = "";
    updateSessionUI();
    const controller = new AbortController();
    sessionControllers.add(controller);
    try {
      const snapshot = await client.request(
        `/mobile/v1/sessions/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`,
        { signal: controller.signal },
      );
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      applySessionSnapshot(snapshot);
    } catch (error) {
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      if (!(error && error.status === 401)) {
        state.sessionError = mapApiError(error);
        updateSessionUI();
      }
    } finally {
      sessionControllers.delete(controller);
    }
  }

  function renderInterruptDialog() {
    const dialogRefs = refs.dialogs && refs.dialogs.interrupt;
    if (!dialogRefs) {
      return;
    }
    dialogRefs.error.textContent = state.confirmInterrupt.error || "";
    dialogRefs.error.hidden = !state.confirmInterrupt.error;
    dialogRefs.confirmButton.disabled = state.confirmInterrupt.busy;
    dialogRefs.confirmButton.textContent = state.confirmInterrupt.busy ? "停止中…" : "确认停止";
  }

  function openInterruptDialog() {
    if (!interactionCanInterrupt(state.session)) {
      return;
    }
    if (state.sessionKind === "agy") {
      void performAgyInterrupt();
      return;
    }
    state.confirmInterrupt = { open: true, busy: false, error: "" };
    renderInterruptDialog();
    showDialog(refs.dialogs.interrupt.dialog);
  }

  async function performAgyInterrupt() {
    const session = state.session;
    if (!session || state.interruptBusy || !interactionCanInterrupt(session)) {
      return;
    }
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const id = state.sessionId;
    if (!id) {
      return;
    }
    state.interruptBusy = true;
    state.sessionError = "";
    updateSessionUI();
    const controller = new AbortController();
    sessionControllers.add(controller);
    try {
      await client.request(`/mobile/v1/sessions/agy/${encodeURIComponent(id)}/interrupt`, {
        method: "POST",
        body: { expectedSessionId: id },
        signal: controller.signal,
      });
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      if (state.session) {
        state.session.state = "cancelling";
      }
      if (state.sessionLiveTurn && state.sessionLiveTurn.active) {
        state.sessionLiveTurn.phase = "cancelling";
      }
      updateSessionUI();
    } catch (error) {
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      state.interruptBusy = false;
      if (!(error && error.status === 401)) {
        state.sessionError =
          error && error.code === "turn_changed"
            ? "当前任务已变化，请刷新会话"
            : mapApiError(error);
      }
      updateSessionUI();
    } finally {
      sessionControllers.delete(controller);
    }
  }

  function handleInterruptDialogClosed() {
    state.confirmInterrupt.open = false;
    state.confirmInterrupt.busy = false;
    state.confirmInterrupt.error = "";
    if (state.screen === "session" && screenRefs && screenRefs.screen === "session") {
      updateSessionUI();
    }
  }

  async function confirmInterrupt() {
    const session = state.session;
    if (!session || state.confirmInterrupt.busy || !interactionCanInterrupt(session)) {
      return;
    }
    const turnId = String(session.activeTurnId || "");
    if (!turnId) {
      return;
    }
    const gen = sessionGeneration;
    const key = state.sessionKey;
    const id = state.sessionId;
    state.confirmInterrupt.busy = true;
    state.confirmInterrupt.error = "";
    state.interruptBusy = true;
    renderInterruptDialog();
    updateSessionUI();
    const controller = new AbortController();
    sessionControllers.add(controller);
    try {
      await client.request(`/mobile/v1/sessions/codex/${encodeURIComponent(id)}/interrupt`, {
        method: "POST",
        body: { expectedTurnId: turnId },
        signal: controller.signal,
      });
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      state.confirmInterrupt.busy = false;
      closeDialog(refs.dialogs.interrupt.dialog);
      updateSessionUI();
    } catch (error) {
      if (controller.signal.aborted || gen !== sessionGeneration || state.sessionKey !== key) {
        return;
      }
      state.confirmInterrupt.busy = false;
      state.interruptBusy = false;
      if (error && error.status === 409 && error.code === "turn_changed") {
        state.confirmInterrupt.error = "活动 turn 已变化，请刷新会话后重试";
      } else if (!(error && error.status === 401)) {
        state.confirmInterrupt.error = mapApiError(error);
      }
      renderInterruptDialog();
      updateSessionUI();
    } finally {
      sessionControllers.delete(controller);
    }
  }

  function resetSessionState() {
    abortAgRuns();
    state.session = null;
    state.sessionProgress = [];
    state.sessionProgressErrors = [];
    state.sessionReply = "";
    state.sessionMessages = [];
    state.sessionLiveTurn = null;
    state.sessionInteractions = [];
    state.sessionError = "";
    state.sessionNotice = "";
    state.sessionSyncWarning = "";
    state.sessionStreamWarning = "";
    state.composerText = "";
    state.stopGuardUntil = 0;
    state.scrollFollowMode = "following";
    state.sessionSentMessages = [];
    state.composerBusy = false;
    state.interactionBusyId = "";
    state.interactionBusyIds = {};
    state.interactionSelections = {};
    state.interactionErrors = {};
    state.interruptBusy = false;
    state.agyNewSession = initialAgyNewSessionState();
    state.agyConfig = initialAgyConfigState();
    state.agRuns = {
      loaded: false,
      loading: false,
      loadedFor: "",
      error: "",
      runs: [],
      activeCount: 0,
      count: 0,
    };
    state.agDrawer = {
      open: false,
      expanded: false,
      tab: "activity",
      selectedKey: "",
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
    state.confirmInterrupt = { open: false, busy: false, error: "" };
    expandedUserMessages.clear();
    resetLiveTimer();
    lastCompositionEndAt = 0;
    resetScrollFollowState();
    sessionFirstSnapshot = true;
    localSendSeq = 0;
  }

  function applySessionSnapshot(snapshot) {
    const data = snapshot && typeof snapshot === "object" ? snapshot : {};
    const interactions = Array.isArray(data.interactions) ? data.interactions : [];
    const previousSessionState = String(
      (state.session && state.session.state) || "",
    ).toLowerCase();
    const wasInterruptingSnapshot =
      state.interruptBusy || previousSessionState === "cancelling";
    state.session = {
      ...data,
      capabilities: normalizeCapabilities(data.capabilities),
      awaitDesktop: Boolean(data.awaitDesktop || data.attention === "await_desktop"),
    };
    const snapshotMessages = Array.isArray(data.messages) ? data.messages : [];
    let nextMessages = [];
    if (snapshotMessages.length > 0) {
      nextMessages = snapshotMessages
        .map((message, index) => normalizeSessionMessage(message, index))
        .filter(Boolean);
    } else if (typeof data.latestReply === "string" && data.latestReply.trim()) {
      nextMessages = [
        {
          key: "snapshot-latest-reply",
          role: "assistant",
          text: data.latestReply,
          turnId: "",
          progress: [],
          progressErrors: [],
        },
      ];
    }
    const previousMessages = Array.isArray(state.sessionMessages) ? state.sessionMessages : [];
    const pendingLocalUsers = previousMessages.filter(
      (message) => message && message.local && message.role === "user",
    );
    if (pendingLocalUsers.length > 0) {
      const counts = new Map();
      for (const message of nextMessages) {
        if (message.role !== "user") {
          continue;
        }
        const key = String(message.text || "");
        counts.set(key, (counts.get(key) || 0) + 1);
      }
      const unmatched = [];
      for (const message of pendingLocalUsers) {
        const key = String(message.text || "");
        const count = counts.get(key) || 0;
        if (count > 0) {
          counts.set(key, count - 1);
          continue;
        }
        unmatched.push(message);
      }
      unmatched.sort(
        (left, right) => Number(left.sendSeq || 0) - Number(right.sendSeq || 0),
      );
      for (const local of unmatched) {
        const sameTurnIndex = findAssistantIndexByTurnId(nextMessages, local.turnId);
        let insertIndex = sameTurnIndex;
        let confirmed = sameTurnIndex >= 0;
        if (insertIndex < 0) {
          insertIndex = findNewAssistantIndexForLocal(
            nextMessages,
            local,
            snapshotMessages.length > 0,
            data.latestReply,
          );
          if (insertIndex >= 0) {
            confirmed = true;
          }
        }
        const candidate = confirmed ? { ...local, linked: true } : local;
        if (insertIndex >= 0) {
          nextMessages = [
            ...nextMessages.slice(0, insertIndex),
            candidate,
            ...nextMessages.slice(insertIndex),
          ];
        } else {
          nextMessages = [...nextMessages, candidate];
        }
      }
    }
    state.sessionMessages = nextMessages;
    const normalizedSnapshotProgress = normalizeProgressEntries(
      Array.isArray(data.progress) ? data.progress.map(String) : [],
      Array.isArray(data.progressErrors) ? data.progressErrors : [],
    );
    state.sessionProgress = normalizedSnapshotProgress.map((entry) => entry.text);
    state.sessionProgressErrors = normalizedSnapshotProgress.map((entry) => entry.error);
    if (typeof data.latestReply === "string") {
      state.sessionReply = data.latestReply;
    } else {
      const lastAssistant = [...nextMessages]
        .reverse()
        .find((message) => message.role === "assistant" && String(message.text || "").trim());
      state.sessionReply = lastAssistant ? lastAssistant.text : "";
    }
    const snapshotState = String(state.session.state || "").toLowerCase();
    const activeSnapshot = snapshotState === "running" || snapshotState === "cancelling";
    if (wasInterruptingSnapshot && !activeSnapshot) {
      state.stopGuardUntil = Date.now() + 500;
    }
    const previousLive = state.sessionLiveTurn;
    if (activeSnapshot) {
      const phase = snapshotState === "cancelling" ? "cancelling" : "running";
      if (previousLive && previousLive.active) {
        previousLive.phase = phase;
        if (data.activeTurnId) {
          previousLive.turnId = String(data.activeTurnId);
          if (previousLive.userKey) {
            updateLocalUserMessage(previousLive.userKey, {
              turnId: String(data.activeTurnId),
            });
          }
        }
        if (state.sessionProgress.length > 0 || !Array.isArray(previousLive.progress)) {
          previousLive.progress = [...state.sessionProgress];
          previousLive.progressErrors = [...state.sessionProgressErrors];
        }
        previousLive.active = true;
        state.sessionLiveTurn = previousLive;
      } else {
        state.sessionLiveTurn = createLiveTurn({
          turnId: data.activeTurnId || "",
          phase,
          progress: state.sessionProgress,
          progressErrors: state.sessionProgressErrors,
        });
      }
    } else {
      const hasActiveLive = Boolean(previousLive && previousLive.active);
      const staleAcceptedIdle =
        hasActiveLive &&
        previousLive.phase === "accepted" &&
        snapshotState === "idle" &&
        !snapshotConfirmsAcceptedTurn(
          previousLive,
          nextMessages,
          snapshotMessages.length > 0,
          data.latestReply,
        );
      if (staleAcceptedIdle) {
        state.sessionLiveTurn = previousLive;
      } else {
        const clearingLive = hasActiveLive ? previousLive : null;
        state.sessionLiveTurn = null;
        if (clearingLive) {
          markLiveLocalUserLinked(clearingLive, clearingLive.turnId || "");
          const replyText = String(clearingLive.reply || "").trim();
          const hasMatchingAssistant =
            replyText &&
            nextMessages.some(
              (message) =>
                message.role === "assistant" && String(message.text || "").trim() === replyText,
            );
          if (replyText && !hasMatchingAssistant) {
            state.sessionMessages = [
              ...state.sessionMessages,
              {
                key: `settled-${clearingLive.key}`,
                role: "assistant",
                text: clearingLive.reply,
                turnId: clearingLive.turnId || "",
                progress: Array.isArray(clearingLive.progress)
                  ? [...clearingLive.progress]
                  : [],
                progressErrors: Array.isArray(clearingLive.progressErrors)
                  ? [...clearingLive.progressErrors]
                  : [],
              },
            ];
          }
        }
      }
    }
    state.sessionInteractions = interactions;
    pruneInteractionState(interactions);
    state.session.attention = recomputeSessionAttention(state.session);
    state.sessionError = "";
    state.sessionNotice = "";
    state.sessionSyncWarning = "";
    state.sessionStreamWarning = "";
    state.interruptBusy = false;
    updateSessionUI();
    updateInteractionsUI();
    if (sessionFirstSnapshot) {
      sessionFirstSnapshot = false;
      setFollowMode("following");
      scrollChatToBottom("auto");
    } else if (followMode === "following") {
      scrollChatToBottom("auto");
    }
    updateScrollBottomButton();
    if (supportsRelatedRuns()) {
      const relatedKey = `${state.sessionId}\u0000${String(state.session.workspace || "").trim()}`;
      if (state.agRuns.loadedFor !== relatedKey && !state.agRuns.loading) {
        void loadRelatedRuns(state.sessionId, sessionGeneration);
      }
    }
  }

  function isCurrentSession(gen, key) {
    return state.screen === "session" && gen === sessionGeneration && state.sessionKey === key;
  }

  function openSessionStream(kind, id, gen) {
    if (state.screen !== "session") {
      return;
    }
    const key = `${kind}/${id}`;
    openStream(`/mobile/v1/sessions/${encodeURIComponent(kind)}/${encodeURIComponent(id)}/events`, {
      snapshot(payload) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        applySessionSnapshot(payload);
      },
      "turn.started"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        if (!state.session) {
          state.session = {};
        }
        const startedText =
          data && typeof data.text === "string"
            ? cleanUserMessageText(data.text).trim()
            : "";
        const startedTurnId = data && data.turnId ? String(data.turnId).trim() : "";
        const startedOffset =
          data &&
          data.offset !== undefined &&
          data.offset !== null &&
          Number.isFinite(Number(data.offset))
            ? Number(data.offset)
            : -1;
        const startedMessageId =
          state.sessionKind === "antigravity" && startedOffset > 0
            ? `ag-${startedOffset}`
            : "";
        if (startedText) {
          const messages = state.sessionMessages;
          const existingIndex = messages.findIndex(
            (message) =>
              message &&
              ((startedMessageId && String(message.id || "") === startedMessageId) ||
                (startedTurnId &&
                  message.role === "user" &&
                  String(message.turnId || "") === startedTurnId)),
          );
          if (existingIndex >= 0) {
            const existing = messages[existingIndex];
            if (existing.local) {
              const patch = {};
              if (startedMessageId) {
                patch.id = startedMessageId;
              }
              if (startedTurnId) {
                patch.turnId = startedTurnId;
              }
              if (Object.keys(patch).length > 0) {
                updateLocalUserMessage(existing.key, patch);
              }
            }
            const hasAssistantAfter = state.sessionMessages
              .slice(existingIndex + 1)
              .some((message) => message && message.role === "assistant");
            if (hasAssistantAfter) {
              return;
            }
          } else {
            const last = messages[messages.length - 1];
            const sameLastText =
              last && last.role === "user" && String(last.text || "").trim() === startedText;
            if (sameLastText) {
              const patch = {};
              if (startedMessageId) {
                patch.id = startedMessageId;
              }
              if (startedTurnId) {
                patch.turnId = startedTurnId;
              }
              if (Object.keys(patch).length > 0) {
                updateLocalUserMessage(last.key, patch);
              }
            } else {
              liveTurnCounter += 1;
              state.sessionMessages = [
                ...messages,
                {
                  key: `turn-user-${liveTurnCounter}`,
                  id: startedMessageId,
                  role: "user",
                  text: startedText,
                  turnId: startedTurnId,
                },
              ];
            }
          }
        }
        state.session.state = "running";
        if (data && data.turnId) {
          state.session.activeTurnId = String(data.turnId);
        }
        state.sessionProgress = [];
        state.sessionProgressErrors = [];
        state.sessionError = "";
        state.session.awaitDesktop = false;
        if (state.sessionLiveTurn && state.sessionLiveTurn.active) {
          state.sessionLiveTurn.phase = "running";
          if (data && data.turnId) {
            state.sessionLiveTurn.turnId = String(data.turnId);
          }
          state.sessionLiveTurn.progress = [];
          state.sessionLiveTurn.progressErrors = [];
          state.sessionLiveTurn.userToggledProgress = null;
        } else {
          state.sessionLiveTurn = createLiveTurn({
            turnId: startedTurnId,
            phase: "running",
          });
        }
        const live = state.sessionLiveTurn;
        if (live && live.active) {
          if (startedTurnId) {
            live.turnId = startedTurnId;
          }
          if (!live.userKey && startedText) {
            const localUser = [...state.sessionMessages]
              .reverse()
              .find(
                (message) =>
                  message &&
                  message.local &&
                  message.role === "user" &&
                  String(message.text || "").trim() === startedText,
              );
            if (localUser) {
              live.userKey = localUser.key;
            }
          }
          if (!live.userText && startedText) {
            live.userText = startedText;
          }
          if (live.userKey && live.turnId) {
            updateLocalUserMessage(live.userKey, { turnId: live.turnId });
          }
        }
        state.session.attention = recomputeSessionAttention(state.session);
        updateSessionUI();
        if (followMode === "following") {
          scrollChatToBottom("auto");
        } else {
          updateScrollBottomButton();
        }
      },
      "turn.input_accepted"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        if (!state.session) {
          state.session = {};
        }
        if (!state.sessionLiveTurn || !state.sessionLiveTurn.active) {
          state.sessionLiveTurn = createLiveTurn({
            turnId: data && data.turnId ? String(data.turnId) : "",
            phase: "accepted",
          });
          state.sessionProgress = [];
          state.sessionProgressErrors = [];
          state.sessionReply = "";
        }
        if (data && data.turnId) {
          state.session.activeTurnId = String(data.turnId);
          state.sessionLiveTurn.turnId = String(data.turnId);
          if (state.sessionLiveTurn.userKey) {
            updateLocalUserMessage(state.sessionLiveTurn.userKey, {
              turnId: String(data.turnId),
            });
          }
        }
        if (String(state.session.state || "").toLowerCase() !== "cancelling") {
          state.session.state = "running";
        }
        state.sessionError = "";
        updateSessionUI();
        if (followMode === "following") {
          scrollChatToBottom("auto");
        } else {
          updateScrollBottomButton();
        }
      },
      "turn.progress"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        if (!state.session) {
          state.session = {};
        }
        if (!state.sessionLiveTurn || !state.sessionLiveTurn.active) {
          state.sessionLiveTurn = createLiveTurn({
            turnId: data && data.turnId ? String(data.turnId) : "",
            phase: "running",
            progress: data && Array.isArray(data.progress) ? data.progress.map(String) : [],
          });
        } else if (state.sessionLiveTurn.phase === "accepted") {
          state.sessionLiveTurn.phase = "running";
        }
        const live = state.sessionLiveTurn;
        if (data && Array.isArray(data.progress)) {
          const entries = normalizeProgressEntries(
            data.progress.map(String),
            Array.isArray(data.progressErrors) ? data.progressErrors : [],
          );
          live.progress = entries.map((entry) => entry.text);
          live.progressErrors = entries.map((entry) => entry.error);
        } else if (data && typeof data.text === "string" && data.text) {
          const progress = Array.isArray(live.progress) ? [...live.progress] : [];
          const progressErrors = Array.isArray(live.progressErrors)
            ? [...live.progressErrors]
            : [];
          const entries = normalizeProgressEntries(
            [...progress, String(data.text)],
            [...progressErrors, Boolean(data.error)],
          );
          live.progress = entries.map((entry) => entry.text);
          live.progressErrors = entries.map((entry) => entry.error);
        }
        state.sessionProgress = Array.isArray(live.progress) ? [...live.progress] : [];
        state.sessionProgressErrors = Array.isArray(live.progressErrors)
          ? [...live.progressErrors]
          : [];
        if (data && data.awaitDesktop && state.session) {
          state.session.awaitDesktop = true;
          state.session.attention = "await_desktop";
        } else if (data && !data.awaitDesktop && !data.error && state.session) {
          state.session.awaitDesktop = false;
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateSessionUI();
        if (followMode === "following") {
          scrollChatToBottom("auto");
        } else {
          updateScrollBottomButton();
        }
      },
      "turn.reply"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        const text = data && typeof data.text === "string" ? data.text : "";
        if (text) {
          state.sessionReply = text;
          if (state.session) {
            state.session.latestReply = text;
          }
          if (state.sessionLiveTurn && state.sessionLiveTurn.active) {
            state.sessionLiveTurn.reply = text;
          } else {
            const messages = state.sessionMessages;
            const last = messages[messages.length - 1];
            if (!(last && last.role === "assistant" && String(last.text || "") === text)) {
              state.sessionMessages = [
                ...messages,
                {
                  key: `reply-${(data && data.turnId) || messages.length}`,
                  role: "assistant",
                  text,
                  turnId: data && data.turnId ? String(data.turnId) : "",
                  progress: [],
                  progressErrors: [],
                },
              ];
            }
          }
        }
        if (state.session) {
          state.session.awaitDesktop = false;
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateSessionUI();
        if (followMode === "following") {
          scrollChatToBottom("auto");
        } else {
          updateScrollBottomButton();
        }
      },
      "turn.terminal"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        const terminalState = String((data && data.state) || "");
        if (terminalState === "cancelling") {
          if (state.session) {
            state.session.state = "cancelling";
          }
          if (state.sessionLiveTurn && state.sessionLiveTurn.active) {
            state.sessionLiveTurn.phase = "cancelling";
          }
          updateSessionUI();
          return;
        }
        const wasInterrupting =
          state.interruptBusy ||
          String((state.session && state.session.state) || "").toLowerCase() === "cancelling";
        if (wasInterrupting) {
          state.stopGuardUntil = Date.now() + 500;
        }
        if (state.session) {
          state.session.state = terminalState || "idle";
          state.session.activeTurnId = "";
        }
        const live =
          state.sessionLiveTurn && state.sessionLiveTurn.active ? state.sessionLiveTurn : null;
        const finalReply =
          data && typeof data.reply === "string" && data.reply
            ? data.reply
            : live
              ? String(live.reply || "")
              : "";
        if (finalReply.trim()) {
          state.sessionReply = finalReply;
          if (state.session) {
            state.session.latestReply = finalReply;
          }
        }
        if (live) {
          const finalTurnId =
            live.turnId || (data && data.turnId ? String(data.turnId) : "");
          markLiveLocalUserLinked(live, finalTurnId);
          const normalizedLiveProgress = normalizeProgressEntries(
            Array.isArray(live.progress) ? live.progress : [],
            Array.isArray(live.progressErrors) ? live.progressErrors : [],
          );
          const progress = normalizedLiveProgress.map((entry) => entry.text);
          const progressErrors = normalizedLiveProgress.map((entry) => entry.error);
          if (finalReply.trim() || progress.length > 0) {
            const settledKey = `settled-${live.key}`;
            const settled = {
              key: settledKey,
              role: "assistant",
              text: finalReply,
              turnId: finalTurnId,
              progress,
              progressErrors,
            };
            const existingIndex = state.sessionMessages.findIndex(
              (message) => message && message.key === settledKey,
            );
            if (existingIndex >= 0) {
              state.sessionMessages = state.sessionMessages.map((message, index) =>
                index === existingIndex ? settled : message,
              );
            } else {
              state.sessionMessages = [...state.sessionMessages, settled];
            }
          }
        } else if (finalReply.trim()) {
          const messages = state.sessionMessages;
          const last = messages[messages.length - 1];
          if (!(last && last.role === "assistant" && String(last.text || "") === finalReply)) {
            state.sessionMessages = [
              ...messages,
              {
                key: `settled-terminal-${(data && data.turnId) || messages.length}`,
                role: "assistant",
                text: finalReply,
                turnId: data && data.turnId ? String(data.turnId) : "",
                progress: [],
                progressErrors: [],
              },
            ];
          }
        }
        state.sessionLiveTurn = null;
        state.sessionProgress = [];
        state.sessionProgressErrors = [];
        if (terminalState !== "cancelling") {
          state.interruptBusy = false;
        }
        if (data && data.code === "delivery_unknown") {
          state.sessionNotice = "结果未确认，不自动重发。请刷新会话确认状态。";
        } else if (data && data.error) {
          state.sessionError = humanizeRuntimeError(String(data.error), { retrying: false });
        }
        if (
          state.session &&
          data &&
          (Boolean(data.reply) || Boolean(data.cancelled) || Boolean(data.error))
        ) {
          state.session.awaitDesktop = false;
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateSessionUI();
        if (followMode === "following") {
          scrollChatToBottom("auto");
        } else {
          updateScrollBottomButton();
        }
      },
      "interaction.pending"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        const interaction = data && typeof data === "object" ? data : null;
        if (!interaction || !interaction.id) {
          return;
        }
        const interactionId = String(interaction.id);
        const index = state.sessionInteractions.findIndex(
          (item) => String(item.id || "") === interactionId,
        );
        if (index >= 0) {
          state.sessionInteractions[index] = interaction;
        } else {
          state.sessionInteractions = [...state.sessionInteractions, interaction];
        }
        if (state.session) {
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateSessionUI();
        updateInteractionsUI();
      },
      "interaction.resolved"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        const interactionId = String((data && data.interactionId) || "");
        if (!interactionId) {
          return;
        }
        state.sessionInteractions = state.sessionInteractions.filter(
          (item) => String(item.id || "") !== interactionId,
        );
        if (state.interactionBusyId === interactionId) {
          state.interactionBusyId = "";
        }
        if (state.interactionBusyIds && state.interactionBusyIds[interactionId]) {
          const nextBusy = { ...state.interactionBusyIds };
          delete nextBusy[interactionId];
          state.interactionBusyIds = nextBusy;
        }
        pruneInteractionState(state.sessionInteractions);
        if (state.session) {
          state.session.attention = recomputeSessionAttention(state.session);
        }
        updateSessionUI();
        updateInteractionsUI();
      },
      "sync.degraded"(data) {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        state.sessionSyncWarning = syncWarningText(data && data.code);
        updateSessionUI();
      },
      onOpen() {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        if (state.sessionStreamWarning) {
          state.sessionStreamWarning = "";
          updateSessionUI();
        }
      },
      onError() {
        if (!isCurrentSession(gen, key)) {
          return;
        }
        state.sessionStreamWarning = "实时连接中断，正在重连…";
        updateSessionUI();
      },
    });
  }

  function supportsRelatedRuns() {
    const kind = state.sessionKind;
    return (
      state.screen === "session" &&
      (kind === "antigravity" || kind === "agy") &&
      Boolean(state.features.aiRuns)
    );
  }

  function relatedRunsUrl(selectedRunKey = "") {
    const params = [`conversationId=${encodeURIComponent(state.sessionId)}`];
    const workspace = String((state.session && state.session.workspace) || "").trim();
    if (workspace) {
      params.push(`workspace=${encodeURIComponent(workspace)}`);
    }
    if (selectedRunKey) {
      params.push(`selectedRunKey=${encodeURIComponent(selectedRunKey)}`);
    }
    return `/mobile/v1/runs?${params.join("&")}`;
  }

  function pickAgDrawerRunKey(runs) {
    const list = Array.isArray(runs) ? runs.filter((run) => run && run.key) : [];
    if (list.length === 0) {
      return "";
    }
    const running = list.find((run) => run.running);
    if (running) {
      return running.key;
    }
    let latest = list[0];
    let latestStamp = Date.parse(String(latest.updatedAt || "")) || 0;
    for (const run of list.slice(1)) {
      const stamp = Date.parse(String(run.updatedAt || "")) || 0;
      if (stamp > latestStamp) {
        latest = run;
        latestStamp = stamp;
      }
    }
    return latest.key;
  }

  async function loadRelatedRuns(sessionId, gen, { deferDetail = false } = {}) {
    if (
      !supportsRelatedRuns() ||
      gen !== sessionGeneration ||
      state.sessionId !== sessionId
    ) {
      return false;
    }
    abortAgRuns();
    const seq = agRunsSeq;
    const controller = new AbortController();
    agRunsAbort = controller;
    sessionControllers.add(controller);
    const relatedKey = `${sessionId}\u0000${String(state.session && state.session.workspace || "").trim()}`;
    state.agRuns = { ...state.agRuns, loading: true, error: "", loadedFor: relatedKey };
    updateSessionUI();
    renderAgDrawer();
    try {
      const payload = await client.request(relatedRunsUrl(), {
        signal: controller.signal,
      });
      if (
        seq !== agRunsSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        !supportsRelatedRuns() ||
        state.sessionId !== sessionId
      ) {
        return false;
      }
      const summary = relatedRunsSummary(payload);
      state.agRuns = {
        ...state.agRuns,
        loaded: true,
        loading: false,
        error: "",
        runs: summary.runs,
        activeCount: summary.activeCount,
        count: summary.count,
      };
      if (state.agDrawer.open) {
        const stillExists =
          state.agDrawer.selectedKey &&
          summary.runs.some((run) => run.key === state.agDrawer.selectedKey);
        if (!stillExists) {
          abortAgDetail();
          abortAgDiff();
          state.agDrawer = {
            ...state.agDrawer,
            selectedKey: pickAgDrawerRunKey(summary.runs),
            detail: null,
            detailKey: "",
            detailLoading: false,
            detailError: "",
            diff: null,
            diffLoading: false,
            diffError: "",
            diffTruncated: false,
          };
        }
      }
      updateSessionUI();
      renderAgDrawer();
      if (
        !deferDetail &&
        state.agDrawer.open &&
        state.agDrawer.selectedKey &&
        state.agDrawer.detailKey !== state.agDrawer.selectedKey &&
        !state.agDrawer.detailLoading
      ) {
        void loadAgRunDetail(state.agDrawer.selectedKey);
      }
      return true;
    } catch (error) {
      if (
        seq !== agRunsSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        state.sessionId !== sessionId
      ) {
        return false;
      }
      if (error && error.status === 401) {
        return false;
      }
      state.agRuns = { ...state.agRuns, loading: false, error: mapApiError(error) };
      updateSessionUI();
      renderAgDrawer();
      return false;
    } finally {
      sessionControllers.delete(controller);
      if (agRunsAbort === controller) {
        agRunsAbort = null;
      }
    }
  }

  function reloadRelatedRuns() {
    if (!supportsRelatedRuns()) {
      return;
    }
    void loadRelatedRuns(state.sessionId, sessionGeneration);
  }

  async function refreshAgDrawer() {
    if (!supportsRelatedRuns()) {
      return;
    }
    const latest = await loadRelatedRuns(state.sessionId, sessionGeneration, {
      deferDetail: true,
    });
    if (!latest) {
      return;
    }
    if (!state.agDrawer.open || !supportsRelatedRuns() || state.agRuns.error) {
      return;
    }
    const key = state.agDrawer.selectedKey;
    if (!key) {
      return;
    }
    const runs = Array.isArray(state.agRuns.runs) ? state.agRuns.runs : [];
    if (!runs.some((run) => run && run.key === key)) {
      return;
    }
    void loadAgRunDetail(key);
  }

  function abortAgRuns() {
    agRunsSeq += 1;
    if (agRunsAbort) {
      try {
        agRunsAbort.abort();
      } catch {
        // 忽略已完成的关联任务列表请求。
      }
      agRunsAbort = null;
    }
  }

  function abortAgDetail() {
    agDetailSeq += 1;
    if (agDetailAbort) {
      try {
        agDetailAbort.abort();
      } catch {
        // 忽略已完成的详情请求。
      }
      agDetailAbort = null;
    }
  }

  function abortAgDiff() {
    agDiffSeq += 1;
    if (agDiffAbort) {
      try {
        agDiffAbort.abort();
      } catch {
        // 忽略已完成的 AG Diff 请求。
      }
      agDiffAbort = null;
    }
  }

  function abortRunDetail() {
    runDetailSeq += 1;
    if (runDetailAbort) {
      try {
        runDetailAbort.abort();
      } catch {
        // 忽略已完成的详情请求。
      }
      runDetailAbort = null;
    }
  }

  function runTimeline(run) {
    if (!run) {
      return [];
    }
    if (Array.isArray(run.activity) && run.activity.length > 0) {
      return run.activity;
    }
    if (Array.isArray(run.stages) && run.stages.length > 0) {
      return run.stages;
    }
    return [];
  }

  function appendTimelineSteps(nodes, timeline, blockClass) {
    for (const item of timeline) {
      const block = el(doc, "div", { class: blockClass });
      if (item.time) {
        block.appendChild(
          el(doc, "span", {
            class: "run-meta",
            text: formatUpdatedAt(item.time) || String(item.time),
          }),
        );
      }
      block.appendChild(el(doc, "div", { class: "detail-note timeline-title", text: item.text }));
      if (item.subtext) {
        block.appendChild(el(doc, "p", { class: "timeline-subtext", text: item.subtext }));
      }
      if (item.alert) {
        block.appendChild(el(doc, "p", { class: "timeline-alert", text: item.alert }));
      }
      const actions = Array.isArray(item.actions) ? item.actions : [];
      if (actions.length > 0) {
        const list = el(doc, "ul", { class: "timeline-actions" });
        for (const action of actions) {
          const text = String(action || "").trim();
          if (!text) {
            continue;
          }
          list.appendChild(el(doc, "li", { class: "timeline-action", text }));
        }
        if (list.childNodes.length > 0) {
          block.appendChild(list);
        }
      }
      nodes.push(block);
    }
  }

  function runMetaText(run, { includeStatus = true } = {}) {
    if (!run) {
      return "";
    }
    const parts = [];
    if (run.location && run.location.label) {
      parts.push(run.location.label);
    }
    if (run.project) {
      parts.push(run.project);
    }
    if (run.repo && run.repo.toLowerCase() !== String(run.project || "").toLowerCase()) {
      parts.push(run.repo);
    }
    const workerLabel = run.worker || run.role;
    if (workerLabel) {
      parts.push(workerLabel);
    }
    if (run.model && run.model !== workerLabel) {
      parts.push(run.model);
    }
    if (includeStatus) {
      parts.push(run.running ? "运行中" : run.status || "空闲");
    }
    return parts.filter(Boolean).join(" · ");
  }

  async function loadAgRunDetail(runKey) {
    const key = String(runKey || "").trim();
    if (
      !key ||
      !supportsRelatedRuns() ||
      !state.agDrawer.open
    ) {
      return;
    }
    abortAgDetail();
    const seq = agDetailSeq;
    const gen = sessionGeneration;
    const sessionId = state.sessionId;
    const controller = new AbortController();
    agDetailAbort = controller;
    state.agDrawer = {
      ...state.agDrawer,
      detail: null,
      detailKey: "",
      detailLoading: true,
      detailError: "",
    };
    renderAgDrawer();
    try {
      const payload = await client.request(
        relatedRunsUrl(key),
        { signal: controller.signal },
      );
      if (
        seq !== agDetailSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        !supportsRelatedRuns() ||
        state.sessionId !== sessionId ||
        !state.agDrawer.open ||
        state.agDrawer.selectedKey !== key
      ) {
        return;
      }
      const extracted = extractRunsPayload(payload);
      const detail =
        extracted.runs.find((run) => run.key === key) || extracted.runs[0] || null;
      state.agDrawer = {
        ...state.agDrawer,
        detail: detail || null,
        detailKey: detail ? key : "",
        detailLoading: false,
        detailError: detail ? "" : "未找到任务详情",
      };
      renderAgDrawer();
    } catch (error) {
      if (
        seq !== agDetailSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        !supportsRelatedRuns() ||
        state.sessionId !== sessionId ||
        state.agDrawer.selectedKey !== key
      ) {
        return;
      }
      if (error && error.status === 401) {
        return;
      }
      const message =
        error && error.status === 404 && error.code === "run_not_found"
          ? "任务已失效，请刷新列表"
          : mapApiError(error);
      state.agDrawer = {
        ...state.agDrawer,
        detail: null,
        detailKey: "",
        detailLoading: false,
        detailError: message,
      };
      renderAgDrawer();
    } finally {
      if (agDetailAbort === controller) {
        agDetailAbort = null;
      }
    }
  }

  function openAgDrawer() {
    abortAgDetail();
    abortAgDiff();
    const runs = Array.isArray(state.agRuns.runs) ? state.agRuns.runs : [];
    const existingKey =
      state.agDrawer.selectedKey &&
      runs.some((run) => run && run.key === state.agDrawer.selectedKey)
        ? state.agDrawer.selectedKey
        : "";
    const selectedKey = existingKey || pickAgDrawerRunKey(runs);
    state.agDrawer = {
      open: true,
      expanded: false,
      tab: "activity",
      selectedKey,
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
    renderAgDrawer();
    showDialog(refs.dialogs.ag.dialog);
    if (state.agDrawer.selectedKey) {
      void loadAgRunDetail(state.agDrawer.selectedKey);
    }
  }

  function handleAgDialogClosed() {
    abortAgDetail();
    abortAgDiff();
    state.agDrawer = {
      open: false,
      expanded: false,
      tab: "activity",
      selectedKey: "",
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
  }

  function selectAgDrawerRun(key) {
    const target = String(key || "").trim();
    if (!target || !state.agDrawer.open) {
      return;
    }
    if (target === state.agDrawer.selectedKey) {
      state.agDrawer = { ...state.agDrawer, expanded: false };
      renderAgDrawer();
      return;
    }
    abortAgDetail();
    abortAgDiff();
    state.agDrawer = {
      ...state.agDrawer,
      selectedKey: target,
      expanded: false,
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
    renderAgDrawer();
    void loadAgRunDetail(target);
    if (state.agDrawer.tab === "diff") {
      void loadAgDiff();
    }
  }

  function selectAgDrawerTab(tab) {
    if (!state.agDrawer.open || state.agDrawer.tab === tab) {
      return;
    }
    state.agDrawer = { ...state.agDrawer, tab };
    renderAgDrawer();
    if (tab === "diff" && !state.agDrawer.diff && !state.agDrawer.diffLoading) {
      void loadAgDiff();
    }
  }

  async function loadAgDiff() {
    if (!supportsRelatedRuns() || !state.agDrawer.open || !state.agDrawer.selectedKey) {
      return;
    }
    abortAgDiff();
    const seq = agDiffSeq;
    const gen = sessionGeneration;
    const sessionId = state.sessionId;
    const key = state.agDrawer.selectedKey;
    const controller = new AbortController();
    agDiffAbort = controller;
    sessionControllers.add(controller);
    state.agDrawer = { ...state.agDrawer, diffLoading: true, diffError: "" };
    renderAgDrawer();
    try {
      const payload = await client.request(
        `/mobile/v1/runs/${encodeURIComponent(key)}/diff`,
        { signal: controller.signal },
      );
      if (
        seq !== agDiffSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        !supportsRelatedRuns() ||
        state.sessionId !== sessionId ||
        !state.agDrawer.open ||
        state.agDrawer.selectedKey !== key
      ) {
        return;
      }
      state.agDrawer = {
        ...state.agDrawer,
        diff: payload,
        diffLoading: false,
        diffError: "",
        diffTruncated: Boolean(payload && payload.truncated),
      };
      renderAgDrawer();
    } catch (error) {
      if (
        seq !== agDiffSeq ||
        controller.signal.aborted ||
        gen !== sessionGeneration ||
        !supportsRelatedRuns() ||
        state.sessionId !== sessionId ||
        !state.agDrawer.open ||
        state.agDrawer.selectedKey !== key
      ) {
        return;
      }
      if (error && error.status === 401) {
        return;
      }
      const message =
        error && error.status === 404 && error.code === "run_not_found"
          ? "任务已失效，请刷新列表"
          : mapApiError(error);
      state.agDrawer = {
        ...state.agDrawer,
        diffLoading: false,
        diffError: message,
      };
      renderAgDrawer();
    } finally {
      sessionControllers.delete(controller);
      if (agDiffAbort === controller) {
        agDiffAbort = null;
      }
    }
  }

  function renderAgDrawer() {
    const dialogRefs = refs.dialogs && refs.dialogs.ag;
    if (!dialogRefs) {
      return;
    }
    const nodes = [];
    if (state.agRuns.loading) {
      nodes.push(el(doc, "p", { class: "empty-hint", text: "正在加载关联协作任务…" }));
    } else if (state.agRuns.error) {
      nodes.push(el(doc, "div", { class: "error-banner", text: state.agRuns.error }));
      nodes.push(
        el(doc, "button", {
          class: "secondary-button",
          text: "重试",
          attrs: { type: "button" },
          on: { click: () => reloadRelatedRuns() },
        }),
      );
    } else if (!state.agRuns.runs || state.agRuns.runs.length === 0) {
      nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无关联协作任务" }));
    } else {
      const runs = state.agRuns.runs;
      if (!state.agDrawer.selectedKey || !runs.some((run) => run.key === state.agDrawer.selectedKey)) {
        state.agDrawer = {
          ...state.agDrawer,
          selectedKey: pickAgDrawerRunKey(runs),
        };
      }
      const summaryRun = runs.find((run) => run.key === state.agDrawer.selectedKey) || runs[0];
      const detailRun =
        state.agDrawer.detail && state.agDrawer.detailKey === state.agDrawer.selectedKey
          ? state.agDrawer.detail
          : null;
      const selectedRun = detailRun || summaryRun;
      const expanded = Boolean(state.agDrawer.expanded);
      const pickerStatus = el(doc, "span", {
        class: `ag-picker-status${selectedRun && selectedRun.running ? " running" : " idle"}`,
        attrs: {
          "aria-label": selectedRun && selectedRun.running ? "运行中" : "空闲",
        },
      });
      pickerStatus.appendChild(
        selectedRun && selectedRun.running
          ? el(doc, "span", { class: "pulse-dot" })
          : el(doc, "span", { class: "idle-dot" }),
      );
      const pickerMain = el(doc, "span", { class: "ag-run-picker-main" });
      pickerMain.appendChild(
        el(doc, "span", {
          class: "ag-run-picker-title",
          text: (selectedRun && (selectedRun.title || selectedRun.key)) || "未选择任务",
        }),
      );
      pickerMain.appendChild(
        el(doc, "span", {
          class: "ag-run-picker-meta",
          text: selectedRun ? runMetaText(selectedRun) : "",
        }),
      );
      const pickerSide = el(doc, "span", { class: "ag-run-picker-side" });
      pickerSide.appendChild(
        el(doc, "span", { class: "ag-run-picker-count", text: `共 ${runs.length} 条` }),
      );
      const pickerChevron = el(doc, "span", { class: "ag-run-picker-chevron" });
      pickerChevron.appendChild(svgIcon(doc, "chevron-down", { size: 16 }));
      pickerSide.appendChild(pickerChevron);
      const picker = el(
        doc,
        "button",
        {
          class: `ag-run-picker${expanded ? " expanded" : ""}`,
          attrs: {
            type: "button",
            "data-action": "toggle-ag-run-picker",
            "aria-expanded": expanded ? "true" : "false",
          },
          on: {
            click: () => {
              state.agDrawer = { ...state.agDrawer, expanded: !expanded };
              renderAgDrawer();
            },
          },
        },
        [pickerStatus, pickerMain, pickerSide],
      );
      nodes.push(picker);
      if (expanded) {
        const menu = el(doc, "div", { class: "ag-run-menu" });
        for (const run of runs) {
          const selected = run.key === state.agDrawer.selectedKey;
          const option = el(
            doc,
            "button",
            {
              class: `ag-run-option${selected ? " selected" : ""}`,
              attrs: { type: "button", "data-run-key": run.key },
              on: { click: () => selectAgDrawerRun(run.key) },
            },
            [
              el(doc, "span", {
                class: `ag-picker-status${run.running ? " running" : " idle"}`,
              }, [
                run.running
                  ? el(doc, "span", { class: "pulse-dot" })
                  : el(doc, "span", { class: "idle-dot" }),
              ]),
              el(doc, "span", { class: "ag-run-option-main" }, [
                el(doc, "span", {
                  class: "ag-run-option-title",
                  text: run.title || run.key,
                }),
                el(doc, "span", { class: "ag-run-option-meta", text: runMetaText(run) }),
              ]),
            ],
          );
          menu.appendChild(option);
        }
        nodes.push(menu);
      }
      const tabs = el(doc, "div", {
        class: "run-tabs",
        attrs: { role: "tablist" },
      });
      for (const [key, label] of [
        ["activity", "进度"],
        ["briefing", "简报"],
        ["conclusion", "结论"],
        ["diff", "Diff"],
      ]) {
        const active = state.agDrawer.tab === key;
        tabs.appendChild(
          el(doc, "button", {
            class: `run-tab${active ? " active" : ""}`,
            text: label,
            attrs: {
              type: "button",
              role: "tab",
              "data-ag-drawer-tab": key,
              "aria-selected": active ? "true" : "false",
            },
            on: { click: () => selectAgDrawerTab(key) },
          }),
        );
      }
      nodes.push(tabs);
      if (state.agDrawer.detailLoading) {
        nodes.push(el(doc, "p", { class: "empty-hint", text: "正在加载详情…" }));
      } else if (state.agDrawer.detailError) {
        nodes.push(
          el(doc, "div", { class: "error-banner", text: state.agDrawer.detailError }),
        );
      } else if (selectedRun) {
        if (state.agDrawer.tab === "activity") {
          const timeline = runTimeline(selectedRun);
          if (timeline.length > 0) {
            appendTimelineSteps(nodes, timeline, "surface-block ag-timeline-step");
          } else {
            nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无进度" }));
          }
        } else if (state.agDrawer.tab === "briefing") {
          if (selectedRun.briefing) {
            nodes.push(renderMarkdown(doc, selectedRun.briefing));
          } else {
            nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无简报" }));
          }
        } else if (state.agDrawer.tab === "conclusion") {
          const completion = selectedRun.completion || {};
          if (completion.title || completion.summary || selectedRun.conclusion) {
            if (completion.title) {
              nodes.push(
                el(doc, "div", { class: "section-title", text: completion.title }),
              );
            }
            if (completion.summary) {
              nodes.push(renderMarkdown(doc, completion.summary));
            }
            if (selectedRun.conclusion && selectedRun.conclusion !== completion.summary) {
              nodes.push(renderMarkdown(doc, selectedRun.conclusion));
            }
          } else {
            nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无结论" }));
          }
        } else if (state.agDrawer.tab === "diff") {
          const actions = el(doc, "div", { class: "detail-actions" });
          actions.appendChild(
            el(doc, "span", { class: "section-title", text: "按需改动 Diff" }),
          );
          actions.appendChild(
            el(doc, "button", {
              class: "secondary-button",
              text: "刷新",
              attrs: { type: "button", "data-action": "refresh-ag-diff" },
              on: { click: () => void loadAgDiff() },
            }),
          );
          nodes.push(actions);
          if (state.agDrawer.diffLoading) {
            nodes.push(el(doc, "p", { class: "empty-hint", text: "正在加载 Diff…" }));
          } else if (state.agDrawer.diffError) {
            nodes.push(
              el(doc, "div", { class: "error-banner", text: state.agDrawer.diffError }),
            );
          } else if (state.agDrawer.diff) {
            nodes.push(renderDiff(doc, state.agDrawer.diff));
          } else {
            nodes.push(
              el(doc, "p", {
                class: "empty-hint",
                text: "尚未加载 Diff，请点击刷新",
              }),
            );
          }
        }
      } else {
        nodes.push(el(doc, "p", { class: "empty-hint", text: "任务记录不存在" }));
      }
    }
    replaceChildren(doc, dialogRefs.content, nodes);
  }

  function abortDiff() {
    diffSeq += 1;
    if (diffAbort) {
      try {
        diffAbort.abort();
      } catch {
        // 忽略已完成的 Diff 请求。
      }
      diffAbort = null;
    }
  }

  function openRunDrawer(run) {
    if (!run) {
      return;
    }
    abortDiff();
    abortRunDetail();
    runDrawerGeneration += 1;
    state.runDrawer = {
      open: true,
      runKey: run.key,
      run,
      tab: "activity",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
    renderRunDrawer();
    showDialog(refs.dialogs.run.dialog);
    void loadRunDetail();
  }

  function handleRunDrawerClosed() {
    abortDiff();
    abortRunDetail();
    runDrawerGeneration += 1;
    state.runDrawer = {
      open: false,
      runKey: "",
      run: null,
      tab: "activity",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
  }

  function selectRunDrawerTab(tab) {
    if (!state.runDrawer.open || state.runDrawer.tab === tab) {
      return;
    }
    state.runDrawer.tab = tab;
    renderRunDrawer();
    if (tab === "diff" && !state.runDrawer.diff && !state.runDrawer.diffLoading) {
      void loadRunDiff();
    }
  }

  async function loadRunDetail() {
    if (!state.runDrawer.open || !state.runDrawer.runKey) {
      return;
    }
    abortRunDetail();
    const seq = runDetailSeq;
    const drawerGeneration = runDrawerGeneration;
    const key = state.runDrawer.runKey;
    const controller = new AbortController();
    runDetailAbort = controller;
    state.runDrawer.detailLoading = true;
    state.runDrawer.detailError = "";
    renderRunDrawer();
    try {
      const payload = await client.request(
        `/mobile/v1/runs?scope=global&selectedRunKey=${encodeURIComponent(key)}`,
        { signal: controller.signal },
      );
      if (
        seq !== runDetailSeq ||
        controller.signal.aborted ||
        drawerGeneration !== runDrawerGeneration ||
        !state.runDrawer.open ||
        state.runDrawer.runKey !== key
      ) {
        return;
      }
      const extracted = extractRunsPayload(payload);
      const detail = extracted.runs.find((run) => run.key === key) || extracted.runs[0] || null;
      state.runDrawer.detailLoading = false;
      if (detail) {
        state.runDrawer.run = detail;
        state.runDrawer.detailError = "";
      } else {
        state.runDrawer.detailError = "未找到任务详情";
      }
      renderRunDrawer();
    } catch (error) {
      if (
        seq !== runDetailSeq ||
        controller.signal.aborted ||
        drawerGeneration !== runDrawerGeneration ||
        !state.runDrawer.open ||
        state.runDrawer.runKey !== key
      ) {
        return;
      }
      if (error && error.status === 401) {
        return;
      }
      state.runDrawer.detailLoading = false;
      if (error && error.status === 404 && error.code === "run_not_found") {
        state.runDrawer.detailError = "任务已失效，请刷新列表";
        renderRunDrawer();
        if (state.screen === "runs") {
          void refreshRuns({ immediate: true, force: true });
        }
      } else {
        state.runDrawer.detailError = mapApiError(error);
        renderRunDrawer();
      }
    } finally {
      if (runDetailAbort === controller) {
        runDetailAbort = null;
      }
    }
  }

  async function loadRunDiff() {
    if (!state.runDrawer.open || !state.runDrawer.runKey) {
      return;
    }
    abortDiff();
    const drawerGeneration = runDrawerGeneration;
    const key = state.runDrawer.runKey;
    const controller = new AbortController();
    const seq = diffSeq;
    diffAbort = controller;
    state.runDrawer.diffLoading = true;
    state.runDrawer.diffError = "";
    renderRunDrawer();
    try {
      const payload = await client.request(`/mobile/v1/runs/${encodeURIComponent(key)}/diff`, {
        signal: controller.signal,
      });
      if (
        seq !== diffSeq ||
        drawerGeneration !== runDrawerGeneration ||
        !state.runDrawer.open ||
        state.runDrawer.runKey !== key ||
        controller.signal.aborted
      ) {
        return;
      }
      state.runDrawer.diff = payload;
      state.runDrawer.diffLoading = false;
      state.runDrawer.diffError = "";
      state.runDrawer.diffTruncated = Boolean(payload && payload.truncated);
      renderRunDrawer();
    } catch (error) {
      if (
        seq !== diffSeq ||
        drawerGeneration !== runDrawerGeneration ||
        !state.runDrawer.open ||
        state.runDrawer.runKey !== key ||
        controller.signal.aborted
      ) {
        return;
      }
      state.runDrawer.diffLoading = false;
      if (error && error.status === 404 && error.code === "run_not_found") {
        state.runDrawer.diffError = "任务已失效，请刷新列表";
        renderRunDrawer();
        if (state.screen === "runs") {
          void refreshRuns({ immediate: true, force: true });
        }
      } else if (!(error && error.status === 401)) {
        state.runDrawer.diffError = mapApiError(error);
        renderRunDrawer();
      }
    } finally {
      if (diffAbort === controller) {
        diffAbort = null;
      }
    }
  }

  function renderRunDrawer() {
    const dialogRefs = refs.dialogs && refs.dialogs.run;
    if (!dialogRefs) {
      return;
    }
    const run = state.runDrawer.run;
    dialogRefs.title.textContent = (run && (run.title || run.key)) || "协作任务";
    dialogRefs.subtitle.textContent = runMetaText(run);
    for (const [key, button] of Object.entries(dialogRefs.tabs)) {
      const active = state.runDrawer.tab === key;
      button.className = `run-tab${active ? " active" : ""}`;
      button.setAttribute("aria-selected", active ? "true" : "false");
    }
    const nodes = [];
    if (!run) {
      nodes.push(el(doc, "p", { class: "empty-hint", text: "任务记录不存在" }));
    } else {
      if (state.runDrawer.detailLoading) {
        nodes.push(el(doc, "p", { class: "empty-hint", text: "正在加载详情…" }));
      } else if (state.runDrawer.detailError) {
        nodes.push(el(doc, "div", { class: "error-banner", text: state.runDrawer.detailError }));
      }
      if (state.runDrawer.tab === "activity") {
        const timeline = runTimeline(run);
        if (timeline.length > 0) {
          appendTimelineSteps(nodes, timeline, "surface-block");
        } else {
          nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无动态" }));
        }
      } else if (state.runDrawer.tab === "briefing") {
        if (run.briefing) {
          nodes.push(renderMarkdown(doc, run.briefing));
        } else {
          nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无简报" }));
        }
      } else if (state.runDrawer.tab === "conclusion") {
        const completion = run.completion || {};
        if (completion.title || completion.summary || run.conclusion) {
          if (completion.title) {
            nodes.push(el(doc, "div", { class: "section-title", text: completion.title }));
          }
          if (completion.summary) {
            nodes.push(renderMarkdown(doc, completion.summary));
          }
          if (run.conclusion && run.conclusion !== completion.summary) {
            nodes.push(renderMarkdown(doc, run.conclusion));
          }
        } else {
          nodes.push(el(doc, "p", { class: "empty-hint", text: "暂无结论" }));
        }
      } else if (state.runDrawer.tab === "diff") {
        const actions = el(doc, "div", { class: "detail-actions" });
        actions.appendChild(el(doc, "span", { class: "section-title", text: "按需改动 Diff" }));
        actions.appendChild(
          el(doc, "button", {
            class: "secondary-button",
            text: "刷新",
            attrs: { type: "button", "data-action": "refresh-diff" },
            on: { click: () => void loadRunDiff() },
          }),
        );
        nodes.push(actions);
        if (state.runDrawer.diffLoading) {
          nodes.push(el(doc, "p", { class: "empty-hint", text: "正在加载 Diff…" }));
        } else if (state.runDrawer.diffError) {
          nodes.push(el(doc, "div", { class: "error-banner", text: state.runDrawer.diffError }));
        } else if (state.runDrawer.diff) {
          nodes.push(renderDiff(doc, state.runDrawer.diff));
        } else {
          nodes.push(el(doc, "p", { class: "empty-hint", text: "尚未加载 Diff，请点击刷新" }));
        }
      }
    }
    replaceChildren(doc, dialogRefs.content, nodes);
  }

  function closeActiveStream() {
    streamSeq += 1;
    if (activeStream) {
      try {
        activeStream.close();
      } catch {
        // 底层连接可能已关闭。
      }
      activeStream = null;
    }
  }

  function openStream(path, handlers) {
    closeActiveStream();
    const seq = streamSeq;
    const wrapped = {};
    for (const [key, handler] of Object.entries(handlers || {})) {
      if (typeof handler !== "function") {
        continue;
      }
      wrapped[key] = (...args) => {
        if (seq !== streamSeq || disposed) {
          return;
        }
        handler(...args);
      };
    }
    const stream = client.openEventStream(path, wrapped);
    activeStream = stream;
    return stream;
  }

  function resetSessionControllers() {
    sessionGeneration += 1;
    for (const controller of [...sessionControllers]) {
      try {
        controller.abort();
      } catch {
        // 忽略已结束的请求。
      }
    }
    sessionControllers.clear();
  }

  function clearRunsTimer() {
    if (runsPollTimer !== null) {
      scheduler.clearTimeout(runsPollTimer);
      runsPollTimer = null;
    }
  }

  function abortRunsPoll() {
    runsSeq += 1;
    if (runsPollController) {
      try {
        runsPollController.abort();
      } catch {
        // 忽略已结束的轮询。
      }
      runsPollController = null;
    }
  }

  function stopRunsPolling() {
    clearRunsTimer();
    abortRunsPoll();
  }

  function scheduleRunsPoll(activeCount) {
    clearRunsTimer();
    if (
      disposed ||
      !state.paired ||
      !state.features.aiRuns ||
      state.screen !== "runs" ||
      doc.hidden
    ) {
      return;
    }
    const delay = (activeCount || 0) > 0 ? RUNS_POLL_ACTIVE_MS : RUNS_POLL_IDLE_MS;
    runsPollTimer = scheduler.setTimeout(() => {
      runsPollTimer = null;
      if (state.screen === "runs" && !doc.hidden) {
        void refreshRuns({ fromTimer: true });
      }
    }, delay);
  }

  async function refreshRuns({ immediate = false, force = false } = {}) {
    if (disposed || !state.paired || state.screen !== "runs" || doc.hidden) {
      return;
    }
    if (runsPollController && !force && !immediate) {
      return;
    }
    if (runsPollController) {
      runsPollController.abort();
      runsPollController = null;
    }
    clearRunsTimer();
    const seq = ++runsSeq;
    const controller = new AbortController();
    runsPollController = controller;
    state.runs.loading = true;
    if (!state.runs.loaded) {
      updateRunsUI();
    }
    try {
      const payload = await client.request("/mobile/v1/runs?scope=global", { signal: controller.signal });
      if (
        seq !== runsSeq ||
        controller.signal.aborted ||
        state.screen !== "runs" ||
        doc.hidden
      ) {
        return;
      }
      const extracted = extractRunsPayload(payload);
      state.runs.all = extracted.runs;
      state.runs.activeCount = extracted.activeCount;
      state.runs.projects = extracted.projects;
      state.runs.loaded = true;
      state.runs.loading = false;
      state.runs.error = "";
      updateRunsUI();
    } catch (error) {
      if (
        seq !== runsSeq ||
        controller.signal.aborted ||
        state.screen !== "runs" ||
        doc.hidden
      ) {
        return;
      }
      state.runs.loading = false;
      if (!(error && error.status === 401)) {
        state.runs.error = mapApiError(error);
        updateRunsUI();
      }
    } finally {
      if (runsPollController === controller) {
        runsPollController = null;
      }
      if (
        seq === runsSeq &&
        state.screen === "runs" &&
        !doc.hidden &&
        state.paired &&
        state.features.aiRuns
      ) {
        scheduleRunsPoll(state.runs.activeCount);
      }
    }
  }

  async function resumeFromBackground() {
    if (disposed || !state.paired || resumeInFlight) {
      return;
    }
    resumeInFlight = true;
    try {
      let payload;
      try {
        payload = await client.getSession({ notifyAuth: true });
      } catch (error) {
        if (disposed) {
          return;
        }
        if (error && (error.status === 401 || error.status === 403)) {
          handleUnauthorized({ code: error.code });
        }
        return;
      }
      if (disposed || !payload) {
        return;
      }
      activeStream?.reconnect?.();
      if (state.screen === "runs" && state.features.aiRuns) {
        await refreshRuns({ immediate: true, force: true });
      }
    } finally {
      resumeInFlight = false;
    }
  }

  function handleVisibilityChange() {
    if (doc.hidden) {
      if (state.screen === "runs") {
        clearRunsTimer();
        abortRunsPoll();
      }
      return;
    }
    void resumeFromBackground();
  }

  function handlePageShow(event) {
    if (event && event.persisted === true) {
      void resumeFromBackground();
    }
  }

  function leaveScreen() {
    closeActiveStream();
    detachSessionScrollListener();
    resetLiveTimer();
    resetSessionControllers();
    stopRunsPolling();
    abortDiff();
    abortRunDetail();
    abortAgRuns();
    abortAgDetail();
    abortAgDiff();
    abortAgyConfig();
    abortAgyNewSession();
    closeAllDialogs();
    state.autoOpenSession = false;
    state.sessionSentMessages = [];
    state.toast = "";
  }

  function enterInbox({ autoOpen = false } = {}) {
    if (!state.paired) {
      return;
    }
    leaveScreen();
    state.screen = "inbox";
    state.autoOpenSession = Boolean(autoOpen);
    state.inboxError = "";
    renderCurrentScreen({ force: true });
    openInboxStream();
  }

  function enterRuns() {
    if (!state.paired || !state.features.aiRuns) {
      return;
    }
    runsReturnTarget =
      state.screen === "session" && state.sessionKind && state.sessionId
        ? {
            kind: String(state.sessionKind).trim(),
            id: String(state.sessionId).trim(),
          }
        : null;
    leaveScreen();
    state.screen = "runs";
    state.runs.error = "";
    renderCurrentScreen({ force: true });
    void refreshRuns({ immediate: true, force: true });
  }

  function openSession(kind, id) {
    const normalizedKind =
      normalizeInboxFilter(String(kind || "").toLowerCase()) ||
      String(kind || "").toLowerCase();
    const normalizedId = String(id || "").trim();
    if (!state.paired || !normalizedKind || !normalizedId) {
      return;
    }
    leaveScreen();
    resetSessionState();
    state.screen = "session";
    state.sessionKind = normalizedKind;
    state.sessionId = normalizedId;
    state.sessionKey = `${normalizedKind}/${normalizedId}`;
    state.inboxFilter = normalizeInboxFilter(normalizedKind) || "antigravity";
    state.inboxFilterInitialized = true;
    const gen = ++sessionGeneration;
    renderCurrentScreen({ force: true });
    openSessionStream(normalizedKind, normalizedId, gen);
  }

  function transitionToUnpaired(message, { clearAuth = true } = {}) {
    runsReturnTarget = null;
    leaveScreen();
    closeSidebar();
    state.paired = false;
    state.device = null;
    state.capabilities = normalizeCapabilities(null);
    state.features = { aiRuns: false };
    state.screen = "unpaired";
    state.sessionKind = "";
    state.sessionId = "";
    state.sessionKey = "";
    resetSessionState();
    state.inbox = { sources: {}, items: [] };
    state.inboxError = "";
    const restoredInboxFilter = readStoredInboxFilter();
    state.inboxFilter = restoredInboxFilter || "agy";
    state.inboxFilterInitialized = false;
    state.inboxFilterPinned = Boolean(restoredInboxFilter);
    state.inboxQuery = "";
    state.sidebarProjectExpanded = {};
    state.sidebarProjectShowAll = {};
    state.inboxLoaded = false;
    state.autoOpenSession = false;
    state.sidebarRefreshing = false;
    state.interactionBusyIds = {};
    state.agyNewSession = initialAgyNewSessionState();
    state.agyConfig = initialAgyConfigState();
    state.agDrawer = {
      open: false,
      expanded: false,
      tab: "activity",
      selectedKey: "",
      detail: null,
      detailKey: "",
      detailLoading: false,
      detailError: "",
      diff: null,
      diffLoading: false,
      diffError: "",
      diffTruncated: false,
    };
    state.runs = {
      all: [],
      activeCount: 0,
      projects: [],
      loading: false,
      loaded: false,
      error: "",
      filterProject: "",
      runningOnly: false,
    };
    state.pairBusy = false;
    state.pairError = message || "";
    state.pairHint = "";
    state.pairCode = "";
    state.toast = "";
    if (clearAuth) {
      client.clearAuth();
    }
    renderCurrentScreen({ force: true });
  }

  function handleUnauthorized(info) {
    if (disposed) {
      return;
    }
    const code = info && info.code ? info.code : "session_revoked";
    if (!state.paired && state.screen === "unpaired" && state.pairError) {
      return;
    }
    const message = code === "session_expired"
      ? "设备会话已过期，请重新配对"
      : code === "session_revoked"
        ? "设备会话已吊销，请重新配对"
        : "设备会话已失效，请重新配对";
    transitionToUnpaired(message, { clearAuth: true });
  }

  async function handleLogout() {
    if (!state.paired) {
      return;
    }
    try {
      await client.logout();
    } catch {
      // 本地仍应回到配对页，不因网络失败卡在会话中。
    }
    transitionToUnpaired("已退出本机配对", { clearAuth: false });
  }

  async function start() {
    if (disposed) {
      return;
    }
    attachSidebarMediaListener();
    attachVisualViewportListener();
    buildShell();
    client.onUnauthorized = (info) => handleUnauthorized(info);
    if (win) {
      mobileBackHandler = () => {
        if (hasOpenDialog()) {
          closeAllDialogs();
          return true;
        }
        if (state.sidebarOpen) {
          closeSidebar();
          return true;
        }
        if (state.screen === "runs") {
          const target = runsReturnTarget;
          runsReturnTarget = null;
          if (target && target.kind && target.id) {
            openSession(target.kind, target.id);
          } else {
            enterInbox({ autoOpen: false });
          }
          return true;
        }
        return false;
      };
      win.__WeClawMobileBack = mobileBackHandler;
    }
    if (doc && typeof doc.addEventListener === "function") {
      doc.addEventListener("visibilitychange", handleVisibilityChange);
      doc.addEventListener("keydown", handleKeyDown);
    }
    if (win && typeof win.addEventListener === "function") {
      win.addEventListener("pageshow", handlePageShow);
    }
    const fragment = extractPairFromLocation(location, history);
    if (fragment) {
      state.screen = "unpaired";
      state.pairHint = "已读取扫码配对凭据，正在完成配对…";
      renderCurrentScreen({ force: true });
      await submitPair(fragment, { fromFragment: true });
      return;
    }
    if (client.isNative() && !client.nativeToken()) {
      state.screen = "unpaired";
      renderCurrentScreen({ force: true });
      return;
    }
    try {
      const payload = await client.getSession({ notifyAuth: true });
      if (disposed) {
        return;
      }
      applyPairedPayload(payload);
      enterInbox({ autoOpen: true });
    } catch (error) {
      if (disposed) {
        return;
      }
      if (state.screen !== "unpaired") {
        state.screen = "unpaired";
      }
      if (!(error && (error.status === 401 || error.status === 403))) {
        state.pairError = mapApiError(error);
      }
      renderCurrentScreen({ force: true });
    }
  }

  function dispose() {
    disposed = true;
    detachSessionScrollListener();
    resetLiveTimer();
    detachVisualViewportListener();
    detachSidebarMediaListener();
    detachSidebarSwipeListeners();
    abortSidebarInbox();
    closeActiveStream();
    resetSessionControllers();
    stopRunsPolling();
    abortDiff();
    abortRunDetail();
    abortAgDetail();
    abortAgDiff();
    abortAgyConfig();
    abortAgyNewSession();
    closeAllDialogs();
    if (doc && typeof doc.removeEventListener === "function") {
      doc.removeEventListener("visibilitychange", handleVisibilityChange);
      doc.removeEventListener("keydown", handleKeyDown);
    }
    if (win && typeof win.removeEventListener === "function") {
      win.removeEventListener("pageshow", handlePageShow);
    }
    if (win && mobileBackHandler && win.__WeClawMobileBack === mobileBackHandler) {
      delete win.__WeClawMobileBack;
    }
    mobileBackHandler = null;
  }

  return {
    start,
    dispose,
    getState: () => state,
    client,
    bridge: client,
  };
}

if (typeof document !== "undefined" && typeof document.getElementById === "function" && document.getElementById("app")) {
  const app = createMobileApp({
    window: typeof window !== "undefined" ? window : globalThis,
    document,
  });
  void app.start();
}
