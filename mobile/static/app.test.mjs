import { test } from "node:test";
import assert from "node:assert/strict";
import { createMobileApp, humanizeRuntimeError } from "./app.js";
import { createBridge, createSSEParser, extractPairFromLocation } from "./bridge.js";
import {
  MAX_DIFF_RENDER_LINES,
  cleanUserMessageText,
  copyTextFallback,
  renderDiff,
  renderMarkdown,
  svgIcon,
} from "./render.js";
import {
  extractInboxProjects,
  extractRunsPayload,
  filterInboxItems,
  formatElapsedDuration,
  formatRelativeTime,
  formatUpdatedAt,
  groupInboxByProject,
  inboxSections,
  pendingCountByKind,
  pickCollabBannerRun,
  pickInitialSession,
  relatedRunsSummary,
  runActorLabel,
  runElapsedSeconds,
  runStatusInfo,
  shortProjectName,
  validatePairCode,
} from "./state.js";

const encoder = new TextEncoder();

class FakeEvent {
  constructor(type, extra = {}) {
    this.type = type;
    this.defaultPrevented = false;
    this.propagationStopped = false;
    Object.assign(this, extra);
  }

  preventDefault() {
    this.defaultPrevented = true;
  }

  stopPropagation() {
    this.propagationStopped = true;
  }
}

class FakeText {
  constructor(data) {
    this.nodeType = 3;
    this.data = String(data);
    this.parentNode = null;
  }

  get textContent() {
    return this.data;
  }

  set textContent(value) {
    this.data = String(value);
  }

  remove() {
    if (this.parentNode) {
      this.parentNode.removeChild(this);
    }
  }
}

class FakeNode {
  constructor() {
    this.childNodes = [];
    this.parentNode = null;
    this.listeners = new Map();
  }

  get children() {
    return this.childNodes.filter((node) => node.nodeType === 1);
  }

  get firstChild() {
    return this.childNodes[0] || null;
  }

  appendChild(child) {
    if (!child) {
      return child;
    }
    if (child.parentNode) {
      child.parentNode.removeChild(child);
    }
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }

  removeChild(child) {
    const index = this.childNodes.indexOf(child);
    if (index >= 0) {
      this.childNodes.splice(index, 1);
      child.parentNode = null;
    }
    return child;
  }

  replaceChildren(...nodes) {
    for (const child of this.childNodes) {
      child.parentNode = null;
    }
    this.childNodes = [];
    for (const node of nodes) {
      if (typeof node === "string") {
        this.appendChild(new FakeText(node));
      } else if (node) {
        this.appendChild(node);
      }
    }
  }

  remove() {
    if (this.parentNode) {
      this.parentNode.removeChild(this);
    }
  }

  addEventListener(type, handler) {
    if (!this.listeners.has(type)) {
      this.listeners.set(type, []);
    }
    this.listeners.get(type).push(handler);
  }

  removeEventListener(type, handler) {
    const list = this.listeners.get(type);
    if (!list) {
      return;
    }
    const index = list.indexOf(handler);
    if (index >= 0) {
      list.splice(index, 1);
    }
  }

  dispatchEvent(event) {
    const ev = event instanceof FakeEvent ? event : new FakeEvent(event.type || "", event);
    if (!ev.target) {
      ev.target = this;
    }
    ev.currentTarget = this;
    const handlers = [...(this.listeners.get(ev.type) || [])];
    const propertyHandler = this[`on${ev.type}`];
    if (typeof propertyHandler === "function") {
      handlers.unshift(propertyHandler);
    }
    for (const handler of handlers) {
      handler.call(this, ev);
    }
    return !ev.defaultPrevented;
  }
}

class FakeElement extends FakeNode {
  constructor(tagName, ownerDocument) {
    super();
    this.nodeType = 1;
    this.tagName = String(tagName).toUpperCase();
    this.ownerDocument = ownerDocument;
    this.attributes = new Map();
    this._className = "";
    this.id = "";
    this.disabled = false;
    this.hidden = false;
    this.value = "";
    this.checked = false;
    this.open = false;
    this.rows = 1;
    this.style = {
      properties: new Map(),
      setProperty(name, value) {
        this.properties.set(String(name), String(value));
      },
      removeProperty(name) {
        this.properties.delete(String(name));
      },
      getPropertyValue(name) {
        return this.properties.get(String(name)) || "";
      },
    };
  }

  get className() {
    return this._className;
  }

  set className(value) {
    this._className = String(value || "");
  }

  get textContent() {
    return this.childNodes.map((node) => node.textContent).join("");
  }

  set textContent(value) {
    this.replaceChildren();
    if (value !== undefined && value !== null && String(value) !== "") {
      this.appendChild(new FakeText(String(value)));
    }
  }

  setAttribute(name, value) {
    const key = String(name);
    const text = String(value);
    this.attributes.set(key, text);
    if (key === "class") {
      this._className = text;
    }
    if (key === "id") {
      this.id = text;
    }
    if (key === "hidden") {
      this.hidden = true;
    }
  }

  getAttribute(name) {
    const key = String(name);
    if (key === "class") {
      return this._className;
    }
    if (key === "id") {
      return this.id || null;
    }
    return this.attributes.has(key) ? this.attributes.get(key) : null;
  }

  hasAttribute(name) {
    return this.getAttribute(name) !== null;
  }

  removeAttribute(name) {
    const key = String(name);
    this.attributes.delete(key);
    if (key === "hidden") {
      this.hidden = false;
    }
    if (key === "class") {
      this._className = "";
    }
  }

  click() {
    if (this.disabled) {
      return;
    }
    this.dispatchEvent(new FakeEvent("click", { target: this }));
  }
}

class FakeDialog extends FakeElement {
  constructor(tagName, ownerDocument) {
    super(tagName, ownerDocument);
    this.open = false;
    this.modal = false;
  }

  showModal() {
    this.open = true;
    this.modal = true;
  }

  close(value) {
    if (!this.open) {
      return;
    }
    this.open = false;
    this.modal = false;
    if (value !== undefined) {
      this.returnValue = value;
    }
    this.dispatchEvent(new FakeEvent("close", { target: this }));
  }
}

class FakeDocument extends FakeNode {
  constructor() {
    super();
    this.documentElement = new FakeElement("html", this);
    this.body = new FakeElement("body", this);
    this.documentElement.appendChild(this.body);
    this.hidden = false;
  }

  createElement(tagName) {
    const tag = String(tagName).toLowerCase();
    if (tag === "dialog") {
      return new FakeDialog(tag, this);
    }
    return new FakeElement(tag, this);
  }

  createElementNS(_namespace, tagName) {
    return new FakeElement(String(tagName).toLowerCase(), this);
  }

  createTextNode(data) {
    return new FakeText(data);
  }

  getElementById(id) {
    const target = String(id);
    return find(this.documentElement, (node) => node.id === target || node.getAttribute("id") === target);
  }
}

class FakeStorage {
  constructor() {
    this.map = new Map();
  }

  getItem(key) {
    return this.map.has(key) ? this.map.get(key) : null;
  }

  setItem(key, value) {
    this.map.set(String(key), String(value));
  }

  removeItem(key) {
    this.map.delete(String(key));
  }

  keys() {
    return [...this.map.keys()];
  }
}

class FakeScheduler {
  constructor() {
    this.nextId = 1;
    this.timers = new Map();
  }

  setTimeout(callback, delay) {
    const id = this.nextId;
    this.nextId += 1;
    this.timers.set(id, { id, callback, delay, cleared: false });
    return id;
  }

  clearTimeout(id) {
    const timer = this.timers.get(id);
    if (timer) {
      timer.cleared = true;
    }
    this.timers.delete(id);
  }

  pending() {
    return [...this.timers.values()].filter((timer) => !timer.cleared).sort((a, b) => a.id - b.id);
  }

  runNext() {
    const timer = this.pending()[0];
    if (!timer) {
      return false;
    }
    this.timers.delete(timer.id);
    timer.callback();
    return true;
  }
}

class FakeEventSource {
  static instances = [];

  constructor(url) {
    this.url = String(url);
    this.closed = false;
    this.listeners = new Map();
    this.onopen = null;
    this.onerror = null;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type, handler) {
    if (!this.listeners.has(type)) {
      this.listeners.set(type, []);
    }
    this.listeners.get(type).push(handler);
  }

  close() {
    this.closed = true;
  }

  emit(type, payload, lastEventId = "") {
    if (this.closed) {
      return;
    }
    if (type === "open") {
      if (typeof this.onopen === "function") {
        this.onopen(new FakeEvent("open", { target: this }));
      }
      return;
    }
    if (type === "error") {
      if (typeof this.onerror === "function") {
        this.onerror(new FakeEvent("error", { target: this }));
      }
      return;
    }
    const data = typeof payload === "string" ? payload : JSON.stringify(payload);
    const event = new FakeEvent(type, { data, lastEventId, target: this });
    for (const handler of [...(this.listeners.get(type) || [])]) {
      handler.call(this, event);
    }
  }

  static reset() {
    FakeEventSource.instances = [];
  }

  static active() {
    return FakeEventSource.instances.filter((source) => !source.closed);
  }

  static latest() {
    return FakeEventSource.instances[FakeEventSource.instances.length - 1] || null;
  }
}

class FakeStream {
  constructor() {
    this.queue = [];
    this.waiters = [];
    this.closed = false;
    this.cancelled = false;
  }

  push(chunk) {
    if (this.closed || this.cancelled) {
      return;
    }
    const bytes = typeof chunk === "string" ? encoder.encode(chunk) : chunk;
    if (this.waiters.length > 0) {
      this.waiters.shift().resolve({ value: bytes, done: false });
      return;
    }
    this.queue.push(bytes);
  }

  close() {
    if (this.closed) {
      return;
    }
    this.closed = true;
    while (this.waiters.length > 0) {
      this.waiters.shift().resolve({ value: undefined, done: true });
    }
  }

  cancel() {
    this.cancelled = true;
    this.close();
  }

  createBody() {
    const self = this;
    return {
      getReader() {
        return {
          read() {
            if (self.queue.length > 0) {
              return Promise.resolve({ value: self.queue.shift(), done: false });
            }
            if (self.closed) {
              return Promise.resolve({ value: undefined, done: true });
            }
            return new Promise((resolve) => {
              self.waiters.push({ resolve });
            });
          },
          cancel() {
            self.cancel();
            return Promise.resolve();
          },
          releaseLock() {},
        };
      },
    };
  }
}

function jsonResponse(status, payload) {
  return {
    status,
    ok: status >= 200 && status < 300,
    headers: { get: () => "application/json" },
    async json() {
      return payload;
    },
    async text() {
      return typeof payload === "string" ? payload : JSON.stringify(payload);
    },
    body: null,
  };
}

function streamResponse(stream, status = 200) {
  return {
    status,
    ok: status >= 200 && status < 300,
    headers: { get: () => "text/event-stream" },
    async json() {
      return null;
    },
    async text() {
      return "";
    },
    body: stream.createBody(),
  };
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function createFetch(handler) {
  const calls = [];
  const fetchImpl = async (url, init = {}) => {
    const record = {
      url: String(url),
      method: String(init.method || "GET").toUpperCase(),
      headers: { ...(init.headers || {}) },
      body: init.body,
      credentials: init.credentials,
      signal: init.signal,
      init,
    };
    calls.push(record);
    return handler(record, init);
  };
  fetchImpl.calls = calls;
  return fetchImpl;
}

async function flush(rounds = 16) {
  for (let index = 0; index < rounds; index += 1) {
    await Promise.resolve();
  }
}

function walk(node, predicate, result = []) {
  if (!node) {
    return result;
  }
  if (node.nodeType === 1 && predicate(node)) {
    result.push(node);
  }
  for (const child of node.childNodes || []) {
    walk(child, predicate, result);
  }
  return result;
}

function findAll(root, predicate) {
  return walk(root, predicate, []);
}

function find(root, predicate) {
  return findAll(root, predicate)[0] || null;
}

function hasClass(node, name) {
  return String(node.className || "")
    .split(/\s+/)
    .filter(Boolean)
    .includes(name);
}

function findByClass(root, name) {
  return find(root, (node) => hasClass(node, name));
}

function findButton(root, text) {
  return find(root, (node) => node.tagName === "BUTTON" && node.textContent.trim() === text);
}

function findButtonContaining(root, text) {
  return find(root, (node) => node.tagName === "BUTTON" && node.textContent.includes(text));
}

function findAction(root, action) {
  return find(root, (node) => node.getAttribute && node.getAttribute("data-action") === action);
}

function findFilterButton(root, key) {
  return find(
    root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-kind-filter") === key,
  );
}

function fire(node, type, extra = {}) {
  assert.ok(node, `missing node for event ${type}`);
  const event = new FakeEvent(type, { target: node, ...extra });
  return node.dispatchEvent(event);
}

function mountApp({
  fetchHandler,
  native = null,
  hash = "",
  hidden = false,
  initialPath = "/",
  onMount = null,
  storage: providedStorage = null,
}) {
  FakeEventSource.reset();
  const document = new FakeDocument();
  const root = document.createElement("div");
  root.id = "app";
  document.body.appendChild(root);
  document.hidden = hidden;
  const location = { pathname: initialPath, search: "", hash };
  const history = {
    calls: [],
    replaceState(_state, _title, url) {
      this.calls.push({ url, hashBefore: location.hash, pathnameBefore: location.pathname });
      const parsed = new URL(url, "https://mobile.example.com");
      location.pathname = parsed.pathname;
      location.search = parsed.search;
      location.hash = parsed.hash;
    },
  };
  const storage = providedStorage || new FakeStorage();
  const scheduler = new FakeScheduler();
  const fetchImpl = createFetch(fetchHandler);
  let uuidCounter = 0;
  const window = new FakeNode();
  Object.assign(window, {
    document,
    location,
    history,
    localStorage: storage,
    navigator: { clipboard: { writeText: async () => {} } },
    HTMLDialogElement: FakeDialog,
    matchMedia: () => ({ matches: false }),
    crypto: {
      randomUUID: () => `uuid-${++uuidCounter}`,
    },
    innerHeight: 800,
    scrollY: 0,
    scrollTo(optionsOrX, maybeY) {
      const top =
        optionsOrX && typeof optionsOrX === "object"
          ? Number(optionsOrX.top)
          : Number(maybeY);
      if (Number.isFinite(top)) {
        window.scrollY = Math.max(0, top);
      }
    },
  });
  if (native) {
    window.WeClawNative = native;
  }
  const app = createMobileApp({
    window,
    document,
    fetch: fetchImpl,
    EventSource: FakeEventSource,
    scheduler,
    storage,
    location,
    history,
    native,
  });
  const env = {
    app,
    document,
    root,
    window,
    location,
    history,
    storage,
    scheduler,
    fetch: fetchImpl,
    EventSource: FakeEventSource,
    ready: null,
  };
  if (typeof onMount === "function") {
    onMount(env);
  }
  env.ready = app.start();
  return env;
}

test("web 配对、收件箱分组、会话往返与 Antigravity 关联协作抽屉", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(401, { error: { code: "session_expired", message: "需要配对" } });
    }
    if (request.url === "/mobile/v1/pair" && request.method === "POST") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-1",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a") {
      return jsonResponse(200, {
        selected: { key: "run-1" },
        activeCount: 1,
        runs: [
          {
            runId: "run-1",
            title: "关联子任务",
            status: "running",
            project: "weclaw",
            repo: "weclaw",
            summary: "子任务简报",
            activity: [{ text: "正在执行", time: "2026-12-16T00:00:00Z" }],
          },
        ],
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-1") {
      return jsonResponse(200, {
        selected: {
          key: "run-1",
          summaryTitle: "关联子任务",
          status: "running",
          project: "weclaw",
          stages: [{ name: "分析", status: "running" }],
          briefText: "子任务简报",
          outputText: "子任务结论",
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();

  assert.equal(env.app.getState().screen, "unpaired");
  const codeInput = find(env.root, (node) => node.tagName === "INPUT" && node.getAttribute("id") === "pair-code");
  assert.ok(codeInput);
  codeInput.value = "12345678";
  const form = find(env.root, (node) => node.tagName === "FORM");
  fire(form, "submit");
  await flush();

  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().features.aiRuns, true);
  assert.equal(env.app.getState().paired, true);
  const pairCall = env.fetch.calls.find((call) => call.url === "/mobile/v1/pair");
  assert.ok(pairCall);
  assert.equal(pairCall.method, "POST");
  assert.equal(pairCall.credentials, "same-origin");
  assert.equal(pairCall.headers["Content-Type"], "application/json");
  assert.equal(pairCall.headers["X-WeClaw-CSRF"], undefined);
  const pairBody = JSON.parse(pairCall.body);
  assert.equal(pairBody.clientType, "web");
  assert.equal(pairBody.code, "12345678");

  assert.equal(env.EventSource.active().length, 1);
  const inboxStream = env.EventSource.latest();
  assert.equal(inboxStream.url, "/mobile/v1/inbox/events");
  inboxStream.emit("snapshot", {
    sources: {
      codex: { status: "ok", available: true },
      antigravity: { status: "down", available: false, error_code: "sidecar_unavailable" },
    },
    items: [
      {
        kind: "codex",
        id: "thread-1",
        title: "待审批任务",
        state: "running",
        attention: "approval",
        updatedAt: "2026-12-16T03:00:00Z",
      },
      {
        kind: "antigravity",
        id: "conv-a",
        title: "AG 会话",
        state: "running",
        attention: "none",
        updatedAt: "2026-12-16T02:00:00Z",
      },
      {
        kind: "codex",
        id: "thread-2",
        title: "已空闲任务",
        state: "idle",
        attention: "none",
        updatedAt: "2026-12-16T01:00:00Z",
      },
    ],
  });
  await flush();
  assert.match(env.root.textContent, /Antigravity 桌面 来源不可用/);
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.match(env.root.textContent, /其他会话/);
  assert.match(env.root.textContent, /待处理 1/);
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-1");
  const sidebarToggleDot = findByClass(env.root, "sidebar-pending-dot");
  assert.ok(sidebarToggleDot);
  assert.equal(sidebarToggleDot.hidden, false);

  const pendingItem = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "thread-1",
  );
  assert.ok(pendingItem);
  pendingItem.click();
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(inboxStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);
  const codexStream = env.EventSource.latest();
  assert.equal(codexStream.url, "/mobile/v1/sessions/codex/thread-1/events");
  codexStream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Thread One",
    state: "running",
    attention: "none",
    activeTurnId: "turn-1",
    capabilities: { send: true, interrupt: true, respond: true },
    progress: ["步骤一"],
    latestReply: "**回复**",
  });
  await flush();
  assert.equal(env.app.getState().session.title, "Thread One");
  const sessionStopButton = findAction(env.root, "interrupt");
  assert.equal(sessionStopButton.hidden, false);
  assert.equal(sessionStopButton.disabled, false);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("aria-label"), "停止");
  assert.match(env.root.textContent, /步骤一/);
  assert.equal(find(env.root, (node) => node.tagName === "STRONG").textContent, "回复");

  const sessionTop = findByClass(env.root, "session-top");
  const openSidebarButton = find(
    sessionTop,
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(openSidebarButton);
  openSidebarButton.click();
  findFilterButton(env.root, "antigravity").click();
  const agItem = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-a",
  );
  assert.ok(agItem);
  agItem.click();
  await flush();
  assert.equal(env.app.getState().inboxFilter, "antigravity");
  assert.equal(codexStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);
  assert.equal(env.app.getState().screen, "session");
  const agStream = env.EventSource.latest();
  assert.equal(agStream.url, "/mobile/v1/sessions/antigravity/conv-a/events");
  assert.equal(agStream.closed, false);
  agStream.emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const relatedCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/runs?conversationId=conv-a",
  );
  assert.ok(relatedCall);
  assert.equal(relatedCall.credentials, "same-origin");
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  assert.equal(capsule.textContent.trim(), "协作");
  assert.ok(find(capsule, (node) => hasClass(node, "pulse-dot")));
  const collabStrip = findByClass(env.root, "collab-strip");
  assert.ok(collabStrip);
  assert.equal(collabStrip.hidden, false);
  assert.match(collabStrip.textContent, /协作/);
  assert.match(collabStrip.textContent, /执行中/);
  assert.match(collabStrip.textContent, /0s/);
  capsule.click();
  await flush();
  const agDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog");
  assert.equal(agDialog.open, true);
  assert.equal(agDialog.getAttribute("closedby"), "any");
  assert.equal(agStream.closed, false);
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.match(agDialog.textContent, /关联子任务/);
  assert.doesNotMatch(agDialog.textContent, /共 1 条/);
  assert.equal(
    env.fetch.calls.some((call) =>
      call.url.includes("selectedRunKey=run-1"),
    ),
    false,
  );
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-1",
  ).click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "detail");
  assert.match(agDialog.textContent, /分析/);
  assert.match(agDialog.textContent, /子任务结论/);
  assert.equal(findButton(agDialog, "简报"), null);
  assert.equal(findButton(agDialog, "Diff"), null);
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
  assert.equal(agStream.closed, false);

  const sessionTop2 = findByClass(env.root, "session-top");
  const openSidebarButton2 = find(
    sessionTop2,
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(openSidebarButton2);
  openSidebarButton2.click();
  findFilterButton(env.root, "codex").click();
  const nextSession = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "thread-2",
  );
  assert.ok(nextSession);
  nextSession.click();
  await flush();
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.equal(agStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);
  assert.equal(env.EventSource.latest().url, "/mobile/v1/sessions/codex/thread-2/events");
  assert.equal(env.app.getState().sessionKey, "codex/thread-2");
  assert.equal(env.app.getState().session, null);
  assert.equal(env.app.getState().sessionProgress.length, 0);
});

