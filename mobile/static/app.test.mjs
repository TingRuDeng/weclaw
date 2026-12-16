import { test } from "node:test";
import assert from "node:assert/strict";
import { createMobileApp } from "./app.js";
import { createBridge, createSSEParser, extractPairFromLocation } from "./bridge.js";
import { renderDiff, renderMarkdown } from "./render.js";
import { extractRunsPayload, inboxSections, validatePairCode } from "./state.js";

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

function fire(node, type, extra = {}) {
  assert.ok(node, `missing node for event ${type}`);
  const event = new FakeEvent(type, { target: node, ...extra });
  return node.dispatchEvent(event);
}

function mountApp({ fetchHandler, native = null, hash = "", hidden = false, initialPath = "/", onMount = null }) {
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
  const storage = new FakeStorage();
  const scheduler = new FakeScheduler();
  const fetchImpl = createFetch(fetchHandler);
  let uuidCounter = 0;
  const window = {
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
  };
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
    if (request.url.startsWith("/mobile/v1/runs?conversationId=conv-a")) {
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
  assert.match(env.root.textContent, /待处理 \(1\)/);
  assert.match(env.root.textContent, /运行中 \(1\)/);
  assert.match(env.root.textContent, /最近活跃 \(1\)/);
  assert.equal(findByClass(env.root, "nav-badge").textContent, "1");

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
  assert.equal(findButton(env.root, "停止").disabled, false);
  assert.equal(findByClass(env.root, "composer-send").textContent, "Steer");
  assert.match(env.root.textContent, /步骤一/);
  assert.equal(find(env.root, (node) => node.tagName === "STRONG").textContent, "回复");

  const backButton = findButtonContaining(env.root, "收件箱");
  assert.ok(backButton);
  backButton.click();
  await flush();
  assert.equal(codexStream.closed, true);
  assert.equal(env.EventSource.active().length, 1);
  const inboxStream2 = env.EventSource.latest();
  assert.equal(inboxStream2.url, "/mobile/v1/inbox/events");
  inboxStream2.emit("snapshot", {
    sources: { codex: { status: "ok", available: true } },
    items: [
      { kind: "antigravity", id: "conv-a", title: "AG 会话", state: "idle", attention: "none" },
    ],
  });
  await flush();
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
  assert.equal(env.app.getState().screen, "session");
  const agStream = env.EventSource.latest();
  assert.equal(agStream.url, "/mobile/v1/sessions/antigravity/conv-a/events");
  const relatedCall = env.fetch.calls.find((call) =>
    call.url.startsWith("/mobile/v1/runs?conversationId=conv-a"),
  );
  assert.ok(relatedCall);
  assert.equal(relatedCall.credentials, "same-origin");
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
  const capsule = find(
    env.root,
    (node) => node.tagName === "BUTTON" && node.getAttribute("data-action") === "ag-runs",
  );
  assert.ok(capsule);
  assert.match(capsule.textContent, /关联协作 1/);
  capsule.click();
  const agDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "ag-dialog");
  assert.equal(agDialog.open, true);
  assert.equal(agDialog.getAttribute("closedby"), "any");
  assert.equal(agStream.closed, false);
  assert.match(agDialog.textContent, /关联子任务/);
  assert.match(agDialog.textContent, /子任务简报/);
  fire(agDialog, "cancel");
  assert.equal(agDialog.open, false);
  assert.equal(agStream.closed, false);

  const backButton2 = findButtonContaining(env.root, "收件箱");
  backButton2.click();
  await flush();
  assert.equal(agStream.closed, true);
  const inboxStream3 = env.EventSource.latest();
  inboxStream3.emit("snapshot", {
    sources: {},
    items: [{ kind: "codex", id: "thread-2", title: "二号会话", state: "idle", attention: "none" }],
  });
  await flush();
  const nextSession = find(
    env.root,
    (node) =>
      node.tagName === "BUTTON" &&
      node.getAttribute("data-kind") === "codex" &&
      node.getAttribute("data-id") === "thread-2",
  );
  nextSession.click();
  await flush();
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
  assert.equal(env.app.getState().screen, "inbox");

  stream.push('event: session.revoked\ndata: {"reason":"revoked"}\n\n');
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

  findButtonContaining(env.root, "收件箱").click();
  await flush();
  assert.equal(relatedCallA.signal.aborted, true);
  assert.equal(sendCallA.signal.aborted, true);
  const inboxStream2 = env.EventSource.latest();
  inboxStream2.emit("snapshot", {
    sources: {},
    items: [{ kind: "antigravity", id: "conv-b", title: "B 会话", state: "idle", attention: "none" }],
  });
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-id") === "conv-b").click();
  await flush();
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
  assert.match(restoredCard.textContent, /Codex daemon 不可用/);
  for (const button of findAll(restoredCard, (node) => node.tagName === "BUTTON")) {
    assert.equal(button.disabled, false);
  }
  findButton(restoredCard, "拒绝").click();
  await flush();
  assert.equal(findInteraction("int-approval"), null);

  const stopButton = findButton(env.root, "停止");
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
  findButton(env.root, "停止").click();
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
  assert.equal(findButton(env.root, "停止中…").disabled, true);
  sessionStream.emit("turn.terminal", { turnId: "turn-9", state: "idle" });
  await flush();
  assert.equal(env.app.getState().interruptBusy, false);
  assert.equal(findButton(env.root, "停止").disabled, true);

  const textarea = find(env.root, (node) => node.tagName === "TEXTAREA");
  let sendButton = findByClass(env.root, "composer-send");
  textarea.value = "继续修复";
  fire(textarea, "input");
  sendButton.click();
  await flush();
  assert.equal(env.app.getState().composerBusy, true);
  assert.equal(sendButton.disabled, true);
  assert.equal(sendButton.textContent, "发送中…");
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

test("协作大盘：筛选、Diff 按需加载、抽屉关闭重开与切 run 防残留", async (t) => {
  const runBDiff = deferred();
  let runsCalls = 0;
  let runADiffCalls = 0;
  let runBDiffCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs" && request.method === "GET") {
      runsCalls += 1;
      if (runsCalls === 1) {
        return jsonResponse(200, {
          activeCount: 1,
          runs: [
            {
              runId: "run-a",
              title: "修复构建",
              status: "running",
              project: "weclaw",
              repo: "weclaw",
              worktree: "feature-x",
              briefing: "## 简报 A",
              conclusion: "结论 A",
              activity: [{ text: "步骤 A", time: "2026-12-16T00:00:00Z" }],
            },
            {
              runId: "run-b",
              title: "整理文档",
              status: "completed",
              project: "weclaw",
              repo: "weclaw",
              repoRoot: "/path/to/weclaw",
              briefing: "简报 B",
              conclusion: "结论 B",
            },
            {
              runId: "run-c",
              title: "另一项目",
              status: "idle",
              project: "other",
              repo: "other",
            },
          ],
        });
      }
      return jsonResponse(200, {
        activeCount: 0,
        runs: [
          {
            runId: "run-b",
            title: "整理文档",
            status: "completed",
            project: "weclaw",
            repo: "weclaw",
            repoRoot: "/path/to/weclaw",
            briefing: "简报 B",
            conclusion: "结论 B",
          },
        ],
      });
    }
    if (request.url === "/mobile/v1/runs/run-a/diff" && request.method === "GET") {
      runADiffCalls += 1;
      return jsonResponse(200, {
        diffMode: "working-tree",
        truncated: true,
        files: [
          {
            path: "src/app.js",
            status: "modified",
            patch: "@@ -1 +1 @@\n-old\n+new\n+more",
          },
          {
            path: "secret.env",
            status: "??",
            untracked: true,
            patch: "SHOULD_NOT_LEAK",
          },
        ],
      });
    }
    if (request.url === "/mobile/v1/runs/run-b/diff" && request.method === "GET") {
      runBDiffCalls += 1;
      if (runBDiffCalls === 1) {
        return runBDiff.promise;
      }
      return jsonResponse(404, { error: { code: "run_not_found", message: "任务记录不存在" } });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-tab") === "runs").click();
  await flush();
  assert.equal(env.app.getState().screen, "runs");
  assert.equal(runsCalls, 1);
  assert.deepEqual(
    env.scheduler.pending().map((timer) => timer.delay),
    [2000],
  );
  assert.match(env.root.textContent, /修复构建/);
  assert.match(env.root.textContent, /wt:feature-x/);
  assert.match(env.root.textContent, /主仓/);
  assert.equal(findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "run-card")).length, 3);

  const projectSelect = find(env.root, (node) => node.tagName === "SELECT");
  projectSelect.value = "weclaw";
  fire(projectSelect, "change");
  assert.equal(findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "run-card")).length, 2);
  projectSelect.value = "";
  fire(projectSelect, "change");
  findButton(env.root, "运行中").click();
  assert.equal(findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "run-card")).length, 1);
  findButton(env.root, "全部").click();
  assert.equal(findAll(env.root, (node) => node.tagName === "BUTTON" && hasClass(node, "run-card")).length, 3);

  const findRunCard = (key) =>
    find(
      env.root,
      (node) => node.tagName === "BUTTON" && hasClass(node, "run-card") && node.getAttribute("data-run-key") === key,
    );
  const runDialog = find(env.root, (node) => node.tagName === "DIALOG" && node.getAttribute("id") === "run-dialog");
  assert.equal(runDialog.getAttribute("closedby"), "any");
  assert.equal(runDialog.getAttribute("role"), null);
  assert.equal(runDialog.getAttribute("aria-modal"), null);

  findRunCard("run-a").click();
  assert.equal(runDialog.open, true);
  assert.match(runDialog.textContent, /步骤 A/);
  assert.equal(runADiffCalls, 0);
  findButton(runDialog, "简报").click();
  assert.match(runDialog.textContent, /简报 A/);
  assert.equal(runADiffCalls, 0);
  findButton(runDialog, "结论").click();
  assert.match(runDialog.textContent, /结论 A/);
  assert.equal(runADiffCalls, 0);
  findButton(runDialog, "改动").click();
  await flush();
  assert.equal(runADiffCalls, 1);
  assert.match(runDialog.textContent, /当前工作树变更/);
  assert.match(runDialog.textContent, /Diff 已截断/);
  assert.match(runDialog.textContent, /src\/app\.js/);
  assert.match(runDialog.textContent, /\+2/);
  assert.match(runDialog.textContent, /-1/);
  assert.match(runDialog.textContent, /未跟踪文件（安全策略不展示正文）/);
  assert.doesNotMatch(runDialog.textContent, /SHOULD_NOT_LEAK/);
  findButton(runDialog, "刷新").click();
  await flush();
  assert.equal(runADiffCalls, 2);

  assert.equal("closedBy" in FakeDialog.prototype, false);
  runDialog.dispatchEvent(new FakeEvent("click", { target: runDialog }));
  assert.equal(runDialog.open, false);
  findRunCard("run-a").click();
  assert.equal(runDialog.open, true);
  assert.match(runDialog.textContent, /步骤 A/);
  assert.doesNotMatch(runDialog.textContent, /当前工作树变更/);
  assert.equal(runADiffCalls, 2);
  fire(runDialog, "cancel");
  assert.equal(runDialog.open, false);

  findRunCard("run-b").click();
  findButton(runDialog, "改动").click();
  await flush();
  assert.equal(runBDiffCalls, 1);
  const runBRequest = env.fetch.calls.filter((call) => call.url === "/mobile/v1/runs/run-b/diff")[0];
  assert.equal(runBRequest.signal.aborted, false);
  fire(runDialog, "cancel");
  assert.equal(runDialog.open, false);
  assert.equal(runBRequest.signal.aborted, true);
  runBDiff.resolve(
    jsonResponse(200, {
      diffMode: "committed",
      truncated: false,
      files: [{ path: "late.txt", status: "modified", patch: "+late" }],
    }),
  );
  await flush();
  assert.equal(env.app.getState().runDrawer.diff, null);
  assert.equal(env.app.getState().runDrawer.tab, "activity");

  findRunCard("run-b").click();
  assert.match(runDialog.textContent, /暂无动态/);
  assert.doesNotMatch(runDialog.textContent, /late\.txt/);
  assert.equal(runBDiffCalls, 1);
  findButton(runDialog, "简报").click();
  assert.match(runDialog.textContent, /简报 B/);
  findButton(runDialog, "改动").click();
  await flush();
  assert.equal(runBDiffCalls, 2);
  assert.match(runDialog.textContent, /任务已失效，请刷新列表/);
  assert.equal(runsCalls, 2);
});

