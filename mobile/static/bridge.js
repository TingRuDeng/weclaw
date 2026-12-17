const WRITE_METHODS = new Set(["POST", "PUT", "PATCH", "DELETE"]);

export const SSE_EVENT_TYPES = [
  "snapshot",
  "inbox.updated",
  "session.revoked",
  "turn.input_accepted",
  "turn.started",
  "turn.progress",
  "turn.reply",
  "turn.terminal",
  "interaction.pending",
  "interaction.resolved",
  "sync.degraded",
];

export function createHttpError(status, code, message) {
  const error = new Error(message || code || `HTTP ${status}`);
  error.name = "WeClawHttpError";
  error.status = status;
  error.code = code || "";
  return error;
}

export function getNativeBridge(win) {
  const native = win && win.WeClawNative;
  if (!native || typeof native !== "object") {
    return null;
  }
  return native;
}

export function extractPairFromLocation(location, history) {
  const hash = (location && location.hash) || "";
  if (!hash.startsWith("#")) {
    return null;
  }
  const params = new URLSearchParams(hash.slice(1));
  const secret = (params.get("pair") || "").trim();
  const pairId = (params.get("pairId") || params.get("pair_id") || "").trim();
  if (!secret && !pairId) {
    return null;
  }
  if (history && typeof history.replaceState === "function") {
    const pathname = (location && location.pathname) || "/";
    const search = (location && location.search) || "";
    history.replaceState(null, "", pathname + search);
  }
  return { secret, pairId };
}

export function createSSEParser(onEvent) {
  let buffer = "";
  let eventType = "";
  let dataLines = [];
  let lastEventId = "";

  const dispatch = () => {
    if (dataLines.length > 0) {
      const callback = typeof onEvent === "function" ? onEvent : null;
      if (callback) {
        callback({ event: eventType || "message", data: dataLines.join("\n"), id: lastEventId });
      }
    }
    eventType = "";
    dataLines = [];
  };

  const processLine = (rawLine) => {
    const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;
    if (line === "") {
      dispatch();
      return;
    }
    if (line.startsWith(":")) {
      return;
    }
    const colon = line.indexOf(":");
    const field = colon === -1 ? line : line.slice(0, colon);
    let value = colon === -1 ? "" : line.slice(colon + 1);
    if (value.startsWith(" ")) {
      value = value.slice(1);
    }
    if (field === "event") {
      eventType = value;
    } else if (field === "data") {
      dataLines.push(value);
    } else if (field === "id") {
      lastEventId = value;
    }
  };

  return {
    push(chunk) {
      buffer += chunk;
      let newline = buffer.indexOf("\n");
      while (newline !== -1) {
        const line = buffer.slice(0, newline);
        buffer = buffer.slice(newline + 1);
        processLine(line);
        newline = buffer.indexOf("\n");
      }
    },
    flush() {
      if (buffer.length > 0) {
        processLine(buffer);
        buffer = "";
      }
      dispatch();
    },
  };
}

function parseEventData(raw) {
  if (raw === "") {
    return null;
  }
  try {
    return JSON.parse(raw);
  } catch {
    return raw;
  }
}

function schedulerFor(scheduler) {
  if (scheduler && typeof scheduler.setTimeout === "function") {
    return scheduler;
  }
  return {
    setTimeout: (callback, delay) => globalThis.setTimeout(callback, delay),
    clearTimeout: (timer) => globalThis.clearTimeout(timer),
  };
}

export function notifyNativeNetworkState(client, networkState) {
  const native = client && client.native;
  if (!native || typeof native.notifyNetworkState !== "function") {
    return;
  }
  try {
    native.notifyNetworkState(networkState, client.baseUrl());
  } catch {
    // 宿主上报失败不得影响网页请求与实时流。
  }
}