test("鸿蒙壳双轨鉴权、#pair= 立即清理、Fetch SSE 解码与 session.revoked 登出", async (t) => {
  let mounted = null;
  let token = "";
  const nativeCalls = { setToken: [], clearToken: 0 };
  const native = {
    getBaseUrl: () => "https://mobile.example.com",
    getToken: () => token,
    setToken: (value, baseUrl) => {
      token = value;
      nativeCalls.setToken.push([value, baseUrl]);
    },
    clearToken: () => {
      token = "";
      nativeCalls.clearToken += 1;
    },
    scanPairQR: () => "",
    getPlatform: () => "harmony",
    openHostSwitcher: () => {},
  };
  let pairHashAtFetch = "unset";
  let pairHistoryCallsAtFetch = -1;
  let stream = null;
  let streamCall = null;
  let sessionStream = null;
  const fetchHandler = async (request) => {
    if (request.url === "https://mobile.example.com/mobile/v1/pair" && request.method === "POST") {
      pairHashAtFetch = mounted.location.hash;
      pairHistoryCallsAtFetch = mounted.history.calls.length;
      return jsonResponse(200, {
        device: { id: "native-dev", name: "Mate", client_type: "native", platform: "harmony" },
        deviceToken: "tok-native",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "https://mobile.example.com/mobile/v1/inbox/events" && request.method === "GET") {
      streamCall = request;
      stream = new FakeStream();
      return streamResponse(stream);
    }
    if (
      request.url === "https://mobile.example.com/mobile/v1/sessions/codex/t1/events" &&
      request.method === "GET"
    ) {
      sessionStream = new FakeStream();
      return streamResponse(sessionStream);
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({
    fetchHandler,
    native,
    hash: "#pair=secret-123",
    onMount: (value) => {
      mounted = value;
    },
  });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();

  assert.equal(pairHashAtFetch, "");
  assert.ok(pairHistoryCallsAtFetch >= 1);
  assert.equal(mounted.history.calls[0].url, "/");
  assert.equal(mounted.history.calls[0].hashBefore, "#pair=secret-123");
  assert.deepEqual(nativeCalls.setToken, [["tok-native", "https://mobile.example.com"]]);
  assert.equal(token, "tok-native");

  const pairCall = env.fetch.calls.find((call) => call.url.endsWith("/mobile/v1/pair"));
  assert.ok(pairCall);
  assert.equal(pairCall.credentials, "omit");
  assert.equal(pairCall.headers.Authorization, undefined);
  assert.equal(pairCall.headers["X-WeClaw-CSRF"], undefined);
  assert.equal(pairCall.headers["Content-Type"], "application/json");
  const pairBody = JSON.parse(pairCall.body);
  assert.equal(pairBody.clientType, "native");
  assert.equal(pairBody.platform, "harmony");
  assert.equal(pairBody.secret, "secret-123");
  assert.equal(env.storage.keys().length, 0);

  assert.ok(streamCall);
  assert.equal(streamCall.url, "https://mobile.example.com/mobile/v1/inbox/events");
  assert.equal(streamCall.credentials, "omit");
  assert.equal(streamCall.headers.Authorization, "Bearer tok-native");
  assert.equal(streamCall.headers.Accept, "text/event-stream");
  assert.equal(streamCall.headers["X-WeClaw-CSRF"], undefined);
  assert.ok(stream);
  stream.push(": keepalive\n\n");
  stream.push('id: 7\nevent: snapshot\ndata: {"sources":{"codex":{"status":"ok","available":true}},\n');
  stream.push(
    'data: "items":[{"kind":"codex","id":"t1","title":"Native 流","state":"idle","attention":"none"}]}\n\n',
  );
  await flush();
  assert.match(env.root.textContent, /Native 流/);
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/t1");
  assert.ok(sessionStream);

  sessionStream.push('event: session.revoked\ndata: {"reason":"revoked"}\n\n');
  await flush();
  assert.equal(nativeCalls.clearToken, 1);
  assert.equal(token, "");
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().paired, false);
  assert.match(env.root.textContent, /重新配对/);
  assert.equal(env.storage.keys().length, 0);
  assert.equal(
    env.fetch.calls.filter((call) => call.url.endsWith("/mobile/v1/inbox/events")).length,
    1,
  );
  assert.equal(env.scheduler.pending().length, 0);
});

test("鸿蒙壳 Fetch SSE 返回 401 时立即停止重连并回到配对页", async (t) => {
  let token = "tok-live";
  const native = {
    getBaseUrl: () => "https://mobile.example.com",
    getToken: () => token,
    setToken: (value) => {
      token = value;
    },
    clearToken: () => {
      token = "";
    },
    scanPairQR: () => {},
    getPlatform: () => "harmony",
  };
  const fetchHandler = async (request) => {
    if (request.url === "https://mobile.example.com/mobile/v1/session") {
      return jsonResponse(200, {
        device: { id: "native-dev", name: "Mate", client_type: "native" },
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "https://mobile.example.com/mobile/v1/inbox/events") {
      return jsonResponse(401, { error: { code: "session_expired", message: "设备会话已过期" } });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler, native });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(token, "");
  assert.match(env.root.textContent, /设备会话已过期，请重新配对/);
  assert.equal(
    env.fetch.calls.filter((call) => call.url.endsWith("/mobile/v1/inbox/events")).length,
    1,
  );
  assert.equal(env.scheduler.pending().length, 0);
});

test("切换会话立即取消在途请求，迟到响应与错误不覆盖新会话", async (t) => {
  const relatedA = deferred();
  const sendA = deferred();
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a") {
      return relatedA.promise;
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-b") {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [{ runId: "run-b", title: "B 关联", status: "idle", project: "proj-b" }],
      });
    }
    if (request.url === "/mobile/v1/sessions/antigravity/conv-a/messages" && request.method === "POST") {
      return sendA.promise;
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: { antigravity: { status: "ok", available: true } },
    items: [
      { kind: "antigravity", id: "conv-a", title: "A 会话", state: "idle", attention: "none" },
      { kind: "antigravity", id: "conv-b", title: "B 会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-a").click();
  await flush();
  assert.equal(env.app.getState().sessionKey, "antigravity/conv-a");
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "A 会话",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const relatedCallA = env.fetch.calls.find((call) => call.url.includes("conversationId=conv-a"));
  assert.ok(relatedCallA);
  assert.equal(relatedCallA.signal.aborted, false);

  const composerInput = findByClass(env.root, "composer-js") || find(env.root, (node) => node.tagName === "TEXTAREA");
  composerInput.value = "A 消息";
  fire(composerInput, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  assert.equal(env.app.getState().composerBusy, true);
  assert.equal(env.app.getState().sessionKey, "antigravity/conv-a");
  const sendCallA = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/sessions/antigravity/conv-a/messages",
  );
  assert.ok(sendCallA);
  assert.equal(sendCallA.signal.aborted, false);

  const sessionToggle = find(
    findByClass(env.root, "session-top"),
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(sessionToggle);
  sessionToggle.click();
  const convBItem = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-b",
  );
  assert.ok(convBItem);
  convBItem.click();
  await flush();
  assert.equal(relatedCallA.signal.aborted, true);
  assert.equal(sendCallA.signal.aborted, true);
  assert.equal(env.app.getState().sessionKey, "antigravity/conv-b");
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-b",
    title: "B 会话",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const relatedCallB = env.fetch.calls.find((call) => call.url.includes("conversationId=conv-b"));
  assert.ok(relatedCallB);
  await flush();
  assert.equal(env.app.getState().agRuns.runs[0].title, "B 关联");
  const composerInputB = find(env.root, (node) => node.tagName === "TEXTAREA");
  composerInputB.value = "B 草稿";
  fire(composerInputB, "input");

  relatedA.resolve(
    jsonResponse(200, {
      activeCount: 1,
      runs: [{ runId: "run-a", title: "A 迟到", status: "running", project: "proj-a" }],
    }),
  );
  sendA.reject(new Error("late network failure"));
  await flush();
  assert.equal(env.app.getState().sessionKey, "antigravity/conv-b");
  assert.equal(env.app.getState().agRuns.runs[0].title, "B 关联");
  assert.equal(env.app.getState().composerText, "B 草稿");
  assert.equal(composerInputB.value, "B 草稿");
  assert.equal(env.app.getState().composerBusy, false);
  assert.equal(env.app.getState().sessionError, "");
  assert.equal(env.app.getState().sessionNotice, "");
  assert.equal(env.app.getState().toast, "");
  assert.equal(env.fetch.calls.filter((call) => call.url.includes("conversationId=conv-a")).length, 1);
  assert.equal(env.fetch.calls.filter((call) => call.url.includes("conversationId=conv-b")).length, 1);
  assert.equal(
    env.fetch.calls.filter((call) => call.url === "/mobile/v1/sessions/antigravity/conv-a/messages").length,
    1,
  );
});

test("会话接管：审批问答表单、发送去重、delivery_unknown、中断确认与 await_desktop", async (t) => {
  const interruptDeferred = deferred();
  const approvalDeferred = deferred();
  const sendDeferred = deferred();
  let approvalCalls = 0;
  let messageCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/sessions/codex/thread-1" && request.method === "GET") {
      return jsonResponse(200, {
        kind: "codex",
        id: "thread-1",
        title: "Thread One",
        state: "idle",
        attention: "none",
        capabilities: { send: true, interrupt: true, respond: true },
      });
    }
    if (request.url === "/mobile/v1/sessions/codex/thread-1/interrupt" && request.method === "POST") {
      return interruptDeferred.promise;
    }
    if (request.url === "/mobile/v1/sessions/codex/thread-1/interactions/int-approval" && request.method === "POST") {
      approvalCalls += 1;
      if (approvalCalls === 1) {
        return approvalDeferred.promise;
      }
      return jsonResponse(409, { error: { code: "interaction_resolved", message: "交互已处理" } });
    }
    if (request.url === "/mobile/v1/sessions/codex/thread-1/interactions/int-input" && request.method === "POST") {
      return jsonResponse(409, { error: { code: "interaction_resolved", message: "交互已处理" } });
    }
    if (request.url === "/mobile/v1/sessions/codex/thread-1/messages" && request.method === "POST") {
      messageCalls += 1;
      if (messageCalls === 1) {
        return sendDeferred.promise;
      }
      return jsonResponse(409, { error: { code: "delivery_unknown", message: "结果未知" } });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: {},
    items: [{ kind: "codex", id: "thread-1", title: "Thread One", state: "running", attention: "approval" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-1").click();
  await flush();
  const sessionStream = env.EventSource.latest();
  sessionStream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Thread One",
    state: "running",
    attention: "approval",
    activeTurnId: "turn-9",
    capabilities: { send: true, interrupt: true, respond: true },
    progress: ["<script>alert(1)</script> 进度"],
    latestReply: "**安全** <img src=x onerror=alert(1)> [坏](javascript:alert(1))",
    interactions: [
      {
        id: "int-approval",
        kind: "approval",
        prompt: "需要审批",
        options: [
          { id: "allow", label: "允许" },
          { id: "deny", label: "拒绝" },
        ],
      },
      {
        id: "int-input",
        kind: "user_input",
        prompt: "请回答问题",
        questions: [
          {
            id: "q1",
            header: "选择",
            prompt: "选哪个？",
            options: [
              { id: "opt-a", label: "选项 A" },
              { id: "opt-b", label: "选项 B" },
            ],
          },
          { id: "q2", prompt: "补充说明" },
        ],
      },
    ],
  });
  await flush();
  assert.equal(findAll(env.root, (node) => node.tagName === "SCRIPT" || node.tagName === "IMG").length, 0);
  assert.match(env.root.textContent, /<script>alert\(1\)<\/script>/);
  assert.match(env.root.textContent, /<img src=x onerror=alert\(1\)>/);
  assert.equal(
    findAll(env.root, (node) => node.tagName === "A" && String(node.getAttribute("href")).startsWith("javascript:")).length,
    0,
  );

  const findInteraction = (id) =>
    find(
      env.root,
      (node) => node.tagName === "DIV" && node.getAttribute("data-interaction-id") === id,
    );

  let inputCard = findInteraction("int-input");
  assert.ok(inputCard);
  findButton(inputCard, "提交回答").click();
  await flush();
  inputCard = findInteraction("int-input");
  assert.match(inputCard.textContent, /请回答所有问题/);
  assert.equal(
    env.fetch.calls.filter((call) => call.url.endsWith("/interactions/int-input")).length,
    0,
  );
  const optionA = find(inputCard, (node) => node.tagName === "INPUT" && node.value === "opt-a");
  optionA.checked = true;
  fire(optionA, "change");
  const freeInput = find(inputCard, (node) => node.tagName === "INPUT" && node.type === "text");
  freeInput.value = "说明文本";
  fire(freeInput, "input");
  findButton(inputCard, "提交回答").click();
  await flush();
  assert.equal(findInteraction("int-input"), null);

  const approvalCard = findInteraction("int-approval");
  assert.ok(approvalCard);
  findButton(approvalCard, "允许").click();
  await flush();
  const pendingCard = findInteraction("int-approval");
  for (const button of findAll(pendingCard, (node) => node.tagName === "BUTTON")) {
    assert.equal(button.disabled, true);
  }
  approvalDeferred.resolve(
    jsonResponse(503, { error: { code: "daemon_unavailable", message: "Codex 交互提交失败" } }),
  );
  await flush();
  const restoredCard = findInteraction("int-approval");
  assert.match(restoredCard.textContent, /桌面端 Codex 暂未连接/);
  for (const button of findAll(restoredCard, (node) => node.tagName === "BUTTON")) {
    assert.equal(button.disabled, false);
  }
  findButton(restoredCard, "拒绝").click();
  await flush();
  assert.equal(findInteraction("int-approval"), null);

  const stopButton = findAction(env.root, "interrupt");
  assert.equal(stopButton.disabled, false);
  stopButton.click();
  const interruptDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "interrupt-dialog");
  assert.equal(interruptDialog.open, true);
  assert.equal(interruptDialog.getAttribute("closedby"), "any");
  fire(interruptDialog, "cancel");
  assert.equal(interruptDialog.open, false);
  assert.equal(
    env.fetch.calls.filter((call) => call.url.endsWith("/interrupt")).length,
    0,
  );
  findAction(env.root, "interrupt").click();
  assert.equal(interruptDialog.open, true);
  findButton(interruptDialog, "确认停止").click();
  await flush();
  const interruptCall = env.fetch.calls.find((call) => call.url.endsWith("/interrupt"));
  assert.ok(interruptCall);
  assert.equal(interruptCall.credentials, "same-origin");
  assert.equal(interruptCall.headers["X-WeClaw-CSRF"], "csrf-session");
  assert.equal(interruptCall.headers["Content-Type"], "application/json");
  assert.deepEqual(JSON.parse(interruptCall.body), { expectedTurnId: "turn-9" });
  assert.equal(findButton(interruptDialog, "停止中…").disabled, true);
  interruptDeferred.resolve(jsonResponse(202, { accepted: true, turnId: "turn-9" }));
  await flush();
  assert.equal(interruptDialog.open, false);
  assert.equal(env.app.getState().interruptBusy, true);
  assert.equal(findAction(env.root, "interrupt").disabled, true);
  assert.equal(findAction(env.root, "interrupt").getAttribute("aria-label"), "正在停止");
  sessionStream.emit("turn.terminal", { turnId: "turn-9", state: "idle" });
  await flush();
  assert.equal(env.app.getState().interruptBusy, false);
  assert.equal(findAction(env.root, "interrupt"), null);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("data-action"), "send");
  assert.equal(findByClass(env.root, "composer-send").getAttribute("aria-label"), "发送");
  assert.equal(findByClass(env.root, "composer-send").disabled, true);
  env.app.getState().stopGuardUntil = 0;

  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  let sendButton = findByClass(env.root, "composer-send");
  textarea.value = "继续修复";
  fire(textarea, "input");
  sendButton.click();
  await flush();
  assert.equal(env.app.getState().composerBusy, true);
  assert.equal(sendButton.disabled, true);
  assert.equal(sendButton.getAttribute("aria-label"), "发送中");
  const firstSendCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/sessions/codex/thread-1/messages",
  );
  assert.ok(firstSendCall);
  assert.equal(firstSendCall.credentials, "same-origin");
  assert.equal(firstSendCall.headers["X-WeClaw-CSRF"], "csrf-session");
  assert.equal(firstSendCall.headers["Content-Type"], "application/json");
  const firstBody = JSON.parse(firstSendCall.body);
  assert.equal(firstBody.text, "继续修复");
  assert.ok(firstBody.clientMessageId);
  sendDeferred.resolve(jsonResponse(202, { accepted: true, action: "steer", clientMessageId: firstBody.clientMessageId }));
  await flush();
  assert.equal(env.app.getState().composerBusy, false);
  assert.equal(textarea.value, "");
  assert.equal(textarea.rows, 1);

  textarea.value = "再来一次";
  fire(textarea, "input");
  sendButton = findByClass(env.root, "composer-send");
  sendButton.click();
  await flush();
  assert.equal(env.app.getState().composerBusy, false);
  assert.match(env.app.getState().sessionNotice, /结果未确认，不自动重发/);
  assert.equal(textarea.value, "再来一次");
  assert.equal(
    env.fetch.calls.filter((call) => call.url === "/mobile/v1/sessions/codex/thread-1/messages").length,
    2,
  );
  const noticeBanner = findByClass(env.root, "notice-banner");
  assert.equal(noticeBanner.hidden, false);
  assert.match(noticeBanner.textContent, /结果未确认，不自动重发/);
  findButton(noticeBanner, "刷新会话").click();
  await flush();
  assert.equal(env.app.getState().sessionNotice, "");
  assert.equal(env.app.getState().session.state, "idle");

  sessionStream.emit("turn.progress", { text: "等待桌面端回答", awaitDesktop: true });
  await flush();
  const awaitBanner = findByClass(env.root, "await-banner");
  assert.equal(awaitBanner.hidden, false);
  const lockedTextarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  assert.equal(lockedTextarea.disabled, true);
  assert.equal(findByClass(env.root, "composer-send").disabled, true);
});

test("await_desktop 恢复信号解锁输入，空终态保持锁定语义", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-a", title: "AG 桌面", state: "idle", attention: "none" }],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-a",
  ).click();
  await flush();
  const sessionStream = env.EventSource.latest();
  sessionStream.emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 桌面",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const awaitBanner = findByClass(env.root, "await-banner");
  let textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  let sendButton = findByClass(env.root, "composer-send");
  assert.equal(awaitBanner.hidden, true);
  assert.equal(textarea.disabled, false);
  assert.equal(sendButton.disabled, true);
  textarea.value = "草稿";
  fire(textarea, "input");
  sendButton = findByClass(env.root, "composer-send");
  assert.equal(sendButton.disabled, false);

  sessionStream.emit("turn.progress", { text: "等待桌面端回答", awaitDesktop: true });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  assert.equal(env.app.getState().session.attention, "await_desktop");
  assert.equal(awaitBanner.hidden, false);
  assert.equal(textarea.disabled, true);
  assert.equal(sendButton.disabled, true);

  sessionStream.emit("turn.terminal", { state: "idle" });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  assert.equal(env.app.getState().session.attention, "await_desktop");
  assert.equal(awaitBanner.hidden, false);
  assert.equal(textarea.disabled, true);
  assert.equal(sendButton.disabled, true);

  sessionStream.emit("turn.reply", { text: "桌面端已回答" });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, false);
  assert.equal(env.app.getState().session.attention, "none");
  assert.equal(awaitBanner.hidden, true);
  assert.equal(textarea.disabled, false);
  assert.equal(sendButton.disabled, false);
  assert.match(env.root.textContent, /桌面端已回答/);

  sessionStream.emit("turn.progress", { text: "再次等待", awaitDesktop: true });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  assert.equal(textarea.disabled, true);
  sessionStream.emit("turn.terminal", { state: "idle" });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  sessionStream.emit("turn.started", { offset: 12 });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, false);
  assert.equal(env.app.getState().session.attention, "none");
  assert.equal(awaitBanner.hidden, true);
  assert.equal(textarea.disabled, false);
  assert.equal(sendButton.disabled, false);

  sessionStream.emit("turn.progress", { text: "等待桌面端回答", awaitDesktop: true });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  sessionStream.emit("turn.progress", { text: "错误提示", error: true });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, true);
  assert.equal(textarea.disabled, true);
  sessionStream.emit("turn.progress", { text: "桌面端继续", awaitDesktop: false });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, false);
  assert.equal(env.app.getState().session.attention, "none");
  assert.equal(textarea.disabled, false);

  sessionStream.emit("turn.progress", { text: "等待桌面端回答", awaitDesktop: true });
  await flush();
  sessionStream.emit("turn.terminal", { state: "idle", cancelled: true });
  await flush();
  assert.equal(env.app.getState().session.awaitDesktop, false);
  assert.equal(env.app.getState().session.attention, "none");
  assert.equal(textarea.disabled, false);
});

test("交互解决后重算会话 attention 并清除待审批/待回答徽标", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (
      request.url === "/mobile/v1/sessions/codex/thread-1/interactions/i-approval-2" &&
      request.method === "POST"
    ) {
      return jsonResponse(409, { error: { code: "interaction_resolved", message: "交互已处理" } });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "codex", id: "thread-1", title: "Thread One", state: "running", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-1").click();
  await flush();
  const sessionStream = env.EventSource.latest();
  sessionStream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Thread One",
    state: "running",
    attention: "none",
    activeTurnId: "turn-1",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  const sessionTop = findByClass(env.root, "session-top");
  const stateBadgeText = () =>
    find(sessionTop, (node) => node.tagName === "SPAN" && hasClass(node, "badge")).textContent.trim();
  const findInteraction = (id) =>
    find(env.root, (node) => node.tagName === "DIV" && node.getAttribute("data-interaction-id") === id);

  sessionStream.emit("interaction.pending", {
    id: "i-approval",
    kind: "approval",
    prompt: "需要批准",
    options: [{ id: "ok", label: "同意" }],
  });
  sessionStream.emit("interaction.pending", {
    id: "i-input",
    kind: "user_input",
    prompt: "需要回答",
    questions: [{ id: "q1", prompt: "补充说明" }],
  });
  await flush();
  assert.equal(env.app.getState().session.attention, "approval");
  assert.equal(stateBadgeText(), "待审批");

  sessionStream.emit("interaction.resolved", { interactionId: "i-approval", status: "resolved" });
  await flush();
  assert.equal(findInteraction("i-approval"), null);
  assert.ok(findInteraction("i-input"));
  assert.equal(env.app.getState().session.attention, "user_input");
  assert.equal(stateBadgeText(), "待回答");

  sessionStream.emit("interaction.resolved", { interactionId: "i-input", status: "resolved" });
  await flush();
  assert.equal(findInteraction("i-input"), null);
  assert.equal(env.app.getState().session.attention, "none");
  assert.doesNotMatch(stateBadgeText(), /待审批|待回答/);

  sessionStream.emit("interaction.pending", {
    id: "i-approval-2",
    kind: "approval",
    prompt: "再次批准",
    options: [{ id: "ok", label: "同意" }],
  });
  await flush();
  assert.equal(env.app.getState().session.attention, "approval");
  assert.equal(stateBadgeText(), "待审批");
  findButton(findInteraction("i-approval-2"), "同意").click();
  await flush();
  assert.equal(findInteraction("i-approval-2"), null);
  assert.equal(env.app.getState().session.attention, "none");
  assert.doesNotMatch(stateBadgeText(), /待审批|待回答/);
});

test("桥接解析、状态纯函数与 XSS 安全渲染回归", () => {
  assert.equal(validatePairCode("12345678"), true);
  assert.equal(validatePairCode("1234"), false);
  const sections = inboxSections({
    items: [
      { kind: "codex", id: "p", state: "running", attention: "approval", updatedAt: "2026-12-16T00:00:00Z" },
      { kind: "codex", id: "r", state: "running", attention: "none", updatedAt: "2026-12-16T00:00:00Z" },
      { kind: "codex", id: "i", state: "idle", attention: "none", updatedAt: "2026-12-16T00:00:00Z" },
    ],
  });
  assert.deepEqual(sections.pending.map((item) => item.id), ["p"]);
  assert.deepEqual(sections.running.map((item) => item.id), ["r"]);
  assert.deepEqual(sections.recent.map((item) => item.id), ["i"]);
  assert.deepEqual(
    pendingCountByKind({
      items: [
        { kind: "antigravity", attention: "approval" },
        { kind: "antigravity", attention: "none" },
        { kind: "codex", attention: "await_desktop" },
        { kind: "codex", attention: "none" },
        { kind: "other", attention: "approval" },
      ],
    }),
    { agy: 0, antigravity: 1, codex: 1 },
  );
  const groupedByProject = groupInboxByProject(
    [
      {
        kind: "antigravity",
        id: "a1",
        title: "空闲",
        state: "idle",
        attention: "none",
        workspace: "/p/weclaw",
        updatedAt: 1000000,
      },
      {
        kind: "antigravity",
        id: "a2",
        title: "运行",
        state: "running",
        attention: "none",
        workspace: "/p/weclaw",
        updatedAt: 2000000,
      },
      {
        kind: "antigravity",
        id: "a3",
        title: "待处理",
        state: "running",
        attention: "approval",
        workspace: "/p/weclaw",
        updatedAt: 1500000,
      },
      {
        kind: "antigravity",
        id: "a4",
        title: "无项目",
        state: "idle",
        attention: "none",
        workspace: "",
        updatedAt: 3000000,
      },
      {
        kind: "antigravity",
        id: "a5",
        title: "其他旧",
        state: "idle",
        attention: "none",
        workspace: "/p/other",
        updatedAt: 2500000,
      },
      {
        kind: "antigravity",
        id: "a6",
        title: "其他新",
        state: "idle",
        attention: "none",
        workspace: "/p/other",
        updatedAt: 4000000,
      },
      {
        kind: "codex",
        id: "c1",
        title: "另一来源",
        state: "idle",
        attention: "approval",
        workspace: "/p/weclaw",
        updatedAt: 9000000,
      },
    ],
    { kind: "antigravity", activeSessionKey: "antigravity/a2" },
  );
  assert.deepEqual(groupedByProject.map((project) => project.key), ["other", "weclaw", "__other__"]);
  const weclawGroup = groupedByProject.find((project) => project.key === "weclaw");
  assert.deepEqual(weclawGroup.items.map((item) => item.id), ["a3", "a2", "a1"]);
  assert.equal(weclawGroup.pendingCount, 1);
  assert.equal(weclawGroup.runningCount, 1);
  assert.equal(weclawGroup.latestUpdatedAt, 2000000 * 1000);
  assert.equal(weclawGroup.containsActive, true);
  const otherProjectGroup = groupedByProject.find((project) => project.key === "other");
  assert.deepEqual(otherProjectGroup.items.map((item) => item.id), ["a6", "a5"]);
  const otherSessionsGroup = groupedByProject.at(-1);
  assert.equal(otherSessionsGroup.isOther, true);
  assert.equal(otherSessionsGroup.label, "其他会话");
  assert.deepEqual(otherSessionsGroup.items.map((item) => item.id), ["a4"]);
  assert.deepEqual(
    groupInboxByProject(
      [
        { kind: "antigravity", id: "x1", title: "Alpha", workspace: "/p/weclaw" },
        { kind: "antigravity", id: "x2", title: "Beta", workspace: "/p/other" },
      ],
      { kind: "antigravity", query: "other" },
    ).map((project) => project.key),
    ["other"],
  );

  const extracted = extractRunsPayload({
    activeCount: 2,
    runs: [
      { runId: "a", status: "running", project: "weclaw", worktree: "feature-x" },
      { runId: "b", status: "idle", project: "weclaw", repoRoot: "/path/to/repo" },
    ],
  });
  assert.equal(extracted.activeCount, 2);
  assert.equal(extracted.runs[0].location.label, "wt:feature-x");
  assert.equal(extracted.runs[1].location.label, "主仓");
  assert.deepEqual(extracted.projects, ["weclaw"]);

  const events = [];
  const location = { pathname: "/", search: "?a=1", hash: "#pair=secret-xyz" };
  const history = {
    replaceState(_state, _title, url) {
      events.push(["replaceState", url]);
    },
  };
  assert.deepEqual(extractPairFromLocation(location, history), { secret: "secret-xyz", pairId: "" });
  assert.deepEqual(events, [["replaceState", "/?a=1"]]);

  const parsed = [];
  const parser = createSSEParser((event) => parsed.push(event));
  parser.push(": keepalive\n\nid: 3\nevent: snapshot\ndata: {\"a\":\n");
  parser.push("data: 1}\n\n");
  parser.flush();
  assert.equal(parsed.length, 1);
  assert.equal(parsed[0].event, "snapshot");
  assert.equal(parsed[0].id, "3");
  assert.equal(parsed[0].data, '{"a":\n1}');

  const document = new FakeDocument();
  const markdown = [
    "# 标题",
    "",
    "**粗体** *斜体* `code`",
    "",
    "[安全](https://example.com/a)",
    "[坏](javascript:alert(1))",
    "[数据](data:text/html,<script>alert(1)</script>)",
    "",
    "- 项一",
    "- 项二",
    "",
    "> 引用",
    "",
    "```js",
    'const x = "<script>alert(1)</script>";',
    "```",
    "",
    "<script>alert('x')</script>",
    "<img src=x onerror=alert(1)>",
  ].join("\n");
  const markdownView = renderMarkdown(document, markdown);
  assert.equal(findAll(markdownView, (node) => node.tagName === "SCRIPT" || node.tagName === "IMG").length, 0);
  assert.match(markdownView.textContent, /<script>alert\('x'\)<\/script>/);
  assert.match(markdownView.textContent, /<img src=x onerror=alert\(1\)>/);
  const safeLink = find(markdownView, (node) => node.tagName === "A");
  assert.ok(safeLink);
  assert.equal(safeLink.getAttribute("href"), "https://example.com/a");
  assert.equal(safeLink.getAttribute("target"), "_blank");
  assert.equal(safeLink.getAttribute("rel"), "noopener noreferrer");
  assert.equal(
    findAll(
      markdownView,
      (node) =>
        node.tagName === "A" &&
        (String(node.getAttribute("href")).startsWith("javascript:") ||
          String(node.getAttribute("href")).startsWith("data:")),
    ).length,
    0,
  );
  assert.ok(findButton(markdownView, "复制"));
  assert.ok(find(markdownView, (node) => node.tagName === "CODE" && node.textContent.includes('const x = "<script>')));

  const diffView = renderDiff(document, {
    diffMode: "committed",
    truncated: true,
    files: [
      {
        path: "<img src=x onerror=alert(1)>.js",
        status: "modified",
        patch: "@@ -1 +1 @@\n-<script>alert(1)</script>\n+<img src=x onerror=alert(1)>",
      },
      {
        path: "<script>evil.js</script>",
        status: "??",
        untracked: true,
        patch: "LEAK_SECRET",
      },
    ],
  });
  assert.equal(findAll(diffView, (node) => node.tagName === "SCRIPT" || node.tagName === "IMG").length, 0);
  assert.match(diffView.textContent, /提交区间变更/);
  assert.match(diffView.textContent, /Diff 已截断/);
  assert.match(diffView.textContent, /<img src=x onerror=alert\(1\)>\.js/);
  assert.match(diffView.textContent, /<script>evil\.js<\/script>/);
  assert.match(diffView.textContent, /未跟踪文件（安全策略不展示正文）/);
  assert.doesNotMatch(diffView.textContent, /LEAK_SECRET/);
  assert.match(diffView.textContent, /\+1/);
  assert.match(diffView.textContent, /-1/);
  assert.match(diffView.textContent, /2 个文件/);
  assert.ok(find(diffView, (node) => hasClass(node, "diff-file-stats")));
  const icon = svgIcon(document, "search");
  assert.equal(icon.tagName, "SVG");
  assert.equal(icon.getAttribute("viewBox"), "0 0 24 24");
  assert.equal(icon.getAttribute("fill"), "none");
  assert.equal(icon.getAttribute("stroke"), "currentColor");
  assert.equal(icon.getAttribute("stroke-width"), "1.8");
  assert.equal(icon.getAttribute("aria-hidden"), "true");
  assert.ok(icon.childNodes.length > 0);
  for (const name of ["sidebar", "refresh", "close", "folder", "chevron-down"]) {
    const namedIcon = svgIcon(document, name);
    assert.equal(namedIcon.tagName, "SVG");
    assert.ok(namedIcon.childNodes.length > 0);
  }

  assert.equal(pickInitialSession({ items: [] }), null);
  const picked = pickInitialSession({
    items: [
      {
        kind: "codex",
        id: "running-1",
        state: "running",
        attention: "none",
        updatedAt: "2026-12-16T01:00:00Z",
      },
      {
        kind: "codex",
        id: "pending-1",
        state: "running",
        attention: "approval",
        updatedAt: "2026-12-16T00:00:00Z",
      },
      {
        kind: "codex",
        id: "recent-1",
        state: "idle",
        attention: "none",
        updatedAt: "2026-12-16T02:00:00Z",
      },
    ],
  });
  assert.equal(picked.id, "pending-1");
});

test("收件箱：双源切换、行内去噪、搜索过滤与项目内 5 条折叠展开", async (t) => {
  const now = Date.now();
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const recentItems = Array.from({ length: 18 }, (_, index) => ({
    kind: "codex",
    id: `recent-${index}`,
    title: `最近任务 ${index + 1}`,
    state: "idle",
    attention: "none",
    workspace: "/Users/alice/Desktop/weclaw",
    updatedAt: new Date(now).toISOString(),
  }));
  env.EventSource.latest().emit("snapshot", {
    sources: { codex: { status: "ok", available: true } },
    items: [
      {
        kind: "codex",
        id: "pending-1",
        title: "修复登录问题",
        state: "running",
        attention: "approval",
        workspace: "/Users/alice/Desktop/weclaw",
        updatedAt: new Date(now - 5 * 60 * 1000).toISOString(),
      },
      {
        kind: "antigravity",
        id: "ag-1",
        title: "AG 运行任务",
        state: "running",
        attention: "none",
        workspace: "/Users/alice/projects/other-app",
        updatedAt: Math.floor((now - 90 * 60 * 1000) / 1000),
      },
      ...recentItems,
    ],
  });
  await flush();

  const banner = findByClass(env.root, "sources-banner");
  assert.equal(banner.hidden, true);
  assert.doesNotMatch(env.root.textContent, /来源连接正常|\/Users\/alice/);
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/pending-1");
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.match(env.root.textContent, /weclaw/);
  assert.doesNotMatch(env.root.textContent, /other-app/);
  assert.equal(
    find(env.root, (node) => node.tagName === "SELECT" && node.getAttribute("data-filter") === "inbox-project"),
    null,
  );
  assert.equal(findButton(env.root, "全部"), null);
  const statusDot = findByClass(env.root, "status-dot");
  assert.ok(statusDot);
  assert.doesNotMatch(statusDot.className, /warn/);

  const findItem = (id) =>
    find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === id);
  const pendingButton = findItem("pending-1");
  assert.ok(pendingButton);
  assert.match(pendingButton.textContent, /待审批/);
  assert.doesNotMatch(pendingButton.textContent, /weclaw|Codex/);
  assert.ok(find(pendingButton, (node) => hasClass(node, "inbox-anchor") && hasClass(node, "pending")));
  const findProjectGroup = (key) =>
    find(
      env.root,
      (node) => hasClass(node, "project-group") && node.getAttribute("data-project-key") === key,
    );
  const projectHeader = find(
    findProjectGroup("weclaw"),
    (node) => node.getAttribute("data-action") === "toggle-project",
  );
  assert.ok(projectHeader);
  assert.equal(projectHeader.getAttribute("aria-expanded"), "true");
  const countItemsIn = (node) =>
    findAll(node, (child) => child.tagName === "BUTTON" && hasClass(child, "inbox-item")).length;
  const weclawGroup = findProjectGroup("weclaw");
  assert.equal(countItemsIn(weclawGroup), 5);
  const expandButton = findButton(weclawGroup, "展开其余 14 条");
  assert.ok(expandButton);
  assert.equal(expandButton.getAttribute("data-action"), "expand-project");
  expandButton.click();
  assert.equal(countItemsIn(findProjectGroup("weclaw")), 19);
  assert.equal(findButton(findProjectGroup("weclaw"), "展开其余 14 条"), null);

  findFilterButton(env.root, "antigravity").click();
  assert.equal(env.app.getState().inboxFilter, "antigravity");
  const codexFilter = findFilterButton(env.root, "codex");
  const codexBadge = find(codexFilter, (node) => hasClass(node, "filter-pending-badge"));
  assert.ok(codexBadge);
  assert.equal(codexBadge.hidden, false);
  assert.equal(codexBadge.textContent, "1");
  const agButton = findItem("ag-1");
  assert.ok(agButton);
  assert.doesNotMatch(agButton.textContent, /other-app|AG 桌面/);
  assert.match(agButton.textContent, /1 小时前/);
  assert.ok(find(agButton, (node) => hasClass(node, "inbox-anchor") && hasClass(node, "running")));
  assert.ok(find(agButton, (node) => hasClass(node, "pulse-dot")));
  const antigravityFilter = findFilterButton(env.root, "antigravity");
  const agBadge = find(antigravityFilter, (node) => hasClass(node, "filter-pending-badge"));
  assert.ok(agBadge);
  assert.equal(agBadge.hidden, true);

  findFilterButton(env.root, "codex").click();
  assert.equal(countItemsIn(findProjectGroup("weclaw")), 19);
  const idleButton = findItem("recent-0");
  assert.ok(idleButton);
  assert.equal(find(idleButton, (node) => hasClass(node, "badge")), null);
  assert.ok(find(idleButton, (node) => hasClass(node, "idle-dot")));
  assert.doesNotMatch(idleButton.textContent, /weclaw|Codex|CX|AG/);
  assert.match(idleButton.textContent, /最近任务 1/);
  assert.match(idleButton.textContent, /刚刚/);

  const searchInput = find(
    env.root,
    (node) => node.tagName === "INPUT" && node.getAttribute("aria-label") === "搜索会话或项目",
  );
  assert.ok(searchInput);
  searchInput.value = "修复登录";
  fire(searchInput, "input");
  let visible = findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item"));
  assert.equal(visible.length, 1);
  assert.equal(visible[0].getAttribute("data-id"), "pending-1");
  assert.equal(findButton(env.root, "展开其余 14 条"), null);

  searchInput.value = "no-such-session";
  fire(searchInput, "input");
  visible = findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item"));
  assert.equal(visible.length, 0);
  assert.equal(findByClass(env.root, "sidebar-empty").textContent, "没有匹配的会话");
  const clearButton = findByClass(env.root, "search-clear");
  assert.equal(clearButton.hidden, false);
  clearButton.click();
  assert.equal(searchInput.value, "");
  assert.equal(env.app.getState().inboxQuery, "");
  assert.equal(clearButton.hidden, true);
  assert.equal(countItemsIn(findProjectGroup("weclaw")), 19);

  findFilterButton(env.root, "antigravity").click();
  searchInput.value = "OTHER-APP";
  fire(searchInput, "input");
  visible = findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item"));
  assert.equal(visible.length, 1);
  assert.equal(visible[0].getAttribute("data-id"), "ag-1");
  clearButton.click();
  assert.equal(env.app.getState().inboxFilter, "antigravity");
});