test("协作大盘轮询按可视性与 activeCount 节流，并中止在途请求", async (t) => {
  const secondRuns = deferred();
  let runsCalls = 0;
  const fetchHandler = async (request) => {
    if (request.url === "/mobile/v1/session" && request.method === "GET") {
      return jsonResponse(200, {
        device: { id: "dev-1", name: "iPhone", client_type: "web" },
        csrfToken: "csrf-session",
        capabilities: { send: true, interrupt: true, respond: true },
        features: { aiRuns: true },
      });
    }
    if (request.url === "/mobile/v1/runs" && request.method === "GET") {
      runsCalls += 1;
      if (runsCalls === 1) {
        return jsonResponse(200, {
          activeCount: 1,
          runs: [{ runId: "run-a", title: "运行中任务", status: "running", project: "weclaw" }],
        });
      }
      if (runsCalls === 2) {
        return secondRuns.promise;
      }
      return jsonResponse(200, {
        activeCount: 0,
        runs: [{ runId: "run-b", title: "刷新后任务", status: "idle", project: "weclaw" }],
      });
    }
    return jsonResponse(500, { error: { code: "unexpected", message: request.url } });
  };
  const env = mountApp({ fetchHandler });
  t.after(() => env.app.dispose());
  await env.ready;
  await flush();
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-tab") === "runs").click();
  await flush();
  assert.equal(runsCalls, 1);
  assert.deepEqual(
    env.scheduler.pending().map((timer) => timer.delay),
    [2000],
  );

  assert.equal(env.scheduler.runNext(), true);
  await flush();
  assert.equal(runsCalls, 2);
  const secondCall = env.fetch.calls.filter((call) => call.url === "/mobile/v1/runs")[1];
  assert.equal(secondCall.signal.aborted, false);
  env.document.hidden = true;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(secondCall.signal.aborted, true);
  assert.equal(env.scheduler.pending().length, 0);
  secondRuns.resolve(
    jsonResponse(200, {
      activeCount: 1,
      runs: [{ runId: "late-run", title: "迟到任务", status: "running", project: "weclaw" }],
    }),
  );
  await flush();
  assert.equal(env.app.getState().runs.all[0].key, "run-a");
  assert.equal(env.scheduler.pending().length, 0);

  env.document.hidden = false;
  fire(env.document, "visibilitychange");
  await flush();
  assert.equal(runsCalls, 3);
  assert.equal(env.app.getState().runs.all[0].key, "run-b");
  assert.deepEqual(
    env.scheduler.pending().map((timer) => timer.delay),
    [6000],
  );
  find(env.root, (node) => node.tagName === "BUTTON" && node.getAttribute("data-tab") === "inbox").click();
  await flush();
  assert.equal(env.app.getState().screen, "inbox");
  assert.equal(env.scheduler.pending().length, 0);
  assert.equal(runsCalls, 3);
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
});