export function openEventStream(client, path, handlers = {}) {
  const scheduler = schedulerFor(client.scheduler);
  let stopped = false;
  let attempt = 0;
  let reconnectTimer = null;
  let source = null;
  let abortController = null;
  let activeReader = null;
  let probing = false;
  let generation = 0;

  const detachCurrent = () => {
    if (reconnectTimer !== null) {
      scheduler.clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (source) {
      try {
        source.close();
      } catch {
        // 忽略测试替身或旧 WebView 的关闭异常。
      }
      source = null;
    }
    if (activeReader) {
      try {
        activeReader.cancel?.();
      } catch {
        // 流可能已经被底层网络取消。
      }
      activeReader = null;
    }
    if (abortController) {
      try {
        abortController.abort();
      } catch {
        // 忽略已中止的 controller。
      }
      abortController = null;
    }
    probing = false;
  };

  const stop = () => {
    if (stopped) {
      return;
    }
    stopped = true;
    generation += 1;
    detachCurrent();
  };

  const scheduleReconnect = (expectedGeneration) => {
    if (stopped || expectedGeneration !== generation || reconnectTimer !== null) {
      return;
    }
    const delay = Math.min(10000, 500 * 2 ** Math.min(attempt, 5));
    attempt += 1;
    reconnectTimer = scheduler.setTimeout(() => {
      reconnectTimer = null;
      connect();
    }, delay);
  };

  const notifyOpen = () => {
    notifyNativeNetworkState(client, "online");
    handlers.onOpen?.();
  };

  const notifyOffline = () => {
    notifyNativeNetworkState(client, "offline");
  };

  const dispatchEvent = (eventName, payload, eventId = "") => {
    if (stopped) {
      return;
    }
    if (eventName === "session.revoked") {
      const revokedHandler = handlers[eventName] || handlers.onEvent;
      if (typeof revokedHandler === "function") {
        try {
          revokedHandler(payload, { type: eventName, id: eventId });
        } catch {
          // UI 回调错误不得阻止停止流与全局登出。
        }
      }
      stop();
      client.notifyUnauthorized?.(payload && payload.reason ? payload.reason : "session_revoked");
      return;
    }
    const handler = handlers[eventName] || handlers.onEvent;
    if (typeof handler === "function") {
      try {
        handler(payload, { type: eventName, id: eventId });
      } catch {
        // 单个事件渲染异常不应中断后续 SSE。
      }
    }
  };

  const connectEventSource = (expectedGeneration) => {
    if (stopped || expectedGeneration !== generation) {
      return;
    }
    const EventSourceCtor = client.EventSource;
    if (typeof EventSourceCtor !== "function") {
      handlers.onError?.(createHttpError(0, "event_source_unavailable", "EventSource 不可用"));
      return;
    }
    try {
      source = new EventSourceCtor(client.url(path));
    } catch (error) {
      handlers.onError?.(error);
      scheduleReconnect(expectedGeneration);
      return;
    }
    const current = source;
    current.onopen = () => {
      if (stopped || expectedGeneration !== generation || source !== current) {
        return;
      }
      attempt = 0;
      notifyOpen();
    };
    for (const type of SSE_EVENT_TYPES) {
      current.addEventListener(type, (event) => {
        if (stopped || expectedGeneration !== generation || source !== current) {
          return;
        }
        dispatchEvent(type, parseEventData(event && event.data), (event && event.lastEventId) || "");
      });
    }
    current.addEventListener("message", (event) => {
      if (stopped || expectedGeneration !== generation || source !== current) {
        return;
      }
      dispatchEvent("message", parseEventData(event && event.data), (event && event.lastEventId) || "");
    });
    current.onerror = async () => {
      if (stopped || expectedGeneration !== generation || source !== current) {
        return;
      }
      notifyOffline();
      try {
        current.close();
      } catch {
        // 浏览器关闭二次连接可能抛错。
      }
      source = null;
      if (probing) {
        return;
      }
      probing = true;
      try {
        if (typeof client.getSession === "function") {
          await client.getSession({ notifyAuth: true });
        }
      } catch (error) {
        if (stopped || expectedGeneration !== generation) {
          return;
        }
        if (
          error &&
          (error.status === 401 || error.status === 403 || error.code === "session_revoked" || error.code === "session_expired")
        ) {
          stop();
          return;
        }
      } finally {
        probing = false;
      }
      if (!stopped && expectedGeneration === generation) {
        handlers.onError?.(createHttpError(0, "stream_disconnected", "实时连接已断开"));
        scheduleReconnect(expectedGeneration);
      }
    };
  };

  const connectFetch = async (expectedGeneration) => {
    if (stopped || expectedGeneration !== generation) {
      return;
    }
    const token = client.nativeToken();
    if (!token) {
      stop();
      client.notifyUnauthorized?.("session_expired");
      return;
    }
    const controller = new AbortController();
    abortController = controller;
    let response;
    try {
      response = await client.fetchImpl(client.url(path), {
        method: "GET",
        headers: {
          Accept: "text/event-stream",
          Authorization: `Bearer ${token}`,
        },
        credentials: "omit",
        cache: "no-store",
        signal: controller.signal,
      });
    } catch (error) {
      if (stopped || expectedGeneration !== generation || controller.signal.aborted) {
        return;
      }
      notifyOffline();
      handlers.onError?.(error);
      scheduleReconnect(expectedGeneration);
      return;
    }
    if (stopped || expectedGeneration !== generation) {
      return;
    }
    if (response.status === 401) {
      let payload = null;
      try {
        payload = await response.json();
      } catch {
        payload = null;
      }
      stop();
      client.notifyUnauthorized?.(
        (payload && payload.error && payload.error.code) || "session_expired",
      );
      return;
    }
    if (!response.ok) {
      let payload = null;
      try {
        payload = await response.json();
      } catch {
        payload = null;
      }
      const code = (payload && payload.error && payload.error.code) || "";
      const message = (payload && payload.error && payload.error.message) || `HTTP ${response.status}`;
      handlers.onError?.(createHttpError(response.status, code, message));
      if (response.status === 400 || response.status === 403 || response.status === 404) {
        stop();
      } else {
        scheduleReconnect(expectedGeneration);
      }
      return;
    }
    if (stopped || expectedGeneration !== generation) {
      return;
    }
    attempt = 0;
    notifyOpen();
    const parser = createSSEParser(({ event, data, id }) => {
      if (stopped || expectedGeneration !== generation) {
        return;
      }
      dispatchEvent(event, parseEventData(data), id);
    });
    const reader = response.body && typeof response.body.getReader === "function" ? response.body.getReader() : null;
    if (!reader) {
      handlers.onError?.(createHttpError(0, "stream_unavailable", "SSE 响应不可读"));
      scheduleReconnect(expectedGeneration);
      return;
    }
    activeReader = reader;
    const decoder = new TextDecoder();
    try {
      while (!stopped && expectedGeneration === generation) {
        const { value, done } = await reader.read();
        if (stopped || expectedGeneration !== generation) {
          break;
        }
        if (done) {
          break;
        }
        if (value !== undefined && value !== null) {
          if (typeof value === "string") {
            parser.push(value);
          } else {
            parser.push(decoder.decode(value, { stream: true }));
          }
        }
      }
      if (!stopped && expectedGeneration === generation) {
        parser.flush();
      }
    } catch (error) {
      if (!stopped && expectedGeneration === generation && !controller.signal.aborted) {
        notifyOffline();
        handlers.onError?.(error);
      }
    } finally {
      if (activeReader === reader) {
        activeReader = null;
      }
      try {
        reader.releaseLock?.();
      } catch {
        // 浏览器可能在取消后仍持有旧锁。
      }
      if (abortController === controller) {
        abortController = null;
      }
    }
    if (!stopped && expectedGeneration === generation) {
      scheduleReconnect(expectedGeneration);
    }
  };

  const connect = () => {
    if (stopped) {
      return;
    }
    generation += 1;
    const expectedGeneration = generation;
    if (client.isNative()) {
      void connectFetch(expectedGeneration);
    } else {
      connectEventSource(expectedGeneration);
    }
  };

  const reconnect = () => {
    if (stopped) {
      return false;
    }
    detachCurrent();
    attempt = 0;
    connect();
    return true;
  };

  connect();

  return {
    close: stop,
    isStopped: () => stopped,
    reconnect,
  };
}

export function createBridge(options = {}) {
  const win = options.window || (typeof window !== "undefined" ? window : globalThis);
  const native = options.native !== undefined ? options.native : getNativeBridge(win);
  const fetchImpl = options.fetchImpl || (win && win.fetch ? win.fetch.bind(win) : globalThis.fetch?.bind(globalThis));
  const EventSourceCtor = options.EventSource || (win && win.EventSource) || globalThis.EventSource;
  const location = options.location || (win && win.location);
  const history = options.history || (win && win.history);
  const scheduler = schedulerFor(options.scheduler);

  const client = {
    mode: native ? "native" : "web",
    native,
    fetchImpl,
    EventSource: EventSourceCtor,
    location,
    history,
    scheduler,
    csrfToken: "",
    onUnauthorized: null,
    _unauthorizedNotified: false,

    isNative() {
      return Boolean(this.native);
    },

    nativeToken() {
      if (!this.native || typeof this.native.getToken !== "function") {
        return "";
      }
      try {
        const token = this.native.getToken();
        return typeof token === "string" ? token.trim() : "";
      } catch {
        return "";
      }
    },

    baseUrl() {
      if (!this.native || typeof this.native.getBaseUrl !== "function") {
        return "";
      }
      try {
        const raw = this.native.getBaseUrl();
        if (typeof raw !== "string") {
          return "";
        }
        return raw.trim().replace(/\/+$/, "");
      } catch {
        return "";
      }
    },

    url(pathname) {
      const path = String(pathname || "");
      const base = this.baseUrl();
      if (!base) {
        return path;
      }
      if (path.startsWith("http://") || path.startsWith("https://")) {
        return path;
      }
      return base + (path.startsWith("/") ? path : `/${path}`);
    },

    notifyUnauthorized(code) {
      if (this._unauthorizedNotified) {
        return;
      }
      this._unauthorizedNotified = true;
      if (typeof this.onUnauthorized === "function") {
        this.onUnauthorized({ code: code || "session_revoked" });
      }
    },

    resetAuthNotice() {
      this._unauthorizedNotified = false;
    },

    clearAuth() {
      this.csrfToken = "";
      if (this.native && typeof this.native.clearToken === "function") {
        try {
          this.native.clearToken();
        } catch {
          // 原生壳清理失败不应阻断回到配对页。
        }
      }
    },

    async request(pathname, { method = "GET", body, signal, auth = true, csrf = true, notifyAuth = true } = {}) {
      if (typeof this.fetchImpl !== "function") {
        throw createHttpError(0, "network_error", "网络不可用");
      }
      const upperMethod = String(method).toUpperCase();
      const isWrite = WRITE_METHODS.has(upperMethod);
      const headers = {};
      if (isWrite) {
        headers["Content-Type"] = "application/json";
      }
      let requestBody;
      if (body !== undefined && body !== null) {
        requestBody = typeof body === "string" ? body : JSON.stringify(body);
      }
      const init = { method: upperMethod, headers, signal };
      if (requestBody !== undefined) {
        init.body = requestBody;
      }
      if (this.isNative()) {
        init.credentials = "omit";
        if (auth) {
          const token = this.nativeToken();
          if (!token) {
            const error = createHttpError(401, "session_expired", "缺少有效的 Bearer 凭证");
            if (notifyAuth) {
              this.notifyUnauthorized?.(error.code);
            }
            throw error;
          }
          headers.Authorization = `Bearer ${token}`;
        }
      } else {
        init.credentials = "same-origin";
        if (isWrite && csrf && this.csrfToken) {
          headers["X-WeClaw-CSRF"] = this.csrfToken;
        }
      }
      let response;
      try {
        response = await this.fetchImpl(this.url(pathname), init);
      } catch (error) {
        if (error && (error.name === "AbortError" || (signal && signal.aborted))) {
          throw error;
        }
        notifyNativeNetworkState(this, "offline");
        throw createHttpError(0, "network_error", "网络连接失败");
      }
      notifyNativeNetworkState(this, "online");
      let payload = null;
      if (response.status !== 204) {
        if (typeof response.json === "function") {
          try {
            payload = await response.json();
          } catch {
            payload = null;
          }
        } else if (typeof response.text === "function") {
          try {
            const text = await response.text();
            payload = text ? JSON.parse(text) : null;
          } catch {
            payload = null;
          }
        }
      }
      if (!response.ok) {
        const apiError = payload && typeof payload === "object" ? payload.error || payload : null;
        const code = (apiError && (apiError.code || apiError.error)) || "";
        const message = (apiError && apiError.message) || `HTTP ${response.status}`;
        const error = createHttpError(response.status, code, message);
        if (response.status === 401 && auth && notifyAuth) {
          this.notifyUnauthorized?.(code || "session_expired");
        }
        throw error;
      }
      return payload || {};
    },

    async pair({ secret, pairId, code, deviceName } = {}) {
      this.resetAuthNotice();
      const clientType = this.isNative() ? "native" : "web";
      let platform = "web";
      if (this.isNative()) {
        try {
          platform = (typeof this.native.getPlatform === "function" && this.native.getPlatform()) || "harmony";
        } catch {
          platform = "harmony";
        }
      }
      const body = { clientType, platform };
      if (deviceName) {
        body.deviceName = deviceName;
      }
      if (pairId) {
        body.pairId = pairId;
      }
      if (secret) {
        body.secret = secret;
      }
      if (code) {
        body.code = code;
      }
      const payload = await this.request("/mobile/v1/pair", {
        method: "POST",
        body,
        auth: false,
        csrf: false,
        notifyAuth: false,
      });
      if (this.isNative()) {
        if (payload.deviceToken && typeof this.native.setToken === "function") {
          this.native.setToken(payload.deviceToken, this.baseUrl());
        }
      } else {
        this.csrfToken = payload.csrfToken || "";
      }
      return payload;
    },

    async getSession(options = {}) {
      const payload = await this.request("/mobile/v1/session", {
        method: "GET",
        notifyAuth: options.notifyAuth !== false,
      });
      if (!this.isNative()) {
        this.csrfToken = payload.csrfToken || this.csrfToken;
      }
      return payload;
    },

    async logout() {
      try {
        await this.request("/mobile/v1/session", {
          method: "DELETE",
          notifyAuth: false,
        });
      } finally {
        this.clearAuth();
      }
    },

    openEventStream(pathname, handlers) {
      return openEventStream(this, pathname, handlers);
    },
  };
  return client;
}