test("会话页：隐藏外层顶栏、空进度隐藏、Antigravity 隐藏停止且不泄露路径/UUID", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [
      {
        kind: "antigravity",
        id: "ag-uuid-secret-1234",
        title: "AG 会话",
        state: "idle",
        attention: "none",
        workspace: "/Users/alice/Desktop/weclaw",
      },
      {
        kind: "codex",
        id: "codex-thread-uuid-9999",
        title: "Codex 会话",
        state: "idle",
        attention: "none",
        workspace: "/Users/alice/Desktop/weclaw",
      },
    ],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "ag-uuid-secret-1234").click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "ag-uuid-secret-1234",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    workspace: "/Users/alice/Desktop/weclaw",
    activeTurnId: "turn-1",
    capabilities: { send: true, interrupt: true, respond: false },
    progress: [],
  });
  await flush();
  const appHeader = findByClass(env.root, "app-header");
  assert.equal(appHeader.hidden, true);
  const sessionTop = findByClass(env.root, "session-top");
  assert.ok(sessionTop);
  const sessionMeta = findByClass(env.root, "session-meta");
  assert.match(sessionMeta.textContent, /AG 桌面/);
  assert.match(sessionMeta.textContent, /weclaw/);
  assert.doesNotMatch(env.root.textContent, /\/Users\/alice|ag-uuid-secret-1234/);
  assert.equal(findAction(env.root, "interrupt"), null);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("data-action"), "send");
  const topBadge = find(sessionTop, (node) => node.tagName === "SPAN" && hasClass(node, "badge"));
  assert.equal(topBadge.hidden, true);
  const progressDetails = findByClass(env.root, "progress-details");
  assert.equal(progressDetails.tagName, "DETAILS");
  assert.equal(progressDetails.hidden, true);
  assert.equal(progressDetails.open, false);
  assert.doesNotMatch(env.root.textContent, /暂无进度/);

  env.EventSource.latest().emit("turn.progress", { text: "步骤一" });
  await flush();
  assert.equal(progressDetails.hidden, true);
  assert.equal(progressDetails.open, false);
  assert.match(progressDetails.textContent, /1 步/);
  assert.match(progressDetails.textContent, /步骤一/);
  assert.equal(findByClass(env.root, "activity-earbar"), null);
  const thinkingRow = findByClass(findByClass(env.root, "live-turn"), "thinking-row");
  assert.equal(thinkingRow.hidden, false);
  assert.match(thinkingRow.textContent, /步骤一/);
  assert.match(findByClass(thinkingRow, "thinking-timer").textContent, /^0:00$/);

  const sidebarToggle = find(
    sessionTop,
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(sidebarToggle);
  sidebarToggle.click();
  findFilterButton(env.root, "codex").click();
  const codexItem = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "codex-thread-uuid-9999",
  );
  assert.ok(codexItem);
  codexItem.click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "codex",
    id: "codex-thread-uuid-9999",
    title: "Codex 任务",
    state: "idle",
    attention: "none",
    workspace: "/Users/alice/Desktop/weclaw",
    activeTurnId: "",
    capabilities: { send: true, interrupt: true, respond: true },
    progress: [],
  });
  await flush();
  assert.equal(findByClass(env.root, "app-header").hidden, true);
  assert.equal(findAction(env.root, "interrupt"), null);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("data-action"), "send");
  assert.equal(findByClass(env.root, "progress-details").hidden, true);
  assert.doesNotMatch(env.root.textContent, /\/Users\/alice|codex-thread-uuid-9999/);
});

test("AG 关联协作抽屉默认列表并按需拉取详情，切换/关闭会取消在途请求", async (t) => {
  const detail1 = deferred();
  const detail2 = deferred();
  const detail3 = deferred();
  let detail1Calls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a" && request.method === "GET") {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-1",
            summaryTitle: "关联一",
            status: "running",
            project: "/Users/alice/workspace/weclaw",
          },
          {
            key: "run-2",
            summaryTitle: "关联二",
            status: "idle",
            project: "/Users/alice/workspace/weclaw",
          },
        ],
      });
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-2" &&
      request.method === "GET"
    ) {
      return detail2.promise;
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-1" &&
      request.method === "GET"
    ) {
      detail1Calls += 1;
      return detail1Calls === 1 ? detail1.promise : detail3.promise;
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-a", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-a").click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const relatedCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/runs?conversationId=conv-a",
  );
  assert.ok(relatedCall);
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  capsule.click();
  await flush();
  const agDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(findAll(agDialog, (node) => hasClass(node, "ag-run-card")).length, 2);
  assert.equal(
    env.fetch.calls.some((call) => call.url.includes("selectedRunKey=run-1")),
    false,
  );

  const findAgRunCard = (key) =>
    find(
      agDialog,
      (node) =>
        node.tagName === "BUTTON" &&
        hasClass(node, "ag-run-card") &&
        node.getAttribute("data-run-key") === key,
    );
  findAgRunCard("run-1").click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "detail");
  const detail1Call = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-1",
  );
  assert.ok(detail1Call);
  assert.equal(detail1Call.signal.aborted, false);

  findAction(agDialog, "ag-detail-back").click();
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(detail1Call.signal.aborted, true);
  findAgRunCard("run-2").click();
  await flush();
  assert.equal(env.app.getState().agDrawer.selectedKey, "run-2");
  const detail2Call = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-2",
  );
  assert.ok(detail2Call);
  assert.equal(detail2Call.signal.aborted, false);

  detail1.resolve(
    jsonResponse(200, {
      selected: {
        key: "run-1",
        stages: [{ name: "AG 迟到" }],
        outputText: "AG 迟到输出",
      },
    }),
  );
  await flush();
  assert.doesNotMatch(agDialog.textContent, /AG 迟到/);
  detail2.resolve(
    jsonResponse(200, {
      selected: {
        key: "run-2",
        summaryTitle: "关联二详情",
        status: "idle",
        stages: [{ name: "AG 步骤", status: "completed" }],
        completion: { title: "AG 完成", summary: "AG 摘要" },
        outputText: "AG 完整输出",
      },
    }),
  );
  await flush();
  assert.match(agDialog.textContent, /AG 步骤/);
  assert.match(agDialog.textContent, /AG 完成/);
  assert.match(agDialog.textContent, /AG 摘要/);
  assert.match(agDialog.textContent, /AG 完整输出/);
  assert.doesNotMatch(agDialog.textContent, /\/Users\/alice/);

  findAction(agDialog, "ag-detail-back").click();
  findAgRunCard("run-1").click();
  await flush();
  const detail3Call = env.fetch.calls.filter(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-1",
  )[1];
  assert.ok(detail3Call);
  assert.equal(detail3Call.signal.aborted, false);
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(detail3Call.signal.aborted, true);
  detail3.resolve(
    jsonResponse(200, { selected: { key: "run-1", outputText: "关闭迟到" } }),
  );
  await flush();
  assert.equal(env.app.getState().agDrawer.open, true);
  assert.doesNotMatch(agDialog.textContent, /关闭迟到/);
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
  assert.equal(env.app.getState().agDrawer.open, false);
  assert.equal(env.EventSource.active().length, 1);
});

test("协作抽屉详情切后台中止请求并清理加载态，迟到响应不回写", async (t) => {
  const detailFirst = deferred();
  let detailCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-hidden" && request.method === "GET") {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-1",
            summaryTitle: "后台任务",
            status: "running",
            worker: "deepseek",
            model: "deepseek-headless",
          },
        ],
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-hidden&selectedRunKey=run-1" &&
      request.method === "GET"
    ) {
      detailCalls += 1;
      if (detailCalls === 1) {
        return detailFirst.promise;
      }
      return jsonResponse(200, {
        selected: {
          key: "run-1",
          summaryTitle: "后台任务",
          status: "running",
          stages: [{ headline: "恢复步骤", status: "running" }],
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-hidden", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-hidden",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  findAction(env.root, "ag-runs").click();
  await flush();
  const agDialog = env.document.getElementById("ag-dialog");
  assert.equal(agDialog.open, true);
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-1",
  ).click();
  await flush();
  const detailCall = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-hidden&selectedRunKey=run-1",
  );
  assert.ok(detailCall);
  assert.equal(detailCall.signal.aborted, false);
  assert.equal(env.app.getState().agDrawer.detailLoading, true);
  assert.match(agDialog.textContent, /正在加载详情/);

  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  assert.equal(detailCall.signal.aborted, true);
  assert.equal(env.app.getState().agDrawer.view, "detail");
  assert.equal(env.app.getState().agDrawer.detailLoading, false);
  assert.doesNotMatch(agDialog.textContent, /正在加载详情/);

  detailFirst.resolve(
    jsonResponse(200, {
      selected: {
        key: "run-1",
        stages: [{ headline: "迟到步骤", status: "running" }],
      },
    }),
  );
  await flush();
  assert.equal(env.app.getState().agDrawer.detail, null);
  assert.equal(env.app.getState().agDrawer.detailKey, "");
  assert.doesNotMatch(agDialog.textContent, /迟到步骤/);

  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush(32);
  assert.equal(detailCalls, 2);
  assert.equal(env.app.getState().agDrawer.detailLoading, false);
  assert.match(agDialog.textContent, /恢复步骤/);
  assert.doesNotMatch(agDialog.textContent, /正在加载详情/);
});

test("协作抽屉详情按 Escape 与 cancel 都先回列表，再触发才关闭", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-esc" && request.method === "GET") {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-1",
            summaryTitle: "取消任务",
            status: "completed",
            worker: "deepseek",
            model: "deepseek-headless",
          },
        ],
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-esc&selectedRunKey=run-1" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        selected: {
          key: "run-1",
          summaryTitle: "取消任务",
          status: "completed",
          stages: [{ headline: "详情步骤", status: "completed" }],
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-esc", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-esc",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const openDetail = async () => {
    findAction(env.root, "ag-runs").click();
    await flush();
    const dialog = env.document.getElementById("ag-dialog");
    find(
      dialog,
      (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-1",
    ).click();
    await flush();
    assert.equal(env.app.getState().agDrawer.view, "detail");
    assert.match(dialog.textContent, /详情步骤/);
    return dialog;
  };

  let agDialog = await openDetail();
  fire(env.document, "keydown", { key: "Escape" });
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  fire(env.document, "keydown", { key: "Escape" });
  assert.equal(agDialog.open, false);
  assert.equal(env.app.getState().agDrawer.open, false);

  agDialog = await openDetail();
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
  assert.equal(env.app.getState().agDrawer.open, false);
});

test("AG 关联协作抽屉刷新列表后选中任务消失时取消旧详情并回到列表", async (t) => {
  const detailOld = deferred();
  const detailNew = deferred();
  let listCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a" && request.method === "GET") {
      listCalls += 1;
      if (listCalls === 1) {
        return jsonResponse(200, {
          activeCount: 0,
          runs: [
            {
              key: "run-old",
              summaryTitle: "旧任务",
              status: "running",
              project: "/Users/alice/workspace/weclaw",
            },
          ],
        });
      }
      if (listCalls === 2) {
        return jsonResponse(200, {
          activeCount: 1,
          runs: [
            {
              key: "run-new",
              summaryTitle: "新任务",
              status: "running",
              project: "/Users/alice/workspace/weclaw",
            },
          ],
        });
      }
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-old" &&
      request.method === "GET"
    ) {
      return detailOld.promise;
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-new" &&
      request.method === "GET"
    ) {
      return detailNew.promise;
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-a", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-a").click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  capsule.click();
  await flush();
  const agDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog");
  assert.equal(agDialog.open, true);
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-old",
  ).click();
  await flush();
  const detailOldCall = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-old",
  );
  assert.ok(detailOldCall);
  assert.equal(detailOldCall.signal.aborted, false);
  assert.equal(env.app.getState().agDrawer.detailLoading, true);
  assert.match(agDialog.textContent, /正在加载详情/);

  findButton(agDialog, "刷新").click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(env.app.getState().agDrawer.selectedKey, "run-new");
  assert.equal(detailOldCall.signal.aborted, true);
  assert.equal(
    env.fetch.calls.some((call) =>
      call.url.includes("selectedRunKey=run-new"),
    ),
    false,
  );
  assert.match(agDialog.textContent, /新任务/);

  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-new",
  ).click();
  await flush();
  const detailNewCall = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-new",
  );
  assert.ok(detailNewCall);
  assert.equal(detailNewCall.signal.aborted, false);
  detailOld.resolve(
    jsonResponse(200, { selected: { key: "run-old", outputText: "旧详情迟到" } }),
  );
  await flush();
  assert.doesNotMatch(agDialog.textContent, /旧详情迟到/);
  detailNew.resolve(
    jsonResponse(200, {
      selected: {
        key: "run-new",
        summaryTitle: "新任务详情",
        status: "running",
        outputText: "新详情输出",
      },
    }),
  );
  await flush();
  assert.match(agDialog.textContent, /新详情输出/);
  assert.doesNotMatch(agDialog.textContent, /正在加载详情/);
  assert.equal(env.app.getState().agDrawer.detailLoading, false);
  assert.equal(env.app.getState().agDrawer.selectedKey, "run-new");
});

test("协作抽屉连续刷新时旧列表请求被中止且不会覆盖新结果或触发过期详情", async (t) => {
  const staleList = deferred();
  const freshList = deferred();
  let listCalls = 0;
  let detailOldCalls = 0;
  let detailNewCalls = 0;
  let detailStaleCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a" && request.method === "GET") {
      listCalls += 1;
      if (listCalls === 1) {
        return jsonResponse(200, {
          activeCount: 0,
          runs: [
            {
              key: "run-old",
              summaryTitle: "旧任务",
              status: "idle",
              project: "/p/demo",
            },
          ],
        });
      }
      if (listCalls === 2) {
        return staleList.promise;
      }
      return freshList.promise;
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-old" &&
      request.method === "GET"
    ) {
      detailOldCalls += 1;
      return jsonResponse(200, {
        selected: {
          key: "run-old",
          summaryTitle: "旧任务",
          status: "idle",
          stages: [{ headline: "旧步骤" }],
        },
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-new" &&
      request.method === "GET"
    ) {
      detailNewCalls += 1;
      return jsonResponse(200, {
        selected: {
          key: "run-new",
          summaryTitle: "新任务",
          status: "running",
          stages: [{ headline: "新步骤" }],
        },
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-stale" &&
      request.method === "GET"
    ) {
      detailStaleCalls += 1;
      return jsonResponse(200, {
        selected: { key: "run-stale", summaryTitle: "过期任务", status: "idle" },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-a", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-a").click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  capsule.click();
  await flush();
  const agDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog",
  );
  assert.equal(agDialog.open, true);
  assert.equal(listCalls, 1);
  assert.equal(detailOldCalls, 0);
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-old",
  ).click();
  await flush();
  assert.equal(detailOldCalls, 1);
  assert.match(agDialog.textContent, /旧步骤/);

  const refreshButton = findButton(agDialog, "刷新");
  refreshButton.click();
  refreshButton.click();
  await flush();
  assert.equal(listCalls, 3);
  const listRecords = env.fetch.calls.filter(
    (call) => call.url === "/mobile/v1/runs?conversationId=conv-a",
  );
  assert.equal(listRecords[1].signal.aborted, true);
  assert.equal(listRecords[2].signal.aborted, false);

  staleList.resolve(
    jsonResponse(200, {
      activeCount: 1,
      runs: [
        {
          key: "run-stale",
          summaryTitle: "过期任务",
          status: "running",
          project: "/p/demo",
        },
      ],
    }),
  );
  await flush();
  assert.deepEqual(
    env.app.getState().agRuns.runs.map((run) => run.key),
    ["run-old"],
  );
  assert.equal(env.app.getState().agDrawer.selectedKey, "run-old");
  assert.equal(detailStaleCalls, 0);
  assert.equal(detailNewCalls, 0);
  assert.equal(detailOldCalls, 1);

  freshList.resolve(
    jsonResponse(200, {
      activeCount: 1,
      runs: [
        {
          key: "run-new",
          summaryTitle: "新任务",
          status: "running",
          project: "/p/demo",
        },
      ],
    }),
  );
  await flush();
  assert.deepEqual(
    env.app.getState().agRuns.runs.map((run) => run.key),
    ["run-new"],
  );
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(env.app.getState().agDrawer.selectedKey, "run-new");
  assert.equal(detailOldCalls, 1);
  assert.equal(detailNewCalls, 0);
  assert.equal(detailStaleCalls, 0);

  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-new",
  ).click();
  await flush();
  assert.equal(detailNewCalls, 1);
  assert.match(agDialog.textContent, /新步骤/);
});

test("协作抽屉进度兼容 ai-runs-server 的 headline/subtext/alert/actions/ts 阶段结构", async (t) => {
  const stages = [
    {
      headline: "环境准备与上下文核查",
      subtext: "已读取移动端状态归一化逻辑",
      alert: "工作区存在未提交改动",
      actions: [
        { verb: "读取", target: "mobile/static/state.js", ts: 1797572281 },
        { verb: "检索", target: "normalizeActivity", ts: 1797572282 },
      ],
      ts: 1797572281,
    },
    {
      headline: "修复进度阶段渲染",
      subtext: "",
      alert: "",
      actions: [],
      ts: 1797572290,
    },
    {
      actions: [{ verb: "验证", target: "node --test", ts: 1797572295 }],
      ts: 1797572295,
    },
  ];
  const extracted = extractRunsPayload({
    selected: {
      key: "run-ai",
      summaryTitle: "ai-runs 任务",
      status: "running",
      stages,
    },
  });
  assert.equal(extracted.runs.length, 1);
  const run = extracted.runs[0];
  assert.equal(run.stages.length, 3);
  assert.equal(run.stages[0].text, "环境准备与上下文核查");
  assert.equal(run.stages[0].subtext, "已读取移动端状态归一化逻辑");
  assert.equal(run.stages[0].alert, "工作区存在未提交改动");
  assert.equal(run.alert, "工作区存在未提交改动");
  assert.deepEqual(run.stages[0].actions, [
    "读取 mobile/static/state.js",
    "检索 normalizeActivity",
  ]);
  assert.equal(run.stages[0].time, 1797572281);
  assert.equal(run.stages[2].text, "验证 node --test");

  let listCalls = 0;
  let detailCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-ai" && request.method === "GET") {
      listCalls += 1;
      return jsonResponse(200, {
        activeCount: 1,
        runs: [
          {
            key: "run-ai",
            summaryTitle: "ai-runs 任务",
            status: "running",
            project: "/p/demo",
          },
        ],
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-ai&selectedRunKey=run-ai" &&
      request.method === "GET"
    ) {
      detailCalls += 1;
      return jsonResponse(200, {
        selected: {
          key: "run-ai",
          summaryTitle: "ai-runs 任务",
          status: "running",
          stages,
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-ai", title: "AG 会话", state: "idle", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-ai").click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-ai",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  capsule.click();
  await flush();
  const agDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog",
  );
  assert.equal(agDialog.open, true);
  assert.equal(detailCalls, 0);
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-ai",
  ).click();
  await flush();
  assert.equal(detailCalls, 1);
  assert.match(agDialog.textContent, /环境准备与上下文核查/);
  assert.match(agDialog.textContent, /已读取移动端状态归一化逻辑/);
  assert.match(agDialog.textContent, /工作区存在未提交改动/);
  assert.match(agDialog.textContent, /读取 mobile\/static\/state\.js/);
  assert.match(agDialog.textContent, /检索 normalizeActivity/);
  assert.match(agDialog.textContent, /验证 node --test/);
  assert.doesNotMatch(agDialog.textContent, /暂无进度/);
  assert.equal(findAll(agDialog, (node) => hasClass(node, "timeline-subtext")).length, 1);
  assert.equal(findAll(agDialog, (node) => hasClass(node, "timeline-alert")).length, 1);
  assert.equal(findAll(agDialog, (node) => hasClass(node, "timeline-action")).length, 3);

  findButton(agDialog, "刷新").click();
  await flush();
  assert.equal(listCalls, 2);
  assert.equal(detailCalls, 2);
  assert.match(agDialog.textContent, /环境准备与上下文核查/);
});

test("状态纯函数：短路径、相对时间与真实 AI Runs 字段映射", () => {
  assert.equal(shortProjectName("/Users/alice/Desktop/weclaw/"), "weclaw");
  assert.equal(shortProjectName("C:\\work\\demo"), "demo");
  assert.equal(shortProjectName("weclaw"), "weclaw");
  const base = 1700000000;
  const baseMs = base * 1000;
  assert.equal(formatRelativeTime(base, baseMs + 20 * 1000), "刚刚");
  assert.equal(formatRelativeTime(base, baseMs + 5 * 60 * 1000), "5 分钟前");
  assert.equal(formatRelativeTime(base, baseMs + 2 * 60 * 60 * 1000), "2 小时前");
  assert.equal(formatRelativeTime(baseMs, baseMs + 5 * 60 * 1000), "5 分钟前");
  assert.equal(formatRelativeTime(new Date(baseMs).toISOString(), baseMs + 5 * 60 * 1000), "5 分钟前");
  const fixedNow = new Date(2026, 11, 16, 12, 0, 0).getTime();
  assert.equal(formatRelativeTime(new Date(2026, 11, 15, 12, 0, 0).getTime(), fixedNow), "昨天");
  assert.equal(formatRelativeTime(new Date(2026, 11, 10, 12, 0, 0).getTime(), fixedNow), "12-10");
  const expectedDate = new Date(baseMs);
  const pad = (value) => String(value).padStart(2, "0");
  assert.equal(
    formatUpdatedAt(base),
    `${expectedDate.getMonth() + 1}-${pad(expectedDate.getDate())} ${pad(expectedDate.getHours())}:${pad(expectedDate.getMinutes())}`,
  );

  const filtered = filterInboxItems(
    [
      { kind: "codex", title: "修复登录", workspace: "/Users/alice/Desktop/weclaw" },
      { kind: "antigravity", title: "另一个", workspace: "/Users/alice/apps/other" },
    ],
    { kind: "codex", query: "WECLAW" },
  );
  assert.equal(filtered.length, 1);
  assert.equal(filtered[0].title, "修复登录");
  const projectList = extractInboxProjects([
    { workspace: "/Users/alice/old", updatedAt: 200 },
    { workspace: "/Users/alice/new", updatedAt: 400 },
    { workspace: "/Users/alice/tieB", updatedAt: 300 },
    { workspace: "/Users/alice/tieA", updatedAt: 300 },
  ]);
  assert.deepEqual(projectList, ["new", "tieA", "tieB", "old"]);

  const extracted = extractRunsPayload({
    projects: [
      { workspace: "/Users/alice/Desktop/weclaw", name: "weclaw" },
      { workspace: "/Users/alice/other", name: "" },
      { name: "weclaw" },
    ],
    selected: {
      key: "run-z",
      summaryTitle: "人类标题",
      task: "原始 task",
      status: "completed",
      project: "/Users/alice/Desktop/weclaw",
      repo: "/Users/alice/Desktop/weclaw",
      worktree: "/Users/alice/.worktrees/feat-z",
      stages: [
        { name: "分析", status: "running" },
        { title: "修复", state: "completed" },
      ],
      briefText: "## 真实简报",
      completion: { title: "完成标题", summary: "完成摘要" },
      outputText: "完整输出",
      worker: "worker",
      model: { name: "gpt-5" },
      updatedAt: base,
    },
    runs: [
      {
        key: "run-z",
        task: "原始 task",
        project: "/Users/alice/Desktop/weclaw",
        repo: "/Users/alice/Desktop/weclaw",
      },
      { key: "run-y", task: "另一个", status: "running", project: "/Users/alice/other" },
    ],
  });
  assert.equal(extracted.runs.length, 2);
  const runZ = extracted.runs.find((run) => run.key === "run-z");
  assert.ok(runZ);
  assert.equal(runZ.title, "人类标题");
  assert.equal(runZ.project, "weclaw");
  assert.equal(runZ.repo, "weclaw");
  assert.equal(runZ.location.label, "wt:feat-z");
  assert.equal(runZ.briefing, "## 真实简报");
  assert.equal(runZ.conclusion, "完整输出");
  assert.equal(runZ.completion.title, "完成标题");
  assert.equal(runZ.completion.summary, "完成摘要");
  assert.equal(runZ.stages.length, 2);
  assert.match(runZ.stages[0].text, /分析/);
  assert.match(runZ.stages[1].text, /修复/);
  assert.equal(runZ.worker, "worker");
  assert.equal(runZ.model, "gpt-5");
  assert.equal(runZ.updatedAt, base);
  assert.deepEqual(extracted.projects, ["other", "weclaw"]);
  assert.equal(extracted.runs.find((run) => run.key === "run-y").project, "other");
});

test("状态纯函数：协作标签、状态、耗时、字段归一化与顶部实时条判定", () => {
  assert.equal(runActorLabel({ model: "gpt-6.3-astra", worker: "deepseek" }), "Codex · Astra");
  assert.equal(runActorLabel({ model: "gpt-6.2-sol" }), "Codex · Sol");
  assert.equal(runActorLabel({ worker: "sol" }), "Codex · Sol");
  assert.equal(runActorLabel({ worker: "deepseek", model: "deepseek-headless" }), "DeepSeek");
  assert.equal(runActorLabel({ model: "gpt-6.2" }), "Codex");
  assert.equal(runActorLabel({ role: "reviewer" }), "reviewer");
  assert.equal(runActorLabel({}), "协作");

  assert.deepEqual(runStatusInfo({ running: true, alert: "重试中" }), {
    kind: "warning",
    label: "卡住重试",
    abnormal: true,
    running: true,
  });
  assert.deepEqual(runStatusInfo({ running: true, worker: "sol" }), {
    kind: "running",
    label: "审查中",
    abnormal: false,
    running: true,
  });
  assert.deepEqual(runStatusInfo({ running: true, worker: "deepseek" }), {
    kind: "running",
    label: "执行中",
    abnormal: false,
    running: true,
  });
  assert.deepEqual(runStatusInfo({ status: "stalled" }), {
    kind: "warning",
    label: "已卡住",
    abnormal: true,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "timeout" }), {
    kind: "warning",
    label: "已卡住",
    abnormal: true,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "failed" }), {
    kind: "error",
    label: "异常退出",
    abnormal: true,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "cancelled" }), {
    kind: "muted",
    label: "已停止",
    abnormal: false,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "completed" }), {
    kind: "done",
    label: "已完成",
    abnormal: false,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "idle", completion: { ok: true } }), {
    kind: "done",
    label: "已完成",
    abnormal: false,
    running: false,
  });
  assert.deepEqual(runStatusInfo({ status: "weird" }), {
    kind: "idle",
    label: "weird",
    abnormal: false,
    running: false,
  });
  assert.deepEqual(runStatusInfo({}), {
    kind: "idle",
    label: "空闲",
    abnormal: false,
    running: false,
  });

  assert.equal(formatElapsedDuration(0), "0s");
  assert.equal(formatElapsedDuration(59), "59s");
  assert.equal(formatElapsedDuration(60), "01:00");
  assert.equal(formatElapsedDuration(3599), "59:59");
  assert.equal(formatElapsedDuration(3600), "1h 0m");
  assert.equal(formatElapsedDuration(3661), "1h 1m");

  const startedMs = 1_700_000_000_000;
  assert.equal(
    runElapsedSeconds({ running: true, startedAt: startedMs, elapsedSec: 999 }, startedMs + 65_000),
    65,
  );
  assert.equal(runElapsedSeconds({ running: false, elapsedSec: 90, startedAt: startedMs }), 90);
  assert.equal(
    runElapsedSeconds({ running: false, elapsedSec: 0, startedAt: startedMs, finishedAt: startedMs + 12_000 }),
    12,
  );

  const parsed = extractRunsPayload({
    runs: [
      {
        key: "parse",
        status: "running",
        startedAt: "2026-12-16T00:00:00Z",
        finishedAt: "2026-12-16T00:01:05Z",
        duration_sec: "75",
        stages: [
          { headline: "一", alert: "" },
          { headline: "二", alert: "最后告警" },
        ],
      },
    ],
  }).runs[0];
  assert.equal(parsed.startedAt, Date.parse("2026-12-16T00:00:00Z"));
  assert.equal(parsed.finishedAt, Date.parse("2026-12-16T00:01:05Z"));
  assert.equal(parsed.elapsedSec, 75);
  assert.equal(parsed.alert, "最后告警");

  const summary = relatedRunsSummary({
    runs: [
      {
        key: "old",
        summaryTitle: "旧任务",
        status: "completed",
        startedAt: 1_700_000_000,
        finishedAt: 1_700_000_010,
      },
      {
        key: "live",
        summaryTitle: "运行任务",
        status: "running",
        model: "gpt-6.2-sol",
        startedAt: 1_700_000_020,
      },
      {
        key: "new",
        summaryTitle: "新任务",
        status: "completed",
        startedAt: 1_700_000_200,
        finishedAt: 1_700_000_250,
      },
    ],
    selected: {
      key: "live",
      stages: [{ headline: "步骤", alert: "重试中" }],
      completion: { ok: false, title: "", summary: "" },
      outputText: "结论",
    },
  });
  assert.deepEqual(
    summary.runs.map((run) => run.key),
    ["live", "new", "old"],
  );
  const live = summary.runs[0];
  assert.equal(live.title, "运行任务");
  assert.equal(live.alert, "重试中");
  assert.equal(live.conclusion, "结论");
  assert.equal(live.stages[0].text, "步骤");
  assert.equal(summary.activeCount, 1);
  assert.equal(summary.count, 3);

  const finished = [
    { key: "done-1", status: "completed", running: false },
    { key: "done-2", status: "completed", running: false },
  ];
  assert.equal(pickCollabBannerRun(finished), null);
  const warned = pickCollabBannerRun([
    { key: "run-1", status: "running", running: true },
    { key: "run-2", status: "running", running: true, alert: "重试" },
  ]);
  assert.equal(warned.key, "run-2");
  assert.equal(warned.runningCount, 2);
  const running = pickCollabBannerRun([{ key: "run-1", status: "running", running: true }]);
  assert.equal(running.key, "run-1");
  assert.equal(running.runningCount, 1);
  assert.equal(
    pickCollabBannerRun([{ key: "bad", status: "failed", running: false }]).key,
    "bad",
  );
  assert.equal(
    pickCollabBannerRun([
      { key: "ok", status: "completed", running: false },
      { key: "bad", status: "failed", running: false },
    ]),
    null,
  );
});

test("收件箱双源筛选、搜索过滤、项目消失与登出重进清空", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/pair" && request.method === "POST") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/session" && request.method === "DELETE") {
      return jsonResponse(204, {});
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const now = Date.now();
  const codexLogin = {
    kind: "codex",
    id: "c1",
    title: "登录修复",
    state: "idle",
    attention: "none",
    workspace: "/Users/a/Desktop/weclaw",
    updatedAt: new Date(now).toISOString(),
  };
  const agCheck = {
    kind: "antigravity",
    id: "a1",
    title: "桌面检查",
    state: "running",
    attention: "none",
    workspace: "/Users/a/Desktop/weclaw",
    updatedAt: new Date(now - 60 * 60 * 1000).toISOString(),
  };
  const codexDocs = {
    kind: "codex",
    id: "c2",
    title: "文档整理",
    state: "idle",
    attention: "none",
    workspace: "/Users/a/Projects/other-app",
    updatedAt: new Date(now - 2 * 60 * 60 * 1000).toISOString(),
  };
  const codexLoginTest = {
    kind: "codex",
    id: "c3",
    title: "登录测试",
    state: "idle",
    attention: "none",
    workspace: "/Users/a/Projects/other-app",
    updatedAt: new Date(now - 3 * 60 * 60 * 1000).toISOString(),
  };
  const inboxStream = env.EventSource.latest();
  assert.equal(inboxStream.url, "/mobile/v1/inbox/events");
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: {},
    items: [codexLogin, agCheck, codexDocs, codexLoginTest],
  });
  await flush();

  assert.equal(
    find(env.root, (node) => node.tagName === "SELECT" && node.getAttribute("data-filter") === "inbox-project"),
    null,
  );
  assert.equal(findButton(env.root, "全部"), null);
  assert.equal(env.app.getState().inboxFilter, "antigravity");
  const visibleIds = () =>
    findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item")).map((node) =>
      node.getAttribute("data-id"),
    );
  assert.deepEqual(visibleIds(), ["a1"]);
  const antigravityFilter = findFilterButton(env.root, "antigravity");
  assert.match(antigravityFilter.className, /\bactive\b/);
  const codexFilter = findFilterButton(env.root, "codex");
  const codexBadge = find(codexFilter, (node) => hasClass(node, "filter-pending-badge"));
  assert.ok(codexBadge);
  assert.equal(codexBadge.hidden, true);
  const agBadge = find(
    antigravityFilter,
    (node) => hasClass(node, "filter-pending-badge"),
  );
  assert.ok(agBadge);
  assert.equal(agBadge.hidden, true);

  codexFilter.click();
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.deepEqual(visibleIds().sort(), ["c1", "c2", "c3"]);
  const searchInput = find(
    env.root,
    (node) => node.tagName === "INPUT" && node.getAttribute("aria-label") === "搜索会话或项目",
  );
  searchInput.value = "登录";
  fire(searchInput, "input");
  assert.deepEqual(visibleIds().sort(), ["c1", "c3"]);
  findByClass(env.root, "search-clear").click();
  assert.deepEqual(visibleIds().sort(), ["c1", "c2", "c3"]);
  searchInput.value = "文档";
  fire(searchInput, "input");
  assert.deepEqual(visibleIds(), ["c2"]);
  findByClass(env.root, "search-clear").click();
  assert.deepEqual(visibleIds().sort(), ["c1", "c2", "c3"]);

  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [codexLogin, agCheck],
  });
  await flush();
  assert.equal(
    find(
      env.root,
      (node) => hasClass(node, "project-group") && node.getAttribute("data-project-key") === "other-app",
    ),
    null,
  );
  assert.deepEqual(visibleIds().sort(), ["c1"]);

  const weclawHeader = find(
    env.root,
    (node) =>
      node.getAttribute("data-action") === "toggle-project" &&
      node.getAttribute("data-project-key") === "weclaw",
  );
  assert.ok(weclawHeader);
  weclawHeader.click();
  assert.equal(env.app.getState().sidebarProjectExpanded["codex:weclaw"], false);
  findAction(env.root, "open-menu").click();
  const menuDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "menu-dialog",
  );
  assert.equal(menuDialog.open, true);
  findAction(menuDialog, "logout").click();
  assert.equal(menuDialog.open, false);
  await flush();
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.equal(env.app.getState().inboxQuery, "");
  assert.deepEqual(env.app.getState().sidebarProjectExpanded, {});
  assert.deepEqual(env.app.getState().sidebarProjectShowAll, {});
  const logoutCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/session" && call.method === "DELETE",
  );
  assert.ok(logoutCall);
  const codeInput = find(env.root, (node) => node.tagName === "INPUT" && node.getAttribute("id") === "pair-code");
  codeInput.value = "12345678";
  fire(find(env.root, (node) => node.tagName === "FORM"), "submit");
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.deepEqual(env.app.getState().sidebarProjectExpanded, {});
  assert.deepEqual(env.app.getState().sidebarProjectShowAll, {});
});

test("侧边栏双源隔离：同名项目不混排，跨 Tab 保留待处理角标", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().autoOpenSession, false);
  assert.equal(env.app.getState().inboxFilter, "antigravity");

  const now = Date.now();
  const agWeclaw = {
    kind: "antigravity",
    id: "ag-weclaw",
    title: "AG 项目会话",
    state: "idle",
    attention: "none",
    workspace: "/Users/a/work/weclaw",
    updatedAt: new Date(now - 10 * 60 * 1000).toISOString(),
  };
  const codexWeclaw = {
    kind: "codex",
    id: "codex-weclaw",
    title: "Codex 项目会话",
    state: "running",
    attention: "approval",
    workspace: "/Users/a/work/weclaw",
    updatedAt: new Date(now - 5 * 60 * 1000).toISOString(),
  };
  const agOther = {
    kind: "antigravity",
    id: "ag-other",
    title: "AG 其他项目",
    state: "idle",
    attention: "none",
    workspace: "/Users/a/work/other-app",
    updatedAt: new Date(now - 20 * 60 * 1000).toISOString(),
  };
  inboxStream.emit("inbox.updated", {
    sources: {},
    items: [agWeclaw, codexWeclaw, agOther],
  });
  await flush();

  const visibleIds = () =>
    findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item")).map(
      (node) => node.getAttribute("data-id"),
    );
  const filterButtons = findAll(
    env.root,
    (node) => node.tagName === "BUTTON" && node.hasAttribute("data-kind-filter"),
  );
  assert.deepEqual(
    filterButtons.map((node) => node.getAttribute("data-kind-filter")),
    ["agy", "antigravity", "codex"],
  );
  assert.equal(findButton(env.root, "全部"), null);
  assert.equal(
    find(env.root, (node) => node.tagName === "SELECT" && node.getAttribute("data-filter") === "inbox-project"),
    null,
  );
  assert.deepEqual(visibleIds().sort(), ["ag-other", "ag-weclaw"]);
  assert.equal(visibleIds().includes("codex-weclaw"), false);
  const weclawGroup = () =>
    find(
      env.root,
      (node) => hasClass(node, "project-group") && node.getAttribute("data-project-key") === "weclaw",
    );
  assert.match(weclawGroup().textContent, /AG 项目会话/);
  assert.doesNotMatch(weclawGroup().textContent, /Codex 项目会话/);
  const antigravityFilter = findFilterButton(env.root, "antigravity");
  const codexFilter = findFilterButton(env.root, "codex");
  const agBadge = find(antigravityFilter, (node) => hasClass(node, "filter-pending-badge"));
  const codexBadge = find(codexFilter, (node) => hasClass(node, "filter-pending-badge"));
  assert.ok(agBadge);
  assert.ok(codexBadge);
  assert.equal(agBadge.hidden, true);
  assert.equal(codexBadge.hidden, false);
  assert.equal(codexBadge.textContent, "1");

  findFilterButton(env.root, "codex").click();
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.deepEqual(visibleIds(), ["codex-weclaw"]);
  assert.match(weclawGroup().textContent, /Codex 项目会话/);
  assert.doesNotMatch(weclawGroup().textContent, /AG 项目会话/);
  const codexHeader = find(
    weclawGroup(),
    (node) => node.getAttribute("data-action") === "toggle-project",
  );
  assert.ok(codexHeader);
  assert.equal(codexHeader.getAttribute("aria-expanded"), "true");
  assert.match(codexHeader.textContent, /待处理 1/);
  assert.ok(find(weclawGroup(), (node) => hasClass(node, "inbox-anchor") && hasClass(node, "pending")));
  assert.equal(
    find(antigravityFilter, (node) => hasClass(node, "filter-pending-badge")).hidden,
    true,
  );
  assert.equal(
    find(codexFilter, (node) => hasClass(node, "filter-pending-badge")).hidden,
    false,
  );
});

test("侧边栏项目按名称稳定排序与默认展开：当前项目常显、前 2 展开、其他会话垫底", async (t) => {
  let inboxPayload = { sources: {}, items: [] };
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/inbox" && request.method === "GET") {
      return jsonResponse(200, inboxPayload);
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  const now = Date.now();
  const makeItem = (id, title, workspace, offsetMs) => ({
    kind: "antigravity",
    id,
    title,
    state: "idle",
    attention: "none",
    workspace,
    updatedAt: new Date(now - offsetMs).toISOString(),
  });
  const phaseA = [
    makeItem("act-1", "当前活跃会话", "/r/active-app", 60 * 1000),
    makeItem("p1-1", "项目一会话", "/r/proj-1", 2 * 60 * 1000),
    makeItem("p2-1", "项目二会话", "/r/proj-2", 3 * 60 * 1000),
    makeItem("p3-1", "项目三会话", "/r/proj-3", 4 * 60 * 1000),
    makeItem("other-1", "无工作区会话", "", 5 * 60 * 1000),
  ];
  inboxStream.emit("inbox.updated", { sources: {}, items: phaseA });
  await flush();
  const projectHeaders = () =>
    findAll(
      env.root,
      (node) => node.getAttribute && node.getAttribute("data-action") === "toggle-project",
    );
  const headerByKey = (key) =>
    find(
      env.root,
      (node) =>
        node.getAttribute &&
        node.getAttribute("data-action") === "toggle-project" &&
        node.getAttribute("data-project-key") === key,
    );
  assert.deepEqual(
    projectHeaders().map((node) => node.getAttribute("data-project-key")),
    ["active-app", "proj-1", "proj-2", "proj-3", "__other__"],
  );
  assert.equal(headerByKey("active-app").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("proj-1").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("proj-2").getAttribute("aria-expanded"), "false");
  assert.equal(headerByKey("proj-3").getAttribute("aria-expanded"), "false");
  assert.equal(headerByKey("__other__").getAttribute("aria-expanded"), "false");
  assert.match(headerByKey("__other__").textContent, /其他会话/);

  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "act-1").click();
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "antigravity/act-1");
  assert.equal(env.app.getState().inboxFilter, "antigravity");

  const pendingItem = {
    kind: "antigravity",
    id: "pending-1",
    title: "待处理会话",
    state: "running",
    attention: "approval",
    workspace: "/r/pending-app",
    updatedAt: new Date(now - 30 * 60 * 1000).toISOString(),
  };
  inboxPayload = {
    sources: {},
    items: [
      pendingItem,
      makeItem("new-1", "新项目一", "/r/new-1", 30 * 1000),
      makeItem("new-2", "新项目二", "/r/new-2", 2 * 60 * 1000),
      makeItem("act-1", "当前活跃会话", "/r/active-app", 10 * 60 * 1000),
      makeItem("other-1", "无工作区会话", "", 15 * 60 * 1000),
    ],
  };
  const sessionTop = findByClass(env.root, "session-top");
  const openSidebarButton = find(
    sessionTop,
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(openSidebarButton);
  openSidebarButton.click();
  await flush();
  assert.deepEqual(
    projectHeaders().map((node) => node.getAttribute("data-project-key")),
    ["active-app", "new-1", "new-2", "pending-app", "__other__"],
  );
  assert.equal(headerByKey("pending-app").getAttribute("aria-expanded"), "true");
  assert.match(headerByKey("pending-app").textContent, /待处理 1/);
  assert.equal(headerByKey("new-1").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("new-2").getAttribute("aria-expanded"), "false");
  assert.equal(headerByKey("active-app").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("__other__").getAttribute("aria-expanded"), "false");
  assert.match(headerByKey("__other__").textContent, /其他会话/);
  const activeItem = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-id") === "act-1" &&
      hasClass(node, "inbox-item"),
  );
  assert.ok(activeItem);
  assert.ok(hasClass(activeItem, "active"));
  assert.equal(activeItem.getAttribute("aria-current"), "page");
});

test("侧边栏并发 SSE 刷新：项目按名称稳定排序、手动折叠展开不闪烁且项目内保持优先级", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();

  const now = Date.now();
  const makeItem = (id, title, workspace, offsetMs, extra = {}) => ({
    kind: "antigravity",
    id,
    title,
    state: "running",
    attention: "none",
    workspace,
    updatedAt: new Date(now - offsetMs).toISOString(),
    ...extra,
  });
  const projectKeys = () =>
    findAll(env.root, (node) => hasClass(node, "project-group")).map((node) =>
      node.getAttribute("data-project-key"),
    );
  const groupByKey = (key) =>
    find(
      env.root,
      (node) => hasClass(node, "project-group") && node.getAttribute("data-project-key") === key,
    );
  const headerByKey = (key) =>
    find(
      groupByKey(key),
      (node) => node.getAttribute("data-action") === "toggle-project",
    );
  const itemIdsByKey = (key) =>
    findAll(
      groupByKey(key),
      (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item"),
    ).map((node) => node.getAttribute("data-id"));
  const pendingBadgeText = (key) => {
    const badge = find(groupByKey(key), (node) => hasClass(node, "project-pending-badge"));
    return badge ? badge.textContent.trim() : "";
  };
  const statusDot = (key) =>
    find(groupByKey(key), (node) => hasClass(node, "project-status-dot"));

  const initialItems = [
    makeItem("alpha-1", "Alpha 会话", "/r/alpha", 40000),
    makeItem("beta-1", "Beta 会话", "/r/beta", 20000),
    makeItem("gamma-running", "Gamma 运行", "/r/gamma", 10000),
    makeItem("gamma-idle-new", "Gamma 最近", "/r/gamma", 30000, { state: "idle" }),
    makeItem("gamma-idle-old", "Gamma 较早", "/r/gamma", 70000, { state: "idle" }),
    makeItem("other-1", "其他会话", "", 60000),
  ];
  inboxStream.emit("inbox.updated", { sources: {}, items: initialItems });
  await flush();

  assert.deepEqual(projectKeys(), ["alpha", "beta", "gamma", "__other__"]);
  assert.equal(headerByKey("alpha").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("beta").getAttribute("aria-expanded"), "true");
  assert.equal(headerByKey("gamma").getAttribute("aria-expanded"), "false");
  assert.equal(headerByKey("__other__").getAttribute("aria-expanded"), "false");

  // 手动折叠 alpha、手动展开 gamma，后续刷新应保持这些状态。
  headerByKey("alpha").click();
  headerByKey("gamma").click();
  await flush();
  assert.deepEqual(env.app.getState().sidebarProjectExpanded, {
    "antigravity:alpha": false,
    "antigravity:gamma": true,
  });
  assert.equal(headerByKey("alpha").getAttribute("aria-expanded"), "false");
  assert.equal(headerByKey("gamma").getAttribute("aria-expanded"), "true");
  assert.deepEqual(itemIdsByKey("gamma"), [
    "gamma-running",
    "gamma-idle-new",
    "gamma-idle-old",
  ]);

  const assertStableLayout = () => {
    assert.deepEqual(projectKeys(), ["alpha", "beta", "gamma", "__other__"]);
    assert.deepEqual(env.app.getState().sidebarProjectExpanded, {
      "antigravity:alpha": false,
      "antigravity:gamma": true,
    });
    assert.equal(headerByKey("alpha").getAttribute("aria-expanded"), "false");
    assert.equal(headerByKey("beta").getAttribute("aria-expanded"), "true");
    assert.equal(headerByKey("gamma").getAttribute("aria-expanded"), "true");
    assert.equal(headerByKey("__other__").getAttribute("aria-expanded"), "false");
  };
  const emitInboxUpdate = async (items) => {
    inboxStream.emit("inbox.updated", { sources: {}, items });
    await flush();
    assertStableLayout();
  };
  const gammaItems = (offsets = {}) => [
    makeItem("gamma-pending", "Gamma 待审批", "/r/gamma", offsets.pending ?? 5000, {
      attention: offsets.pendingAttention ?? "approval",
    }),
    makeItem("gamma-running", "Gamma 运行", "/r/gamma", offsets.running ?? 10000),
    makeItem("gamma-idle-new", "Gamma 最近", "/r/gamma", offsets.idleNew ?? 30000, {
      state: "idle",
    }),
    makeItem("gamma-idle-old", "Gamma 较早", "/r/gamma", offsets.idleOld ?? 70000, {
      state: "idle",
    }),
  ];

  // beta 成为最新且出现待处理；gamma 也出现待处理，项目内按 待处理→运行中→最近更新 排列。
  await emitInboxUpdate([
    makeItem("alpha-1", "Alpha 会话", "/r/alpha", 80000),
    makeItem("beta-1", "Beta 会话", "/r/beta", 1000, { attention: "approval" }),
    ...gammaItems(),
    makeItem("other-1", "其他会话", "", 60000),
  ]);
  assert.equal(pendingBadgeText("beta"), "待处理 1");
  assert.equal(pendingBadgeText("gamma"), "待处理 1");
  assert.ok(find(groupByKey("gamma"), (node) => hasClass(node, "pulse-dot")));
  assert.match(statusDot("alpha").className, /\brunning\b/);
  assert.equal(pendingBadgeText("alpha"), "");
  assert.deepEqual(itemIdsByKey("gamma"), [
    "gamma-pending",
    "gamma-running",
    "gamma-idle-new",
    "gamma-idle-old",
  ]);

  // gamma 成为最新且待处理消除；手动折叠/展开状态保持不变。
  await emitInboxUpdate([
    makeItem("alpha-1", "Alpha 会话", "/r/alpha", 80000),
    makeItem("beta-1", "Beta 会话", "/r/beta", 40000),
    ...gammaItems({ pending: 60000, pendingAttention: "none", running: 500, idleNew: 9000 }),
    makeItem("other-1", "其他会话", "", 1000),
  ]);
  assert.equal(pendingBadgeText("beta"), "");
  assert.equal(pendingBadgeText("gamma"), "");
  assert.ok(find(groupByKey("beta"), (node) => hasClass(node, "pulse-dot")));
  assert.ok(find(groupByKey("gamma"), (node) => hasClass(node, "pulse-dot")));
  assert.deepEqual(itemIdsByKey("gamma"), [
    "gamma-running",
    "gamma-pending",
    "gamma-idle-new",
    "gamma-idle-old",
  ]);

  // alpha 成为最新并出现待处理：手动折叠保持，折叠状态圆点同步为 pending。
  await emitInboxUpdate([
    makeItem("alpha-1", "Alpha 会话", "/r/alpha", 100, { attention: "approval" }),
    makeItem("beta-1", "Beta 会话", "/r/beta", 60000),
    ...gammaItems({
      pending: 50000,
      pendingAttention: "none",
      running: 7000,
      idleNew: 90000,
      idleOld: 95000,
    }),
    makeItem("other-1", "其他会话", "", 8000),
  ]);
  assert.equal(pendingBadgeText("alpha"), "");
  assert.match(statusDot("alpha").className, /\bpending\b/);
  assert.equal(pendingBadgeText("beta"), "");
  assert.equal(pendingBadgeText("gamma"), "");

  // 其他会话成为最新仍置底；alpha 待处理消除后折叠圆点恢复运行中。
  await emitInboxUpdate([
    makeItem("alpha-1", "Alpha 会话", "/r/alpha", 1000),
    makeItem("beta-1", "Beta 会话", "/r/beta", 2000),
    ...gammaItems({
      pending: 5000,
      pendingAttention: "none",
      running: 3000,
      idleNew: 9000,
      idleOld: 10000,
    }),
    makeItem("other-1", "其他会话", "", 1),
  ]);
  assert.equal(pendingBadgeText("alpha"), "");
  assert.match(statusDot("alpha").className, /\brunning\b/);
  assert.deepEqual(projectKeys(), ["alpha", "beta", "gamma", "__other__"]);
  assert.match(statusDot("__other__").className, /\brunning\b/);
});

test("项目折叠记忆、单项目超 5 条展开、搜索自动展开、活跃第 6 条全显与登出重置", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/session" && request.method === "DELETE") {
      return jsonResponse(204, {});
    }
    if (request.url === "/mobile/v1/pair" && request.method === "POST") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  const now = Date.now();
  const makeProjectItems = (prefix, titlePrefix, baseOffset) =>
    Array.from({ length: 7 }, (_, index) => ({
      kind: "antigravity",
      id: `${prefix}-${index + 1}`,
      title: `${titlePrefix} ${index + 1}`,
      state: "idle",
      attention: "none",
      workspace: `/r/${prefix}`,
      updatedAt: new Date(now - baseOffset - index * 60 * 1000).toISOString(),
    }));
  const items = [
    ...makeProjectItems("big", "大项目会话", 60 * 1000),
    ...makeProjectItems("second", "二号项目会话", 30 * 60 * 1000),
  ];
  inboxStream.emit("inbox.updated", { sources: {}, items });
  await flush();

  const groupByKey = (key) =>
    find(
      env.root,
      (node) => hasClass(node, "project-group") && node.getAttribute("data-project-key") === key,
    );
  const headerByKey = (key) =>
    find(
      groupByKey(key),
      (node) => node.getAttribute("data-action") === "toggle-project",
    );
  const countItems = (node) =>
    findAll(node, (child) => child.tagName === "BUTTON" && hasClass(child, "inbox-item")).length;
  const searchInput = find(
    env.root,
    (node) => node.tagName === "INPUT" && node.getAttribute("aria-label") === "搜索会话或项目",
  );
  assert.ok(searchInput);
  assert.equal(countItems(groupByKey("big")), 5);
  assert.ok(findButton(groupByKey("big"), "展开其余 2 条"));
  assert.equal(countItems(groupByKey("second")), 5);

  headerByKey("big").click();
  assert.equal(env.app.getState().sidebarProjectExpanded["antigravity:big"], false);
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "false");
  assert.equal(find(groupByKey("big"), (node) => hasClass(node, "project-items")), null);
  inboxStream.emit("inbox.updated", { sources: {}, items });
  await flush();
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "false");
  assert.equal(env.app.getState().sidebarProjectExpanded["antigravity:big"], false);

  searchInput.value = "大项目会话 7";
  fire(searchInput, "input");
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "true");
  assert.deepEqual(
    findAll(groupByKey("big"), (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item")).map(
      (node) => node.getAttribute("data-id"),
    ),
    ["big-7"],
  );
  findByClass(env.root, "search-clear").click();
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "false");

  headerByKey("big").click();
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "true");
  findButton(groupByKey("big"), "展开其余 2 条").click();
  assert.equal(countItems(groupByKey("big")), 7);
  assert.equal(env.app.getState().sidebarProjectShowAll["antigravity:big"], true);
  inboxStream.emit("inbox.updated", { sources: {}, items });
  await flush();
  assert.equal(countItems(groupByKey("big")), 7);
  assert.equal(findButton(groupByKey("big"), "展开其余 2 条"), null);
  headerByKey("big").click();
  assert.equal(headerByKey("big").getAttribute("aria-expanded"), "false");

  searchInput.value = "二号项目会话 6";
  fire(searchInput, "input");
  assert.equal(headerByKey("second").getAttribute("aria-expanded"), "true");
  const secondSix = find(
    groupByKey("second"),
    (node) =>
      node.tagName === "BUTTON" &&
      hasClass(node, "inbox-item") &&
      node.getAttribute("data-id") === "second-6",
  );
  assert.ok(secondSix);
  secondSix.click();
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "antigravity/second-6");
  findByClass(env.root, "search-clear").click();
  assert.equal(env.app.getState().inboxQuery, "");
  assert.equal(headerByKey("second").getAttribute("aria-expanded"), "true");
  assert.equal(countItems(groupByKey("second")), 7);
  assert.equal(findButton(groupByKey("second"), "展开其余 2 条"), null);
  const activeSix = find(
    groupByKey("second"),
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "second-6",
  );
  assert.ok(activeSix);
  assert.ok(hasClass(activeSix, "active"));
  assert.equal(activeSix.getAttribute("aria-current"), "page");

  assert.equal(env.app.getState().sidebarProjectExpanded["antigravity:big"], false);
  assert.equal(env.app.getState().sidebarProjectShowAll["antigravity:big"], true);
  findAction(env.root, "open-menu").click();
  const menuDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "menu-dialog",
  );
  assert.equal(menuDialog.open, true);
  findAction(menuDialog, "logout").click();
  await flush();
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().inboxFilter, "agy");
  assert.deepEqual(env.app.getState().sidebarProjectExpanded, {});
  assert.deepEqual(env.app.getState().sidebarProjectShowAll, {});

  const codeInput = find(
    env.root,
    (node) => node.tagName === "INPUT" && node.getAttribute("id") === "pair-code",
  );
  assert.ok(codeInput);
  codeInput.value = "12345678";
  fire(find(env.root, (node) => node.tagName === "FORM"), "submit");
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().inboxFilter, "agy");
  assert.deepEqual(env.app.getState().sidebarProjectExpanded, {});
  assert.deepEqual(env.app.getState().sidebarProjectShowAll, {});
});

test("顶栏 ··· 菜单抽屉：主题切换持久化、退出吊销会话并关闭菜单", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/session" && request.method === "DELETE") {
      return jsonResponse(204, {});
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const moreButton = findByClass(env.root, "more-button");
  assert.ok(moreButton);
  assert.equal(moreButton.getAttribute("data-action"), "open-menu");
  assert.ok(hasClass(moreButton, "more-button"));
  assert.equal(moreButton.getAttribute("aria-label"), "更多操作");
  moreButton.click();
  const menuDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "menu-dialog",
  );
  assert.equal(menuDialog.open, true);
  assert.equal(menuDialog.getAttribute("closedby"), "any");
  assert.ok(findByClass(menuDialog, "sheet-head"));
  assert.ok(findByClass(menuDialog, "sheet-handle"));
  assert.ok(findByClass(menuDialog, "sheet-scroll"));
  assert.match(findByClass(menuDialog, "menu-device").textContent, /iPhone · Web PWA/);
  assert.equal(findAction(menuDialog, "switch-host").hidden, true);
  assert.equal(findAction(menuDialog, "logout").hidden, false);
  const themeButton = findAction(menuDialog, "toggle-theme");
  assert.match(themeButton.textContent, /当前浅色/);
  themeButton.click();
  assert.equal(env.document.documentElement.getAttribute("data-theme"), "dark");
  assert.equal(env.storage.getItem("weclaw-mobile-theme"), "dark");
  assert.deepEqual(env.storage.keys(), ["weclaw-mobile-theme"]);
  assert.match(themeButton.textContent, /当前深色/);
  assert.match(themeButton.textContent, /切换浅色/);

  findAction(menuDialog, "logout").click();
  assert.equal(menuDialog.open, false);
  await flush();
  const logoutCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/session" && call.method === "DELETE",
  );
  assert.ok(logoutCall);
  assert.equal(logoutCall.credentials, "same-origin");
  assert.equal(logoutCall.headers["X-WeClaw-CSRF"], "csrf-session");
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().paired, false);
  assert.equal(menuDialog.open, false);
  assert.match(env.root.textContent, /已退出本机配对|配对手机端/);
});

test("会话发送成功即时展示用户气泡并跨快照保留，失败不上屏且切会话清理", async (t) => {
  const firstSend = deferred();
  let helloCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (
      request.url === "/mobile/v1/sessions/codex/thread-1/messages" &&
      request.method === "POST"
    ) {
      const body = JSON.parse(request.body || "{}");
      if (body.text === "你好") {
        helloCalls += 1;
        if (helloCalls === 1) {
          return firstSend.promise;
        }
      }
      if (body.text === "失败消息") {
        return jsonResponse(409, { error: { code: "delivery_unknown", message: "结果未知" } });
      }
      return jsonResponse(202, { accepted: true, action: "start", clientMessageId: body.clientMessageId });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [
      { kind: "codex", id: "thread-1", title: "Thread One", state: "idle", attention: "none" },
      { kind: "codex", id: "thread-2", title: "Thread Two", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-1").click();
  await flush();
  const sessionStream = env.EventSource.latest();
  sessionStream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Thread One",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  textarea.value = "你好";
  fire(textarea, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  assert.equal(env.app.getState().sessionSentMessages.length, 0);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("aria-label"), "发送中");

  firstSend.resolve(jsonResponse(202, { accepted: true, action: "start", clientMessageId: "uuid-1" }));
  await flush();
  assert.deepEqual(env.app.getState().sessionSentMessages, ["你好"]);
  let bubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.equal(bubbles.length, 1);
  assert.equal(bubbles[0].textContent, "你好");
  assert.equal(textarea.value, "");

  sessionStream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Thread One",
    state: "idle",
    attention: "none",
    latestReply: "收到",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  assert.deepEqual(env.app.getState().sessionSentMessages, ["你好"]);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 1);

  textarea.value = "失败消息";
  fire(textarea, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  assert.deepEqual(env.app.getState().sessionSentMessages, ["你好"]);
  bubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.equal(bubbles.length, 1);
  assert.doesNotMatch(env.root.textContent, /失败消息/);
  assert.match(env.app.getState().sessionNotice, /结果未确认，不自动重发/);

  for (let index = 1; index <= 11; index += 1) {
    textarea.value = `批量 ${index}`;
    fire(textarea, "input");
    findByClass(env.root, "composer-send").click();
    await flush();
  }
  assert.equal(env.app.getState().sessionSentMessages.length, 10);
  assert.equal(env.app.getState().sessionSentMessages[0], "批量 2");
  assert.equal(env.app.getState().sessionSentMessages[9], "批量 11");
  bubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.equal(bubbles.length, 12);
  assert.equal(bubbles[0].textContent, "你好");
  assert.equal(bubbles[1].textContent, "批量 1");
  assert.equal(bubbles[11].textContent, "批量 11");

  const sidebarToggle = find(
    findByClass(env.root, "session-top"),
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(sidebarToggle);
  sidebarToggle.click();
  const thread2Item = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "thread-2",
  );
  assert.ok(thread2Item);
  thread2Item.click();
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-2");
  assert.equal(env.app.getState().sessionSentMessages.length, 0);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
  env.EventSource.latest().emit("snapshot", {
    kind: "codex",
    id: "thread-2",
    title: "Thread Two",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  assert.equal(env.app.getState().sessionSentMessages.length, 0);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
});

test("启动自动直达最高优先最近活跃会话，关闭收件箱流并打开会话流", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  assert.equal(inboxStream.url, "/mobile/v1/inbox/events");
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().autoOpenSession, true);

  inboxStream.emit("snapshot", {
    sources: {},
    items: [
      {
        kind: "codex",
        id: "recent-1",
        title: "旧会话",
        state: "idle",
        attention: "none",
        updatedAt: "2026-12-15T01:00:00Z",
      },
      {
        kind: "codex",
        id: "running-1",
        title: "运行一",
        state: "running",
        attention: "none",
        updatedAt: "2026-12-15T03:00:00Z",
      },
      {
        kind: "codex",
        id: "running-2",
        title: "运行二",
        state: "running",
        attention: "none",
        updatedAt: "2026-12-15T04:00:00Z",
      },
      {
        kind: "antigravity",
        id: "pending-1",
        title: "待处理一",
        state: "running",
        attention: "approval",
        updatedAt: "2026-12-15T02:00:00Z",
      },
      {
        kind: "codex",
        id: "pending-2",
        title: "待处理二",
        state: "running",
        attention: "user_input",
        updatedAt: "2026-12-15T05:00:00Z",
      },
    ],
  });
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/pending-2");
  assert.equal(env.app.getState().autoOpenSession, false);
  assert.equal(inboxStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);
  const sessionStream = env.EventSource.latest();
  assert.equal(sessionStream.url, "/mobile/v1/sessions/codex/pending-2/events");
  assert.equal(sessionStream.closed, false);
});

test("启动首个收件箱快照为空时停留在空态舞台并保持收件箱流监听", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().autoOpenSession, false);
  assert.equal(env.app.getState().inboxLoaded, true);
  assert.equal(inboxStream.closed, false);
  assert.equal(env.EventSource.active().length, 1);
  assert.match(findByClass(env.root, "sidebar-empty").textContent, /暂无 Antigravity 会话/);
  const stage = findByClass(env.root, "inbox-stage");
  assert.ok(stage);
  assert.match(stage.textContent, /暂无活跃会话/);
  assert.equal(findAction(env.root, "inbox-runs"), null);
  assert.doesNotMatch(stage.textContent, /协作大盘/);

  inboxStream.emit("inbox.updated", {
    sources: {},
    items: [{ kind: "codex", id: "thread-new", title: "新会话", state: "idle", attention: "none" }],
  });
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(inboxStream.closed, false);
  assert.match(stage.textContent, /在侧边栏选择会话/);
  findFilterButton(env.root, "codex").click();
  const newItem = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-new",
  );
  assert.ok(newItem);
});

test("侧边栏按需刷新、活跃高亮、当前会话原地收起与在途请求取消保护", async (t) => {
  const refresh1 = deferred();
  const refresh2 = deferred();
  let inboxCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/inbox" && request.method === "GET") {
      inboxCalls += 1;
      if (inboxCalls === 1) {
        return refresh1.promise;
      }
      if (inboxCalls === 2) {
        return refresh2.promise;
      }
      return jsonResponse(500, { error: { code: "daemon_unavailable", message: "刷新失败" } });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: {},
    items: [
      {
        kind: "codex",
        id: "thread-1",
        title: "会话一",
        state: "idle",
        attention: "none",
        updatedAt: "2026-12-16T02:00:00Z",
      },
      {
        kind: "codex",
        id: "thread-2",
        title: "会话二",
        state: "idle",
        attention: "none",
        updatedAt: "2026-12-16T01:00:00Z",
      },
    ],
  });
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-1");
  const sessionStream1 = env.EventSource.latest();
  assert.equal(sessionStream1.url, "/mobile/v1/sessions/codex/thread-1/events");
  sessionStream1.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "会话一",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();

  const sidebar = findByClass(env.root, "sidebar");
  assert.ok(sidebar);
  const findSessionToggle = () =>
    find(
      findByClass(env.root, "session-top"),
      (node) => node.getAttribute("data-action") === "open-sidebar",
    );
  findSessionToggle().click();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.equal(inboxCalls, 1);
  const firstRefreshCall = env.fetch.calls.find((call) => call.url === "/mobile/v1/inbox");
  assert.ok(firstRefreshCall);
  assert.equal(firstRefreshCall.method, "GET");
  assert.equal(firstRefreshCall.signal.aborted, false);
  assert.equal(env.app.getState().sidebarRefreshing, true);
  assert.match(sidebar.className, /\bopen\b/);
  const activeItem = find(
    sidebar,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-1",
  );
  const otherItem = find(
    sidebar,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-2",
  );
  assert.ok(activeItem);
  assert.ok(otherItem);
  assert.ok(hasClass(activeItem, "active"));
  assert.equal(activeItem.getAttribute("aria-current"), "page");
  assert.equal(hasClass(otherItem, "active"), false);
  assert.equal(otherItem.getAttribute("aria-current"), null);

  activeItem.click();
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.doesNotMatch(sidebar.className, /\bopen\b/);
  assert.equal(firstRefreshCall.signal.aborted, true);
  assert.equal(env.app.getState().sidebarRefreshing, false);
  assert.equal(sessionStream1.closed, false);
  assert.equal(env.EventSource.latest(), sessionStream1);
  assert.equal(env.EventSource.active().length, 1);
  assert.equal(env.EventSource.instances.length, 2);

  refresh1.resolve(
    jsonResponse(200, {
      sources: {},
      items: [
        { kind: "codex", id: "late-1", title: "迟到一", state: "idle", attention: "none" },
      ],
    }),
  );
  await flush();
  assert.deepEqual(
    env.app.getState().inbox.items.map((item) => item.id),
    ["thread-1", "thread-2"],
  );
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-1");

  findSessionToggle().click();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.equal(inboxCalls, 2);
  const secondRefreshCall = env.fetch.calls.filter((call) => call.url === "/mobile/v1/inbox")[1];
  assert.ok(secondRefreshCall);
  assert.equal(secondRefreshCall.signal.aborted, false);
  const otherItem2 = find(
    sidebar,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-2",
  );
  assert.ok(otherItem2);
  otherItem2.click();
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(secondRefreshCall.signal.aborted, true);
  assert.equal(env.app.getState().sessionKey, "codex/thread-2");
  assert.equal(sessionStream1.closed, true);
  const sessionStream2 = env.EventSource.latest();
  assert.equal(sessionStream2.url, "/mobile/v1/sessions/codex/thread-2/events");
  assert.equal(env.EventSource.active().length, 1);
  const activeItem2 = find(
    sidebar,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-2",
  );
  assert.ok(activeItem2);
  assert.ok(hasClass(activeItem2, "active"));
  assert.equal(activeItem2.getAttribute("aria-current"), "page");

  refresh2.resolve(
    jsonResponse(200, {
      sources: {},
      items: [
        { kind: "codex", id: "late-2", title: "迟到二", state: "idle", attention: "none" },
      ],
    }),
  );
  await flush();
  assert.deepEqual(
    env.app.getState().inbox.items.map((item) => item.id),
    ["thread-1", "thread-2"],
  );

  findSessionToggle().click();
  await flush();
  assert.equal(inboxCalls, 3);
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-2");
  assert.equal(sessionStream2.closed, false);
  assert.equal(env.EventSource.active().length, 1);
  assert.match(env.app.getState().inboxError, /桌面端 Codex 暂未连接/);
  const sidebarError = findByClass(env.root, "sidebar-error");
  assert.equal(sidebarError.hidden, false);
  assert.match(sidebarError.textContent, /桌面端 Codex 暂未连接/);
  const closeButton = find(
    sidebar,
    (node) => node.getAttribute("data-action") === "close-sidebar",
  );
  assert.ok(closeButton);
  closeButton.click();
  assert.equal(env.app.getState().sidebarOpen, false);
});

test("Esc 与遮罩关闭侧边栏、侧边栏无协作大盘入口与 dispose 移除键盘监听", async (t) => {
  const sessionItem = {
    kind: "codex",
    id: "thread-1",
    title: "会话一",
    state: "idle",
    attention: "none",
    updatedAt: "2026-12-16T00:00:00Z",
  };
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/inbox" && request.method === "GET") {
      return jsonResponse(200, { sources: {}, items: [sessionItem] });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [sessionItem] });
  await flush();
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "codex/thread-1");
  const sessionStream = env.EventSource.latest();
  assert.equal(sessionStream.url, "/mobile/v1/sessions/codex/thread-1/events");

  const sidebar = findByClass(env.root, "sidebar");
  const backdrop = findByClass(env.root, "sidebar-backdrop");
  assert.ok(sidebar);
  assert.ok(backdrop);
  const findSessionToggle = () =>
    find(
      findByClass(env.root, "session-top"),
      (node) => node.getAttribute("data-action") === "open-sidebar",
    );

  findSessionToggle().click();
  await flush();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.match(sidebar.className, /\bopen\b/);
  assert.equal(backdrop.hidden, false);
  backdrop.click();
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(backdrop.hidden, true);
  assert.doesNotMatch(sidebar.className, /\bopen\b/);

  findSessionToggle().click();
  await flush();
  assert.equal(env.app.getState().sidebarOpen, true);
  fire(env.document, "keydown", { key: "Escape" });
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.doesNotMatch(sidebar.className, /\bopen\b/);

  findSessionToggle().click();
  await flush();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.equal(
    find(
      sidebar,
      (node) => node.tagName === "BUTTON" && node.getAttribute("data-tab") === "runs",
    ),
    null,
  );
  assert.doesNotMatch(sidebar.textContent, /协作大盘/);
  assert.equal(sessionStream.closed, false);

  const headerToggle = find(
    findByClass(env.root, "app-header"),
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  assert.ok(headerToggle);
  headerToggle.click();
  await flush();
  assert.equal(env.app.getState().sidebarOpen, true);
  env.app.dispose();
  fire(env.document, "keydown", { key: "Escape" });
  assert.equal(env.app.getState().sidebarOpen, true);
});

test("窄屏关闭侧边栏不可聚焦，宽屏切换恢复交互且 dispose 移除 MediaQuery 监听", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  let mediaMatches = false;
  const mediaListeners = new Set();
  const mediaQuery = {
    media: "(min-width: 900px)",
    get matches() {
      return mediaMatches;
    },
    addEventListener(type, handler) {
      if (type === "change") {
        mediaListeners.add(handler);
      }
    },
    removeEventListener(type, handler) {
      if (type === "change") {
        mediaListeners.delete(handler);
      }
    },
  };
  const triggerMediaChange = (matches) => {
    mediaMatches = matches;
    for (const handler of [...mediaListeners]) {
      handler({ matches, media: mediaQuery.media });
    }
  };
  const env = mountApp({
    fetchHandler,
    onMount: (value) => {
      value.window.matchMedia = () => mediaQuery;
    },
  });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const sidebar = env.document.getElementById("app-sidebar");
  assert.ok(sidebar);
  assert.equal(env.app.getState().paired, true);
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(sidebar.inert, true);
  assert.equal(sidebar.getAttribute("inert"), "");
  assert.equal(sidebar.getAttribute("aria-hidden"), "true");

  const openToggle = findAction(env.root, "open-sidebar");
  assert.ok(openToggle);
  openToggle.click();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.equal(sidebar.inert, false);
  assert.equal(sidebar.hasAttribute("inert"), false);
  assert.equal(sidebar.getAttribute("aria-hidden"), null);

  const closeButton = findAction(env.root, "close-sidebar");
  assert.ok(closeButton);
  closeButton.click();
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(sidebar.inert, true);
  assert.equal(sidebar.getAttribute("inert"), "");
  assert.equal(sidebar.getAttribute("aria-hidden"), "true");

  assert.equal(mediaListeners.size, 1);
  triggerMediaChange(true);
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(sidebar.inert, false);
  assert.equal(sidebar.hasAttribute("inert"), false);
  assert.equal(sidebar.getAttribute("aria-hidden"), null);

  env.app.dispose();
  assert.equal(mediaListeners.size, 0);
  triggerMediaChange(false);
  assert.equal(sidebar.inert, false);
  assert.equal(sidebar.getAttribute("aria-hidden"), null);
});

test("侧边栏滑动手势：右滑打开、左滑关闭并忽略纵向/滚动区/弹窗/touchcancel", async (t) => {
  let desktopSidebar = false;
  const { env } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        { id: "u1", role: "user", text: "问题" },
        {
          id: "a1",
          role: "assistant",
          text: "| 列 | 值 |\n| --- | --- |\n| A | B |\n\n```js\nconst x = 1;\n```",
        },
      ],
    },
    onMount: (value) => {
      value.window.matchMedia = () => ({
        get matches() {
          return desktopSidebar;
        },
      });
    },
  });
  const state = env.app.getState();
  const sidebar = findByClass(env.root, "sidebar");
  const sessionStream = findByClass(env.root, "session-stream");
  const tableWrap = findByClass(env.root, "md-table-wrap");
  const codeScroll = findByClass(env.root, "code-scroll");
  assert.ok(sidebar && sessionStream && tableWrap && codeScroll);
  for (const type of ["touchstart", "touchmove", "touchend", "touchcancel"]) {
    assert.equal((env.root.listeners.get(type) || []).length, 1);
  }

  const swipe = (target, fromX, fromY, toX, toY) => {
    fire(env.root, "touchstart", {
      target,
      touches: [{ clientX: fromX, clientY: fromY }],
    });
    fire(env.root, "touchmove", {
      target,
      touches: [{ clientX: toX, clientY: toY }],
    });
    fire(env.root, "touchend", {
      target,
      touches: [],
      changedTouches: [{ clientX: toX, clientY: toY }],
    });
  };

  swipe(sessionStream, 20, 200, 120, 203);
  assert.equal(state.sidebarOpen, true);

  const sidebarHead = findByClass(sidebar, "sidebar-head") || sidebar;
  swipe(sidebarHead, 220, 200, 120, 203);
  assert.equal(state.sidebarOpen, false);

  swipe(sessionStream, 20, 200, 80, 270);
  assert.equal(state.sidebarOpen, false);

  const tableCell = find(tableWrap, (node) => node.tagName === "TD") || tableWrap;
  swipe(tableCell, 20, 200, 160, 204);
  assert.equal(state.sidebarOpen, false);

  const codeNode = find(codeScroll, (node) => node.tagName === "CODE") || codeScroll;
  swipe(codeNode, 20, 200, 160, 204);
  assert.equal(state.sidebarOpen, false);

  findAction(env.root, "open-menu").click();
  const menuDialog = env.document.getElementById("menu-dialog");
  assert.equal(menuDialog.open, true);
  swipe(sessionStream, 20, 200, 160, 204);
  assert.equal(state.sidebarOpen, false);
  fire(menuDialog, "cancel");
  assert.equal(menuDialog.open, false);

  fire(env.root, "touchstart", {
    target: sessionStream,
    touches: [
      { clientX: 20, clientY: 200 },
      { clientX: 30, clientY: 210 },
    ],
  });
  fire(env.root, "touchend", {
    target: sessionStream,
    touches: [],
    changedTouches: [{ clientX: 150, clientY: 203 }],
  });
  assert.equal(state.sidebarOpen, false);

  fire(env.root, "touchstart", {
    target: sessionStream,
    touches: [{ clientX: 20, clientY: 200 }],
  });
  fire(env.root, "touchmove", {
    target: sessionStream,
    touches: [{ clientX: 120, clientY: 203 }],
  });
  fire(env.root, "touchcancel", {
    target: sessionStream,
    touches: [],
  });
  fire(env.root, "touchend", {
    target: sessionStream,
    touches: [],
    changedTouches: [{ clientX: 150, clientY: 203 }],
  });
  assert.equal(state.sidebarOpen, false);

  swipe(sessionStream, 20, 200, 120, 203);
  assert.equal(state.sidebarOpen, true);
  const searchInput = find(sidebar, (node) => node.tagName === "INPUT");
  assert.ok(searchInput);
  swipe(searchInput, 220, 200, 120, 203);
  assert.equal(state.sidebarOpen, true);
  swipe(sidebarHead, 220, 200, 120, 203);
  assert.equal(state.sidebarOpen, false);
  for (const type of ["touchstart", "touchmove", "touchend", "touchcancel"]) {
    assert.equal((env.root.listeners.get(type) || []).length, 1);
  }

  desktopSidebar = true;
  const fetchCountBeforeDesktopSwipe = env.fetch.calls.length;
  swipe(sessionStream, 20, 200, 120, 203);
  assert.equal(state.sidebarOpen, false);
  assert.equal(env.fetch.calls.length, fetchCountBeforeDesktopSwipe);

  env.app.dispose();
  for (const type of ["touchstart", "touchmove", "touchend", "touchcancel"]) {
    assert.equal((env.root.listeners.get(type) || []).length, 0);
  }
});

async function openChatSession(
  t,
  { fetchHandler, kind = "codex", id = "thread-1", snapshot = null, onMount = null },
) {
  const env = mountApp({ fetchHandler, onMount });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [{ kind, id, title: "Chat Thread", state: "idle", attention: "none" }],
  });
  await flush();
  find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === id,
  ).click();
  await flush();
  const stream = env.EventSource.latest();
  if (snapshot) {
    stream.emit("snapshot", snapshot);
    await flush();
  }
  return { env, stream };
}

function chatSessionFetch(extra) {
  return async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-chat",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return extra(request);
  };
}

test("聊天流：按时间渲染多轮历史消息，无 messages 时回退 latestReply", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        { id: "m1", role: "user", text: "问一" },
        { id: "m2", role: "assistant", text: "答一" },
        { id: "m3", role: "user", text: "问二" },
        { id: "m4", role: "assistant", text: "**答二**" },
      ],
      latestReply: "**答二**",
    },
  });
  const turns = findAll(env.root, (node) => hasClass(node, "chat-turn"));
  assert.deepEqual(
    turns.map((node) => (hasClass(node, "user-turn") ? "user" : "assistant")),
    ["user", "assistant", "user", "assistant"],
  );
  assert.deepEqual(
    findAll(env.root, (node) => hasClass(node, "user-bubble")).map((node) => node.textContent),
    ["问一", "问二"],
  );
  const assistantBodies = findAll(env.root, (node) => hasClass(node, "assistant-turn"));
  assert.equal(assistantBodies.length, 2);
  assert.equal(find(turns[1], (node) => hasClass(node, "reply-body")).textContent, "答一");
  assert.equal(find(turns[3], (node) => node.tagName === "STRONG").textContent, "答二");

  stream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "idle",
    attention: "none",
    latestReply: "仅最新回复",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
  assert.equal(findAll(env.root, (node) => hasClass(node, "assistant-turn")).length, 1);
  assert.match(
    findByClass(env.root, "reply-body").textContent,
    /仅最新回复/,
  );
});

test("聊天流：新消息追加在底部、turn.started 去重、进度零重建且终态结算收起", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) => {
      if (request.url === "/mobile/v1/sessions/codex/thread-1/messages" && request.method === "POST") {
        const body = JSON.parse(request.body || "{}");
        return jsonResponse(202, {
          accepted: true,
          action: "start",
          turnId: "turn-2",
          clientMessageId: body.clientMessageId,
        });
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    }),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        { id: "old-user", role: "user", text: "旧问题" },
        { id: "old-reply", role: "assistant", text: "旧回答" },
      ],
    },
  });
  const oldReplyBody = find(
    env.root,
    (node) => hasClass(node, "reply-body") && node.textContent.includes("旧回答"),
  );
  assert.ok(oldReplyBody);
  const oldMarkdown = find(oldReplyBody, (node) => hasClass(node, "markdown"));
  assert.ok(oldMarkdown);

  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  textarea.value = "新问题";
  fire(textarea, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  assert.equal(env.app.getState().sessionLiveTurn.phase, "accepted");
  const liveTurn = findByClass(env.root, "live-turn");
  assert.equal(liveTurn.hidden, false);
  assert.match(liveTurn.textContent, /等待响应…/);
  assert.equal(findAll(liveTurn, (node) => hasClass(node, "thinking-row")).length, 1);
  assert.equal(findByClass(liveTurn, "thinking-timer").textContent, "0:00");
  assert.equal(findByClass(liveTurn, "progress-details").hidden, true);
  const userBubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.deepEqual(userBubbles.map((node) => node.textContent), ["旧问题", "新问题"]);
  const feedTurns = findAll(env.root, (node) => hasClass(node, "chat-turn"));
  assert.equal(feedTurns.length, 3);
  assert.ok(hasClass(feedTurns[2], "user-turn"));
  assert.equal(feedTurns[2].textContent, "新问题");

  stream.emit("turn.started", { offset: 10, turnId: "turn-2", text: "新问题" });
  await flush();
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 2);
  assert.equal(env.app.getState().sessionLiveTurn.phase, "running");
  assert.match(findByClass(env.root, "live-turn").textContent, /正在思考…/);

  stream.emit("turn.progress", { text: "正在读取文件", progress: ["正在读取文件"] });
  await flush();
  const liveProgress = findByClass(findByClass(env.root, "live-turn"), "progress-details");
  assert.equal(liveProgress.hidden, true);
  assert.equal(liveProgress.open, false);
  assert.match(liveProgress.textContent, /1 步/);
  const singleStepRow = findByClass(env.root, "thinking-row");
  assert.equal(singleStepRow.hidden, false);
  assert.equal(findByClass(singleStepRow, "thinking-text").textContent, "正在读取文件");
  assert.equal(findByClass(singleStepRow, "thinking-timer").textContent, "0:00");
  assert.doesNotMatch(findByClass(env.root, "live-turn").textContent, /正在思考…/);
  assert.equal(oldReplyBody._mdSignature, "旧回答");
  assert.equal(oldReplyBody.parentNode !== null, true);
  assert.equal(oldMarkdown.parentNode, oldReplyBody);

  stream.emit("turn.progress", {
    text: "正在修改文件",
    progress: ["正在读取文件", "正在修改文件"],
  });
  await flush();
  assert.equal(
    findByClass(findByClass(env.root, "live-turn"), "progress-details").hidden,
    false,
  );
  const multiStepDetails = findByClass(
    findByClass(env.root, "live-turn"),
    "progress-details",
  );
  assert.equal(
    findByClass(findByClass(env.root, "live-turn"), "thinking-row").hidden,
    true,
  );
  assert.match(multiStepDetails.textContent, /正在修改文件/);
  assert.match(multiStepDetails.textContent, /2 步/);
  assert.equal(findByClass(multiStepDetails, "progress-timer").textContent, "0:00");
  assert.equal(findByClass(env.root, "activity-earbar"), null);
  const liveProgressItems = findAll(
    findByClass(findByClass(env.root, "live-turn"), "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.equal(liveProgressItems.length, 2);
  assert.ok(hasClass(liveProgressItems[0], "progress-step-done"));
  assert.ok(hasClass(liveProgressItems[1], "progress-step-active"));
  assert.equal(find(oldReplyBody, (node) => hasClass(node, "markdown")), oldMarkdown);

  stream.emit("turn.terminal", { turnId: "turn-2", state: "idle", reply: "新回答" });
  await flush();
  assert.equal(env.app.getState().sessionLiveTurn, null);
  assert.equal(findByClass(env.root, "live-turn").hidden, true);
  assert.equal(
    env.scheduler.pending().some((timer) => timer.delay === 1000),
    false,
  );
  const assistantTurns = findAll(env.root, (node) => hasClass(node, "assistant-turn"));
  assert.equal(assistantTurns.length, 2);
  assert.match(assistantTurns[0].textContent, /旧回答/);
  assert.match(assistantTurns[1].textContent, /新回答/);
  const settledDetails = findByClass(assistantTurns[1], "progress-details");
  assert.equal(settledDetails.open, false);
  assert.match(settledDetails.textContent, /已完成 · 2 个步骤/);
  assert.equal(
    findAll(
      findByClass(settledDetails, "progress-list"),
      (node) => node.tagName === "LI" && hasClass(node, "progress-step-done"),
    ).length,
    2,
  );
  assert.equal(oldReplyBody.parentNode !== null, true);
  assert.equal(env.app.getState().sessionReply, "新回答");
});

test("聊天流：空输入禁用发送，409 delivery_unknown 与失败不落用户气泡也不建活轮次", async (t) => {
  let postCalls = 0;
  const { env } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) => {
      if (request.url === "/mobile/v1/sessions/codex/thread-1/messages" && request.method === "POST") {
        postCalls += 1;
        const body = JSON.parse(request.body || "{}");
        if (body.text === "会失败") {
          return jsonResponse(409, { error: { code: "delivery_unknown", message: "结果未知" } });
        }
        return jsonResponse(500, { error: { code: "unexpected", message: "服务错误" } });
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    }),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
    },
  });
  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  let sendButton = findByClass(env.root, "composer-send");
  assert.equal(sendButton.disabled, true);
  textarea.value = "   ";
  fire(textarea, "input");
  sendButton = findByClass(env.root, "composer-send");
  assert.equal(sendButton.disabled, true);
  sendButton.click();
  await flush();
  assert.equal(postCalls, 0);

  textarea.value = "会失败";
  fire(textarea, "input");
  sendButton = findByClass(env.root, "composer-send");
  assert.equal(sendButton.disabled, false);
  sendButton.click();
  await flush();
  assert.equal(postCalls, 1);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
  assert.equal(env.app.getState().sessionMessages.length, 0);
  assert.equal(env.app.getState().sessionLiveTurn, null);
  assert.equal(findByClass(env.root, "live-turn").hidden, true);
  assert.match(env.app.getState().sessionNotice, /结果未确认，不自动重发/);
  assert.equal(textarea.value, "会失败");

  textarea.value = "服务错误";
  fire(textarea, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  assert.equal(postCalls, 2);
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 0);
  assert.equal(env.app.getState().sessionLiveTurn, null);
  assert.ok(env.app.getState().sessionError);
});

test("聊天流：内部滚动贴底跟随、手势释放 150ms 防抖回底与 dispose 清理滚动监听", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
  });
  const sessionStream = findByClass(env.root, "session-stream");
  assert.ok(sessionStream);
  sessionStream.scrollHeight = 1600;
  sessionStream.clientHeight = 800;
  sessionStream.scrollTop = 0;
  const snapshotBase = {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "idle",
    attention: "none",
    latestReply: "历史回复",
    capabilities: { send: true, interrupt: true, respond: true },
  };
  stream.emit("snapshot", snapshotBase);
  await flush();
  assert.equal(sessionStream.scrollTop, 800);
  assert.equal(env.window.scrollY, 0);
  assert.equal((sessionStream.listeners.get("scroll") || []).length, 1);
  assert.equal((sessionStream.listeners.get("touchmove") || []).length, 1);
  assert.equal((sessionStream.listeners.get("wheel") || []).length, 1);
  assert.equal((sessionStream.listeners.get("pointerdown") || []).length, 0);
  assert.equal(env.scheduler.runNext(), true);

  sessionStream.scrollHeight = 2000;
  stream.emit("snapshot", { ...snapshotBase, latestReply: "历史回复\n继续输出" });
  await flush();
  assert.equal(sessionStream.scrollTop, 1200);
  assert.equal(env.app.getState().scrollFollowMode, "following");
  const scrollButton = findByClass(env.root, "scroll-bottom-btn");
  assert.ok(scrollButton);
  assert.equal(scrollButton.hidden, true);
  assert.equal(scrollButton.getAttribute("data-action"), "scroll-bottom");
  assert.equal(scrollButton.getAttribute("aria-label"), "回到底部");
  assert.equal(env.scheduler.runNext(), true);

  sessionStream.scrollTop = 900;
  sessionStream.dispatchEvent(new FakeEvent("touchmove", { target: sessionStream }));
  sessionStream.dispatchEvent(new FakeEvent("scroll", { target: sessionStream }));
  assert.equal(env.app.getState().scrollFollowMode, "released");
  assert.equal(scrollButton.hidden, true);
  assert.deepEqual(
    env.scheduler.pending().map((timer) => timer.delay),
    [150],
  );
  assert.equal(env.scheduler.runNext(), true);
  await flush();
  assert.equal(scrollButton.hidden, false);

  sessionStream.scrollHeight = 2200;
  stream.emit("snapshot", { ...snapshotBase, latestReply: "历史回复\n后台继续增长" });
  await flush();
  assert.equal(sessionStream.scrollTop, 900);
  assert.equal(scrollButton.hidden, false);

  scrollButton.click();
  assert.equal(sessionStream.scrollTop, 1400);
  assert.equal(scrollButton.hidden, true);
  assert.equal(env.app.getState().scrollFollowMode, "following");

  env.app.dispose();
  assert.equal((sessionStream.listeners.get("scroll") || []).length, 0);
  assert.equal((sessionStream.listeners.get("touchmove") || []).length, 0);
  assert.equal((sessionStream.listeners.get("wheel") || []).length, 0);
  assert.equal(env.scheduler.pending().length, 0);
});

test("聊天流：202 后陈旧 idle 快照不清除 accepted 活轮次，用户气泡保持在旧回复下方", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) => {
      if (request.url === "/mobile/v1/sessions/codex/thread-1/messages" && request.method === "POST") {
        const body = JSON.parse(request.body || "{}");
        return jsonResponse(202, {
          accepted: true,
          action: "start",
          turnId: "turn-2",
          clientMessageId: body.clientMessageId,
        });
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    }),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        { id: "old-user", role: "user", text: "旧问题" },
        { id: "old-reply", role: "assistant", text: "旧回答" },
      ],
    },
  });
  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  textarea.value = "新问题";
  fire(textarea, "input");
  findByClass(env.root, "composer-send").click();
  await flush();
  let live = env.app.getState().sessionLiveTurn;
  assert.ok(live);
  assert.equal(live.phase, "accepted");
  assert.equal(live.turnId, "turn-2");
  assert.equal(live.userText, "新问题");
  assert.equal(live.anchorAssistantText, "旧回答");
  assert.ok(live.userKey);

  stream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
    messages: [
      { id: "old-user", role: "user", text: "旧问题" },
      { id: "old-reply", role: "assistant", text: "旧回答" },
    ],
  });
  await flush();
  live = env.app.getState().sessionLiveTurn;
  assert.ok(live);
  assert.equal(live.active, true);
  assert.equal(live.phase, "accepted");
  assert.match(findByClass(env.root, "live-turn").textContent, /等待响应…/);
  let turns = findAll(env.root, (node) => hasClass(node, "chat-turn"));
  assert.equal(turns.length, 3);
  assert.match(turns[1].textContent, /旧回答/);
  assert.ok(hasClass(turns[2], "user-turn"));
  assert.equal(turns[2].textContent, "新问题");
  const pendingLocal = env.app.getState().sessionMessages.find(
    (message) => message.local && message.text === "新问题",
  );
  assert.ok(pendingLocal);
  assert.equal(pendingLocal.turnId, "turn-2");
  assert.equal(Boolean(pendingLocal.linked), false);

  stream.emit("turn.started", { offset: 20, turnId: "turn-2", text: "新问题" });
  await flush();
  assert.equal(env.app.getState().sessionLiveTurn.phase, "running");
  assert.equal(findAll(env.root, (node) => hasClass(node, "user-bubble")).length, 2);

  stream.emit("turn.terminal", { turnId: "turn-2", state: "idle", reply: "新回答" });
  await flush();
  assert.equal(env.app.getState().sessionLiveTurn, null);
  turns = findAll(env.root, (node) => hasClass(node, "chat-turn"));
  assert.equal(turns.length, 4);
  assert.equal(turns[2].textContent, "新问题");
  assert.match(turns[3].textContent, /新回答/);
  const settledLocal = env.app.getState().sessionMessages.find(
    (message) => message.local && message.text === "新问题",
  );
  assert.equal(settledLocal.linked, true);
});

test("聊天流：快照含新助手回复但缺少本地用户消息时，气泡插在新回复之前", async (t) => {
  const scenarios = [
    {
      text: "带轮次问题",
      turnId: "turn-9",
      snapshotTurnId: "turn-9",
      newReply: "新回复带轮次",
    },
    {
      text: "无轮次问题",
      turnId: "",
      snapshotTurnId: "",
      newReply: "新回复无轮次",
    },
  ];
  for (const scenario of scenarios) {
    const { env, stream } = await openChatSession(t, {
      fetchHandler: chatSessionFetch(async (request) => {
        if (request.url === "/mobile/v1/sessions/codex/thread-1/messages" && request.method === "POST") {
          const body = JSON.parse(request.body || "{}");
          const payload = {
            accepted: true,
            action: "start",
            clientMessageId: body.clientMessageId,
          };
          if (scenario.turnId) {
            payload.turnId = scenario.turnId;
          }
          return jsonResponse(202, payload);
        }
        return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
      }),
      snapshot: {
        kind: "codex",
        id: "thread-1",
        title: "Chat Thread",
        state: "idle",
        attention: "none",
        capabilities: { send: true, interrupt: true, respond: true },
        messages: [{ id: "old-reply", role: "assistant", text: "旧回答" }],
      },
    });
    const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
    textarea.value = scenario.text;
    fire(textarea, "input");
    findByClass(env.root, "composer-send").click();
    await flush();
    assert.equal(env.app.getState().sessionLiveTurn.phase, "accepted");

    const newAssistant = {
      id: "new-reply",
      role: "assistant",
      text: scenario.newReply,
    };
    if (scenario.snapshotTurnId) {
      newAssistant.turnId = scenario.snapshotTurnId;
    }
    stream.emit("snapshot", {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        { id: "old-reply", role: "assistant", text: "旧回答" },
        newAssistant,
      ],
    });
    await flush();
    assert.equal(env.app.getState().sessionLiveTurn, null);
    const turns = findAll(env.root, (node) => hasClass(node, "chat-turn"));
    assert.equal(turns.length, 3);
    assert.match(turns[0].textContent, /旧回答/);
    assert.ok(hasClass(turns[1], "user-turn"));
    assert.equal(turns[1].textContent, scenario.text);
    assert.match(turns[2].textContent, new RegExp(scenario.newReply));
    assert.deepEqual(
      findAll(env.root, (node) => hasClass(node, "user-bubble")).map((node) => node.textContent),
      [scenario.text],
    );
  }
});

test("聊天流：Antigravity 迟到 turn.started 按精确 ID 去重且不重开运行态", async (t) => {
  const { env, stream } = await openChatSession(t, {
    kind: "antigravity",
    id: "conv-1",
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "antigravity",
      id: "conv-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: false, respond: false },
      messages: [
        { id: "ag-120", role: "user", text: "你好" },
        { id: "ag-200", role: "assistant", text: "收到" },
      ],
    },
  });
  stream.emit("turn.started", { offset: 120, text: "你好" });
  await flush();
  const state = env.app.getState();
  assert.equal(state.sessionMessages.length, 2);
  assert.deepEqual(
    state.sessionMessages.map((message) => `${message.role}:${message.text}`),
    ["user:你好", "assistant:收到"],
  );
  assert.equal(state.sessionLiveTurn, null);
  assert.equal(state.session.state, "idle");
  assert.equal(findByClass(env.root, "live-turn").hidden, true);
  assert.deepEqual(
    findAll(env.root, (node) => hasClass(node, "user-bubble")).map((node) => node.textContent),
    ["你好"],
  );
});

test("聊天流：Antigravity 新偏移同文案 turn.started 不误吞合法重复指令", async (t) => {
  const { env, stream } = await openChatSession(t, {
    kind: "antigravity",
    id: "conv-1",
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "antigravity",
      id: "conv-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: false, respond: false },
      messages: [
        { id: "ag-120", role: "user", text: "继续" },
        { id: "ag-200", role: "assistant", text: "已继续" },
      ],
    },
  });
  stream.emit("turn.started", { offset: 360, text: "继续" });
  await flush();
  const state = env.app.getState();
  assert.equal(state.sessionMessages.length, 3);
  const appended = state.sessionMessages[2];
  assert.equal(appended.role, "user");
  assert.equal(appended.text, "继续");
  assert.equal(appended.id, "ag-360");
  assert.ok(state.sessionLiveTurn);
  assert.equal(state.sessionLiveTurn.phase, "running");
  assert.equal(state.session.state, "running");
  assert.deepEqual(
    findAll(env.root, (node) => hasClass(node, "user-bubble")).map((node) => node.textContent),
    ["继续", "继续"],
  );
});

test("单主槽位 Send/Steer/Stop、500ms 停止冷却与运行态消息流状态", async (t) => {
  let messageCalls = 0;
  let interruptCalls = 0;
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) => {
      if (request.url.endsWith("/interrupt") && request.method === "POST") {
        interruptCalls += 1;
        return jsonResponse(202, { accepted: true, turnId: "turn-1" });
      }
      if (request.url.endsWith("/messages") && request.method === "POST") {
        messageCalls += 1;
        const body = JSON.parse(request.body || "{}");
        return jsonResponse(202, {
          accepted: true,
          action: "steer",
          turnId: "turn-1",
          clientMessageId: body.clientMessageId,
        });
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    }),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "running",
      attention: "none",
      activeTurnId: "turn-1",
      capabilities: { send: true, interrupt: true, respond: true },
      progress: ["执行中步骤"],
      interactions: [],
    },
  });
  const mainButton = findByClass(env.root, "composer-send");
  assert.equal(mainButton.getAttribute("data-action"), "interrupt");
  assert.equal(mainButton.getAttribute("aria-label"), "停止");
  assert.ok(hasClass(mainButton, "is-stop"));
  assert.equal(mainButton.disabled, false);
  assert.ok(find(mainButton, (node) => node.tagName === "RECT"));

  assert.equal(findByClass(env.root, "activity-earbar"), null);
  assert.equal(findAction(env.root, "interrupt-earbar"), null);
  const liveTurn = findByClass(env.root, "live-turn");
  assert.equal(liveTurn.hidden, false);
  const thinkingRow = findByClass(liveTurn, "thinking-row");
  assert.equal(thinkingRow.hidden, false);
  assert.match(thinkingRow.textContent, /执行中步骤/);
  assert.equal(findByClass(thinkingRow, "thinking-timer").textContent, "0:00");
  assert.equal(findByClass(liveTurn, "progress-details").hidden, true);
  assert.ok(env.scheduler.pending().some((timer) => timer.delay === 1000));

  mainButton.click();
  const interruptDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "interrupt-dialog",
  );
  assert.equal(interruptDialog.open, true);
  fire(interruptDialog, "cancel");
  assert.equal(interruptDialog.open, false);

  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  assert.equal(textarea.disabled, false);
  textarea.value = "补充指令";
  fire(textarea, "input");
  assert.equal(mainButton.getAttribute("data-action"), "send");
  assert.equal(mainButton.getAttribute("aria-label"), "Steer");
  assert.ok(hasClass(mainButton, "is-steer"));
  assert.equal(mainButton.disabled, false);
  assert.ok(
    find(
      mainButton,
      (node) =>
        node.tagName === "PATH" &&
        String(node.getAttribute("d") || "").includes("M6 18c0-6.2"),
    ),
  );

  textarea.value = "";
  fire(textarea, "input");
  assert.equal(mainButton.getAttribute("aria-label"), "停止");
  mainButton.click();
  assert.equal(interruptDialog.open, true);
  findButton(interruptDialog, "确认停止").click();
  await flush();
  assert.equal(interruptCalls, 1);
  assert.equal(env.app.getState().interruptBusy, true);
  assert.equal(mainButton.disabled, true);
  assert.equal(mainButton.getAttribute("aria-label"), "正在停止");

  stream.emit("turn.terminal", { turnId: "turn-1", state: "idle", reply: "完成" });
  await flush();
  const state = env.app.getState();
  assert.equal(state.interruptBusy, false);
  assert.ok(state.stopGuardUntil > Date.now());
  assert.equal(mainButton.getAttribute("data-action"), "send");
  assert.equal(mainButton.getAttribute("aria-label"), "发送");
  assert.equal(mainButton.disabled, true);
  textarea.value = "补充指令";
  fire(textarea, "input");
  assert.equal(mainButton.disabled, false);
  mainButton.click();
  await flush();
  assert.equal(messageCalls, 0);

  state.stopGuardUntil = 0;
  mainButton.click();
  await flush();
  assert.equal(messageCalls, 1);

  stream.emit("interaction.pending", {
    id: "int-1",
    kind: "approval",
    prompt: "确认吗",
    options: [{ id: "allow_once", label: "允许" }],
  });
  await flush();
  assert.equal(findByClass(env.root, "activity-earbar"), null);
});

test("外接键盘 Enter 发送、软键盘换行与 Safari 30ms 中文 IME 保护", async (t) => {
  let coarse = true;
  const viewportListeners = { resize: new Set(), scroll: new Set() };
  const visualViewport = {
    width: 390,
    height: 800,
    offsetTop: 0,
    addEventListener(type, handler) {
      if (viewportListeners[type]) {
        viewportListeners[type].add(handler);
      }
    },
    removeEventListener(type, handler) {
      if (viewportListeners[type]) {
        viewportListeners[type].delete(handler);
      }
    },
  };
  const messageCalls = [];
  const { env } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) => {
      if (request.url.endsWith("/messages") && request.method === "POST") {
        const body = JSON.parse(request.body || "{}");
        messageCalls.push(body.text);
        return jsonResponse(202, {
          accepted: true,
          action: "start",
          turnId: "turn-k",
          clientMessageId: body.clientMessageId,
        });
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    }),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
    },
    onMount: (value) => {
      value.window.innerWidth = 390;
      value.window.innerHeight = 800;
      value.window.visualViewport = visualViewport;
      value.window.matchMedia = (query) => ({
        matches: String(query).includes("pointer: coarse") ? coarse : false,
      });
    },
  });
  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  assert.equal(textarea.getAttribute("enterkeyhint"), "enter");
  const pressEnter = (extra = {}) => {
    const event = new FakeEvent("keydown", {
      key: "Enter",
      code: "Enter",
      target: textarea,
      ...extra,
    });
    textarea.dispatchEvent(event);
    return event;
  };

  textarea.value = "外接键盘";
  fire(textarea, "input");
  let enterEvent = pressEnter();
  assert.equal(enterEvent.defaultPrevented, true);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘"]);

  textarea.value = "换行草稿";
  fire(textarea, "input");
  enterEvent = pressEnter({ shiftKey: true });
  assert.equal(enterEvent.defaultPrevented, false);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘"]);

  enterEvent = pressEnter({ code: "" });
  assert.equal(enterEvent.defaultPrevented, false);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘"]);

  visualViewport.height = 600;
  enterEvent = pressEnter();
  assert.equal(enterEvent.defaultPrevented, false);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘"]);

  visualViewport.height = 800;
  textarea.value = "小键盘回车";
  fire(textarea, "input");
  enterEvent = pressEnter({ code: "NumpadEnter" });
  assert.equal(enterEvent.defaultPrevented, true);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘", "小键盘回车"]);

  textarea.value = "组合输入";
  fire(textarea, "input");
  fire(textarea, "compositionend");
  enterEvent = pressEnter();
  assert.equal(enterEvent.defaultPrevented, false);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘", "小键盘回车"]);

  await new Promise((resolve) => setTimeout(resolve, 35));
  enterEvent = pressEnter();
  assert.equal(enterEvent.defaultPrevented, true);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘", "小键盘回车", "组合输入"]);

  visualViewport.height = 500;
  textarea.value = "命令发送";
  fire(textarea, "input");
  enterEvent = pressEnter({ ctrlKey: true });
  assert.equal(enterEvent.defaultPrevented, true);
  await flush();
  assert.deepEqual(messageCalls, ["外接键盘", "小键盘回车", "组合输入", "命令发送"]);

  textarea.value = "元发送";
  fire(textarea, "input");
  enterEvent = pressEnter({ metaKey: true });
  assert.equal(enterEvent.defaultPrevented, true);
  await flush();
  assert.deepEqual(messageCalls, [
    "外接键盘",
    "小键盘回车",
    "组合输入",
    "命令发送",
    "元发送",
  ]);
});

test("点击聊天流内控件不误断跟底，真实上翻滚动才释放回底胶囊", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
  });
  const sessionStream = findByClass(env.root, "session-stream");
  assert.ok(sessionStream);
  sessionStream.scrollHeight = 1600;
  sessionStream.clientHeight = 800;
  sessionStream.scrollTop = 0;
  const snapshotBase = {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
    latestReply: ["说明", "", "```js", "const copied = 1;", "```"].join("\n"),
  };
  stream.emit("snapshot", snapshotBase);
  await flush();
  assert.equal(sessionStream.scrollTop, 800);
  assert.equal(env.scheduler.runNext(), true);

  sessionStream.scrollHeight = 2000;
  stream.emit("snapshot", { ...snapshotBase, latestReply: `${snapshotBase.latestReply}\n继续` });
  await flush();
  assert.equal(sessionStream.scrollTop, 1200);
  assert.equal(env.app.getState().scrollFollowMode, "following");
  assert.equal(env.scheduler.runNext(), true);
  const scrollButton = findByClass(env.root, "scroll-bottom-btn");
  assert.ok(scrollButton);
  assert.equal(scrollButton.hidden, true);

  sessionStream.scrollHeight = 2100;
  sessionStream.scrollTop = 1200;
  assert.ok(sessionStream.scrollHeight - sessionStream.clientHeight - sessionStream.scrollTop > 40);
  sessionStream.dispatchEvent(new FakeEvent("pointerdown", { target: sessionStream }));
  const copyButton = findButton(sessionStream, "复制");
  assert.ok(copyButton);
  copyButton.click();
  await flush();
  assert.equal(env.app.getState().scrollFollowMode, "following");
  assert.equal(scrollButton.hidden, true);

  sessionStream.dispatchEvent(
    new FakeEvent("wheel", { target: sessionStream, deltaY: 60 }),
  );
  sessionStream.dispatchEvent(new FakeEvent("scroll", { target: sessionStream }));
  assert.equal(env.app.getState().scrollFollowMode, "following");
  assert.equal(scrollButton.hidden, true);

  sessionStream.scrollTop = 900;
  sessionStream.dispatchEvent(new FakeEvent("touchmove", { target: sessionStream }));
  assert.equal(env.app.getState().scrollFollowMode, "following");
  sessionStream.dispatchEvent(new FakeEvent("scroll", { target: sessionStream }));
  assert.equal(env.app.getState().scrollFollowMode, "released");
  assert.equal(scrollButton.hidden, true);
  assert.deepEqual(
    env.scheduler.pending().map((timer) => timer.delay),
    [150],
  );
  assert.equal(env.scheduler.runNext(), true);
  await flush();
  assert.equal(scrollButton.hidden, false);
});

test("审批按钮分级、长消息折叠、HTTP 复制降级与代码/Diff 换行截断", async (t) => {
  const longText = Array.from({ length: 12 }, (_, index) => `第 ${index + 1} 行超长消息`).join(
    "\n",
  );
  const snapshot = {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
    messages: [
      { id: "u-long", role: "user", text: longText },
      { id: "a-1", role: "assistant", text: "收到" },
    ],
    interactions: [
      {
        id: "int-1",
        kind: "approval",
        prompt: "请选择",
        options: [
          { id: "reject", label: "拒绝" },
          { id: "always", kind: "always", label: "始终允许" },
          { id: "allow_once", label: "允许一次" },
          { id: "deny", label: "取消" },
        ],
      },
    ],
  };
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot,
  });

  const card = find(
    env.root,
    (node) => node.getAttribute && node.getAttribute("data-interaction-id") === "int-1",
  );
  assert.ok(card);
  const approvalButtons = findAll(
    card,
    (node) => node.tagName === "BUTTON" && hasClass(node, "approval-option"),
  );
  assert.deepEqual(
    approvalButtons.map((node) => node.textContent),
    ["允许一次", "始终允许", "拒绝", "取消"],
  );
  assert.ok(hasClass(approvalButtons[0], "primary"));
  assert.ok(hasClass(approvalButtons[1], "secondary"));
  assert.ok(hasClass(approvalButtons[2], "danger"));
  assert.ok(hasClass(approvalButtons[3], "danger"));

  let bubble = find(env.root, (node) => hasClass(node, "user-bubble"));
  assert.ok(bubble);
  assert.ok(hasClass(bubble, "collapsed"));
  let toggle = find(
    env.root,
    (node) => node.getAttribute && node.getAttribute("data-action") === "toggle-user-message",
  );
  assert.ok(toggle);
  assert.equal(toggle.hidden, false);
  assert.equal(toggle.textContent, "展开全文");
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  toggle.click();
  assert.equal(hasClass(bubble, "collapsed"), false);
  assert.equal(toggle.textContent, "收起");
  assert.equal(toggle.getAttribute("aria-expanded"), "true");

  stream.emit("snapshot", snapshot);
  await flush();
  bubble = find(env.root, (node) => hasClass(node, "user-bubble"));
  toggle = find(
    env.root,
    (node) => node.getAttribute && node.getAttribute("data-action") === "toggle-user-message",
  );
  assert.equal(hasClass(bubble, "collapsed"), false);
  assert.equal(toggle.textContent, "收起");
  toggle.click();
  assert.equal(hasClass(bubble, "collapsed"), true);
  assert.equal(toggle.textContent, "展开全文");

  const document = new FakeDocument();
  document.defaultView = { navigator: {} };
  const baseCreate = document.createElement.bind(document);
  let tempTextarea = null;
  document.createElement = (tagName) => {
    const node = baseCreate(tagName);
    if (String(tagName).toLowerCase() === "textarea") {
      tempTextarea = node;
    }
    return node;
  };
  let copied = "";
  document.execCommand = (command) => {
    if (command !== "copy") {
      return false;
    }
    copied = tempTextarea ? tempTextarea.value : "";
    return true;
  };
  assert.equal(await copyTextFallback(document, "内网文本"), true);
  assert.equal(copied, "内网文本");
  assert.equal(tempTextarea.parentNode, null);
  assert.equal(tempTextarea.getAttribute("readonly"), "");

  copied = "";
  tempTextarea = null;
  const markdownView = renderMarkdown(document, ["```js", "const value = 1;", "```"].join("\n"));
  const copyButton = findButton(markdownView, "复制");
  assert.ok(copyButton);
  copyButton.click();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(copied, "const value = 1;");
  assert.equal(copyButton.textContent, "已复制");

  const codeBlock = find(markdownView, (node) => hasClass(node, "code-block"));
  const codeWrapToggle = find(
    markdownView,
    (node) => node.getAttribute && node.getAttribute("data-action") === "toggle-code-wrap",
  );
  assert.ok(codeBlock);
  assert.ok(codeWrapToggle);
  assert.equal(codeWrapToggle.textContent, "换行");
  codeWrapToggle.click();
  assert.ok(hasClass(codeBlock, "wrapped"));
  assert.equal(codeWrapToggle.textContent, "横滑");
  codeWrapToggle.click();
  assert.equal(hasClass(codeBlock, "wrapped"), false);
  assert.equal(codeWrapToggle.textContent, "换行");

  let injected = "";
  const injectedMarkdown = renderMarkdown(document, "```\ninjected\n```", {
    copyText: async (text) => {
      injected = text;
      return true;
    },
  });
  findButton(injectedMarkdown, "复制").click();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(injected, "injected");

  const longPatch = Array.from(
    { length: MAX_DIFF_RENDER_LINES + 50 },
    (_, index) => `+line ${index}`,
  ).join("\n");
  const diffView = renderDiff(document, {
    files: [{ path: "big.js", patch: longPatch }],
  });
  assert.equal(
    findAll(diffView, (node) => hasClass(node, "diff-line")).length,
    MAX_DIFF_RENDER_LINES,
  );
  const diffHint = find(diffView, (node) => hasClass(node, "diff-render-hint"));
  assert.ok(diffHint);
  assert.equal(diffHint.textContent, "内容较长，仅展示前段差异");
  const diffWrapToggle = find(
    diffView,
    (node) => node.getAttribute && node.getAttribute("data-action") === "toggle-diff-wrap",
  );
  assert.ok(diffWrapToggle);
  assert.equal(diffWrapToggle.textContent, "换行");
  diffWrapToggle.click();
  assert.ok(hasClass(diffView, "wrapped"));
  assert.equal(diffWrapToggle.textContent, "横滑");
  diffWrapToggle.click();
  assert.equal(hasClass(diffView, "wrapped"), false);
  assert.equal(diffWrapToggle.textContent, "换行");

  const hugeLineDiff = renderDiff(document, {
    files: [{ path: "huge.txt", patch: "x".repeat(200001) }],
  });
  assert.equal(findAll(hugeLineDiff, (node) => hasClass(node, "diff-line")).length, 0);
  assert.ok(find(hugeLineDiff, (node) => hasClass(node, "diff-render-hint")));
});

test("visualViewport 变量同步与 dispose 清理监听及定时器", async (t) => {
  const viewportListeners = { resize: new Set(), scroll: new Set() };
  const visualViewport = {
    height: 700,
    offsetTop: 0,
    addEventListener(type, handler) {
      if (viewportListeners[type]) {
        viewportListeners[type].add(handler);
      }
    },
    removeEventListener(type, handler) {
      if (viewportListeners[type]) {
        viewportListeners[type].delete(handler);
      }
    },
  };
  const { env } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "running",
      attention: "none",
      activeTurnId: "turn-1",
      capabilities: { send: true, interrupt: true, respond: true },
      progress: ["运行中"],
      interactions: [],
    },
    onMount: (value) => {
      value.window.visualViewport = visualViewport;
    },
  });
  assert.equal(env.root.style.getPropertyValue("--vvh"), "700px");
  assert.equal(env.root.style.getPropertyValue("--vv-top"), "0px");
  assert.equal(viewportListeners.resize.size, 1);
  assert.equal(viewportListeners.scroll.size, 1);

  visualViewport.height = 540;
  visualViewport.offsetTop = 12;
  for (const handler of [...viewportListeners.resize]) {
    handler();
  }
  assert.equal(env.root.style.getPropertyValue("--vvh"), "540px");
  assert.equal(env.root.style.getPropertyValue("--vv-top"), "12px");

  visualViewport.height = 530;
  visualViewport.offsetTop = 7;
  for (const handler of [...viewportListeners.scroll]) {
    handler();
  }
  assert.equal(env.root.style.getPropertyValue("--vvh"), "530px");
  assert.equal(env.root.style.getPropertyValue("--vv-top"), "7px");
  assert.ok(env.scheduler.pending().some((timer) => timer.delay === 1000));

  env.app.dispose();
  assert.equal(viewportListeners.resize.size, 0);
  assert.equal(viewportListeners.scroll.size, 0);
  assert.equal(env.scheduler.pending().length, 0);
});

function createBridgeTestClient({ native = null, fetchHandler, scheduler = new FakeScheduler() } = {}) {
  const win = new FakeNode();
  const fetchImpl = createFetch(fetchHandler);
  const client = createBridge({
    window: win,
    native,
    fetchImpl,
    EventSource: FakeEventSource,
    scheduler,
    location: { pathname: "/", search: "", hash: "" },
    history: { replaceState() {} },
  });
  return { client, fetchImpl, scheduler, win };
}

test("openEventStream().reconnect 重建单条 EventSource 流并在停止后拒绝", (t) => {
  FakeEventSource.reset();
  const scheduler = new FakeScheduler();
  const { client } = createBridgeTestClient({
    fetchHandler: async () => jsonResponse(500, {}),
    scheduler,
  });
  const stream = client.openEventStream("/mobile/v1/inbox/events", {});
  t.after(() => stream.close());
  const first = FakeEventSource.latest();
  assert.ok(first);
  first.emit("open");
  assert.equal(stream.reconnect(), true);
  assert.equal(first.closed, true);
  const second = FakeEventSource.latest();
  assert.notEqual(second, first);
  assert.equal(FakeEventSource.active().length, 1);
  second.emit("open");
  assert.equal(stream.reconnect(), true);
  assert.equal(second.closed, true);
  const third = FakeEventSource.latest();
  assert.notEqual(third, second);
  assert.equal(FakeEventSource.active().length, 1);
  assert.equal(scheduler.pending().length, 0);

  third.emit("session.revoked", { reason: "revoked" });
  assert.equal(stream.isStopped(), true);
  assert.equal(FakeEventSource.active().length, 0);
  const countAfterStop = FakeEventSource.instances.length;
  assert.equal(stream.reconnect(), false);
  assert.equal(FakeEventSource.instances.length, countAfterStop);
});

test("原生 Fetch SSE reconnect 取消旧读取器后只建立一条新流", async (t) => {
  const firstStream = new FakeStream();
  const secondStream = new FakeStream();
  const thirdStream = new FakeStream();
  const streams = [firstStream, secondStream, thirdStream];
  let callCount = 0;
  const native = {
    getBaseUrl: () => "https://mobile.example.com",
    getToken: () => "tok-native",
  };
  const scheduler = new FakeScheduler();
  const { client, fetchImpl } = createBridgeTestClient({
    native,
    scheduler,
    fetchHandler: async (request) => {
      if (request.url === "https://mobile.example.com/mobile/v1/inbox/events") {
        const stream = streams[callCount];
        callCount += 1;
        return streamResponse(stream);
      }
      return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
    },
  });
  const stream = client.openEventStream("/mobile/v1/inbox/events", {});
  t.after(() => stream.close());
  await flush();
  assert.equal(fetchImpl.calls.length, 1);
  assert.equal(callCount, 1);
  assert.equal(stream.reconnect(), true);
  await flush();
  assert.equal(firstStream.cancelled, true);
  assert.equal(fetchImpl.calls.length, 2);
  assert.equal(callCount, 2);
  assert.equal(scheduler.pending().length, 0);
  assert.equal(stream.reconnect(), true);
  await flush();
  assert.equal(secondStream.cancelled, true);
  assert.equal(scheduler.pending().length, 0);
});

test("原生 notifyNetworkState 上报请求与 SSE 的在线/离线状态", async (t) => {
  const notifications = [];
  let mode = "ok";
  const native = {
    getBaseUrl: () => "https://mobile.example.com/",
    getToken: () => "tok-native",
    notifyNetworkState: (networkState, baseUrl) => {
      notifications.push([networkState, baseUrl]);
    },
  };
  const scheduler = new FakeScheduler();
  const { client } = createBridgeTestClient({
    native,
    scheduler,
    fetchHandler: async () => {
      if (mode === "throw") {
        throw new TypeError("network down");
      }
      if (mode === "abort") {
        const error = new Error("aborted");
        error.name = "AbortError";
        throw error;
      }
      return jsonResponse(200, { ok: true });
    },
  });
  await client.request("/mobile/v1/session");
  assert.deepEqual(notifications, [["online", "https://mobile.example.com"]]);
  mode = "throw";
  await assert.rejects(() => client.request("/mobile/v1/session"), (error) => error.status === 0);
  assert.deepEqual(notifications, [
    ["online", "https://mobile.example.com"],
    ["offline", "https://mobile.example.com"],
  ]);
  mode = "abort";
  await assert.rejects(() => client.request("/mobile/v1/session"), (error) => error.name === "AbortError");
  assert.deepEqual(notifications, [
    ["online", "https://mobile.example.com"],
    ["offline", "https://mobile.example.com"],
  ]);

  const sseStream = new FakeStream();
  mode = "stream";
  const sseClient = createBridgeTestClient({
    native,
    scheduler,
    fetchHandler: async () => streamResponse(sseStream),
  }).client;
  const stream = sseClient.openEventStream("/mobile/v1/inbox/events", {});
  t.after(() => stream.close());
  await flush();
  assert.deepEqual(notifications.at(-1), ["online", "https://mobile.example.com"]);
  stream.close();

  const failedClient = createBridgeTestClient({
    native,
    scheduler,
    fetchHandler: async () => {
      throw new TypeError("network down");
    },
  }).client;
  const failedStream = failedClient.openEventStream("/mobile/v1/inbox/events", {});
  t.after(() => failedStream.close());
  await flush();
  assert.deepEqual(notifications.at(-1), ["offline", "https://mobile.example.com"]);
});

function pairedNativeFetch(stream) {
  return async (request) => {
    if (request.url === "https://mobile.example.com/mobile/v1/session") {
      return jsonResponse(200, {
        device: { id: "dev-native", name: "Mate", client_type: "native" },
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "https://mobile.example.com/mobile/v1/inbox/events") {
      return streamResponse(stream);
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
}

test("__WeClawMobileBack 优先关弹窗再关侧栏，dispose 只清理本实例钩子", async (t) => {
  const stream = new FakeStream();
  const statusBarStyles = [];
  const native = {
    getBaseUrl: () => "https://mobile.example.com",
    getToken: () => "tok-native",
    setToken: () => {},
    clearToken: () => {},
    getPlatform: () => "harmony",
    setStatusBarStyle: (style) => {
      statusBarStyles.push(style);
    },
  };
  const env = mountApp({ fetchHandler: pairedNativeFetch(stream), native });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  assert.deepEqual(statusBarStyles, ["light"]);
  assert.equal(typeof env.window.__WeClawMobileBack, "function");

  findAction(env.root, "open-menu").click();
  const menuDialog = env.document.getElementById("menu-dialog");
  assert.equal(menuDialog.open, true);
  assert.equal(env.window.__WeClawMobileBack(), true);
  assert.equal(menuDialog.open, false);
  assert.equal(env.app.getState().sidebarOpen, false);

  findAction(env.root, "open-sidebar").click();
  assert.equal(env.app.getState().sidebarOpen, true);
  assert.equal(env.window.__WeClawMobileBack(), true);
  assert.equal(env.app.getState().sidebarOpen, false);
  assert.equal(env.window.__WeClawMobileBack(), false);

  findAction(env.root, "open-menu").click();
  findAction(env.root, "toggle-theme").click();
  assert.deepEqual(statusBarStyles, ["light", "dark"]);

  const installedBack = env.window.__WeClawMobileBack;
  env.app.dispose();
  assert.equal(env.window.__WeClawMobileBack, undefined);
  env.window.__WeClawMobileBack = installedBack;
  env.app.dispose();
  assert.equal(env.window.__WeClawMobileBack, installedBack);
});

test("__WeClawMobileBack 在协作详情先退回列表，再次返回才关闭抽屉", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-a" && request.method === "GET") {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-1",
            summaryTitle: "任务一",
            status: "completed",
            worker: "deepseek",
          },
        ],
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=conv-a&selectedRunKey=run-1" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        selected: {
          key: "run-1",
          summaryTitle: "任务一",
          status: "completed",
          stages: [{ headline: "完成步骤" }],
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [
      { kind: "antigravity", id: "conv-a", title: "AG 会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-a",
    title: "AG 任务",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  findAction(env.root, "ag-runs").click();
  await flush();
  const agDialog = env.document.getElementById("ag-dialog");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-1",
  ).click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "detail");
  assert.match(agDialog.textContent, /完成步骤/);

  assert.equal(env.window.__WeClawMobileBack(), true);
  assert.equal(env.app.getState().agDrawer.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  assert.equal(env.window.__WeClawMobileBack(), true);
  assert.equal(env.app.getState().agDrawer.open, false);
  assert.equal(env.window.__WeClawMobileBack(), false);
});

function pairedWebFetch() {
  let sessionCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      sessionCalls += 1;
      return jsonResponse(200, {
        device: { id: "dev-web", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  return { fetchHandler, sessionCalls: () => sessionCalls };
}

test("visibilitychange 与 pageshow 前台校验 Session 并重连 SSE，冷启动不重复拉取", async (t) => {
  const { fetchHandler, sessionCalls } = pairedWebFetch();
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  assert.equal(sessionCalls(), 1);
  const firstStream = env.EventSource.latest();
  assert.ok(firstStream);

  fire(env.window, "pageshow", { persisted: false });
  await flush();
  assert.equal(sessionCalls(), 1);
  assert.equal(firstStream.closed, false);

  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(sessionCalls(), 2);
  assert.equal(firstStream.closed, true);
  const secondStream = env.EventSource.latest();
  assert.notEqual(secondStream, firstStream);
  assert.equal(env.EventSource.active().length, 1);

  fire(env.window, "pageshow", { persisted: true });
  await flush();
  assert.equal(sessionCalls(), 3);
  assert.equal(secondStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);

  fire(env.window, "pageshow", { persisted: false });
  await flush();
  assert.equal(sessionCalls(), 3);

  env.app.dispose();
  assert.equal(env.window.listeners.get("pageshow")?.length || 0, 0);
  assert.equal(env.document.listeners.get("visibilitychange")?.length || 0, 0);
});

test("前台恢复返回 401 时回到未配对且不重发用户消息", async (t) => {
  let sessionCalls = 0;
  let unauthorized = false;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      sessionCalls += 1;
      if (unauthorized) {
        return jsonResponse(401, { error: { code: "session_expired", message: "设备会话已过期" } });
      }
      return jsonResponse(200, {
        device: { id: "dev-web", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  assert.equal(env.app.getState().paired, true);
  unauthorized = true;
  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(sessionCalls, 2);
  assert.equal(env.app.getState().paired, false);
  assert.equal(env.app.getState().screen, "unpaired");
  assert.match(env.root.textContent, /设备会话已过期，请重新配对/);
  assert.equal(env.EventSource.active().length, 0);
  assert.equal(env.fetch.calls.filter((call) => call.method === "POST").length, 0);
});

test("用户消息清洗：提取 USER_REQUEST、纯图片占位与纯系统注入", () => {
  const wrapped = [
    "<SYSTEM_MESSAGE>internal note</SYSTEM_MESSAGE>",
    "<USER_REQUEST>",
    "[WeClaw/飞书] 第一行",
    "第二行",
    "</USER_REQUEST>",
    "<ADDITIONAL_METADATA>The user has uploaded 2 image(s).</ADDITIONAL_METADATA>",
  ].join("\n");
  const cleaned = cleanUserMessageText(wrapped);
  assert.match(cleaned, /^\[WeClaw\/飞书\] 第一行\n第二行/);
  assert.match(cleaned, /\[附 2 张图片\]$/);
  assert.doesNotMatch(cleaned, /USER_REQUEST|ADDITIONAL_METADATA|SYSTEM_MESSAGE|internal note/);

  assert.equal(
    cleanUserMessageText(
      "<USER_REQUEST>\n  \n</USER_REQUEST>\n<ADDITIONAL_METADATA>The user has uploaded 3 image(s).</ADDITIONAL_METADATA>",
    ),
    "[已发送 3 张图片]",
  );
  assert.equal(
    cleanUserMessageText(
      "<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>settings</USER_SETTINGS_CHANGE>\n<CONTEXT_SUMMARY>summary</CONTEXT_SUMMARY>\n<SYSTEM_MESSAGE>system</SYSTEM_MESSAGE>",
    ),
    "",
  );
  assert.equal(cleanUserMessageText("[WeClaw/飞书] 普通消息"), "[WeClaw/飞书] 普通消息");
});

test("聊天流：历史与实时用户气泡通过 cleanUserMessageText 清洗展示", async (t) => {
  const fetchHandler = chatSessionFetch(async (request) =>
    jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
  );
  const { env, stream } = await openChatSession(t, {
    fetchHandler,
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
      messages: [
        {
          id: "u1",
          role: "user",
          text:
            "<USER_REQUEST>\n历史问题\n</USER_REQUEST>\n" +
            "<ADDITIONAL_METADATA>The user has uploaded 1 image(s).</ADDITIONAL_METADATA>",
        },
        { id: "a1", role: "assistant", text: "历史回答" },
      ],
    },
  });
  let bubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.equal(bubbles.length, 1);
  assert.equal(bubbles[0].textContent, "历史问题\n\n[附 1 张图片]");
  assert.doesNotMatch(bubbles[0].textContent, /USER_REQUEST|ADDITIONAL_METADATA/);

  stream.emit("turn.started", {
    turnId: "turn-2",
    text: "<USER_REQUEST>实时问题</USER_REQUEST><SYSTEM_MESSAGE>hidden</SYSTEM_MESSAGE>",
  });
  await flush();
  bubbles = findAll(env.root, (node) => hasClass(node, "user-bubble"));
  assert.deepEqual(
    bubbles.map((node) => node.textContent),
    ["历史问题\n\n[附 1 张图片]", "实时问题"],
  );
});

test("Markdown 渲染：GFM 表格、分隔线与下划线标识符不误解析斜体", () => {
  const document = new FakeDocument();
  const view = renderMarkdown(
    document,
    [
      "| 项目 | 说明 |",
      "| --- | :---: |",
      "| entry_default_signed | `app_icon` |",
      "| **重点** | _斜体_ 与 *星号* |",
      "",
      "---",
      "",
      "foo_bar_baz 保持完整",
      "",
      "***",
    ].join("\n"),
  );
  const wraps = findAll(view, (node) => hasClass(node, "md-table-wrap"));
  assert.equal(wraps.length, 1);
  const table = find(wraps[0], (node) => node.tagName === "TABLE");
  assert.ok(table);
  assert.equal(findAll(table, (node) => node.tagName === "TH").length, 2);
  assert.equal(findAll(table, (node) => node.tagName === "TD").length, 4);
  assert.match(table.textContent, /entry_default_signed/);
  assert.match(table.textContent, /app_icon/);
  const hrs = findAll(view, (node) => node.tagName === "HR" && hasClass(node, "md-hr"));
  assert.equal(hrs.length, 2);
  assert.match(view.textContent, /foo_bar_baz 保持完整/);
  const emphasis = findAll(view, (node) => node.tagName === "EM").map((node) => node.textContent);
  assert.ok(emphasis.includes("斜体"));
  assert.ok(emphasis.includes("星号"));
  assert.ok(!emphasis.some((text) => /default|bar|icon/.test(text)));
});

test("运行时错误白话映射与前端连续重试进度合并", async (t) => {
  assert.equal(
    humanizeRuntimeError("API error (attempt 2): EOF", { retrying: true }),
    "桌面端连接波动，正在自动重试（第 2 次）…",
  );
  assert.equal(
    humanizeRuntimeError("timeout", { retrying: true }),
    "桌面端连接波动，正在自动重试…",
  );
  assert.equal(
    humanizeRuntimeError("API error (attempt 3): 503 Service Unavailable"),
    "桌面端连接中断或超时，请稍后重试或到桌面端查看",
  );
  assert.equal(
    humanizeRuntimeError("HTTP 429 rate limit exceeded"),
    "桌面端模型请求限流或配额不足，请稍后再试",
  );
  assert.equal(
    humanizeRuntimeError("401 Unauthorized"),
    "桌面端登录状态或权限异常，请到桌面端确认",
  );
  assert.equal(
    humanizeRuntimeError('{"error":"boom"}'),
    "桌面端执行遇到异常，请稍后重试或到桌面端查看",
  );
  assert.equal(
    humanizeRuntimeError("network_error"),
    "无法连接到办公电脑，请检查 Wi-Fi 或 MeshArc / Tailscale",
  );
  assert.equal(
    humanizeRuntimeError("sidecar_unavailable"),
    "桌面端 Antigravity 暂未连接，请确认桌面端已打开",
  );
  assert.equal(
    humanizeRuntimeError("daemon_unavailable"),
    "桌面端 Codex 暂未连接，请确认桌面端已运行",
  );
  assert.equal(
    humanizeRuntimeError("runtime_draining"),
    "本机服务正在重启，请几秒后重试",
  );
  assert.equal(humanizeRuntimeError("ai_runs_unavailable"), "协作监控服务暂不可用");

  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
  });
  stream.emit("turn.started", { turnId: "turn-1", text: "问题" });
  await flush();
  for (const text of [
    "API error (attempt 1): EOF",
    "API error (attempt 2): timeout",
    "API error (attempt 3): 503 unavailable",
  ]) {
    stream.emit("turn.progress", { text, error: true });
    await flush();
  }
  assert.equal(env.app.getState().sessionLiveTurn.progress.length, 1);
  assert.equal(
    env.app.getState().sessionLiveTurn.progress[0],
    "桌面端连接波动，正在自动重试（第 3 次）…",
  );
  assert.equal(env.app.getState().sessionLiveTurn.progressErrors[0], true);
  const liveProgressList = findByClass(
    findByClass(env.root, "live-turn"),
    "progress-list",
  );
  assert.equal(
    findAll(liveProgressList, (node) => node.tagName === "LI").length,
    1,
  );
  assert.doesNotMatch(liveProgressList.textContent, /API error/);

  stream.emit("turn.terminal", {
    turnId: "turn-1",
    state: "idle",
    error: "API error (attempt 4): timeout",
  });
  await flush();
  assert.equal(
    env.app.getState().sessionError,
    "桌面端连接中断或超时，请稍后重试或到桌面端查看",
  );
  assert.match(env.root.textContent, /桌面端连接中断或超时，请稍后重试或到桌面端查看/);
  assert.doesNotMatch(env.root.textContent, /API error/);

  stream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "running",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
    activeTurnId: "turn-2",
    progress: ["API error (attempt 1): EOF", "API error (attempt 2): timeout"],
  });
  await flush();
  const live = env.app.getState().sessionLiveTurn;
  assert.ok(live);
  assert.equal(live.progress.length, 1);
  assert.equal(live.progress[0], "桌面端连接波动，正在自动重试（第 2 次）…");
});

test("cleanUserMessageText：大量未闭合标签线性扫描且保留正文", () => {
  const raw = `${"<USER_REQUEST>".repeat(5000)}${"<ADDITIONAL_METADATA>".repeat(
    5000,
  )}正文保留`;
  const startedAt = Date.now();
  const cleaned = cleanUserMessageText(raw);
  const elapsed = Date.now() - startedAt;
  assert.match(cleaned, /正文保留/);
  assert.ok(elapsed < 500, `cleanUserMessageText took ${elapsed}ms`);
});

test("Markdown 表格列对齐解析为安全 class", () => {
  const view = renderMarkdown(
    new FakeDocument(),
    [
      "| 左 | 中 | 右 | 默认 |",
      "| :--- | :---: | ---: | --- |",
      "| a | b | c | d |",
    ].join("\n"),
  );
  const headers = findAll(view, (node) => node.tagName === "TH");
  assert.deepEqual(
    headers.map((node) => node.getAttribute("class")),
    ["md-align-left", "md-align-center", "md-align-right", "md-align-left"],
  );
  const cells = findAll(view, (node) => node.tagName === "TD");
  assert.deepEqual(
    cells.map((node) => node.getAttribute("class")),
    ["md-align-left", "md-align-center", "md-align-right", "md-align-left"],
  );
});

test("会话快照：新建与更新活轮次均保留 progressErrors 标记", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
    },
  });
  const runningSnapshot = {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread",
    state: "running",
    attention: "none",
    activeTurnId: "turn-1",
    capabilities: { send: true, interrupt: true, respond: true },
    progress: ["步骤一", "步骤二"],
    progressErrors: [true, false],
  };
  stream.emit("snapshot", runningSnapshot);
  await flush();
  let live = env.app.getState().sessionLiveTurn;
  assert.ok(live);
  assert.deepEqual(live.progressErrors, [true, false]);
  let items = findAll(
    findByClass(findByClass(env.root, "live-turn"), "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.ok(hasClass(items[0], "progress-error"));
  assert.ok(hasClass(items[1], "progress-step-active"));

  stream.emit("snapshot", { ...runningSnapshot, progressErrors: [false, true] });
  await flush();
  live = env.app.getState().sessionLiveTurn;
  assert.ok(live);
  assert.deepEqual(live.progressErrors, [false, true]);
  items = findAll(
    findByClass(findByClass(env.root, "live-turn"), "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.ok(hasClass(items[0], "progress-step-done"));
  assert.ok(hasClass(items[1], "progress-error"));
});

test("会话进度：单步隐藏卡片、多步默认折叠、错误高亮与手动展开保持", async (t) => {
  const { env, stream } = await openChatSession(t, {
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
    snapshot: {
      kind: "codex",
      id: "thread-1",
      title: "Chat Thread",
      state: "idle",
      attention: "none",
      capabilities: { send: true, interrupt: true, respond: true },
    },
  });
  stream.emit("turn.started", { turnId: "turn-1", text: "问题" });
  await flush();
  stream.emit("turn.progress", { text: "步骤一", progress: ["步骤一"] });
  await flush();
  const liveTurn = findByClass(env.root, "live-turn");
  const details = findByClass(liveTurn, "progress-details");
  let thinkingRow = findByClass(liveTurn, "thinking-row");
  assert.equal(details.hidden, true);
  assert.equal(details.open, false);
  assert.match(details.textContent, /步骤一/);
  assert.match(details.textContent, /1 步/);
  assert.equal(thinkingRow.hidden, false);
  assert.match(thinkingRow.textContent, /步骤一/);
  assert.equal(findByClass(thinkingRow, "thinking-timer").textContent, "0:00");
  assert.equal(hasClass(findByClass(liveTurn, "progress-summary"), "has-error"), false);
  assert.equal(findByClass(env.root, "activity-earbar"), null);

  stream.emit("turn.progress", { text: "步骤二", progress: ["步骤一", "步骤二"] });
  await flush();
  assert.equal(details.hidden, false);
  assert.equal(details.open, false);
  assert.match(details.textContent, /步骤二/);
  assert.match(details.textContent, /2 步/);
  assert.equal(findByClass(details, "progress-timer").textContent, "0:00");
  assert.equal(thinkingRow.hidden, true);
  let items = findAll(
    findByClass(liveTurn, "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.equal(items.length, 2);
  assert.ok(hasClass(items[0], "progress-step-done"));
  assert.ok(hasClass(items[1], "progress-step-active"));

  details.open = true;
  details.dispatchEvent(new FakeEvent("toggle", { target: details }));
  await flush();
  assert.equal(env.app.getState().sessionLiveTurn.userToggledProgress, true);
  stream.emit("turn.progress", {
    text: "步骤三",
    progress: ["步骤一", "步骤二", "步骤三"],
  });
  await flush();
  assert.equal(details.open, true);
  assert.match(details.textContent, /步骤三/);
  assert.match(details.textContent, /3 步/);
  items = findAll(
    findByClass(liveTurn, "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.ok(hasClass(items[1], "progress-step-done"));
  assert.ok(hasClass(items[2], "progress-step-active"));

  stream.emit("turn.terminal", { turnId: "turn-1", state: "idle", reply: "完成" });
  await flush();
  stream.emit("turn.started", { turnId: "turn-2", text: "再问" });
  await flush();
  stream.emit("turn.progress", {
    text: "API error (attempt 1): EOF",
    error: true,
    progress: ["API error (attempt 1): EOF"],
    progressErrors: [true],
  });
  await flush();
  const errorDetails = findByClass(
    findByClass(env.root, "live-turn"),
    "progress-details",
  );
  const errorLiveTurn = findByClass(env.root, "live-turn");
  assert.equal(errorDetails.hidden, false);
  assert.equal(errorDetails.open, false);
  assert.match(errorDetails.textContent, /桌面端连接波动，正在自动重试（第 1 次）…/);
  assert.match(errorDetails.textContent, /1 步/);
  assert.equal(findByClass(errorDetails, "progress-timer").textContent, "0:00");
  assert.equal(hasClass(findByClass(errorLiveTurn, "progress-summary"), "has-error"), true);
  assert.equal(hasClass(errorDetails, "has-error"), true);
  assert.equal(findByClass(errorLiveTurn, "thinking-row").hidden, true);
  items = findAll(
    findByClass(findByClass(env.root, "live-turn"), "progress-list"),
    (node) => node.tagName === "LI",
  );
  assert.equal(items.length, 1);
  assert.ok(hasClass(items[0], "progress-error"));
  assert.equal(findByClass(env.root, "activity-earbar"), null);
});

test("消息流实时计时：每秒刷新、终态与离开会话清理", async (t) => {
  const env = mountApp({
    fetchHandler: chatSessionFetch(async (request) =>
      jsonResponse(500, { error: { code: "unexpected", message: request.url } }),
    ),
  });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: {},
    items: [
      { kind: "codex", id: "thread-1", title: "Chat Thread 1", state: "idle", attention: "none" },
      { kind: "codex", id: "thread-2", title: "Chat Thread 2", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-1",
  ).click();
  await flush();
  const stream = env.EventSource.latest();
  stream.emit("snapshot", {
    kind: "codex",
    id: "thread-1",
    title: "Chat Thread 1",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  const realNow = Date.now;
  let now = realNow();
  Date.now = () => now;
  t.after(() => {
    Date.now = realNow;
  });
  const runTimer = (delay) => {
    const timer = env.scheduler.pending().find((item) => item.delay === delay);
    assert.ok(timer, `missing ${delay}ms timer`);
    env.scheduler.timers.delete(timer.id);
    timer.callback();
  };

  stream.emit("turn.started", { turnId: "turn-timer-1", text: "计时" });
  await flush();
  const liveTurn = findByClass(env.root, "live-turn");
  assert.equal(findByClass(liveTurn, "thinking-timer").textContent, "0:00");
  assert.ok(env.scheduler.pending().some((timer) => timer.delay === 1000));

  now += 13000;
  runTimer(1000);
  assert.equal(findByClass(liveTurn, "thinking-timer").textContent, "0:13");

  stream.emit("turn.progress", {
    text: "步骤二",
    progress: ["步骤一", "步骤二"],
  });
  await flush();
  const details = findByClass(liveTurn, "progress-details");
  assert.equal(details.hidden, false);
  assert.equal(findByClass(liveTurn, "thinking-row").hidden, true);
  assert.equal(findByClass(details, "progress-timer").textContent, "0:13");

  now += 11000;
  runTimer(1000);
  assert.equal(findByClass(details, "progress-timer").textContent, "0:24");

  stream.emit("turn.terminal", {
    turnId: "turn-timer-1",
    state: "idle",
    reply: "计时完成",
  });
  await flush();
  assert.equal(liveTurn.hidden, true);
  assert.equal(
    env.scheduler.pending().some((timer) => timer.delay === 1000),
    false,
  );
  const settledDetails = findByClass(
    findByClass(env.root, "assistant-turn"),
    "progress-details",
  );
  assert.match(settledDetails.textContent, /已完成 · 2 个步骤/);

  stream.emit("turn.started", { turnId: "turn-timer-2", text: "再次计时" });
  await flush();
  assert.ok(env.scheduler.pending().some((timer) => timer.delay === 1000));
  findAction(env.root, "open-sidebar").click();
  find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "thread-2",
  ).click();
  await flush();
  assert.equal(env.app.getState().sessionKey, "codex/thread-2");
  assert.equal(
    env.scheduler.pending().some((timer) => timer.delay === 1000),
    false,
  );
});

test("三来源切换、localStorage 记忆与首次优先 AG CLI", async (t) => {
  const storage = new FakeStorage();
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler, storage });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  assert.equal(env.app.getState().inboxFilter, "agy");
  const inboxStream = env.EventSource.latest();
  assert.equal(inboxStream.url, "/mobile/v1/inbox/events");
  inboxStream.emit("snapshot", {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
      codex: { status: "ok", available: true },
    },
    items: [
      { kind: "agy", id: "agy-1", title: "AG CLI 任务", state: "idle", attention: "none" },
      { kind: "antigravity", id: "ag-1", title: "AG 桌面任务", state: "idle", attention: "none" },
      { kind: "codex", id: "cx-1", title: "Codex 任务", state: "idle", attention: "none" },
    ],
  });
  await flush();
  const filterKeys = findAll(
    env.root,
    (node) => node.tagName === "BUTTON" && node.hasAttribute("data-kind-filter"),
  ).map((node) => node.getAttribute("data-kind-filter"));
  assert.deepEqual(filterKeys, ["agy", "antigravity", "codex"]);
  assert.match(findFilterButton(env.root, "agy").textContent, /AG CLI/);
  const visibleIds = () =>
    findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item")).map(
      (node) => node.getAttribute("data-id"),
    );
  assert.deepEqual(visibleIds(), ["agy-1"]);
  assert.equal(findAction(env.root, "new-agy-session").hidden, false);

  findFilterButton(env.root, "antigravity").click();
  await flush();
  assert.equal(env.app.getState().inboxFilter, "antigravity");
  assert.equal(storage.getItem("weclaw-mobile-inbox-source"), "antigravity");
  assert.deepEqual(visibleIds(), ["ag-1"]);
  assert.equal(findAction(env.root, "new-agy-session").hidden, true);

  findFilterButton(env.root, "codex").click();
  await flush();
  assert.equal(storage.getItem("weclaw-mobile-inbox-source"), "codex");
  assert.deepEqual(visibleIds(), ["cx-1"]);
  findFilterButton(env.root, "agy").click();
  await flush();
  assert.strictEqual(visibleIds().length, 1);
  assert.equal(visibleIds()[0], "agy-1");
  assert.equal(findAction(env.root, "new-agy-session").hidden, false);
  findFilterButton(env.root, "codex").click();
  await flush();
  env.app.dispose();

  const restored = mountApp({ fetchHandler, storage });
  t.after(() => restored.app.dispose());
  await restored.ready;
  await flush();
  restored.EventSource.latest().emit("snapshot", {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
      codex: { status: "ok", available: true },
    },
    items: [
      { kind: "agy", id: "agy-1", title: "AG CLI 任务", state: "idle", attention: "none" },
      { kind: "antigravity", id: "ag-1", title: "AG 桌面任务", state: "idle", attention: "none" },
      { kind: "codex", id: "cx-1", title: "Codex 任务", state: "idle", attention: "none" },
    ],
  });
  await flush();
  assert.equal(restored.app.getState().inboxFilter, "codex");
  assert.equal(
    findAll(restored.root, (node) => node.tagName === "BUTTON" && hasClass(node, "inbox-item"))[0].getAttribute("data-id"),
    "cx-1",
  );

  const fallback = mountApp({ fetchHandler, storage: new FakeStorage() });
  t.after(() => fallback.app.dispose());
  await fallback.ready;
  await flush();
  fallback.EventSource.latest().emit("snapshot", {
    sources: { agy: { status: "unavailable", available: false, error_code: "agy_unavailable" } },
    items: [
      { kind: "antigravity", id: "ag-only", title: "桌面会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
  assert.equal(fallback.app.getState().inboxFilter, "antigravity");
  assert.match(fallback.root.textContent, /AG CLI 来源不可用/);
});

test("AG CLI 新建会话 Sheet：候选目录、手动创建、关闭清理与在途取消", async (t) => {
  const firstWorkspaces = deferred();
  let workspaceCalls = 0;
  let createCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/agy/workspaces" && request.method === "GET") {
      workspaceCalls += 1;
      if (workspaceCalls === 1) {
        return firstWorkspaces.promise;
      }
      if (workspaceCalls === 2) {
        return jsonResponse(503, {
          error: { code: "agy_unavailable", message: "AG CLI unavailable" },
        });
      }
      return jsonResponse(200, {
        workspaces: [
          { path: "/p/alpha", name: "Alpha", source: "session" },
          { path: "/p/beta", name: "Beta", source: "workspace" },
        ],
      });
    }
    if (request.url === "/mobile/v1/agy/sessions" && request.method === "POST") {
      createCalls += 1;
      const body = JSON.parse(request.body);
      return jsonResponse(200, {
        kind: "agy",
        id: createCalls === 1 ? "agy-new-1" : "agy-new-2",
        workspace: body.workspace,
        state: "idle",
        capabilities: { send: true, interrupt: true, respond: true },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", {
    sources: { agy: { status: "ok", available: true } },
    items: [],
  });
  await flush();

  findAction(env.root, "new-agy-session").click();
  const dialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "agy-session-dialog",
  );
  assert.ok(dialog);
  assert.equal(dialog.open, true);
  assert.equal(env.app.getState().agyNewSession.loading, true);
  const firstWorkspaceCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/agy/workspaces",
  );
  assert.ok(firstWorkspaceCall);
  fire(dialog, "cancel");
  assert.equal(dialog.open, false);
  assert.equal(firstWorkspaceCall.signal.aborted, true);
  firstWorkspaces.resolve(
    jsonResponse(200, { workspaces: [{ path: "/p/late", name: "迟到" }] }),
  );
  await flush();
  assert.equal(env.app.getState().agyNewSession.open, false);
  assert.deepEqual(env.app.getState().agyNewSession.workspaces, []);

  findAction(env.root, "new-agy-session").click();
  await flush();
  assert.equal(dialog.open, true);
  assert.match(env.app.getState().agyNewSession.error, /AG CLI 暂不可用/);
  assert.match(findByClass(dialog, "agy-session-content").textContent, /AG CLI 暂不可用/);
  const pathInput = find(
    dialog,
    (node) => node.tagName === "INPUT" && node.getAttribute("aria-label") === "手动输入项目路径",
  );
  pathInput.value = "残留路径";
  fire(pathInput, "input");
  findButton(dialog, "关闭").click();
  assert.equal(dialog.open, false);
  assert.equal(env.app.getState().agyNewSession.path, "");
  assert.equal(env.app.getState().agyNewSession.error, "");

  findAction(env.root, "new-agy-session").click();
  await flush();
  assert.equal(dialog.open, true);
  assert.equal(pathInput.value, "");
  assert.equal(env.app.getState().agyNewSession.error, "");
  assert.equal(env.app.getState().agyNewSession.workspaces.length, 2);
  const alphaButton = find(
    dialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-workspace-path") === "/p/alpha",
  );
  assert.ok(alphaButton);
  assert.match(alphaButton.textContent, /Alpha/);
  assert.match(alphaButton.textContent, /\/p\/alpha/);
  alphaButton.click();
  await flush();
  assert.equal(dialog.open, false);
  assert.equal(env.app.getState().screen, "session");
  assert.equal(env.app.getState().sessionKey, "agy/agy-new-1");
  assert.equal(
    env.EventSource.latest().url,
    "/mobile/v1/sessions/agy/agy-new-1/events",
  );
  const firstCreate = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/agy/sessions" && call.method === "POST",
  );
  assert.deepEqual(JSON.parse(firstCreate.body), { workspace: "/p/alpha" });

  const sessionToggle = find(
    findByClass(env.root, "session-top"),
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  sessionToggle.click();
  findAction(env.root, "new-agy-session").click();
  await flush();
  assert.equal(dialog.open, true);
  pathInput.value = "/p/manual";
  fire(pathInput, "input");
  findButton(dialog, "新建并进入").click();
  await flush();
  assert.equal(env.app.getState().sessionKey, "agy/agy-new-2");
  const createCallsList = env.fetch.calls.filter(
    (call) => call.url === "/mobile/v1/agy/sessions" && call.method === "POST",
  );
  assert.equal(createCallsList.length, 2);
  assert.deepEqual(JSON.parse(createCallsList[1].body), { workspace: "/p/manual" });
});

test("AG CLI 会话：发送、并发审批提交与运行中一键停止", async (t) => {
  const interruptDeferred = deferred();
  const approvalA = deferred();
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/sessions/agy/agy-1/messages" && request.method === "POST") {
      return jsonResponse(202, {
        accepted: true,
        action: "send",
        turnId: "agy-turn-1",
      });
    }
    if (
      request.url === "/mobile/v1/sessions/agy/agy-1/interactions/int-a" &&
      request.method === "POST"
    ) {
      return approvalA.promise;
    }
    if (
      request.url === "/mobile/v1/sessions/agy/agy-1/interactions/int-b" &&
      request.method === "POST"
    ) {
      return jsonResponse(200, { ok: true });
    }
    if (request.url === "/mobile/v1/sessions/agy/agy-1/interrupt" && request.method === "POST") {
      return interruptDeferred.promise;
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: { agy: { status: "ok", available: true } },
    items: [],
  });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: { agy: { status: "ok", available: true } },
    items: [{ kind: "agy", id: "agy-1", title: "AG CLI 任务", state: "idle", attention: "none" }],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "agy" &&
      node.getAttribute("data-id") === "agy-1",
  ).click();
  await flush();
  const sessionStream = env.EventSource.latest();
  assert.equal(sessionStream.url, "/mobile/v1/sessions/agy/agy-1/events");
  sessionStream.emit("snapshot", {
    kind: "agy",
    id: "agy-1",
    title: "AG CLI 任务",
    workspace: "/Users/a/demo",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  assert.equal(findByClass(env.root, "session-meta").textContent, "AG CLI · demo");

  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  textarea.value = "开始任务";
  fire(textarea, "input");
  const sendButton = findByClass(env.root, "composer-send");
  assert.equal(sendButton.getAttribute("data-action"), "send");
  sendButton.click();
  await flush();
  const sendCall = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/sessions/agy/agy-1/messages" && call.method === "POST",
  );
  assert.ok(sendCall);
  const sendBody = JSON.parse(sendCall.body);
  assert.equal(sendBody.text, "开始任务");
  assert.ok(sendBody.clientMessageId);
  assert.match(env.root.textContent, /开始任务/);

  sessionStream.emit("turn.started", {
    turnId: "agy-turn-1",
    text: "开始任务",
    sessionId: "agy-1",
  });
  await flush();
  assert.equal(env.app.getState().session.state, "running");
  const runningStopButton = findByClass(env.root, "composer-send");
  assert.equal(runningStopButton.getAttribute("data-action"), "interrupt");
  assert.equal(runningStopButton.getAttribute("aria-label"), "停止");
  assert.equal(hasClass(runningStopButton, "is-steer"), false);
  assert.equal(runningStopButton.disabled, false);
  assert.equal(textarea.disabled, true);
  assert.match(textarea.placeholder, /^任务运行中，点击右侧停止$/);
  assert.ok(hasClass(findByClass(env.root, "composer"), "is-locked"));
  textarea.value = "运行中的草稿";
  fire(textarea, "input");
  await flush();
  assert.equal(textarea.disabled, true);
  assert.equal(findByClass(env.root, "composer-send").getAttribute("data-action"), "interrupt");
  assert.match(textarea.placeholder, /任务运行中，点击右侧停止/);

  sessionStream.emit("interaction.pending", {
    id: "int-a",
    kind: "approval",
    prompt: "AGY 请求审批 A",
    options: [
      { id: "allow_once", label: "允许一次", kind: "allow" },
      { id: "reject", label: "拒绝", kind: "deny" },
    ],
  });
  sessionStream.emit("interaction.pending", {
    id: "int-b",
    kind: "approval",
    prompt: "AGY 请求审批 B",
    options: [{ id: "allow_once", label: "允许一次", kind: "allow" }],
  });
  await flush();
  const findCard = (id) =>
    find(
      env.root,
      (node) => node.tagName === "DIV" && node.getAttribute("data-interaction-id") === id,
    );
  const cardA = findCard("int-a");
  const cardB = findCard("int-b");
  assert.ok(cardA && cardB);
  findButton(cardA, "允许一次").click();
  await flush();
  const callA = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/sessions/agy/agy-1/interactions/int-a",
  );
  assert.ok(callA);
  assert.deepEqual(JSON.parse(callA.body), { optionId: "allow_once" });
  const busyCardA = findCard("int-a");
  for (const button of findAll(busyCardA, (node) => node.tagName === "BUTTON")) {
    assert.equal(button.disabled, true);
  }
  const cardBNow = findCard("int-b");
  const allowB = findButton(cardBNow, "允许一次");
  assert.equal(allowB.disabled, false);
  allowB.click();
  await flush();
  assert.equal(findCard("int-b"), null);
  approvalA.resolve(jsonResponse(200, { ok: true }));
  await flush();
  assert.equal(findCard("int-a"), null);

  const stopTrigger = findByClass(env.root, "composer-send");
  assert.equal(stopTrigger.getAttribute("data-action"), "interrupt");
  stopTrigger.click();
  await flush();
  const interruptDialog = find(
    env.root,
    (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "interrupt-dialog",
  );
  assert.equal(interruptDialog.open, false);
  const interruptCall = env.fetch.calls.find(
    (call) =>
      call.url === "/mobile/v1/sessions/agy/agy-1/interrupt" && call.method === "POST",
  );
  assert.ok(interruptCall);
  assert.deepEqual(JSON.parse(interruptCall.body), { expectedSessionId: "agy-1" });
  assert.equal(env.app.getState().interruptBusy, true);
  interruptDeferred.resolve(jsonResponse(202, { accepted: true, sessionId: "agy-1" }));
  await flush();
  assert.equal(env.app.getState().session.state, "cancelling");
  sessionStream.emit("turn.terminal", {
    turnId: "agy-turn-1",
    state: "idle",
    cancelled: true,
  });
  await flush();
  assert.equal(env.app.getState().interruptBusy, false);
  assert.equal(env.app.getState().session.state, "idle");
});

test("AG CLI 更多菜单参数：加载、逐项更新、失败回滚、运行禁用与取消", async (t) => {
  const firstConfig = deferred();
  let configGets = 0;
  const patchBodies = [];
  let current = {
    sessionId: "agy-1",
    model: "gemini-4-neon",
    thoughtLevel: "low",
    mode: "default",
    modelOptions: [
      { id: "gemini-4-neon", value: "gemini-4-neon", label: "Gemini 4 Neon" },
      { id: "gemini-4-pro", value: "gemini-4-pro", label: "Gemini 4 Pro" },
    ],
    thoughtLevelOptions: [
      { id: "low", value: "low", label: "Low" },
      { id: "high", value: "high", label: "High" },
    ],
    modeOptions: [
      { id: "default", value: "default", label: "Default" },
      { id: "plan", value: "plan", label: "Plan" },
      { id: "accept-edits", value: "accept-edits", label: "Accept Edits" },
      { id: "auto", value: "auto", label: "Auto" },
    ],
  };
  let failModePatch = false;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/sessions/agy/agy-1/config" && request.method === "GET") {
      configGets += 1;
      if (configGets === 1) {
        return firstConfig.promise;
      }
      return jsonResponse(200, current);
    }
    if (request.url === "/mobile/v1/sessions/agy/agy-1/config" && request.method === "PATCH") {
      const body = JSON.parse(request.body);
      patchBodies.push(body);
      if (failModePatch && body.mode) {
        return jsonResponse(400, {
          error: { code: "invalid_request", message: "参数无效" },
        });
      }
      current = { ...current, ...body };
      return jsonResponse(200, current);
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: { agy: { status: "ok", available: true } },
    items: [],
  });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: { agy: { status: "ok", available: true } },
    items: [{ kind: "agy", id: "agy-1", title: "AG CLI 任务", state: "idle", attention: "none" }],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "agy" &&
      node.getAttribute("data-id") === "agy-1",
  ).click();
  await flush();
  const sessionStream = env.EventSource.latest();
  sessionStream.emit("snapshot", {
    kind: "agy",
    id: "agy-1",
    title: "AG CLI 任务",
    workspace: "/Users/a/demo",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();

  const sessionMore = find(
    findByClass(env.root, "session-top"),
    (node) => node.getAttribute("data-action") === "open-menu",
  );
  assert.ok(sessionMore);
  sessionMore.click();
  const menuDialog = env.document.getElementById("menu-dialog");
  assert.equal(menuDialog.open, true);
  const configSection = find(menuDialog, (node) => node.hasAttribute("data-agy-config"));
  assert.ok(configSection);
  assert.equal(configSection.hidden, false);
  const modelSelect = find(configSection, (node) => node.getAttribute("data-agy-config-field") === "model");
  const effortSelect = find(
    configSection,
    (node) => node.getAttribute("data-agy-config-field") === "thoughtLevel",
  );
  const modeSelect = find(configSection, (node) => node.getAttribute("data-agy-config-field") === "mode");
  assert.equal(modelSelect.disabled, true);
  const firstConfigCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/sessions/agy/agy-1/config" && call.method === "GET",
  );
  assert.ok(firstConfigCall);
  findButton(menuDialog, "关闭").click();
  assert.equal(menuDialog.open, false);
  assert.equal(firstConfigCall.signal.aborted, true);
  firstConfig.resolve(jsonResponse(200, { ...current, model: "stale-model" }));
  await flush();
  assert.equal(env.app.getState().agyConfig.data, null);

  sessionMore.click();
  await flush();
  assert.equal(menuDialog.open, true);
  assert.equal(modelSelect.disabled, false);
  assert.equal(modelSelect.value, "gemini-4-neon");
  assert.equal(effortSelect.value, "low");
  assert.equal(modeSelect.value, "default");
  assert.ok(
    findAll(modelSelect, (node) => node.tagName === "OPTION").some(
      (option) => option.value === "gemini-4-pro" && /Gemini 4 Pro/.test(option.textContent),
    ),
  );
  const optionText = (select, value) => {
    const option = findAll(select, (node) => node.tagName === "OPTION").find(
      (node) => node.value === value,
    );
    return option ? option.textContent : "";
  };
  assert.equal(optionText(modeSelect, "plan"), "仅规划（不改代码）");
  assert.equal(optionText(modeSelect, "accept-edits"), "自动同意文件编辑");
  assert.equal(optionText(effortSelect, "high"), "深度");

  modelSelect.value = "gemini-4-pro";
  fire(modelSelect, "change");
  await flush();
  assert.deepEqual(patchBodies[0], { model: "gemini-4-pro" });
  assert.equal(modelSelect.value, "gemini-4-pro");
  effortSelect.value = "high";
  fire(effortSelect, "change");
  await flush();
  assert.deepEqual(patchBodies[1], { thoughtLevel: "high" });
  modeSelect.value = "plan";
  fire(modeSelect, "change");
  await flush();
  assert.deepEqual(patchBodies[2], { mode: "plan" });
  assert.equal(modeSelect.value, "plan");

  failModePatch = true;
  modeSelect.value = "auto";
  fire(modeSelect, "change");
  await flush();
  assert.deepEqual(patchBodies[3], { mode: "auto" });
  assert.equal(modeSelect.value, "plan");
  const statusNode = findByClass(menuDialog, "menu-agy-status");
  assert.equal(statusNode.hidden, false);
  assert.match(statusNode.textContent, /请求参数无效/);
  failModePatch = false;
  modeSelect.value = "accept-edits";
  fire(modeSelect, "change");
  await flush();
  assert.deepEqual(patchBodies[4], { mode: "accept-edits" });
  assert.equal(modeSelect.value, "accept-edits");

  sessionStream.emit("snapshot", {
    kind: "agy",
    id: "agy-1",
    title: "AG CLI 任务",
    workspace: "/Users/a/demo",
    state: "running",
    activeTurnId: "agy-turn-9",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  assert.equal(modelSelect.disabled, true);
  assert.equal(effortSelect.disabled, true);
  assert.equal(modeSelect.disabled, true);
  const hintNode = findByClass(menuDialog, "menu-agy-hint");
  assert.equal(hintNode.hidden, false);
  assert.match(hintNode.textContent, /任务运行中暂不可调整参数/);
  fire(menuDialog, "cancel");
  assert.equal(menuDialog.open, false);
});

test("AG CLI 与 AG 桌面协作抽屉：列表卡片、单页进度结论与返回列表", async (t) => {
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (
      request.url === "/mobile/v1/runs?conversationId=agy-1&workspace=%2Fp%2Fdemo" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        activeCount: 1,
        runs: [
          {
            key: "run-running",
            summaryTitle: "运行中任务",
            status: "running",
            worker: "sol",
            model: "gpt-6.2-sol",
            elapsedSec: 125,
            project: "/p/demo",
            updatedAt: "2026-12-15T00:00:00Z",
          },
          {
            key: "run-latest",
            summaryTitle: "最新空闲任务",
            status: "completed",
            worker: "deepseek",
            model: "deepseek-headless",
            elapsedSec: 45,
            project: "/p/demo",
            updatedAt: "2026-12-16T00:00:00Z",
          },
        ],
      });
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=agy-1&workspace=%2Fp%2Fdemo&selectedRunKey=run-running" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        selected: {
          key: "run-running",
          summaryTitle: "运行中任务",
          status: "running",
          worker: "sol",
          model: "gpt-6.2-sol",
          stages: [
            { headline: "执行中步骤", status: "running", alert: "等待重试" },
          ],
          completion: { title: "运行中结论", summary: "运行中摘要" },
          outputText: "运行中完整输出",
        },
      });
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=agy-1&workspace=%2Fp%2Fdemo&selectedRunKey=run-latest" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        selected: {
          key: "run-latest",
          summaryTitle: "最新空闲任务",
          status: "completed",
          stages: [{ name: "完成步骤", status: "completed" }],
          completion: { ok: true, title: "最新完成", summary: "最新摘要" },
          outputText: "最新结论",
        },
      });
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=ag-1&workspace=%2Fp%2Fdesktop" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-desktop",
            summaryTitle: "桌面任务",
            status: "completed",
            worker: "codex",
            model: "gpt-6.2",
            elapsedSec: 3,
            project: "/p/desktop",
          },
        ],
      });
    }
    if (
      request.url ===
        "/mobile/v1/runs?conversationId=ag-1&workspace=%2Fp%2Fdesktop&selectedRunKey=run-desktop" &&
      request.method === "GET"
    ) {
      return jsonResponse(200, {
        selected: {
          key: "run-desktop",
          summaryTitle: "桌面任务",
          status: "completed",
          stages: [{ name: "桌面步骤", status: "completed" }],
        },
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
    },
    items: [],
  });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
    },
    items: [
      { kind: "agy", id: "agy-1", title: "AG CLI 任务", state: "idle", attention: "none" },
      { kind: "antigravity", id: "ag-1", title: "AG 桌面任务", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "agy" &&
      node.getAttribute("data-id") === "agy-1",
  ).click();
  await flush();
  const agyStream = env.EventSource.latest();
  agyStream.emit("snapshot", {
    kind: "agy",
    id: "agy-1",
    title: "AG CLI 任务",
    workspace: "/p/demo",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: true, respond: true },
  });
  await flush();
  const agyListCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/runs?conversationId=agy-1&workspace=%2Fp%2Fdemo",
  );
  assert.ok(agyListCall);
  assert.equal(agyListCall.url.includes("scope=global"), false);
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  assert.equal(capsule.textContent.trim(), "协作");
  assert.ok(find(capsule, (node) => hasClass(node, "pulse-dot")));
  const strip = findByClass(env.root, "collab-strip");
  assert.equal(strip.hidden, false);
  assert.match(strip.textContent, /Codex · Sol/);
  assert.match(strip.textContent, /审查中/);
  assert.match(strip.textContent, /02:05/);
  capsule.click();
  await flush();
  const agDialog = env.document.getElementById("ag-dialog");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  const cards = findAll(agDialog, (node) => hasClass(node, "ag-run-card"));
  assert.equal(cards.length, 2);
  assert.equal(cards[0].getAttribute("data-run-key"), "run-running");
  assert.match(cards[0].textContent, /Codex · Sol/);
  assert.match(cards[0].textContent, /审查中/);
  assert.match(cards[0].textContent, /02:05/);
  assert.match(cards[0].textContent, /运行中任务/);
  assert.match(cards[1].textContent, /DeepSeek/);
  assert.match(cards[1].textContent, /已完成/);
  assert.match(cards[1].textContent, /45s/);
  assert.equal(findButton(agDialog, "简报"), null);
  assert.equal(findButton(agDialog, "Diff"), null);
  assert.equal(
    find(agDialog, (node) => node.getAttribute("data-action") === "toggle-ag-run-picker"),
    null,
  );

  cards[0].click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "detail");
  assert.ok(findButton(agDialog, "返回列表"));
  assert.match(agDialog.textContent, /执行中步骤/);
  assert.match(agDialog.textContent, /等待重试/);
  assert.match(agDialog.textContent, /运行中结论/);
  assert.match(agDialog.textContent, /运行中摘要/);
  assert.match(agDialog.textContent, /运行中完整输出/);
  assert.equal(findButton(agDialog, "简报"), null);
  assert.equal(findButton(agDialog, "Diff"), null);

  findButton(agDialog, "返回列表").click();
  await flush();
  assert.equal(env.app.getState().agDrawer.view, "list");
  find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-latest",
  ).click();
  await flush();
  assert.ok(
    env.fetch.calls.some(
      (call) =>
        call.url ===
        "/mobile/v1/runs?conversationId=agy-1&workspace=%2Fp%2Fdemo&selectedRunKey=run-latest",
    ),
  );
  assert.match(agDialog.textContent, /完成步骤/);
  assert.match(agDialog.textContent, /最新完成/);
  assert.match(agDialog.textContent, /最新摘要/);
  assert.match(agDialog.textContent, /最新结论/);
  assert.equal(
    env.fetch.calls.some((call) => call.url.includes("/diff")),
    false,
  );
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
  assert.equal(env.app.getState().agDrawer.view, "list");

  const sessionToggle = find(
    findByClass(env.root, "session-top"),
    (node) => node.getAttribute("data-action") === "open-sidebar",
  );
  sessionToggle.click();
  findFilterButton(env.root, "antigravity").click();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "ag-1",
  ).click();
  await flush();
  const desktopStream = env.EventSource.latest();
  desktopStream.emit("snapshot", {
    kind: "antigravity",
    id: "ag-1",
    title: "AG 桌面任务",
    workspace: "/p/desktop",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const desktopListCall = env.fetch.calls.find(
    (call) => call.url === "/mobile/v1/runs?conversationId=ag-1&workspace=%2Fp%2Fdesktop",
  );
  assert.ok(desktopListCall);
  assert.equal(findByClass(env.root, "collab-strip").hidden, true);
  const desktopCapsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  desktopCapsule.click();
  await flush();
  assert.equal(env.app.getState().agDrawer.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  const desktopCard = find(
    agDialog,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-run-key") === "run-desktop",
  );
  assert.ok(desktopCard);
  assert.match(desktopCard.textContent, /Codex/);
  assert.match(desktopCard.textContent, /已完成/);
  assert.match(desktopCard.textContent, /3s/);
  assert.match(desktopCard.textContent, /桌面任务/);
  desktopCard.click();
  await flush();
  assert.ok(
    env.fetch.calls.some(
      (call) =>
        call.url ===
        "/mobile/v1/runs?conversationId=ag-1&workspace=%2Fp%2Fdesktop&selectedRunKey=run-desktop",
    ),
  );
  assert.match(agDialog.textContent, /桌面步骤/);
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, true);
  assert.equal(env.app.getState().agDrawer.view, "list");
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
});

test("协作实时条：运行与刚异常显示原因，完成后自动收起且旧异常不残留警示点", async (t) => {
  let mode = "running";
  const base = Math.floor(Date.now() / 1000);
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-strip" && request.method === "GET") {
      if (mode === "running") {
        return jsonResponse(200, {
          activeCount: 2,
          runs: [
            {
              key: "run-warn",
              summaryTitle: "重试任务",
              status: "running",
              worker: "deepseek",
              model: "deepseek-headless",
              startedAt: base,
              elapsedSec: 0,
              alert: "网络重试中",
              updatedAt: base,
            },
            {
              key: "run-sol",
              summaryTitle: "审查任务",
              status: "running",
              worker: "sol",
              model: "gpt-6.2-sol",
              startedAt: base,
              elapsedSec: 0,
              updatedAt: base + 1,
            },
          ],
        });
      }
      if (mode === "abnormal") {
        return jsonResponse(200, {
          activeCount: 0,
          runs: [
            {
              key: "run-fail",
              summaryTitle: "失败任务",
              status: "failed",
              worker: "deepseek",
              model: "deepseek-headless",
              elapsedSec: 8,
              alert: "磁盘写入失败",
              updatedAt: base + 2,
            },
          ],
        });
      }
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-done",
            summaryTitle: "完成",
            status: "completed",
            worker: "deepseek",
            model: "deepseek-headless",
            elapsedSec: 12,
            updatedAt: base + 3,
          },
          {
            key: "run-old-fail",
            summaryTitle: "旧失败任务",
            status: "failed",
            worker: "deepseek",
            model: "deepseek-headless",
            elapsedSec: 8,
            alert: "历史失败",
            updatedAt: base - 10,
          },
        ],
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: {},
    items: [
      { kind: "antigravity", id: "conv-strip", title: "AG 会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-strip",
  ).click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-strip",
    title: "AG 会话",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  const top = findByClass(env.root, "session-top");
  const strip = findByClass(env.root, "collab-strip");
  const stream = findByClass(env.root, "session-stream");
  assert.ok(top && strip && stream);
  assert.equal(top.parentNode, strip.parentNode);
  assert.equal(strip.parentNode, stream.parentNode);
  const siblings = top.parentNode.childNodes;
  assert.ok(siblings.indexOf(top) < siblings.indexOf(strip));
  assert.ok(siblings.indexOf(strip) < siblings.indexOf(stream));
  const capsule = findAction(env.root, "ag-runs");
  assert.ok(capsule);
  assert.equal(capsule.textContent.trim(), "协作");
  assert.ok(findByClass(capsule, "capsule-alert-dot"));
  assert.equal(findByClass(capsule, "pulse-dot"), null);
  assert.equal(strip.hidden, false);
  assert.match(strip.textContent, /DeepSeek/);
  assert.match(strip.textContent, /卡住重试/);
  assert.match(strip.textContent, /网络重试中/);
  assert.match(strip.textContent, /\+1/);
  assert.ok(findByClass(strip, "collab-strip-elapsed").getAttribute("data-run-elapsed-key"));

  capsule.click();
  await flush();
  const agDialog = env.document.getElementById("ag-dialog");
  assert.equal(agDialog.open, true);
  mode = "abnormal";
  findButton(agDialog, "刷新").click();
  await flush();
  fire(agDialog, "cancel");
  assert.equal(strip.hidden, false);
  assert.match(strip.textContent, /DeepSeek/);
  assert.match(strip.textContent, /异常退出/);
  assert.match(strip.textContent, /磁盘写入失败/);
  const abnormalCapsule = findAction(env.root, "ag-runs");
  assert.equal(abnormalCapsule.textContent.trim(), "协作");
  assert.ok(findByClass(abnormalCapsule, "capsule-alert-dot"));
  assert.equal(findByClass(abnormalCapsule, "pulse-dot"), null);

  abnormalCapsule.click();
  await flush();
  mode = "done";
  findButton(agDialog, "刷新").click();
  await flush();
  fire(agDialog, "cancel");
  assert.equal(strip.hidden, true);
  const doneCapsule = findAction(env.root, "ag-runs");
  assert.equal(doneCapsule.textContent.trim(), "协作");
  assert.equal(findByClass(doneCapsule, "pulse-dot"), null);
  assert.equal(findByClass(doneCapsule, "capsule-alert-dot"), null);
});

test("协作轮询与秒表：静默刷新、切后台/切会话/销毁清理计时器", async (t) => {
  const realNow = Date.now;
  let now = 1_800_000_000_000;
  Date.now = () => now;
  t.after(() => {
    Date.now = realNow;
  });
  const baseSec = Math.floor(now / 1000);
  let runsMode = "running";
  let runsCalls = 0;
  let holdNextRuns = null;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs?conversationId=conv-poll" && request.method === "GET") {
      runsCalls += 1;
      if (holdNextRuns) {
        const pending = holdNextRuns;
        holdNextRuns = null;
        await pending.promise;
      }
      if (runsMode === "running") {
        return jsonResponse(200, {
          activeCount: 1,
          runs: [
            {
              key: "run-r1",
              summaryTitle: "轮询任务",
              status: "running",
              worker: "deepseek",
              model: "deepseek-headless",
              startedAt: baseSec,
              elapsedSec: 0,
              project: "/p/poll",
            },
          ],
        });
      }
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            key: "run-r1",
            summaryTitle: "轮询任务",
            status: "completed",
            worker: "deepseek",
            model: "deepseek-headless",
            elapsedSec: 7,
            project: "/p/poll",
          },
        ],
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  const hasTimer = (delay) => env.scheduler.pending().some((timer) => timer.delay === delay);
  const runTimer = (delay) => {
    const timer = env.scheduler.pending().find((item) => item.delay === delay);
    assert.ok(timer, `missing ${delay}ms timer`);
    env.scheduler.timers.delete(timer.id);
    timer.callback();
  };
  const inboxStream = env.EventSource.latest();
  inboxStream.emit("snapshot", { sources: {}, items: [] });
  await flush();
  inboxStream.emit("inbox.updated", {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
      codex: { status: "ok", available: true },
    },
    items: [
      { kind: "antigravity", id: "conv-poll", title: "AG 轮询", state: "idle", attention: "none" },
      { kind: "codex", id: "codex-1", title: "Codex 会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-poll",
  ).click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-poll",
    title: "AG 轮询",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  assert.equal(runsCalls, 1);
  assert.equal(hasTimer(3000), true);
  assert.equal(hasTimer(1000), true);
  assert.equal(hasTimer(12000), false);
  const initialElapsed = find(
    env.root,
    (node) =>
      node.getAttribute &&
      node.getAttribute("data-run-elapsed-key") === "run-r1" &&
      hasClass(node, "collab-strip-elapsed"),
  );
  assert.ok(initialElapsed);
  assert.equal(initialElapsed.textContent, "0s");

  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  assert.equal(hasTimer(3000), false);
  assert.equal(hasTimer(1000), false);
  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(runsCalls, 2);
  assert.equal(hasTimer(3000), true);
  assert.equal(hasTimer(1000), true);

  const elapsedNode = find(
    env.root,
    (node) =>
      node.getAttribute &&
      node.getAttribute("data-run-elapsed-key") === "run-r1" &&
      hasClass(node, "collab-strip-elapsed"),
  );
  assert.ok(elapsedNode);
  assert.equal(elapsedNode.textContent, "0s");
  now += 5000;
  runTimer(1000);
  const refreshedElapsed = find(
    env.root,
    (node) =>
      node.getAttribute &&
      node.getAttribute("data-run-elapsed-key") === "run-r1" &&
      hasClass(node, "collab-strip-elapsed"),
  );
  assert.ok(refreshedElapsed === elapsedNode, "耗时节点应原地更新而非重建");
  assert.equal(refreshedElapsed.textContent, "5s");
  assert.equal(hasTimer(1000), true);

  findAction(env.root, "ag-runs").click();
  await flush();
  const agDialog = env.document.getElementById("ag-dialog");
  assert.equal(agDialog.open, true);
  assert.match(agDialog.textContent, /轮询任务/);
  const deferredPoll = deferred();
  holdNextRuns = deferredPoll;
  runsMode = "completed";
  runTimer(3000);
  await flush();
  assert.equal(runsCalls, 3);
  assert.match(agDialog.textContent, /轮询任务/);
  assert.doesNotMatch(agDialog.textContent, /正在加载/);
  assert.equal(findByClass(env.root, "collab-strip").hidden, false);
  deferredPoll.resolve();
  await flush();
  assert.equal(findByClass(env.root, "collab-strip").hidden, true);
  assert.equal(hasTimer(1000), false);
  assert.equal(hasTimer(3000), false);
  assert.equal(hasTimer(12000), true);
  assert.match(agDialog.textContent, /已完成/);
  assert.equal(findAction(env.root, "ag-runs").textContent.trim(), "协作");
  fire(agDialog, "cancel");

  const openSidebar = () =>
    find(
      findByClass(env.root, "session-top"),
      (node) => node.getAttribute("data-action") === "open-sidebar",
    );
  openSidebar().click();
  findFilterButton(env.root, "codex").click();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "codex-1",
  ).click();
  await flush();
  assert.equal(env.app.getState().sessionKind, "codex");
  assert.equal(hasTimer(12000), false);

  runsMode = "running";
  openSidebar().click();
  findFilterButton(env.root, "antigravity").click();
  find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "antigravity" &&
      node.getAttribute("data-id") === "conv-poll",
  ).click();
  await flush();
  env.EventSource.latest().emit("snapshot", {
    kind: "antigravity",
    id: "conv-poll",
    title: "AG 轮询",
    state: "idle",
    attention: "none",
    capabilities: { send: true, interrupt: false, respond: false },
  });
  await flush();
  assert.equal(hasTimer(3000), true);
  assert.equal(hasTimer(1000), true);
  env.app.dispose();
  assert.equal(hasTimer(3000), false);
  assert.equal(hasTimer(1000), false);
  assert.equal(hasTimer(12000), false);
});

test("退出或会话失效重新配对后保留 localStorage 来源记忆", async (t) => {
  const storage = new FakeStorage();
  let expired = false;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      if (expired) {
        return jsonResponse(401, {
          error: { code: "session_expired", message: "设备会话已过期" },
        });
      }
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/pair" && request.method === "POST") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: false },
      });
    }
    if (request.url === "/mobile/v1/session" && request.method === "DELETE") {
      return jsonResponse(204, {});
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const snapshot = {
    sources: {
      agy: { status: "ok", available: true },
      antigravity: { status: "ok", available: true },
      codex: { status: "ok", available: true },
    },
    items: [],
  };
  const env = mountApp({ fetchHandler, storage });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  env.EventSource.latest().emit("snapshot", snapshot);
  await flush();
  findFilterButton(env.root, "codex").click();
  findFilterButton(env.root, "agy").click();
  assert.equal(storage.getItem("weclaw-mobile-inbox-source"), "agy");

  findAction(env.root, "open-menu").click();
  const menuDialog = env.document.getElementById("menu-dialog");
  findAction(menuDialog, "logout").click();
  await flush();
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().inboxFilter, "agy");

  let codeInput = env.document.getElementById("pair-code");
  codeInput.value = "12345678";
  fire(find(env.root, (node) => node.tagName === "FORM"), "submit");
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().inboxFilter, "agy");
  env.EventSource.latest().emit("snapshot", snapshot);
  await flush();
  assert.equal(env.app.getState().inboxFilter, "agy");
  assert.match(findFilterButton(env.root, "agy").className, /\bactive\b/);
  assert.equal(findAction(env.root, "new-agy-session").hidden, false);

  findFilterButton(env.root, "codex").click();
  assert.equal(storage.getItem("weclaw-mobile-inbox-source"), "codex");
  expired = true;
  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(env.app.getState().screen, "unpaired");
  assert.equal(env.app.getState().inboxFilter, "codex");

  expired = false;
  codeInput = env.document.getElementById("pair-code");
  codeInput.value = "12345678";
  fire(find(env.root, (node) => node.tagName === "FORM"), "submit");
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.app.getState().inboxFilter, "codex");
  env.EventSource.latest().emit("snapshot", snapshot);
  await flush();
  assert.equal(env.app.getState().inboxFilter, "codex");
  assert.match(findFilterButton(env.root, "codex").className, /\bactive\b/);
});
